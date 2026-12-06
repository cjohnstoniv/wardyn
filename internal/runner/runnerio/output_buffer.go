// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

const outputLimit = 8 << 20
const outputChunk = 64 << 10

// outputAckWait bounds how long a full buffer waits for an ACK before it drops
// its oldest part. It outlasts a link the session layer can still resume (its
// resume window plus one maximal reconnect backoff), so such a blip loses nothing.
const outputAckWait = runnerwire.ResumeWindow + runnerwire.BackoffMax

var errOutputOffset = errors.New("runner output: offset exceeds accepted output")

type outputPart struct {
	Offset int64 `json:"offset"`
	Size   int   `json:"size"`
}

type outputState struct {
	Ref      string       `json:"ref,omitempty"`
	End      int64        `json:"end"`
	Ack      int64        `json:"ack"`
	Parts    []outputPart `json:"parts"`
	Complete bool         `json:"complete"`
	Failure  string       `json:"failure,omitempty"`
}

type outputBuffer struct {
	mu          sync.Mutex
	dir         string
	state       outputState
	changed     chan struct{}
	stopped     error
	interrupted bool
	// lossy is set while nothing acknowledges this output: the org refused its
	// OPEN, or no ACK came within outputAckWait. A full buffer then drops its
	// oldest part instead of parking the agent. The next ACK clears it.
	lossy bool
	// acks counts the ACKs taken, so a refusal seen before the latest one marks nothing.
	acks uint64
	// copying counts the streams copying this output to an org now, or about to (counted before their OPEN): its own
	// and a recovery's. refusalPending is a refusal that was set aside because a copy was running: if that copy goes
	// before anything is ACKed, the refusal stands and the output is marked unacknowledged then (endCopy).
	copying        int
	refusalPending bool
	// pins is the recovery copies' floors. Invariant: no part ending after a pin's offset is evicted, lossy or not,
	// while that pin holds, so a recovery never reads below the start; a pin holds from its reservation for as long
	// as its copy keeps reading (outputPin), and one that lapses is dropped for good, leaving the plain rule.
	pins []*outputPin
	// drains counts copies begun and not ended; output completes when the
	// last one ends, with the first error any of them ended with.
	drains   int
	drainErr error
}

// outputPin is a recovery copy's floor: at is the offset it reads next. It holds while the copy is inside read
// (deadline zero) and otherwise until deadline: outputAckWait after its reservation, then after each read. A writer
// parked on a part a pin holds wakes at the first such deadline (pinLapse), or as the read leaves (pinnedRead), and no
// other wake puts that off, so a copy that stops reading holds output for outputAckWait after its last read and no
// longer. A reservation whose OPEN fails ends sooner, at its budget (recoveryOpenTimeout).
type outputPin struct {
	at       int64
	deadline time.Time
}

func newOutputBuffer(dir string) (*outputBuffer, error) {
	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("runner output: private directory required")
	}
	b := &outputBuffer{dir: dir, changed: make(chan struct{})}
	data, err := readPrivate(filepath.Join(dir, "state.json"), 32<<10)
	if errors.Is(err, os.ErrNotExist) {
		files, readErr := os.ReadDir(dir)
		if readErr != nil {
			return nil, readErr
		}
		for _, f := range files {
			if !strings.HasPrefix(f.Name(), ".state-") {
				return nil, errors.New("runner output: state missing for existing output")
			}
		}
		if err = b.save(); err != nil {
			return nil, err
		}
	} else {
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(data, &b.state); err != nil {
			return nil, err
		}
		if err = b.validate(); err != nil {
			return nil, err
		}
		b.interrupted = !b.state.Complete
	}
	if err = b.reconcileFiles(); err != nil {
		return nil, err
	}
	return b, nil
}

func partName(offset int64) string { return fmt.Sprintf("%020d.bin", offset) }

func (b *outputBuffer) validate() error {
	s := b.state
	if s.End < 0 || s.Ack < 0 || s.Ack > s.End || len(s.Parts) > outputLimit/outputChunk+1 {
		return errors.New("runner output: invalid state")
	}
	next := s.End
	if len(s.Parts) > 0 {
		next = s.Parts[0].Offset
	}
	start := next
	for _, p := range s.Parts {
		if p.Offset != next || p.Offset < 0 || p.Size <= 0 || p.Size > outputChunk {
			return errors.New("runner output: invalid part range")
		}
		next += int64(p.Size)
	}
	if next != s.End || s.End-start > outputLimit || start > s.Ack {
		return errors.New("runner output: invalid retained range")
	}
	return nil
}

func readPrivate(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxBytes {
		return nil, errors.New("runner output: invalid private file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if int64(len(data)) > maxBytes {
		return nil, errors.New("runner output: file exceeds bound")
	}
	return data, err
}

func (b *outputBuffer) reconcileFiles() error {
	expected := map[string]int64{"state.json": -1}
	for _, p := range b.state.Parts {
		expected[partName(p.Offset)] = int64(p.Size)
	}
	files, err := os.ReadDir(b.dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		path := filepath.Join(b.dir, f.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return errors.New("runner output: unexpected file type or permissions")
		}
		n, ok := expected[f.Name()]
		if !ok {
			// Orphans from interrupted commits have one of these two closed names.
			offset, parseErr := strconv.ParseInt(strings.TrimSuffix(f.Name(), ".bin"), 10, 64)
			if !strings.HasPrefix(f.Name(), ".state-") && (parseErr != nil || offset < 0 || partName(offset) != f.Name()) {
				return errors.New("runner output: unexpected file name")
			}
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		delete(expected, f.Name())
		if n < 0 {
			continue
		}
		if info.Size() < n {
			return errors.New("runner output: committed bytes are missing")
		}
		if info.Size() > n {
			if err := os.Truncate(path, n); err != nil {
				return err
			}
		}
	}
	if len(expected) != 0 {
		return errors.New("runner output: committed part is missing")
	}
	return nil
}

func (b *outputBuffer) save() error {
	data, err := json.Marshal(b.state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(b.dir, ".state-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(b.dir, "state.json")); err != nil {
		return err
	}
	dir, err := os.Open(b.dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (b *outputBuffer) notify() { close(b.changed); b.changed = make(chan struct{}) }
func (b *outputBuffer) start() int64 {
	if len(b.state.Parts) > 0 {
		return b.state.Parts[0].Offset
	}
	return b.state.End
}

func (b *outputBuffer) evict(force bool) error {
	if len(b.state.Parts) == 0 {
		return nil
	}
	p := b.state.Parts[0]
	if b.pinned(p.Offset + int64(p.Size)) {
		return nil // a recovery copy has yet to read this part
	}
	if end := p.Offset + int64(p.Size); end > b.state.Ack {
		if !force {
			return nil
		}
		// The dropped bytes can never be delivered, so ACK covers them: the next
		// OPEN starts at the retained range and a read below it is unrecoverable.
		b.state.Ack = end
	}
	b.state.Parts = b.state.Parts[1:]
	// Commit the retained range before unlinking: a crash may leave an orphan, never a referenced hole.
	if err := b.save(); err != nil {
		return err
	}
	return os.Remove(filepath.Join(b.dir, partName(p.Offset)))
}

// pinned reports whether a pin holds a byte before end, first dropping the pins that have lapsed.
func (b *outputBuffer) pinned(end int64) bool {
	now := time.Now()
	b.pins = slices.DeleteFunc(b.pins, func(p *outputPin) bool { return !p.deadline.IsZero() && !now.Before(p.deadline) })
	return slices.ContainsFunc(b.pins, func(p *outputPin) bool { return p.at < end })
}

// pinLapse is the first deadline of the pins holding a byte before end; zero when no such pin has one, as a pin
// inside a read wakes the writer when the read leaves (pinnedRead).
func (b *outputBuffer) pinLapse(end int64) time.Time {
	var first time.Time
	for _, p := range b.pins {
		if p.at < end && !p.deadline.IsZero() && (first.IsZero() || p.deadline.Before(first)) {
			first = p.deadline
		}
	}
	return first
}

func (b *outputBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	// ackDue is when a writer parked behind an unacknowledged oldest part stops waiting for its ACK: outputAckWait
	// after it began that wait with the buffer starting at ackStart and the ACK at ackAt. Room made by any writer, an
	// ACK that moves, or a park with no unacknowledged oldest part starts the wait again; other wakes do not.
	var ackDue time.Time
	var ackStart, ackAt int64
	for len(data) > 0 {
		if b.stopped != nil {
			return n, b.stopped
		}
		if b.state.Complete || b.interrupted {
			return n, io.ErrClosedPipe
		}
		room := outputLimit - int(b.state.End-b.start())
		if room == 0 {
			before := b.start()
			if err := b.evict(b.lossy); err != nil {
				b.stopped = err
				b.notify()
				return n, err
			}
			if before != b.start() {
				continue
			}
			// The writer waits for an ACK only while the oldest part has none and the output is not lossy, and marks
			// it lossy when ackDue passes; a pin holding the oldest part wakes it as it lapses, which marks nothing.
			oldest := b.state.Parts[0]
			end := oldest.Offset + int64(oldest.Size)
			waitAck := !b.lossy && end > b.state.Ack
			due := b.pinLapse(end)
			switch {
			case !waitAck:
				ackDue = time.Time{}
			case ackDue.IsZero() || ackStart != before || ackAt != b.state.Ack:
				ackDue, ackStart, ackAt = time.Now().Add(outputAckWait), before, b.state.Ack
			}
			if waitAck && (due.IsZero() || ackDue.Before(due)) {
				due = ackDue
			}
			changed := b.changed
			b.mu.Unlock()
			var expired <-chan time.Time // nil, never firing, while only a copy inside a read holds the part
			if !due.IsZero() {
				expired = time.After(time.Until(due))
			}
			select {
			case <-changed:
			case <-expired:
			}
			b.mu.Lock()
			if waitAck && ackStart == b.start() && ackAt == b.state.Ack && !time.Now().Before(ackDue) {
				b.lossy = true
			}
			continue
		}
		take := min(len(data), room, outputChunk)
		written, err := b.appendPart(data[:take])
		n += written
		if err != nil {
			b.stopped = err
			b.notify()
			return n, err
		}
		data = data[take:]
		b.notify()
	}
	return n, nil
}

func (b *outputBuffer) appendPart(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		parts := b.state.Parts
		fresh := len(parts) == 0 || parts[len(parts)-1].Size == outputChunk
		p := outputPart{Offset: b.state.End}
		if !fresh {
			p = parts[len(parts)-1]
		}
		n := min(len(data), outputChunk-p.Size)
		flags := os.O_WRONLY | os.O_APPEND
		if fresh {
			flags |= os.O_CREATE | os.O_EXCL
		}
		f, err := os.OpenFile(filepath.Join(b.dir, partName(p.Offset)), flags, 0600)
		if err != nil {
			return written, err
		}
		_, err = f.Write(data[:n])
		if err == nil {
			err = f.Sync()
		}
		err = errors.Join(err, f.Close())
		if err != nil {
			return written, err
		}
		p.Size += n
		if fresh {
			b.state.Parts = append(parts, p)
		} else {
			b.state.Parts[len(parts)-1] = p
		}
		b.state.End += int64(n)
		if err = b.save(); err != nil {
			return written, err
		}
		written += n
		data = data[n:]
	}
	return written, nil
}

func (b *outputBuffer) ack(offset int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped != nil {
		return b.stopped
	}
	if offset < 0 || offset > b.state.End {
		return errOutputOffset
	}
	b.lossy = false
	b.refusalPending = false
	b.acks++
	if offset <= b.state.Ack {
		return nil
	}
	b.state.Ack = offset
	if err := b.save(); err != nil {
		b.stopped = err
		b.notify()
		return err
	}
	b.notify()
	return nil
}

func (b *outputBuffer) read(ctx context.Context, offset int64, data []byte) (int, error) {
	return b.pinnedRead(ctx, nil, offset, data)
}

// pinnedRead is read for the copy that holds pin (nil for none): the pin holds offset while the read runs, and the
// next offset for outputAckWait after it returns. A read in the oldest part wakes a writer parked on that part: the
// read may have taken the part's last byte, and it has given the pin the deadline the writer waits for.
func (b *outputBuffer) pinnedRead(ctx context.Context, pin *outputPin, offset int64, data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if pin == nil {
		return b.readLocked(ctx, offset, data)
	}
	pin.at, pin.deadline = offset, time.Time{}
	n, err := b.readLocked(ctx, offset, data)
	pin.at, pin.deadline = offset+int64(n), time.Now().Add(outputAckWait)
	if parts := b.state.Parts; len(parts) > 0 && offset < parts[0].Offset+int64(parts[0].Size) {
		b.notify()
	}
	return n, err
}

// readLocked is read with b.mu held; it lets go of the lock only while it waits for more output.
func (b *outputBuffer) readLocked(ctx context.Context, offset int64, data []byte) (int, error) {
	for {
		if b.stopped != nil {
			return 0, b.stopped
		}
		if offset < b.start() {
			return 0, runner.ErrOutputUnrecoverable
		}
		if offset > b.state.End {
			return 0, errOutputOffset
		}
		for _, p := range b.state.Parts {
			if offset < p.Offset || offset >= p.Offset+int64(p.Size) {
				continue
			}
			f, err := os.Open(filepath.Join(b.dir, partName(p.Offset)))
			if err != nil {
				return 0, err
			}
			n, err := f.ReadAt(data[:min(len(data), int(p.Offset+int64(p.Size)-offset))], offset-p.Offset)
			return n, errors.Join(err, f.Close())
		}
		if b.stopped != nil {
			return 0, b.stopped
		}
		if b.state.Complete {
			if b.state.Failure != "" {
				return 0, errors.New(b.state.Failure)
			}
			return 0, io.EOF
		}
		if b.interrupted {
			return 0, runner.ErrOutputUnrecoverable
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			b.mu.Lock()
			return 0, ctx.Err()
		case <-changed:
		}
		b.mu.Lock()
	}
}

// beginCopy counts a stream about to copy this output; endCopy ends the count.
func (b *outputBuffer) beginCopy() {
	b.mu.Lock()
	b.copying++
	b.mu.Unlock()
}

// endCopy ends a copy's count and its pin (nil for none), waking a writer the pin held. When it was the last copy and
// a refusal was set aside for it, the refusal stands now.
func (b *outputBuffer) endCopy(pin *outputPin) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if pin != nil {
		b.pins = slices.DeleteFunc(b.pins, func(p *outputPin) bool { return p == pin })
		b.notify()
	}
	b.copying--
	if b.copying == 0 && b.refusalPending {
		b.refusalPending = false
		b.lossy = true
		b.notify()
	}
}

// reserveRecoveryLocked counts a recovery copy from start and pins start until the copy's first read, for
// outputAckWait at most; endCopy undoes both.
func (b *outputBuffer) reserveRecoveryLocked(start int64) *outputPin {
	b.copying++
	pin := &outputPin{at: start, deadline: time.Now().Add(outputAckWait)}
	b.pins = append(b.pins, pin)
	return pin
}

// unacknowledgedSince marks the output as having no acker, waking a parked Write, unless an ACK
// came after acks was read or another copy of it is running: a recovery that ACKs before the refusal
// reaches the runner, or is still copying, is an acker.
func (b *outputBuffer) unacknowledgedSince(acks uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.acks != acks {
		return
	}
	if b.copying > 0 {
		b.refusalPending = true
		return
	}
	b.lossy = true
	b.notify()
}

// unacknowledgedIfAlone marks the output as having no acker, waking a parked Write, unless another copy of it is
// still running, whose org ACKs it.
func (b *outputBuffer) unacknowledgedIfAlone() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.copying > 0 {
		b.refusalPending = true
		return
	}
	b.lossy = true
	b.notify()
}

func (b *outputBuffer) BeginDrain() {
	b.mu.Lock()
	b.drains++
	b.mu.Unlock()
}

func (b *outputBuffer) EndDrain(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state.Complete {
		return
	}
	if b.drainErr == nil {
		b.drainErr = err
	}
	if b.drains > 0 {
		b.drains--
	}
	if b.drains > 0 {
		return
	}
	b.state.Complete = true
	if b.drainErr != nil {
		b.state.Failure = b.drainErr.Error()
	}
	if err := b.save(); err != nil {
		b.stopped = err
	}
	b.notify()
}
func (b *outputBuffer) Close() error {
	b.EndDrain(nil)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopped
}
