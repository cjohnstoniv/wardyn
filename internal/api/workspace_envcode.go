// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// workspace_envcode.go owns env-as-code: turning a workspace's CURRENT scanned
// profile into committable files (.devcontainer/*, AGENTS.md, the
// artifact-registry redirect stubs) and, for a local_dir composition, writing
// them into the host source tree. Split out of workspaces.go when that file
// crossed its size cap; the grouping is the real seam — the read endpoint, the
// write endpoint and the shared generator must never drift, and the host-write
// half carries its own os.Root symlink-escape argument that has nothing to do
// with workspace CRUD. Generation itself lives in internal/workspacescan
// (EmitEnvAsCode); nothing here is persisted.

// handleWriteEnvAsCode generates committable env-as-code from the workspace's
// CURRENT scanned profile (base + language features + artifact-registry
// redirects, plus an AGENTS.md documenting the detected toolchain/commands) and
// writes it into the host source dir — the host-write half of env-as-code
// generation. LOCAL-DIR ONLY: a repo-only workspace has no host path to
// write into (regenerate + commit yourself via
// GET /workspaces/{id}/env-as-code, which stays the read path regardless of
// composition). Writes to the FIRST local_dir source when the workspace has
// more than one.
func (s *Server) handleWriteEnvAsCode(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "workspace")
	if !ok {
		return
	}
	ws, ok := s.getWorkspaceUnchecked(w, r, id)
	if !ok {
		return
	}
	all := workspaceSourcesOfType(ws, types.WorkspaceSourceTypeLocalDir)
	// A folder bound to a runner lives on that machine; the same path on this host is some other folder
	// or nothing, so nothing is ever written there.
	localDirs := slices.DeleteFunc(slices.Clone(all), func(src types.WorkspaceSource) bool { return src.RunnerID != nil })
	if len(localDirs) == 0 {
		msg := "env-as-code can only be written to disk for a workspace with a local_dir source (a repo/ephemeral-only " +
			"workspace has no host path — use GET /workspaces/{id}/env-as-code and commit the files yourself)"
		if len(all) > 0 {
			msg = "env-as-code is written only into a folder on the Wardyn server, and this workspace's folders are on a runner " +
				"— use GET /workspaces/{id}/env-as-code and commit the files yourself"
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceEnvcodeNoLocalDir, msg)
		return
	}
	files, ok := s.envAsCodeFor(w, r, ws)
	if !ok {
		return
	}
	skipped, werr := writeEnvAsCode(localDirs[0].Path, files)
	if errors.Is(werr, errEnvRootDenied) {
		// The stored path was vetted when it was written; it names a host path no sandbox may be given now.
		s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
			"workspace.envcode.write", id.String(), "denied",
			auditWorkspaceData(r, ws.OwnedBy, map[string]any{"reason": reasonWorkspaceRequestInvalid})))
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceRequestInvalid,
			"the workspace's source directory is, or now resolves to, a host path no sandbox may be given; nothing was written. Edit the workspace's source")
		return
	}
	if werr != nil {
		writeServerError(w, r, "write env-as-code", werr)
		return
	}
	// written_files must name only what was actually written — a skipped key
	// (an operator file writeEnvAsCode refused to clobber) staying in this map
	// would tell the caller it was overwritten when it was not.
	for _, rel := range skipped {
		delete(files, rel)
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"workspace.envcode.write", id.String(), "success",
		auditWorkspaceData(r, ws.OwnedBy, map[string]any{"files": len(files), "skipped": len(skipped)})))
	writeJSON(w, http.StatusOK, map[string]any{"written_files": files, "skipped_files": skipped})
}

// envAsCodeFor generates the committable env-as-code for a workspace from its
// CURRENT scanned profile. Shared by handleWriteEnvAsCode and
// handleGetEnvAsCode so the two generations can never drift. It writes its own
// error response (422 when the workspace has no scanned profile, 500 when the
// generator fails) and returns ok=false, mirroring getWorkspaceUnchecked.
func (s *Server) envAsCodeFor(w http.ResponseWriter, r *http.Request, ws types.Workspace) (map[string]string, bool) {
	profile, ok := workspaceProfile(ws)
	if !ok {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceEnvcodeNoProfile, "workspace has no scanned profile to emit from")
		return nil, false
	}
	// Fold the operator-wide artifact-registry redirects (URL-only) into the
	// committable output so an exported workspace pulls from the corp mirror.
	// Best-effort: a store error / no site-config just omits them.
	var artifactBases map[string]string
	var goSumDBOff bool
	if s.cfg.Store != nil {
		if sc, scErr := s.cfg.Store.GetSiteConfig(r.Context()); scErr == nil {
			artifactBases, goSumDBOff = artifactBaseURLs(sc), artifactGoSumDBOff(sc)
		}
	}
	// baseRef: the SAME "explicit non-recommended choice" predicate
	// resolveWorkspaceImage uses (workspace_run.go) — WITHOUT it every export
	// described the generic devcontainer base regardless of what this
	// workspace's own registry/custom/byo pick actually boots.
	var baseRef string
	if b := ws.BaseImage; b != nil && b.Kind != "recommended" && strings.TrimSpace(b.Image) != "" {
		baseRef = b.Image
	}
	files, gerr := workspacescan.EmitEnvAsCode(profile, artifactBases, goSumDBOff, baseRef)
	if gerr != nil {
		writeServerError(w, r, "generate env-as-code", gerr)
		return nil, false
	}
	return files, true
}

// handleGetEnvAsCode re-generates the committable env-as-code for a workspace.
// Finalize hands these files back exactly once, and a repo workspace has nowhere
// on the host to write them, so this is how the operator gets them to COMMIT.
// Nothing is persisted: the files are deterministic from stored state.
//
// Owner-or-super, not member-readable, because of the emitted CONTENT: the
// `FROM <base_image.image>` registry coordinate redactWorkspaceForRead blanks,
// the site-config artifact redirects (artifactBaseURLs) GET /site-config
// withholds from members, and the setup commands. A committable response has no
// useful projection. getWorkspaceForWrite's population is exactly
// workspaceReadFull, with the right refusals (403 for an operator-owned row, the
// byte-identical 404 for another member's).
func (s *Server) handleGetEnvAsCode(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "workspace")
	if !ok {
		return
	}
	ws, ok := s.getWorkspaceForWrite(w, r, id)
	if !ok {
		return
	}
	files, ok := s.envAsCodeFor(w, r, ws)
	if !ok {
		return
	}
	// Same key finalize returns, so a client renders either response identically.
	writeJSON(w, http.StatusOK, map[string]any{"emitted_files": files})
}

// errEnvRootDenied marks a root writeEnvAsCode refuses to write under: the handler answers it with a
// 422 and a denied audit row, not a 500.
var errEnvRootDenied = errors.New("env-as-code root is a denied host path")

// envRootChecked is a test seam: it runs between the path check and the open, the window a swap
// would use.
var envRootChecked = func(string) {}

// rootRealPath names the directory dir holds open: /proc/self/fd/<fd>, so it is the real path
// wherever the stored path points now. A test replaces it to run the no-/proc path on Linux.
var rootRealPath = func(dir *os.File) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(int(dir.Fd())))
}

// denyOpenedRoot refuses a root whose opened directory is a path no sandbox may be given, running the
// mount deny-list on its real path. Where /proc/self/fd is missing (a non-Linux host, or Linux
// without /proc) the real path cannot be read: nothing is refused and the write proceeds on the path
// the earlier check vetted, as before, so there a path swapped between the check and the open is not
// re-checked (THREAT-MODEL residual #25).
func denyOpenedRoot(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	real, err := rootRealPath(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: cannot resolve the opened directory: %v", errEnvRootDenied, err)
	}
	if err := runner.ValidateMountSource(real); err != nil {
		return fmt.Errorf("%w: %v", errEnvRootDenied, err)
	}
	return nil
}

// writeEnvAsCode writes generated env-as-code files under root, returning the
// subset of keys it left untouched because they already existed. Paths are
// the fixed, safe outputs of EmitEnvAsCode.
// Every write goes through os.Root, which refuses to traverse or land on a
// symlink escaping root: the sandbox agent (and any imported repo) can write
// this tree, so `<root>/AGENTS.md -> ~/.bashrc` would otherwise truncate an
// operator file. The lexical check is only a cheap first gate against `..`.
// An existing file is left alone and reported (skipped) UNLESS it is byte-identical to
// what Wardyn would write now: .devcontainer/Dockerfile, AGENTS.md and the artifact
// config files (.npmrc, NuGet.Config, .cargo/config.toml) are all places an operator keeps
// hand-written content, and keying on existence alone would permanently block the
// regenerate path for a file Wardyn wrote itself. A file whose name an existing entry matches apart
// from letter case is left alone and reported the same way.
func writeEnvAsCode(rootPath string, files map[string]string) ([]string, error) {
	cleanRoot := filepath.Clean(rootPath)
	if err := runner.ValidateMountSource(cleanRoot); err != nil {
		return nil, fmt.Errorf("%w: %v", errEnvRootDenied, err)
	}
	envRootChecked(cleanRoot)
	root, err := os.OpenRoot(cleanRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	// The stored path was vetted when the workspace was written; a symlink planted there since can
	// point it at a path no sandbox may be given, and os.Root only holds writes inside what it opened.
	// On Linux the check below re-runs on the directory actually opened, so a path swapped after the
	// check above cannot redirect the write.
	if err := denyOpenedRoot(root); err != nil {
		return nil, err
	}
	var skipped []string
	for rel, content := range files {
		dst := filepath.Join(cleanRoot, filepath.FromSlash(rel))
		if !strings.HasPrefix(dst, cleanRoot+string(filepath.Separator)) {
			return nil, fmt.Errorf("refusing to write outside workspace: %s", rel)
		}
		relPath := filepath.FromSlash(rel)
		// A name that differs from an existing entry only by letter case is the project's own spelling of
		// the same file (nuget.config beside NuGet.Config): NuGet reads one of them, and a clone on a
		// case-insensitive disk checks out one of them. Keep theirs, as an exact-name match is kept.
		if ents, derr := fs.ReadDir(root.FS(), filepath.ToSlash(filepath.Dir(relPath))); derr == nil {
			name := filepath.Base(relPath)
			if slices.ContainsFunc(ents, func(e fs.DirEntry) bool { return e.Name() != name && strings.EqualFold(e.Name(), name) }) {
				skipped = append(skipped, rel)
				continue
			}
		}
		if dir := filepath.Dir(relPath); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("refusing to write %s: %w", rel, err)
			}
		}
		flag := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
		// The EXCL guard is needed only when a pre-existing file can't already be
		// PROVEN to be Wardyn's own: byte-identical to what would be written right
		// now (every emitted file is a pure function of the profile). A read
		// error — including "does not exist" — falls through to the guard, the
		// safe default: create fresh, or fail closed into the EEXIST-skip path
		// below rather than guess.
		if existing, rerr := root.ReadFile(relPath); rerr != nil || string(existing) != content {
			flag = os.O_WRONLY | os.O_CREATE | os.O_EXCL
		}
		f, err := root.OpenFile(relPath, flag, 0o644)
		if err != nil {
			if os.IsExist(err) {
				// O_EXCL reports an existing symlink before os.Root follows it, so an
				// escaping link would read as a kept file; Stat follows it and refuses.
				if _, serr := root.Stat(relPath); serr != nil && !os.IsNotExist(serr) {
					return nil, fmt.Errorf("refusing to write %s: %w", rel, serr)
				}
				skipped = append(skipped, rel)
				continue
			}
			return nil, fmt.Errorf("refusing to write %s: %w", rel, err)
		}
		_, werr := f.WriteString(content)
		cerr := f.Close()
		if werr != nil {
			return nil, werr
		}
		if cerr != nil {
			return nil, cerr
		}
	}
	slices.Sort(skipped)
	return skipped, nil
}
