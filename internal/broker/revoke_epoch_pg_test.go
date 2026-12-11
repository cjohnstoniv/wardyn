// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey/subjectkeytest"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochMintRow writes the credential.mint success row a broker mint writes, for a jti sealed without a mint.
func (f *sealFixture) epochMintRow(t *testing.T, jti string) {
	t.Helper()
	ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), RunID: &f.runID, ActorType: types.ActorSystem,
		Actor: "wardyn-broker", Action: "credential.mint", Target: "github", Outcome: "success",
		Data: []byte(`{"jti":"` + jti + `","grant_id":"` + f.grantID.String() + `"}`)}
	if err := (poolAudit{f.pool}).Record(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
}

// pauseRevokedRows answers each run_pause_revoked_jtis row of the run as jti -> {pause_gen, target_revoke, audited}.
func (f *sealFixture) pauseRevokedRows(t *testing.T) map[string][3]any {
	t.Helper()
	rows, err := f.pool.Query(t.Context(), `SELECT jti, pause_gen, target_revoke, audited FROM run_pause_revoked_jtis WHERE run_id = $1`, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][3]any{}
	for rows.Next() {
		var jti, target string
		var gen int64
		var audited bool
		if err := rows.Scan(&jti, &gen, &target, &audited); err != nil {
			t.Fatal(err)
		}
		out[jti] = [3]any{gen, target, audited}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each jti minted before a stopped pause is revoked once, by that pause's generation; a second call for it revokes
// nothing; a jti minted after it waits for the next stopped pause.
func TestPG_RevokeEpoch_ScopedToPlacementEpoch(t *testing.T) {
	f := newSealFixture(t, true)
	ctx := approvaltest.RaiseCtx(t.Context(), t, f.pool, f.runID)
	var before []string
	for range 2 {
		got, err := f.b.MintForGrant(ctx, callerFor(f.runID), f.grantID)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, got.JTI)
	}
	gen1 := time.Now().UnixMicro()
	if got, err := f.b.RevokeEpoch(ctx, f.runID, gen1); err != nil || got.Credentials != 2 {
		t.Fatalf("first pause RevokeEpoch = %+v, %v; want 2 credentials", got, err)
	}
	if got, err := f.b.RevokeEpoch(ctx, f.runID, gen1); err != nil || got.Credentials != 0 {
		t.Fatalf("second call for the same pause = %+v, %v; want nothing revoked", got, err)
	}
	after, err := f.b.MintForGrant(ctx, callerFor(f.runID), f.grantID)
	if err != nil {
		t.Fatal(err)
	}
	rows := f.pauseRevokedRows(t)
	if _, ok := rows[after.JTI]; ok || len(rows) != 2 {
		t.Fatalf("revoked rows after a resume's mint = %v; want only the two from before the pause", rows)
	}
	gen2 := gen1 + 1
	if got, err := f.b.RevokeEpoch(ctx, f.runID, gen2); err != nil || got.Credentials != 1 {
		t.Fatalf("next pause RevokeEpoch = %+v, %v; want the one mint after the resume", got, err)
	}
	rows = f.pauseRevokedRows(t)
	for _, j := range before {
		if rows[j][0] != gen1 || rows[j][2] != true {
			t.Fatalf("jti from before the first pause = %v; want pause_gen %d, audited", rows[j], gen1)
		}
	}
	if rows[after.JTI][0] != gen2 || rows[after.JTI][2] != true {
		t.Fatalf("jti from after the resume = %v; want pause_gen %d, audited", rows[after.JTI], gen2)
	}
	seen := map[string]int{}
	for _, r := range auditRows(t, f.pool, f.runID, "credential.revoke") {
		if r["scope"] == "run_pause" {
			seen[r["jti"].(string)]++
		}
	}
	if len(seen) != 3 {
		t.Fatalf("run_pause revoke rows by jti = %v; want 3 jtis", seen)
	}
	for j, n := range seen {
		if n != 1 {
			t.Fatalf("jti %s has %d run_pause revoke rows; want exactly 1", j, n)
		}
	}
}

// A stopped pause queues its GitHub tokens for the hand-back worker and calls GitHub itself never: a GitHub that holds
// every call does not delay it. The worker then presents the sealed token. An expired row is never called, handed_back
// and abandoned rows are recorded as answered and never queued, and a failed sealed-row read writes no row.
func TestPG_RevokeEpoch_GitHubTargetRevoke(t *testing.T) {
	logs := captureLog(t)
	f := newSealFixture(t, true)
	ctx := approvaltest.RaiseCtx(t.Context(), t, f.pool, f.runID)
	hold := newGHServer(t, func(string, int) int { return 0 }) // every call hangs
	b := f.workerBroker(t, hold)
	live, err := f.b.MintForGrant(ctx, callerFor(f.runID), f.grantID)
	if err != nil {
		t.Fatal(err)
	}
	f.sealDirect(t, "jti-expired", "ghs_epoch_expired", time.Now().Add(time.Hour))
	f.epochMintRow(t, "jti-expired")
	if _, err := f.pool.Exec(ctx, `UPDATE run_github_token_seals SET expires_at = now() - interval '1 minute' WHERE run_id = $1 AND jti = 'jti-expired'`, f.runID); err != nil {
		t.Fatal(err)
	}
	for jti, outcome := range map[string]string{"jti-back": sealHandedBack, "jti-abandoned": sealAbandoned} {
		f.sealDirect(t, jti, "ghs_epoch_"+strings.TrimPrefix(jti, "jti-"), time.Now().Add(time.Hour))
		f.epochMintRow(t, jti)
		if _, err := f.pool.Exec(ctx, `UPDATE run_github_token_seals SET ended_at = now(), ended_outcome = $2 WHERE run_id = $1 AND jti = $3`,
			f.runID, outcome, jti); err != nil {
			t.Fatal(err)
		}
	}

	// A failed sealed-row read writes no row on that pass.
	closed, err := pgxpool.NewWithConfig(ctx, f.pool.Config().Copy())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	unread := New(NewPgxStore(f.pool), nil, poolAudit{f.pool}, nil, f.gh).WithTokenSeal(NewTokenSeal(closed, f.keys))
	gen := time.Now().UnixMicro()
	if _, err := unread.RevokeEpoch(ctx, f.runID, gen); err == nil || !strings.Contains(err.Error(), "read sealed github tokens") {
		t.Fatalf("RevokeEpoch with an unreadable seal store = %v", err)
	}
	if rows := auditRows(t, f.pool, f.runID, "credential.revoke"); len(rows) != 0 {
		t.Fatalf("credential.revoke rows after a failed read = %d, want 0", len(rows))
	}
	if rows := f.pauseRevokedRows(t); len(rows) != 0 {
		t.Fatalf("revoked rows after a failed read = %v, want none", rows)
	}

	start := time.Now()
	got, err := b.RevokeEpoch(ctx, f.runID, gen)
	if err != nil || got.Credentials != 4 || got.GitHubQueued != 1 {
		t.Fatalf("RevokeEpoch = %+v, %v; want 4 credentials, 1 queued", got, err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("RevokeEpoch took %s against a GitHub that holds every call", d)
	}
	if c := hold.calls(); len(c) != 0 {
		t.Fatalf("RevokeEpoch made %d GitHub calls, want 0", len(c))
	}
	want := map[string]string{live.JTI: targetRevokeQueued, "jti-expired": sealExpired, "jti-back": sealHandedBack, "jti-abandoned": sealAbandoned}
	for _, r := range auditRows(t, f.pool, f.runID, "credential.revoke") {
		if r["scope"] != "run_pause" || r["target_revoke"] != want[r["jti"].(string)] {
			t.Fatalf("credential.revoke row %v; want scope run_pause and target_revoke %q", r, want[r["jti"].(string)])
		}
	}
	for jti, st := range want {
		if row := f.pauseRevokedRows(t)[jti]; row[1] != st || row[2] != true {
			t.Fatalf("revoked row %s = %v; want target_revoke %s, audited", jti, row, st)
		}
	}
	if r := f.row(t, live.JTI); !r.due {
		t.Fatalf("live token's seal row = %+v, want queued", r)
	}
	if r := f.row(t, "jti-expired"); r.outcome != sealExpired || r.due {
		t.Fatalf("expired seal row = %+v, want ended expired, never queued", r)
	}
	for _, jti := range []string{"jti-back", "jti-abandoned"} {
		if r := f.row(t, jti); r.due {
			t.Fatalf("seal row %s = %+v, was queued", jti, r)
		}
	}

	ok := newGHServer(t, func(string, int) int { return http.StatusNoContent })
	f.workerBroker(t, ok).githubRevokePass(ctx)
	if c := ok.calls(); len(c) != 1 || c[0] != f.gh.Token {
		t.Fatalf("the worker presented %v; want the live token's sealed copy once", c)
	}
	var success bool
	for _, r := range auditRows(t, f.pool, f.runID, "github_token.revoke") {
		success = success || (r["_outcome"] == "success" && r["jti"] == live.JTI && r["target_outcome"] == targetRevoked)
	}
	if !success {
		t.Fatalf("no github_token.revoke success row for %s", live.JTI)
	}
	for _, tok := range []string{f.gh.Token, "ghs_epoch_expired", "ghs_epoch_back", "ghs_epoch_abandoned"} {
		assertNoTokenInAudit(t, f.pool, f.runID, tok)
		if strings.Contains(logs.String(), tok) {
			t.Fatalf("a log line carries the token value %q", tok)
		}
	}
}

// epochHookStore is the PG store with a hook before each claim, and a mark that fails once for each jti in failMark.
type epochHookStore struct {
	*PgxStore
	beforeClaim func(jti string)
	failMark    map[string]bool
}

func (s *epochHookStore) ClaimEpochRevoke(ctx context.Context, runID uuid.UUID, gen int64, jti, kind, target string) (EpochClaim, error) {
	if s.beforeClaim != nil {
		s.beforeClaim(jti)
	}
	return s.PgxStore.ClaimEpochRevoke(ctx, runID, gen, jti, kind, target)
}

func (s *epochHookStore) MarkEpochRevoked(ctx context.Context, runID uuid.UUID, jti string) error {
	if s.failMark[jti] {
		delete(s.failMark, jti)
		return errors.New("planted mark failure")
	}
	return s.PgxStore.MarkEpochRevoked(ctx, runID, jti)
}

// A token read as held that runs out before the pause asks for it is recorded as expired, on its audit row, its
// revoked row and the count: never queued, and the worker gets nothing.
func TestPG_RevokeEpoch_ExpiresBeforeQueue(t *testing.T) {
	f := newSealFixture(t, true)
	ctx := approvaltest.RaiseCtx(store.WithAuditReplay(t.Context()), t, f.pool, f.runID)
	live, err := f.b.MintForGrant(ctx, callerFor(f.runID), f.grantID)
	if err != nil {
		t.Fatal(err)
	}
	hs := &epochHookStore{PgxStore: NewPgxStore(f.pool), beforeClaim: func(jti string) {
		if _, err := f.pool.Exec(ctx, `UPDATE run_github_token_seals SET expires_at = now() - interval '1 second' WHERE run_id = $1 AND jti = $2`, f.runID, jti); err != nil {
			t.Error(err)
		}
	}}
	b := New(hs, nil, poolAudit{f.pool}, nil, f.gh).WithTokenSeal(f.seal)
	got, err := b.RevokeEpoch(ctx, f.runID, time.Now().UnixMicro())
	if err != nil || got.Credentials != 1 || got.GitHubQueued != 0 {
		t.Fatalf("RevokeEpoch = %+v, %v; want 1 credential, none queued", got, err)
	}
	rows := auditRows(t, f.pool, f.runID, "credential.revoke")
	if len(rows) != 1 || rows[0]["target_revoke"] != sealExpired {
		t.Fatalf("credential.revoke rows = %v; want one with target_revoke expired", rows)
	}
	if row := f.pauseRevokedRows(t)[live.JTI]; row[1] != sealExpired || row[2] != true {
		t.Fatalf("revoked row = %v; want expired, audited", row)
	}
	if r := f.row(t, live.JTI); r.outcome != sealExpired || r.due {
		t.Fatalf("seal row = %+v; want ended expired, never queued", r)
	}
}

// A token queued by a pass whose mark then failed, and handed back by the worker before the retry, is still counted
// queued on the retry, with the one audit row its first pass wrote: same id, same payload.
func TestPG_RevokeEpoch_RetryAfterWorkerKeepsQueued(t *testing.T) {
	f := newSealFixture(t, true)
	ctx := approvaltest.RaiseCtx(store.WithAuditReplay(t.Context()), t, f.pool, f.runID)
	live, err := f.b.MintForGrant(ctx, callerFor(f.runID), f.grantID)
	if err != nil {
		t.Fatal(err)
	}
	hs := &epochHookStore{PgxStore: NewPgxStore(f.pool), failMark: map[string]bool{live.JTI: true}}
	b := New(hs, nil, poolAudit{f.pool}, nil, f.gh).WithTokenSeal(f.seal)
	gen := time.Now().UnixMicro()
	if _, err := b.RevokeEpoch(ctx, f.runID, gen); err == nil || !strings.Contains(err.Error(), "planted mark failure") {
		t.Fatalf("first pass = %v; want the planted mark failure", err)
	}
	first := auditEvents(t, f.pool, f.runID, "credential.revoke")
	if len(first) != 1 || first[0].data["target_revoke"] != targetRevokeQueued {
		t.Fatalf("after the first pass: %v; want one credential.revoke row, queued", first)
	}
	ok := newGHServer(t, func(string, int) int { return http.StatusNoContent })
	f.workerBroker(t, ok).githubRevokePass(t.Context())
	if r := f.row(t, live.JTI); r.outcome != sealHandedBack {
		t.Fatalf("seal row after the worker = %+v; want handed_back", r)
	}
	got, err := b.RevokeEpoch(ctx, f.runID, gen)
	if err != nil || got.Credentials != 1 || got.GitHubQueued != 1 {
		t.Fatalf("retry = %+v, %v; want 1 credential, 1 queued", got, err)
	}
	again := auditEvents(t, f.pool, f.runID, "credential.revoke")
	if len(again) != 1 || again[0].id != first[0].id || again[0].raw != first[0].raw {
		t.Fatalf("after the retry: %v; want the first pass's one row unchanged (%v)", again, first)
	}
	if row := f.pauseRevokedRows(t)[live.JTI]; row[1] != targetRevokeQueued || row[2] != true {
		t.Fatalf("revoked row = %v; want queued, audited", row)
	}
	var n int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM run_pause_revoked_jtis WHERE run_id = $1 AND pause_gen = $2 AND audited AND target_revoke = 'queued'`,
		f.runID, gen).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the generation's queued count = %d, %v; want 1", n, err)
	}
}

type auditEvent struct {
	id   uuid.UUID
	raw  string
	data map[string]any
}

// auditEvents answers run's rows of action with their id and raw data, in order.
func auditEvents(t *testing.T, pool *pgxpool.Pool, runID uuid.UUID, action string) []auditEvent {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT id, data::text FROM audit_events WHERE run_id = $1 AND action = $2 ORDER BY seq`, runID, action)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditEvent
	for rows.Next() {
		var e auditEvent
		if err := rows.Scan(&e.id, &e.raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(e.raw), &e.data); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// epochMintLab is one throwaway database with a run, a secret store holding one stored value, and a broker minting on
// both.
type epochMintLab struct {
	pool   *pgxpool.Pool
	runID  uuid.UUID
	secret string
	b      *Broker
}

func newEpochMintLab(t *testing.T) *epochMintLab {
	t.Helper()
	pool := subjectkeytest.ThrowawayDB(t)
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := secretstorepg.New(pool, id)
	if err != nil {
		t.Fatal(err)
	}
	l := &epochMintLab{pool: pool, runID: uuid.New(), secret: "epoch-stored-" + uuid.NewString()}
	if err := secrets.Put(t.Context(), l.secret, []byte("synthetic-stored-value")); err != nil {
		t.Fatal(err)
	}
	seedRun(t.Context(), t, pool, l.runID)
	l.b = New(NewPgxStore(pool), secrets, &fakeAudit{}, nil, &FakeGitHubMinter{Token: "ghs_epoch_" + strings.ReplaceAll(uuid.NewString(), "-", "")})
	return l
}

// grant seeds a grant of kind with scope, and an APPROVED approval of it when approval is set, decided for the run
// when lease is set.
func (l *epochMintLab) grant(t *testing.T, kind types.GrantKind, scope any, approval, lease bool) uuid.UUID {
	t.Helper()
	raw, _ := json.Marshal(scope)
	id := pgSeedGrant(t.Context(), t, l.pool, l.runID, types.GrantSpec{Kind: kind, Scope: raw, RequiresApproval: approval, TTLSeconds: 600})
	if approval {
		ap := pgSeedApproval(t.Context(), t, l.pool, l.runID, id, raw)
		if lease {
			if _, err := l.pool.Exec(t.Context(), `UPDATE approvals SET decision_scope = $2 WHERE id = $1`, ap, string(types.ScopeRun)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return id
}

// Every kind the broker mints, auto-mintable or approval-gated, writes the credential.mint row a stopped pause's
// listing reads, with its kind; that pause revokes each once, and the listing is then empty.
func TestPG_EpochSet_CoversEveryMintPath(t *testing.T) {
	l := newEpochMintLab(t)
	ctx := approvaltest.RaiseCtx(store.WithAuditReplay(t.Context()), t, l.pool, l.runID)
	gh := map[string]any{"repos": []string{"acme/widgets"}, "permissions": map[string]string{"contents": "read"}}
	grants := map[string]uuid.UUID{
		"github_token":          l.grant(t, types.GrantGitHubToken, gh, false, false),
		"github_token approved": l.grant(t, types.GrantGitHubToken, gh, true, false),
		"api_key": l.grant(t, types.GrantAPIKey, apiKeyScope{Host: "api.example.com", Header: "Authorization", Format: "Bearer %s",
			SecretName: l.secret}, false, false),
		"git_pat approved": l.grant(t, types.GrantGitPAT, map[string]string{"host": "git.example.test", "secret_name": l.secret}, true, false),
		"ssh_key approved": l.grant(t, types.GrantSSHKey, map[string]string{"host": "git.example.test", "key_secret_ref": l.secret,
			"known_hosts_secret_ref": l.secret}, true, false),
	}
	want := map[string]string{} // jti -> kind
	for name, id := range grants {
		got, err := l.b.MintForGrant(ctx, callerFor(l.runID), id)
		if err != nil || got.JTI == "" {
			t.Fatalf("mint %s = %+v, %v", name, got, err)
		}
		want[got.JTI] = strings.Fields(name)[0]
	}
	es := NewPgxStore(l.pool)
	listed, err := es.UnrevokedMints(ctx, l.runID)
	if err != nil || len(listed) != len(want) {
		t.Fatalf("UnrevokedMints = %+v, %v; want the %d mints", listed, err, len(want))
	}
	for _, mc := range listed {
		if want[mc.JTI] != mc.Kind {
			t.Fatalf("listed %s as %q; want %q", mc.JTI, mc.Kind, want[mc.JTI])
		}
	}
	got, err := l.b.RevokeEpoch(ctx, l.runID, time.Now().UnixMicro())
	if err != nil || got.Credentials != len(want) {
		t.Fatalf("RevokeEpoch = %+v, %v; want %d credentials", got, err, len(want))
	}
	if left, err := es.UnrevokedMints(ctx, l.runID); err != nil || len(left) != 0 {
		t.Fatalf("UnrevokedMints after the pause = %+v, %v; want none", left, err)
	}
}

// A run-scoped git_pat lease from before a stopped pause does not authorize the next mint: ending the pause's leases
// leaves the mint asking a person again, with a fresh PENDING approval.
func TestPG_EndRunCredentialLeases_ReapprovalAskedAtNextMint(t *testing.T) {
	l := newEpochMintLab(t)
	ctx := approvaltest.RaiseCtx(t.Context(), t, l.pool, l.runID)
	id := l.grant(t, types.GrantGitPAT, map[string]string{"host": "git.example.test", "secret_name": l.secret}, true, true)
	if _, err := l.b.MintForGrant(ctx, callerFor(l.runID), id); err != nil {
		t.Fatalf("mint on the lease = %v", err)
	}
	const gen = int64(7)
	pg := store.NewPG(l.pool)
	if _, err := pg.CutRunTokenLineage(ctx, l.runID, gen); err != nil {
		t.Fatal(err)
	}
	if ended, err := pg.EndRunCredentialLeases(ctx, l.runID, gen); err != nil || len(ended) != 1 {
		t.Fatalf("EndRunCredentialLeases = %v, %v; want the lease", ended, err)
	}
	_, err := l.b.MintForGrant(ctx, callerFor(l.runID), id)
	var pending ErrApprovalPending
	if !errors.As(err, &pending) {
		t.Fatalf("mint after the pause = %v; want a fresh approval pending", err)
	}
	var state string
	if err := l.pool.QueryRow(ctx, `SELECT state FROM approvals WHERE id = $1`, pending.ApprovalID).Scan(&state); err != nil || state != "PENDING" {
		t.Fatalf("approval %s = %q, %v; want PENDING", pending.ApprovalID, state, err)
	}
}
