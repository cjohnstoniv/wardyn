// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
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
	return &epochFake{cuts: map[int64]store.PauseRevoke{}, complete: map[int64]bool{}}
}

func (e *epochFake) CutRunTokenLineage(_ context.Context, _ uuid.UUID, gen int64) (string, string, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cutCalls++
	if e.onCut != nil {
		e.onCut()
	}
	if _, ok := e.cuts[gen]; ok {
		return "", "", false, nil
	}
	e.cuts[gen] = store.PauseRevoke{Cut: true}
	jti, prev := e.jti, e.prev
	e.jti, e.prev = store.TokenCutPrefix+"x", ""
	return jti, prev, true, nil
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

func (e *epochFake) EndRunCredentialLeases(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ids := e.leases
	e.leases = nil
	return ids, e.leaseErr
}

func (e *epochFake) RecordPauseRevoke(_ context.Context, _ uuid.UUID, gen int64, r store.PauseRevoke) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recordErr != nil {
		return e.recordErr
	}
	cur, ok := e.cuts[gen]
	if !ok {
		return errors.New("generation never cut")
	}
	cur.Credentials += r.Credentials
	cur.GitHubQueued += r.GitHubQueued
	cur.LeasesEnded += r.LeasesEnded
	cur.ADO = r.ADO
	e.cuts[gen], e.complete[gen] = cur, true
	return nil
}

func (e *epochFake) PauseRevokeFor(_ context.Context, _ uuid.UUID, gen int64) (store.PauseRevoke, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cuts[gen], e.complete[gen], nil
}

// stopEpochs gives each stopStore its epoch state, so the stop fixture's store cuts and gates as PG does.
var stopEpochs sync.Map // *stopStore -> *epochFake

func (s *stopStore) epoch() *epochFake {
	e, _ := stopEpochs.LoadOrStore(s, newEpochFake())
	return e.(*epochFake)
}

func (s *stopStore) CutRunTokenLineage(ctx context.Context, id uuid.UUID, gen int64) (string, string, bool, error) {
	s.log.add("revoke:cut")
	return s.epoch().CutRunTokenLineage(ctx, id, gen)
}
func (s *stopStore) RunTokenLineage(ctx context.Context, id uuid.UUID) (bool, string, string, error) {
	return s.epoch().RunTokenLineage(ctx, id)
}
func (s *stopStore) PauseGenCut(ctx context.Context, id uuid.UUID, gen int64) (bool, error) {
	return s.epoch().PauseGenCut(ctx, id, gen)
}
func (s *stopStore) EndRunCredentialLeases(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	return s.epoch().EndRunCredentialLeases(ctx, id)
}
func (s *stopStore) RecordPauseRevoke(ctx context.Context, id uuid.UUID, gen int64, r store.PauseRevoke) error {
	return s.epoch().RecordPauseRevoke(ctx, id, gen, r)
}
func (s *stopStore) PauseRevokeFor(ctx context.Context, id uuid.UUID, gen int64) (store.PauseRevoke, bool, error) {
	return s.epoch().PauseRevokeFor(ctx, id, gen)
}

var _ store.RunTokenEpoch = (*stopStore)(nil)

// recIdentity records the identity revokes a pause makes.
type recIdentity struct {
	identity.Provider
	mu        sync.Mutex
	jtis      []string
	runWide   int
	revokeErr error
}

func (p *recIdentity) RevokeJTI(_ context.Context, jti string, _ uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jtis = append(p.jtis, jti)
	return p.revokeErr
}

func (p *recIdentity) RevokeRun(context.Context, uuid.UUID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runWide++
	return nil
}

// epochBroker records RevokeEpoch calls; every other broker call is unused here.
type epochBroker struct {
	MintBroker
	mu      sync.Mutex
	gens    []int64
	minted  int // credentials minted since the last call
	runWide int
}

func (b *epochBroker) RevokeEpoch(_ context.Context, _ uuid.UUID, gen int64) (broker.EpochRevoke, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gens = append(b.gens, gen)
	n := b.minted
	b.minted = 0
	return broker.EpochRevoke{Credentials: n}, nil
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
// failed; Resume refuses to start the agent on its own call's failure and leaves the row stopped.
func TestRevokeAtPause_ReturnsJTIRevokeError(t *testing.T) {
	f := newRevokeFixture(t)
	f.idp.revokeErr = errors.New("revocation store down")
	f.stop(t)
	if got := f.pauseRevokeData(t); got != "failed" {
		t.Fatalf("run.pause revoke = %v; want failed", got)
	}
	f.ep.recordErr = errors.New("receipt write failed")
	w := f.post(t, "resume", "")
	if w.Code != http.StatusServiceUnavailable || ruRead(t, w).Reason != reasonRunPauseRevokeFailed {
		t.Fatalf("resume after a failed revoke = %d %s; want 503 %s", w.Code, w.Body.String(), reasonRunPauseRevokeFailed)
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the refused resume: %q owed %v; want stopped with its start owed", reason, owed)
	}

	g := newRevokeFixture(t)
	g.idp.revokeErr = errors.New("revocation store down")
	at := microNow()
	g.ss.setRow(&at, types.PauseStopped, true)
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

// TestAgentRunAtPause_ParseRecord: the at-pause record is resumable only for a harness that resumes by id, with an
// id; an image without the mode, or output past the bound, is not resumable.
func TestAgentRunAtPause_ParseRecord(t *testing.T) {
	for _, c := range []struct {
		out       string
		ok, resum bool
	}{
		{`{"harness":"claude-code","conversation_id":"0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b","project_path":"/home/agent/work/r"}`, true, true},
		{"noise\n" + `{"harness":"codex-cli","conversation_id":"0b6c1a2e-3f4d-4e5f-8a9b-0c1d2e3f4a5b"}` + "\n", true, true},
		{`{"harness":"codex-cli","conversation_id":""}`, true, false},
		{`{"harness":"aider","conversation_id":"abc12345"}`, true, false},
		{"usage: agent-run '<task>'", false, false},
		{"", false, false},
		{strings.Repeat("x", atPauseOutputMax+1), false, false},
	} {
		h, ok := parseAtPause(c.out)
		if ok != c.ok || h.Resumable != c.resum {
			t.Fatalf("parseAtPause(%.60q) = %+v ok %v; want ok %v resumable %v", c.out, h, ok, c.ok, c.resum)
		}
	}
	if d := harnessAudit(harnessResume{}, false); d["at_pause"] != "unsupported" || d["resumable"] != false {
		t.Fatalf("harnessAudit of no record = %v", d)
	}
}
