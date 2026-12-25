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
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"github.com/cjohnstoniv/wardyn/internal/atomicfile"
)

// staleStage is how old a stage an earlier start left must be before a start removes it: a younger one may be
// another start's at the same time.
const staleStage = time.Hour

// frontMatterMax bounds the read of a staged skill's or agent's front matter for its name.
const frontMatterMax = 64 << 10

// inPlaceFrontMax bounds the same read for an entry already in place. A block that runs past it is not read in full,
// so the entry's names are unreadable, whatever names it showed before the bound.
const inPlaceFrontMax = 1 << 20

// mount is which mount a folder is on: its device, and the platform's name for the mount itself (fdMount), which a
// bind mount of a folder on the same device does not share.
type mount struct {
	dev uint64
	id  string
}

// mountOf is the mount the folder fd is on; a test makes a folder look as if it were on another.
var mountOf = fdMount

// home is the agent's home and ~/.wardyn, opened. Every other folder is opened from these by handle. roots maps
// claude, codex and agents to the folder under the home each installs into; a root the run's env points
// anywhere else is absent, and nothing is installed there.
type home struct {
	o      Options
	fd     int
	mnt    mount
	wardyn int
	until  time.Time
	roots  map[string]string
}

// openHome opens the home, the one path trusted as given, and ~/.wardyn in it, which must be a plain folder on the
// home's mount.
func openHome(o Options) (*home, error) {
	if !filepath.IsAbs(o.Home) || filepath.Clean(o.Home) != o.Home {
		return nil, fmt.Errorf("HOME %q is not a clean absolute path", o.Home)
	}
	fd, err := unix.Open(o.Home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("the home cannot be opened: %v", err)
	}
	m, err := mountOf(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("the home's mount cannot be told: %v", err)
	}
	h := &home{o: o, fd: fd, mnt: m, wardyn: -1, until: now().Add(deadline)}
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
// home's mount: a drive, or any other mount, a bind mount of the home's own device included, is never installed
// into. Each folder on the way, the home included, is checked before anything is made in it, so nothing is
// written under one on another mount.
func (h *home) folder(rel string) (int, error) {
	fd := h.fd
	for _, n := range strings.Split(rel, "/") {
		if !h.onHome(fd) {
			if fd != h.fd {
				_ = unix.Close(fd)
			}
			return -1, fmt.Errorf("~/%s is not on the home's mount", rel)
		}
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
	if !h.onHome(fd) {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("~/%s is not on the home's mount", rel)
	}
	return fd, nil
}

// onHome reports whether the folder fd is on the home's mount. One whose mount cannot be told is not.
func (h *home) onHome(fd int) bool {
	m, err := mountOf(fd)
	return err == nil && m == h.mnt
}

// drive takes what the drive r names gives, counting into r as it goes.
func (h *home) drive(r *Drive) {
	raw := r.Path
	rel, ok := drivePath(h.o.Home, raw)
	if !ok {
		h.refuse(r, refused(ReasonPath, "%q is not a path a drive is mounted at", raw))
		return
	}
	root, err := openPath(h.fd, rel)
	if errors.Is(err, unix.ENOENT) {
		h.refuse(r, refused(ReasonPath, "%q is not mounted", raw))
		return
	}
	if err != nil {
		h.refuse(r, folderErr(rel, err))
		return
	}
	defer unix.Close(root)
	name, stage, err := h.newStage()
	if err != nil {
		h.refuse(r, refused(ReasonStage, "the stage cannot be made: %v", err))
		return
	}
	defer func() { _ = unix.Close(stage); _ = h.removeAllAt(h.wardyn, name, &walk{until: now().Add(giveUp)}, 0) }()
	// One walk bounds everything read for this drive: the drive itself, the names of what it gives, and the
	// names already in place and in the repository it is compared with.
	w := &walk{until: h.until}
	es, err := w.collect(root, stage)
	if err != nil {
		h.refuse(r, err)
		return
	}
	if len(es) == 0 {
		r.Outcome = OutcomeNone
		return
	}
	h.install(r, stage, es, w)
}

// refuse records and says why a drive gave nothing.
func (h *home) refuse(r *Drive, err error) {
	var rf *refusal
	if !errors.As(err, &rf) {
		rf = &refusal{ReasonUnreadable, err.Error()}
	}
	say(h.o.Out, "nothing taken from %q: %s", r.Path, rf.msg)
	r.Outcome, r.Reason = OutcomeRefused, rf.reason
}

// install renames each staged entry into place, in order, never replacing anything. An entry the repository or
// what is in place already names is skipped; one that cannot be read or installed is reported, counted as not
// installed, and the rest go on. A drive none of whose entries can be read is refused as unreadable.
func (h *home) install(r *Drive, stage int, es []entry, w *walk) {
	repo, repoErr := h.repoNames(w)
	have := map[space]map[string]bool{}
	dirs := map[string]int{}
	defer func() {
		for _, fd := range dirs {
			_ = unix.Close(fd)
		}
	}()
	var took []string
	unread := 0
	for _, e := range es {
		what := fmt.Sprintf("%q from %q", e.p.from+"/"+e.name, r.Path)
		if e.unreadable != "" {
			r.Failed++
			unread++
			say(h.o.Out, "%s not taken: %s", what, e.unreadable)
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
		names, err := h.inPlace(have, e.p.space, w)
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
	switch {
	case unread == len(es):
		r.Outcome, r.Reason = OutcomeRefused, ReasonUnreadable
	case r.Failed > 0:
		r.Outcome = OutcomePartial
	default:
		r.Outcome = OutcomeLoaded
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

// inPlace is the names already in place in s, read once per drive within w; what this drive installs joins them.
func (h *home) inPlace(have map[space]map[string]bool, s space, w *walk) (map[string]bool, error) {
	if names, ok := have[s]; ok {
		return names, nil
	}
	names := map[string]bool{}
	var err error
	switch s {
	case claudeS:
		if err = h.namesUnder(w, h.fd, h.roots["claude"]+"/skills", skills, names); err == nil {
			err = h.namesUnder(w, h.fd, h.roots["claude"]+"/commands", commands, names)
		}
	case claudeA:
		err = h.namesUnder(w, h.fd, h.roots["claude"]+"/agents", agents, names)
	case codexS:
		err = h.namesUnder(w, h.fd, ".agents/skills", skills, names)
	}
	if err != nil {
		return nil, err
	}
	have[s] = names
	return names, nil
}

// repoNames is the names the repository defines in each space repoFolders lists: in the start folder and each
// folder above it up to ~/work, or the start folder alone when it is not under ~/work. Each folder is opened
// from the home by handle, following no link, and read within w.
func (h *home) repoNames(w *walk) (map[space]map[string]bool, error) {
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
				if err := h.namesUnder(w, fd, f.rel, f.shape, out[s]); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// namesUnder adds to set the names of the entries of the folder rel under at, within w; a missing folder adds
// none. These are entries already in place, so a name is read leniently (see frontNames) and one that does not
// parse is still guarded by what can be scanned. An entry whose names cannot be read in full is an error, so
// nothing is installed in the space on a partial list of what it would compete with.
func (h *home) namesUnder(w *walk, at int, rel string, s shape, set map[string]bool) error {
	fd, err := openPath(at, rel)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%q: %v", rel, err)
	}
	defer unix.Close(fd)
	list, err := w.list(fd, rel)
	if err != nil {
		return err
	}
	for _, n := range list {
		if err := w.count(); err != nil {
			return err
		}
		names, bad, err := (namer{w: w}).of(fd, n, n, s)
		if err != nil {
			return err
		}
		if bad {
			return fmt.Errorf("the names of %q cannot be read in full", rel+"/"+n)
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
// when its names cannot be read in full: a look or read that failed, a nested folder past maxDepth, or (strict)
// front matter whose name cannot be read.
func (nm namer) of(at int, disk, name string, s shape) (names []string, bad bool, err error) {
	var st unix.Stat_t
	if s != oneFile && unix.Fstatat(at, disk, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
		return nil, true, nil
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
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
// name less .md, to maxDepth folders; every name read counts against the walk's one bound and deadline. A name
// that cannot be looked at, or a folder past maxDepth, makes the list incomplete: bad.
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
			bad = true
			continue
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if depth >= maxDepth {
				bad = true
				continue
			}
			sub, unreadable, err := nm.nested(fd, n, depth+1)
			if err != nil {
				return nil, false, err
			}
			out, bad = append(out, sub...), bad || unreadable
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
// a missing file, anything but a plain file, or a file that does not start with --- (after one BOM), is no name.
// Any other failure to open or read it is unreadable, never no name, as is (not strict) a block that runs past
// the bound, whatever names were found before it: the rest of the block may hold another.
//
// The block is found two ways (see fences): by whole --- lines, and the way Claude Code finds it, which takes
// any whitespace after the opening --- and closes at the first --- anywhere. Strict, for a staged entry: the file
// is named only when both find the same block and it reads (yamlName); any other file that starts with --- is
// unreadable, so it is not installed by guesswork. Otherwise, for an entry already in place: every block either
// way finds gives its names, from YAML when it reads and else from its name: lines, so the entry stays guarded.
func frontNames(at int, rel string, strict bool) (names []string, unreadable bool) {
	dir, leaf := at, rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		fd, err := openPath(at, rel[:i])
		if err != nil {
			return nil, !notFile(err)
		}
		defer unix.Close(fd)
		dir, leaf = fd, rel[i+1:]
	}
	fd, err := unix.Openat(dir, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, !notFile(err)
	}
	f := os.NewFile(uintptr(fd), leaf)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return nil, true
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false
	}
	if unix.SetNonblock(fd, false) != nil {
		return nil, true
	}
	limit := int64(inPlaceFrontMax)
	if strict {
		limit = frontMatterMax
	}
	b, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, true
	}
	text := strings.TrimPrefix(string(b), "\ufeff")
	if !strings.HasPrefix(text, "---") {
		return nil, false
	}
	line, claude := fences(text, int64(len(b)) == limit)
	if strict {
		if !line.closed || !claude.closed || line != claude {
			return nil, true
		}
		names, ok := yamlName(text[line.from:line.to])
		return names, !ok
	}
	cut := false
	for i, blk := range []block{line, claude} {
		if !blk.found || i == 1 && blk == line {
			continue
		}
		cut = cut || !blk.closed
		got, ok := yamlName(text[blk.from:blk.to])
		if !ok {
			got = scanNames(strings.Split(text[blk.from:blk.to], "\n"))
		}
		names = append(names, got...)
	}
	return names, cut
}

// notFile reports whether an open's err means there is no plain file to read: nothing there, a link, or a
// socket. Any other error is a failed read.
func notFile(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ENXIO)
}

// block is where a front-matter block lies in a file's text: text[from:to]. closed is false for a block that
// runs to the end of a truncated read, whose close may lie past it.
type block struct {
	from, to      int
	found, closed bool
}

// fences finds the block that opens text, which starts with ---, two ways. line: the first line is --- and the
// block closes at the next line that is ---, each allowing trailing spaces, tabs and one CR. claude: the way
// Claude Code reads it (/^---\s*\n([\s\S]*?)---\s*\n?/, JavaScript's whitespace): the opening --- is followed by
// whitespace up to its last line break, and the block closes at the first --- after that, even inside a line.
// truncated says text is a bound's worth of a longer file: a block with no close then runs to its end.
func fences(text string, truncated bool) (line, claude block) {
	if nl := strings.IndexByte(text, '\n'); nl >= 0 && blankTail(text[3:nl]) {
		line = block{from: nl + 1, to: len(text), found: truncated}
		for i := nl + 1; i < len(text); {
			end := strings.IndexByte(text[i:], '\n')
			if end < 0 {
				end = len(text) - i
			}
			if l := text[i : i+end]; strings.HasPrefix(l, "---") && blankTail(l[3:]) {
				line = block{from: nl + 1, to: i, found: true, closed: true}
				break
			}
			i += end + 1
		}
	}
	lastNL := -1
	for i := 3; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		if !jsSpace(r) {
			break
		}
		if r == '\n' {
			lastNL = i
		}
		i += n
	}
	if lastNL >= 0 {
		claude = block{from: lastNL + 1, to: len(text), found: truncated}
		if k := strings.Index(text[lastNL+1:], "---"); k >= 0 {
			claude = block{from: lastNL + 1, to: lastNL + 1 + k, found: true, closed: true}
		}
	}
	return line, claude
}

// blankTail reports whether s, what follows --- on a line, is spaces and tabs with at most one CR at the end.
func blankTail(s string) bool {
	return strings.Trim(strings.TrimSuffix(s, "\r"), " \t") == ""
}

// jsSpace is JavaScript's \s: Go's white space less U+0085, plus U+FEFF.
func jsSpace(r rune) bool {
	return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
}

// maxKeys bounds the keys of a front-matter block that is read for its name.
const maxKeys = 256

// yamlName is the name a front-matter block gives as YAML: ok is false when it cannot be read, and no names when
// it has none. It is decoded into nodes, never a struct, so repeated keys cost no more than distinct ones, and
// a block longer than frontMatterMax is not decoded at all. It reads as one document holding a mapping (or
// nothing) of at most maxKeys keys, each a plain scalar that is not a merge, with at most one key name, whose
// value is a scalar. The name is the scalar's text as written (a number or a date is not re-formatted); an
// empty or null name is no name.
func yamlName(text string) (names []string, ok bool) {
	if len(text) > frontMatterMax {
		return nil, false
	}
	dec := yaml.NewDecoder(strings.NewReader(text))
	var doc, more yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, true
	} else if err != nil || !errors.Is(dec.Decode(&more), io.EOF) {
		return nil, false
	}
	top := &doc
	if top.Kind == yaml.DocumentNode && len(top.Content) == 1 {
		top = top.Content[0]
	}
	switch {
	case top.Kind == 0, top.Kind == yaml.DocumentNode && len(top.Content) == 0, top.Kind == yaml.ScalarNode && top.Tag == "!!null":
		return nil, true
	case top.Kind != yaml.MappingNode, len(top.Content) > 2*maxKeys:
		return nil, false
	}
	var name *yaml.Node
	for i := 0; i+1 < len(top.Content); i += 2 {
		switch k := top.Content[i]; {
		case k.Kind != yaml.ScalarNode, k.Tag == "!!merge":
			return nil, false
		case k.Value != "name":
		case name != nil:
			return nil, false
		default:
			name = top.Content[i+1]
		}
	}
	switch {
	case name == nil:
		return nil, true
	case name.Kind != yaml.ScalarNode:
		return nil, false
	case name.Tag == "!!null" || strings.TrimSpace(name.Value) == "":
		return nil, true
	}
	return []string{strings.TrimSpace(name.Value)}, true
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
		if err == nil && !h.onHome(fd) {
			_ = unix.Close(fd)
			fd, err = -1, errors.New("it is not on the home's mount")
		}
		if err != nil {
			_ = h.removeAllAt(h.wardyn, name, &walk{until: now().Add(giveUp)}, 0)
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
// it was writing. Only those names, as newStage and writeState make them, and of that kind are removed; anything
// else is left. It counts against the run's bounds and deadline; one it cannot remove whole is left, and the
// sweep goes on to the next while the bounds allow.
func (h *home) sweep() {
	w := &walk{until: h.until}
	names, err := w.list(h.wardyn, ".wardyn")
	if err != nil {
		return
	}
	for _, n := range names {
		var st unix.Stat_t
		kind := leftKind(n)
		if kind == 0 || unix.Fstatat(h.wardyn, n, &st, unix.AT_SYMLINK_NOFOLLOW) != nil ||
			uint32(st.Mode)&unix.S_IFMT != kind || now().Sub(time.Unix(st.Mtim.Unix())) <= staleStage {
			continue
		}
		if err := w.count(); err != nil {
			return
		}
		_ = h.removeAllAt(h.wardyn, n, w, 0)
	}
}

// leftKind is the kind of file an earlier start leaves in ~/.wardyn under the name n: a stage folder
// (agent-config.<16 hex>) or a state file being written (agent-config.json.<16 hex>); 0 for any other name.
func leftKind(n string) uint32 {
	if x, ok := strings.CutPrefix(n, StateFile+"."); ok && isHex16(x) {
		return unix.S_IFREG
	}
	if x, ok := strings.CutPrefix(n, "agent-config."); ok && isHex16(x) {
		return unix.S_IFDIR
	}
	return 0
}

// isHex16 reports whether s is what randHex makes: 16 lower-case hex digits.
func isHex16(s string) bool {
	return len(s) == 16 && !strings.ContainsFunc(s, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

// writeState replaces ~/.wardyn/agent-config.json with st: written aside, then renamed over it.
func (h *home) writeState(st State) {
	b, _ := json.Marshal(st)
	tmp := StateFile + "." + randHex()
	fd, err := unix.Openat(h.wardyn, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o644)
	if err == nil {
		f := os.NewFile(uintptr(fd), tmp)
		if _, err = f.Write(append(b, '\n')); err != nil {
			_ = f.Close()
		} else {
			err = atomicfile.Commit(f, func() error { return unix.Renameat(h.wardyn, tmp, h.wardyn, StateFile) })
		}
		if err != nil {
			_ = unix.Unlinkat(h.wardyn, tmp, 0)
		}
	}
	if err != nil {
		say(h.o.Out, "the outcome could not be recorded: %v", err)
	}
}

// removeAllAt removes name under at and everything in it, following no link and never into a folder on another
// mount than the home. w bounds it: every name counts, and past the bound, the deadline or maxDepth folders
// below name it stops with an error and leaves the rest for a later start.
func (h *home) removeAllAt(at int, name string, w *walk, depth int) error {
	err := unix.Unlinkat(at, name, 0)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return nil
	}
	if depth > maxDepth {
		return err
	}
	fd, oerr := unix.Openat(at, name, dirFlags, 0)
	if oerr != nil {
		return err
	}
	if !h.onHome(fd) {
		_ = unix.Close(fd)
		return fmt.Errorf("%q is not on the home's mount", name)
	}
	names, err := w.list(fd, name)
	for _, n := range names {
		if err = w.count(); err == nil {
			err = h.removeAllAt(fd, n, w, depth+1)
		}
		if err != nil {
			break
		}
	}
	_ = unix.Close(fd)
	if err != nil {
		return err
	}
	return unix.Unlinkat(at, name, unix.AT_REMOVEDIR)
}
