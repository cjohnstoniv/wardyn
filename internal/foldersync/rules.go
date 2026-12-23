// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package foldersync

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// The safety rules of `wardyn sync` (docs/design/0.9/PLAN.md §9.3). They run
// here, on the laptop: the gateway relays sftp bytes and cannot parse them.

const (
	syncRemoteRoot    = "/home/agent/"
	syncDefaultRemote = "/home/agent/work"
)

// syncDenied reports whether rel (slash-separated, relative to the synced
// root) is one of the paths that run code on the laptop when an editor, a
// shell or git next touches the tree: .git (hooks included), direnv's files,
// and the editor task/launch/run-configuration files. Matched at any depth and
// case- and normalisation-insensitively (syncFold), so a folding filesystem
// cannot reach one by another spelling. Both directions use it.
func syncDenied(rel string) bool {
	segs := strings.Split(syncFold(rel), "/")
	for i, seg := range segs {
		switch seg {
		case ".git", ".envrc", ".direnv":
			return true
		case ".vscode":
			if i+1 < len(segs) && (segs[i+1] == "tasks.json" || segs[i+1] == "launch.json") {
				return true
			}
		case ".idea":
			if i+1 < len(segs) && (segs[i+1] == "runconfigurations" || segs[i+1] == "workspace.xml") {
				return true
			}
		}
	}
	return false
}

// syncFold is the key two names are compared by: NFC, then Unicode case
// folding. APFS and HFS+ treat names equal under it, so two paths with one key
// are one file on a laptop.
func syncFold(s string) string {
	return cases.Fold().String(norm.NFC.String(s))
}

// syncInvisible reports a name holding a default-ignorable code point (zero
// width joiners, variation selectors, soft hyphen and the like). HFS+ ignores
// them when comparing, so ".g\u200cit" is ".git" there.
func syncInvisible(name string) bool {
	return strings.ContainsFunc(name, func(r rune) bool {
		return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r) ||
			unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
	})
}

// syncShortName reports a name shaped like the 8.3 alias Windows gives a longer one (GIT~1 for .git): up to
// eight characters holding a "~" and a digit after it, then an extension of up to three.
func syncShortName(name string) bool {
	base, ext, _ := strings.Cut(strings.TrimRight(name, ". "), ".")
	i := strings.LastIndexByte(base, '~')
	return i > 0 && i+1 < len(base) && base[i+1] >= '0' && base[i+1] <= '9' &&
		utf8.RuneCountInString(base) <= 8 && utf8.RuneCountInString(ext) <= 3
}

// syncListedAs reports whether the directory of rel holds an entry spelled exactly as rel is.
func syncListedAs(root *os.Root, rel string) bool {
	entries, err := fs.ReadDir(FS(root), path.Dir(rel))
	return err == nil && slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == path.Base(rel) })
}

// RemoteDir validates --remote-dir the way the gateway does (an absolute,
// cleaned path under /home/agent/, no ".." segment, no control character, no
// '%'), so a bad value fails here with a plain message instead of as a refusal
// the gateway only reports after the channel opens. Empty is the gateway's own
// default.
func RemoteDir(v string) (string, error) {
	if v == "" {
		return syncDefaultRemote, nil
	}
	if !path.IsAbs(v) || strings.Contains(v, "%") || !utf8.ValidString(v) || strings.ContainsFunc(v, unicode.IsControl) {
		return "", errors.New("--remote-dir must be an absolute path without control characters or '%'")
	}
	if slices.Contains(strings.Split(v, "/"), "..") {
		return "", errors.New("--remote-dir must not contain a '..' segment")
	}
	clean := path.Clean(v)
	if !strings.HasPrefix(clean, syncRemoteRoot) {
		return "", fmt.Errorf("--remote-dir must be under %s", syncRemoteRoot)
	}
	return clean, nil
}

// syncEntryName refuses a directory-entry name that is not one plain path
// segment. The sandbox chooses remote names; one carrying a separator, NUL or
// ".." would otherwise be joined onto the local root.
func syncEntryName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return fmt.Errorf("entry name %q", name)
	case strings.ContainsAny(name, "/\\\x00") || !utf8.ValidString(name):
		return fmt.Errorf("entry name %q is not a plain file name", name)
	case strings.ContainsFunc(name, unicode.IsControl):
		return fmt.Errorf("entry name %q holds a control character", name)
	case syncInvisible(name):
		return fmt.Errorf("entry name %q holds an invisible character", name)
	}
	return nil
}

// Shown is p as the report prints it: unchanged when every character is
// printable, quoted otherwise, so no name can write control codes to the terminal.
func Shown(p string) string {
	if utf8.ValidString(p) && !strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsGraphic(r) }) {
		return p
	}
	return strconv.QuoteToGraphic(p)
}

// syncCollisions returns the paths that differ only by case or Unicode
// normalisation from another path in rels: such a filesystem would write both
// to one file, so neither is synced.
func syncCollisions(rels []string) map[string]bool {
	byFold := map[string][]string{}
	for _, r := range rels {
		k := syncFold(r)
		if !slices.Contains(byFold[k], r) {
			byFold[k] = append(byFold[k], r)
		}
	}
	out := map[string]bool{}
	for _, group := range byFold {
		if len(group) < 2 {
			continue
		}
		for _, r := range group {
			out[r] = true
		}
	}
	return out
}

// syncCheckLocal fails when rel could leave the root or when any component of
// it that already exists is a symlink. A pulled file is the sandbox's choice of
// content and name; this keeps it from being written through a link on the
// laptop. A missing component is fine (the caller creates it, as a real
// directory), except that on Windows a name shaped like a short alias must be one its directory lists:
// NTFS opens .git as GIT~1 too, which syncDenied cannot see. The root itself confines every later
// operation to its tree.
func syncCheckLocal(root *os.Root, rel string) error {
	if rel == "" || path.IsAbs(rel) || path.Clean(rel) != rel || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("path %q escapes the local directory", rel)
	}
	cur := ""
	for _, seg := range strings.Split(rel, "/") {
		if err := syncEntryName(seg); err != nil {
			return err
		}
		cur = path.Join(cur, seg)
		if runtime.GOOS == "windows" && syncShortName(seg) && !syncListedAs(root, cur) {
			return fmt.Errorf("%s has a name Windows may read as another file's short name", rel)
		}
		fi, err := lstatIn(root, cur)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symlink", rel)
		}
	}
	return nil
}

// Side is what one side looked like the last time the file was synced.
type Side struct {
	Size  int64 `json:"size"`
	MTime int64 `json:"mtime_ns"`
}

// State is the per-run record of the last sync, kept outside the synced
// tree. Without an entry for a path nothing is known about its past, so a file
// present on both sides is a conflict under --pull.
type State struct {
	Local  string              `json:"local"`
	Remote string              `json:"remote"`
	Files  map[string]FileSeen `json:"files"`
	// GitSent is what --git last sent; --pull-commits brings back what came after it.
	GitSent *GitSent `json:"git_sent,omitempty"`
	// Kept is the conflict copies saved on the laptop, by the file each is a copy of: a retry does not
	// fetch one again while both it and the sandbox's file are unchanged.
	Kept map[string]KeptCopy `json:"kept,omitempty"`
	// CutUploads is the temp files a cut-off push could not remove from the sandbox; the next pass does.
	CutUploads []string `json:"cut_uploads,omitempty"`
	// Recovered is the base name an unreadable record was moved aside to (LoadStateRecover): this
	// state knows nothing, and a runner pass compares every file present on both sides.
	Recovered string `json:"-"`
}

type FileSeen struct {
	Local  Side `json:"local"`
	Remote Side `json:"remote"`
	// Sent is set when the sandbox's copy is one this sync wrote there, so a laptop delete or rename may
	// follow to it. A pulled file, and a record from before this field, is not: the sandbox keeps its copy.
	Sent bool `json:"sent,omitempty"`
}

// KeptCopy is one conflict copy: the sandbox side it holds, and its laptop name and side.
type KeptCopy struct {
	Remote Side   `json:"remote"`
	Name   string `json:"name"`
	Local  Side   `json:"local"`
}

// StatePath is where the state of runID's sync of local with remote is kept: one file per pair of
// directories, so a sync of a second pair does not drop what is known of the first.
func StatePath(runID, local, remote string) (string, error) {
	sum := sha256.Sum256([]byte(local + "\x00" + remote))
	return statePath(runID + "-" + hex.EncodeToString(sum[:8]))
}

func statePath(name string) (string, error) {
	home, err := StateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "wardyn", "sync", name+".json"), nil
}

// AdoptState moves the state an earlier release kept under a run id alone to file, the pair's own name,
// when file does not exist and the old state is for this pair. runIDs are the spellings it may be under. A
// sync that found no state would send every file again, over what the sandbox changed since the last sync,
// so a state that cannot be read or moved is an error.
func AdoptState(file, local, remote string, runIDs ...string) error {
	if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, id := range runIDs {
		if runtime.GOOS == "windows" && strings.Contains(id, ":") {
			continue // no file there can have this name, and looking for it is an error of its own
		}
		old, err := statePath(id)
		if err != nil {
			return err
		}
		st, err := LoadState(old, local, remote)
		if err != nil {
			return err
		}
		if len(st.Files) == 0 && st.GitSent == nil {
			continue // none under this name, or another pair's
		}
		if err := os.Rename(old, file); err != nil {
			return fmt.Errorf("move the sync state to its new name: %w", err)
		}
		return nil
	}
	return nil
}

// StateRoot is the existing directory StatePath's directories are made under: the user's home.
func StateRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve ~: %w", err)
	}
	return home, nil
}

// LoadState reads the state for one run and one local/remote pairing; a
// missing file, or one for another pairing, is an empty state. An unreadable
// one is refused, naming the fix.
func LoadState(file, local, remote string) (*State, error) {
	return loadState(file, local, remote, false)
}

// LoadStateRecover is LoadState for a folder runner's pass: an unreadable record
// is moved aside to <file>.unreadable-<UTC time> and the state is empty, with
// Recovered set, so the pass compares every file instead of trusting none. Until
// a pass saves a record again, a missing file with a moved-aside one beside it
// loads the same way: a pass refused or stopped before its save stays recovering.
func LoadStateRecover(file, local, remote string) (*State, error) {
	return loadState(file, local, remote, true)
}

func loadState(file, local, remote string, recover bool) (*State, error) {
	removeStateTemps(file)
	st := &State{Local: local, Remote: remote, Files: map[string]FileSeen{}}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		if recover {
			st.Recovered = lastAside(file)
		}
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	var prev State
	if err := json.Unmarshal(b, &prev); err != nil {
		if !recover {
			return nil, fmt.Errorf("sync state %s is unreadable (delete it to start over): %w", file, err)
		}
		aside := file + ".unreadable-" + time.Now().UTC().Format("20060102T150405.000000000Z")
		if rerr := os.Rename(file, aside); rerr != nil {
			return nil, fmt.Errorf("sync state %s is unreadable and could not be moved aside: %w", file, rerr)
		}
		st.Recovered = filepath.Base(aside)
		return st, nil
	}
	if prev.Local == local && prev.Remote == remote && prev.Files != nil {
		return &prev, nil
	}
	return st, nil
}

// lastAside is the newest record of file moved aside as unreadable, by base name, or "".
func lastAside(file string) string {
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil {
		return ""
	}
	last := ""
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, filepath.Base(file)+".unreadable-") && e.Type().IsRegular() && n > last {
			last = n
		}
	}
	return last
}

// removeStateTemps removes the temp files a save of file left behind when it
// was stopped before its rename: <base>.<random>.tmp, and <base>.tmp from
// before saves used a random name.
func removeStateTemps(file string) {
	dir, base := filepath.Dir(file), filepath.Base(file)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		n := e.Name()
		mid, ok := strings.CutPrefix(n, base+".")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if id, ok := strings.CutSuffix(mid, ".tmp"); mid == "tmp" || ok && isStateTempID(id) {
			_ = os.Remove(filepath.Join(dir, n))
		}
	}
}

func isStateTempID(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 16 && err == nil
}

// SaveUnder writes the state for file, under the existing directory top, through a new random temp
// file beside it, synced and renamed over the old record. It then syncs every directory from the
// state's up to top, on every save, so a directory an earlier save made but could not prove is
// proven now. On an error before the rename the old record is kept; a failed sync after it is an
// InstallError with Installed set.
func (st *State) SaveUnder(file, top string) error { return st.saveUnder(file, top, nil) }

// saveUnder is SaveUnder that notes, in note, a directory sync the filesystem does not offer.
func (st *State) saveUnder(file, top string, note *dirNote) error {
	if top == "" {
		return fmt.Errorf("sync state %s has no root directory", file)
	}
	dir, top := filepath.Dir(file), filepath.Clean(top)
	rel, err := filepath.Rel(top, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("sync state %s is not under %s", file, top)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := st.install(file, note); err != nil {
		return err
	}
	for p := dir; p != top && filepath.Dir(p) != p; {
		p = filepath.Dir(p)
		if err := syncDirPath(note, p); err != nil {
			return &InstallError{Step: "sync-dir", Installed: true, Err: err}
		}
	}
	return nil
}

// install writes the state through a temp file in file's directory and installs it durably.
func (st *State) install(file string, note *dirNote) error {
	dir, base := filepath.Dir(file), filepath.Base(file)
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	name, f, err := createTemp(root, ".", base+".", ".tmp")
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = removeIn(root, name)
		return err
	}
	_, err = installDurable(root, note, f, name, InstallReplace, base)
	return err
}

// StateOutside refuses a local root that contains the state file: the
// record must never ride along in the synced tree.
func StateOutside(root, stateFile string) error {
	rel, err := filepath.Rel(root, stateFile)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("the sync state file %s is inside %s; pick a narrower directory", stateFile, root)
	}
	return nil
}
