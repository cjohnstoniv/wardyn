// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	secretspg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestMove_DestinationPolicyFreshMintsOnly_PG: after a stopped pause's revoke and a revive's fresh token, the source's
// token is refused at the mint and injection doors (run_token_prior_epoch), the fresh token mints at both (the
// injection door then answers that a GitHub grant is not an api_key one, which only its handler says after the mint),
// neither credential is in the pause's revoked set, the generation's receipt is complete, and the hand-back worker hands the source's sealed GitHub token back
// while the fresh one is never queued.
// The server's identity records the pause's single-token revoke without applying it, so the doors' answer is the
// door gate's own: a provider that applies it refuses the source's token at Verify first, with invalid_run_token.
func TestMove_DestinationPolicyFreshMintsOnly_PG(t *testing.T) {
	pool := throwawayPGPool(t)
	st := store.NewPG(pool)
	ctx := t.Context()
	ageID, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	sec, err := secretspg.New(pool, ageID)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	idp := &recIdentity{Provider: h.idp}
	brk := broker.New(broker.NewPgxStore(pool), nil, store.Recorder{Pool: pool}, nil,
		&broker.FakeGitHubMinter{Token: "ghs_move_" + strings.ReplaceAll(uuid.NewString(), "-", "")}).
		WithTokenSeal(broker.NewTokenSeal(pool, sec.SubjectKeys()))
	cfg := baseTestConfig(h, st)
	cfg.Identity, cfg.Broker, cfg.Runner, cfg.Audit, cfg.Secrets = idp, brk, &fakeRunner{}, &syncAudit{}, sec
	srv := testServer(t, cfg)

	id := uuid.New()
	if _, err := st.CreateRun(ctx, types.AgentRun{
		ID: id, CreatedAt: time.Now(), UpdatedAt: time.Now(), CreatedBy: "op@example.com", Agent: "claude-code",
		Task: "fresh mints only", ConfinementClass: types.CC2, State: types.RunRunning, RunnerTarget: "docker",
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), SandboxRef: "wardyn-agent-fresh-mints",
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO run_mask_manifest (run_id, owner) VALUES ($1, $2)`, id, "op@example.com"); err != nil {
		t.Fatal(err)
	}
	scope, _ := json.Marshal(map[string]any{"repos": []string{"acme/widgets"}, "permissions": map[string]string{"contents": "read"}})
	spec, _ := json.Marshal(types.GrantSpec{Kind: types.GrantGitHubToken, Scope: scope, TTLSeconds: 600})
	grant := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO credential_grants (id, run_id, spec) VALUES ($1, $2, $3)`, grant, id, spec); err != nil {
		t.Fatal(err)
	}
	token := func() identity.RunIdentity {
		ri, err := h.idp.MintRunIdentity(ctx, id, "alice@example.com", "", internalAudience, false)
		if err != nil {
			t.Fatal(err)
		}
		return ri
	}
	mintDoor := func(tok string) (int, string) {
		w := do(t, srv, http.MethodPost, "/api/v1/internal/credentials/mint", tok, `{"grant_id":"`+grant.String()+`"}`)
		return w.Code, w.Body.String()
	}
	injectionDoor := func(tok string) (int, string) {
		w := do(t, srv, http.MethodGet, "/api/v1/internal/injection/"+grant.String(), tok, "")
		return w.Code, w.Body.String()
	}
	mintJTIs := func() []string {
		rows, err := pool.Query(ctx, `SELECT data->>'jti' FROM audit_events WHERE run_id = $1 AND action = 'credential.mint' AND outcome = 'success' ORDER BY seq`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var j string
			if err := rows.Scan(&j); err != nil {
				t.Fatal(err)
			}
			out = append(out, j)
		}
		return out
	}

	source := token()
	if _, _, err := st.RetireRunTokenLineage(ctx, id, source.JTI); err != nil {
		t.Fatal(err)
	}
	if code, body := mintDoor(source.Token); code != http.StatusOK {
		t.Fatalf("the source's mint before the pause = %d %s", code, body)
	}
	srcMint := mintJTIs()[0]

	at := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET paused_at = $2, paused_reason = $3 WHERE id = $1`, id, at, string(types.PauseStopped)); err != nil {
		t.Fatal(err)
	}
	gen := at.UnixMicro()
	func() {
		lctx, unlock, err := srv.lockRunOp(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if rc, err := srv.revokeAtPause(lctx, id, gen); err != nil || rc.Credentials != 1 || rc.GitHubQueued != 1 {
			t.Fatalf("revokeAtPause = %+v, %v; want the source's token revoked and queued", rc, err)
		}
	}()
	if !slices.Equal(idp.jtis, []string{source.JTI}) {
		t.Fatalf("single-token revokes %v; want the source's own %s", idp.jtis, source.JTI)
	}
	if idp.runWide != 0 {
		t.Fatalf("the pause revoked the whole run %d time(s); want only the source's own token revoked", idp.runWide)
	}

	fresh := token()
	if _, _, err := st.RetireRunTokenLineage(ctx, id, fresh.JTI); err != nil {
		t.Fatal(err)
	}
	for name, door := range map[string]func(string) (int, string){"mint": mintDoor, "injection": injectionDoor} {
		if code, body := door(source.Token); code != http.StatusUnauthorized || !strings.Contains(body, reasonRunTokenPriorEpoch) {
			t.Fatalf("the source's %s after the pause = %d %s; want 401 %s", name, code, body, reasonRunTokenPriorEpoch)
		}
	}
	code, body := mintDoor(fresh.Token)
	var minted mintResponse
	if code != http.StatusOK || json.Unmarshal([]byte(body), &minted) != nil || minted.JTI == "" || minted.Kind != types.GrantGitHubToken {
		t.Fatalf("the fresh token's mint = %d %s; want 200 with a github_token", code, body)
	}
	if code, body := injectionDoor(fresh.Token); code != http.StatusUnprocessableEntity || !strings.Contains(body, reasonInjectionGrantNotAPIKey) {
		t.Fatalf("the fresh token's injection = %d %s; want the handler's 422 %s before any mint", code, body, reasonInjectionGrantNotAPIKey)
	}
	jtis := mintJTIs()
	if len(jtis) != 2 || jtis[0] != srcMint || jtis[1] != minted.JTI {
		t.Fatalf("credential.mint rows = %v; want the source's and the fresh mint door's %s, none from the injection door", jtis, minted.JTI)
	}
	freshMints := jtis[1:]
	for _, j := range freshMints {
		var revoked int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_pause_revoked_jtis WHERE run_id = $1 AND jti = $2`, id, j).Scan(&revoked); err != nil || revoked != 0 {
			t.Fatalf("the fresh mint %s's revoked rows = %d, %v; want none", j, revoked, err)
		}
	}
	if r, complete, err := st.PauseRevokeFor(ctx, id, gen); err != nil || !complete || r.Credentials != 1 || r.GitHubQueued != 1 {
		t.Fatalf("PauseRevokeFor = %+v complete %v, %v; want complete with the source's token", r, complete, err)
	}

	wctx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); brk.RunGitHubTokenRevokes(wctx) }()
	defer func() { stop(); <-done }()
	handedBack := func() bool {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE run_id = $1 AND action = 'github_token.revoke' AND outcome = 'success'
			AND data->>'jti' = $2`, id, srcMint).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	for deadline := time.Now().Add(20 * time.Second); !handedBack(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no github_token.revoke success row for the source's token %s", srcMint)
		}
	}
	for _, j := range freshMints {
		var due bool
		if err := pool.QueryRow(ctx, `SELECT revoke_due_at IS NOT NULL OR ended_at IS NOT NULL FROM run_github_token_seals WHERE run_id = $1 AND jti = $2`,
			id, j).Scan(&due); err != nil || due {
			t.Fatalf("the fresh token %s's seal row was queued or ended (%v, %v)", j, due, err)
		}
	}
}
