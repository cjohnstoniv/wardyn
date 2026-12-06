// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gitpack

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// modeTree and modeFormat are git's S_ISDIR: git MASKS the format bits, so
// "040000", "40001", "40644" and "47777" are all directories — matching the
// string "40000" or the whole number would miss that.
const (
	modeTree    = 0o040000
	modeRegular = 0o100000
	modeFormat  = 0o170000
)

// IsExecutable reports whether mode is a regular file git checks out
// executable: like modeTree, git masks the format bits, and any user-execute
// bit makes the checkout 0755, so "100775" and "100700" are executables too.
func IsExecutable(mode string) bool {
	m, err := strconv.ParseUint(mode, 8, 32)
	return err == nil && m&modeFormat == modeRegular && m&0o100 != 0
}

// ModeUncarried is the Mode of a Change that stands for a directory whose tree
// object the pack does not hold. No other Change carries a directory mode: a
// directory the pack does carry is reported as the entries beneath it.
const ModeUncarried = "40000"

// ModeAbsent is the BaseMode of a Change whose path the carried parent tree
// has no entry for: the push adds it.
const ModeAbsent = "0"

// Opaque reports whether a checkout may hold paths beneath c.Path that no
// Change names (an uncarried directory, symlink, or submodule). A rule about
// a path beneath an opaque entry must treat it as matched, not absent.
func (c Change) Opaque() bool {
	m, err := strconv.ParseUint(c.Mode, 8, 32)
	return err != nil || m&modeFormat != modeRegular
}

// treeEntry is one entry of a tree object: a mode, a name and the object id of
// what the name points at.
type treeEntry struct{ mode, name, oid string }

// isTree masks the parsed mode, never the spelling. parseTree has already
// rejected a mode that is not octal.
func (e treeEntry) isTree() bool {
	m, err := strconv.ParseUint(e.mode, 8, 32)
	return err == nil && m&modeFormat == modeTree
}

// parseTree reads a tree object: "<mode> <name>\0<object-id>" repeated. The
// name checks are not decoration: a slash or "." segment would let a
// crafted tree describe a path other than the one it occupies.
//
// The entries are counted before any is allocated, so a tree over limit is
// refused without materialising it; a malformed tail ends the count and is
// named by the parse below.
func parseTree(data []byte, hashLen, limit int) ([]treeEntry, error) {
	n := 0
	for rest := data; len(rest) > 0; n++ {
		nul := bytes.IndexByte(rest, 0)
		if nul < 0 || len(rest) < nul+1+hashLen {
			break
		}
		rest = rest[nul+1+hashLen:]
	}
	if n > limit {
		return nil, fmt.Errorf("%w: the push walks more than %d tree entries", ErrTooLarge, maxTreeNodes)
	}
	out := make([]treeEntry, 0, n)
	for len(data) > 0 {
		sp := bytes.IndexByte(data, ' ')
		if sp <= 0 {
			return nil, fmt.Errorf("gitpack: tree entry has no mode")
		}
		mode := string(data[:sp])
		rest := data[sp+1:]
		nul := bytes.IndexByte(rest, 0)
		if nul < 0 {
			return nil, fmt.Errorf("gitpack: tree entry %q has no name terminator", mode)
		}
		name := string(rest[:nul])
		rest = rest[nul+1:]
		if len(rest) < hashLen {
			return nil, fmt.Errorf("gitpack: tree entry %q is truncated at its object id", name)
		}
		if err := checkEntry(mode, name); err != nil {
			return nil, err
		}
		out = append(out, treeEntry{mode: mode, name: name, oid: hex.EncodeToString(rest[:hashLen])})
		data = rest[hashLen:]
	}
	return out, nil
}

func checkEntry(mode, name string) error {
	if _, err := strconv.ParseUint(mode, 8, 32); err != nil || mode == "" || len(mode) > 6 {
		return fmt.Errorf("gitpack: tree entry has a mode of %q", mode)
	}
	if len(name) > maxEntryNameBytes {
		return fmt.Errorf("%w: a tree entry name is longer than %d bytes", ErrTooLarge, maxEntryNameBytes)
	}
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("gitpack: tree entry names a path component of %q", name)
	}
	return nil
}

// tree returns the entries of the tree oid names, refusing one with more than
// limit. ok is false when the pack does not carry that tree, which means the
// receiving side already stores it.
func (i *index) tree(oid string, limit int) (entries []treeEntry, ok bool, err error) {
	o, held := i.byOID[oid]
	if !held {
		return nil, false, nil
	}
	if o.typ != objTree {
		return nil, false, fmt.Errorf("gitpack: %s is a %s where a tree was expected", oid, o.typ.label())
	}
	entries, err = parseTree(o.data, i.format.size, limit)
	return entries, err == nil, err
}

// commitInfo is the part of a commit object this package reads.
type commitInfo struct {
	tree    string
	parents []string
}

// parseCommit reads the headers of a commit object, to the first blank
// line. A second "tree" line or a late "parent" line is a header git never
// sees, so such a commit is refused rather than reconciled.
func parseCommit(data []byte, hashLen int) (commitInfo, error) {
	var c commitInfo
	inParentBlock := true
	for head := headersOf(data); len(head) > 0; {
		var line []byte
		line, head, _ = bytes.Cut(head, []byte("\n"))
		key, raw, found := bytes.Cut(line, []byte(" "))
		switch {
		case !found:
			inParentBlock = false
			continue
		case string(key) == "tree":
			if c.tree != "" {
				return commitInfo{}, fmt.Errorf("%w: the commit object carries more than one tree header",
					ErrUninspectable)
			}
		case string(key) == "parent":
			if !inParentBlock {
				return commitInfo{}, fmt.Errorf("%w: the commit object carries a parent header git would not read",
					ErrUninspectable)
			}
			if len(c.parents) == maxCommitParents {
				return commitInfo{}, ErrTooManyParents
			}
		default:
			inParentBlock = false
			continue
		}
		if len(raw) != hashLen*2 || !isOIDHex(string(raw)) { // the length first: one header line may be megabytes
			return commitInfo{}, fmt.Errorf("gitpack: commit header %q is not an object id of this format", line[:min(len(line), 160)])
		}
		val := strings.ToLower(string(raw))
		if string(key) == "tree" {
			c.tree = val
		} else {
			c.parents = append(c.parents, val)
		}
	}
	if c.tree == "" {
		return commitInfo{}, fmt.Errorf("gitpack: commit object has no tree header")
	}
	return c, nil
}

// tagTarget is the object id an annotated tag points at.
func tagTarget(data []byte, hashLen int) (string, bool) {
	for head := headersOf(data); len(head) > 0; {
		var line []byte
		line, head, _ = bytes.Cut(head, []byte("\n"))
		if raw, ok := bytes.CutPrefix(line, []byte("object ")); ok {
			if len(raw) != hashLen*2 || !isOIDHex(string(raw)) { // the length first, as in parseCommit
				return "", false
			}
			return strings.ToLower(string(raw)), true
		}
	}
	return "", false
}

// headersOf is the object's headers, to the first blank line, as a view of data: one object may be
// 32 MiB of short lines, so its readers walk them in place rather than copying or splitting them first.
func headersOf(data []byte) []byte {
	head, _, _ := bytes.Cut(data, []byte("\n\n"))
	return head
}

// peelResult says how peel ended.
type peelResult int

const (
	peeled     peelResult = iota // a commit in the pack
	peelAbsent                   // an object on the way is not in the pack
	peelOther                    // present, but not readable as a commit
)

// peel follows tag objects down to the commit they name, and reports whether
// that commit is in the pack. Only an object the pack lacks is peelAbsent; a
// wrong type, a malformed tag or too long a chain is peelOther.
func (i *index) peel(oid string) (string, peelResult) {
	for range maxPeel {
		o, ok := i.byOID[oid]
		if !ok {
			return "", peelAbsent
		}
		if o.typ == objCommit {
			return oid, peeled
		}
		if o.typ != objTag {
			return "", peelOther
		}
		if oid, ok = tagTarget(o.data, i.format.size); !ok {
			return "", peelOther
		}
	}
	return "", peelOther
}

// coverCommands refuses a request whose ref updates the pack does not
// account for (a push creating a ref at an object the receiving side already
// holds sends an empty pack, so nothing was read about what it now points at).
// A target the pack lacks is gathered across every command into one
// MissingObjectError; a target that is there but not a commit is refused at once.
func (i *index) coverCommands(cmds []Command) error {
	var missing []string
	for _, c := range cmds {
		if isZeroOID(c.New) {
			continue
		}
		switch _, r := i.peel(c.New); r {
		case peelAbsent:
			missing = append(missing, c.Ref)
		case peelOther:
			return fmt.Errorf("%w: %s is set to %s, which the pack does not carry as a commit",
				ErrUninspectable, c.Ref, c.New)
		}
	}
	if len(missing) > 0 {
		return &MissingObjectError{Refs: missing}
	}
	return nil
}

// changes is the union of what every commit in the pack introduces, and the
// commits it builds on. Every commit is walked, not only the ones the
// commands name, in object-id order so the same pack always produces the
// same answer.
func (i *index) changes(held map[string]bool) ([]Change, []string, error) {
	w := newWalker(i)
	w.held = held
	for _, oid := range slices.Sorted(maps.Keys(i.byOID)) {
		if i.byOID[oid].typ != objCommit || held[oid] {
			continue
		}
		c, err := parseCommit(i.byOID[oid].data, i.format.size)
		if err != nil {
			return nil, nil, err
		}
		if err := w.introduced(c); err != nil {
			return nil, nil, err
		}
	}
	slices.SortFunc(w.out, func(a, b Change) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Mode, b.Mode),
			cmp.Compare(a.size, b.size), strings.Compare(a.OID, b.OID))
	})
	return w.out, slices.Sorted(maps.Keys(w.bases)), nil
}

// Settle is the same answer with the history the receiving side already
// holds taken out. held reports whether one commit the pack carries is
// already in trusted history; a held commit introduces nothing, and a
// commit built on one is diffed against it and joins Bases. held is asked as
// little as possible, and a commit once found new is never taken as held.
func (r Result) Settle(held func(commit string) (bool, error)) (Result, error) {
	if r.idx == nil {
		return r, nil
	}
	var commits []string
	down, up := map[string][]string{}, map[string][]string{} // carried parents, carried children
	for _, oid := range slices.Sorted(maps.Keys(r.idx.byOID)) {
		if r.idx.byOID[oid].typ != objCommit {
			continue
		}
		c, err := parseCommit(r.idx.byOID[oid].data, r.idx.format.size)
		if err != nil {
			return Result{}, err
		}
		commits = append(commits, oid)
		for _, p := range c.parents {
			if o, ok := r.idx.byOID[p]; ok && o.typ == objCommit {
				down[oid] = append(down[oid], p)
				up[p] = append(up[p], oid)
			}
		}
	}
	isHeld := map[string]bool{} // an entry is a commit classified: held, or new
	spread := func(from string, v bool, next map[string][]string) {
		for stack := []string{from}; len(stack) > 0; {
			c := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if was, ok := isHeld[c]; ok && (!was || v) {
				continue
			}
			isHeld[c] = v
			stack = append(stack, next[c]...)
		}
	}
	ask := func(c string) (bool, error) {
		if v, ok := isHeld[c]; ok {
			return v, nil
		}
		v, err := held(c)
		if err != nil {
			return false, err
		}
		if v {
			spread(c, true, down)
		} else {
			spread(c, false, up)
		}
		return isHeld[c], nil
	}
	var tips []string
	for _, c := range commits {
		if len(up[c]) == 0 {
			tips = append(tips, c)
			isHeld[c] = false
		}
	}
	for _, c := range commits {
		if len(down[c]) == 0 {
			if _, err := ask(c); err != nil {
				return Result{}, err
			}
		}
	}
	walked := map[string]bool{}
	for queue := tips; len(queue) > 0; queue = queue[1:] {
		if walked[queue[0]] {
			continue
		}
		walked[queue[0]] = true
		for _, p := range down[queue[0]] {
			v, err := ask(p)
			if err != nil {
				return Result{}, err
			}
			if !v {
				queue = append(queue, p)
			}
		}
	}
	out := r
	var err error
	if out.Changes, out.Bases, err = r.idx.changes(isHeld); err != nil {
		return Result{}, err
	}
	return out, nil
}

// maxAncestrySteps bounds the parent edges Reaches follows for one push, every
// command's walk together, so many refs over one wide history cannot make the
// walk cost a pass each. Past it the answer is cut short, which a caller reads
// as unproved. A var so a test can shrink it.
var maxAncestrySteps = 1_000_000

// Reaches says, for each of r.Commands in order, which commit ids the history of
// its new value names through the commits the pack carries: the commit it sets
// (an annotated tag is peeled), each carried commit reached parent by parent,
// and every parent id those commits name, carried or not. A commit's parents are
// part of the bytes its id is computed over, so a named id is in that history.
// One not named is unproved, not disproved: the walk stops at a commit the pack
// does not carry. A delete names nothing. whole is false when the walks together
// passed maxAncestrySteps and stopped, so a set may be short.
func (r Result) Reaches() (named []map[string]bool, whole bool) {
	named = make([]map[string]bool, len(r.Commands))
	parents := map[string][]string{}
	if r.idx != nil {
		for oid, o := range r.idx.byOID {
			if o.typ != objCommit {
				continue
			}
			// Inspect refuses a pack holding a commit that does not parse.
			if c, err := parseCommit(o.data, r.idx.format.size); err == nil {
				parents[oid] = c.parents
			}
		}
	}
	steps := 0
	for i, cmd := range r.Commands {
		named[i] = map[string]bool{}
		if r.idx == nil || isZeroOID(cmd.New) {
			continue
		}
		tip, how := r.idx.peel(cmd.New)
		if how != peeled {
			continue
		}
		for stack := []string{tip}; len(stack) > 0; {
			oid := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if named[i][oid] {
				continue
			}
			named[i][oid] = true
			if steps += len(parents[oid]); steps > maxAncestrySteps {
				return named, false
			}
			stack = append(stack, parents[oid]...)
		}
	}
	return named, true
}

// walker accumulates one pack's change set, deduplicated on the whole entry:
// the same path at two modes is two answers, because a rule about executables
// must see the executable one.
type walker struct {
	idx  *index
	seen map[Change]int
	// walked is every (prefix, tree) pair already expanded — trees are a DAG,
	// and this memo bounds the width maxTreeDepth does not.
	walked map[string]bool
	// diffed is every (prefix, old tree, new tree) comparison already made,
	// a skip exact for the same reason (a merge otherwise re-compares every
	// directory each parent already compared, #254).
	diffed map[string]bool
	// nodes counts the tree ENTRIES walked, against maxTreeNodes, charged
	// per entry since every entry costs a lookup regardless of expansion.
	nodes int
	// pathBytes counts the path text kept (reported paths and memo keys),
	// against maxPathBytes.
	pathBytes int
	out       []Change
	// bases are the parents the pack's commits name and the pack does not
	// carry, or that held marks (Result.Bases).
	bases map[string]bool
	held  map[string]bool
}

func newWalker(i *index) *walker {
	return &walker{idx: i, seen: map[Change]int{}, walked: map[string]bool{}, diffed: map[string]bool{},
		bases: map[string]bool{}}
}

// charge accounts for n tree entries about to be walked.
func (w *walker) charge(n int) error {
	if w.nodes += n; w.nodes > maxTreeNodes {
		return fmt.Errorf("%w: the push walks more than %d tree entries", ErrTooLarge, maxTreeNodes)
	}
	return nil
}

// tree is idx.tree held to the entries the walk has left.
func (w *walker) tree(oid string) ([]treeEntry, bool, error) {
	return w.idx.tree(oid, maxTreeNodes-w.nodes)
}

// keep accounts for n bytes of path text the walk is about to keep.
func (w *walker) keep(n int) error {
	if w.pathBytes += n; w.pathBytes > maxPathBytes {
		return fmt.Errorf("%w: the push's paths come to more than %d bytes", ErrTooLarge, maxPathBytes)
	}
	return nil
}

// introduced reports what one commit brings in: a diff against every parent
// the pack carries, or the commit's whole tree when it carries none
// (over-reporting is the direction to err in).
func (w *walker) introduced(c commitInfo) error {
	diffed := false
	for _, p := range c.parents {
		o, ok := w.idx.byOID[p]
		if !ok || w.held[p] {
			w.bases[p] = true
		}
		if !ok || o.typ != objCommit {
			continue
		}
		parent, err := parseCommit(o.data, w.idx.format.size)
		if err != nil {
			return err
		}
		if err := w.diff("", parent.tree, c.tree, 0); err != nil {
			return err
		}
		diffed = true
	}
	if diffed {
		return nil
	}
	return w.walk("", c.tree, 0, "")
}

// diff reports the entries the new tree adds or changes. Removals are not
// reported: a sometimes-richer answer is worse than one that always means
// the same thing.
func (w *walker) diff(prefix, oldOID, newOID string, depth int) error {
	if oldOID == newOID {
		return nil
	}
	key := prefix + "\x00" + oldOID + "\x00" + newOID
	if w.diffed[key] {
		return nil
	}
	if err := w.keep(len(key)); err != nil {
		return err
	}
	w.diffed[key] = true
	if depth > maxTreeDepth {
		return ErrTooDeep
	}
	next, ok, err := w.tree(newOID)
	if err != nil {
		return err
	}
	if !ok {
		return w.uncarried(prefix, newOID)
	}
	prev, ok, err := w.tree(oldOID)
	if err != nil {
		return err
	}
	if !ok {
		return w.walkEntries(prefix, next, depth, "")
	}
	if err := w.charge(len(prev) + len(next)); err != nil {
		return err
	}
	was := make(map[string]treeEntry, len(prev))
	for _, e := range prev {
		was[e.name] = e
	}
	for _, e := range next {
		before, existed := was[e.name]
		if existed && before.mode == e.mode && before.oid == e.oid {
			continue
		}
		path := prefix + e.name
		base := ModeAbsent
		if existed {
			base = before.mode
		}
		switch {
		case !e.isTree():
			err = w.leaf(path, e, base)
		case existed && before.isTree():
			err = w.diff(path+"/", before.oid, e.oid, depth+1)
		default:
			err = w.walk(path+"/", e.oid, depth+1, ModeAbsent)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// walk reports every entry under one tree. A subtree the pack does not carry is
// reported as one opaque entry at its own path: see the package comment. base
// is every entry's BaseMode: ModeAbsent beneath a directory the carried parent
// lacks, "" when no carried parent says. The memo stays keyed on the tree alone,
// so a tree reached twice keeps the base of the walk that reached it first.
// Neither base a walk carries is executable, so a skipped walk never lets an
// executable pass from the pack alone: at worst it is left for the forge.
func (w *walker) walk(prefix, oid string, depth int, base string) error {
	key := prefix + "\x00" + oid
	if w.walked[key] {
		return nil
	}
	entries, ok, err := w.tree(oid)
	if err != nil {
		return err
	}
	if !ok {
		return w.uncarried(prefix, oid)
	}
	if err := w.keep(len(key)); err != nil {
		return err
	}
	w.walked[key] = true
	return w.walkEntries(prefix, entries, depth, base)
}

func (w *walker) walkEntries(prefix string, entries []treeEntry, depth int, base string) error {
	if depth > maxTreeDepth {
		return ErrTooDeep
	}
	if err := w.charge(len(entries)); err != nil {
		return err
	}
	for _, e := range entries {
		path := prefix + e.name
		var err error
		if e.isTree() {
			err = w.walk(path+"/", e.oid, depth+1, base)
		} else {
			err = w.leaf(path, e, base)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *walker) leaf(path string, e treeEntry, base string) error {
	return w.record(Change{Path: path, Mode: e.mode, size: w.idx.blobSize(e.oid), OID: e.oid, BaseMode: base})
}

// uncarried reports a directory whose tree object the pack does not hold, as
// an opaque entry at its own path (root ""), never skipped.
func (w *walker) uncarried(prefix, oid string) error {
	return w.record(Change{Path: strings.TrimSuffix(prefix, "/"), Mode: ModeUncarried, size: -1, OID: oid})
}

func (w *walker) record(c Change) error {
	key := c
	key.BaseMode = ""
	if i, ok := w.seen[key]; ok {
		w.out[i].BaseMode = newerBase(w.out[i].BaseMode, c.BaseMode)
		return nil
	}
	if len(w.out) >= maxChanges {
		return fmt.Errorf("%w: the push touches more than %d paths", ErrTooLarge, maxChanges)
	}
	if err := w.keep(len(c.Path)); err != nil {
		return err
	}
	w.seen[key] = len(w.out)
	w.out = append(w.out, c)
	return nil
}

// newerBase is the BaseMode one entry keeps when two parents report it: a
// known base other than an executable mode wins (against that
// parent the entry is new), then an unknown one, so a rule about new
// executables errs towards refusing.
func newerBase(a, b string) string {
	switch {
	case a == b:
		return a
	case a != "" && !IsExecutable(a):
		return a
	case b != "" && !IsExecutable(b):
		return b
	}
	return ""
}
