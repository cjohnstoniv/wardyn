// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Governance four-eyes for role mappings (gov4-b2) against a real Postgres and a real
// oidc.Authenticator reading the real tables. A role mapping is written on the operatorOnly tier, so
// only a super admin approves one, and the lockout guard is judged against the approver.
//
// Guarded by WARDYN_TEST_PG (throwawayPGPool): skipped cleanly when unset, must PASS when set.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// roleMapEnv is a deployment with SSO whose derivation reads the real role_mappings table.
type roleMapEnv struct {
	*govEnv
	// proposer and approver are super admins; losing holds admin only through the console row
	// "ops-admins"; sec is a security admin.
	proposer, approver, losing, sec *http.Cookie
}

func newRoleMapEnv(t *testing.T, switchOn bool, chart map[string]string) *roleMapEnv {
	t.Helper()
	if switchOn {
		t.Setenv(envGovernanceSecondHuman, "true")
	}
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	auth := newAccessAuth(t, chart, "", nil, nil, func(c *oidc.Config) {
		c.RoleMappings, c.UserTypes = pgOIDCRoleMappings{pg}, pg
	})
	e := newGovEnvOn(t, pool, func(c *Config) { c.OIDC = auth })
	return &roleMapEnv{
		govEnv:   e,
		proposer: accessSession(t, "sub-proposer", "proposer@corp.example", oidc.RoleAdmin, []string{"chart-admins"}),
		approver: accessSession(t, "sub-approver", "approver@corp.example", oidc.RoleAdmin, []string{"chart-admins"}),
		losing:   accessSession(t, "sub-losing", "losing@corp.example", oidc.RoleAdmin, []string{"ops-admins"}),
		sec:      accessSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin, []string{"chart-admins"}),
	}
}

var govRoleMapChart = map[string]string{"chart-admins": oidc.RoleAdmin}

func (e *roleMapEnv) mappings() []types.RoleMapping {
	e.t.Helper()
	rows, err := e.pg.ListRoleMappings(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

func (e *roleMapEnv) seedMapping(value, role string) types.RoleMapping {
	e.t.Helper()
	m, err := e.pg.UpsertRoleMapping(context.Background(), types.RoleMapping{Value: value, Role: role, CreatedBy: "seed"})
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

func (e *roleMapEnv) changeIDs(c *http.Cookie, path string) []uuid.UUID {
	e.t.Helper()
	w := e.call(c, http.MethodGet, path, "")
	var out []types.GovernanceChange
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
		e.t.Fatalf("list = %d %s (%v)", w.Code, w.Body, err)
	}
	var ids []uuid.UUID
	for _, ch := range out {
		ids = append(ids, ch.ID)
	}
	return ids
}

// TestPG_GovernanceChanges_RoleMappingNeedsASuperAdmin: an upsert and a delete are held, a security
// admin neither sees them nor can approve them (admin_surface), and a distinct super admin applies
// them with the approver as the target row's actor.
func TestPG_GovernanceChanges_RoleMappingNeedsASuperAdmin(t *testing.T) {
	e := newRoleMapEnv(t, true, govRoleMapChart)

	up := e.pending(e.call(e.proposer, http.MethodPost, "/api/v1/access/mappings", `{"value":"Eng","role":"user"}`))
	if up.TargetKind != govKindRoleMapping || up.TargetKey != "eng" || len(e.mappings()) != 0 {
		t.Fatalf("held upsert = %+v, rows %v", up, e.mappings())
	}

	// Visibility: the queue a security admin reads has no role-mapping change, and one read is a 404.
	if ids := e.changeIDs(e.sec, "/api/v1/governance/changes"); len(ids) != 0 {
		t.Errorf("a security admin's change list holds %v, want no role-mapping change", ids)
	}
	if ids := e.changeIDs(e.approver, "/api/v1/governance/changes"); len(ids) != 1 || ids[0] != up.ID {
		t.Errorf("a super admin's change list = %v, want %s", ids, up.ID)
	}
	if w := e.call(e.sec, http.MethodGet, "/api/v1/governance/changes/"+up.ID.String(), ""); w.Code != http.StatusNotFound {
		t.Errorf("a security admin reading a role-mapping change = %d, want 404", w.Code)
	}

	// Approval tier: a security admin is refused admin_surface and the change stays pending.
	w := e.call(e.sec, http.MethodPost, approvePath(up.ID), "")
	if w.Code != http.StatusForbidden || wireReason(t, w) != "admin_surface" {
		t.Fatalf("a security admin approving = %d %s, want 403 admin_surface", w.Code, w.Body)
	}
	if e.changeState(up.ID) != types.GovernanceChangePending || len(e.mappings()) != 0 {
		t.Fatal("a refused security-admin approval changed the change or the table")
	}
	denied := 0
	for _, ev := range e.audits("authz.denied") {
		if d := auditData(t, ev); d["reason"] == "admin_surface" && ev.Target == "governance.change" {
			denied++
		}
	}
	if denied != 1 {
		t.Errorf("%d authz.denied rows for admin_surface at governance.change, want 1", denied)
	}
	// The proposer cannot approve their own, even as a super admin.
	if w := e.call(e.proposer, http.MethodPost, approvePath(up.ID), ""); w.Code != http.StatusForbidden || wireReason(t, w) != "second_human_required" {
		t.Errorf("self-approval = %d %s, want 403 second_human_required", w.Code, w.Body)
	}

	if w := e.call(e.approver, http.MethodPost, approvePath(up.ID), ""); w.Code != http.StatusOK {
		t.Fatalf("a distinct super admin approving = %d %s, want 200", w.Code, w.Body)
	}
	rows := e.mappings()
	if len(rows) != 1 || rows[0].Value != "eng" || rows[0].Role != oidc.RoleUser || rows[0].CreatedBy != "sub-proposer" {
		t.Fatalf("the approved mapping = %+v, want eng/user created by the proposer", rows)
	}
	audit := e.audits("access.role_mapping.write")
	if len(audit) != 1 || audit[0].Actor != "sub-approver" {
		t.Fatalf("access.role_mapping.write rows = %+v, want one by the approver", audit)
	}
	d := auditData(t, audit[0])
	if d["proposed_by"] != "sub-proposer" || d["change_id"] == nil || d["tokens_revoked"] == nil || d["stale_token_snapshots"] == nil {
		t.Errorf("role-mapping audit data = %v, want change_id, proposed_by and the revocation counts", d)
	}

	del := e.pending(e.call(e.proposer, http.MethodDelete, "/api/v1/access/mappings/"+rows[0].ID.String(), ""))
	if del.Op != "delete" || del.TargetKey != "eng" || len(e.mappings()) != 1 {
		t.Fatalf("held delete = %+v, rows %v", del, e.mappings())
	}
	if w := e.call(e.sec, http.MethodPost, approvePath(del.ID), ""); w.Code != http.StatusForbidden || wireReason(t, w) != "admin_surface" {
		t.Errorf("a security admin approving a delete = %d %s, want 403 admin_surface", w.Code, w.Body)
	}
	if w := e.call(e.approver, http.MethodPost, approvePath(del.ID), ""); w.Code != http.StatusOK || len(e.mappings()) != 0 {
		t.Fatalf("the approved delete = %d %s, rows %v", w.Code, w.Body, e.mappings())
	}
	if rows := e.audits("access.role_mapping.delete"); len(rows) != 1 || rows[0].Actor != "sub-approver" {
		t.Errorf("access.role_mapping.delete rows = %+v, want one by the approver", rows)
	}
	// A delete of an unknown id is the direct 404, not held.
	if w := e.call(e.proposer, http.MethodDelete, "/api/v1/access/mappings/"+uuid.NewString(), ""); w.Code != http.StatusNotFound {
		t.Errorf("deleting an unknown mapping = %d, want the direct 404", w.Code)
	}
}

// TestPG_GovernanceChanges_RoleMappingLockoutIsTheApproversNotTheProposers: the lockout guard is run
// when the write is APPLIED, against the claim snapshot of the human applying it. A proposer who would
// lose admin does not block the proposal or the approval; an approver who would lose admin is refused
// and the change stays pending.
func TestPG_GovernanceChanges_RoleMappingLockoutIsTheApproversNotTheProposers(t *testing.T) {
	e := newRoleMapEnv(t, true, govRoleMapChart)
	ops := e.seedMapping("ops-admins", oidc.RoleAdmin)

	// "losing" holds admin only through the ops-admins row; deleting it would lock them out. A direct
	// delete by them is refused by the guard; as a proposal it is held, because the proposer's own facts
	// are not consulted.
	ch := e.pending(e.call(e.losing, http.MethodDelete, "/api/v1/access/mappings/"+ops.ID.String(), ""))

	// An approver whose own snapshot would lose admin is refused, and the change stays pending.
	other := accessSession(t, "sub-losing-too", "losing2@corp.example", oidc.RoleAdmin, []string{"ops-admins"})
	w := e.call(other, http.MethodPost, approvePath(ch.ID), "")
	if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonAccessLockout {
		t.Fatalf("an approver who would lose admin = %d %s, want 400 %s", w.Code, w.Body, reasonAccessLockout)
	}
	if e.changeState(ch.ID) != types.GovernanceChangePending || len(e.mappings()) != 1 {
		t.Fatal("a lockout-refused approval applied or left pending")
	}

	// A distinct approver who keeps admin applies it, though the proposer would have lost theirs.
	if w := e.call(e.approver, http.MethodPost, approvePath(ch.ID), ""); w.Code != http.StatusOK {
		t.Fatalf("an approver who keeps admin = %d %s, want 200", w.Code, w.Body)
	}
	if len(e.mappings()) != 0 {
		t.Fatalf("the approved delete did not apply: %v", e.mappings())
	}
	// The admin token is exempt from the guard, as it is on a direct write.
	again := e.seedMapping("ops-admins", oidc.RoleAdmin)
	held := e.pending(e.call(e.losing, http.MethodDelete, "/api/v1/access/mappings/"+again.ID.String(), ""))
	if w := e.admin(http.MethodPost, approvePath(held.ID), ""); w.Code != http.StatusOK {
		t.Errorf("the admin token approving = %d %s, want 200", w.Code, w.Body)
	}
	if rows := e.audits("governance.change.bypass"); len(rows) != 1 {
		t.Errorf("%d bypass rows for the admin-token approval, want 1", len(rows))
	}
}

// TestPG_GovernanceChanges_RoleMappingPostureFlipIsReEvaluatedOnApproval: with no chart, the first
// console row flips every unmatched human from admin to refused, which needs an acknowledgement. The
// proposal is refused without it, exactly as a direct write is; a flip that appears between proposal
// and approval is refused when the change is applied.
func TestPG_GovernanceChanges_RoleMappingPostureFlipIsReEvaluatedOnApproval(t *testing.T) {
	e := newRoleMapEnv(t, true, nil)

	w := e.admin(http.MethodPost, "/api/v1/access/mappings", `{"value":"eng","role":"user"}`)
	var flip accessPostureFlipBody
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &flip) != nil || !flip.RequiredAcknowledgement {
		t.Fatalf("an unacknowledged flip = %d %s, want the direct 400 with required_acknowledgement", w.Code, w.Body)
	}
	if e.pendingCount() != 0 {
		t.Fatal("an unacknowledged posture flip was held")
	}

	// With one row already stored, a second adds no flip: held.
	r0 := e.seedMapping("ops-admins", oidc.RoleAdmin)
	approver := accessSession(t, "sub-approver", "approver@corp.example", oidc.RoleAdmin, []string{"ops-admins"})
	proposer := accessSession(t, "sub-proposer", "proposer@corp.example", oidc.RoleAdmin, []string{"ops-admins"})
	ch := e.pending(e.call(proposer, http.MethodPost, "/api/v1/access/mappings", `{"value":"eng","role":"user"}`))
	// The only other row goes (acknowledged, by the admin token): applying the held row now would flip
	// the unmatched outcome, which its proposal never acknowledged.
	if w := e.admin(http.MethodDelete, "/api/v1/access/mappings/"+r0.ID.String()+"?acknowledge_access_change=true", ""); w.Code != http.StatusNoContent {
		t.Fatalf("admin-token delete = %d %s", w.Code, w.Body)
	}
	w = e.call(approver, http.MethodPost, approvePath(ch.ID), "")
	if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &flip) != nil || !flip.RequiredAcknowledgement {
		t.Fatalf("approving into a flip = %d %s, want the 400 with required_acknowledgement", w.Code, w.Body)
	}
	// The approve route takes no acknowledgement, so the refusal names the remedy that works.
	if !strings.Contains(flip.Error, "propose it again with acknowledge_access_change=true") {
		t.Fatalf("approving into a flip says %q, want it to say the change must be proposed again", flip.Error)
	}
	if e.changeState(ch.ID) != types.GovernanceChangePending || len(e.mappings()) != 0 {
		t.Fatal("a refused approval applied or left pending")
	}

	// An ACKNOWLEDGED change is applied on what its proposer acknowledged, not on whatever it does by
	// the time it is approved. With an operator allowlist and no chart, an empty table lets every
	// unmatched person in as a user, and the allowlisted approver stays an admin throughout. The
	// delete of "dev" moves nothing for unmatched people when it is proposed; once the other row goes,
	// applying it would let them all in. The acknowledged effect becomes stale, and it is not applied.
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	auth := newAccessAuth(t, nil, "", []string{"approver@corp.example"}, nil, func(c *oidc.Config) {
		c.RoleMappings, c.UserTypes = pgOIDCRoleMappings{pg}, pg
	})
	l := &roleMapEnv{govEnv: newGovEnvOn(t, pool, func(c *Config) { c.OIDC = auth })}
	approver = accessSession(t, "sub-approver", "approver@corp.example", oidc.RoleAdmin, nil)
	r0 = l.seedMapping("ops-admins", oidc.RoleAdmin)
	dev := l.seedMapping("dev", oidc.RoleUser)
	del := l.pending(l.call(proposer, http.MethodDelete, "/api/v1/access/mappings/"+dev.ID.String()+"?acknowledge_access_change=true", ""))
	if w := l.admin(http.MethodDelete, "/api/v1/access/mappings/"+r0.ID.String()+"?acknowledge_access_change=true", ""); w.Code != http.StatusNoContent {
		t.Fatalf("admin-token delete = %d %s", w.Code, w.Body)
	}
	if w := l.call(approver, http.MethodPost, approvePath(del.ID), ""); w.Code != http.StatusConflict || wireReason(t, w) != "governance_change_stale" {
		t.Fatalf("approving an acknowledged delete whose effect changed = %d %s, want 409 governance_change_stale", w.Code, w.Body)
	}
	if l.changeState(del.ID) != types.GovernanceChangeStale || len(l.mappings()) != 1 {
		t.Fatal("a stale acknowledged delete applied or did not go stale")
	}

	// The same acknowledgement still applies while the effect it named is unchanged.
	l.seedMapping("ops-admins", oidc.RoleAdmin)
	up := l.pending(l.call(proposer, http.MethodPost, "/api/v1/access/mappings", `{"value":"qa","role":"user","acknowledge_access_change":true}`))
	if w := l.call(approver, http.MethodPost, approvePath(up.ID), ""); w.Code != http.StatusOK {
		t.Fatalf("approving an acknowledged upsert whose effect is unchanged = %d %s, want 200", w.Code, w.Body)
	}
	if !slices.ContainsFunc(l.mappings(), func(m types.RoleMapping) bool { return m.Value == "qa" }) {
		t.Fatal("the acknowledged upsert did not apply")
	}
}

// TestPG_GovernanceChanges_RoleMappingSwitchOffIsUnchanged: with the switch unset the role-mapping
// routes answer as 0.8.5 did, the posture-flip acknowledgement refusal included.
func TestPG_GovernanceChanges_RoleMappingSwitchOffIsUnchanged(t *testing.T) {
	e := newRoleMapEnv(t, false, nil)
	check := func(name string, w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "pending_change") {
			t.Errorf("%s: %d %s (Location %q), want %d with no pending_change", name, w.Code, w.Body, w.Header().Get("Location"), want)
		}
	}
	w := e.call(e.proposer, http.MethodPost, "/api/v1/access/mappings", `{"value":"eng","role":"user"}`)
	var flip accessPostureFlipBody
	if json.Unmarshal(w.Body.Bytes(), &flip) != nil || !flip.RequiredAcknowledgement {
		t.Errorf("the unacknowledged flip body = %s, want required_acknowledgement", w.Body)
	}
	check("posture flip refusal", w, http.StatusBadRequest)
	// The admin token is exempt from the lockout guard, so the table is writable through it.
	created := e.admin(http.MethodPost, "/api/v1/access/mappings", `{"value":"eng","role":"user","acknowledge_access_change":true}`)
	check("upsert", created, http.StatusCreated)
	check("re-add", e.admin(http.MethodPost, "/api/v1/access/mappings", `{"value":"ENG","role":"admin"}`), http.StatusOK)
	var saved types.RoleMapping
	if err := json.Unmarshal(created.Body.Bytes(), &saved); err != nil {
		t.Fatal(err)
	}
	check("delete", e.admin(http.MethodDelete, "/api/v1/access/mappings/"+saved.ID.String()+"?acknowledge_access_change=true", ""), http.StatusNoContent)
	if e.pendingCount() != 0 {
		t.Errorf("%d pending changes with the switch off", e.pendingCount())
	}
	for _, ev := range e.h.audit.snapshot() {
		if strings.HasPrefix(ev.Action, "governance.change.") {
			t.Errorf("a switch-off write recorded %s", ev.Action)
		}
	}
}

// TestPG_GovernanceChanges_RoleMappingConcurrentDeletesNeverEmptyTheMap: two held deletes of the last
// two console rows, approved at once, are judged one after the other. Each alone leaves the other row
// and moves nothing; whichever is applied second would empty the map, so it is judged against the map
// the first left and refused for the flip its proposal never acknowledged. The second apply starts while
// the first's decision transaction is still open, which is the interleaving two approvals can reach.
func TestPG_GovernanceChanges_RoleMappingConcurrentDeletesNeverEmptyTheMap(t *testing.T) {
	t.Setenv(envGovernanceSecondHuman, "true")
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	auth := newAccessAuth(t, nil, "", []string{"approver@corp.example", "proposer@corp.example"}, nil, func(c *oidc.Config) {
		c.RoleMappings, c.UserTypes = pgOIDCRoleMappings{pg}, pg
	})
	e := &roleMapEnv{govEnv: newGovEnvOn(t, pool, func(c *Config) { c.OIDC = auth })}
	proposer := accessSession(t, "sub-proposer", "proposer@corp.example", oidc.RoleAdmin, nil)
	ctx := context.Background()
	e.seedMapping("dev-a", oidc.RoleUser)
	e.seedMapping("dev-b", oidc.RoleUser)
	var changes []types.GovernanceChange
	for _, m := range e.mappings() {
		ch := e.pending(e.call(proposer, http.MethodDelete, "/api/v1/access/mappings/"+m.ID.String(), ""))
		full, err := pg.GetGovernanceChange(ctx, ch.ID)
		if err != nil {
			t.Fatal(err)
		}
		changes = append(changes, full)
	}
	r := httptest.NewRequest(http.MethodPost, approvePath(changes[0].ID), nil).
		WithContext(withHumanIdentity(ctx, "sub-approver", "approver@corp.example", oidc.RoleAdmin, "", nil, false))

	// Each decision transaction on a pool of its own (WARDYN_TEST_POOL_GUARD).
	begin := func() pgx.Tx {
		t.Helper()
		p, err := pgxpool.New(ctx, pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		return tx
	}
	first, second := begin(), begin()
	if _, err := applyRoleMappingChange(e.srv, r, first, changes[0]); err != nil {
		t.Fatalf("first delete: %v, want applied", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := applyRoleMappingChange(e.srv, r, second, changes[1])
		done <- err
	}()
	// The second apply either finishes against the map the first has not committed yet, or waits on
	// the first; only then does the first commit.
	var secondErr error
	finished := false
	for deadline := time.Now().Add(30 * time.Second); !finished; time.Sleep(10 * time.Millisecond) {
		select {
		case secondErr = <-done:
			finished = true
			continue
		default:
		}
		var waiting int
		if err := first.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second apply neither finished nor waited")
		}
	}
	if err := first.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !finished {
		secondErr = <-done
	}
	if secondErr == nil {
		if err := second.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var gate *govRefusal
	if !errors.As(secondErr, &gate) || gate.why != "role mapping gate" {
		t.Fatalf("second delete: %v, want the role mapping gate's refusal, not another failure", secondErr)
	}
	if left := e.mappings(); len(left) != 1 {
		t.Fatalf("%d rows left after the refused delete; want one", len(left))
	}
}

// apiTokensDownPG is the store whose API tokens cannot be listed, the way an outage would leave it
// after a held role-mapping change has committed.
type apiTokensDownPG struct{ PG store.PG }

func (apiTokensDownPG) ListAPITokens(context.Context) ([]types.APIToken, error) {
	return nil, errors.New("store unavailable")
}

// TestPG_GovernanceChanges_ApprovedRoleMappingDeleteSaysWhenTheTokensWereNotReached: approving a held
// delete that takes a role away, when the demoted tokens cannot be revoked, answers the change with
// tokens_revocation_failed and the remedy, as the direct delete does; one that reaches them answers
// the change alone.
func TestPG_GovernanceChanges_ApprovedRoleMappingDeleteSaysWhenTheTokensWereNotReached(t *testing.T) {
	e := newRoleMapEnv(t, true, govRoleMapChart)
	type answer struct {
		ID     uuid.UUID `json:"id"`
		Failed *bool     `json:"tokens_revocation_failed"`
		Detail string    `json:"detail"`
	}
	approve := func(srv *Server) answer {
		t.Helper()
		ops := e.seedMapping("ops-admins", oidc.RoleAdmin)
		ch := e.pending(e.call(e.proposer, http.MethodDelete, "/api/v1/access/mappings/"+ops.ID.String(), ""))
		w := doSSO(t, srv, http.MethodPost, approvePath(ch.ID), e.approver, "")
		var got answer
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.ID != ch.ID || len(e.mappings()) != 0 {
			t.Fatalf("approving the held delete = %d %s, rows %v", w.Code, w.Body, e.mappings())
		}
		return got
	}
	if got := approve(e.otherServer(func(c *Config) { c.Store = overPG(apiTokensDownPG{e.pg}) })); got.Failed == nil || !*got.Failed || got.Detail != roleTokensNotReached {
		t.Errorf("approval with the tokens unreachable = %+v, want tokens_revocation_failed and the remedy", got)
	}
	if got := approve(e.srv); got.Failed != nil || got.Detail != "" {
		t.Errorf("approval that reached the tokens = %+v, want the change alone", got)
	}
}

// TestPG_RoleMappingDirectDeleteRefusesAMapThatChangedAfterItsGuard: a direct delete reads the map again on its
// write transaction, under the map's lock, so a write that landed after its lockout guard ran refuses it (409
// governance_change_stale) and nothing is deleted. Two admins each removing the other's only admin row at once
// can then never both succeed.
func TestPG_RoleMappingDirectDeleteRefusesAMapThatChangedAfterItsGuard(t *testing.T) {
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	auth := newAccessAuth(t, nil, "", nil, nil, func(c *oidc.Config) {
		c.RoleMappings, c.UserTypes = pgOIDCRoleMappings{pg}, pg
	})
	var hook func()
	e := &roleMapEnv{govEnv: newGovEnvOn(t, pool, func(c *Config) {
		c.OIDC = auth
		c.Store = overPG(beforeWriteGovernanceStore{PG: pg, hook: &hook})
	})}
	losing := accessSession(t, "sub-losing", "losing@corp.example", oidc.RoleAdmin, []string{"ops-admins"})
	ops := e.seedMapping("ops-admins", oidc.RoleAdmin)
	dev := e.seedMapping("dev-admins", oidc.RoleAdmin)
	// The other admin's delete of ops-admins lands after this request's guard judged both rows.
	hook = func() {
		if err := pg.DeleteRoleMapping(context.Background(), ops.ID); err != nil {
			t.Error(err)
		}
	}
	w := e.call(losing, http.MethodDelete, "/api/v1/access/mappings/"+dev.ID.String(), "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonGovernanceChangeStale) {
		t.Errorf("a delete judged on a map that changed = %d %s, want 409 %s", w.Code, w.Body, reasonGovernanceChangeStale)
	}
	if rows := e.mappings(); len(rows) != 1 || rows[0].ID != dev.ID {
		t.Errorf("rows after the refused delete = %+v, want dev-admins alone", rows)
	}

	// A role change landing after the guard refuses the write the same way.
	e.seedMapping("ops-admins", oidc.RoleAdmin)
	hook = func() {
		if _, err := pg.UpsertRoleMapping(context.Background(), types.RoleMapping{Value: "ops-admins", Role: oidc.RoleUser, CreatedBy: "seed"}); err != nil {
			t.Error(err)
		}
	}
	w = e.call(losing, http.MethodDelete, "/api/v1/access/mappings/"+dev.ID.String(), "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonGovernanceChangeStale) {
		t.Errorf("a delete judged on a map whose role changed = %d %s, want 409 %s", w.Code, w.Body, reasonGovernanceChangeStale)
	}
	if rows := e.mappings(); len(rows) != 2 || !slices.ContainsFunc(rows, func(m types.RoleMapping) bool { return m.ID == dev.ID }) {
		t.Errorf("rows after the refused delete = %+v, want dev-admins still there", rows)
	}
}
