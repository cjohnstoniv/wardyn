// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_RunTokenEpoch_DoorsRefusePriorLineage: after a stopped pause's cut, the run token from before it is refused
// at the mint and injection doors, and the fresh lineage a revive stores is accepted at once; the old one stays
// refused. A passing token is proved to reach each door's own handler: the broker is called with that token's claims
// and answers the grant missing, which only the handler turns into 404 grant_not_found.
func TestPG_RunTokenEpoch_DoorsRefusePriorLineage(t *testing.T) {
	pool := throwawayPGPool(t)
	st := store.NewPG(pool)
	h := newHarness(t)
	cfg := baseTestConfig(h, st)
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.Approvals = h.approvals
	cfg.Broker = h.broker
	h.broker.mintErr = broker.ErrGrantNotFound
	cfg.Runner = &fakeRunner{}
	srv := testServer(t, cfg)
	ctx := t.Context()
	run, err := st.CreateRun(ctx, types.AgentRun{
		ID: uuid.New(), CreatedAt: time.Now(), UpdatedAt: time.Now(),
		CreatedBy: "op@example.com", Agent: "claude-code", Task: "epoch doors",
		ConfinementClass: types.CC2, State: types.RunRunning, RunnerTarget: "docker",
		Interactive: true, SandboxRef: "wardyn-agent-epoch-doors",
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	mint := func(t *testing.T) identity.RunIdentity {
		t.Helper()
		id, err := h.idp.MintRunIdentity(ctx, run.ID, "alice@example.com", "", internalAudience, false)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	old := mint(t)
	if _, _, err := st.RetireRunTokenLineage(ctx, run.ID, old.JTI); err != nil {
		t.Fatal(err)
	}
	doors := map[string]func(tok string) (int, string){
		"mint": func(tok string) (int, string) {
			w := do(t, srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, `{"grant_id":"`+uuid.NewString()+`"}`)
			return w.Code, w.Body.String()
		},
		"injection": func(tok string) (int, string) {
			w := do(t, srv, http.MethodGet, "/api/v1/internal/injection/"+uuid.NewString(), tok, "")
			return w.Code, w.Body.String()
		},
	}
	passes := func(t *testing.T, when string, ri identity.RunIdentity) {
		t.Helper()
		for name, door := range doors {
			h.broker.mu.Lock()
			h.broker.lastCall = nil
			h.broker.mu.Unlock()
			code, body := door(ri.Token)
			h.broker.mu.Lock()
			called := h.broker.lastCall
			h.broker.mu.Unlock()
			if code != http.StatusNotFound || !strings.Contains(body, reasonGrantNotFound) || called == nil || called.JTI != ri.JTI {
				t.Fatalf("%s %s = %d %s, broker called with %+v; want the handler's 404 %s for this token", name, when, code, body, called, reasonGrantNotFound)
			}
		}
	}
	refused := func(t *testing.T, when, tok string) {
		t.Helper()
		for name, door := range doors {
			if code, body := door(tok); code != http.StatusUnauthorized || !strings.Contains(body, reasonRunTokenPriorEpoch) {
				t.Fatalf("%s %s = %d %s; want 401 %s", name, when, code, body, reasonRunTokenPriorEpoch)
			}
		}
	}
	passes(t, "before the pause", old)
	gen := time.Now().UnixMicro()
	if c, err := st.CutRunTokenLineage(ctx, run.ID, gen); err != nil || !c.Cut || c.JTI != old.JTI {
		t.Fatalf("CutRunTokenLineage = %+v, %v; want the old lineage cut", c, err)
	}
	refused(t, "after the cut", old.Token)
	fresh := mint(t)
	if _, _, err := st.RetireRunTokenLineage(ctx, run.ID, fresh.JTI); err != nil {
		t.Fatal(err)
	}
	passes(t, "with the revive's fresh token", fresh)
	refused(t, "after the revive", old.Token)
}

// TestPG_RunTokenEpoch_RecoverRefusedAfterCut: the recover door answers a token from before a stopped pause's real
// cut 403 run_token_cut, and once a revive stored a fresh lineage 503 token_lineage_retired, with no token sent and
// no recovery recorded either time.
func TestPG_RunTokenEpoch_RecoverRefusedAfterCut(t *testing.T) {
	f := rdNewFixture(t)
	ctx := t.Context()
	run := f.newRun(t, rdRunOpts{onRunner: true, pauses: true})
	f.window(t, store.OutageKindRunnerLink, &f.rn.ID, time.Hour, nil)
	gen := time.Now().UnixMicro()
	if c, err := f.st.CutRunTokenLineage(ctx, run.run.ID, gen); err != nil || !c.Cut || c.JTI != run.jti {
		t.Fatalf("CutRunTokenLineage = %+v, %v; want the run's lineage cut", c, err)
	}
	cut := f.lineage(t, run.run.ID)
	if !strings.HasPrefix(cut.JTI, store.TokenCutPrefix) {
		t.Fatalf("lineage after the cut = %+v; want the cut sentinel", cut)
	}
	f.wantRefused(t, run, cut, f.ask(t, run.token, f.rn.ID), rdRefusal{code: http.StatusForbidden, reason: reasonRunTokenCut})
	if _, _, err := f.st.RetireRunTokenLineage(ctx, run.run.ID, "revive-fresh"); err != nil {
		t.Fatal(err)
	}
	fresh := f.lineage(t, run.run.ID)
	f.wantRefused(t, run, fresh, f.ask(t, run.token, f.rn.ID), rdRefusal{code: http.StatusServiceUnavailable, reason: reasonTokenLineageRetired})
}

// pauseLab is one database with a RUNNING run on a stored lineage, a GitHub grant, a broker minting it on the
// database (its credential.mint rows are what a pause lists) and a server over the same store whose identity
// records each single-token revoke.
type pauseLab struct {
	pool  *pgxpool.Pool
	st    store.PG
	srv   *Server
	idp   *recIdentity
	audit *syncAudit
	brk   *broker.Broker
	run   types.AgentRun
	grant uuid.UUID
	jti   string // the run's lineage before the pause
}

func newPauseLab(t *testing.T) *pauseLab {
	t.Helper()
	pool := throwawayPGPool(t)
	st := store.NewPG(pool)
	h := newHarness(t)
	l := &pauseLab{pool: pool, st: st, idp: &recIdentity{Provider: h.idp}, audit: &syncAudit{}, jti: uuid.NewString()}
	l.brk = broker.New(broker.NewPgxStore(pool), nil, store.Recorder{Pool: pool}, nil,
		&broker.FakeGitHubMinter{Token: "ghs_pause_" + strings.ReplaceAll(uuid.NewString(), "-", "")})
	cfg := baseTestConfig(h, st)
	cfg.Identity, cfg.Audit, cfg.Broker, cfg.Runner = l.idp, l.audit, l.brk, &fakeRunner{}
	l.srv = testServer(t, cfg)
	ctx := t.Context()
	id := uuid.New()
	run, err := st.CreateRun(ctx, types.AgentRun{
		ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now(), CreatedBy: "op@example.com", Agent: "claude-code",
		Task: "pause revoke", ConfinementClass: types.CC2, State: types.RunRunning, RunnerTarget: "docker",
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), SandboxRef: "wardyn-agent-pause-revoke",
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	l.run = run
	if _, _, err := st.RetireRunTokenLineage(ctx, id, l.jti); err != nil {
		t.Fatal(err)
	}
	scope, _ := json.Marshal(map[string]any{"repos": []string{"acme/widgets"}, "permissions": map[string]string{"contents": "read"}})
	spec, _ := json.Marshal(types.GrantSpec{Kind: types.GrantGitHubToken, Scope: scope, TTLSeconds: 600})
	l.grant = uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO credential_grants (id, run_id, spec) VALUES ($1, $2, $3)`, l.grant, id, spec); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *pauseLab) mint(t *testing.T) string {
	t.Helper()
	got, err := l.brk.MintForGrant(t.Context(), &identity.Claims{RunID: l.run.ID, SPIFFEID: l.run.SPIFFEID}, l.grant)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return got.JTI
}

// stop leaves the row as a stopped pause does, and answers its generation.
func (l *pauseLab) stop(t *testing.T) (time.Time, int64) {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := l.pool.Exec(t.Context(), `UPDATE agent_runs SET paused_at = $2, paused_reason = $3 WHERE id = $1`,
		l.run.ID, at, string(types.PauseStopped)); err != nil {
		t.Fatal(err)
	}
	return at, at.UnixMicro()
}

// revoke calls revokeAtPause for gen under the run's lock, as every caller does.
func (l *pauseLab) revoke(t *testing.T, gen int64) revokeReceipt {
	t.Helper()
	lctx, unlock, err := l.srv.lockRunOp(t.Context(), l.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	rc, err := l.srv.revokeAtPause(lctx, l.run.ID, gen)
	if err != nil {
		t.Fatalf("revokeAtPause(%d) = %+v, %v", gen, rc, err)
	}
	return rc
}

// revokedGen is jti's run_pause_revoked_jtis generation, or 0 with no row.
func (l *pauseLab) revokedGen(t *testing.T, jti string) int64 {
	t.Helper()
	var gen int64
	if err := l.pool.QueryRow(t.Context(), `SELECT COALESCE(max(pause_gen), 0) FROM run_pause_revoked_jtis WHERE run_id = $1 AND jti = $2`,
		l.run.ID, jti).Scan(&gen); err != nil {
		t.Fatal(err)
	}
	return gen
}

func (l *pauseLab) alreadyCut(t *testing.T) int {
	t.Helper()
	return countAlreadyCut(l.audit.eventsFor(l.run.ID, "credential.revoke"), t)
}

func (l *pauseLab) wantSpared(t *testing.T, fresh, freshMint string) {
	t.Helper()
	if bound, jti, _, err := l.st.RunTokenLineage(t.Context(), l.run.ID); err != nil || !bound || jti != fresh {
		t.Fatalf("lineage = %v %q, %v; want the fresh lineage %q kept", bound, jti, err, fresh)
	}
	l.idp.mu.Lock()
	revoked := slices.Clone(l.idp.jtis)
	l.idp.mu.Unlock()
	if slices.Contains(revoked, fresh) || !slices.Contains(revoked, l.jti) {
		t.Fatalf("single-token revokes = %v; want the old lineage %s and never the fresh one", revoked, l.jti)
	}
	if freshMint != "" && l.revokedGen(t, freshMint) != 0 {
		t.Fatalf("the fresh lineage's mint %s was revoked", freshMint)
	}
}

// TestPG_RevokeAtPause_CrashThenResumeSparesFreshLineage: a Resume claimed the cut pause, stored the revive's fresh
// lineage and minted on it, and crashed before its clear. Neither a direct call for the stopped generation nor one
// for the claimed row's touches the fresh lineage: it stays the run's, is never revoked, its mint is not in the
// pause's revoked set, and each call writes exactly one already_cut row.
func TestPG_RevokeAtPause_CrashThenResumeSparesFreshLineage(t *testing.T) {
	l := newPauseLab(t)
	ctx := t.Context()
	before := l.mint(t)
	at, gen := l.stop(t)
	if rc := l.revoke(t, gen); rc.Credentials != 1 || !rc.LineageCut {
		t.Fatalf("the pause's revoke = %+v; want the lineage cut and one credential", rc)
	}
	resumeAt, ok, err := l.st.MarkRunResuming(ctx, l.run.ID, at, time.Minute)
	if err != nil || !ok {
		t.Fatalf("MarkRunResuming = %v, %v", ok, err)
	}
	fresh := uuid.NewString()
	if _, _, err := l.st.RetireRunTokenLineage(ctx, l.run.ID, fresh); err != nil {
		t.Fatal(err)
	}
	freshMint := l.mint(t)
	// The crash: the claim is never cleared.
	for _, g := range []int64{gen, resumeAt.UnixMicro()} {
		n := l.alreadyCut(t)
		l.revoke(t, g)
		if got := l.alreadyCut(t); got != n+1 {
			t.Fatalf("already_cut rows after the call for %d = %d; want %d", g, got, n+1)
		}
		l.wantSpared(t, fresh, freshMint)
	}
	if l.revokedGen(t, before) != gen {
		t.Fatalf("the mint from before the pause is not in its revoked set")
	}
}

// TestPG_RevokeAtPause_SecondCallAfterReopenSparesToken: a move's commit stores the destination's lineage with the
// row still stopped at the cut generation, and its second revoke for that generation leaves the destination's token
// the run's, never revokes it, revokes a source mint committed after the first listing under the same generation,
// and writes one already_cut row.
func TestPG_RevokeAtPause_SecondCallAfterReopenSparesToken(t *testing.T) {
	l := newPauseLab(t)
	ctx := t.Context()
	l.mint(t)
	_, gen := l.stop(t)
	if rc := l.revoke(t, gen); rc.Credentials != 1 {
		t.Fatalf("the pause's revoke = %+v; want one credential", rc)
	}
	late := l.mint(t)
	dest := uuid.NewString()
	if _, _, err := l.st.RetireRunTokenLineage(ctx, l.run.ID, dest); err != nil {
		t.Fatal(err)
	}
	n := l.alreadyCut(t)
	if rc := l.revoke(t, gen); rc.Credentials != 2 {
		t.Fatalf("the second revoke = %+v; want the generation's two credentials", rc)
	}
	if got := l.alreadyCut(t); got != n+1 {
		t.Fatalf("already_cut rows = %d; want %d", got, n+1)
	}
	l.wantSpared(t, dest, "")
	if l.revokedGen(t, late) != gen {
		t.Fatalf("the late source mint %s was not revoked under generation %d", late, gen)
	}
}
