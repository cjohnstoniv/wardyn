// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

// Package agentconfig installs the agent config of the drives a run names (WARDYN_AGENT_CONFIG_DIRS, which
// internal/api/run_agent_config.go sets) into the harness folders in the home, under what is already there.
// cmd/wardyn-agent-config runs it for agent-run on Linux; the macOS guest's launcher calls it in process.
//
// Reading a drive: every name is opened from its folder's handle, never by a path. A name is looked at without
// following it, then opened with O_NOFOLLOW (and O_NONBLOCK for a file, so a FIFO put in its place cannot
// block), and the handle must be the plain file or folder that was looked at. A link, or anything that is not a
// plain file or folder, anywhere in what a drive would give refuses that drive, as does any other error.
// Entries of every kind, depth, bytes and time are counted while the walk runs.
//
// Installing: a drive's entries are copied whole into a private stage under ~/.wardyn first, so validation is
// all or nothing. Each entry is then renamed into its folder, never replacing anything there (RENAME_NOREPLACE
// on Linux, RENAME_EXCL on macOS). The folders are opened from the home by handle and must be on the home's
// mount: another mount, even a bind mount of the home's own device, is refused. Installation is per entry: one
// that fails leaves those before it in place and is reported. Each drive's outcome is said on stderr and
// written to ~/.wardyn/agent-config.json, which the server reads for the run's run.agent_config.load audit row.
// A later start installs only what is still missing.
package agentconfig

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The bounds of one Layer call. Tests lower them.
var (
	maxEntries       = 8192             // names walked on one drive: folders, files and anything refused
	maxDepth         = 16               // folders below the folder an entry is taken from
	maxBytes   int64 = 128 << 20        // bytes read from one drive
	deadline         = 60 * time.Second // every drive of the run, read and installed
	giveUp           = 10 * time.Second // how long past the deadline Run waits for Layer
)

// Test seams: looked runs between the look at a drive name and its open; publish runs before each rename into
// place and fails it with its error; now is the clock; layered runs when Run's layer has returned, even one Run gave up on.
var (
	looked  = func(rel string) {}
	publish = func(dest string) error { return nil }
	now     = time.Now
	layered = func() {}
)

// Options is one run's ask.
type Options struct {
	Home   string    // the agent's home, absolute
	Drives string    // WARDYN_AGENT_CONFIG_DIRS: in-sandbox drive paths, comma-separated, in the run's order
	Claude string    // CLAUDE_CONFIG_DIR; "" is ~/.claude
	Codex  string    // CODEX_HOME; "" is ~/.codex
	Start  string    // the folder the task starts in
	Run    string    // WARDYN_RUN_ID: the run's id, written into the state file so the server reads only its own
	Out    io.Writer // where the outcome is said
}

// space is the namespace an entry's names are compared in.
type space int

const (
	memory  space = iota // CLAUDE.md, AGENTS.md: no names; the no-replace rename alone decides
	claudeS              // Claude Code skills and commands, one namespace
	claudeA              // Claude Code agents
	codexS               // Codex skills
)

// shape is how an entry of a folder is named: a skill folder by its own name and its SKILL.md's front-matter
// name; a command file by its name less .md, a folder of commands by its own name; an agent file by its
// front-matter name, else its name less .md.
type shape int

const (
	oneFile shape = iota
	skills
	commands
	agents
)

// pick is one folder of a drive and where its entries go: root is claude, codex or agents (~/.agents).
type pick struct {
	from, file, root, sub string
	space                 space
	shape                 shape
}

var picks = []pick{
	{".claude", "CLAUDE.md", "claude", "", memory, oneFile},
	{".claude/skills", "", "claude", "skills", claudeS, skills},
	{".claude/commands", "", "claude", "commands", claudeS, commands},
	{".claude/agents", "", "claude", "agents", claudeA, agents},
	{".codex", "AGENTS.md", "codex", "", memory, oneFile},
	{".agents/skills", "", "agents", "skills", codexS, skills},
}

// repoFolders are the folders of a repository whose entries win over a drive's in each space. Agents have none:
// Claude Code ranks a project agent above a user agent itself.
var repoFolders = map[space][]struct {
	rel   string
	shape shape
}{
	claudeS: {{".claude/skills", skills}, {".claude/commands", commands}},
	codexS:  {{".agents/skills", skills}},
}

// dirFlags opens a folder: O_NOFOLLOW refuses a link, O_DIRECTORY anything else, both in the one open.
const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// refusal is why a drive gives nothing.
type refusal struct{ reason, msg string }

func (r *refusal) Error() string { return r.msg }

func refused(reason, format string, a ...any) error {
	return &refusal{reason, fmt.Sprintf(format, a...)}
}

// Run is Layer bounded in time, for a launcher: past the deadline and a margin it says so and returns. A read the
// kernel has not answered stays blocked in Layer, which refuses what is left once it returns, because the
// deadline has passed; the next start sweeps its stage.
func Run(o Options) {
	done := make(chan struct{})
	ended := layered
	go func() {
		var st State
		defer ended()
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				stopped(o, &st, p)
			}
		}()
		layer(o, &st)
	}()
	select {
	case <-done:
	case <-time.After(deadline + giveUp):
		say(o.Out, "gave up waiting on a drive after %s; nothing more is taken", deadline)
	}
}

// stopped says that a panic ended Layer and records what st, Layer's outcome so far, holds: a drive done keeps
// its outcome, the drive it was installing is partial with what it installed (refused when it installed
// nothing), and a drive not reached is refused. A launcher that runs this in its own process goes on without
// the rest of the config; what the drives gave before the panic stays in place.
func stopped(o Options, st *State, p any) {
	say(o.Out, "nothing more is taken: an internal error stopped it: %v", p)
	st.V, st.Run = StateVersion, o.Run
	for i, d := range strings.Split(o.Drives, ",") {
		if i >= len(st.Drives) {
			st.Drives = append(st.Drives, Drive{Path: d})
		}
		switch r := &st.Drives[i]; {
		case r.Outcome != "":
		case r.Installed > 0:
			r.Outcome = OutcomePartial
		default:
			r.Outcome, r.Reason = OutcomeRefused, ReasonUnreadable
		}
	}
	defer func() { _ = recover() }()
	if h, err := openHome(o); err == nil {
		defer h.close()
		h.writeState(*st)
	}
}

// Layer installs the agent config of each drive o names, in order, and returns what each gave. It never fails
// the run: every problem is said on o.Out and recorded in the state file.
func Layer(o Options) State {
	var st State
	layer(o, &st)
	return st
}

// layer is Layer, keeping its outcome in st as it goes, so a panic's recover in Run can record it. An earlier
// start's state file is removed before anything else, so the file is only ever this start's.
func layer(o Options, st *State) {
	st.V, st.Run = StateVersion, o.Run
	if o.Drives == "" {
		return
	}
	h, err := openHome(o)
	if err != nil {
		say(o.Out, "nothing taken from the drives: %v", err)
		return
	}
	defer h.close()
	if err := unix.Unlinkat(h.wardyn, StateFile, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		say(o.Out, "nothing taken from the drives: the earlier outcome in ~/.wardyn cannot be removed: %v", err)
		return
	}
	h.sweep()
	for _, d := range strings.Split(o.Drives, ",") {
		st.Drives = append(st.Drives, Drive{Path: d})
		h.drive(&st.Drives[len(st.Drives)-1])
	}
	h.writeState(*st)
}

// say writes one agent-run line. Drive paths and names are quoted with %q, so a control character in one
// cannot forge a line.
func say(out io.Writer, format string, a ...any) {
	fmt.Fprintf(out, "agent-run: agent config: "+format+"\n", a...)
}

// under is p relative to the home when p is a clean absolute path below it.
func under(home, p string) (string, bool) {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return "", false
	}
	return strings.CutPrefix(p, home+"/")
}

// drivePath is p relative to the home when it is a path a drive mounts at (runner.DriveTargetFor): ~/drive,
// ~/drives/<slug> or ~/shared/<slug>.
func drivePath(home, p string) (string, bool) {
	rel, ok := under(home, p)
	if !ok {
		return "", false
	}
	parent, slug, two := strings.Cut(rel, "/")
	slugOK := slug != "" && !strings.ContainsFunc(slug, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-'
	})
	return rel, rel == "drive" || two && slugOK && (parent == "drives" || parent == "shared")
}

// entry is one thing a drive gives: staged under its index, installed as name in its pick's folder, known by
// names in its space.
type entry struct {
	p      pick
	name   string
	staged string
	names  []string
	// unreadable says why the entry cannot be taken (its front-matter name cannot be read, or a CLAUDE.md or
	// AGENTS.md is a folder); it is not installed.
	unreadable string
}

// walk counts one drive's read against the bounds.
type walk struct {
	entries int
	bytes   int64
	until   time.Time
}

func (w *walk) count() error {
	w.entries++
	switch {
	case w.entries > maxEntries:
		return refused(ReasonLimit, "it has more than %d files and folders", maxEntries)
	case now().After(w.until):
		return refused(ReasonDeadline, "reading it took longer than %s", deadline)
	}
	return nil
}

// collect copies into the stage every entry the picks take from the drive opened at root, and names each.
func (w *walk) collect(root, stage int) ([]entry, error) {
	var out []entry
	nm := namer{w: w, strict: true}
	for _, p := range picks {
		dir, err := openPath(root, p.from)
		if errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return nil, folderErr(p.from, err)
		}
		names := []string{p.file}
		if p.file == "" {
			names, err = w.list(dir, p.from)
		} else if err = unix.Fstatat(dir, p.file, new(unix.Stat_t), unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
			names, err = nil, nil
		} else if err != nil {
			err = refused(ReasonUnreadable, "%q cannot be read: %v", p.from+"/"+p.file, err)
		}
		for _, n := range names {
			if err != nil {
				break
			}
			e := entry{p: p, name: n, staged: fmt.Sprint(len(out))}
			err = w.copy(dir, n, p.from+"/"+n, stage, e.staged, 0, p.shape == oneFile)
			if errors.Is(err, errNotFile) {
				e.unreadable, err = "it is a folder, not a plain file", nil
				out = append(out, e)
				continue
			}
			if err == nil {
				var bad bool
				if e.names, bad, err = nm.of(stage, e.staged, n, p.shape); err == nil {
					if bad {
						e.unreadable = "its name cannot be read"
					}
					out = append(out, e)
				}
			}
		}
		_ = unix.Close(dir)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// folderErr is the refusal for a folder on the way to a pick that could not be opened.
func folderErr(rel string, err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return refused(ReasonLink, "%q is a link or something else that is not a plain folder", rel)
	}
	return refused(ReasonUnreadable, "%q cannot be opened: %v", rel, err)
}

// errNotFile is copy's answer when a plain file was asked for and a folder found.
var errNotFile = errors.New("a folder, not a plain file")

// copy copies the drive entry name in the folder src, rel from the drive, into the stage folder dst as as. file
// asks for a plain file (CLAUDE.md, AGENTS.md): a folder is not copied and gives errNotFile, decided by the same
// look the copy is held to.
func (w *walk) copy(src int, name, rel string, dst int, as string, depth int, file bool) error {
	if err := w.count(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(src, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return refused(ReasonUnreadable, "%q cannot be read: %v", rel, err)
	}
	looked(rel)
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		return w.copyFile(src, name, rel, dst, as, &st)
	case unix.S_IFDIR:
		if file {
			return errNotFile
		}
	default:
		return refused(ReasonLink, "%q is a link or something else that is not a plain file or folder", rel)
	}
	if depth >= maxDepth {
		return refused(ReasonLimit, "%q is more than %d folders deep", rel, maxDepth)
	}
	sfd, err := unix.Openat(src, name, dirFlags, 0)
	if err != nil {
		return changed(rel, err)
	}
	defer unix.Close(sfd)
	if err := sameAs(sfd, &st, rel); err != nil {
		return err
	}
	if err := unix.Mkdirat(dst, as, 0o755); err != nil {
		return refused(ReasonStage, "the stage cannot be written: %v", err)
	}
	dfd, err := unix.Openat(dst, as, dirFlags, 0)
	if err != nil {
		return refused(ReasonStage, "the stage cannot be written: %v", err)
	}
	defer unix.Close(dfd)
	names, err := w.list(sfd, rel)
	for _, n := range names {
		if err != nil {
			break
		}
		err = w.copy(sfd, n, rel+"/"+n, dfd, n, depth+1, false)
	}
	return err
}

// copyFile copies the plain file looked at as st, counting its bytes as they are read.
func (w *walk) copyFile(dir int, name, rel string, dst int, as string, st *unix.Stat_t) error {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return changed(rel, err)
	}
	src := os.NewFile(uintptr(fd), rel)
	defer src.Close()
	if err := sameAs(fd, st, rel); err != nil {
		return err
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		return refused(ReasonUnreadable, "%q cannot be read: %v", rel, err)
	}
	perm := uint32(0o644)
	if uint32(st.Mode)&0o111 != 0 {
		perm = 0o755
	}
	ofd, err := unix.Openat(dst, as, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
	if err != nil {
		return refused(ReasonStage, "the stage cannot be written: %v", err)
	}
	out := os.NewFile(uintptr(ofd), as)
	defer out.Close()
	n, err := io.Copy(out, io.LimitReader(src, maxBytes-w.bytes+1))
	w.bytes += n
	switch {
	case w.bytes > maxBytes:
		return refused(ReasonLimit, "it holds more than %d bytes", maxBytes)
	case err != nil:
		return refused(ReasonUnreadable, "%q cannot be read: %v", rel, err)
	case now().After(w.until):
		return refused(ReasonDeadline, "reading it took longer than %s", deadline)
	}
	return nil
}

// sameAs refuses a handle that is not the plain file or folder looked at as st.
func sameAs(fd int, st *unix.Stat_t, rel string) error {
	var got unix.Stat_t
	if err := unix.Fstat(fd, &got); err != nil {
		return refused(ReasonUnreadable, "%q cannot be read: %v", rel, err)
	}
	if got.Dev != st.Dev || got.Ino != st.Ino || got.Mode&unix.S_IFMT != st.Mode&unix.S_IFMT {
		return refused(ReasonChanged, "%q changed while it was read", rel)
	}
	return nil
}

// changed is the refusal for an open that failed after the look: a link or something else put in its place.
func changed(rel string, err error) error {
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ENOENT) {
		return refused(ReasonChanged, "%q changed while it was read", rel)
	}
	return refused(ReasonUnreadable, "%q cannot be opened: %v", rel, err)
}

// list is the names in the folder fd, sorted, read in batches so a folder past the bound costs no more than it.
func (w *walk) list(fd int, rel string) ([]string, error) {
	dup, err := unix.Dup(fd)
	if err != nil {
		return nil, refused(ReasonUnreadable, "%q cannot be listed: %v", rel, err)
	}
	f := os.NewFile(uintptr(dup), rel)
	defer f.Close()
	var names []string
	for {
		batch, err := f.Readdirnames(256)
		names = append(names, batch...)
		if w.entries+len(names) > maxEntries {
			return nil, refused(ReasonLimit, "it has more than %d files and folders", maxEntries)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, refused(ReasonUnreadable, "%q cannot be listed: %v", rel, err)
		}
	}
	slices.Sort(names)
	return names, nil
}

// openPath opens the folder rel (slash-separated) under at, one name at a time, following no link.
func openPath(at int, rel string) (int, error) {
	fd := at
	for _, n := range strings.Split(rel, "/") {
		next, err := unix.Openat(fd, n, dirFlags, 0)
		if fd != at {
			_ = unix.Close(fd)
		}
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}
