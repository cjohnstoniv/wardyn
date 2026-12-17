// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The candidate allowlist routes (PUT and DELETE /governance/units/{id}/egress-candidate) on the unit-admin tree of
// governance_unit_admin_pg_test.go: ua-a with ua-a1 and ua-a2 below it and ua-b beside it, adminA on ua-a, adminB on
// ua-b, alice and bob the security admins.

func egcPath(u types.GovernanceUnit) string {
	return "/api/v1/governance/units/" + u.ID.String() + "/egress-candidate"
}

func egcBody(domains ...string) string {
	b, _ := json.Marshal(map[string]any{"allowed_domains": domains})
	return string(b)
}

// egcRow is one stored governance.egress_candidate.* audit row, as audit_events keeps it.
type egcRow struct {
	ID        uuid.UUID
	ActorType string
	Actor     string
	Target    string
	Raw       string
	RowHash   string
	Data      map[string]any
}

func (e *unitAdminEnv) egcRows(action string) []egcRow {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT id, actor_type, actor, target, data::text, COALESCE(row_hash, '')
		FROM audit_events WHERE action = $1 ORDER BY seq`, action)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []egcRow
	for rows.Next() {
		var r egcRow
		if err := rows.Scan(&r.ID, &r.ActorType, &r.Actor, &r.Target, &r.Raw, &r.RowHash); err != nil {
			e.t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(r.Raw), &r.Data)
		out = append(out, r)
	}
	return out
}

func (e *unitAdminEnv) egcStored(u types.GovernanceUnit) (store.UnitEgressCandidate, bool) {
	e.t.Helper()
	c, err := store.GetUnitEgressCandidateQ(context.Background(), e.pool, u.ID, false)
	if errors.Is(err, store.ErrNotFound) {
		return store.UnitEgressCandidate{}, false
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return c, true
}

// egcSink is the store's sink double: every prepared row it was sent.
type egcSink struct {
	mu   sync.Mutex
	rows []types.AuditEvent
}

func (s *egcSink) Name() string { return "egc-test" }
func (s *egcSink) Emit(_ context.Context, ev types.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows = append(s.rows, ev)
	return nil
}
func (s *egcSink) sent() []types.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.rows)
}

// egcIdentityPrepare is the serving chain's preparation with nothing sealed and nothing masked.
func egcIdentityPrepare(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	return ev, nil
}

// egcEnv is a unit-admin env whose store sends its prepared rows to the returned sink.
func egcEnv(t *testing.T, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error), mutate ...func(*Config)) (*unitAdminEnv, *egcSink) {
	t.Helper()
	sink := &egcSink{}
	all := append([]func(*Config){func(c *Config) {
		pg := store.NewPG(c.Store.(store.PG).Pool)
		pg.SIEM = sink
		c.Store = pg
		c.RunnerAuditPrepare = prepare
	}}, mutate...)
	return newUnitAdminEnv(t, false, all...), sink
}

func TestEgressCandidateSetClearAndScope(t *testing.T) {
	e, sink := egcEnv(t, egcIdentityPrepare)
	list := []string{"*.c.example:8443", "a.example", "b.example"}
	w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("B.example", " a.example ", "*.c.example:8443"))
	if w.Code != http.StatusOK {
		t.Fatalf("set = %d %s", w.Code, w.Body)
	}
	got, ok := e.egcStored(e.a1)
	if !ok || !slices.Equal(got.AllowedDomains, list) || got.Revision != egress.ListRevision(list) {
		t.Fatalf("stored %+v, want the trimmed, lower-cased, sorted list and its revision", got)
	}
	if rows := e.egcRows("governance.egress_candidate.set"); len(rows) != 1 || rows[0].Data["revision"] != got.Revision || rows[0].Data["was_revision"] != nil {
		t.Fatalf("set rows = %+v, want one with the revision and no was_revision", rows)
	}
	// An identical set, in another order, writes nothing and leaves no row.
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("a.example", "*.c.example:8443", "b.example")); w.Code != http.StatusOK {
		t.Fatalf("identical set = %d %s", w.Code, w.Body)
	}
	if n := len(e.egcRows("governance.egress_candidate.set")); n != 1 {
		t.Fatalf("an identical set left %d rows, want still 1", n)
	}
	// A change writes one row naming the revision it replaced.
	if w := e.call(e.bob, http.MethodPut, egcPath(e.a1), egcBody("a.example")); w.Code != http.StatusOK {
		t.Fatalf("change = %d %s", w.Code, w.Body)
	}
	rows := e.egcRows("governance.egress_candidate.set")
	if len(rows) != 2 || rows[1].Data["was_revision"] != got.Revision {
		t.Fatalf("set rows = %+v, want a second naming was_revision %s", rows, got.Revision)
	}
	// An empty list is a candidate that allows nothing. It is spelled out: egcBody() sends null, which is no key.
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), `{"allowed_domains":[]}`); w.Code != http.StatusOK {
		t.Fatalf("[] = %d %s", w.Code, w.Body)
	}
	// What the proxy would refuse, and what is missing, is a 400 of its own reason.
	for name, body := range map[string]string{
		"an entry no request matches":  egcBody("oidc.*.example.com"),
		"a duplicate":                  egcBody("a.example", "A.example"),
		"no key":                       `{}`,
		"a 264-character entry":        egcBody(egcHost(264)),
		"a 308-character entry":        egcBody(egcHost(308)),
		"a 311-character entry":        egcBody(egcHost(311)),
		"a wildcard of 272 characters": egcBody("*." + egcHost(270)),
	} {
		if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), body); w.Code != http.StatusBadRequest || wireReason(t, w) != "egress_candidate_invalid" {
			t.Errorf("%s = %d %s, want 400 egress_candidate_invalid", name, w.Code, w.Body)
		}
	}
	// A unit admin in scope sets it; one of another subtree is refused as the deciders route refuses.
	if w := e.call(e.adminA, http.MethodPut, egcPath(e.a1), egcBody("x.example")); w.Code != http.StatusOK {
		t.Errorf("an admin in scope = %d %s, want 200", w.Code, w.Body)
	}
	if w := e.call(e.adminB, http.MethodPut, egcPath(e.a1), egcBody("y.example")); !scopeRefused(t, w) {
		t.Errorf("an admin of another subtree = %d %s, want 403 unit_scope_denied", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, egcPath(types.GovernanceUnit{ID: uuid.New()}), egcBody("x.example")); w.Code != http.StatusNotFound {
		t.Errorf("an unknown unit = %d %s, want 404", w.Code, w.Body)
	}
	// Clear writes one row; clearing none writes none.
	before := len(e.egcRows("governance.egress_candidate.clear"))
	if w := e.call(e.alice, http.MethodDelete, egcPath(e.a1), ""); w.Code != http.StatusNoContent {
		t.Fatalf("clear = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodDelete, egcPath(e.a1), ""); w.Code != http.StatusNoContent {
		t.Fatalf("clear of none = %d %s", w.Code, w.Body)
	}
	if n := len(e.egcRows("governance.egress_candidate.clear")); n != before+1 {
		t.Errorf("clear rows = %d, want %d", n, before+1)
	}
	if _, ok := e.egcStored(e.a1); ok {
		t.Error("a candidate is stored after the clear")
	}
	if got := len(sink.sent()); got != len(e.egcRows("governance.egress_candidate.set"))+len(e.egcRows("governance.egress_candidate.clear")) {
		t.Errorf("the sink got %d rows, want one for every row written", got)
	}
	// GET /governance serves the candidate on the unit.
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a2), egcBody("z.example")); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	if w := e.call(e.alice, http.MethodGet, "/api/v1/governance", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"egress_candidate"`) {
		t.Errorf("GET /governance = %d, want a unit carrying egress_candidate", w.Code)
	}
}

// TestEgressCandidateReparentUnderLockRefused: an admin's precheck passes, then the unit is moved out of their
// subtree before the write's transaction; the write's own scope check refuses it, nothing changes, no row.
func TestEgressCandidateReparentUnderLockRefused(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			var hook func()
			e, _ := egcEnv(t, egcIdentityPrepare, func(c *Config) {
				c.Store = overPG(beforeWriteGovernanceStore{PG: c.Store.(store.PG), hook: &hook})
			})
			moved := e.child(e.a)
			if w := e.call(e.alice, http.MethodPut, egcPath(moved), egcBody("keep.example")); w.Code != http.StatusOK {
				t.Fatal(w.Body)
			}
			rowsBefore := len(e.egcRows("governance.egress_candidate.set")) + len(e.egcRows("governance.egress_candidate.clear"))
			hook = func() {
				if w := e.admin(http.MethodPut, "/api/v1/governance/units/"+moved.ID.String(), e.restate(moved, map[string]any{"parent_id": e.b.ID})); w.Code != http.StatusOK {
					t.Errorf("re-parent = %d %s", w.Code, w.Body)
				}
			}
			body := egcBody("other.example")
			if method == http.MethodDelete {
				body = ""
			}
			if w := e.call(e.adminA, method, egcPath(moved), body); !scopeRefused(t, w) {
				t.Fatalf("%s after the unit left the subtree = %d %s, want 403 unit_scope_denied", method, w.Code, w.Body)
			}
			if got, ok := e.egcStored(moved); !ok || !slices.Equal(got.AllowedDomains, []string{"keep.example"}) {
				t.Errorf("stored %+v after the refusal, want it unchanged", got)
			}
			if n := len(e.egcRows("governance.egress_candidate.set")) + len(e.egcRows("governance.egress_candidate.clear")); n != rowsBefore {
				t.Errorf("rows %d after the refusal, want %d", n, rowsBefore)
			}
		})
	}
}

// TestEgressCandidateUnitAdminOnOneConnection: a unit admin's set and clear read the scope and prepare the row
// before the transaction, and every read under the graph lock is on the write's own transaction, so on a pool of
// one connection neither waits for a second one. The row still names the unit whose grant let them write.
func TestEgressCandidateUnitAdminOnOneConnection(t *testing.T) {
	e, sink := egcEnv(t, egcIdentityPrepare)
	egcOneConnection(t, e, sink)
	for _, step := range []struct {
		method, body, action string
		want                 int
	}{
		{http.MethodPut, egcBody("one.example"), "governance.egress_candidate.set", http.StatusOK},
		{http.MethodDelete, "", "governance.egress_candidate.clear", http.StatusNoContent},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		w := doSSOCtx(t, e.srv, ctx, step.method, egcPath(e.a1), e.adminA, step.body)
		late := ctx.Err()
		cancel()
		if late != nil || w.Code != step.want {
			t.Fatalf("%s as a unit admin on one connection = %d %s (deadline: %v), want %d before the deadline", step.method, w.Code, w.Body, late, step.want)
		}
		rows := e.egcRows(step.action)
		if len(rows) != 1 || rows[0].Data["unit_scope"] != e.a.ID.String() {
			t.Errorf("%s rows = %+v, want one naming unit_scope %s", step.action, rows, e.a.ID)
		}
	}
	if _, ok := e.egcStored(e.a1); ok {
		t.Error("a candidate is stored after the clear")
	}
}

// egcOneConnection serves e from a pool of one connection, its sink kept.
func egcOneConnection(t *testing.T, e *unitAdminEnv, sink *egcSink) store.PG {
	t.Helper()
	cfg := e.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	solo, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(solo.Close)
	pg := store.NewPG(solo)
	pg.SIEM = sink
	e.srv.cfg.Store = pg
	return pg
}

// egcPoolSubjects is egcSubjects whose subject lookup also reads the store's own directory through the pool.
type egcPoolSubjects struct {
	egcSubjects
	pg store.PG
}

func (s egcPoolSubjects) AuditSubjectFor(ctx context.Context, principal string) (string, bool, error) {
	if _, _, err := s.pg.AuditSubjectFor(ctx, principal); err != nil {
		return "", false, err
	}
	return s.egcSubjects.AuditSubjectFor(ctx, principal)
}

// TestEgressCandidateSealedOnOneConnection: under full sealing the seal of a person's set and clear rows reads
// through the pool; it runs before the transaction takes the graph lock, so both writes finish, sealed, on a
// pool of one connection.
func TestEgressCandidateSealedOnOneConnection(t *testing.T) {
	const person = "priv.person@corp.example"
	priv := ssoSession(t, person, person, oidc.RoleSecurityAdmin)
	e, sink := egcEnv(t, egcIdentityPrepare)
	pg := egcOneConnection(t, e, sink)
	gone, down := false, false
	sealer := &audit.Sealer{Keys: egcKeys{gone: &gone, down: &down}, Subjects: egcPoolSubjects{egcSubjects{gone: &gone}, pg}, SealActor: true,
		Pending: func() []byte { return make([]byte, 32) }}
	e.srv.cfg.RunnerAuditPrepare = egcPrepare(secretmask.NewRegistry(), sealer)
	for _, step := range []struct {
		method, body, action string
		want                 int
	}{
		{http.MethodPut, egcBody("one.example"), "governance.egress_candidate.set", http.StatusOK},
		{http.MethodDelete, "", "governance.egress_candidate.clear", http.StatusNoContent},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		w := doSSOCtx(t, e.srv, ctx, step.method, egcPath(e.a1), priv, step.body)
		late := ctx.Err()
		cancel()
		if late != nil || w.Code != step.want {
			t.Fatalf("%s under full sealing on one connection = %d %s (deadline: %v), want %d before the deadline", step.method, w.Code, w.Body, late, step.want)
		}
		rows := e.egcRows(step.action)
		if len(rows) != 1 || !strings.HasPrefix(rows[0].Actor, "subject:") || strings.Contains(rows[0].Actor+rows[0].Raw, person) {
			t.Errorf("%s rows = %+v, want one with the actor stored as its subject", step.action, rows)
		}
	}
}

// failAfterFnStore runs the real write, then fails before the transaction commits, once.
type failAfterFnStore struct {
	PG   store.PG
	fail *bool
}

func (s failAfterFnStore) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	if !*s.fail {
		return s.PG.WriteGovernance(ctx, fn)
	}
	*s.fail = false
	return s.PG.WriteGovernance(ctx, func(q store.Querier) error {
		if err := fn(q); err != nil {
			return err
		}
		return errors.New("injected failure before commit")
	})
}

// movingState is the second writer of movingStore: before each of the next left writes it stores a new list.
type movingState struct {
	unit    uuid.UUID
	left, n int
	last    string // the revision it stored last
}

// movingStore changes the unit's stored candidate before the real write, as a second writer would between the
// route's read and its locks.
type movingStore struct {
	PG store.PG
	st *movingState
}

func (s movingStore) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	if s.st.left > 0 {
		s.st.left--
		s.st.n++
		list := []string{"moved-" + strings.Repeat("x", s.st.n) + ".example"}
		raw, err := json.Marshal(list)
		if err != nil {
			return err
		}
		s.st.last = egress.ListRevision(list)
		if _, err := s.PG.Pool.Exec(ctx, `
			INSERT INTO governance_unit_egress_candidates (unit_id, allowed_domains, revision, set_by) VALUES ($1, $2, $3, 'other')
			ON CONFLICT (unit_id) DO UPDATE SET allowed_domains = EXCLUDED.allowed_domains, revision = EXCLUDED.revision,
				set_by = EXCLUDED.set_by`, s.st.unit, json.RawMessage(raw), s.st.last); err != nil {
			return err
		}
	}
	return s.PG.WriteGovernance(ctx, fn)
}

// TestEgressCandidateMovedBeforeTheLock: a candidate that changes between a write's prepared row and its locks
// fails that attempt. A write that finds it moved on all three attempts is refused 409 governance_change_stale
// with no row of its own; one that finds it moved once is written once, its row naming the revision it replaced.
func TestEgressCandidateMovedBeforeTheLock(t *testing.T) {
	st := &movingState{}
	e, sink := egcEnv(t, egcIdentityPrepare, func(c *Config) {
		c.Store = overPG(movingStore{PG: c.Store.(store.PG), st: st})
	})
	st.unit = e.a1.ID
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		st.left = egressCandidateAttempts
		body := egcBody("a.example")
		if method == http.MethodDelete {
			body = ""
		}
		w := e.call(e.alice, method, egcPath(e.a1), body)
		if w.Code != http.StatusConflict || wireReason(t, w) != "governance_change_stale" {
			t.Fatalf("%s moved on every attempt = %d %s, want 409 governance_change_stale", method, w.Code, w.Body)
		}
		if got, ok := e.egcStored(e.a1); !ok || got.Revision != st.last || st.left != 0 {
			t.Errorf("%s after the refusal: stored %+v (%v), %d moves left, want the second writer's list %s", method, got, ok, st.left, st.last)
		}
	}
	if len(e.egcRows("governance.egress_candidate.set"))+len(e.egcRows("governance.egress_candidate.clear")) != 0 || len(sink.sent()) != 0 {
		t.Fatal("a refused write left a row or a sink copy")
	}
	st.left = 1
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("b.example")); w.Code != http.StatusOK {
		t.Fatalf("moved once = %d %s, want 200", w.Code, w.Body)
	}
	want := egress.ListRevision([]string{"b.example"})
	rows := e.egcRows("governance.egress_candidate.set")
	if len(rows) != 1 || rows[0].Data["was_revision"] != st.last || rows[0].Data["revision"] != want || len(sink.sent()) != 1 {
		t.Fatalf("set rows = %+v, sent %d, want one replacing %s with %s", rows, len(sink.sent()), st.last, want)
	}
	if got, _ := e.egcStored(e.a1); got.Revision != want {
		t.Errorf("stored %s, want %s", got.Revision, want)
	}
	st.left = 1
	moved := st.n
	if w := e.call(e.alice, http.MethodDelete, egcPath(e.a1), ""); w.Code != http.StatusNoContent {
		t.Fatalf("clear moved once = %d %s, want 204", w.Code, w.Body)
	}
	rows = e.egcRows("governance.egress_candidate.clear")
	if len(rows) != 1 || rows[0].Data["was_revision"] != st.last || st.n != moved+1 {
		t.Fatalf("clear rows = %+v, want one naming was_revision %s", rows, st.last)
	}
	if _, ok := e.egcStored(e.a1); ok {
		t.Error("a candidate is stored after the clear")
	}
}

// TestEgressCandidateInterruptedWrites: the row commits with the list it records or not at all, and a retry
// writes what is missing exactly once.
func TestEgressCandidateInterruptedWrites(t *testing.T) {
	var fail bool
	e, sink := egcEnv(t, egcIdentityPrepare, func(c *Config) {
		c.Store = overPG(failAfterFnStore{PG: c.Store.(store.PG), fail: &fail})
	})
	// Failure before commit: no list, no row, nothing sent; the retry writes both once.
	fail = true
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("a.example")); w.Code != http.StatusInternalServerError {
		t.Fatalf("injected failure = %d %s, want 500", w.Code, w.Body)
	}
	if _, ok := e.egcStored(e.a1); ok || len(e.egcRows("governance.egress_candidate.set")) != 0 || len(sink.sent()) != 0 {
		t.Fatal("a write that failed before its commit left a list, a row or a sink copy")
	}
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("a.example")); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	// Lost answer: the same call again finds the identical revision and writes nothing.
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("a.example")); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	rows := e.egcRows("governance.egress_candidate.set")
	if len(rows) != 1 || rows[0].Actor == "" || rows[0].Data["allowed_domains"] == nil {
		t.Fatalf("set rows = %+v, want exactly one naming its actor and its list", rows)
	}
	// Two changes by two actors: two rows, each with its own actor, revision and list.
	if w := e.call(e.bob, http.MethodPut, egcPath(e.a1), egcBody("b.example")); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	rows = e.egcRows("governance.egress_candidate.set")
	if len(rows) != 2 || rows[0].Actor == rows[1].Actor || rows[0].Data["revision"] == rows[1].Data["revision"] {
		t.Fatalf("set rows = %+v, want two with their own actor and revision", rows)
	}
	// The sink got the stored rows once each, with the hashes the in-transaction insert filled.
	sent := sink.sent()
	if len(sent) != 2 {
		t.Fatalf("the sink got %d rows, want 2", len(sent))
	}
	for i, ev := range sent {
		if ev.ID != rows[i].ID || ev.RowHash == "" || ev.RowHash != rows[i].RowHash {
			t.Errorf("sink row %d = %s %q, want the stored row %s %q", i, ev.ID, ev.RowHash, rows[i].ID, rows[i].RowHash)
		}
	}
	// A failed clear leaves the list and no row; the retry clears it once.
	fail = true
	if w := e.call(e.alice, http.MethodDelete, egcPath(e.a1), ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("injected failure on clear = %d", w.Code)
	}
	if _, ok := e.egcStored(e.a1); !ok || len(e.egcRows("governance.egress_candidate.clear")) != 0 {
		t.Fatal("a clear that failed before its commit changed the list or wrote a row")
	}
	for range 2 {
		if w := e.call(e.alice, http.MethodDelete, egcPath(e.a1), ""); w.Code != http.StatusNoContent {
			t.Fatal(w.Code)
		}
	}
	if n := len(e.egcRows("governance.egress_candidate.clear")); n != 1 {
		t.Errorf("clear rows = %d, want 1", n)
	}
}

// egcSubjects names every human actor by a subject id derived from the name: enough directory for the sealer.
type egcSubjects struct{ gone *bool }

func egcSubjectID(principal string) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(principal)).String()
}

func (egcSubjects) AuditSubjectFor(_ context.Context, principal string) (string, bool, error) {
	return egcSubjectID(principal), true, nil
}
func (s egcSubjects) AuditPrincipalOf(_ context.Context, id string) (string, bool, error) {
	for _, p := range []string{"priv.person@corp.example", govSubAlice, govSubBob} {
		if egcSubjectID(p) == id {
			return p, true, nil
		}
	}
	return "", false, nil
}
func (s egcSubjects) AuditKeyDestroyedAt(context.Context, string) (time.Time, bool, error) {
	if *s.gone {
		return time.Now(), true, nil
	}
	return time.Time{}, false, nil
}
func (egcSubjects) AuditSubjectEras(context.Context, string) ([]audit.SubjectEra, error) {
	return nil, nil
}
func (egcSubjects) AuditSubjectReleased(context.Context, string, time.Time) (string, bool, error) {
	return "", false, nil
}

// egcKeys serves one key to every subject until it is destroyed (gone), or none at all (down).
type egcKeys struct{ gone, down *bool }

func (k egcKeys) Current(context.Context, string, string) (uuid.UUID, []byte, error) {
	if *k.down {
		return uuid.Nil, nil, errors.New("sealing keys are not ready")
	}
	return uuid.MustParse("00000000-0000-0000-0000-0000000000bb"), make([]byte, 32), nil
}
func (k egcKeys) Key(context.Context, string, uuid.UUID) ([]byte, error) {
	if *k.gone {
		return nil, audit.ErrKeyErased
	}
	return make([]byte, 32), nil
}

// egcPrepare is cmd/wardynd's prepareRunnerAudit: the target cap and the masks, then the seal policy; a row whose
// subject key is pending may only go to the spool, so it is refused.
func egcPrepare(reg *secretmask.Registry, sealer *audit.Sealer) func(context.Context, types.AuditEvent) (types.AuditEvent, error) {
	return func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		ev.Target = store.CapAuditTarget(ev.Target)
		if m := reg.JSONVariantMasker(uuid.Nil); len(m.Secrets()) > 0 {
			ev.Data = json.RawMessage(m.Mask([]byte(ev.Data)))
		}
		if sealer == nil {
			return ev, nil
		}
		sealed, pending, err := sealer.Seal(ctx, ev)
		if err != nil {
			return ev, err
		}
		if pending {
			return ev, errors.New("runner audit awaits its subject sealing key")
		}
		return sealed, nil
	}
}

// TestEgressCandidateRowsAreSealedAndMasked: the in-transaction rows take the serving chain's masking and seal
// policy. Under full sealing the actor is stored as its subject and no byte of the stored or sent row holds the
// name; a pending key, and no preparation at all, answer 503 with nothing changed.
func TestEgressCandidateRowsAreSealedAndMasked(t *testing.T) {
	const person = "priv.person@corp.example"
	priv := ssoSession(t, "priv.person@corp.example", person, oidc.RoleSecurityAdmin)
	gone, down := false, false
	reg := secretmask.NewRegistry()
	if err := reg.AddGlobal(1, "owner", "egc", time.Now(), []byte("sekrit-host.example")); err != nil {
		t.Fatal(err)
	}
	sealer := &audit.Sealer{Keys: egcKeys{gone: &gone, down: &down}, Subjects: egcSubjects{gone: &gone}, SealActor: true,
		Pending: func() []byte { return make([]byte, 32) }}
	e, sink := egcEnv(t, egcPrepare(reg, sealer), func(c *Config) { c.AuditUnsealer = sealer })
	if w := e.call(priv, http.MethodPut, egcPath(e.a1), egcBody("a.example", "sekrit-host.example")); w.Code != http.StatusOK {
		t.Fatalf("set under full sealing = %d %s", w.Code, w.Body)
	}
	rows := e.egcRows("governance.egress_candidate.set")
	if len(rows) != 1 || !strings.HasPrefix(rows[0].Actor, "subject:") || strings.Contains(rows[0].Actor+rows[0].Raw, person) {
		t.Fatalf("stored row %+v, want the actor stored as subject:<uuid> and the name nowhere in it", rows)
	}
	if strings.Contains(rows[0].Raw, "sekrit-host.example") {
		t.Errorf("a registered mask value is in the stored row: %s", rows[0].Raw)
	}
	sent := sink.sent()
	if len(sent) != 1 || sent[0].Actor != rows[0].Actor || strings.Contains(string(sent[0].Data)+sent[0].Actor, person) {
		t.Fatalf("the sink got %+v, want the same sealed row", sent)
	}
	if w := e.call(priv, http.MethodGet, "/api/v1/audit?action=governance.egress_candidate.set", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), person) {
		t.Errorf("GET /audit before the erasure = %d, want the actor opened to its name", w.Code)
	}
	// The subject's key is destroyed: the name is gone from every read.
	gone = true
	if w := e.call(e.alice, http.MethodGet, "/api/v1/audit?action=governance.egress_candidate.set", ""); w.Code != http.StatusOK || strings.Contains(w.Body.String(), person) {
		t.Errorf("GET /audit after the erasure = %d, want no name", w.Code)
	}
	gone = false
	// A pending subject key: 503, the candidate unchanged, no row.
	down = true
	if w := e.call(priv, http.MethodPut, egcPath(e.a1), egcBody("changed.example")); w.Code != http.StatusServiceUnavailable || wireReason(t, w) != "audit_unavailable" {
		t.Errorf("a pending key = %d %s, want 503 audit_unavailable", w.Code, w.Body)
	}
	down = false
	if got, _ := e.egcStored(e.a1); slices.Contains(got.AllowedDomains, "changed.example") || len(e.egcRows("governance.egress_candidate.set")) != 1 {
		t.Errorf("a refused write changed %+v or wrote a row", got)
	}
}

// TestEgressCandidateNoPrepareRefused: with no audit preparation configured the write is refused before a transaction.
func TestEgressCandidateNoPrepareRefused(t *testing.T) {
	e, _ := egcEnv(t, nil)
	for method, body := range map[string]string{http.MethodPut: egcBody("a.example"), http.MethodDelete: ""} {
		if w := e.call(e.alice, method, egcPath(e.a1), body); w.Code != http.StatusServiceUnavailable || wireReason(t, w) != "audit_unavailable" {
			t.Errorf("%s with no prepare = %d %s, want 503 audit_unavailable", method, w.Code, w.Body)
		}
	}
	if _, ok := e.egcStored(e.a1); ok {
		t.Error("a candidate was stored with no audit preparation")
	}
}

// TestEgressCandidateFullSealingOffKeepsTheName: with sealing off, the row's actor is the name, exactly as a
// recordAudit row of the same actor.
func TestEgressCandidateFullSealingOffKeepsTheName(t *testing.T) {
	e, _ := egcEnv(t, egcPrepare(secretmask.NewRegistry(), nil))
	if w := e.call(e.alice, http.MethodPut, egcPath(e.a1), egcBody("a.example")); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, decidersPath(e.a1), decidersBody(egressOwnerRule())); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	row, recorded := e.egcRows("governance.egress_candidate.set"), e.audits("governance.deciders.set")
	if len(row) != 1 || len(recorded) != 1 || row[0].Actor != recorded[0].Actor || row[0].ActorType != string(recorded[0].ActorType) {
		t.Errorf("candidate row %+v, recorded row %+v: want the same actor and actor type", row, recorded)
	}
}
