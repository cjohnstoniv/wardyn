// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package gitpack answers one question about a buffered git-receive-pack
// request: which paths would this push change, with what file modes and
// sizes? It is a pure library: no sockets, no config, no fetching the base
// objects a thin pack refers to — a push is judged from its own bytes only.
// Enforcement belongs to the caller.
//
// The answer is deliberately one-sided the safe way: a new commit with no
// pre-image in the pack has its whole tree enumerated and OVER-reports
// (over-reporting is safe for a deny rule, under-reporting is not); an
// uncarried directory is reported as one opaque entry, never skipped;
// Result.Settle removes commits the caller says the receiver already holds;
// and a removal is invisible, since this package reports what a push
// INTRODUCES, not what it takes away.
//
// Everything else that would make the answer a guess is a refusal:
// ErrUninspectable for a pack missing what an answer needs (a thin pack's
// delta bases); ErrTooLarge for a pack that costs more than the ceilings
// below allow; a plain error for a malformed or hostile one.
//
// Ceilings bound one inspection's heap beyond the buffered body to about 296
// MiB total (maxInflatedBytes + per-object bookkeeping + maxChanges +
// maxPathBytes of path text). How many inspections run at once is the
// caller's to cap.
package gitpack

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"
)

// maxPathBytes bounds the path text one walk keeps: every reported path and
// every memo key. maxTreeNodes counts entries, not bytes, and long names
// repeated down a DAG make each path long. Each change is charged twice (its
// path and its memo key), so maxChanges (200,000) changes with 160-byte paths
// fit with room to spare (200,000 x 320 B = 61 MiB). A var only so a test of
// another ceiling can move it out of the way.
var maxPathBytes = 64 << 20

// The ceilings. A hostile push is a small compressed body that asks for an
// enormous amount of memory, so every one of these is a hard refusal rather
// than a best effort. The caller caps the BODY it buffers (64 MiB); these
// cap what that body may expand into once inflated.
const (
	// maxCommandSection bounds the pkt-line command section, matching the
	// git broker's own ceiling on the same bytes.
	maxCommandSection = 64 << 10
	// maxObjects bounds the object count the pack header claims. Real pushes
	// sit far below it (#250).
	maxObjects = 200_000
	// maxObjectBytes bounds one inflated object, and with it one delta result.
	maxObjectBytes = 32 << 20
	// maxInflatedBytes bounds every inflated object together, since a 64 MiB
	// pack of pathologically compressible content would otherwise inflate to
	// gigabytes.
	maxInflatedBytes = 128 << 20
	// maxChanges bounds the reported change set, which whole-tree enumeration
	// can make much larger than the number of edited files.
	maxChanges = 200_000
	// maxTreeDepth bounds directory nesting; a pack claiming otherwise is
	// trying to exhaust the stack.
	maxTreeDepth = 64
	// maxTreeNodes bounds tree ENTRIES walked (maxTreeDepth doesn't: a DAG of
	// d levels x b entries describes b^d paths in a few KB). One tree is held
	// to it as it is parsed, before its entries are allocated past it.
	maxTreeNodes = 1_000_000
	// maxEntryNameBytes bounds one tree entry's name; filesystems stop at 255.
	maxEntryNameBytes = 4096
	// maxPeel bounds tag-to-tag chasing when a push updates a tag ref.
	maxPeel = 8
	// maxCommitParents bounds one commit's parent headers: every one is kept, and one 32 MiB commit
	// holds about 700,000 of them.
	maxCommitParents = 1024
	// maxVarintBytes bounds the length of a pack's variable-length integers.
	maxVarintBytes = 10
)

// ErrUninspectable reports that the request is well formed but does not
// carry what an answer would need. A first-class result, not a failure: an
// agent image cloning shallow makes a push whose bases live on the remote ordinary.
var ErrUninspectable = errors.New("gitpack: the push cannot be inspected from its own bytes")

// MissingObjectError is the ErrUninspectable answer for refs whose target
// object the request does not carry: a tip, or the object an annotated tag
// peels to, that is absent from the pack, or any updated ref when there is no
// pack at all. A push can miss one target and carry another, so it names every
// ref that misses. It is not set for a target that is present but cannot be
// read as a commit (wrong type, malformed tag, peel limit).
type MissingObjectError struct {
	Refs []string
	// Commands is set only when the request carries no object at all (no
	// pack, or a pack of none): the push adds nothing, and every ref it sets
	// names an object the receiving side must already hold. A caller that can
	// show the forge holds each one may read the push as carrying no content.
	Commands []Command
}

func (e *MissingObjectError) Error() string {
	return fmt.Sprintf("%v: the request does not carry the object these refs point to: %s",
		ErrUninspectable, strings.Join(e.Refs, ", "))
}

// Is makes the error an ErrUninspectable.
func (e *MissingObjectError) Is(target error) bool { return target == ErrUninspectable }

// ErrTooLarge reports that the request carries everything an answer needs
// but costs more than one of this package's ceilings allows; the fix is on
// the sender's side, push fewer commits at a time.
var ErrTooLarge = errors.New("gitpack: the push exceeds an inspection ceiling")

// ErrTooDeep is the ErrTooLarge for trees nested deeper than maxTreeDepth: a ceiling like the
// others, whose remedy is a flatter tree rather than fewer commits.
var ErrTooDeep = fmt.Errorf("%w: trees nested deeper than %d", ErrTooLarge, maxTreeDepth)

// ErrTooManyParents is the ErrTooLarge for a commit with more than maxCommitParents parents, whose
// remedy is a merge of fewer branches rather than fewer commits.
var ErrTooManyParents = fmt.Errorf("%w: a commit with more than %d parents", ErrTooLarge, maxCommitParents)

// Change is one path a push introduces, at the mode and size the pushed tree
// gives it.
type Change struct {
	// Path is slash-separated and relative to the repository root; "" only
	// for an uncarried root tree.
	Path string
	// Mode is the tree entry's mode verbatim ("100644", "100755" executable,
	// "120000" symlink, "160000" submodule pointer); ModeUncarried for an
	// uncarried directory.
	Mode string
	// size is the blob's size in bytes, or -1 when unknown. Kept unexported
	// since -1 would pass an "is this under the limit" test by accident;
	// read it through Size or Within instead.
	size int64
	// OID is the object id the tree entry names: an entry whose mode and OID
	// match the same path in a commit the push builds on is unchanged.
	OID string
	// BaseMode is the mode the same path has in the parent tree this entry
	// was diffed against, set only when the pack carries that tree: ModeAbsent
	// when the parent has no entry there, "" when no carried parent says (the
	// commit's whole tree was walked, or the parent's tree is not carried).
	// It is not part of an entry's identity: the same entry reached against
	// two parents is one Change, holding the base that makes it newest.
	BaseMode string
}

// Carried reports whether the pack holds the object c names; one it does not
// is content the receiving side already stores.
func (c Change) Carried() bool { return c.size >= 0 }

// Size is the blob's size in bytes, and false when unknown. Returns a pair so
// a comparison against a limit doesn't compile until the caller decides what
// unknown means.
func (c Change) Size() (int64, bool) { return c.size, c.size >= 0 }

// Within reports whether c's blob is known to be at most limit bytes; an
// unknown size is never within.
func (c Change) Within(limit int64) bool {
	n, known := c.Size()
	return known && n <= limit
}

// Command is one ref update from the request's command section.
type Command struct {
	// Old and New are object ids in the request's object format; New is all
	// zeros when the command deletes the ref.
	Old, New string
	Ref      string
}

// Result is what one receive-pack request would change.
type Result struct {
	// ObjectFormat is "sha1" or "sha256", as the capability list declared.
	ObjectFormat string
	// Commands are the ref updates, in wire order.
	Commands []Command
	// Changes are the paths the push introduces, sorted and deduplicated.
	Changes []Change
	// Bases are the commits the push builds on: every parent a pack commit
	// names that the pack doesn't carry, sorted and deduplicated. TRUST
	// BOUNDARY: a commit may name ANY object id as its parent, so a caller
	// must establish for itself that a base belongs to trusted history. The
	// pack may also carry commits outside every command's history, and their
	// parents are here too: Reaches says which ids each command's new value builds on.
	Bases []string

	// idx is the parsed pack, kept so Settle can answer again without
	// reading the body twice.
	idx *index
}

// objectType is a pack object's wire type.
type objectType byte

const (
	objCommit   objectType = 1
	objTree     objectType = 2
	objBlob     objectType = 3
	objTag      objectType = 4
	objOfsDelta objectType = 6
	objRefDelta objectType = 7
)

// label is the type's name as it appears in the bytes an object id hashes over.
func (t objectType) label() string {
	switch t {
	case objCommit:
		return "commit"
	case objTree:
		return "tree"
	case objBlob:
		return "blob"
	case objTag:
		return "tag"
	}
	return ""
}

// hashFormat is one object-id format: everything measured in object ids in a
// pack (ref deltas, tree entries, commit headers) is this wide.
type hashFormat struct {
	name string
	size int
	new  func() hash.Hash
}

var (
	sha1Format   = hashFormat{name: "sha1", size: sha1.Size, new: sha1.New}
	sha256Format = hashFormat{name: "sha256", size: sha256.Size, new: sha256.New}
)

// Inspect reads a buffered git-receive-pack request body (pkt-line command
// section, then packfile) and reports what the push would change. The
// caller must have bounded the body before buffering it.
//
// On any error the Result is empty: a partial answer read as a whole one is
// the failure this package exists to avoid.
func Inspect(body []byte) (Result, error) {
	cmds, caps, rest, err := readCommandSection(body)
	if err != nil {
		return Result{}, err
	}
	format, err := objectFormat(caps)
	if err != nil {
		return Result{}, err
	}
	if slices.Contains(strings.Fields(caps), "push-options") {
		if rest, err = skipPktSection(rest); err != nil {
			return Result{}, fmt.Errorf("gitpack: push-options section: %w", err)
		}
	}
	for _, c := range cmds {
		if len(c.Old) != format.size*2 || len(c.New) != format.size*2 {
			return Result{}, fmt.Errorf("gitpack: command for %q has an object id that is not %d hex digits, the width of %s", c.Ref, format.size*2, format.name)
		}
	}
	res := Result{ObjectFormat: format.name, Commands: cmds}
	if len(rest) == 0 {
		// No pack at all: fine for a delete-only push, a refusal otherwise.
		var missing []string
		for _, c := range cmds {
			if !isZeroOID(c.New) {
				missing = append(missing, c.Ref)
			}
		}
		if len(missing) > 0 {
			return Result{}, &MissingObjectError{Refs: missing, Commands: cmds}
		}
		return res, nil
	}
	idx, err := parsePack(rest, format)
	if err != nil {
		return Result{}, err
	}
	if err := idx.coverCommands(cmds); err != nil {
		var m *MissingObjectError
		if errors.As(err, &m) && len(idx.byOID) == 0 {
			m.Commands = cmds
		}
		return Result{}, err
	}
	if res.Changes, res.Bases, err = idx.changes(nil); err != nil {
		return Result{}, err
	}
	res.idx = idx
	return res, nil
}

// readCommandSection consumes the pkt-line command section (every ref update
// through the flush-pkt) and returns the commands, the capability list the
// FIRST command carries, and the bytes that follow. Each pkt-line opens with
// four hex length digits counting themselves; "0000" is the flush-pkt;
// optional "shallow <oid>" lines may precede the commands. Anything else is
// refused, not skipped.
func readCommandSection(body []byte) (cmds []Command, caps string, rest []byte, err error) {
	for read := 0; ; {
		if len(body) < 4 {
			return nil, "", nil, errors.New("gitpack: truncated pkt-line length")
		}
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			return nil, "", nil, fmt.Errorf("gitpack: malformed pkt-line length %q", body[:4])
		}
		if n == 0 {
			return cmds, caps, body[4:], nil
		}
		if n < 5 || int(n) > len(body) {
			return nil, "", nil, fmt.Errorf("gitpack: unexpected pkt-line length %d in the command section", n)
		}
		if read += int(n); read > maxCommandSection {
			return nil, "", nil, fmt.Errorf("gitpack: command section exceeds %d bytes", maxCommandSection)
		}
		line := string(body[4:n])
		body = body[n:]
		if caps == "" && len(cmds) == 0 {
			if payload, c, found := strings.Cut(line, "\x00"); found {
				line, caps = payload, strings.TrimSuffix(c, "\n")
			}
		}
		cmd, skip, err := parseCommand(strings.TrimSuffix(line, "\n"))
		if err != nil {
			return nil, "", nil, err
		}
		if !skip {
			cmds = append(cmds, cmd)
		}
	}
}

// parseCommand reads one command-section line: "<old-oid> SP <new-oid> SP
// <refname>", or a "shallow <oid>" line, which updates nothing.
func parseCommand(line string) (cmd Command, skip bool, err error) {
	if strings.HasPrefix(line, "shallow ") {
		return Command{}, true, nil
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 || parts[2] == "" || !isOIDHex(parts[0]) || !isOIDHex(parts[1]) {
		return Command{}, false, fmt.Errorf("gitpack: unsupported receive-pack command %q", line)
	}
	return Command{Old: strings.ToLower(parts[0]), New: strings.ToLower(parts[1]), Ref: parts[2]}, false, nil
}

// skipPktSection consumes one flush-terminated pkt-line section and returns
// what follows. `git push -o` puts such a section between the commands and
// the pack; reading it as pack bytes would refuse a legitimate push.
func skipPktSection(body []byte) ([]byte, error) {
	for read := 0; ; {
		if len(body) < 4 {
			return nil, errors.New("truncated pkt-line length")
		}
		n, err := strconv.ParseUint(string(body[:4]), 16, 16)
		if err != nil {
			return nil, fmt.Errorf("malformed pkt-line length %q", body[:4])
		}
		if n == 0 {
			return body[4:], nil
		}
		if n < 5 || int(n) > len(body) {
			return nil, fmt.Errorf("unexpected pkt-line length %d", n)
		}
		if read += int(n); read > maxCommandSection {
			return nil, fmt.Errorf("section exceeds %d bytes", maxCommandSection)
		}
		body = body[n:]
	}
}

// objectFormat reads the object-id format out of the capability list. An
// absent capability means sha1; an unrecognized one is refused rather than
// guessed, since guessing the width misreads every object id.
func objectFormat(caps string) (hashFormat, error) {
	for _, c := range strings.Fields(caps) {
		v, ok := strings.CutPrefix(c, "object-format=")
		if !ok {
			continue
		}
		switch v {
		case sha1Format.name:
			return sha1Format, nil
		case sha256Format.name:
			return sha256Format, nil
		default:
			return hashFormat{}, fmt.Errorf("gitpack: unsupported object-format %q", v)
		}
	}
	return sha1Format, nil
}

// object is one resolved pack object: its type, its inflated size, and its
// inflated bytes, which a blob gives up once the pack is parsed (dropBlobContent).
type object struct {
	typ  objectType
	size int64
	data []byte
}

// index is every object a pack carries, keyed by the object id computed from its
// own bytes rather than by anything the pack asserted.
type index struct {
	format hashFormat
	byOID  map[string]object
}

func newIndex(format hashFormat) *index {
	return &index{format: format, byOID: map[string]object{}}
}

// put hashes an object the way git does — "<type> <length>\0" then the bytes —
// and files it under the id that produces.
func (i *index) put(typ objectType, data []byte) string {
	h := i.format.new()
	fmt.Fprintf(h, "%s %d", typ.label(), len(data))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(data)
	oid := hex.EncodeToString(h.Sum(nil))
	if _, dup := i.byOID[oid]; !dup {
		i.byOID[oid] = object{typ: typ, size: int64(len(data)), data: data}
	}
	return oid
}

// blobSize is the size of the blob oid names, or -1 when the pack does not carry
// it. See Change.size.
func (i *index) blobSize(oid string) int64 {
	if o, ok := i.byOID[oid]; ok && o.typ == objBlob {
		return o.size
	}
	return -1
}

// dropBlobContent releases every blob's bytes once no delta can need them as
// a base, since a Result outlives the parse.
func (i *index) dropBlobContent() {
	for oid, o := range i.byOID {
		if o.typ == objBlob {
			o.data = nil
			i.byOID[oid] = o
		}
	}
}

// packReader walks a packfile. The reader is a *bytes.Reader so that inflating
// an object leaves the position exactly at the next object's header: zlib
// reads through an io.ByteReader without over-reading past its stream.
type packReader struct {
	br       *bytes.Reader
	idx      *index
	zr       io.ReadCloser
	inflated int64
	// atOffset holds every offset an object header began at, mapping it to
	// the object's id once resolved ("" until then), so an offset delta can
	// only name a base the pack actually laid out there.
	atOffset map[int64]string
	// pending are deltas whose base is not resolved yet: a ref delta may name
	// a base appearing LATER in the pack, and an offset delta's base may
	// itself be such a delta.
	pending []pendingDelta
	waitOID map[string][]int
	waitOff map[int64][]int
}

// pendingDelta is one unresolved delta: where it sits, what it needs, and the
// instructions it will replay once that base exists.
type pendingDelta struct {
	off     int64
	baseOID string // ref delta
	baseOff int64  // offset delta; -1 for a ref delta
	delta   []byte
}

// parsePack reads a PACK v2 stream and returns every object in it, resolving
// deltas against bases within the same pack.
func parsePack(pack []byte, format hashFormat) (*index, error) {
	if len(pack) < 12+format.size {
		return nil, errors.New("gitpack: packfile is shorter than its own header and trailer")
	}
	if string(pack[:4]) != "PACK" {
		return nil, fmt.Errorf("gitpack: expected a packfile, found %s", strconv.QuoteToASCII(string(pack[:4])))
	}
	if v := binary.BigEndian.Uint32(pack[4:8]); v != 2 {
		return nil, fmt.Errorf("gitpack: unsupported pack version %d", v)
	}
	// Verifying the trailer checksum first turns any truncation or flipped
	// byte into one error here rather than a plausible-looking partial answer.
	body, want := pack[:len(pack)-format.size], pack[len(pack)-format.size:]
	h := format.new()
	_, _ = h.Write(body)
	if got := h.Sum(nil); !bytes.Equal(got, want) {
		return nil, fmt.Errorf("gitpack: packfile checksum is %x, the trailer says %x (truncated or corrupt)", got, want)
	}
	count := binary.BigEndian.Uint32(pack[8:12])
	if count > maxObjects {
		return nil, fmt.Errorf("%w: the pack claims %d objects, more than the %d ceiling",
			ErrTooLarge, count, maxObjects)
	}
	p := &packReader{
		br: bytes.NewReader(body), idx: newIndex(format),
		atOffset: map[int64]string{},
		waitOID:  map[string][]int{}, waitOff: map[int64][]int{},
	}
	if _, err := p.br.Seek(12, io.SeekStart); err != nil {
		return nil, err
	}
	for range count {
		if err := p.object(); err != nil {
			return nil, err
		}
	}
	if p.zr != nil {
		_ = p.zr.Close()
	}
	if n := p.br.Len(); n != 0 {
		return nil, fmt.Errorf("gitpack: %d bytes follow the pack's %d objects", n, count)
	}
	if err := p.unresolved(); err != nil {
		return nil, err
	}
	p.idx.dropBlobContent()
	return p.idx, nil
}

// object reads one pack object: its header, then its inflated payload, then
// either files it or queues it behind the base it deltas against.
func (p *packReader) object() error {
	off := p.pos()
	p.atOffset[off] = ""
	typ, size, err := p.header()
	if err != nil {
		return err
	}
	switch typ {
	case objCommit, objTree, objBlob, objTag:
		data, err := p.inflate(off, size)
		if err != nil {
			return err
		}
		return p.settle(off, p.idx.put(typ, data))
	case objOfsDelta:
		back, err := p.offsetEncoding()
		if err != nil {
			return err
		}
		base := off - back
		if _, begun := p.atOffset[base]; back <= 0 || base < 12 || !begun {
			return fmt.Errorf("gitpack: the delta at %d names a base at %d, where no object begins", off, base)
		}
		data, err := p.inflate(off, size)
		if err != nil {
			return err
		}
		p.park(pendingDelta{off: off, baseOff: base, delta: data})
		if oid := p.atOffset[base]; oid != "" {
			return p.settle(base, oid)
		}
		return nil
	case objRefDelta:
		raw := make([]byte, p.idx.format.size)
		if _, err := io.ReadFull(p.br, raw); err != nil {
			return fmt.Errorf("gitpack: truncated delta base id at %d: %w", off, err)
		}
		data, err := p.inflate(off, size)
		if err != nil {
			return err
		}
		baseOID := hex.EncodeToString(raw)
		p.park(pendingDelta{off: off, baseOID: baseOID, baseOff: -1, delta: data})
		if _, ok := p.idx.byOID[baseOID]; ok {
			return p.settle(-1, baseOID)
		}
		return nil
	}
	return fmt.Errorf("gitpack: unknown object type %d at offset %d", typ, off)
}

// park registers an unresolved delta under whatever it is waiting for.
func (p *packReader) park(d pendingDelta) {
	p.pending = append(p.pending, d)
	i := len(p.pending) - 1
	if d.baseOff >= 0 {
		p.waitOff[d.baseOff] = append(p.waitOff[d.baseOff], i)
		return
	}
	p.waitOID[d.baseOID] = append(p.waitOID[d.baseOID], i)
}

// baseOID names the object a delta needs, once that object is resolved.
func (p *packReader) baseOID(d pendingDelta) (string, bool) {
	if d.baseOff >= 0 {
		oid := p.atOffset[d.baseOff]
		return oid, oid != ""
	}
	_, ok := p.idx.byOID[d.baseOID]
	return d.baseOID, ok
}

// settle files a resolved object and replays every delta that was waiting on
// it, and everything those in turn release. The worklist is deliberate:
// recursion here would hand a hostile pack the stack. off is -1 when the
// object's position doesn't matter (a ref delta naming an already-resolved base).
func (p *packReader) settle(off int64, oid string) error {
	if off >= 0 {
		p.atOffset[off] = oid
	}
	for work := p.take(off, oid); len(work) > 0; {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		d := p.pending[i]
		base, ok := p.baseOID(d)
		if !ok {
			return fmt.Errorf("gitpack: internal: the delta at %d was woken without its base", d.off)
		}
		b := p.idx.byOID[base]
		data, err := applyDelta(b.data, d.delta)
		if err != nil {
			return fmt.Errorf("gitpack: the delta at offset %d: %w", d.off, err)
		}
		p.pending[i].delta = nil // the instructions are spent; only the result is held
		if err := p.charge(int64(len(data))); err != nil {
			return err
		}
		resolved := p.idx.put(b.typ, data)
		p.atOffset[d.off] = resolved
		work = append(work, p.take(d.off, resolved)...)
	}
	return nil
}

// take removes and returns the deltas parked behind one just-resolved object.
func (p *packReader) take(off int64, oid string) []int {
	work := append([]int(nil), p.waitOff[off]...)
	delete(p.waitOff, off)
	work = append(work, p.waitOID[oid]...)
	delete(p.waitOID, oid)
	return work
}

// unresolved turns whatever is still waiting into the refusal that says so —
// the ordinary thin-pack case, or a cycle of ref deltas neither end of which
// can ever be hashed into existence.
func (p *packReader) unresolved() error {
	for oid := range p.waitOID {
		return fmt.Errorf("%w: a delta needs base object %s, which is not in the pack", ErrUninspectable, oid)
	}
	for off := range p.waitOff {
		return fmt.Errorf("%w: a delta needs the object at offset %d, which never resolved", ErrUninspectable, off)
	}
	return nil
}

// pos is the reader's current offset into the pack.
func (p *packReader) pos() int64 { return p.br.Size() - int64(p.br.Len()) }

// charge books inflated bytes against the whole-pack budget; a delta result
// is booked after reconstruction, so the budget can be overshot by at most
// one object, bounded by maxObjectBytes.
func (p *packReader) charge(n int64) error {
	if p.inflated += n; p.inflated > maxInflatedBytes {
		return fmt.Errorf("%w: the pack inflates past the %d-byte ceiling", ErrTooLarge, int64(maxInflatedBytes))
	}
	return nil
}

// header reads one object header: a type and the size of the payload that
// follows, little-endian in seven-bit groups.
func (p *packReader) header() (objectType, int64, error) {
	b, err := p.br.ReadByte()
	if err != nil {
		return 0, 0, fmt.Errorf("gitpack: truncated object header: %w", err)
	}
	typ := objectType((b >> 4) & 7)
	size := int64(b & 0x0f)
	for shift, n := uint(4), 1; b&0x80 != 0; shift, n = shift+7, n+1 {
		if n >= maxVarintBytes {
			return 0, 0, errors.New("gitpack: object header size is not a sane varint")
		}
		if b, err = p.br.ReadByte(); err != nil {
			return 0, 0, fmt.Errorf("gitpack: truncated object header: %w", err)
		}
		size |= int64(b&0x7f) << shift
		if size < 0 || size > maxObjectBytes {
			return 0, 0, fmt.Errorf("%w: an object header declares more than the %d-byte ceiling", ErrTooLarge, int64(maxObjectBytes))
		}
	}
	return typ, size, nil
}

// offsetEncoding reads git's offset encoding: base-128, most significant group
// first, each continuation implicitly one larger.
func (p *packReader) offsetEncoding() (int64, error) {
	b, err := p.br.ReadByte()
	if err != nil {
		return 0, fmt.Errorf("gitpack: truncated delta offset: %w", err)
	}
	off := int64(b & 0x7f)
	for n := 1; b&0x80 != 0; n++ {
		if n >= maxVarintBytes {
			return 0, errors.New("gitpack: delta offset is not a sane varint")
		}
		if b, err = p.br.ReadByte(); err != nil {
			return 0, fmt.Errorf("gitpack: truncated delta offset: %w", err)
		}
		off = ((off + 1) << 7) | int64(b&0x7f)
		if off < 0 || off > p.br.Size() {
			return 0, errors.New("gitpack: delta offset runs off the pack")
		}
	}
	return off, nil
}

// inflate reads one zlib stream and insists it produce EXACTLY the number of
// bytes the object header declared: short is a plausible-looking forged
// object, long means the next header isn't where the pack said.
func (p *packReader) inflate(off, declared int64) ([]byte, error) {
	if declared > maxObjectBytes {
		return nil, fmt.Errorf("%w: the object at %d declares more than the %d-byte ceiling",
			ErrTooLarge, off, int64(maxObjectBytes))
	}
	if err := p.charge(declared); err != nil {
		return nil, err
	}
	if p.zr == nil {
		zr, err := zlib.NewReader(p.br)
		if err != nil {
			return nil, fmt.Errorf("gitpack: the object at %d does not open a zlib stream: %w", off, err)
		}
		p.zr = zr
	} else if err := p.zr.(zlib.Resetter).Reset(p.br, nil); err != nil {
		return nil, fmt.Errorf("gitpack: the object at %d does not open a zlib stream: %w", off, err)
	}
	// Exactly declared bytes, allocated once (#250).
	data := make([]byte, declared)
	if n, err := io.ReadFull(p.zr, data); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("gitpack: the object at %d declared %d bytes and inflated to %d", off, declared, n)
		}
		return nil, fmt.Errorf("gitpack: inflating the object at %d: %w", off, err)
	}
	// The stream must END here: a byte more means the next header isn't
	// where the pack said.
	var extra [1]byte
	switch n, err := io.ReadFull(p.zr, extra[:]); {
	case n > 0:
		return nil, fmt.Errorf("gitpack: the object at %d inflates past the %d bytes it declared", off, declared)
	case !errors.Is(err, io.EOF):
		return nil, fmt.Errorf("gitpack: inflating the object at %d: %w", off, err)
	}
	return data, nil
}

// applyDelta replays a git delta against its base. The declared sizes are
// assertions, not hints: a delta that copies outside its base, or produces
// the wrong byte count, reconstructs an object that isn't the one the pack
// promised — a nearly-right object being the worst outcome available, every
// one of those is an error here with no bytes returned.
func applyDelta(base, delta []byte) ([]byte, error) {
	r := bytes.NewReader(delta)
	baseSize, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("unreadable base size: %w", err)
	}
	if baseSize != uint64(len(base)) {
		return nil, fmt.Errorf("declares a base size of %d against a %d-byte base", baseSize, len(base))
	}
	want, err := binary.ReadUvarint(r)
	if err != nil {
		return nil, fmt.Errorf("unreadable result size: %w", err)
	}
	if want > maxObjectBytes {
		return nil, fmt.Errorf("%w: declares a %d-byte result, more than the %d-byte ceiling", ErrTooLarge, want, int64(maxObjectBytes))
	}
	out := make([]byte, 0, want)
	for {
		op, err := r.ReadByte()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch {
		case op&0x80 != 0:
			if out, err = copyFromBase(r, op, base, out); err != nil {
				return nil, err
			}
		case op != 0:
			chunk := make([]byte, op)
			if _, err := io.ReadFull(r, chunk); err != nil {
				return nil, fmt.Errorf("insert of %d bytes: %w", op, err)
			}
			out = append(out, chunk...)
		default:
			return nil, errors.New("instruction 0 is reserved")
		}
		if uint64(len(out)) > want {
			return nil, fmt.Errorf("produced more than the %d bytes it declared", want)
		}
	}
	if uint64(len(out)) != want {
		return nil, fmt.Errorf("declared a result size of %d and produced %d bytes", want, len(out))
	}
	return out, nil
}

// copyFromBase replays one copy instruction: the opcode's low bits say which of
// the offset's four bytes and the size's three bytes are present.
func copyFromBase(r *bytes.Reader, op byte, base, out []byte) ([]byte, error) {
	var offset, size uint64
	for i := range 4 {
		if op&(1<<uint(i)) != 0 {
			b, err := r.ReadByte()
			if err != nil {
				return nil, fmt.Errorf("truncated copy offset: %w", err)
			}
			offset |= uint64(b) << (8 * uint(i))
		}
	}
	for i := range 3 {
		if op&(0x10<<uint(i)) != 0 {
			b, err := r.ReadByte()
			if err != nil {
				return nil, fmt.Errorf("truncated copy size: %w", err)
			}
			size |= uint64(b) << (8 * uint(i))
		}
	}
	if size == 0 {
		size = 0x10000 // git's documented shorthand for a 64 KiB copy
	}
	if end := offset + size; end < offset || end > uint64(len(base)) {
		return nil, fmt.Errorf("copies [%d,%d) from a %d-byte base", offset, offset+size, len(base))
	}
	return append(out, base[offset:offset+size]...), nil
}

// isZeroOID reports whether an object id is the all-zero id, which a command
// uses to say "this ref does not exist" on either side of an update.
func isZeroOID(oid string) bool { return oid != "" && strings.Trim(oid, "0") == "" }

// isOIDHex reports whether s is a non-empty run of hex digits in either case, the spelling git itself reads for an
// object id; callers lower-case what they keep, so every comparison and lookup sees one spelling.
func isOIDHex(s string) bool { return IsHex(strings.ToLower(s)) }

// IsHex reports whether s is a non-empty run of lowercase hex digits: an object id as git and the forges spell one.
func IsHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return s != ""
}
