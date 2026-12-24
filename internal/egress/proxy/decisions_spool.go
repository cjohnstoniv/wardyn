// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/spoolowner"
)

// The decision spool keeps the batches a server-run proxy could not deliver. It is a file of the masked JSON
// lines of DecisionRecord, the ids and queue times a retried batch carries, so a record replayed later lands
// once and under its own time. It is the proxy's own file: the runner's spool (runnerspool) has no place for
// a record id or time and its digest is fixed by what older runners replay.
const (
	// DecisionReplayHeader marks a batch the proxy replays from its spool. A control plane that took the
	// batches' advertisement keeps each record's own time inside a wider window for it.
	DecisionReplayHeader = "Wardyn-Decision-Replay"

	// decisionSpoolMaxRecords and decisionSpoolMaxBytes bound the file, acknowledged prefix included; an append past either is refused.
	// A rewrite holds a second copy beside the file, so twice the bytes fit the proxy container's 64 MiB /tmp on Docker.
	decisionSpoolMaxRecords = 50_000
	decisionSpoolMaxBytes   = 28 << 20

	// decisionDrainBackoffMax caps the drain's wait after a failed replay.
	decisionDrainBackoffMax = 60 * time.Second
)

// decisionDrainBackoffMin is the drain's first wait after a failed replay; it doubles from here.
var decisionDrainBackoffMin = time.Second

// decisionSpoolWrite writes buf to the spool file; a test replaces it to fail part way.
var decisionSpoolWrite = func(f *os.File, buf []byte) (int, error) { return f.Write(buf) }

// decisionSpoolDir is where a server-run proxy keeps its spool; "" turns the spool off.
var decisionDrainEvery = 5 * time.Second // how often the drain looks for records while any remain

var decisionSpoolDir = func() string { return filepath.Join(os.TempDir(), "wardyn-decision-spool") }

// decisionAckCompactMin is the acknowledged prefix below which the spool file is left as it is: past it, and
// once the prefix is half the file, the file is rewritten without it.
const decisionAckCompactMin = 1 << 20

// decisionSpool is the file and the cursor in front of its acknowledged prefix: records and bytes count what
// the cursor leaves. An acknowledgement moves the cursor, which is kept in the file at ackPath; the prefix is
// cut away only by a rewrite, so replaying a backlog does not copy it again for every batch. The prefix counts
// against the file's caps (ackedRecords and acked), so a reopen that loses the cursor still holds every line.
type decisionSpool struct {
	mu           sync.Mutex
	path         string
	records      int
	bytes        int64
	acked        int64 // the offset of the first unacknowledged line
	ackedRecords int   // the lines before it
}

// ackPath is where the cursor is kept: the offset of the first unacknowledged line, in decimal. A cursor that
// is missing, unreadable or not at a line start is taken as 0, which replays records the control plane
// already holds, and it stores a record once by its id.
func (sp *decisionSpool) ackPath() string { return sp.path + ".ack" }

// readAck reads the cursor for a file of size bytes.
func (sp *decisionSpool) readAck(size int64) int64 {
	b, err := os.ReadFile(sp.ackPath())
	if err != nil {
		return 0
	}
	off, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || off <= 0 || off > size {
		return 0
	}
	f, err := os.Open(sp.path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var prev [1]byte
	if _, err := f.ReadAt(prev[:], off-1); err != nil || prev[0] != '\n' {
		return 0
	}
	return off
}

// writeAck moves the cursor to off. The write is not synced to the directory: a cursor that comes back older
// after a crash replays records the control plane already holds.
func (sp *decisionSpool) writeAck(off int64) error {
	tmp, err := os.CreateTemp(filepath.Dir(sp.path), sp.tmpPrefix()+"-*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.WriteString(strconv.FormatInt(off, 10))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), sp.ackPath())
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// tmpPrefix names this spool's temporary files, so opening one run's spool never removes another's.
func (sp *decisionSpool) tmpPrefix() string {
	return strings.TrimSuffix(filepath.Base(sp.path), ".jsonl")
}

// syncDir makes a create or rename in dir durable. It is best effort: a filesystem that cannot sync a directory
// leaves the spool as safe as it was.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// privateSpoolDir makes dir if need be and closes it to every other account. A wardynd run on a host keeps it in a
// temporary directory every account may write, so a link, or a directory another account made first, is refused. One
// of this account's own with a wider mode is narrowed: a kubelet widens what a volume with an fsGroup holds.
func privateSpoolDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || !spoolowner.Mine(fi) {
		return fmt.Errorf("%s is a link or belongs to another account: remove it, or set TMPDIR to a directory only this account can write", dir)
	}
	if fi.Mode().Perm() == 0o700 {
		return nil
	}
	return os.Chmod(dir, 0o700)
}

// openDecisionSpool opens, creating it if need be, the spool of run runID in dir; one file to a run, so a temporary
// directory two runs share never mixes their records. A line that does not decode is dropped
// from the file and counted in the second result.
func openDecisionSpool(dir string, runID uuid.UUID) (*decisionSpool, uint64, error) {
	if err := privateSpoolDir(dir); err != nil {
		return nil, 0, err
	}
	sp := &decisionSpool{path: filepath.Join(dir, "decisions-"+runID.String()+".jsonl")}
	if fi, err := os.Lstat(sp.path); err == nil && (!fi.Mode().IsRegular() || !spoolowner.Mine(fi)) {
		return nil, 0, fmt.Errorf("%s is not a file of this account's", sp.path) // left from before the directory was closed
	}
	f, err := os.OpenFile(sp.path, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, 0, err
	}
	_ = f.Close()
	syncDir(dir)
	// A crash between a rewrite's create and its rename leaves a temporary file of up to the spool's size.
	if stale, _ := filepath.Glob(filepath.Join(dir, sp.tmpPrefix()+"-*.tmp")); len(stale) > 0 {
		for _, name := range stale {
			_ = os.Remove(name)
		}
	}
	lines, bad, off, err := sp.load()
	if err != nil {
		return nil, 0, err
	}
	// A last record with no newline is rewritten with one: the next append would otherwise join onto it. A
	// cursor past the start is cut away here, so the file holds only unacknowledged lines and the caps count it.
	if bad > 0 || off > 0 || sp.unterminated() {
		if err := sp.rewrite(lines); err != nil {
			return nil, 0, err
		}
		off = 0
	}
	sp.acked, sp.records, sp.bytes = off, len(lines), 0
	for _, l := range lines {
		sp.bytes += int64(len(l)) + 1
	}
	return sp, uint64(bad), nil
}

// unterminated says whether the file ends in a line with no newline.
func (sp *decisionSpool) unterminated() bool {
	f, err := os.Open(sp.path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return false
	}
	var last [1]byte
	_, err = f.ReadAt(last[:], st.Size()-1)
	return err == nil && last[0] != '\n'
}

// room reports whether n records of size bytes in all fit.
func (sp *decisionSpool) room(n int, size int64) bool {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.records+n <= decisionSpoolMaxRecords && sp.bytes+size <= decisionSpoolMaxBytes
}

// pending is how many records the spool holds.
func (sp *decisionSpool) pending() int {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.records
}

var errDecisionSpoolFull = errors.New("decision spool is full")

// append writes the records, each a masked JSON line, and syncs once. It writes nothing when they do not all fit.
func (sp *decisionSpool) append(recs []batchRecord) error {
	var size int64
	for _, r := range recs {
		size += int64(len(r.body)) + 1
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.records+len(recs) > decisionSpoolMaxRecords || sp.bytes+size > decisionSpoolMaxBytes {
		return errDecisionSpoolFull
	}
	// The file is bounded by the same caps, acknowledged prefix included: past them it is cut first, as a
	// reopen without the cursor reads the whole file and keeps no more than the caps.
	if sp.ackedRecords+sp.records+len(recs) > decisionSpoolMaxRecords || sp.acked+sp.bytes+size > decisionSpoolMaxBytes {
		if _, err := sp.compact(sp.acked); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(sp.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, r := range recs {
		buf.Write(r.body)
		buf.WriteByte('\n')
	}
	before, werr := f.Seek(0, io.SeekEnd)
	seeked := werr == nil
	if werr == nil {
		_, werr = decisionSpoolWrite(f, buf.Bytes())
	}
	if werr == nil {
		werr = f.Sync()
	}
	if werr != nil && seeked {
		// A part-written batch would leave a line with no newline for the next append to join onto. Without a known
		// size before the write there is nothing safe to cut back to.
		_ = f.Truncate(before)
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	sp.records += len(recs)
	sp.bytes += size
	return nil
}

// head returns the lines of the first records that fit in at most n records and maxBytes of body, how many
// lines of the file they and any undecodable lines before them take (consumed), and how many of those were
// undecodable. It reads and removes nothing.
func (sp *decisionSpool) head(n int, maxBytes int) (lines [][]byte, consumed, bad int, err error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.read(n, maxBytes)
}

func (sp *decisionSpool) read(n, maxBytes int) (lines [][]byte, consumed, bad int, err error) {
	f, err := os.Open(sp.path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	if _, err := f.Seek(sp.acked, io.SeekStart); err != nil {
		return nil, 0, 0, err
	}
	size := batchWrapper
	err = eachLine(f, func(line []byte, tooLong bool, _ int64) bool {
		if len(lines) >= n {
			return false
		}
		var rec DecisionRecord
		if line = bytes.TrimSpace(line); tooLong || len(line) == 0 || json.Unmarshal(line, &rec) != nil {
			consumed, bad = consumed+1, bad+1
			return true
		}
		if extra := len(line) + 1; len(lines) > 0 && size+extra > maxBytes {
			return false
		}
		size += len(line) + 1
		lines = append(lines, append([]byte(nil), line...))
		consumed++
		return true
	})
	if err != nil {
		return nil, 0, 0, err
	}
	return lines, consumed, bad, nil
}

// load reads the file for open, from its cursor (off): the decodable lines up to the spool's caps, and how many
// lines were left out, which is every line that does not decode, is longer than a batch may be, or comes after
// the caps are met.
func (sp *decisionSpool) load() (lines [][]byte, dropped int, off int64, err error) {
	f, err := os.Open(sp.path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	if off = sp.readAck(st.Size()); off > 0 {
		if _, err = f.Seek(off, io.SeekStart); err != nil {
			return nil, 0, 0, err
		}
	}
	var size int64
	err = eachLine(f, func(line []byte, tooLong bool, _ int64) bool {
		var rec DecisionRecord
		if line = bytes.TrimSpace(line); tooLong || len(line) == 0 || json.Unmarshal(line, &rec) != nil ||
			len(lines) >= decisionSpoolMaxRecords || size+int64(len(line))+1 > decisionSpoolMaxBytes {
			dropped++
			return true
		}
		size += int64(len(line)) + 1
		lines = append(lines, append([]byte(nil), line...))
		return true
	})
	return lines, dropped, off, err
}

// eachLine calls fn with each line of r, without its newline, and the offset in r just past it. A line longer
// than maxBatchBody is not held: fn gets it empty with tooLong true, so a reader moves past it. fn returns
// false to stop.
func eachLine(r io.Reader, fn func(line []byte, tooLong bool, end int64) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	var pos int64
	tooLong := false
	for {
		chunk, err := br.ReadSlice('\n')
		pos += int64(len(chunk))
		if !tooLong {
			line = append(line, chunk...)
			if len(line) > maxBatchBody {
				line, tooLong = nil, true
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if len(line) > 0 || tooLong {
			if !fn(bytes.TrimRight(line, "\r\n"), tooLong, pos) {
				return nil
			}
		}
		line, tooLong = nil, false
		if err != nil { // io.EOF
			return nil
		}
	}
}

// ack acknowledges the first consumed lines from the cursor by moving it past them, and cuts the file's
// acknowledged prefix away once all of it is acknowledged, or it is a megabyte and half the file. A later line
// too long to keep is left out by that cut, and counted in lost.
func (sp *decisionSpool) ack(consumed int) (lost int, err error) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	f, err := os.Open(sp.path)
	if err != nil {
		return 0, err
	}
	size, lines, off := int64(0), 0, sp.acked
	st, err := f.Stat()
	if err == nil {
		size = st.Size()
		_, err = f.Seek(sp.acked, io.SeekStart)
	}
	if err == nil {
		err = eachLine(f, func(_ []byte, _ bool, end int64) bool {
			if lines >= consumed {
				return false
			}
			lines, off = lines+1, sp.acked+end
			return true
		})
	}
	_ = f.Close()
	if err != nil {
		return 0, err
	}
	if off >= size {
		return 0, sp.rewrite(nil)
	}
	if off >= decisionAckCompactMin && 2*off >= size {
		return sp.compact(off)
	}
	if err := sp.writeAck(off); err != nil {
		return 0, err
	}
	sp.records, sp.bytes, sp.acked, sp.ackedRecords = max(sp.records-lines, 0), max(sp.bytes-(off-sp.acked), 0), off, sp.ackedRecords+lines
	return 0, nil
}

// compact rewrites the file from the lines after off. The caller holds sp.mu.
func (sp *decisionSpool) compact(off int64) (lost int, err error) {
	f, err := os.Open(sp.path)
	if err != nil {
		return 0, err
	}
	var rest [][]byte
	_, err = f.Seek(off, io.SeekStart)
	if err == nil {
		err = eachLine(f, func(line []byte, tooLong bool, _ int64) bool {
			if tooLong {
				lost++
			} else {
				rest = append(rest, append([]byte(nil), line...))
			}
			return true
		})
	}
	_ = f.Close()
	if err != nil {
		return 0, err
	}
	return lost, sp.rewrite(rest)
}

// clear empties the spool and returns how many records it held.
func (sp *decisionSpool) clear() (int, error) {
	sp.mu.Lock()
	n := sp.records
	sp.mu.Unlock()
	if err := sp.rewriteLocked(nil); err != nil {
		return 0, err
	}
	return n, nil
}

func (sp *decisionSpool) rewriteLocked(lines [][]byte) error {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	return sp.rewrite(lines)
}

// rewrite replaces the file with lines. The caller holds sp.mu, or owns sp before it is shared.
func (sp *decisionSpool) rewrite(lines [][]byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(sp.path), sp.tmpPrefix()+"-*.tmp")
	if err != nil {
		return err
	}
	var size int64
	w := bufio.NewWriter(tmp)
	for _, l := range lines {
		_, _ = w.Write(l)
		_ = w.WriteByte('\n')
		size += int64(len(l)) + 1
	}
	err = w.Flush()
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// The cursor goes, durably, before the new file takes the old one's place: a cursor that outlived the
		// swap would skip the first records of the new file. Gone before it, a crash replays the old file whole.
		switch rerr := os.Remove(sp.ackPath()); {
		case rerr == nil:
			syncDir(filepath.Dir(sp.path))
		case !errors.Is(rerr, os.ErrNotExist):
			err = rerr
		}
	}
	if err == nil {
		err = os.Rename(tmp.Name(), sp.path)
	}
	if err == nil {
		syncDir(filepath.Dir(sp.path))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	sp.records, sp.bytes, sp.acked, sp.ackedRecords = len(lines), size, 0, 0
	return nil
}

// openSpool opens the proxy's spool, unless it is off; a spool that cannot be opened leaves the proxy as it
// was before the spool, with one line naming the error.
func (s *decisionSink) openSpool(runID uuid.UUID) {
	dir := decisionSpoolDir()
	if dir == "" {
		return
	}
	sp, bad, err := openDecisionSpool(dir, runID)
	if err != nil {
		slog.Warn("egress proxy: the decision spool is off", slog.String("err", err.Error()))
		return
	}
	s.spool = sp
	s.dropped.Add(bad)
}

// spoolHasRoom reports whether recs fit the spool, in which case the last attempt at them goes without the
// final mark.
func (s *decisionSink) spoolHasRoom(recs []batchRecord) bool {
	if s.spool == nil {
		return false
	}
	var size int64
	for _, r := range recs {
		size += int64(len(r.body)) + 1
	}
	return s.spool.room(len(recs), size)
}

// startSpoolDrain starts the drain goroutine, when there is a spool.
func (s *decisionSink) startSpoolDrain() {
	if s.spool == nil {
		return
	}
	s.drainStop = make(chan struct{})
	s.drainKick = make(chan struct{}, 1)
	s.drainWG.Add(1)
	go s.drainLoop()
}

// kickDrain asks the drain to look now: the control plane answered after a failure.
func (s *decisionSink) kickDrain() {
	if s.drainKick == nil {
		return
	}
	select {
	case s.drainKick <- struct{}{}:
	default:
	}
}

func (s *decisionSink) drainStopped() bool {
	select {
	case <-s.drainStop:
		return true
	default:
		return false
	}
}

// drainLoop replays the spool: when kicked, and every decisionDrainEvery while records remain, waiting longer
// (1, 2, 4 ... capped) after a failure.
func (s *decisionSink) drainLoop() {
	defer s.drainWG.Done()
	wait, backoff := decisionDrainEvery, time.Duration(0)
	for {
		t := time.NewTimer(wait)
	waiting:
		for {
			select {
			case <-s.drainStop:
				t.Stop()
				return
			case <-s.drainKick:
				if backoff > 0 {
					continue // a failure's wait is neither cut short nor stretched by an answer from the worker
				}
				t.Stop()
				break waiting
			case <-t.C:
				break waiting
			}
		}
		switch s.drainSpool(s.drainStopped) {
		case drainFailed:
			backoff = min(max(backoff*2, decisionDrainBackoffMin), decisionDrainBackoffMax)
			wait = backoff
		default:
			backoff, wait = 0, decisionDrainEvery
		}
	}
}

type drainResult int

const (
	drainDone   drainResult = iota // nothing left, or nothing to do now
	drainFailed                    // a replay got no usable answer: the records stay
)

// drainSpool replays spooled records, one batch at a time, until none are left, one cannot be delivered, or
// stop says to give up.
func (s *decisionSink) drainSpool(stop func() bool) drainResult {
	for s.spool.pending() > 0 {
		if stop() {
			return drainDone
		}
		if s.batchMax.Load() < 2 {
			return drainDone // no advertisement, no replay
		}
		lines, consumed, bad, err := s.spool.head(MaxDecisionBatch, maxBatchBody)
		if err != nil {
			slog.Warn("egress proxy: the decision spool cannot be read", slog.String("err", err.Error()))
			return drainFailed
		}
		if consumed == 0 {
			return drainDone
		}
		var drop uint64
		if len(lines) > 0 {
			code, advertised, err := s.postReplay(lines)
			switch {
			case err == nil && !advertised:
				return drainDone // the answer read no batch: keep the records, resume once one advertises again
			case err != nil || code == 429 || code/100 == 5:
				return drainFailed
			case code == 401:
				return drainFailed // the token, not the records, was refused: one that lapsed in an outage is replaced
			case code == 200 || code == 202:
			case code/100 == 2:
				return drainFailed // a success the door never sends: it did not say it took the batch, so keep them
			default:
				drop = uint64(len(lines))
				if code == 400 {
					slog.Warn("egress proxy: the control plane refused a spooled decision batch as malformed",
						slog.Int("status", code), slog.Uint64("records", drop))
				}
			}
		}
		lost, err := s.spool.ack(consumed)
		if err != nil {
			slog.Warn("egress proxy: the decision spool cannot be trimmed", slog.String("err", err.Error()))
			return drainFailed
		}
		s.dropped.Add(drop + uint64(bad) + uint64(lost))
	}
	return drainDone
}

// postReplay posts lines, spooled records, as one batch with the replay mark and without the final one.
func (s *decisionSink) postReplay(lines [][]byte) (int, bool, error) {
	var body bytes.Buffer
	body.WriteString(`{"records":[`)
	for i, l := range lines {
		if i > 0 {
			body.WriteByte(',')
		}
		body.Write(l)
	}
	body.WriteString(`]}`)
	return s.postBatchBodyWith(body.Bytes(), false, false, true)
}

// stopSpool stops the drain, then replays what it can until ctx is done, and counts what is left dropped.
func (s *decisionSink) stopSpool(done func() bool) {
	if s.spool == nil {
		return
	}
	if s.drainStop != nil {
		close(s.drainStop)
		s.drainWG.Wait()
	}
	s.drainSpool(done)
	if n, err := s.spool.clear(); err != nil {
		slog.Warn("egress proxy: the decision spool cannot be emptied", slog.String("err", err.Error()))
	} else if n > 0 {
		s.dropped.Add(uint64(n))
		slog.Warn("egress proxy: decisions still in the spool at close were dropped", slog.Int("records", n))
	}
}
