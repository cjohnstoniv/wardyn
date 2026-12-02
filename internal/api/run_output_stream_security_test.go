// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/maskmanifest"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// What a followed stream must stop doing the moment its reader's access changes: the tests here hold bytes in the
// line buffer, change the authority behind the stream, and require that no further byte is written.

const streamMember = "sub-member" // the owner outputOwnerCookie signs in as

// memStream is a running (or terminal) run owned by streamMember, with its tail open, on a server whose output
// store is the in-memory one: a row can be erased and a rule changed under an open stream.
type memStream struct {
	srv    *Server
	mem    *memRunOutputs
	ast    *authzStore
	clock  *testClock
	id     uuid.UUID
	cookie *http.Cookie
	write  func(...string)
}

func newMemStream(t *testing.T, state types.RunState, shape ...func(*Config)) *memStream {
	t.Helper()
	streamTimers(t)
	m := &memStream{clock: &testClock{now: time.Now().UTC()}, cookie: outputOwnerCookie(t)}
	srv, ast, _, _ := newAuthzMatrixServer(t, append([]func(*Config){func(c *Config) {
		m.ast = c.Store.(*authzStore)
		m.mem = newMemRunOutputs(c.Store)
		c.Store = m.mem
		c.RecordingStore = nil
		c.Now = m.clock.Now
	}}, shape...)...)
	m.srv, m.id = srv, uuid.New()
	srv.runEvents.hold = 0 // the matrix server cuts a connection at once, which ends a stream the test means to follow
	ast.mu.Lock()
	ast.runs[m.id] = types.AgentRun{ID: m.id, CreatedBy: streamMember, State: state, Agent: "codex-cli"}
	ast.mu.Unlock()
	w := srv.openExecOutput(types.AgentRun{ID: m.id}, false)
	m.write = func(chunks ...string) { writeExecOutput(t, w, chunks...) }
	return m
}

// serve starts the real router over the server.
func (m *memStream) serve(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(panicFails(t, m.srv.Handler()))
	t.Cleanup(ts.Close)
	return ts
}

// open opens the stream as the owner.
func (m *memStream) open(t *testing.T, ctx context.Context, ts *httptest.Server, lastEventID string) *outputStreamConn {
	t.Helper()
	c, code := openOutputStream(t, ctx, ts.URL, m.id, m.cookie, lastEventID, "")
	if code != http.StatusOK {
		t.Fatalf("open the stream: status %d", code)
	}
	return c
}

// streamLinger keeps a partial line in the buffer for the test.
func streamLinger(t *testing.T, d time.Duration) {
	t.Helper()
	old := runOutputStreamLinger
	runOutputStreamLinger = d
	t.Cleanup(func() { runOutputStreamLinger = old })
}

// ticks lets n release ticks pass, so what a source holds has been read into the buffer.
func ticks(n int) { time.Sleep(time.Duration(n) * runOutputStreamRelease) }

func streamAuditRows(srv *Server, action, target string) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == action && (target == "" || ev.Target == target) {
			out = append(out, ev)
		}
	}
	return out
}

func shortCtx(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// noFrames fails when the open stream carried any event, whether or not the server then closed it.
func noFrames(t *testing.T, c *outputStreamConn, what string) {
	t.Helper()
	if f, ok := c.next(); ok {
		t.Fatalf("%s: the stream carried %+v, want no event", what, f)
	}
}

// streamRuleStore is the in-memory output store with a run row that carries a data_out rule the test can change.
type streamRuleStore struct {
	*memRunOutputs
	rule atomic.Pointer[types.TransferRule]
}

var _ store.RunDataOuts = (*streamRuleStore)(nil)

func (s *streamRuleStore) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

func (s *streamRuleStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.memRunOutputs.GetRun(ctx, id)
	if r := s.rule.Load(); err == nil && r != nil {
		rule := *r
		run.DataOut = &rule
	}
	return run, err
}

func (s *streamRuleStore) set(rule types.TransferRule) { s.rule.Store(&rule) }

// An erasure committed while bytes are pending in the line buffer drops them: nothing more is written.
func TestRunOutputStream_ErasedMidStreamDropsPending(t *testing.T) {
	m := newMemStream(t, types.RunRunning)
	streamLinger(t, time.Hour)
	ts := m.serve(t)
	m.write("pending, no newline")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	ticks(5) // read into the buffer, not released: the partial line has not lingered
	m.mem.mu.Lock()
	m.mem.erased[m.id] = true
	m.mem.mu.Unlock()
	noFrames(t, c, "after the erasure")
}

// A data_out rule raised to review while bytes are pending ends the stream with no further byte, and writes one
// denied row for the stream's path.
func TestRunOutputStream_DataOutRestrictedMidStream(t *testing.T) {
	var rs *streamRuleStore
	m := newMemStream(t, types.RunRunning, func(c *Config) {
		rs = &streamRuleStore{memRunOutputs: c.Store.(*memRunOutputs)}
		rs.set(types.TransferAllowed)
		c.Store = rs
	})
	streamLinger(t, time.Hour)
	ts := m.serve(t)
	m.write("pending, no newline")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	ticks(5)
	rs.set(types.TransferReview)
	noFrames(t, c, "after the rule was restricted")
	waitFor(t, "the data_out denied row", func() bool { return len(streamAuditRows(m.srv, "run.data_out.deny", m.id.String())) > 0 })
	rows := streamAuditRows(m.srv, "run.data_out.deny", m.id.String())
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"path":"output.stream"`) {
		t.Fatalf("run.data_out.deny rows = %+v, want one naming path output.stream", rows)
	}
}

// Masking coverage lost for a terminal run whose tail is finished and whose final row is not committed, with bytes
// read from the tail: coverage is checked before the release, so nothing is released, and one coverage row is
// written. (The live case, which needs a manifest that is covered first, is TestRunOutputStream_CoverageLostMidStream.)
func TestRunOutputStream_CoverageLost_TerminalOwningReplica(t *testing.T) {
	m := newMemStream(t, types.RunCompleted, func(c *Config) { c.RunOutputPersistOff = true }) // the sealed tail stays in memory
	m.write("one\n", "pending")
	m.srv.finishRunOutput(t.Context(), m.id) // sealed: the opening checks no coverage
	pool, _ := miscCovClosedPool(t)
	reg := secretmask.NewRegistry()
	m.srv.cfg.MaskRegistry, m.srv.cfg.MaskManifests = reg, maskmanifest.New(pool, nil, reg)
	ts := m.serve(t)
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	noFrames(t, c, "a terminal run whose coverage is lost")
	rows := streamAuditRows(m.srv, authz.AuditAction, "runs.output.stream")
	if len(rows) != 1 || rows[0].Outcome != "denied" || !strings.Contains(string(rows[0].Data), string(authz.ReasonMaskStateUnavailable)) {
		t.Fatalf("coverage rows = %+v, want one denied mask_state_unavailable row for runs.output.stream", rows)
	}
}

// A revoked session ends the stream at the next release: a line written after the revocation never arrives.
func TestRunOutputStream_RevokedSessionEnds(t *testing.T) {
	revs := &flippableRevocations{}
	m := newMemStream(t, types.RunRunning, func(c *Config) { c.SessionRevocations = revs })
	ts := m.serve(t)
	m.write("before\n")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	if f, ok := c.next(); !ok || f.line(t).Text != "before\n" {
		t.Fatalf("first event = %+v, %v", f, ok)
	}
	revs.revoked.Store(true)
	m.write("after\n")
	noFrames(t, c, "after the session was revoked")
}

// sponsorSwitchStore answers one service identity, whose sponsor the test changes.
type sponsorSwitchStore struct {
	*memRunOutputs
	store.ServiceIdentityStore // only GetServiceIdentity is asked
	sponsor                    atomic.Value
}

func (s *sponsorSwitchStore) GetServiceIdentity(_ context.Context, name string) (types.ServiceIdentity, error) {
	return types.ServiceIdentity{Name: name, Sponsor: s.sponsor.Load().(string)}, nil
}

// A sponsor following a service identity's run stops being its reader when the identity's sponsor changes: the
// stream ends at the next release.
func TestRunOutputStream_SponsorChangedEnds(t *testing.T) {
	const sponsor = "sub-sponsor"
	var ss *sponsorSwitchStore
	m := newMemStream(t, types.RunRunning, func(c *Config) {
		ss = &sponsorSwitchStore{memRunOutputs: c.Store.(*memRunOutputs)}
		ss.sponsor.Store(sponsor)
		c.Store = ss
	})
	m.ast.mu.Lock()
	run := m.ast.runs[m.id]
	run.CreatedBy = types.ServicePrincipalPrefix + "ops-bot"
	m.ast.runs[m.id] = run
	m.ast.mu.Unlock()
	m.cookie = ssoSession(t, sponsor, "sponsor@corp.example", "user")
	ts := m.serve(t)
	m.write("first\n")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	if f, ok := c.next(); !ok || f.line(t).Text != "first\n" {
		t.Fatalf("first event = %+v, %v", f, ok)
	}
	ss.sponsor.Store("sub-someone-else")
	m.write("second\n")
	noFrames(t, c, "after the sponsor changed")
}

// A delegated reader of a run cannot tell, from the end of its stream, which row the run has: a recording row, a
// pane row, a pending row and none all end the same, apart from state, and a live tail beside a withheld captured
// row releases nothing.
func TestRunOutputStream_WithheldRowIndistinguishable(t *testing.T) {
	const person = "sub-person"
	streamTimers(t)
	srv, ast, mem, tok, _ := newDelegatedOutputServer(t, person)
	srv.runEvents.hold = 0 // the matrix server cuts a connection at once, before the end this test reads
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	now := time.Now()
	seed := func(state types.RunState, row *store.RunOutput) uuid.UUID {
		id := uuid.New()
		ast.mu.Lock()
		ast.runs[id] = types.AgentRun{ID: id, CreatedBy: person, State: state, Agent: "codex-cli"}
		ast.mu.Unlock()
		if row != nil {
			row.RunID = id
			mem.rows[id] = *row
		}
		return id
	}
	cases := map[string]uuid.UUID{
		"recording": seed(types.RunCompleted, &store.RunOutput{Output: []byte("from the recording\n"), Source: recordingOutputSource, CapturedAt: &now}),
		"pane":      seed(types.RunCompleted, &store.RunOutput{Output: []byte("from the pane\n"), Source: paneSnapshotSource, CapturedAt: &now}),
		"pending":   seed(types.RunCompleted, &store.RunOutput{Source: "stdout", ClaimedAt: now}),
		"none":      seed(types.RunCompleted, nil),
	}
	// A live tail with bytes, beside a captured recording row the reader may not have.
	live := seed(types.RunCompleted, &store.RunOutput{Output: []byte("from the recording\n"), Source: recordingOutputSource, CapturedAt: &now})
	writeExecOutput(t, srv.openExecOutput(types.AgentRun{ID: live}, false), "from the tail\n")
	cases["live tail beside a withheld row"] = live

	ends := map[string]outEnd{}
	for name, id := range cases {
		c, code := openOutputStreamAs(t, shortCtx(t, 10*time.Second), ts.URL, id, streamBearer(tok), "", "")
		if code != http.StatusOK {
			t.Fatalf("%s: status %d, want the stream", name, code)
		}
		frames := c.drain()
		if len(frames) != 1 || frames[0].event != "end" {
			t.Fatalf("%s: frames = %+v, want only an end", name, frames)
		}
		ends[name] = frames[0].end(t)
	}
	want := ends["none"]
	for name, got := range ends {
		got.State = want.State
		if got != want {
			t.Errorf("%s: end = %+v, want %+v: the withheld row must not be distinguishable", name, got, want)
		}
	}
	if want.Complete {
		t.Errorf("end = %+v, want complete false", want)
	}
}

// pinnedStream is an issuer portal's reader of its person's run, through the real middleware.
func pinnedStream(t *testing.T) (*portalPinFixture, uuid.UUID, func(...string), *outputStreamConn) {
	t.Helper()
	streamTimers(t)
	f := newPinFixture(t)
	id := f.seed(f.person, &f.child.ID)
	f.srv.runEvents.hold = 0 // the matrix server cuts a connection at once, which ends a stream the test means to follow
	w := f.srv.openExecOutput(types.AgentRun{ID: id}, false)
	ts := httptest.NewServer(panicFails(t, f.srv.Handler()))
	t.Cleanup(ts.Close)
	write := func(chunks ...string) { writeExecOutput(t, w, chunks...) }
	write("inside\n")
	c, code := openOutputStreamAs(t, shortCtx(t, 10*time.Second), ts.URL, id, streamBearer(f.tok), "", "")
	if code != http.StatusOK {
		t.Fatalf("open the pinned stream: status %d", code)
	}
	if fr, ok := c.next(); !ok || fr.line(t).Text != "inside\n" {
		t.Fatalf("first event = %+v, %v", fr, ok)
	}
	return f, id, write, c
}

// The portal's pin moves to a unit that does not hold the run: the stream ends at the next release.
func TestRunOutputStream_IssuerPinMovedEnds(t *testing.T) {
	f, _, write, c := pinnedStream(t)
	f.ps.pmu.Lock()
	d := f.ps.portals[f.delegate.ID]
	d.RunInUnder = &f.outside.ID
	f.ps.portals[f.delegate.ID] = d
	f.ps.pmu.Unlock()
	write("after the move\n")
	noFrames(t, c, "after the portal's pin moved")
}

// The run's unit moves outside the pin with bytes pending: no further byte is written.
func TestRunOutputStream_RunMovedOutOfPinEnds(t *testing.T) {
	f, id, write, c := pinnedStream(t)
	f.ast.mu.Lock()
	run := f.ast.runs[id]
	run.UnitID = &f.outside.ID
	f.ast.runs[id] = run
	f.ast.mu.Unlock()
	write("after the move\n")
	noFrames(t, c, "after the run left the pin")
}

// captureFake is the in-memory output store with capture generations a test controls: each capture takes the next
// generation, and a read of the current one can fail or answer another.
type captureFake struct {
	*memRunOutputs
	gen    atomic.Int64
	failN  atomic.Int64 // the next N generation reads fail
	answer atomic.Int64 // when positive, every generation read answers it
	allocE atomic.Bool  // a capture's allocation fails
}

var _ store.RunOutputCaptureStore = (*captureFake)(nil)

func (c *captureFake) NextRunOutputCapture(context.Context, uuid.UUID) (int64, error) {
	if c.allocE.Load() {
		return 0, errors.New("allocation failed")
	}
	return c.gen.Add(1), nil
}

func (c *captureFake) RunOutputCaptureGen(context.Context, uuid.UUID) (int64, error) {
	if c.failN.Load() > 0 {
		c.failN.Add(-1)
		return 0, errors.New("the generation could not be read")
	}
	if a := c.answer.Load(); a > 0 {
		return a, nil
	}
	return c.gen.Load(), nil
}

func (c *captureFake) ReadRunOutputChunksFrom(context.Context, uuid.UUID, int64, int64, int) (store.RunOutputChunkRange, error) {
	return store.RunOutputChunkRange{}, nil
}

func newCaptureStream(t *testing.T, state types.RunState) (*memStream, *captureFake) {
	t.Helper()
	var cf *captureFake
	m := newMemStream(t, state, func(c *Config) {
		cf = &captureFake{memRunOutputs: c.Store.(*memRunOutputs)}
		c.Store = cf
	})
	return m, cf
}

// A generation that cannot be read at the release holds it: bytes buffered from the tail are dropped and read
// again, never released on the old authority, and arrive once the generation is readable.
func TestRunOutputStream_OneReadFailureHoldsTheRelease(t *testing.T) {
	m, cf := newCaptureStream(t, types.RunRunning)
	streamLinger(t, 400*time.Millisecond)
	ts := m.serve(t)
	m.write("partial")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	ticks(5) // buffered, not yet lingered
	cf.failN.Store(1 << 30)
	got := make(chan outFrame, 1)
	go func() {
		if f, ok := c.next(); ok {
			got <- f
		}
	}()
	select {
	case f := <-got:
		t.Fatalf("a release was written while the generation could not be read: %+v", f)
	case <-time.After(900 * time.Millisecond):
	}
	cf.failN.Store(0)
	select {
	case f := <-got:
		if f.line(t).Text != "partial" {
			t.Fatalf("after the read recovered: %+v, want the held line, whole", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held line never arrived after the generation could be read")
	}
}

// A capture taken over after the buffer was filled is never released on the old generation: nothing of the old
// capture is written, and the stream restarts onto the new one.
func TestRunOutputStream_CaptureSwapReleasesNothingOld(t *testing.T) {
	m, cf := newCaptureStream(t, types.RunRunning)
	streamLinger(t, 400*time.Millisecond)
	ts := m.serve(t)
	m.write("old generation")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	ticks(5)
	newTail := m.srv.openExecOutput(types.AgentRun{ID: m.id}, false) // takes generation 2 and replaces the tail
	if g := cf.gen.Load(); g < 2 {
		t.Fatalf("generation = %d after the second capture, want at least 2", g)
	}
	writeExecOutput(t, newTail, "new generation\n")
	var texts []string
	var restarted bool
	for range 3 {
		f, ok := c.next()
		if !ok {
			break
		}
		if f.event == "gap" && strings.Contains(f.data, `"restarted"`) {
			restarted = true
		}
		if f.event == "output" {
			texts = append(texts, f.line(t).Text)
			if !strings.HasPrefix(f.id, strconv.FormatInt(cf.gen.Load(), 10)+":") {
				t.Fatalf("a line of the new capture carries cursor %q, want generation %d", f.id, cf.gen.Load())
			}
			break
		}
	}
	if !restarted || len(texts) != 1 || texts[0] != "new generation\n" {
		t.Fatalf("restarted = %v, lines = %q, want a restart and only the new capture's line", restarted, texts)
	}
}

// Once the memory TTL has passed, a stream that is the first reader of the tail serves nothing from it, as
// GET /output reads it: the TTL is applied before the read.
func TestRunOutputStream_FirstReadAfterMemoryTTLServesNothing(t *testing.T) {
	m := newMemStream(t, types.RunRunning, func(c *Config) {
		c.RunOutputPersistOff = true
		c.ExecOutputTailTTL = time.Minute
	})
	ts := m.serve(t)
	m.write("past its time\n")
	m.clock.advance(2 * time.Minute)
	c := m.open(t, shortCtx(t, 600*time.Millisecond), ts, "")
	noFrames(t, c, "the first read after the memory TTL")
}

// Bytes read before the TTL are not released after it: the release applies the TTL again.
func TestRunOutputStream_BytesReadBeforeTTLAreDroppedAtRelease(t *testing.T) {
	m := newMemStream(t, types.RunRunning, func(c *Config) {
		c.RunOutputPersistOff = true
		c.ExecOutputTailTTL = time.Minute
	})
	streamLinger(t, 400*time.Millisecond)
	ts := m.serve(t)
	m.write("partial")
	c := m.open(t, shortCtx(t, 10*time.Second), ts, "")
	ticks(5) // read, held until the linger
	m.clock.advance(2 * time.Minute)
	for _, f := range c.drain() {
		if f.event == "output" {
			t.Fatalf("a line read before the TTL was released after it: %+v", f)
		}
	}
}

// Completion needs the exact total: a cursor just above a finished tail's total restarts the stream, so the end is
// not complete; a cursor exactly at the total ends complete with nothing to send; and an empty finished capture
// ends complete.
func TestRunOutputStream_CompletionNeedsTheExactTotal(t *testing.T) {
	finish := func(m *memStream) {
		t.Helper()
		if ok, err := m.srv.casRunState(t.Context(), m.id, types.RunRunning, types.RunCompleted); !ok || err != nil {
			t.Fatalf("end the run: %v %v", ok, err)
		}
		m.srv.finishRunOutput(t.Context(), m.id)
	}
	t.Run("cursor just above the total", func(t *testing.T) {
		m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputPersistOff = true })
		m.write("abc\n")
		finish(m)
		gen := m.srv.tailFor(m.id).gen
		c := m.open(t, shortCtx(t, 10*time.Second), m.serve(t), strconv.FormatInt(gen, 10)+":5")
		frames := c.drain()
		if len(frames) == 0 || frames[len(frames)-1].event != "end" || frames[len(frames)-1].end(t).Complete {
			t.Fatalf("frames = %+v, want the stream to end incomplete", frames)
		}
	})
	t.Run("cursor exactly at the total", func(t *testing.T) {
		m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputPersistOff = true })
		m.write("abc\n")
		finish(m)
		gen := m.srv.tailFor(m.id).gen
		c := m.open(t, shortCtx(t, 10*time.Second), m.serve(t), strconv.FormatInt(gen, 10)+":4")
		frames := c.drain()
		if len(frames) != 1 || frames[0].event != "end" || !frames[0].end(t).Complete {
			t.Fatalf("frames = %+v, want only a complete end", frames)
		}
	})
	t.Run("empty finished capture", func(t *testing.T) {
		m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputPersistOff = true })
		finish(m)
		c := m.open(t, shortCtx(t, 10*time.Second), m.serve(t), "")
		frames := c.drain()
		if len(frames) != 1 || frames[0].event != "end" || !frames[0].end(t).Complete {
			t.Fatalf("frames = %+v, want only a complete end", frames)
		}
	})
}

// A fast writer cannot grow the line buffer past what one release carries: a buffer takes at most the bytes and the
// events it is allowed, and the stream still delivers every line, in order, once.
func TestRunOutputStream_BoundsWhatItHolds(t *testing.T) {
	var b lineBuf
	short := []byte(strings.Repeat("\n", 3*runOutputStreamEvents))
	if got := b.fit(0, short); len(got) != runOutputStreamEvents {
		t.Fatalf("fit took %d short lines, want %d", len(got), runOutputStreamEvents)
	}
	big := []byte(strings.Repeat("x", 2*runOutputStreamPend))
	if got := b.fit(0, big); len(got) != runOutputStreamPend {
		t.Fatalf("fit took %d bytes, want %d", len(got), runOutputStreamPend)
	}
	b.feed(0, b.fit(0, short), time.Now(), true, "trimmed")
	if b.room() != 0 {
		t.Fatalf("room = %d with a full buffer, want 0", b.room())
	}
	if got := b.fit(b.next, short); len(got) != 0 { // the bytes after those fed: a replay of them is not more
		t.Fatalf("a full buffer took %d more bytes", len(got))
	}

	m := newMemStream(t, types.RunRunning, func(c *Config) { c.RunOutputTailBytes = 1 << 20 })
	ts := m.serve(t)
	const n = 3 * runOutputStreamEvents
	var sb strings.Builder
	for i := range n {
		sb.WriteString(strconv.Itoa(i%10) + "\n")
	}
	m.write(sb.String())
	c := m.open(t, shortCtx(t, 30*time.Second), ts, "")
	for i := range n {
		f, ok := c.next()
		if !ok || f.line(t).Text != strconv.Itoa(i%10)+"\n" || f.line(t).Offset != int64(2*i) {
			t.Fatalf("line %d = %+v, %v, want it in order and once", i, f, ok)
		}
	}
}
