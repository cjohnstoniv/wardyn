// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A long run's cast arrives in parts (RL-12): wardyn-rec tails its own cast and
// uploads it every 24 h or 32 MiB, each part the cast's header line followed by
// whole event lines. Part 1 is stored under the bare run id — exactly where a
// short run's single upload has always landed — and part n >= 2 under
// CastKey(runID, PartSuffix(n)). OpenJoined and StatJoined put them back
// together; nothing else needs to know a cast was split.

// FormatHeader is the upload header wardyn-rec sets, to FormatLog, when the body is a plain log rather than
// a cast. Absent (an older wardyn-rec, or a cast) the server tells them apart by the body's first bytes.
const (
	FormatHeader = "X-Wardyn-Recording-Format"
	FormatLog    = "log"
)

// FinalHeader is the upload header wardyn-rec sets on the last upload of a cast, to that upload's part number in
// canonical decimal (1 for the bare route). The control plane seals the recording at that part.
const FinalHeader = "X-Wardyn-Recording-Final"

// LogCutMarker is the line wardyn-rec appends to a plain log it uploads cut short: the first keep of size
// bytes, then this. A log uploaded while its agent runs has it too, with keep equal to size when the log is under the
// upload cap: every control plane masks a secret split at this line, and StoredLogMarker words that case for the reader.
func LogCutMarker(keep, size int64) string {
	return fmt.Sprintf("\n[wardyn-rec: log truncated: the first %d of %d bytes were uploaded; the rest was not]\n", keep, size)
}

// LogCutMarkerMax is the longest LogCutMarker.
var LogCutMarkerMax = len(LogCutMarker(math.MaxInt64, math.MaxInt64))

var logCutMarker = regexp.MustCompile(`\n\[wardyn-rec: log truncated: the first ([0-9]+) of ([0-9]+) bytes were uploaded; the rest was not\]\n\z`)

// LogCutAt is where a LogCutMarker that ends b starts, or -1.
func LogCutAt(b []byte) int {
	if loc := logCutMarker.FindIndex(b); loc != nil {
		return loc[0]
	}
	return -1
}

// StoredLogMarker is the line the control plane stores for marker, a LogCutMarker: marker itself for a cut log, and
// for a log so far (keep equal to size) one that does not call it truncated. It is never longer than marker.
func StoredLogMarker(marker []byte) []byte {
	m := logCutMarker.FindSubmatch(marker)
	if m == nil || !bytes.Equal(m[1], m[2]) {
		return marker
	}
	return fmt.Appendf(nil, "\n[wardyn-rec: the log so far, %s bytes, uploaded while the agent was running]\n", m[1])
}

// logSoFarMarker is StoredLogMarker's line for a log so far.
var logSoFarMarker = regexp.MustCompile(`\n\[wardyn-rec: the log so far, [0-9]+ bytes, uploaded while the agent was running\]\n\z`)

// interimLen is how many bytes of b, an upload of size n that ends in tail, are the recording itself: all but a last
// line that marks a log cut or so far, and a mask placeholder right before that line: the cut may have split a secret
// that the later upload masks whole, or shows to be none. A later upload of the same recording begins with those bytes.
func interimLen(tail []byte, n int64) int64 {
	at := LogCutAt(tail)
	if loc := logSoFarMarker.FindIndex(tail); loc != nil {
		at = loc[0]
	}
	if at < 0 {
		return n
	}
	return n - int64(len(tail)-len(bytes.TrimSuffix(tail[:at], secretmask.Placeholder())))
}

// interimTailMax is how much of an upload's end interimLen needs.
var interimTailMax = LogCutMarkerMax + len(secretmask.Placeholder())

// PartSuffix is the cast-key suffix part n (n >= 2) of a run's cast is stored
// under. It cannot collide with an attach session's suffix, which is a UUID.
func PartSuffix(n int) string { return "part-" + strconv.Itoa(n) }

// OpenJoined opens runID's cast as one asciicast v2 document: part 1 as stored,
// then each later part with its repeated header line dropped, until a part is
// missing. A part whose header differs from part 1's belongs to an earlier cast
// of the same run (a revive starts a new cast and replaces part 1), so the join
// ends there rather than splicing two recordings. Parts are opened one at a
// time, so a store that buffers a whole cast (PGStore) holds one part, not the
// run.
//
// ponytail: part 1 anchors the join, so retention sweeping part 1 of a run that
// outlived the retention window hides its later parts from replay; a part index
// would lift that if retention and year-long runs ever meet.
func OpenJoined(ctx context.Context, s Store, runID string) (io.ReadCloser, error) {
	rc, err := s.OpenCast(ctx, runID)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReader(rc)
	header, err := joinedHeader(br)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = rc.Close()
		return nil, err
	}
	return &joinedCast{
		ctx: ctx, s: s, runID: runID, header: header, next: 2,
		cur: rc, r: io.MultiReader(bytes.NewReader(header), br),
	}, nil
}

type joinedCast struct {
	ctx    context.Context
	s      Store
	runID  string
	header []byte
	next   int
	cur    io.Closer
	r      io.Reader
}

func (j *joinedCast) Read(p []byte) (int, error) {
	for {
		n, err := j.r.Read(p)
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		more, oerr := j.openNext()
		if oerr != nil {
			return n, oerr
		}
		if !more {
			return n, io.EOF
		}
		if n > 0 {
			return n, nil
		}
	}
}

// openNext advances to the next part, reporting false when the join has ended.
func (j *joinedCast) openNext() (bool, error) {
	if j.cur == nil {
		return false, nil
	}
	_ = j.cur.Close()
	j.cur = nil
	// A cast without a complete header line was never split.
	if !bytes.HasSuffix(j.header, []byte("\n")) {
		return false, nil
	}
	// No part above the upload bound was ever stored, so the join never reads past it.
	if j.next > types.RecordingMaxParts {
		return false, nil
	}
	rc, err := j.s.OpenCast(continuingReplay(j.ctx), CastKey(j.runID, PartSuffix(j.next)))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	br := bufio.NewReader(rc)
	// A part that cannot be read is an error, as part 1's is (OpenJoined): ending the join there would serve
	// a shorter cast as if it were the whole one. A part cut short or of an earlier cast ends it.
	h, err := joinedHeader(br)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = rc.Close()
		return false, err
	}
	if !bytes.Equal(h, j.header) {
		_ = rc.Close()
		return false, nil
	}
	j.next++
	j.cur, j.r = rc, br
	return true, nil
}

func joinedHeader(br *bufio.Reader) ([]byte, error) {
	var header []byte
	for {
		part, err := br.ReadSlice('\n')
		// FS recordings can bypass HTTP's part cap; do not allocate an
		// unbounded header before the output decoder gets to enforce its cap.
		if len(header)+len(part) > maxCastBytes {
			return nil, ErrInvalidCast
		}
		header = append(header, part...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return header, err
		}
	}
}

func (j *joinedCast) Close() error {
	if j.cur == nil {
		return nil
	}
	err := j.cur.Close()
	j.cur = nil
	return err
}

// StatJoined is StatAndTail over the parts of runID's cast that OpenJoined plays: the size is the bytes stored
// across them, and the tail is the last one's (event times run on from part to part because every part is cut
// from one cast file). Like the replay it ends at the first part whose header line is not part 1's, and at a part
// 1 whose header is not a whole line; unlike the replay it reads a header line only up to maxJoinHeaderBytes, so a
// longer one counts part 1 alone. Each part's size, header and tail come from one read of one revision of it
// (headStatter): a revive that replaces part 1 between two parts' reads leaves the answer a true snapshot of one
// cast, never one part's header paired with another revision's size.
//
// A store that cannot read the three together keeps the sum over every stored part, headers unread; a part short
// enough to be a header line alone, whose tail could end one, is read whole, so wardyn-rec's final marker never takes
// the tail's place.
func StatJoined(ctx context.Context, s Store, runID string, tailBytes int64) (int64, []byte, error) {
	hs, ok := s.(headStatter)
	if !ok {
		return statEveryPart(ctx, s, runID, tailBytes)
	}
	size, header, tail, err := hs.statHeadTail(ctx, runID, tailBytes)
	if err != nil {
		return 0, nil, err
	}
	if !bytes.HasSuffix(header, []byte("\n")) {
		return size, tail, nil // a cast without a complete header line was never split
	}
	for n := 2; n <= types.RecordingMaxParts; n++ {
		ps, ph, pt, err := hs.statHeadTail(ctx, CastKey(runID, PartSuffix(n)), tailBytes)
		if errors.Is(err, ErrNotFound) {
			return size, tail, nil
		}
		if err != nil {
			return 0, nil, err
		}
		if !bytes.Equal(ph, header) {
			return size, tail, nil // an earlier cast of the run: replay ends here too
		}
		size += ps
		if ps > int64(len(ph)) { // a part holding only its header line (wardyn-rec's final marker) has no events
			tail = pt
		}
	}
	return size, tail, nil
}

// headStatter is a Store that reads a cast's size, its header line (through the newline, as joinedHeader reads
// it, or nil when longer than maxJoinHeaderBytes) and its last tailBytes from one revision of the cast. FSStore and
// PGStore are.
type headStatter interface {
	statHeadTail(ctx context.Context, key string, tailBytes int64) (size int64, header, tail []byte, err error)
}

// statEveryPart is StatJoined for a store that is no headStatter: every stored part is counted, so after a revive
// an earlier cast's later parts are counted until they are swept. Replay itself stays correct.
func statEveryPart(ctx context.Context, s Store, runID string, tailBytes int64) (int64, []byte, error) {
	size, tail, err := s.StatAndTail(ctx, runID, tailBytes)
	if err != nil {
		return 0, nil, err
	}
	for n := 2; n <= types.RecordingMaxParts; n++ {
		key := CastKey(runID, PartSuffix(n))
		ps, pt, err := s.StatAndTail(ctx, key, tailBytes)
		if errors.Is(err, ErrNotFound) {
			return size, tail, nil
		}
		if err != nil {
			return 0, nil, err
		}
		header, err := headerOnlyPart(ctx, s, key, ps, pt, tailBytes)
		if err != nil {
			return 0, nil, err
		}
		size += ps
		if !header {
			tail = pt
		}
	}
	return size, tail, nil
}

// headerOnlyPart reports whether part key, of ps bytes whose last tailBytes are pt, holds only its header line:
// wardyn-rec's final upload when nothing was left to send. Its tail would hide the cast's last events. A part longer
// than the tail asked for, but no longer than a header line StatJoined compares (maxJoinHeaderBytes), whose tail could
// end a header (a JSON object, where an event is an array), is read whole to tell; one gone by then is not
// header-only, and so is one whose size changed between the reads. A part whose tail ends an event costs no second
// read.
func headerOnlyPart(ctx context.Context, s Store, key string, ps int64, pt []byte, tailBytes int64) (bool, error) {
	if ps > tailBytes && ps <= maxJoinHeaderBytes && (len(pt) < 2 || bytes.HasSuffix(pt, []byte("}\n"))) {
		size, whole, err := s.StatAndTail(ctx, key, ps)
		if errors.Is(err, ErrNotFound) || (err == nil && size != ps) {
			return false, nil // gone or replaced since the first read: its tail stands
		}
		if err != nil {
			return false, err
		}
		pt = whole
	}
	return int64(len(pt)) == ps && bytes.Count(pt, []byte("\n")) == 1 && bytes.HasSuffix(pt, []byte("\n")), nil
}
