// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package agentconfig

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

// staleStage is how old a stage an earlier start left must be before a start removes it: a younger one may be
// another start's at the same time.
const staleStage = time.Hour

// frontMatterMax bounds the read of a staged skill's or agent's front matter for its name.
const frontMatterMax = 64 << 10

// inPlaceFrontMax bounds the same read for an entry already in place, whose name is guarded as far as it reads.
const inPlaceFrontMax = 1 << 20

// home is the agent's home and ~/.wardyn, opened. Every other folder is opened from these by handle. roots maps
// claude, codex and agents to the folder under the home each installs into; a root the run's env points
// anywhere else is absent, and nothing is installed there.
type home struct {
	o      Options
	fd     int
	dev    uint64
	wardyn int
	until  time.Time
	roots  map[string]string
}

// openHome opens the home, the one path trusted as given, and ~/.wardyn in it, which must be a plain folder on the
// home's filesystem.
func openHome(o Options) (*home, error) {
	if !filepath.IsAbs(o.Home) || filepath.Clean(o.Home) != o.Home {
		return nil, fmt.Errorf("HOME %q is not a clean absolute path", o.Home)
	}
	fd, err := unix.Open(o.Home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("the home cannot be opened: %v", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("the home cannot be read: %v", err)
	}
	h := &home{o: o, fd: fd, dev: uint64(st.Dev), wardyn: -1, until: now().Add(deadline)}
	if h.wardyn, err = h.folder(".wardyn"); err != nil {
		h.close()
		return nil, err
	}
	h.roots = map[string]string{"agents": ".agents"}
	if r := h.rel(o.Claude, ".claude"); r == ".claude" || r == ".claude-run" {
		h.roots["claude"] = r
	}
	if r := h.rel(o.Codex, ".codex"); r == ".codex" {
		h.roots["codex"] = r
	}
	return h, nil
}

func (h *home) close() {
	if h.wardyn >= 0 {
		_ = unix.Close(h.wardyn)
	}
	_ = unix.Close(h.fd)
}

// rel is p (def when unset) relative to the home, "" when it is not below it.
func (h *home) rel(p, def string) string {
	if p == "" {
		return def
	}
	r, _ := under(h.o.Home, p)
	return r
}

// folder opens rel under the home, making each missing folder (0700), following no link, and holds it to the
// home's filesystem: a drive, or any other mount, is never installed into.
func (h *home) folder(rel string) (int, error) {
	fd := h.fd
	for _, n := range strings.Split(rel, "/") {
		next, err := unix.Openat(fd, n, dirFlags, 0)
		if errors.Is(err, unix.ENOENT) {
			if err = unix.Mkdirat(fd, n, 0o700); err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(fd, n, dirFlags, 0)
			}
		}
		if fd != h.fd {
			_ = unix.Close(fd)
		}
		if err != nil {
			return -1, fmt.Errorf("~/%s cannot be opened as a plain folder: %v", rel, err)
		}
		fd = next
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || uint64(st.Dev) != h.dev {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("~/%s is not on the home's filesystem", rel)
	}
	return fd, nil
}

// drive takes what one drive gives.
func (h *home) drive(raw string) Drive {
	r := Drive{Path: raw}
	rel, ok := drivePath(h.o.Home, raw)
	if !ok {
		return h.refuse(r, refused(ReasonPath, "%q is not a path a drive is mounted at", raw))
	}
	root, err := openPath(h.fd, rel)
	if errors.Is(err, unix.ENOENT) {
		return h.refuse(r, refused(ReasonPath, "%q is not mounted", raw))
	}
	if err != nil {
		return h.refuse(r, folderErr(rel, err))
	}
	defer unix.Close(root)
	name, stage, err := h.newStage()
	if err != nil {
		return h.refuse(r, refused(ReasonStage, "the stage cannot be made: %v", err))
	}
	defer func() { _ = unix.Close(stage); _ = removeAllAt(h.wardyn, name) }()
	es, err := (&walk{until: h.until}).collect(root, stage)
	if err != nil {
		return h.refuse(r, err)
	}
	if len(es) == 0 {
		r.Outcome = OutcomeNone
		return r
	}
	h.install(&r, stage, es)
	return r
}

// refuse records and says why a drive gave nothing.
func (h *home) refuse(r Drive, err error) Drive {
	var rf *refusal
	if !errors.As(err, &rf) {
		rf = &refusal{ReasonUnreadable, err.Error()}
	}
	say(h.o.Out, "nothing taken from %q: %s", r.Path, rf.msg)
	r.Outcome, r.Reason = OutcomeRefused, rf.reason
	return r
}

// install renames each staged entry into place, in order, never replacing anything. An entry the repository or
// what is in place already names is skipped; one that cannot be installed is reported and the rest go on.
func (h *home) install(r *Drive, stage int, es []entry) {
	repo, repoErr := h.repoNames()
	have := map[space]map[string]bool{}
	dirs := map[string]int{}
	defer func() {
		for _, fd := range dirs {
			_ = unix.Close(fd)
		}
	}()
	var took []string
	for _, e := range es {
		what := fmt.Sprintf("%q from %q", e.p.from+"/"+e.name, r.Path)
		if e.unnamed {
			r.Skipped++
			say(h.o.Out, "%s not taken: its name cannot be read", what)
			continue
		}
		root, ok := h.roots[e.p.root]
		if !ok {
			r.Failed++
			say(h.o.Out, "%s not installed: %s", what, h.rootRefused(e.p.root))
			continue
		}
		if repoErr != nil && repoFolders[e.p.space] != nil {
			r.Failed++
			say(h.o.Out, "%s not installed: the repository's own cannot be read: %v", what, repoErr)
			continue
		}
		if n := firstIn(e.names, repo[e.p.space]); n != "" {
			r.Skipped++
			say(h.o.Out, "%s not taken: the repository has its own %q", what, n)
			continue
		}
		names, err := h.inPlace(have, e.p.space)
		if err != nil {
			r.Failed++
			say(h.o.Out, "%s not installed: what is in place cannot be read: %v", what, err)
			continue
		}
		if n := firstIn(e.names, names); n != "" {
			r.Skipped++
			say(h.o.Out, "%s not taken: %q is already in place", what, n)
			continue
		}
		dest := strings.TrimSuffix(root+"/"+e.p.sub, "/")
		dir, err := h.dir(dirs, dest)
		if err == nil && now().After(h.until) {
			err = errors.New("the deadline passed")
		}
		if err == nil {
			err = publish(dest + "/" + e.name)
		}
		if err == nil {
			err = renameNoReplace(stage, e.staged, dir, e.name)
		}
		switch {
		case err == nil:
			r.Installed++
			took = append(took, fmt.Sprintf("%q", dest+"/"+e.name))
		case errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY):
			r.Kept++
		default:
			r.Failed++
			say(h.o.Out, "%s not installed: %v", what, err)
			continue
		}
		for _, n := range e.names {
			names[n] = true
		}
	}
	r.Outcome = OutcomeLoaded
	if r.Failed > 0 {
		r.Outcome = OutcomePartial
	}
	if len(took) > 0 {
		say(h.o.Out, "from %q: took %s", r.Path, strings.Join(took, " "))
	}
	say(h.o.Out, "from %q: %s: %d installed, %d already there, %d skipped, %d not installed",
		r.Path, r.Outcome, r.Installed, r.Kept, r.Skipped, r.Failed)
}

// rootRefused says why nothing is installed under root: the run's env points its harness folder outside the
// folders this installs into.
func (h *home) rootRefused(root string) string {
	if root == "codex" {
		return fmt.Sprintf("CODEX_HOME %q is not ~/.codex", h.o.Codex)
	}
	return fmt.Sprintf("CLAUDE_CONFIG_DIR %q is not ~/.claude or ~/.claude-run", h.o.Claude)
}

// dir is the destination folder rel, opened once per drive.
func (h *home) dir(dirs map[string]int, rel string) (int, error) {
	if fd, ok := dirs[rel]; ok {
		return fd, nil
	}
	fd, err := h.folder(rel)
	if err == nil {
		dirs[rel] = fd
	}
	return fd, err
}

// inPlace is the names already in place in s, read once per drive; what this drive installs joins them.
func (h *home) inPlace(have map[space]map[string]bool, s space) (map[string]bool, error) {
	if names, ok := have[s]; ok {
		return names, nil
	}
	names := map[string]bool{}
	var err error
	switch s {
	case claudeS:
		if err = h.namesUnder(h.fd, h.roots["claude"]+"/skills", skills, names); err == nil {
			err = h.namesUnder(h.fd, h.roots["claude"]+"/commands", commands, names)
		}
	case claudeA:
		err = h.namesUnder(h.fd, h.roots["claude"]+"/agents", agents, names)
	case codexS:
		err = h.namesUnder(h.fd, ".agents/skills", skills, names)
	}
	if err != nil {
		return nil, err
	}
	have[s] = names
	return names, nil
}

// repoNames is the names the repository defines in each space repoFolders lists: in the start folder and each
// folder above it up to ~/work, or the start folder alone when it is not under ~/work. Each folder is opened
// from the home by handle, following no link.
func (h *home) repoNames() (map[space]map[string]bool, error) {
	out := map[space]map[string]bool{}
	for s := range repoFolders {
		out[s] = map[string]bool{}
	}
	rel, ok := under(h.o.Home, h.o.Start)
	if h.o.Start == "" {
		rel, ok = "work", true
	}
	if !ok {
		return out, nil
	}
	parts := strings.Split(rel, "/")
	fd := h.fd
	defer func() {
		if fd != h.fd {
			_ = unix.Close(fd)
		}
	}()
	for i, part := range parts {
		next, err := unix.Openat(fd, part, dirFlags, 0)
		if fd != h.fd {
			_ = unix.Close(fd)
		}
		fd = h.fd
		if errors.Is(err, unix.ENOENT) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%q: %v", strings.Join(parts[:i+1], "/"), err)
		}
		fd = next
		if i < len(parts)-1 && parts[0] != "work" {
			continue
		}
		for s, folders := range repoFolders {
			for _, f := range folders {
				if err := h.namesUnder(fd, f.rel, f.shape, out[s]); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// namesUnder adds to set the names of the entries of the folder rel under at; a missing folder adds none. These
// are entries already in place, so a name is read leniently (see frontNames) and one that cannot be read is
// still guarded by what can.
func (h *home) namesUnder(at int, rel string, s shape, set map[string]bool) error {
	fd, err := openPath(at, rel)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%q: %v", rel, err)
	}
	defer unix.Close(fd)
	w := &walk{until: h.until}
	list, err := w.list(fd, rel)
	if err != nil {
		return err
	}
	for _, n := range list {
		if err := w.count(); err != nil {
			return err
		}
		names, _, err := (namer{w: w}).of(fd, n, n, s)
		if err != nil {
			return err
		}
		for _, name := range names {
			set[name] = true
		}
	}
	return nil
}

// namer names entries. strict is for a staged entry, which is only installed when its name can be read; an
// entry already in place is named as well as it can be. w carries the one bound and deadline of the walk.
type namer struct {
	w      *walk
	strict bool
}

// of is the names the entry held in at under disk, whose own name is name, is known by in its space. bad is true
// (strict only) when the entry has front matter whose name cannot be read.
func (nm namer) of(at int, disk, name string, s shape) (names []string, bad bool, err error) {
	var st unix.Stat_t
	isDir := unix.Fstatat(at, disk, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR
	stem := strings.TrimSuffix(name, ".md")
	switch {
	case s == oneFile:
		return nil, false, nil
	case s == skills && isDir:
		fm, unreadable := frontNames(at, disk+"/SKILL.md", nm.strict)
		names = []string{name}
		for _, n := range fm {
			if n != name {
				names = append(names, n)
			}
		}
		return names, unreadable, nil
	case s == agents && !isDir:
		if fm, unreadable := frontNames(at, disk, nm.strict); unreadable || len(fm) > 0 {
			return fm, unreadable, nil
		}
	case s == agents:
		nested, unreadable, err := nm.nested(at, disk, 1)
		return append([]string{name}, nested...), unreadable, err
	case isDir:
		return []string{name}, false, nil
	}
	return []string{stem}, false, nil
}

// nested is the names of the agent files below the folder rel under at, each by its front-matter name else its
// name less .md, to maxDepth folders; every name read counts against the walk's one bound and deadline.
func (nm namer) nested(at int, rel string, depth int) (out []string, bad bool, err error) {
	fd, err := openPath(at, rel)
	if err != nil {
		return nil, false, fmt.Errorf("%q: %v", rel, err)
	}
	defer unix.Close(fd)
	list, err := nm.w.list(fd, rel)
	if err != nil {
		return nil, false, err
	}
	for _, n := range list {
		if err := nm.w.count(); err != nil {
			return nil, false, err
		}
		var st unix.Stat_t
		if unix.Fstatat(fd, n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			continue
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if depth < maxDepth {
				sub, unreadable, err := nm.nested(fd, n, depth+1)
				if err != nil {
					return nil, false, err
				}
				out, bad = append(out, sub...), bad || unreadable
			}
		case unix.S_IFREG:
			if !strings.HasSuffix(n, ".md") {
				continue
			}
			fm, unreadable := frontNames(fd, n, nm.strict)
			bad = bad || unreadable
			if len(fm) == 0 {
				fm = []string{strings.TrimSuffix(n, ".md")}
			}
			out = append(out, fm...)
		}
	}
	return out, bad, nil
}

// frontNames is the names the YAML front matter that opens the file rel under at gives it. The file is opened
// following no link, never blocking, and read at most frontMatterMax bytes (inPlaceFrontMax when not strict);
// anything but a plain file, a file that does not open with a front-matter block, or a block with no name is no
// name. A block that parses gives its name: a string as written, any other scalar (a date, a number) by its
// literal text. A block that does not parse as YAML, whose name is not a scalar, or that does not close inside
// the bound cannot be read: strict says so (unreadable), so a staged entry is not installed by guesswork;
// otherwise every name: line of the block is taken, so the entries already in place are still named.
func frontNames(at int, rel string, strict bool) (names []string, unreadable bool) {
	dir, leaf := at, rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		fd, err := openPath(at, rel[:i])
		if err != nil {
			return nil, false
		}
		defer unix.Close(fd)
		dir, leaf = fd, rel[i+1:]
	}
	fd, err := unix.Openat(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || unix.SetNonblock(fd, false) != nil {
		return nil, false
	}
	limit := int64(inPlaceFrontMax)
	if strict {
		limit = frontMatterMax
	}
	b, _ := io.ReadAll(io.LimitReader(f, limit))
	text := strings.TrimPrefix(string(b), "\ufeff")
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if strings.TrimRight(lines[0], " \t") != "---" {
		return nil, false
	}
	end := -1
	for i, l := range lines[1:] {
		if strings.TrimRight(l, " \t") == "---" {
			end = i + 1
			break
		}
	}
	if end < 0 && int64(len(b)) < limit {
		return nil, false // the whole file was read and it holds no block
	}
	if end < 0 {
		end = len(lines) // the block runs past the bound: its name may be in what was read
	} else if name, ok := yamlName(strings.Join(lines[1:end], "\n")); ok {
		return name, false
	}
	if strict {
		return nil, true
	}
	return scanNames(lines[1:end]), false
}

// yamlName is the name of a front-matter block that parses as YAML: ok is false when it does not parse or its
// name is not a scalar, and no names when it has none.
func yamlName(block string) (names []string, ok bool) {
	var fm struct {
		Name yaml.Node `yaml:"name"`
	}
	if yaml.Unmarshal([]byte(block), &fm) != nil {
		return nil, false
	}
	switch n := fm.Name; {
	case n.Kind == 0, n.Kind == yaml.ScalarNode && (n.Tag == "!!null" || strings.TrimSpace(n.Value) == ""):
		return nil, true
	case n.Kind != yaml.ScalarNode:
		return nil, false
	default:
		return []string{strings.TrimSpace(n.Value)}, true
	}
}

// scanNames is the value of every line of a block that reads name: (a quoted key or indentation allowed): the
// fallback for a block that is not valid YAML. A value is its text up to a comment, quotes removed.
func scanNames(lines []string) []string {
	var out []string
	for _, l := range lines {
		k, v, ok := strings.Cut(strings.TrimLeft(l, " \t"), ":")
		if !ok || strings.Trim(strings.TrimRight(k, " \t"), `"'`) != "name" {
			continue
		}
		v = strings.TrimSpace(v)
		if v != "" && (v[0] == '"' || v[0] == '\'') {
			if i := strings.IndexByte(v[1:], v[0]); i >= 0 {
				v = v[1 : i+1]
			}
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = v[:i]
		}
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func firstIn(names []string, set map[string]bool) string {
	for _, n := range names {
		if set[n] {
			return n
		}
	}
	return ""
}

// newStage makes a private stage folder in ~/.wardyn.
func (h *home) newStage() (string, int, error) {
	for range 8 {
		name := "agent-config." + randHex()
		err := unix.Mkdirat(h.wardyn, name, 0o700)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", -1, err
		}
		fd, err := unix.Openat(h.wardyn, name, dirFlags, 0)
		if err != nil {
			_ = removeAllAt(h.wardyn, name)
		}
		return name, fd, err
	}
	return "", -1, unix.EEXIST
}

func randHex() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sweep removes what an earlier start left in ~/.wardyn and is older than staleStage: a stage, or a state file
// it was writing.
func (h *home) sweep() {
	names, err := (&walk{until: h.until}).list(h.wardyn, ".wardyn")
	if err != nil {
		return
	}
	for _, n := range names {
		var st unix.Stat_t
		if n == StateFile || !strings.HasPrefix(n, "agent-config.") ||
			unix.Fstatat(h.wardyn, n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			continue
		}
		if now().Sub(time.Unix(st.Mtim.Unix())) > staleStage {
			_ = removeAllAt(h.wardyn, n)
		}
	}
}

// writeState replaces ~/.wardyn/agent-config.json with st: written aside, then renamed over it.
func (h *home) writeState(st State) {
	b, _ := json.Marshal(st)
	tmp := StateFile + "." + randHex()
	fd, err := unix.Openat(h.wardyn, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err == nil {
		f := os.NewFile(uintptr(fd), tmp)
		_, err = f.Write(append(b, '\n'))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = unix.Renameat(h.wardyn, tmp, h.wardyn, StateFile)
		}
		if err != nil {
			_ = unix.Unlinkat(h.wardyn, tmp, 0)
		}
	}
	if err != nil {
		say(h.o.Out, "the outcome could not be recorded: %v", err)
	}
}

// removeAllAt removes name under at and everything in it, following no link.
func removeAllAt(at int, name string) error {
	err := unix.Unlinkat(at, name, 0)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return nil
	}
	fd, oerr := unix.Openat(at, name, dirFlags, 0)
	if oerr != nil {
		return err
	}
	dup, derr := unix.Dup(fd)
	if derr == nil {
		f := os.NewFile(uintptr(dup), name)
		names, _ := f.Readdirnames(-1)
		_ = f.Close()
		for _, n := range names {
			_ = removeAllAt(fd, n)
		}
	}
	_ = unix.Close(fd)
	return unix.Unlinkat(at, name, unix.AT_REMOVEDIR)
}
