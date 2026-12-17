// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A followed stream across two Servers over one Postgres: two wardynds, each with its own tail map and manifest cache.
// Guarded by WARDYN_TEST_PG (throwawayPGPool); skipped cleanly when unset.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// streamPG is a running run with a complete manifest, and two replicas of one deployment serving the stream.
type streamPG struct {
	l      *maskLab
	a, b   replica
	ta, tb *httptest.Server
	run    types.AgentRun
}

func newStreamPG(t *testing.T) *streamPG {
	t.Helper()
	streamTimers(t)
	p := &streamPG{l: newMaskLab(t)}
	p.a, p.b = p.l.replica(), p.l.replica()
	p.run = p.l.run()
	p.a.dispatch(t, p.run, "stream-secret-value")
	p.serve(t)
	return p
}

// serve starts each replica's router; call it again after a replica's server was changed.
func (p *streamPG) serve(t *testing.T) {
	t.Helper()
	p.ta = httptest.NewServer(panicFails(t, p.a.srv.Handler()))
	p.tb = httptest.NewServer(panicFails(t, p.b.srv.Handler()))
	t.Cleanup(p.ta.Close)
	t.Cleanup(p.tb.Close)
}

// open follows the run on ts as an admin.
func (p *streamPG) open(t *testing.T, ts *httptest.Server, cursor string) *outputStreamConn {
	t.Helper()
	c, code := openOutputStreamAs(t, shortCtx(t, 15*time.Second), ts.URL, p.run.ID, streamBearer(adminToken), cursor, "")
	if code != http.StatusOK {
		t.Fatalf("open the stream: status %d", code)
	}
	return c
}

// chunkEnd waits for the run's chunks of generation gen to reach offset end.
func (p *streamPG) chunkEnd(t *testing.T, gen, end int64) {
	t.Helper()
	waitFor(t, "the chunks to be written", func() bool {
		return p.l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1 AND capture_gen=$2 AND start_off + octet_length(bytes_masked) >= $3`,
			p.run.ID, gen, end) > 0
	})
}

// forget drops rp's tail of the run from its map, as a replica that has gone would.
func forgetTail(rp replica, id uuid.UUID) {
	rp.srv.execOutputs.mu.Lock()
	delete(rp.srv.execOutputs.m, id)
	rp.srv.execOutputs.mu.Unlock()
}

func gapOf(t *testing.T, f outFrame) (from, to int64, reason string) {
	t.Helper()
	var d struct {
		From, To int64
		Reason   string
	}
	if f.event != "gap" || json.Unmarshal([]byte(f.data), &d) != nil {
		t.Fatalf("frame %+v is not a gap", f)
	}
	return d.From, d.To, d.Reason
}

// A terminal run whose chunks are all that is left of its output needs masking coverage to be read from them, on a
// replica that holds no tail: with the manifest uncovered /output answers 503 and writes one refusal row, and with it
// covered it serves the chunks.
func TestRunOutput_TerminalSharedChunksNeedCoverage_pg(t *testing.T) {
	l := newMaskLab(t)
	a, b := l.replica(), l.replica()
	run := l.run()
	a.dispatch(t, run, "shared-chunk-secret")
	writeExecOutput(t, a.srv.openExecOutput(run, false), "shared chunk\n")
	waitFor(t, "the chunk", func() bool { return l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1`, run.ID) > 0 })
	forgetTail(a, run.ID)
	l.recordingRunEnded(run)

	if _, err := l.pool.Exec(t.Context(), `UPDATE run_mask_manifest SET fenced_at = now() WHERE run_id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	code, _, body := l.readOutput(b, run.ID)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, string(authz.ReasonMaskStateUnavailable)) {
		t.Fatalf("uncovered read = %d %s, want 503 mask_state_unavailable", code, body)
	}
	var refusals int
	for _, ev := range l.rec.snapshot() {
		if ev.Action == authz.AuditAction && ev.Target == "runs.output" && ev.Outcome == "denied" && ev.RunID != nil && *ev.RunID == run.ID {
			refusals++
		}
	}
	if refusals != 1 {
		t.Fatalf("masking refusal rows = %d, want 1", refusals)
	}
	if _, err := l.pool.Exec(t.Context(), `UPDATE run_mask_manifest SET fenced_at = NULL WHERE run_id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if code, got, body := l.readOutput(b, run.ID); code != http.StatusOK || got.Output != "shared chunk\n" {
		t.Fatalf("covered read = %d %s, want 200 with the chunks", code, body)
	}
}

// With persistence off, a terminal run's sealed local tail is still served after its manifest is purged, as in
// base: the tail is this process's own memory, not another replica's chunks.
func TestRunOutput_SealedLocalTailServedAfterPurge(t *testing.T) {
	l := newMaskLab(t)
	a := l.replica()
	a.srv.cfg.RunOutputPersistOff = true
	run := l.run()
	a.dispatch(t, run, "sealed-tail-secret")
	writeExecOutput(t, a.srv.openExecOutput(run, false), "kept in memory\n")
	run = l.recordingRunEnded(run)
	a.srv.finishRunOutput(t.Context(), run.ID)
	if _, err := l.pool.Exec(t.Context(), `DELETE FROM run_mask_manifest WHERE run_id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	a.srv.cfg.MaskManifests.Forget(run.ID)
	if code, got, body := l.readOutput(a, run.ID); code != http.StatusOK || got.Output != "kept in memory\n" {
		t.Fatalf("read after the purge = %d %s, want the sealed tail", code, body)
	}
}

// coveredStreamLab is a lab whose replica A keeps its masking state on a pool the test can close.
func coveredStreamLab(t *testing.T) (*streamPG, *pgxpool.Pool) {
	t.Helper()
	streamTimers(t)
	p := &streamPG{l: newMaskLab(t)}
	mp, err := pgxpool.NewWithConfig(t.Context(), p.l.pool.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mp.Close)
	p.a, p.b = p.l.replicaMasking(mp), p.l.replica()
	p.run = p.l.run()
	p.a.dispatch(t, p.run, "stream-secret-value")
	return p, mp
}

// Masking coverage lost under an open stream ends it with nothing more released and one coverage row, both on a
// live run and on a terminal run whose tail is still unsealed.
func TestRunOutputStream_CoverageLostMidStream(t *testing.T) {
	for name, terminal := range map[string]bool{"live": false, "terminal but unsealed": true} {
		t.Run(name, func(t *testing.T) {
			p, mp := coveredStreamLab(t)
			streamLinger(t, time.Hour)
			w := p.a.srv.openExecOutput(p.run, false)
			if terminal {
				p.run = p.l.recordingRunEnded(p.run)
			}
			p.serve(t)
			writeExecOutput(t, w, "pending, no newline")
			c := p.open(t, p.ta, "")
			ticks(5)
			mp.Close()
			noFrames(t, c, "after masking coverage was lost")
			waitFor(t, "the coverage row", func() bool { return p.l.countDenied(p.run.ID, "runs.output.stream") > 0 })
			if n := p.l.countDenied(p.run.ID, "runs.output.stream"); n != 1 {
				t.Fatalf("coverage rows = %d, want 1", n)
			}
		})
	}
}

// countDenied is the number of denied authz rows for door on the run.
func (l *maskLab) countDenied(runID uuid.UUID, door string) int {
	n := 0
	for _, ev := range l.rec.snapshot() {
		if ev.Action == authz.AuditAction && ev.Target == door && ev.Outcome == "denied" && ev.RunID != nil && *ev.RunID == runID {
			n++
		}
	}
	return n
}

// A partial line read while coverage held is not released on a later tick that never re-read it, once coverage is
// lost: the check goes with the bytes until they are out, so nothing is written between an empty tick and the linger.
func TestRunOutputStream_PartialLineNeedsCoverageAtTheLinger(t *testing.T) {
	p, mp := coveredStreamLab(t)
	streamLinger(t, 500*time.Millisecond)
	w := p.a.srv.openExecOutput(p.run, false)
	p.serve(t)
	writeExecOutput(t, w, "partial")
	c := p.open(t, p.ta, "")
	ticks(5) // read and checked while covered, then an empty tick or two
	mp.Close()
	noFrames(t, c, "a partial line after coverage was lost before its linger")
}

// The same, on a replica that holds no tail and reads the chunks another replica wrote, for a terminal run.
func TestRunOutputStream_CoverageLost_TerminalNonOwningReplica_pg(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "chunk one\n")
	gen := p.l.count(`SELECT gen FROM run_output_captures WHERE run_id=$1`, p.run.ID)
	p.chunkEnd(t, int64(gen), 10)
	forgetTail(p.a, p.run.ID)
	p.l.recordingRunEnded(p.run)
	if _, err := p.l.pool.Exec(t.Context(), `UPDATE run_mask_manifest SET fenced_at = now() WHERE run_id = $1`, p.run.ID); err != nil {
		t.Fatal(err)
	}
	c := p.open(t, p.tb, "")
	noFrames(t, c, "chunks read without coverage")
	if n := p.l.countDenied(p.run.ID, "runs.output.stream"); n != 1 {
		t.Fatalf("coverage rows = %d, want 1", n)
	}
}

// An erasure committed on the replica that holds the tail ends the stream on another replica, which releases
// nothing more.
func TestRunOutputStream_EraseOnOtherReplica_pg(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "one\n")
	c := p.open(t, p.tb, "")
	if f, ok := c.next(); !ok || f.line(t).Text != "one\n" {
		t.Fatalf("first event = %+v, %v", f, ok)
	}
	if err := p.a.srv.EraseRunOutputs(t.Context(), []uuid.UUID{p.run.ID}); err != nil {
		t.Fatal(err)
	}
	noFrames(t, c, "after the erasure on the other replica")
}

// A session revoked through one replica ends a stream held by another at its next fence. Both replicas share the
// revocation record, as they share the table.
func TestRunOutputStream_RevokeOnOtherReplica_pg(t *testing.T) {
	p := newStreamPG(t)
	revs := &flippableRevocations{}
	p.a.srv.cfg.SessionRevocations, p.b.srv.cfg.SessionRevocations = revs, revs
	p.serve(t)
	w := p.a.srv.openExecOutput(p.run, false)
	writeExecOutput(t, w, "one\n")
	owner := ssoSession(t, maskOwner, "owner@corp.example", oidc.RoleUser)
	c, code := openOutputStream(t, shortCtx(t, 15*time.Second), p.tb.URL, p.run.ID, owner, "", "")
	if code != http.StatusOK {
		t.Fatalf("open: status %d", code)
	}
	if f, ok := c.next(); !ok || f.line(t).Text != "one\n" {
		t.Fatalf("first event = %+v, %v", f, ok)
	}
	revs.revoked.Store(true) // revoked through replica A
	writeExecOutput(t, w, "after the revocation\n")
	noFrames(t, c, "after the revocation on the other replica")
}

// A replica that takes the run over starts a new capture: the old cursor restarts onto it and gets its bytes, and a
// second reconnect with the new cursor resumes in place.
func TestRunOutputStream_TakeoverRestarts_pg(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), strings.Repeat("x", 8999)+"\n")
	p.chunkEnd(t, 1, 9000)
	tw := p.b.srv.openRecoveryTail(t.Context(), p.run, true)
	writeExecOutput(t, tw, strings.Repeat("y", 299)+"\n")

	c := p.open(t, p.tb, "1:9000")
	if _, _, reason := gapOf(t, mustNext(t, c)); reason != "restarted" {
		t.Fatalf("first event is not a restart")
	}
	f := mustNext(t, c)
	if d := f.line(t); d.Offset != 0 || len(d.Text) != 300 || f.id != "2:300" {
		t.Fatalf("after the restart = %+v id %q, want the new capture's 300 bytes at 2:300", d, f.id)
	}
	writeExecOutput(t, tw, "more\n")
	again := p.open(t, p.tb, "2:300")
	if g := mustNext(t, again); g.event != "output" || g.line(t).Text != "more\n" || g.id != "2:305" {
		t.Fatalf("resumed at %+v, want only the new line, in place", g)
	}
}

func mustNext(t *testing.T, c *outputStreamConn) outFrame {
	t.Helper()
	f, ok := c.next()
	if !ok {
		t.Fatal("the stream closed")
	}
	return f
}

// Generations are ordered by the database, not by a clock: a replica whose clock is an hour behind takes generation 2
// after replica A's 1, and a cursor 1:9000 on either replica restarts onto 2 and serves B's bytes, B's sealed final
// row included.
func TestRunOutputStream_TakeoverLowerClock_pg(t *testing.T) {
	p := newStreamPG(t)
	p.b.srv.cfg.Now = func() time.Time { return time.Now().Add(-time.Hour) }
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), strings.Repeat("x", 8999)+"\n")
	p.chunkEnd(t, 1, 9000)
	tw := p.b.srv.openRecoveryTail(t.Context(), p.run, true)
	if g := p.l.count(`SELECT gen FROM run_output_captures WHERE run_id=$1`, p.run.ID); g != 2 {
		t.Fatalf("generation after the takeover = %d, want 2 whatever the clocks say", g)
	}
	writeExecOutput(t, tw, "b-final\n")
	p.run = p.l.recordingRunEnded(p.run)
	p.b.srv.finishRunOutput(t.Context(), p.run.ID)
	for name, ts := range map[string]*httptest.Server{"A": p.ta, "B": p.tb} {
		c := p.open(t, ts, "1:9000")
		frames := c.drain()
		var text strings.Builder
		restarted := false
		for _, f := range frames {
			switch f.event {
			case "gap":
				restarted = restarted || strings.Contains(f.data, "restarted")
			case "output":
				text.WriteString(f.line(t).Text)
			}
		}
		last := frames[len(frames)-1]
		if !restarted || text.String() != "b-final\n" || last.event != "end" || last.end(t).Cursor != "2:8" {
			t.Fatalf("replica %s: frames = %+v, want a restart, B's bytes and an end at 2:8", name, frames)
		}
	}
}

// rowReadFails is the Postgres store whose read of the run's final row fails, as in a database blip.
type rowReadFails struct{ PG store.PG }

func (rowReadFails) GetRunOutput(context.Context, uuid.UUID) (store.RunOutput, bool, error) {
	return store.RunOutput{}, false, errors.New("the final row could not be read")
}

// A recording read that could not read the stored stdout, and replaces nothing, moves no capture generation: the
// incomplete stdout row stays the stream's source.
func TestRunOutputStream_RecordingReadKeepsTheGeneration_pg(t *testing.T) {
	p := newStreamPG(t)
	pg := store.NewPG(p.l.pool)
	gen, err := pg.NextRunOutputCapture(t.Context(), p.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	total := int64(5)
	p.run = p.l.recordingRunEnded(p.run)
	if _, err := pg.SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: p.run.ID, Source: "stdout", Output: []byte("kept\n"),
		Incomplete: true, MaskScope: maskScopeRun, CaptureGen: &gen, TotalBytes: &total}); err != nil {
		t.Fatal(err)
	}
	if err := p.b.srv.finalizeRecordingOutput(t.Context(), overPG(rowReadFails{pg}), p.run); err != nil {
		t.Fatal(err)
	}
	at := strconv.FormatInt(gen, 10) + ":5"
	frames := p.open(t, p.tb, "").drain()
	if len(frames) != 2 || frames[0].line(t).Text != "kept\n" || frames[0].id != at || frames[1].end(t).Cursor != at {
		t.Fatalf("frames = %+v, want the stored row's line and an end at %s", frames, at)
	}
}

// With no final row, a recording that gives no output leaves the run's live chunks as its row with their capture
// generation and offsets, so a stream resumes on them.
func TestRunOutputStream_ChunksInPlaceOfAnEmptyRecordingResume_pg(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "one\n", "two\n")
	p.chunkEnd(t, 1, 8)
	forgetTail(p.a, p.run.ID)
	p.run = p.l.recordingRunEnded(p.run)
	pg := store.NewPG(p.l.pool)
	if err := p.b.srv.finalizeRecordingOutput(t.Context(), pg, p.run); err != nil {
		t.Fatal(err)
	}
	row, found, err := pg.GetRunOutput(t.Context(), p.run.ID)
	if err != nil || !found || row.Source != "stdout" || row.CaptureGen == nil || *row.CaptureGen != 1 || row.TotalBytes == nil || *row.TotalBytes != 8 {
		t.Fatalf("row = %+v found=%v err=%v, want the chunks as stdout at generation 1, total 8", row, found, err)
	}
	frames := p.open(t, p.tb, "1:4").drain()
	if len(frames) != 2 || frames[0].line(t).Text != "two\n" || frames[0].id != "1:8" || frames[1].event != "end" {
		t.Fatalf("frames = %+v, want only the second line, resumed at 1:4", frames)
	}
}

// A generation-1 tail that stays alive and keeps appending after another replica took generation 2 is fenced: a
// stream on either replica serves only generation 2, and a cursor on 2 is never moved back to 1.
func TestRunOutputStream_SupersededWriterAlive_pg(t *testing.T) {
	p := newStreamPG(t)
	old := p.a.srv.openExecOutput(p.run, false)
	writeExecOutput(t, old, "a1\n")
	p.chunkEnd(t, 1, 3)
	tw := p.b.srv.openRecoveryTail(t.Context(), p.run, true)
	writeExecOutput(t, tw, "b1\n")
	p.chunkEnd(t, 2, 3)

	for name, ts := range map[string]*httptest.Server{"A": p.ta, "B": p.tb} {
		c := p.open(t, ts, "")
		if f := mustNext(t, c); f.line(t).Text != "b1\n" || f.id != "2:3" {
			t.Fatalf("replica %s served %+v, want generation 2's line", name, f)
		}
		writeExecOutput(t, old, "stale on A\n")
		time.Sleep(600 * time.Millisecond)
		got := make(chan outFrame, 1)
		go func() {
			if f, ok := c.next(); ok {
				got <- f
			}
		}()
		select {
		case f := <-got:
			t.Fatalf("replica %s released %+v after the superseded writer appended", name, f)
		case <-time.After(300 * time.Millisecond):
		}
	}
	at2 := p.open(t, p.ta, "2:3")
	writeExecOutput(t, tw, "b2\n")
	if f := mustNext(t, at2); f.event != "output" || f.line(t).Text != "b2\n" || f.id != "2:6" {
		t.Fatalf("a cursor on 2 resumed at %+v, want generation 2's next line", f)
	}
}

// A revive on one replica starts a new capture: an old cursor restarts onto it.
func TestRunOutputStream_ReviveNewGeneration(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "old\n")
	first := p.open(t, p.ta, "")
	f := mustNext(t, first)
	old := f.id
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "new\n")
	again := p.open(t, p.ta, old)
	if _, _, reason := gapOf(t, mustNext(t, again)); reason != "restarted" {
		t.Fatal("the first event after a revive is not a restart")
	}
	if g := mustNext(t, again); g.line(t).Text != "new\n" || !strings.HasPrefix(g.id, "2:") {
		t.Fatalf("after the restart = %+v, want the new capture's line on generation 2", g)
	}
}

// A partial line of generation 1 held in the buffer is discarded when generation 2 takes over: the stream restarts,
// and no generation-1 byte is ever released under a generation-2 cursor.
func TestRunOutputStream_SupersededPartialDiscarded_pg(t *testing.T) {
	p := newStreamPG(t)
	streamLinger(t, time.Hour)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "partial of one")
	c := p.open(t, p.ta, "")
	ticks(5)
	tw := p.b.srv.openRecoveryTail(t.Context(), p.run, true)
	writeExecOutput(t, tw, "new\n")
	var texts []string
	restarted := false
	for range 3 {
		f, ok := c.next()
		if !ok {
			break
		}
		if f.event == "gap" {
			restarted = restarted || strings.Contains(f.data, "restarted")
		}
		if f.event == "output" {
			texts = append(texts, f.line(t).Text)
			if !strings.HasPrefix(f.id, "2:") {
				t.Fatalf("a line carries cursor %q, want generation 2", f.id)
			}
			break
		}
	}
	if !restarted || len(texts) != 1 || texts[0] != "new\n" {
		t.Fatalf("restarted = %v, lines = %q, want a restart and only generation 2's line", restarted, texts)
	}
}

// Chunks with no generation after the current capture's first chunk (an older release's writer, or a failed
// allocation) cannot be placed: the stream ends incomplete. Rows of other generations are never read.
func TestRunOutputStream_OldNewWriterMix_pg(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "current\n")
	p.chunkEnd(t, 1, 8)
	if _, err := p.l.pool.Exec(t.Context(), `INSERT INTO run_output_chunks (run_id, seq, replica, bytes_masked)
		SELECT $1::uuid, max(seq) + 1, 'older-release', convert_to('unplaced', 'UTF8') FROM run_output_chunks WHERE run_id = $1`, p.run.ID); err != nil {
		t.Fatal(err)
	}
	forgetTail(p.a, p.run.ID)
	frames := p.open(t, p.tb, "").drain()
	last := frames[len(frames)-1]
	if last.event != "end" || last.end(t).Complete {
		t.Fatalf("frames = %+v, want the stream to end incomplete", frames)
	}
	for _, f := range frames {
		if f.event == "output" && strings.Contains(f.data, "unplaced") {
			t.Fatalf("a chunk with no generation was released: %+v", f)
		}
	}
}

// failingCaptures is the Postgres store whose capture allocation fails.
type failingCaptures struct{ PG store.PG }

func (failingCaptures) NextRunOutputCapture(context.Context, uuid.UUID) (int64, error) {
	return 0, errors.New("the capture generation could not be allocated")
}

// A failed allocation does not fail the run: the tail still opens, its chunks store NULL capture_gen, and a stream
// over them ends incomplete.
func TestRunOutputCaptures_AllocationFailureFailsSoft(t *testing.T) {
	p := newStreamPG(t)
	p.a.srv.cfg.Store = overPG(failingCaptures{store.NewPG(p.l.pool)})
	w := p.a.srv.openExecOutput(p.run, false)
	if w == nil {
		t.Fatal("a failed allocation stopped the run's output")
	}
	writeExecOutput(t, w, "still kept\n")
	waitFor(t, "the chunk", func() bool {
		return p.l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1 AND capture_gen IS NULL`, p.run.ID) > 0
	})
	if n := p.l.count(`SELECT count(*) FROM run_output_chunks WHERE run_id=$1 AND capture_gen IS NOT NULL`, p.run.ID); n != 0 {
		t.Fatalf("%d chunks carry a generation, want none", n)
	}
	p.run = p.l.recordingRunEnded(p.run)
	forgetTail(p.a, p.run.ID)
	frames := p.open(t, p.tb, "").drain()
	if last := frames[len(frames)-1]; last.event != "end" || last.end(t).Complete {
		t.Fatalf("frames = %+v, want the stream to end incomplete", frames)
	}
}

// A final row is the stream's source once it is committed: from the start it delivers the bytes and ends complete,
// and a cursor ahead of its total ends incomplete at once, with nothing sent.
func TestRunOutputStream_FromFinalRow(t *testing.T) {
	p := newStreamPG(t)
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "abc\n")
	p.run = p.l.recordingRunEnded(p.run)
	p.a.srv.finishRunOutput(t.Context(), p.run.ID)
	row, found, err := store.NewPG(p.l.pool).GetRunOutput(t.Context(), p.run.ID)
	if err != nil || !found || row.CaptureGen == nil || row.TotalBytes == nil {
		t.Fatalf("final row = %+v found %v (%v), want one with offsets", row, found, err)
	}
	gen := strconv.FormatInt(*row.CaptureGen, 10)
	frames := p.open(t, p.tb, "").drain()
	if len(frames) != 2 || frames[0].line(t).Text != "abc\n" || !frames[1].end(t).Complete {
		t.Fatalf("from the start: %+v, want the line and a complete end", frames)
	}
	frames = p.open(t, p.tb, gen+":99").drain()
	if len(frames) != 1 || frames[0].event != "end" || frames[0].end(t).Complete {
		t.Fatalf("a cursor ahead of the total: %+v, want only an incomplete end", frames)
	}
}

// A final row bigger than one release may carry is fed as the buffer has room: every byte arrives once, in order.
func TestRunOutputStream_FullFinalRowIsFedAsThereIsRoom(t *testing.T) {
	p := newStreamPG(t)
	p.a.srv.cfg.RunOutputTailBytes = 4 << 20
	line := strings.Repeat("z", 1023) + "\n"
	lines := 2 * runOutputStreamPend / len(line)
	w := p.a.srv.openExecOutput(p.run, false)
	for range lines {
		writeExecOutput(t, w, line)
	}
	p.run = p.l.recordingRunEnded(p.run)
	p.a.srv.finishRunOutput(t.Context(), p.run.ID)
	got := 0
	frames := p.open(t, p.tb, "").drain()
	for _, f := range frames {
		if f.event == "output" {
			if f.line(t).Offset != int64(got) {
				t.Fatalf("a line at offset %d after %d bytes, want them in order and once", f.line(t).Offset, got)
			}
			got += len(f.line(t).Text)
		}
	}
	if last := frames[len(frames)-1]; got != lines*len(line) || last.event != "end" || !last.end(t).Complete {
		t.Fatalf("delivered %d of %d bytes, last %+v", got, lines*len(line), last)
	}
}

// A gap row with no offsets (an older release's, or chunks that could not be placed) serves a reader with a cursor
// nothing: no output event follows, and the end is incomplete.
func TestRunOutputStream_UnalignedFinalRowServesNothing(t *testing.T) {
	p := newStreamPG(t)
	p.run = p.l.recordingRunEnded(p.run)
	if _, err := store.NewPG(p.l.pool).SaveFinalRunOutput(t.Context(), store.RunOutput{RunID: p.run.ID, Source: "stdout", Output: []byte("gap bytes\n"), CaptureGap: true, Incomplete: true}); err != nil {
		t.Fatal(err)
	}
	frames := p.open(t, p.tb, "1:0").drain()
	if len(frames) != 1 || frames[0].event != "end" || frames[0].end(t).Complete {
		t.Fatalf("frames = %+v, want only an incomplete end", frames)
	}
}

// A terminal run that ended longer ago than the retention window serves nothing from another replica's chunks, as
// GET /output does: the stream ends incomplete, though it read them while the run was live.
func TestRunOutputStream_SharedChunksPastRetentionServeNothing_pg(t *testing.T) {
	p := newStreamPG(t)
	p.b.srv.cfg.RunOutputRetention = time.Hour
	writeExecOutput(t, p.a.srv.openExecOutput(p.run, false), "kept too long\n")
	p.chunkEnd(t, 1, 14)
	forgetTail(p.a, p.run.ID)
	if _, err := p.l.pool.Exec(t.Context(), `UPDATE agent_runs SET state='COMPLETED', ended_at = now() - interval '2 hours', updated_at = now() WHERE id = $1`, p.run.ID); err != nil {
		t.Fatal(err)
	}
	frames := p.open(t, p.tb, "").drain()
	if len(frames) != 1 || frames[0].event != "end" || frames[0].end(t).Complete {
		t.Fatalf("frames = %+v, want only an incomplete end", frames)
	}
}

// A recovery's chunks are never a terminal run's output, whatever coverage says: the stream releases none of them,
// even though it read them while the run was live.
func TestRunOutputStream_RecoveredChunksOfATerminalRunServeNothing_pg(t *testing.T) {
	p := newStreamPG(t)
	tw := p.b.srv.openRecoveryTail(t.Context(), p.run, true)
	writeExecOutput(t, tw, "recovered, unsealed\n")
	p.chunkEnd(t, 1, 20)
	p.run = p.l.recordingRunEnded(p.run)
	frames := p.open(t, p.ta, "").drain()
	for _, f := range frames {
		if f.event == "output" {
			t.Fatalf("a recovery's chunk was released to a terminal run's reader: %+v", f)
		}
	}
	if last := frames[len(frames)-1]; last.event != "end" || last.end(t).Complete {
		t.Fatalf("frames = %+v, want the stream to end incomplete", frames)
	}
}
