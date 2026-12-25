// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/spoolowner"
)

func init() {
	// No test writes the real spool directory. A test that wants a spool opens its own.
	decisionSpoolDir = func() string { return "" }
}

// spooledSink is a paused sink with a spool in a temporary directory; start runs the worker.
func spooledSink(t *testing.T, c *stubCP, n int) (*decisionSink, func()) {
	t.Helper()
	s, start := pausedSink(c, n, "tok")
	sp, bad, err := openDecisionSpool(t.TempDir(), uuid.New())
	if err != nil || bad != 0 {
		t.Fatalf("open spool: %v (bad %d)", err, bad)
	}
	s.spool = sp
	return s, start
}

// failBatches answers every batch post that is not a replay with status, and every other post with 202.
func failBatches(status int) func(int, cpPost) (int, bool) {
	return func(_ int, p cpPost) (int, bool) {
		if p.batch && !p.replay {
			return status, true
		}
		return http.StatusAccepted, true
	}
}

func spoolFile(t *testing.T, s *decisionSink) string {
	t.Helper()
	b, err := os.ReadFile(s.spool.path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A batch whose every attempt failed is kept in the spool with its ids and times, and is not counted dropped.
func TestDecisionSpool_FinalAttemptSpoolsNotDrops(t *testing.T) {
	fastBackoff(t)
	c := newStubCP(t, failBatches(http.StatusServiceUnavailable))
	s, start := spooledSink(t, c, 16)
	for i := range 3 {
		s.emit(hostLog(i))
	}
	start()
	closeSinkKeepingSpool(t, s)
	if d := s.droppedCount(); d != 0 {
		t.Fatalf("dropped %d, want 0: the batch is in the spool", d)
	}
	// The first record goes alone, before the control plane has said it takes batches; the other two are the batch.
	if n := s.spool.pending(); n != 2 {
		t.Fatalf("the spool holds %d records, want 2", n)
	}
	var tries []cpPost
	for _, p := range c.got() {
		if p.batch {
			tries = append(tries, p)
		}
	}
	if len(tries) != 4 {
		t.Fatalf("batch attempts %d, want 4", len(tries))
	}
	for i, p := range tries {
		if p.final {
			t.Errorf("attempt %d carries the final mark though the spool had room", i+1)
		}
	}
	for _, r := range tries[3].records {
		if !strings.Contains(spoolFile(t, s), r.ID.String()) {
			t.Errorf("record %s is not in the spool", r.ID)
		}
	}
}

// A batch the token check refused (401, no batch header: it answers before the door) is spooled, not dropped,
// and lands once a token is accepted.
func TestDecisionSpool_RefusedTokenKeepsBatch(t *testing.T) {
	fastBackoff(t)
	var lapsed atomic.Bool
	lapsed.Store(true)
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if p.batch && lapsed.Load() {
			return http.StatusUnauthorized, false
		}
		return http.StatusAccepted, true
	})
	s, start := spooledSink(t, c, 16)
	for i := range 3 {
		s.emit(hostLog(i))
	}
	start()
	closeSinkKeepingSpool(t, s)
	if res := s.drainSpool(func() bool { return false }); res != drainFailed {
		t.Fatalf("drain while the token is refused = %v, want it to wait", res)
	}
	if d, n := s.droppedCount(), s.spool.pending(); d != 0 || n != 2 {
		t.Fatalf("dropped %d, spooled %d; want 0 and 2", d, n)
	}
	lapsed.Store(false)
	if res := s.drainSpool(func() bool { return false }); res != drainDone || s.spool.pending() != 0 || s.droppedCount() != 0 {
		t.Fatalf("drain after the token is accepted: %v, %d held, %d dropped", res, s.spool.pending(), s.droppedCount())
	}
}

// closeSinkKeepingSpool closes the sink's worker the way closeSink does, but without stopSpool's clearing:
// the tests below read what the spool holds after the last attempt.
func closeSinkKeepingSpool(t *testing.T, s *decisionSink) {
	t.Helper()
	s.mu.Lock()
	s.closed = true
	close(s.ch)
	s.mu.Unlock()
	s.wg.Wait()
}

// The drain posts the spooled records with their own ids and times, marked as a replay and not final, and
// acknowledges them only on an answer that landed.
func TestDecisionSpool_DrainKeepsIDsAndTimes(t *testing.T) {
	fastBackoff(t)
	c := newStubCP(t, failBatches(http.StatusServiceUnavailable))
	s, start := spooledSink(t, c, 16)
	for i := range 3 {
		s.emit(hostLog(i))
	}
	start()
	closeSinkKeepingSpool(t, s)
	var first cpPost
	for _, p := range c.got() {
		if p.batch {
			first = p
		}
	}
	if res := s.drainSpool(func() bool { return false }); res != drainDone {
		t.Fatalf("drain = %v", res)
	}
	if n := s.spool.pending(); n != 0 {
		t.Fatalf("the spool still holds %d records after a landed replay", n)
	}
	var replays []cpPost
	for _, p := range c.got() {
		if p.replay {
			replays = append(replays, p)
		}
	}
	if len(replays) != 1 || replays[0].final || len(replays[0].records) != 2 {
		t.Fatalf("%d replays (first: final %v, %d records), want one non-final batch of 2", len(replays), replays[0].final, len(replays[0].records))
	}
	for i, r := range replays[0].records {
		if r.ID != first.records[i].ID || !r.Time.Equal(first.records[i].Time) {
			t.Errorf("record %d: id %s time %v, want the first attempt's %s %v", i, r.ID, r.Time, first.records[i].ID, first.records[i].Time)
		}
	}
}

// No advertisement, no replay: a drain with the control plane's mode unknown posts nothing, and an answer
// without the advertisement stops it and keeps the records.
func TestDecisionSpool_DrainNeedsAdvertisement(t *testing.T) {
	fastBackoff(t)
	c := newStubCP(t, failBatches(http.StatusServiceUnavailable))
	s, start := spooledSink(t, c, 16)
	for i := range 3 {
		s.emit(hostLog(i))
	}
	start()
	closeSinkKeepingSpool(t, s)
	posts := len(c.got())
	s.batchMax.Store(0)
	if res := s.drainSpool(func() bool { return false }); res != drainDone || len(c.got()) != posts || s.spool.pending() != 2 {
		t.Fatalf("a drain with no advertisement posted or lost records: %v, %d posts, %d held", res, len(c.got())-posts, s.spool.pending())
	}
	c.answer = func(int, cpPost) (int, bool) { return http.StatusAccepted, false }
	s.batchMax.Store(MaxDecisionBatch)
	if res := s.drainSpool(func() bool { return false }); res != drainDone || s.spool.pending() != 2 || s.batchMax.Load() != 0 {
		t.Fatalf("a header-less answer: %v, %d held, mode %d; want the records kept and the mode single", res, s.spool.pending(), s.batchMax.Load())
	}
}

// The status table of the drain (answers with the advertisement).
func TestDecisionSpool_DrainStatusTable(t *testing.T) {
	logs := captureSlog(t)
	for _, tc := range []struct {
		status  int
		failed  bool // the records stay and the drain backs off
		dropped uint64
		warn    bool
	}{
		{http.StatusAccepted, false, 0, false},
		{http.StatusOK, false, 0, false},
		{http.StatusTooManyRequests, true, 0, false},
		{http.StatusServiceUnavailable, true, 0, false},
		{http.StatusBadGateway, true, 0, false},
		{http.StatusBadRequest, false, 2, true},
		{http.StatusUnauthorized, true, 0, false},
		{http.StatusForbidden, false, 2, false},
		{http.StatusNotFound, false, 2, false},
		{http.StatusRequestEntityTooLarge, false, 2, false},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			logs.Reset()
			c := newStubCP(t, func(int, cpPost) (int, bool) { return tc.status, true })
			s, _ := spooledSink(t, c, 4)
			if err := s.spool.append([]batchRecord{mustRecord(t, 0), mustRecord(t, 1)}); err != nil {
				t.Fatal(err)
			}
			s.batchMax.Store(MaxDecisionBatch)
			res := s.drainSpool(func() bool { return false })
			if failed := res == drainFailed; failed != tc.failed {
				t.Fatalf("drain failed = %v, want %v", failed, tc.failed)
			}
			wantHeld := 0
			if tc.failed {
				wantHeld = 2
			}
			if s.spool.pending() != wantHeld || s.droppedCount() != tc.dropped {
				t.Fatalf("held %d dropped %d, want %d and %d", s.spool.pending(), s.droppedCount(), wantHeld, tc.dropped)
			}
			if got := strings.Count(logs.String(), "refused a spooled decision batch"); (got == 1) != tc.warn || got > 1 {
				t.Fatalf("warn lines %d, want warn=%v: %s", got, tc.warn, logs.String())
			}
		})
	}
	t.Run("no response", func(t *testing.T) {
		c := newStubCP(t, nil)
		s, _ := spooledSink(t, c, 4)
		if err := s.spool.append([]batchRecord{mustRecord(t, 0)}); err != nil {
			t.Fatal(err)
		}
		s.batchMax.Store(MaxDecisionBatch)
		c.srv.Close()
		if res := s.drainSpool(func() bool { return false }); res != drainFailed || s.spool.pending() != 1 || s.droppedCount() != 0 {
			t.Fatalf("no response: %v, %d held, %d dropped; want failed, 1, 0", res, s.spool.pending(), s.droppedCount())
		}
	})
}

func mustRecord(t *testing.T, i int) batchRecord {
	t.Helper()
	r, err := encodeBatchRecord(queuedDecision{log: hostLog(i), id: uuid.New(), at: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A batch the spool cannot take is dropped and counted once: when the spool has no room the last attempt carries
// the final mark, and when an append the spool had room for is refused the drop count carries the batch. The
// summary reports the two records once either way.
func TestDecisionSpool_FullSpoolReportsDropOnce(t *testing.T) {
	fastBackoff(t)
	for name, prep := range map[string]func(*testing.T, *decisionSink){
		"no room": func(_ *testing.T, s *decisionSink) { s.spool.bytes = decisionSpoolMaxBytes - 1 },
		"append refused": func(t *testing.T, s *decisionSink) {
			s.spool.path = filepath.Join(t.TempDir(), "gone", "decisions-x.jsonl")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var summaries atomic.Int32
			c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
				if !p.batch {
					if strings.Contains(p.single.RuleSource, "dropped-decisions-2") {
						summaries.Add(1)
					}
					return http.StatusAccepted, true
				}
				return http.StatusServiceUnavailable, true
			})
			s, start := spooledSink(t, c, 16)
			prep(t, s)
			for i := range 3 {
				s.emit(hostLog(i))
			}
			start()
			closeSink(t, s)
			if d := s.droppedCount(); d != 2 {
				t.Fatalf("dropped %d, want 2", d)
			}
			if summaries.Load() != 1 {
				t.Fatalf("summaries naming 2 drops: %d, want 1", summaries.Load())
			}
		})
	}
}

// A directory that cannot be opened turns the spool off: one log line naming the error and nothing else, and
// the batch path is part 1's.
func TestDecisionSpool_UnopenableDirFallsBack(t *testing.T) {
	logs := captureSlog(t)
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	decisionSpoolDir = func() string { return filepath.Join(file, "sub") }
	t.Cleanup(func() { decisionSpoolDir = func() string { return "" } })
	c := newStubCP(t, nil)
	s := newDecisionSink(c.srv.URL, newTokenSource("tok"), 4, c.srv.Client(), nil)
	if s.spool != nil {
		t.Fatal("the spool opened in a directory under a regular file")
	}
	if got := strings.Count(logs.String(), "the decision spool is off"); got != 1 {
		t.Fatalf("log lines %d, want one: %s", got, logs.String())
	}
	closeSink(t, s)
}

// What the spool still holds at close is replayed within the budget, and what could not be is counted dropped
// in the final summary and the file emptied.
func TestDecisionSpool_CloseCountsRemainder(t *testing.T) {
	fastBackoff(t)
	var summaries atomic.Int32
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if !p.batch {
			if strings.Contains(p.single.RuleSource, "dropped-decisions-2") {
				summaries.Add(1)
			}
			return http.StatusAccepted, true
		}
		return http.StatusServiceUnavailable, true
	})
	s, start := spooledSink(t, c, 16)
	for i := range 3 {
		s.emit(hostLog(i))
	}
	start()
	closeSink(t, s)
	if n := s.spool.pending(); n != 0 {
		t.Fatalf("the spool holds %d records after close", n)
	}
	if d := s.droppedCount(); d != 2 {
		t.Fatalf("dropped %d, want the 2 left in the spool", d)
	}
	if summaries.Load() != 1 {
		t.Fatalf("summaries naming 2 drops: %d, want 1", summaries.Load())
	}
}

// A line that does not decode is counted once and skipped, at open and at read, and never logged.
func TestDecisionSpool_BadLinesCountedOnce(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sp.append([]batchRecord{mustRecord(t, 0)}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(sp.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{not json\n")
	_ = f.Close()
	if err := sp.append([]batchRecord{mustRecord(t, 1)}); err != nil {
		t.Fatal(err)
	}
	lines, consumed, bad, err := sp.head(10, maxBatchBody)
	if err != nil || len(lines) != 2 || consumed != 3 || bad != 1 {
		t.Fatalf("read: %d lines, consumed %d, bad %d, %v; want 2, 3, 1", len(lines), consumed, bad, err)
	}
	reopened, badAtOpen, err := openDecisionSpool(dir, runID)
	if err != nil || badAtOpen != 1 || reopened.pending() != 2 {
		t.Fatalf("reopen: bad %d, %d held, %v; want 1 and 2", badAtOpen, reopened.pending(), err)
	}
	if _, _, again, _ := reopened.head(10, maxBatchBody); again != 0 {
		t.Fatalf("the bad line is still in the file: %d", again)
	}
}

// The spool's log lines name an error or a count and never a host, a path of a request, a token or a body.
func TestDecisionSpool_LogsNoData(t *testing.T) {
	fastBackoff(t)
	const token, host, path = "tok-SECRET-spool", "secret-spool-host.example", "/secret/spool/path"
	logs := captureSlog(t)
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadRequest} {
		c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
			if p.batch {
				return status, true
			}
			return http.StatusAccepted, true
		})
		s, start := pausedSink(c, 16, token)
		sp, _, err := openDecisionSpool(t.TempDir(), uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		s.spool = sp
		for range 2 {
			s.emit(decisionLog(egress.Request{RunID: uuid.New(), Host: host, Path: path, Method: "GET"}, egress.Deny, "policy:denied"))
		}
		start()
		closeSink(t, s) // replays, fails, and counts what is left at close
	}
	out := logs.String()
	if !strings.Contains(out, "spool") {
		t.Fatalf("the capture saw no spool line; the test proves nothing: %q", out)
	}
	for _, secret := range []string{token, host, path} {
		if strings.Contains(out, secret) {
			t.Fatalf("a log line names %q: %s", secret, out)
		}
	}
}

// With an open spool that has room the last attempt has no final mark; with the spool off, full or a relayed
// batch it has one.
func TestDecisionSpool_NoFinalMarkWhileSpoolHasRoom(t *testing.T) {
	fastBackoff(t)
	for name, setup := range map[string]struct {
		prep      func(*decisionSink)
		wantFinal bool
	}{
		"room":  {func(*decisionSink) {}, false},
		"off":   {func(s *decisionSink) { s.spool = nil }, true},
		"full":  {func(s *decisionSink) { s.spool.records = decisionSpoolMaxRecords }, true},
		"bytes": {func(s *decisionSink) { s.spool.bytes = decisionSpoolMaxBytes }, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newStubCP(t, failBatches(http.StatusServiceUnavailable))
			s, start := spooledSink(t, c, 16)
			setup.prep(s)
			s.emit(hostLog(0))
			s.emit(hostLog(1))
			start()
			closeSinkKeepingSpool(t, s)
			var last cpPost
			for _, p := range c.got() {
				if p.batch {
					last = p
				}
			}
			if last.final != setup.wantFinal {
				t.Fatalf("last attempt final mark = %v, want %v", last.final, setup.wantFinal)
			}
		})
	}
}

// The spool is trimmed only by an answer that landed the batch: 200 and 202 trim it, and no other status, 204
// included, nor a transport failure, removes a record that was not also counted dropped.
func TestDecisionSpool_AckOnlyOn200Or202(t *testing.T) {
	for _, tc := range []struct {
		status  int
		trimmed bool
	}{
		{http.StatusOK, true},
		{http.StatusAccepted, true},
		{http.StatusNoContent, false}, // a success the door never sends does not say it took the batch
		{http.StatusTooManyRequests, false},
		{http.StatusServiceUnavailable, false},
	} {
		c := newStubCP(t, func(int, cpPost) (int, bool) { return tc.status, true })
		s, _ := spooledSink(t, c, 4)
		if err := s.spool.append([]batchRecord{mustRecord(t, 0), mustRecord(t, 1)}); err != nil {
			t.Fatal(err)
		}
		s.batchMax.Store(MaxDecisionBatch)
		s.drainSpool(func() bool { return false })
		if got := s.spool.pending() == 0; got != tc.trimmed || s.droppedCount() != 0 {
			t.Errorf("status %d: trimmed %v dropped %d, want trimmed %v and no drops", tc.status, got, s.droppedCount(), tc.trimmed)
		}
	}
}

// A line longer than a batch may be is skipped and counted dropped, once, and the records after it still drain.
func TestDecisionSpool_OverlongLineSkippedAndCounted(t *testing.T) {
	c := newStubCP(t, func(int, cpPost) (int, bool) { return http.StatusAccepted, true })
	s, _ := spooledSink(t, c, 4)
	s.batchMax.Store(MaxDecisionBatch)
	if err := s.spool.append([]batchRecord{mustRecord(t, 0)}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(s.spool.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(strings.Repeat("a", maxBatchBody+10) + "\n")
	_ = f.Close()
	if err := s.spool.append([]batchRecord{mustRecord(t, 1)}); err != nil {
		t.Fatal(err)
	}
	if res := s.drainSpool(func() bool { return false }); res != drainDone {
		t.Fatalf("drain = %v, want done", res)
	}
	posted := 0
	for _, p := range c.got() {
		posted += len(p.records)
	}
	if s.droppedCount() != 1 || posted != 2 {
		t.Fatalf("dropped %d, posted %d records; want 1 and 2", s.droppedCount(), posted)
	}
	if left, _, _, err := s.spool.head(10, maxBatchBody); err != nil || len(left) != 0 {
		t.Fatalf("%d lines left, %v; want none", len(left), err)
	}
}

// Lines the caps leave out at open, and lines that do not decode, are counted dropped, not lost silently.
func TestDecisionSpool_OpenCountsLinesPastTheCaps(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	line := append(append([]byte(nil), mustRecord(t, 0).body...), '\n')
	f, err := os.OpenFile(sp.path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(bytes.Repeat(line, decisionSpoolMaxRecords+3))
	_, _ = f.WriteString("{not json\n")
	_ = f.Close()
	reopened, dropped, err := openDecisionSpool(dir, runID)
	if err != nil || dropped != 4 || reopened.pending() != decisionSpoolMaxRecords {
		t.Fatalf("reopen: dropped %d, held %d, %v; want 4 and %d", dropped, reopened.pending(), err, decisionSpoolMaxRecords)
	}
}

// A kick that arrives during a failure's wait does not stretch it: while the control plane keeps flapping the
// drain still runs when the wait it began ends.
func TestDecisionSpool_KickDuringBackoffDoesNotStretchTheWait(t *testing.T) {
	prevEvery, prevMin := decisionDrainEvery, decisionDrainBackoffMin
	decisionDrainEvery, decisionDrainBackoffMin = 5*time.Millisecond, 600*time.Millisecond
	t.Cleanup(func() { decisionDrainEvery, decisionDrainBackoffMin = prevEvery, prevMin })
	var replays atomic.Int32
	c := newStubCP(t, func(_ int, p cpPost) (int, bool) {
		if p.replay && replays.Add(1) == 1 {
			return http.StatusServiceUnavailable, true
		}
		return http.StatusAccepted, true
	})
	s, _ := spooledSink(t, c, 4)
	s.batchMax.Store(MaxDecisionBatch)
	if err := s.spool.append([]batchRecord{mustRecord(t, 0), mustRecord(t, 1)}); err != nil {
		t.Fatal(err)
	}
	s.startSpoolDrain()
	defer func() { close(s.drainStop); s.drainWG.Wait() }()
	deadline := time.Now().Add(2500 * time.Millisecond)
	for s.spool.pending() > 0 && time.Now().Before(deadline) {
		s.kickDrain() // a kick every few milliseconds, from the flapping control plane
		time.Sleep(20 * time.Millisecond)
	}
	if n := s.spool.pending(); n != 0 || replays.Load() != 2 {
		t.Fatalf("%d records left after %d replays; want the second replay, after the first one's 600ms wait, to drain them", n, replays.Load())
	}
}

// A write that fails part way leaves nothing behind for the next append to join onto.
func TestDecisionSpool_PartialWriteIsTruncated(t *testing.T) {
	sp, _, err := openDecisionSpool(t.TempDir(), uuid.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := sp.append([]batchRecord{mustRecord(t, 0)}); err != nil {
		t.Fatal(err)
	}
	prev := decisionSpoolWrite
	decisionSpoolWrite = func(f *os.File, buf []byte) (int, error) {
		n, _ := f.Write(buf[:len(buf)/2])
		return n, errors.New("no space left on device")
	}
	err = sp.append([]batchRecord{mustRecord(t, 1)})
	decisionSpoolWrite = prev
	if err == nil {
		t.Fatal("a failed write reported success")
	}
	if err := sp.append([]batchRecord{mustRecord(t, 2)}); err != nil {
		t.Fatal(err)
	}
	lines, consumed, bad, err := sp.head(10, maxBatchBody)
	if err != nil || len(lines) != 2 || consumed != 2 || bad != 0 {
		t.Fatalf("read: %d lines, consumed %d, bad %d, %v; want 2, 2, 0", len(lines), consumed, bad, err)
	}
	if sp.pending() != 2 {
		t.Fatalf("pending %d, want 2", sp.pending())
	}
}

// The spool's directory is this account's alone: a link or another account's directory is refused, and one of its
// own that others can enter is closed to them. So is a file in it that is not this account's plain file.
func TestDecisionSpool_DirectoryIsThisAccountsAlone(t *testing.T) {
	run, tmp := uuid.New(), t.TempDir()
	file := "decisions-" + run.String() + ".jsonl"
	for name, prepare := range map[string]func(t *testing.T, dir string){
		"link to a directory": func(t *testing.T, dir string) {
			if err := os.Symlink(t.TempDir(), dir); err != nil {
				t.Skip(err)
			}
		},
		"another account's directory": func(t *testing.T, dir string) {
			if runtime.GOOS == "windows" {
				t.Skip("no owning user")
			}
			if err := os.Mkdir(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			spoolowner.ProcessUID = func() int { return os.Geteuid() + 1 }
			t.Cleanup(func() { spoolowner.ProcessUID = os.Geteuid })
		},
		"link to a file": func(t *testing.T, dir string) {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), filepath.Join(dir, file)); err != nil {
				t.Skip(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(tmp, strings.ReplaceAll(name, " ", "-"))
			prepare(t, dir)
			if _, _, err := openDecisionSpool(dir, run); err == nil {
				t.Fatal("the spool opened")
			}
		})
	}
	dir := filepath.Join(tmp, "own")
	for _, mode := range []os.FileMode{0, 0o770} { // made by the open, and widened after it
		if mode != 0 {
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := openDecisionSpool(dir, run); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Stat(dir); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700) {
			t.Fatalf("directory after the open: %v, %v; want 0700", fi.Mode(), err)
		}
	}
}

// The largest file and a rewrite's copy of it fit the 64 MiB /tmp a proxy container has on Docker, with room to spare.
func TestDecisionSpool_FileAndItsRewriteFitTheContainersTmp(t *testing.T) {
	if 2*decisionSpoolMaxBytes > 60<<20 {
		t.Fatalf("a %d byte spool and its copy leave no room in 64 MiB", decisionSpoolMaxBytes)
	}
}

// A temporary file a crash left is removed at open, and only this run's.
func TestDecisionSpool_OpenRemovesStaleTemporaryFiles(t *testing.T) {
	dir, run, other := t.TempDir(), uuid.New(), uuid.New()
	stale := filepath.Join(dir, "decisions-"+run.String()+"-123.tmp")
	foreign := filepath.Join(dir, "decisions-"+other.String()+"-456.tmp")
	for _, name := range []string{stale, foreign} {
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := openDecisionSpool(dir, run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("this run's stale temporary file is still there: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("another run's temporary file was removed: %v", err)
	}
}

// A spool whose last record lost its newline (a write cut short after the record's bytes) is closed with one
// at open, so the record after it is a line of its own and both replay.
func TestDecisionSpool_OpenTerminatesALastRecordWithoutANewline(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	first, second := mustRecord(t, 0), mustRecord(t, 1)
	if err := os.WriteFile(sp.path, first.body, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, bad, err := openDecisionSpool(dir, runID)
	if err != nil || bad != 0 {
		t.Fatalf("reopen: %v (bad %d), want the unterminated record kept", err, bad)
	}
	if err := reopened.append([]batchRecord{second}); err != nil {
		t.Fatal(err)
	}
	lines, consumed, badLines, err := reopened.head(10, maxBatchBody)
	if err != nil || len(lines) != 2 || consumed != 2 || badLines != 0 {
		t.Fatalf("head: %d lines, consumed %d, bad %d, %v; want both records", len(lines), consumed, badLines, err)
	}
	for i, want := range []batchRecord{first, second} {
		var got DecisionRecord
		if err := json.Unmarshal(lines[i], &got); err != nil || got.ID != want.q.id {
			t.Fatalf("line %d is %v (%v), want record %s", i, got.ID, err, want.q.id)
		}
	}
}

// spoolIDs is the record ids of the lines head returns, in order.
func spoolIDs(t *testing.T, sp *decisionSpool) []uuid.UUID {
	t.Helper()
	lines, _, bad, err := sp.head(100, maxBatchBody)
	if err != nil || bad != 0 {
		t.Fatalf("head: bad %d, %v", bad, err)
	}
	var ids []uuid.UUID
	for _, l := range lines {
		var rec DecisionRecord
		if err := json.Unmarshal(l, &rec); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.ID)
	}
	return ids
}

func sameIDs(got []uuid.UUID, want ...batchRecord) bool {
	if len(got) != len(want) {
		return false
	}
	for i, w := range want {
		if got[i] != w.q.id {
			return false
		}
	}
	return true
}

// An acknowledgement moves a cursor and leaves the file as it is, so draining a backlog does not copy what is
// left for every batch; the cursor is what a restart reads, and a cursor that is gone or off a line start
// replays from the first record.
func TestDecisionSpool_AckMovesACursorWithoutRewritingTheFile(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	recs := []batchRecord{mustRecord(t, 0), mustRecord(t, 1), mustRecord(t, 2)}
	if err := sp.append(recs); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(sp.path)
	if err != nil {
		t.Fatal(err)
	}
	if lost, err := sp.ack(1); err != nil || lost != 0 {
		t.Fatalf("ack: lost %d, %v", lost, err)
	}
	if after, _ := os.ReadFile(sp.path); !bytes.Equal(before, after) {
		t.Fatal("the acknowledgement rewrote the spool file")
	}
	if sp.pending() != 2 || !sameIDs(spoolIDs(t, sp), recs[1:]...) {
		t.Fatalf("after the ack: %d held, ids %v; want the last two records", sp.pending(), spoolIDs(t, sp))
	}
	reopen := func() *decisionSpool {
		t.Helper()
		sp, bad, err := openDecisionSpool(dir, runID)
		if err != nil || bad != 0 {
			t.Fatalf("reopen: bad %d, %v", bad, err)
		}
		return sp
	}
	re := reopen()
	if re.pending() != 2 || !sameIDs(spoolIDs(t, re), recs[1:]...) {
		t.Fatalf("after a restart: %d held, ids %v; want the last two records", re.pending(), spoolIDs(t, re))
	}
	if _, err := os.Stat(re.ackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor after the restart cut the acknowledged prefix: %v", err)
	}
	// A cursor off a line start is no cursor: every record is replayed.
	if err := os.WriteFile(re.ackPath(), []byte("5"), 0o600); err != nil {
		t.Fatal(err)
	}
	re = reopen()
	if re.pending() != 2 || !sameIDs(spoolIDs(t, re), recs[1:]...) {
		t.Fatalf("with a cursor inside a line: %d held, want both", re.pending())
	}
	if _, err := re.ack(2); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(re.path); err != nil || st.Size() != 0 {
		t.Fatalf("after every record is acknowledged the file is %v bytes, %v; want empty", st, err)
	}
	if _, err := os.Stat(re.ackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor after the file was emptied: %v", err)
	}
}

// The acknowledged prefix counts against the caps, so a spool that was acknowledged in part and then filled
// to its caps is still whole when its cursor is lost: a reopen reads the file from the start and drops nothing.
func TestDecisionSpool_ReopenWithoutTheCursorDropsNothingAtTheCaps(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	one := mustRecord(t, 0)
	fill := func(n int) []batchRecord { return slicesRepeat(one, n) }
	if err := sp.append(fill(100)); err != nil {
		t.Fatal(err)
	}
	if _, err := sp.ack(60); err != nil {
		t.Fatal(err)
	}
	if err := sp.append(fill(decisionSpoolMaxRecords - 40)); err != nil {
		t.Fatalf("append up to the cap after an acknowledgement: %v", err)
	}
	if err := sp.append(fill(1)); !errors.Is(err, errDecisionSpoolFull) {
		t.Fatalf("append past the cap = %v, want the spool full", err)
	}
	_ = os.Remove(sp.ackPath())
	re, bad, err := openDecisionSpool(dir, runID)
	if err != nil || bad != 0 || re.pending() != decisionSpoolMaxRecords {
		t.Fatalf("reopen without the cursor: bad %d, %d held, %v; want 0 and %d", bad, re.pending(), err, decisionSpoolMaxRecords)
	}
}

func slicesRepeat(r batchRecord, n int) []batchRecord {
	out := make([]batchRecord, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// Once the acknowledged prefix is a megabyte and half the file it is cut away, the cursor with it, and what
// was not acknowledged is the whole of the new file.
func TestDecisionSpool_AckCutsAFilePastItsAcknowledgedPrefix(t *testing.T) {
	dir, runID := t.TempDir(), uuid.New()
	sp, _, err := openDecisionSpool(dir, runID)
	if err != nil {
		t.Fatal(err)
	}
	var recs []batchRecord
	for i := range 14 {
		r, err := encodeBatchRecord(queuedDecision{log: decisionLog(egress.Request{RunID: runID, Host: "h.test", Method: "GET", Path: "/" + strings.Repeat("x", 100<<10)}, egress.Allow, "policy:allowed"), id: uuid.New(), at: time.Now()})
		if err != nil {
			t.Fatal(err, i)
		}
		recs = append(recs, r)
	}
	if err := sp.append(recs); err != nil {
		t.Fatal(err)
	}
	full, _ := os.Stat(sp.path)
	if _, err := sp.ack(8); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(sp.path); st.Size() != full.Size() {
		t.Fatal("a prefix under a megabyte was cut away")
	}
	if _, err := sp.ack(3); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(sp.path); st.Size() >= full.Size() {
		t.Fatalf("file is %d bytes after the cut, was %d", st.Size(), full.Size())
	}
	if _, err := os.Stat(sp.ackPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cursor after the cut: %v", err)
	}
	re, bad, err := openDecisionSpool(dir, runID)
	if err != nil || bad != 0 || re.pending() != 3 || !sameIDs(spoolIDs(t, re), recs[11:]...) {
		t.Fatalf("reopen after the cut: bad %d, %d held, %v; want the last three records", bad, re.pending(), err)
	}
}
