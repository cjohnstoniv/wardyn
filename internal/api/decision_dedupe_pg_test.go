// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// One decision gives one audit row across every way it can arrive: a batch whose answer was lost, the single
// post a batch falls back to, a second replica, a restamped retry and the control plane's own spool after a
// restart. Each test reads the stored rows and the audit chain's validity, not a count of posts. Guarded by
// WARDYN_TEST_PG; first run at the train's PG shards.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dualChain is pgBatchChain whose single record goes through the store's single insert, as the serving chain's
// does, so the single fallback is tested on the path it takes.
type dualChain struct{ *pgBatchChain }

func (c dualChain) Record(ctx context.Context, ev types.AuditEvent) error {
	return store.Recorder{Pool: c.pool}.Record(ctx, ev)
}

// spoolDoorChain is the serving chain's spool stage over a real store: while fail is set the store is down and
// every event goes to the spool, kept with what the post's ctx says of it (AuditSpool.AppendCtx). Its sink copies
// are counted as the serving chain sends them (fanoutRecorder.RecordBatch): an appended row's at once, a spooled
// row's held for the door to release.
type spoolDoorChain struct {
	pool   *pgxpool.Pool
	spool  *AuditSpool
	fail   atomic.Bool
	mu     sync.Mutex
	sentMu sync.Mutex
	sent   map[uuid.UUID]int
}

func (c *spoolDoorChain) send(id uuid.UUID) {
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	if c.sent == nil {
		c.sent = map[uuid.UUID]int{}
	}
	c.sent[id]++
}

// sinkCopies is how many sink copies of id the chain, and a landedDrain over it, sent.
func (c *spoolDoorChain) sinkCopies(id uuid.UUID) int {
	c.sentMu.Lock()
	defer c.sentMu.Unlock()
	return c.sent[id]
}

func (c *spoolDoorChain) Record(ctx context.Context, ev types.AuditEvent) error {
	return c.RecordBatch(ctx, []types.AuditEvent{ev})
}

func (c *spoolDoorChain) RecordBatch(ctx context.Context, evs []types.AuditEvent) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail.Load() {
		for _, ev := range evs {
			audit.DeferEmitFor(ctx, ev.ID, func(context.Context) { c.send(ev.ID) })
			if err := c.spool.AppendCtx(ctx, ev); err != nil {
				return err
			}
			audit.NoteBatch(ctx, ev.ID, audit.BatchSpooled)
		}
		return fmt.Errorf("%w: store down", audit.ErrSpooled)
	}
	ptrs := make([]*types.AuditEvent, len(evs))
	for i := range evs {
		ev := evs[i]
		ptrs[i] = &ev
	}
	held, err := store.InsertAuditEvents(ctx, c.pool, ptrs)
	if err != nil {
		return err
	}
	for i, ev := range evs {
		if held[i] {
			audit.NoteBatch(ctx, ev.ID, audit.BatchHeld)
		} else {
			audit.NoteBatch(ctx, ev.ID, audit.BatchAppended)
			c.send(ev.ID)
		}
	}
	return nil
}

// landedDrain is the spool drain's recorder over the chain's store, with the serving drain's sink copy
// (cmd/wardynd landedRecorder): a decision row is sent when the drain is its first append.
type landedDrain struct{ c *spoolDoorChain }

func (r landedDrain) Record(ctx context.Context, ev types.AuditEvent) error {
	octx, out := audit.WithBatchOutcome(ctx)
	if err := (store.Recorder{Pool: r.c.pool}).Record(octx, ev); err != nil {
		return err
	}
	st := out.Status(ev.ID)
	audit.NoteBatch(ctx, ev.ID, st)
	if st == audit.BatchAppended {
		r.c.send(ev.ID)
	}
	return nil
}

// dedupeDoor is replicas decision doors over one database, and a token for one run.
type dedupeDoor struct {
	pool *pgxpool.Pool
	h    *harness
	srvs []*Server
	run  uuid.UUID
	tok  string
}

func newDedupeDoor(t *testing.T, replicas int) *dedupeDoor {
	t.Helper()
	d := &dedupeDoor{pool: throwawayBarePGPool(t), h: newHarness(t), run: uuid.New()}
	d.tok = d.h.mintRunToken(t, d.run)
	for range replicas {
		srv, _ := newBatchServer(d.h, &batchDoorStore{})
		srv.cfg.Audit = dualChain{&pgBatchChain{pool: d.pool}}
		d.srvs = append(d.srvs, srv)
	}
	return d
}

// serveDecision posts body to srv's decision door through panicFails. A goroutine may call it: panicFails only
// registers a cleanup there, and its Fatalf runs on the test goroutine.
func serveDecision(t testing.TB, srv *Server, tok, body string, hdr map[string]string) int {
	r := httptest.NewRequest(http.MethodPost, decisionsDoor, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	r.Host = "127.0.0.1"
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	return w.Code
}

func postBatchTo(t testing.TB, srv *Server, tok, body string) int {
	return serveDecision(t, srv, tok, body, batchHeaders(false))
}

// postSingleFallback posts dl the way the proxy does when it did not read a batch's answer: the flat decision,
// and the record's id and decided time in headers.
func postSingleFallback(t testing.TB, srv *Server, tok string, dl egress.DecisionLog, id uuid.UUID, at time.Time) int {
	b, _ := json.Marshal(dl)
	return serveDecision(t, srv, tok, string(b), map[string]string{
		"Content-Type":           "application/json",
		proxy.DecisionIDHeader:   id.String(),
		proxy.DecisionTimeHeader: at.UTC().Format(time.RFC3339Nano),
	})
}

// rowsOf is the number of rows stored for id under run.
func (d *dedupeDoor) rowsOf(t *testing.T, id, run uuid.UUID) int {
	t.Helper()
	var n int
	if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE id = $1 AND run_id = $2`, id, run).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wantOnce fails unless every id has exactly one row for the door's run, and the audit chain verifies.
func (d *dedupeDoor) wantOnce(t *testing.T, what string, ids ...uuid.UUID) {
	t.Helper()
	for _, id := range ids {
		if n := d.rowsOf(t, id, d.run); n != 1 {
			t.Fatalf("%s: id %s stored %d times, want once", what, id, n)
		}
	}
	if st, err := store.NewPG(d.pool).VerifyAuditChain(t.Context()); err != nil || !st.OK {
		t.Fatalf("%s: VerifyAuditChain = %+v, %v", what, st, err)
	}
}

func withScanRow(ids []uuid.UUID) []uuid.UUID {
	return append(append([]uuid.UUID(nil), ids...), scanRowID(ids[2])) // retryCases()[2] carries a scan summary
}

// (a) A batch commits and its reply is lost, so the proxy posts each record alone with its identity: one row
// per record and one per derived scan row.
func TestDecisionDedupe_BatchCommitsThenSingleFallback_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	at := time.Now().UTC().Truncate(time.Microsecond)
	cases := retryCases()
	body, ids := batchBody(t, at, cases...)
	if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
		t.Fatalf("batch = %d", code)
	}
	for i, dl := range cases {
		if code := postSingleFallback(t, d.srvs[0], d.tok, dl, ids[i], at); code != http.StatusAccepted {
			t.Fatalf("single fallback of record %d = %d", i, code)
		}
	}
	d.wantOnce(t, "batch then single fallback", withScanRow(ids)...)
}

// (a, other order) The single fallback lands first, and the batch whose reply was lost comes after it.
func TestDecisionDedupe_SingleFallbackThenBatch_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	at := time.Now().UTC().Truncate(time.Microsecond)
	cases := retryCases()
	body, ids := batchBody(t, at, cases...)
	for i, dl := range cases {
		if code := postSingleFallback(t, d.srvs[0], d.tok, dl, ids[i], at); code != http.StatusAccepted {
			t.Fatalf("single fallback of record %d = %d", i, code)
		}
	}
	if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
		t.Fatalf("batch = %d", code)
	}
	d.wantOnce(t, "single fallback then batch", withScanRow(ids)...)
}

// (b) A first arrival whose decided time is far outside the window, on either side (both clocks are right; the
// delivery was late, or the proxy's clock ran ahead), is stamped with the arrival time; its immediate retry,
// whichever door it takes, stores nothing more.
func TestDecisionDedupe_DecidedTimeFarOutsideWindow_PG(t *testing.T) {
	for _, off := range []time.Duration{-3 * time.Hour, 3 * time.Hour} {
		d := newDedupeDoor(t, 1)
		decided := time.Now().UTC().Add(off).Truncate(time.Microsecond)
		cases := retryCases()
		body, ids := batchBody(t, decided, cases...)
		for range 2 {
			if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
				t.Fatalf("offset %s: batch = %d", off, code)
			}
		}
		for i, dl := range cases {
			if code := postSingleFallback(t, d.srvs[0], d.tok, dl, ids[i], decided); code != http.StatusAccepted {
				t.Fatalf("offset %s: single fallback of record %d = %d", off, i, code)
			}
		}
		var stored time.Time
		if err := d.pool.QueryRow(t.Context(), `SELECT time FROM audit_events WHERE id = $1`, ids[0]).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if gap := time.Since(stored); gap < -time.Minute || gap > time.Minute {
			t.Fatalf("offset %s: stored time %v is not the arrival time, so the case did not leave the window", off, stored)
		}
		d.wantOnce(t, fmt.Sprintf("decided time %s from now", off), withScanRow(ids)...)
	}
}

// (c) A retry that crosses decisionBatchPast: the first arrival keeps the decided time, the retry, on an
// upgraded receiver, arrives after the decided time has left the window and is stamped with its own arrival.
func TestDecisionDedupe_RetryCrossesBatchWindow_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	base := time.Now().UTC()
	var shift time.Duration
	d.srvs[0].cfg.Now = func() time.Time { return base.Add(shift) }
	decided := base.Add(-decisionBatchPast + time.Minute).Truncate(time.Microsecond)
	cases := retryCases()
	body, ids := batchBody(t, decided, cases...)
	if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
		t.Fatalf("first arrival = %d", code)
	}
	var first time.Time
	if err := d.pool.QueryRow(t.Context(), `SELECT time FROM audit_events WHERE id = $1`, ids[0]).Scan(&first); err != nil || !first.Equal(decided) {
		t.Fatalf("first row time %v (%v), want the decided time %v", first, err, decided)
	}
	shift = 2 * time.Minute // the decided time is now older than decisionBatchPast
	if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
		t.Fatalf("retry = %d", code)
	}
	for i, dl := range cases {
		if code := postSingleFallback(t, d.srvs[0], d.tok, dl, ids[i], decided); code != http.StatusAccepted {
			t.Fatalf("single fallback of record %d = %d", i, code)
		}
	}
	d.wantOnce(t, "retry across the batch window", withScanRow(ids)...)
}

// (d) Two replicas deliver the same record at the same time, each with its own server and its own transaction:
// one row, and the chain verifies. Once as two batches, once as a batch and a single fallback.
func TestDecisionDedupe_TwoReplicasAtOnce_PG(t *testing.T) {
	d := newDedupeDoor(t, 2)
	cases := retryCases()
	for round := range 6 {
		decided := time.Now().UTC().Add(-3 * time.Hour) // each replica stamps its own arrival time
		body, ids := batchBody(t, decided, cases...)
		var wg sync.WaitGroup
		start := make(chan struct{})
		var codeA int
		var codesB []int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			codeA = postBatchTo(t, d.srvs[0], d.tok, body)
		}()
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 0 {
				codesB = append(codesB, postBatchTo(t, d.srvs[1], d.tok, body))
				return
			}
			for i, dl := range cases {
				codesB = append(codesB, postSingleFallback(t, d.srvs[1], d.tok, dl, ids[i], decided))
			}
		}()
		close(start)
		wg.Wait()
		for _, c := range append([]int{codeA}, codesB...) {
			if c != http.StatusAccepted {
				t.Fatalf("round %d: a post answered %d, want 202", round, c)
			}
		}
		d.wantOnce(t, fmt.Sprintf("round %d", round), withScanRow(ids)...)
	}
}

// (e) The same record id on two different authenticated runs is two rows, one per run.
func TestDecisionDedupe_SameIDOnTwoRuns_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	other := uuid.New()
	tok2 := d.h.mintRunToken(t, other)
	at := time.Now().UTC().Truncate(time.Microsecond)
	body, ids := batchBody(t, at, retryCases()[0])
	for range 2 {
		for _, tok := range []string{d.tok, tok2} {
			if code := postBatchTo(t, d.srvs[0], tok, body); code != http.StatusAccepted {
				t.Fatalf("batch = %d", code)
			}
		}
	}
	for _, run := range []uuid.UUID{d.run, other} {
		if n := d.rowsOf(t, ids[0], run); n != 1 {
			t.Fatalf("run %s: %d rows for the shared id, want its own one", run, n)
		}
	}
	d.wantOnce(t, "same id on two runs", ids...)
}

// (f) Two distinct decisions with identical content are two rows, however often each is retried.
func TestDecisionDedupe_IdenticalContentTwoDecisions_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	at := time.Now().UTC().Truncate(time.Microsecond)
	allow := retryCases()[0]
	body, ids := batchBody(t, at, allow, allow)
	for range 3 {
		if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
			t.Fatalf("batch = %d", code)
		}
	}
	for i, id := range ids {
		if code := postSingleFallback(t, d.srvs[0], d.tok, allow, id, at); code != http.StatusAccepted {
			t.Fatalf("single fallback of record %d = %d", i, code)
		}
	}
	d.wantOnce(t, "identical content", ids...)
	var n int
	if err := d.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE id = ANY($1)`, ids).Scan(&n); err != nil || n != 2 {
		t.Fatalf("rows for two identical decisions = %d (%v), want 2", n, err)
	}
}

// (k) The control plane's own spool. A batch whose database append fails is spooled, a derived scan row
// included. The process restarts (a new server and spool over the same directory), a restamped direct retry of
// the same records commits, and the spool drains: one stored row per record and one per derived row, and the
// chain verifies. A line that is not a decision's drains through the generic path as before.
func TestDecisionDedupe_SpoolDrainAfterRestart_PG(t *testing.T) {
	pool := throwawayBarePGPool(t)
	h := newHarness(t)
	run := uuid.New()
	tok := h.mintRunToken(t, run)
	path := filepath.Join(t.TempDir(), "audit-spool.jsonl")
	door := func(chain *spoolDoorChain) *Server {
		srv, _ := newBatchServer(h, &batchDoorStore{})
		srv.cfg.Audit = chain
		return srv
	}

	spoolA, err := NewAuditSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	chainA := &spoolDoorChain{pool: pool, spool: spoolA}
	chainA.fail.Store(true)
	cases := retryCases()
	body, ids := batchBody(t, time.Now().UTC().Add(-3*time.Hour), cases...) // outside the window: each receipt restamps
	if code := postBatchTo(t, door(chainA), tok, body); code != http.StatusAccepted {
		t.Fatalf("a batch with the store down = %d, want 202 (spooled)", code)
	}
	all := withScanRow(ids)
	if n := spoolA.Lines(); n != len(all) {
		t.Fatalf("spool holds %d lines, want %d", n, len(all))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(raw), `"decision_replay":true`); n != len(all) {
		t.Fatalf("%d spool lines carry the decision mark, want all %d", n, len(all))
	}

	// The process restarts: a new spool over the same file, a new server, the store back.
	spoolB, err := NewAuditSpool(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := spoolB.Lines(); n != len(all) {
		t.Fatalf("restarted spool holds %d lines, want %d", n, len(all))
	}
	time.Sleep(5 * time.Millisecond) // the direct retry's receipt is later than the spooled one's
	if code := postBatchTo(t, door(&spoolDoorChain{pool: pool, spool: spoolB}), tok, body); code != http.StatusAccepted {
		t.Fatalf("the direct retry = %d, want 202", code)
	}
	n, err := spoolB.Drain(t.Context(), store.Recorder{Pool: pool}, 100)
	if err != nil || n != len(all) {
		t.Fatalf("drain = %d, %v; want %d", n, err, len(all))
	}
	for _, id := range all {
		var rows int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE id = $1 AND run_id = $2`, id, run).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("id %s stored %d times after the retry and the drain (%v), want once", id, rows, err)
		}
	}
	if spoolB.Lines() != 0 {
		t.Fatalf("spool still holds %d lines after the drain", spoolB.Lines())
	}

	// Control: a line that is not a decision's goes through the generic read-back, which matches id and time.
	plain := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC().Truncate(time.Microsecond), RunID: &run,
		ActorType: types.ActorSystem, Actor: "test", Action: "test.plain", Outcome: "success"}
	later := plain
	later.Time = plain.Time.Add(time.Hour)
	for i, ev := range []types.AuditEvent{plain, plain, later} {
		if err := spoolB.Append(ev); err != nil {
			t.Fatal(err)
		}
		if n, err := spoolB.Drain(t.Context(), store.Recorder{Pool: pool}, 100); err != nil || n != 1 {
			t.Fatalf("plain line %d: drain = %d, %v; want 1", i, n, err)
		}
	}
	var rows int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE id = $1`, plain.ID).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("plain event rows = %d (%v), want 2: the same id and time once, the same id at another time again", rows, err)
	}
	if st, err := store.NewPG(pool).VerifyAuditChain(t.Context()); err != nil || !st.OK {
		t.Fatalf("VerifyAuditChain = %+v, %v", st, err)
	}
}
