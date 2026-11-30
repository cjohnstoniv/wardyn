// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochFake is an in-memory store.RunTokenEpoch: the run's lineage, the generations cut, and their receipts.
type epochFake struct {
	mu        sync.Mutex
	jti, prev string
	cuts      map[int64]store.PauseRevoke
	cutIDs    map[int64][2]string // the ids each generation's cut replaced
	creds     map[int64]int       // credentials recorded as revoked per generation (the broker's durable rows)
	owed      []store.OwedPauseEvent
	written   map[uuid.UUID]bool
	complete  map[int64]bool
	leases    []uuid.UUID
	cutCalls  int
	onCut     func()
	gate      bool  // RunTokenLineage reports a cut run as bound (off for the pause tests that never present a token)
	readErr   error // RunTokenLineage and PauseGenCut
	leaseErr  error
	recordErr error
}

var _ store.RunTokenEpoch = (*epochFake)(nil)

func newEpochFake() *epochFake {
	return &epochFake{cuts: map[int64]store.PauseRevoke{}, cutIDs: map[int64][2]string{}, creds: map[int64]int{}, written: map[uuid.UUID]bool{}, complete: map[int64]bool{}}
}

func (e *epochFake) CutRunTokenLineage(_ context.Context, _ uuid.UUID, gen int64) (store.CutLineage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cutCalls++
	if e.onCut != nil {
		e.onCut()
	}
	if r, ok := e.cuts[gen]; ok {
		ids := e.cutIDs[gen]
		return store.CutLineage{JTI: ids[0], Prev: ids[1], Revoked: r.JTIRevoke}, nil
	}
	e.cuts[gen] = store.PauseRevoke{Cut: true}
	jti, prev := e.jti, e.prev
	if strings.HasPrefix(jti, store.TokenCutPrefix) {
		jti = ""
	}
	e.cutIDs[gen] = [2]string{jti, prev}
	e.jti, e.prev = store.TokenCutPrefix+"x", ""
	return store.CutLineage{JTI: jti, Prev: prev, Cut: true}, nil
}

func (e *epochFake) RecordLineageRevoked(_ context.Context, _ uuid.UUID, gen int64, revoked string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.cuts[gen]
	if !ok {
		return errors.New("generation never cut")
	}
	r.JTIRevoke = revoked
	e.cuts[gen] = r
	return nil
}

func (e *epochFake) RunTokenLineage(context.Context, uuid.UUID) (bool, string, string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.gate && len(e.cuts) > 0, e.jti, e.prev, e.readErr
}

func (e *epochFake) PauseGenCut(_ context.Context, _ uuid.UUID, gen int64) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.cuts[gen]
	return ok, e.readErr
}

// EndRunCredentialLeases ends the leases and counts them on the generation in one step, as the store's statement does.
func (e *epochFake) EndRunCredentialLeases(_ context.Context, _ uuid.UUID, gen int64) ([]uuid.UUID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.leaseErr != nil {
		return nil, e.leaseErr
	}
	ids := e.leases
	e.leases = nil
	if r, ok := e.cuts[gen]; ok {
		r.LeasesEnded += len(ids)
		e.cuts[gen] = r
	}
	for _, id := range ids {
		e.owed = append(e.owed, store.OwedPauseEvent{ApprovalID: id, EventID: uuid.New(), Gen: gen, EventTime: time.Now().UTC().Truncate(time.Microsecond)})
	}
	return ids, nil
}

func (e *epochFake) OwedPauseEvents(context.Context, uuid.UUID) ([]store.OwedPauseEvent, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []store.OwedPauseEvent
	for _, o := range e.owed {
		if !e.written[o.ApprovalID] {
			out = append(out, o)
		}
	}
	return out, nil
}

func (e *epochFake) MarkPauseEventWritten(_ context.Context, _, approvalID uuid.UUID) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.written[approvalID] = true
	return nil
}

func (e *epochFake) RecordPauseRevoke(_ context.Context, _ uuid.UUID, gen int64, ado string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recordErr != nil {
		return e.recordErr
	}
	cur, ok := e.cuts[gen]
	if !ok {
		return errors.New("generation never cut")
	}
	cur.ADO = ado
	e.cuts[gen], e.complete[gen] = cur, true
	return nil
}

func (e *epochFake) PauseRevokeFor(_ context.Context, _ uuid.UUID, gen int64) (store.PauseRevoke, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.cuts[gen]
	r.Credentials = e.creds[gen]
	return r, e.complete[gen], nil
}

// recordCredential is the broker's durable row for one revoked credential of generation gen.
func (e *epochFake) recordCredential(gen int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.creds[gen]++
}

// stopEpochs gives each stopStore its epoch state, so the stop fixture's store cuts and gates as PG does.
var stopEpochs sync.Map // *stopStore -> *epochFake

func (s *stopStore) epoch() *epochFake {
	e, _ := stopEpochs.LoadOrStore(s, newEpochFake())
	return e.(*epochFake)
}

func (s *stopStore) CutRunTokenLineage(ctx context.Context, id uuid.UUID, gen int64) (store.CutLineage, error) {
	s.log.add("revoke:cut")
	return s.epoch().CutRunTokenLineage(ctx, id, gen)
}
func (s *stopStore) RecordLineageRevoked(ctx context.Context, id uuid.UUID, gen int64, revoked string) error {
	return s.epoch().RecordLineageRevoked(ctx, id, gen, revoked)
}
func (s *stopStore) RunTokenLineage(ctx context.Context, id uuid.UUID) (bool, string, string, error) {
	return s.epoch().RunTokenLineage(ctx, id)
}
func (s *stopStore) PauseGenCut(ctx context.Context, id uuid.UUID, gen int64) (bool, error) {
	return s.epoch().PauseGenCut(ctx, id, gen)
}
func (s *stopStore) EndRunCredentialLeases(ctx context.Context, id uuid.UUID, gen int64) ([]uuid.UUID, error) {
	return s.epoch().EndRunCredentialLeases(ctx, id, gen)
}
func (s *stopStore) OwedPauseEvents(ctx context.Context, id uuid.UUID) ([]store.OwedPauseEvent, error) {
	return s.epoch().OwedPauseEvents(ctx, id)
}
func (s *stopStore) MarkPauseEventWritten(ctx context.Context, id, approvalID uuid.UUID) error {
	return s.epoch().MarkPauseEventWritten(ctx, id, approvalID)
}
func (s *stopStore) RecordPauseRevoke(ctx context.Context, id uuid.UUID, gen int64, ado string) error {
	return s.epoch().RecordPauseRevoke(ctx, id, gen, ado)
}
func (s *stopStore) PauseRevokeFor(ctx context.Context, id uuid.UUID, gen int64) (store.PauseRevoke, bool, error) {
	return s.epoch().PauseRevokeFor(ctx, id, gen)
}

var _ store.RunTokenEpoch = (*stopStore)(nil)

// RevokeEpoch makes the fixtures' broker revoke epochs as the production broker does; it minted nothing, so it
// revokes nothing. A stopped pause refuses its Resume, and fails its settle, on a broker without the method.
func (b *raceBroker) RevokeEpoch(context.Context, uuid.UUID, int64) (broker.EpochRevoke, error) {
	return broker.EpochRevoke{}, nil
}

// recIdentity records the identity revokes a pause makes.
type recIdentity struct {
	identity.Provider
	mu        sync.Mutex
	jtis      []string
	runWide   int
	revokeErr error
	failJTI   string // when set, only this jti's revoke fails, with failErr
	failErr   error
}

func (p *recIdentity) RevokeJTI(_ context.Context, jti string, _ uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jtis = append(p.jtis, jti)
	if p.failJTI != "" && jti == p.failJTI {
		return p.failErr
	}
	return p.revokeErr
}

func (p *recIdentity) setRevokeErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.revokeErr, p.jtis = err, nil
}

func (p *recIdentity) RevokeRun(context.Context, uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runWide++
	return nil
}

// epochBroker records RevokeEpoch calls and each credential it revokes on the store's durable rows; every other
// broker call is unused here.
type epochBroker struct {
	MintBroker
	ep        *epochFake
	mu        sync.Mutex
	gens      []int64
	minted    int // credentials minted and not revoked yet
	failAfter int // with failErr: fail after recording this many credentials of a pass
	failErr   error
	runWide   int
}

func (b *epochBroker) RevokeEpoch(_ context.Context, _ uuid.UUID, gen int64) (broker.EpochRevoke, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gens = append(b.gens, gen)
	var out broker.EpochRevoke
	for b.minted > 0 {
		if b.failErr != nil && out.Credentials == b.failAfter {
			err := b.failErr
			b.failErr = nil
			return out, err
		}
		b.ep.recordCredential(gen)
		b.minted--
		out.Credentials++
	}
	if b.failErr != nil {
		err := b.failErr
		b.failErr = nil
		return out, err
	}
	return out, nil
}

func (b *epochBroker) RevokeRun(context.Context, uuid.UUID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.runWide++
	return nil
}

// revokeFixture is the stop fixture with a recording identity provider and a broker that revokes epochs.
type revokeFixture struct {
	*stopFixture
	idp *recIdentity
	brk *epochBroker
	ep  *epochFake
}

func newRevokeFixture(t *testing.T) *revokeFixture {
	t.Helper()
	f := newStopFixture(t)
	idp := &recIdentity{Provider: f.srv.cfg.Identity}
	brk := &epochBroker{}
	f.srv.cfg.Identity, f.srv.cfg.Broker = idp, brk
	ep := f.ss.epoch()
	brk.ep = ep
	ep.jti, ep.prev = uuid.NewString(), uuid.NewString()
	return &revokeFixture{stopFixture: f, idp: idp, brk: brk, ep: ep}
}

// revokeHeld calls revokeAtPause for the row's current generation under the run's lock, as every caller does.
func (f *revokeFixture) revokeHeld(t *testing.T) (revokeReceipt, error) {
	t.Helper()
	lctx, unlock, err := f.srv.lockRunOp(context.Background(), f.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	at, _, _ := f.ss.row()
	return f.srv.revokeAtPause(lctx, f.run.ID, pauseGen(types.AgentRun{PausedAt: at}))
}

func (f *revokeFixture) pauseRevokeData(t *testing.T) any {
	t.Helper()
	ev := f.audit.eventsFor(f.run.ID, "run.pause")
	if len(ev) == 0 {
		t.Fatal("no run.pause row")
	}
	return leaseAuditData(t, ev[len(ev)-1])["revoke"]
}

// TestRevokeAtPause_NeverRevokesRunWide: a stopped pause revokes its lineage's own tokens one by one and its epoch
// through the broker, and never revokes the run as a whole, at the identity provider or the broker.
func TestRevokeAtPause_NeverRevokesRunWide(t *testing.T) {
	f := newRevokeFixture(t)
	jti, prev := f.ep.jti, f.ep.prev
	f.stop(t)
	if f.idp.runWide != 0 || f.brk.runWide != 0 {
		t.Fatalf("run-wide revokes: identity %d broker %d; want none", f.idp.runWide, f.brk.runWide)
	}
	if !slices.Equal(f.idp.jtis, []string{jti, prev}) {
		t.Fatalf("single-token revokes %v; want the lineage's own %v", f.idp.jtis, []string{jti, prev})
	}
	if len(f.brk.gens) != 1 {
		t.Fatalf("RevokeEpoch calls %v; want one", f.brk.gens)
	}
	data, ok := f.pauseRevokeData(t).(map[string]any)
	if !ok || data["lineage_cut"] != true || data["jti_revoke"] != "revoked" {
		t.Fatalf("run.pause revoke = %v; want the lineage cut and revoked", f.pauseRevokeData(t))
	}
}

// TestRevokeAtPause_ReturnsJTIRevokeError: a failed single-token revoke is returned and the pause records revoke
// failed. The failure is kept for its generation: Resume retries the revoke of the same ids, without a second cut,
// refuses to start the agent while the provider still fails, and the receipt completes only once a retry succeeds.
func TestRevokeAtPause_ReturnsJTIRevokeError(t *testing.T) {
	f := newRevokeFixture(t)
	jti, prev := f.ep.jti, f.ep.prev
	f.idp.setRevokeErr(errors.New("revocation store down"))
	f.stop(t)
	if got := f.pauseRevokeData(t); got != "failed" {
		t.Fatalf("run.pause revoke = %v; want failed", got)
	}
	at, _, _ := f.ss.row()
	gen := pauseGen(types.AgentRun{PausedAt: at})
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); complete {
		t.Fatal("the receipt completed after the provider failed")
	}
	f.idp.setRevokeErr(errors.New("revocation store still down"))
	w := f.post(t, "resume", "")
	if w.Code != http.StatusServiceUnavailable || ruRead(t, w).Reason != reasonRunPauseRevokeFailed {
		t.Fatalf("resume while the provider fails = %d %s; want 503 %s", w.Code, w.Body.String(), reasonRunPauseRevokeFailed)
	}
	if !slices.Equal(f.idp.jtis, []string{jti, prev}) {
		t.Fatalf("the resume's retry revoked %v; want the generation's own cut ids %v", f.idp.jtis, []string{jti, prev})
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the refused resume: %q owed %v; want stopped with its start owed", reason, owed)
	}
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); complete {
		t.Fatal("the receipt completed while the provider still failed")
	}

	// The provider answers again: the next call retries the same ids and completes the receipt.
	f.idp.setRevokeErr(nil)
	rc, err := f.revokeHeld(t)
	if err != nil || rc.JTIRevoke != "revoked" || !slices.Equal(f.idp.jtis, []string{jti, prev}) {
		t.Fatalf("retry = %+v, %v, revoked %v; want the same ids revoked", rc, err, f.idp.jtis)
	}
	if r, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); !complete || r.JTIRevoke != "revoked" {
		t.Fatalf("receipt after the retry = %+v complete %v; want complete with the lineage revoked", r, complete)
	}
	if f.ep.cutCalls != 3 || len(f.ep.cuts) != 1 {
		t.Fatalf("cut calls %d over %d generations; want three calls on one cut", f.ep.cutCalls, len(f.ep.cuts))
	}

	g := newRevokeFixture(t)
	g.idp.setRevokeErr(errors.New("revocation store down"))
	gAt := microNow()
	g.ss.setRow(&gAt, types.PauseStopped, true)
	if rc, err := g.revokeHeld(t); err == nil || rc.JTIRevoke != "failed" {
		t.Fatalf("revokeAtPause = %+v, %v; want the revoke error and jti_revoke failed", rc, err)
	}
}

// TestRevokeAtPause_ResumeCatchesLateMint: Resume revokes again before its claim, so a mint committed after the
// pause's listing is revoked before the agent starts; the second call cuts nothing and writes one already_cut row.
func TestRevokeAtPause_ResumeCatchesLateMint(t *testing.T) {
	f := newRevokeFixture(t)
	f.stop(t)
	f.brk.minted = 1 // committed after the pause's listing
	f.post(t, "resume", "")
	if len(f.brk.gens) != 2 || f.brk.gens[0] != f.brk.gens[1] {
		t.Fatalf("RevokeEpoch generations %v; want the pause's and the resume's, of one generation", f.brk.gens)
	}
	if f.ep.cutCalls != 2 || len(f.idp.jtis) != 2 {
		t.Fatalf("cut calls %d, single-token revokes %v; want two calls and only the first revoking", f.ep.cutCalls, f.idp.jtis)
	}
	if n := countAlreadyCut(f.audit.eventsFor(f.run.ID, "credential.revoke"), t); n != 1 {
		t.Fatalf("already_cut rows %d; want one", n)
	}
	if r, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, f.brk.gens[0]); !complete || r.Credentials != 1 {
		t.Fatalf("receipt %+v complete %v; want complete with the late mint counted", r, complete)
	}
}

func countAlreadyCut(evs []types.AuditEvent, t *testing.T) int {
	n := 0
	for _, ev := range evs {
		if leaseAuditData(t, ev)["lineage"] == "already_cut" {
			n++
		}
	}
	return n
}

// TestRevokeAtPause_AfterEndAndOnEndError: the revoke runs after the end, also when the end fails or is
// unsupported, and the unsupported end's failure row carries revoke.
func TestRevokeAtPause_AfterEndAndOnEndError(t *testing.T) {
	f := newRevokeFixture(t)
	f.stop(t)
	calls := f.log.snapshot()
	if a, b := indexOf(calls, "end"), indexOf(calls, "revoke:cut"); a < 0 || b < 0 || a > b {
		t.Fatalf("calls %v: want the end before the cut", calls)
	}

	for _, endErr := range []error{errors.New("runtime down"), runner.ErrEndUnsupported} {
		g := newRevokeFixture(t)
		g.sr.endErr = endErr
		g.post(t, "pause", `{"stop":true}`)
		if g.ep.cutCalls != 1 {
			t.Fatalf("end error %v: cut calls %d; want the revoke to run once", endErr, g.ep.cutCalls)
		}
		if errors.Is(endErr, runner.ErrEndUnsupported) {
			if _, ok := g.pauseRevokeData(t).(map[string]any); !ok {
				t.Fatalf("the unsupported end's run.pause row revoke = %v; want the receipt", g.pauseRevokeData(t))
			}
		}
	}
}

// TestRevokeAtPause_SettleCompletes: settle revokes a stopped row whose start is owed after its end; a complete
// receipt needs no second call; a row whose start landed gets no call; a revoke error fails the settle.
func TestRevokeAtPause_SettleCompletes(t *testing.T) {
	f := newRevokeFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
	if !f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
		t.Fatal("settle of a stopped row did not settle")
	}
	if f.ep.cutCalls != 1 || len(f.brk.gens) != 1 {
		t.Fatalf("settle: cut calls %d, epoch calls %v; want one revoke", f.ep.cutCalls, f.brk.gens)
	}
	f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
	f.srv.settlePause(context.Background(), f.sr, f.run.ID)
	if f.ep.cutCalls != 1 || countAlreadyCut(f.audit.eventsFor(f.run.ID, "credential.revoke"), t) != 0 {
		t.Fatal("a settle over a complete receipt called the revoke again")
	}

	g := newRevokeFixture(t)
	g.ss.setRow(&at, types.PauseStopped, false)
	g.ss.settles[g.run.ID] = time.Now().Add(-time.Hour)
	g.srv.settlePause(context.Background(), g.sr, g.run.ID)
	if g.ep.cutCalls != 0 {
		t.Fatal("settle revoked a stopped row whose start already landed")
	}

	h := newRevokeFixture(t)
	h.ss.setRow(&at, types.PauseStopped, true)
	h.ss.settles[h.run.ID] = time.Now().Add(-time.Hour)
	h.ep.leaseErr = errors.New("approvals unreachable")
	if h.srv.settlePause(context.Background(), h.sr, h.run.ID) {
		t.Fatal("settle with a failed revoke settled")
	}
}

// TestRevokeAtPause_NilBrokerCompletes: with no broker nothing was minted, so the lineage, leases and Azure DevOps
// tokens are revoked and the receipt completes with no credentials; Resume proceeds.
func TestRevokeAtPause_NilBrokerCompletes(t *testing.T) {
	f := newRevokeFixture(t)
	f.srv.cfg.Broker = nil
	f.ep.leases = []uuid.UUID{uuid.New()}
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	rc, err := f.revokeHeld(t)
	if err != nil || rc.Credentials != 0 || rc.LeasesEnded != 1 || !rc.LineageCut {
		t.Fatalf("revokeAtPause = %+v, %v; want a complete receipt with zero credentials", rc, err)
	}
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, rc.Gen); !complete {
		t.Fatal("the receipt is not complete")
	}
	if n := len(f.audit.eventsFor(f.run.ID, "approval.expire")); n != 1 {
		t.Fatalf("approval.expire rows %d; want one", n)
	}
	if w := f.post(t, "resume", ""); w.Code == http.StatusServiceUnavailable {
		t.Fatalf("resume with no broker = %d %s; want it to proceed", w.Code, w.Body.String())
	}
}

// TestRevokeAtPause_BrokerWithoutEpochRevokeFailsClosed: a non-nil broker without the epoch revoke is a failed
// revoke, never a skipped one. The lineage is cut and the receipt stays incomplete; Resume answers 503
// run_pause_revoke_failed with no start and no proxy replace; and settle keeps the record owed, so Resume keeps
// refusing with the same answer until the revoke completes.
func TestRevokeAtPause_BrokerWithoutEpochRevokeFailsClosed(t *testing.T) {
	f := newStopFixture(t)
	f.srv.cfg.Broker = &fakeBroker{}
	if _, ok := f.srv.cfg.Broker.(epochRevoker); ok {
		t.Fatal("fixture: the broker revokes epochs")
	}
	f.stop(t)
	pausedAt, _, _ := f.ss.row()
	gen := pauseGen(types.AgentRun{PausedAt: pausedAt})
	// The cut is step 1, so the call got past the identity provider and stopped at the broker, before the receipt.
	if r, complete, err := f.ss.epoch().PauseRevokeFor(context.Background(), f.run.ID, gen); err != nil || !r.Cut || complete {
		t.Fatalf("receipt %+v complete %v err %v; want the lineage cut and the receipt incomplete", r, complete, err)
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.pause"); len(ev) == 0 || leaseAuditData(t, ev[len(ev)-1])["revoke"] != "failed" {
		t.Fatalf("run.pause rows %+v; want the stop's row to say revoke failed", ev)
	}
	before := len(f.log.snapshot())
	w := f.post(t, "resume", "")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), reasonRunPauseRevokeFailed) {
		t.Fatalf("resume = %d %s; want 503 %s", w.Code, w.Body.String(), reasonRunPauseRevokeFailed)
	}
	// The stop's record stays while its revoke is owed, so Resume settles first and may end the stopped sandbox again;
	// it never starts the agent, replaces the proxy or claims the run.
	for _, c := range f.log.snapshot()[before:] {
		if c == "start" || c == "resuming" || strings.HasPrefix(c, "replace:") {
			t.Fatalf("resume calls %v; want no start, no proxy replace and no resuming mark", f.log.snapshot()[before:])
		}
	}
	if len(f.sr.starts()) != 0 || len(f.rr.replaced) != 0 {
		t.Fatalf("starts %v replaced %d; want none", f.sr.starts(), len(f.rr.replaced))
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the refusal: %q owed %v; want stopped with its start owed", reason, owed)
	}
	if _, complete, _ := f.ss.epoch().PauseRevokeFor(context.Background(), f.run.ID, gen); complete {
		t.Fatal("Resume's revoke completed the receipt on a broker that cannot revoke")
	}

	// A crash after the mark: settle ends the sandbox, then the revoke fails, so the record stays owed.
	g := newStopFixture(t)
	g.srv.cfg.Broker = &fakeBroker{}
	at := microNow()
	g.ss.setRow(&at, types.PauseStopped, true)
	g.ss.settles[g.run.ID] = time.Now().Add(-time.Hour)
	if g.srv.settlePause(context.Background(), g.sr, g.run.ID) {
		t.Fatal("settle with a broker that cannot revoke settled")
	}
	if !g.log.has("end") || !g.ss.owing() {
		t.Fatalf("settle calls %v owing %v; want the end, and the record still owed", g.log.snapshot(), g.ss.owing())
	}
	if r, complete, _ := g.ss.epoch().PauseRevokeFor(context.Background(), g.run.ID, pauseGen(types.AgentRun{PausedAt: &at})); !r.Cut || complete {
		t.Fatalf("settle's receipt %+v complete %v; want the lineage cut and the receipt incomplete", r, complete)
	}
	if w := g.post(t, "resume", ""); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), reasonRunPauseRevokeFailed) {
		t.Fatalf("resume after the failed settle = %d %s; want 503 %s", w.Code, w.Body.String(), reasonRunPauseRevokeFailed)
	}
	if len(g.sr.starts()) != 0 || len(g.rr.replaced) != 0 {
		t.Fatalf("starts %v replaced %d; want none", g.sr.starts(), len(g.rr.replaced))
	}
}

// TestRevokeAtPause_ReceiptCarriesADO: the receipt and its record carry the Azure DevOps token outcome.
func TestRevokeAtPause_ReceiptCarriesADO(t *testing.T) {
	f := newRevokeFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	rc, err := f.revokeHeld(t)
	if err != nil || rc.ADO != "revoked" {
		t.Fatalf("revokeAtPause = %+v, %v; want ado revoked", rc, err)
	}
	if r, _, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, rc.Gen); r.ADO != "revoked" {
		t.Fatalf("recorded ado %q; want revoked", r.ADO)
	}
	for a, want := range map[adoRevoke]string{adoRevoked: "revoked", adoRevokeRefused: "refused", adoRevokeUnfinished: "unfinished"} {
		if got := adoRevokeOutcome(a); got != want {
			t.Fatalf("adoRevokeOutcome(%d) = %q; want %q", a, got, want)
		}
	}
}

// TestRevokeAtPause_NotOnFreeze: a frozen pause is no boundary, and a call for a generation the row has left is a
// whole no-op with one already_cut row.
func TestRevokeAtPause_NotOnFreeze(t *testing.T) {
	f := newRevokeFixture(t)
	if w := f.post(t, "pause", ""); w.Code != http.StatusOK {
		t.Fatalf("pause = %d %s", w.Code, w.Body.String())
	}
	if f.ep.cutCalls != 0 || len(f.brk.gens) != 0 || len(f.idp.jtis) != 0 {
		t.Fatalf("a frozen pause revoked: cuts %d epochs %v jtis %v", f.ep.cutCalls, f.brk.gens, f.idp.jtis)
	}
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, true)
	if _, err := f.revokeHeld(t); err != nil {
		t.Fatal(err)
	}
	if f.ep.cutCalls != 0 || countAlreadyCut(f.audit.eventsFor(f.run.ID, "credential.revoke"), t) != 1 {
		t.Fatal("a call on a resuming row was not a whole no-op with one already_cut row")
	}
}

// TestAgentRunAtPause_ParseRecord: the at-pause record is resumable only when it names this run, for a harness that
// resumes by id, with an id in the launcher's shape. A record naming no run (an older launcher) is unverified, one
// naming another run or holding a malformed id is not resumable either, and none of those keeps its id or path. An
// image without the mode, or output past the bound, is not resumable.
func TestAgentRunAtPause_ParseRecord(t *testing.T) {
	run := uuid.New()
	const conv = "0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b"
	rec := func(harness, runID, id, extra string) string {
		r := `{"harness":"` + harness + `"`
		if runID != "" {
			r += `,"run_id":"` + runID + `"`
		}
		return r + `,"conversation_id":"` + id + `"` + extra + `}`
	}
	for _, c := range []struct {
		out       string
		ok, resum bool
		record    string
		path      string
	}{
		{rec("claude-code", run.String(), conv, `,"project_path":"/home/agent/work/r"`), true, true, recordVerified, "/home/agent/work/r"},
		{"noise\n" + rec("codex-cli", run.String(), conv, "") + "\n", true, true, recordVerified, ""},
		{rec("codex-cli", run.String(), "", ""), true, false, recordVerified, ""},
		{rec("aider", run.String(), conv, ""), true, false, recordVerified, ""},
		{rec("claude-code", run.String(), conv, `,"project_path":"/home/agent/work/../.aws"`), true, true, recordVerified, ""},
		{rec("claude-code", run.String(), conv, `,"project_path":"/etc"`), true, true, recordVerified, ""},
		{rec("claude-code", "", conv, `,"project_path":"/home/agent/work"`), true, false, recordUnverified, ""},
		{rec("claude-code", uuid.NewString(), conv, `,"project_path":"/home/agent/work"`), true, false, recordOtherRun, ""},
		{rec("claude-code", "{"+run.String()+"}", conv, ""), true, false, recordOtherRun, ""},
		{rec("claude-code", "r", conv, ""), true, false, recordOtherRun, ""},
		{rec("claude-code", run.String(), "-cccccccc", ""), true, false, recordMalformedID, ""},
		{rec("codex-cli", run.String(), "0b6c1a2e3-f4d-4e5f-8a9b-0c1d2e3f4a5b", ""), true, false, recordMalformedID, ""},
		{rec("codex-cli", run.String(), conv+"\\n", ""), true, false, recordMalformedID, ""},
		{"usage: agent-run '<task>'", false, false, "", ""},
		{"", false, false, "", ""},
		{strings.Repeat("x", atPauseOutputMax+1), false, false, "", ""},
	} {
		h, ok := parseAtPause(c.out, run)
		if ok != c.ok || h.Resumable != c.resum || h.Record != c.record || h.ProjectPath != c.path {
			t.Fatalf("parseAtPause(%.90q) = %+v ok %v; want ok %v resumable %v record %q path %q", c.out, h, ok, c.ok, c.resum, c.record, c.path)
		}
		if h.Record != recordVerified && (h.ConversationID != "" || h.ProjectPath != "") {
			t.Fatalf("parseAtPause(%.90q) kept %+v from a record not verified", c.out, h)
		}
		d := harnessAudit(h, atPauseOK)
		if _, has := d["conversation_id"]; d["resumable"] != h.Resumable || d["record"] != h.Record || has != (h.Record == recordVerified) {
			t.Fatalf("harnessAudit(%+v) = %v; want the checked record, and the id only when verified", h, d)
		}
	}
	for _, at := range []string{atPauseUnsupported, atPauseFailed, atPauseNotRun} {
		if d := harnessAudit(harnessResume{Harness: "claude-code", ConversationID: "x", Resumable: true}, at); d["at_pause"] != at || d["resumable"] != false {
			t.Fatalf("harnessAudit(%s) = %v; want not resumable with at_pause %s", at, d, at)
		}
	}
}

// TestRevokeAtPause_CountsSurviveARetry: the receipt's counts come from the generation's durable rows, so a failure
// between the leases' end and the broker call, or one after the first of two credentials, loses no count on retry.
func TestRevokeAtPause_CountsSurviveARetry(t *testing.T) {
	for _, failAfter := range []int{0, 1} {
		f := newRevokeFixture(t)
		f.ep.leases = []uuid.UUID{uuid.New()}
		f.brk.minted, f.brk.failAfter, f.brk.failErr = 2, failAfter, errors.New("broker store down")
		at := microNow()
		f.ss.setRow(&at, types.PauseStopped, true)
		if _, err := f.revokeHeld(t); err == nil {
			t.Fatalf("failAfter=%d: the first pass did not fail", failAfter)
		}
		rc, err := f.revokeHeld(t)
		if err != nil || rc.LeasesEnded != 1 || rc.Credentials != 2 {
			t.Fatalf("failAfter=%d: retry = %+v, %v; want one lease and two credentials", failAfter, rc, err)
		}
		if r, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, rc.Gen); !complete || r.LeasesEnded != 1 || r.Credentials != 2 {
			t.Fatalf("failAfter=%d: receipt %+v complete %v", failAfter, r, complete)
		}
	}
}

// refusingAudit refuses approval.expire rows while refuse is set, as an audit store that neither writes nor spools.
type refusingAudit struct {
	audit.Recorder
	mu     sync.Mutex
	refuse bool
}

func (a *refusingAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	a.mu.Lock()
	refuse := a.refuse
	a.mu.Unlock()
	if refuse && ev.Action == "approval.expire" {
		return errors.New("audit store refused the row")
	}
	return a.Recorder.Record(ctx, ev)
}

// TestRevokeAtPause_OwedApprovalEventSettles: the approval.expire event is owed in the step that ends the lease.
// After an interruption between the end and the event, the next pass writes exactly one event with the owed id, and
// the receipt completes only after it. A refused event stays owed and the receipt incomplete until a later accepted
// write leaves exactly one row.
func TestRevokeAtPause_OwedApprovalEventSettles(t *testing.T) {
	f := newRevokeFixture(t)
	f.srv.cfg.Broker = nil
	lease := uuid.New()
	f.ep.leases = []uuid.UUID{lease}
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	gen := pauseGen(types.AgentRun{PausedAt: &at})
	// The interrupted pass: the cut and the lease's end committed, no event written.
	if _, err := f.ep.CutRunTokenLineage(context.Background(), f.run.ID, gen); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ep.EndRunCredentialLeases(context.Background(), f.run.ID, gen); err != nil {
		t.Fatal(err)
	}
	owedID := f.ep.owed[0].EventID
	if n := len(f.audit.eventsFor(f.run.ID, "approval.expire")); n != 0 {
		t.Fatalf("approval.expire rows before the next pass %d", n)
	}
	rc, err := f.revokeHeld(t)
	evs := f.audit.eventsFor(f.run.ID, "approval.expire")
	if err != nil || len(evs) != 1 || evs[0].ID != owedID || evs[0].Target != lease.String() || rc.LeasesEnded != 1 {
		t.Fatalf("next pass = %+v, %v, rows %+v; want one row with the owed id", rc, err, evs)
	}
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); !complete {
		t.Fatal("the receipt is not complete after the owed event was written")
	}

	g := newRevokeFixture(t)
	g.srv.cfg.Broker = nil
	ra := &refusingAudit{Recorder: g.srv.cfg.Audit, refuse: true}
	g.srv.cfg.Audit = ra
	g.ep.leases = []uuid.UUID{uuid.New()}
	g.ss.setRow(&at, types.PauseStopped, true)
	if _, err := g.revokeHeld(t); !errors.Is(err, errPauseEventRefused) {
		t.Fatalf("a refused event = %v; want errPauseEventRefused", err)
	}
	if _, complete, _ := g.ep.PauseRevokeFor(context.Background(), g.run.ID, gen); complete {
		t.Fatal("the receipt completed with its event refused")
	}
	if owed, _ := g.ep.OwedPauseEvents(context.Background(), g.run.ID); len(owed) != 1 {
		t.Fatalf("owed events %v; want the refused one still owed", owed)
	}
	ra.mu.Lock()
	ra.refuse = false
	ra.mu.Unlock()
	if _, err := g.revokeHeld(t); err != nil {
		t.Fatal(err)
	}
	if evs := g.audit.eventsFor(g.run.ID, "approval.expire"); len(evs) != 1 || evs[0].ID != g.ep.owed[0].EventID {
		t.Fatalf("rows after the accepted write %+v; want exactly one with the owed id", evs)
	}
	if _, complete, _ := g.ep.PauseRevokeFor(context.Background(), g.run.ID, gen); !complete {
		t.Fatal("the receipt is not complete after the accepted write")
	}
}

// TestRevokeAtPause_ADORevokeRunsOnEarlierFailure: a failed lineage revoke, a failed lease end and a refused owed
// event each still run the Azure DevOps PAT revoke, return the error, skip the broker's revoke and leave the receipt
// incomplete for the next call.
func TestRevokeAtPause_ADORevokeRunsOnEarlierFailure(t *testing.T) {
	for name, fail := range map[string]func(f *revokeFixture){
		"lineage revoke": func(f *revokeFixture) { f.idp.revokeErr = errors.New("identity provider down") },
		"lease end":      func(f *revokeFixture) { f.ep.leaseErr = errors.New("store down") },
		"owed event": func(f *revokeFixture) {
			f.srv.cfg.Audit = &refusingAudit{Recorder: f.srv.cfg.Audit, refuse: true}
			f.ep.leases = []uuid.UUID{uuid.New()}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRevokeFixture(t)
			fail(f)
			at := microNow()
			f.ss.setRow(&at, types.PauseStopped, true)
			rc, err := f.revokeHeld(t)
			if err == nil || rc.ADO != "revoked" {
				t.Fatalf("revokeAtPause = %+v, %v; want the error returned after the ado revoke", rc, err)
			}
			if len(f.brk.gens) != 0 {
				t.Fatalf("the broker revoked %v after an earlier failure", f.brk.gens)
			}
			if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, rc.Gen); complete {
				t.Fatal("the receipt completed after a failure")
			}
		})
	}
}

// TestRevokeAtPause_StopsOnLostHold: a hold lost after the fence stops the call before the leases end, or, lost
// after them, before the broker's revoke; neither writes the receipt.
func TestRevokeAtPause_StopsOnLostHold(t *testing.T) {
	for _, at := range []int{1, 2} {
		t.Run(fmt.Sprintf("check %d", at), func(t *testing.T) {
			f := newRevokeFixture(t)
			f.ep.leases = []uuid.UUID{uuid.New()}
			calls := 0
			prev := pauseLockHeld
			pauseLockHeld = func(ctx context.Context) error {
				if calls++; calls == at {
					return db.ErrLockLost
				}
				return prev(ctx)
			}
			t.Cleanup(func() { pauseLockHeld = prev })
			now := microNow()
			f.ss.setRow(&now, types.PauseStopped, true)
			rc, err := f.revokeHeld(t)
			if !errors.Is(err, db.ErrLockLost) || len(f.brk.gens) != 0 {
				t.Fatalf("revokeAtPause = %v, broker gens %v; want the lost hold and no broker revoke", err, f.brk.gens)
			}
			if ended := len(f.ep.leases) == 0; ended != (at == 2) {
				t.Fatalf("leases ended = %v at check %d", ended, at)
			}
			if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, rc.Gen); complete {
				t.Fatal("the receipt completed on a lost hold")
			}
		})
	}
}

// RetireRunTokenLineage re-opens the lineage on the fresh token as the store's statement does, which also replaces
// the cut sentinel the epoch gate reads.
func (s *stopStore) RetireRunTokenLineage(ctx context.Context, id uuid.UUID, fresh string) (string, string, error) {
	jti, prev, err := s.reviveStore.RetireRunTokenLineage(ctx, id, fresh)
	e := s.epoch()
	e.mu.Lock()
	e.jti, e.prev = fresh, ""
	e.mu.Unlock()
	return jti, prev, err
}

// TestRenew_ResumingFirstRenewServed: a stopped pause resumes, and the replacement proxy's first renewal, made
// through the real renew door on its fresh token before it reports ready, answers 200 within firstRenewWithin.
func TestRenew_ResumingFirstRenewServed(t *testing.T) {
	const firstRenewWithin = time.Minute
	f := newRevokeFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	start := time.Now()
	renewed := 0
	f.sr.onReplace = func(cfg []byte) {
		var c struct {
			RunToken string `json:"run_token"`
		}
		if err := json.Unmarshal(cfg, &c); err != nil || c.RunToken == "" {
			t.Errorf("the replaced proxy's config carries no run token: %v", err)
			return
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/internal/token/renew", nil)
		r.Header.Set("Authorization", "Bearer "+c.RunToken)
		r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
		w := httptest.NewRecorder()
		// The proxy renews on the internal listener: the console handler answers no internal path once a
		// control-plane CA is set, as the fixture's is.
		panicFails(t, f.srv.InternalHandler()).ServeHTTP(deadlineRecorder{w}, r)
		if w.Code != http.StatusOK {
			t.Errorf("first renewal on the fresh token = %d %s; want 200", w.Code, w.Body.String())
		}
		if d := time.Since(start); d > firstRenewWithin {
			t.Errorf("first renewal answered %s after Resume; want within %s", d, firstRenewWithin)
		}
		renewed++
	}
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s; want 200", w.Code, w.Body.String())
	}
	if renewed != 1 {
		t.Fatalf("renewals before ready = %d; want 1", renewed)
	}
}

// atPauseRunner answers the --at-pause exec with code and out; every other exec goes to the stop runner.
type atPauseRunner struct {
	*stopRunner
	code int
	out  string
}

func (r *atPauseRunner) ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	if len(spec.Argv) == 3 && spec.Argv[0] == "sh" && spec.Argv[2] == atPauseScript {
		return &runner.ExecSession{Stdout: strings.NewReader(r.out), Wait: func() (int, error) { return r.code, nil }}, nil
	}
	return r.stopRunner.ExecStream(ctx, ref, spec)
}

// TestAgentRunAtPause_ServerReadsExit: the old-image guard's exit 3 reads as unsupported, the launcher's exit 4 (no
// record written) and any other failure as failed, and only a record read on exit 0 as ok.
func TestAgentRunAtPause_ServerReadsExit(t *testing.T) {
	const rec = `{"harness":"claude-code","run_id":"RUN","conversation_id":"0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b","project_path":"/home/agent/work"}` + "\n"
	for _, c := range []struct {
		code      int
		out, want string
		resumable bool
	}{
		{0, rec, atPauseOK, true},
		{3, "", atPauseUnsupported, false},
		{4, rec, atPauseFailed, false},
		{1, "", atPauseFailed, false},
		{0, "not a record", atPauseFailed, false},
	} {
		f := newStopFixture(t)
		out := strings.ReplaceAll(c.out, "RUN", f.run.ID.String())
		f.srv.cfg.Runner = &atPauseRunner{stopRunner: f.sr, code: c.code, out: out}
		h, at := f.srv.harnessAtPause(context.Background(), f.run)
		if at != c.want || h.Resumable != c.resumable {
			t.Fatalf("exit %d %q = %+v %s; want %s resumable %v", c.code, out, h, at, c.want, c.resumable)
		}
	}
}

// TestPauseStop_RevokeFailedKeepsIntent: a stop whose agent and sandbox stopped but whose revoke failed keeps its
// record, so the pause sweep's next pass revokes and only then clears it.
func TestPauseStop_RevokeFailedKeepsIntent(t *testing.T) {
	f := newRevokeFixture(t)
	f.idp.setRevokeErr(errors.New("revocation store down"))
	f.stop(t)
	at, _, _ := f.ss.row()
	gen := pauseGen(types.AgentRun{PausedAt: at})
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); complete || !f.ss.owing() || f.log.has("clear-intent") {
		t.Fatalf("receipt complete %v, owing %v, calls %v; want the revoke owed and the record kept", complete, f.ss.owing(), f.log.snapshot())
	}
	f.idp.setRevokeErr(nil)
	f.srv.settlePauses(context.Background(), f.sr)
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); !complete || f.ss.owing() {
		t.Fatalf("after the sweep: receipt complete %v, owing %v; want the revoke done and the record cleared", complete, f.ss.owing())
	}
}

// TestSettleStopped_RevokesWhileEndFails: a stopped row a crash left before its revoke, whose sandbox's end keeps
// failing or whose agent's exit stays unconfirmed, is revoked on the settle's first pass; the record stays for the end
// and settles once the end works.
func TestSettleStopped_RevokesWhileEndFails(t *testing.T) {
	shortFlushBound(t)
	for name, fail := range map[string]func(*revokeFixture){
		"end fails":             func(f *revokeFixture) { f.sr.endErr = errors.New("runtime down") },
		"unsupported, not exit": func(f *revokeFixture) { f.sr.endErr, f.sr.flushOut = runner.ErrEndUnsupported, "left: 5\n" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newRevokeFixture(t)
			fail(f)
			at := microNow()
			f.ss.setRow(&at, types.PauseStopped, true)
			f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
			gen := pauseGen(types.AgentRun{PausedAt: &at})
			for pass := 1; pass <= 2; pass++ {
				if f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
					t.Fatalf("pass %d settled with the end failing", pass)
				}
				if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); !complete || !f.ss.owing() {
					t.Fatalf("pass %d: receipt complete %v, owing %v; want the revoke done and the record kept", pass, complete, f.ss.owing())
				}
			}
			f.sr.endErr, f.sr.flushOut = nil, ""
			f.srv.settlePauses(context.Background(), f.sr)
			if f.ss.owing() {
				t.Fatal("the record is still owed after the end worked")
			}
		})
	}
}

// TestPauseStop_EndUnsupportedExitedRevokeFailedKeepsIntent: a runtime that cannot end the sandbox, after a flush that
// saw the agent exit, with a revoke that failed, keeps the record until a settle's revoke completes.
func TestPauseStop_EndUnsupportedExitedRevokeFailedKeepsIntent(t *testing.T) {
	f := newRevokeFixture(t)
	f.sr.endErr = runner.ErrEndUnsupported
	f.idp.setRevokeErr(errors.New("revocation store down"))
	if w := f.post(t, "pause", `{"stop":true}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunPauseUnsupported) ||
		!strings.Contains(w.Body.String(), "has stopped") {
		t.Fatalf("pause = %d %s, want 409 run_pause_unsupported saying the agent stopped", w.Code, w.Body.String())
	}
	if !f.ss.owing() || f.log.has("clear-intent") {
		t.Fatalf("calls %v: the record was cleared with the revoke owed", f.log.snapshot())
	}
	f.idp.setRevokeErr(nil)
	f.srv.settlePauses(context.Background(), f.sr)
	at, _, _ := f.ss.row()
	if _, complete, _ := f.ep.PauseRevokeFor(context.Background(), f.run.ID, pauseGen(types.AgentRun{PausedAt: at})); !complete || f.ss.owing() {
		t.Fatalf("after the sweep: receipt complete %v, owing %v; want the revoke done and the record cleared", complete, f.ss.owing())
	}
}
