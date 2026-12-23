// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const lsPath = "/api/v1/governance/list-sources/corp-allow"

// lsFiles is the network double: the body each URL serves, or the error it fails with.
type lsFiles struct {
	bodies map[string]string
	fail   map[string]error
	calls  int
}

func (f *lsFiles) fetch(_ context.Context, _, url, _, _, _ string) ([]byte, error) {
	f.calls++
	if err := f.fail[url]; err != nil {
		return nil, err
	}
	b, ok := f.bodies[url]
	if !ok {
		return nil, &egresslist.Error{Class: egresslist.ClassFetchStatus}
	}
	return []byte(b), nil
}

type lsEnv struct {
	*govEnv
	served store.PG // the server's store, with the sink
	files  *lsFiles
	sink   *egcSink
	unit   types.GovernanceUnit
}

// newLSEnv is a governance env with the list fetch doubled, the store's sink kept, every row prepared as served,
// and one standalone unit to bind. secondHuman holds every write.
func newLSEnv(t *testing.T, secondHuman bool) *lsEnv {
	t.Helper()
	files := &lsFiles{bodies: map[string]string{"https://lists.example.com/allow.txt": "a.example\nb.example\n"}, fail: map[string]error{}}
	sink := &egcSink{}
	e := newGovEnv(t, func(c *Config) {
		pg := store.NewPG(c.Store.(store.PG).Pool)
		pg.SIEM = sink
		c.Store = pg
		// An approval's governance.list_source.write row follows the commit through the audit recorder, not the
		// commit's transaction (a direct write's rides that transaction), so the recorder writes the audit table, as
		// production's does.
		c.Audit = storedRecorder{pool: pg.Pool, mem: c.Audit.(*recRecorder)}
		c.RunnerAuditPrepare = egcIdentityPrepare
		c.ListSourceFetch = files.fetch
	})
	t.Setenv(envGovernanceSecondHuman, fmt.Sprint(secondHuman))
	return &lsEnv{govEnv: e, served: e.srv.cfg.Store.(store.PG), files: files, sink: sink, unit: e.seedProfile("ls-unit", "pypi.org")}
}

func lsBody(knob string, targets ...any) string {
	b, _ := json.Marshal(map[string]any{"kind": "https", "knob": knob, "url": "https://lists.example.com/allow.txt", "bindings": targets})
	return string(b)
}

func lsUnit(id uuid.UUID) map[string]any { return map[string]any{"target": "unit", "unit_id": id} }

// rows reads the audit rows of one action, by sequence.
func (e *lsEnv) rows(action string) []egcRow {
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

// listRows is the unit.write rows a list source wrote.
func (e *lsEnv) listRows() []egcRow {
	var out []egcRow
	for _, r := range e.rows("governance.unit.write") {
		if r.Data["list_source"] != nil {
			out = append(out, r)
		}
	}
	return out
}

func (e *lsEnv) source() (types.EgressListSource, bool) {
	e.t.Helper()
	src, err := e.pg.GetEgressListSourceByName(context.Background(), "corp-allow")
	if err != nil {
		return types.EgressListSource{}, false
	}
	return src, true
}

func lsWantReason(t *testing.T, what string, w interface {
	Result() *http.Response
}, code int, reason string) {
	t.Helper()
	res := w.Result()
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(res.Body).Decode(&body)
	if res.StatusCode != code || body.Reason != reason {
		t.Fatalf("%s = %d %q, want %d %s", what, res.StatusCode, body.Reason, code, reason)
	}
}

// A direct write fetches, stores the source and writes the list into the bound knob with the stamp and the target's
// own row; the knob then refuses a hand change, and a hand write that sends it back unchanged passes.
func TestListSourcePutMaterializesAndBindsTheKnob(t *testing.T) {
	e := newLSEnv(t, false)
	w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID)))
	if w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	src, ok := e.source()
	if !ok || src.Generation != 1 || len(src.Entries) != 2 {
		t.Fatalf("stored source = %+v, %v", src, ok)
	}
	u := e.profile(e.unit.ID)
	if !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("unit allowed_domains = %q, want the list", u.Ceiling.AllowedDomains)
	}
	if st := u.ListStamps["allowed_domains"]; st.SourceID != src.ID || st.Revision != src.Revision || st.Source != "corp-allow" {
		t.Fatalf("stamp = %+v, want the source's", st)
	}
	if rows := e.listRows(); len(rows) != 1 || rows[0].Data["list_revision"] != src.Revision || rows[0].ActorType != string(types.ActorSystem) {
		t.Fatalf("target rows = %+v, want one system row with list_revision", rows)
	}
	if rows := e.rows(listSourceWriteAction); len(rows) != 1 || rows[0].Data["generation"] != float64(1) {
		t.Fatalf("write rows = %+v", rows)
	}
	if len(e.sink.sent()) != 2 {
		t.Errorf("sink got %d rows, want the target row and the write row", len(e.sink.sent()))
	}
	var gov struct {
		Units []struct {
			ID           uuid.UUID         `json:"id"`
			ListBindings []unitListBinding `json:"list_bindings"`
		} `json:"units"`
	}
	if w := e.call(e.alice, http.MethodGet, "/api/v1/governance", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &gov) != nil {
		t.Fatalf("GET /governance = %d", w.Code)
	}
	if !slices.ContainsFunc(gov.Units, func(v struct {
		ID           uuid.UUID         `json:"id"`
		ListBindings []unitListBinding `json:"list_bindings"`
	}) bool {
		return v.ID == e.unit.ID
	}) {
		t.Fatal("GET /governance does not serve the bound unit")
	}
	for _, v := range gov.Units {
		if v.ID == e.unit.ID && (len(v.ListBindings) != 1 || v.ListBindings[0].Revision != src.Revision || strings.Contains(fmt.Sprint(v.ListBindings), "lists.example.com")) {
			t.Fatalf("list_bindings = %+v, want the source and revision without its location", v.ListBindings)
		}
	}
	unitPath := "/api/v1/governance/units/" + e.unit.ID.String()
	lsWantReason(t, "hand change of the bound knob", e.call(e.alice, http.MethodPut, unitPath, profileBody("ls-unit", "c.example")),
		http.StatusConflict, reasonKnobSourceBound)
	if w := e.call(e.alice, http.MethodPut, unitPath, profileBody("ls-unit", "b.example", "a.example")); w.Code != http.StatusOK {
		t.Fatalf("hand write that keeps the bound knob = %d %s, want 200", w.Code, w.Body)
	}
	if u := e.profile(e.unit.ID); u.ListStamps["allowed_domains"].SourceID != src.ID {
		t.Fatalf("a hand write changed the stamp: %+v", u.ListStamps)
	}
}

// The refusals: a failed fetch (422, nothing stored), the Default unit, a non-https URL and a knob another source
// holds.
func TestListSourcePutRefusals(t *testing.T) {
	e := newLSEnv(t, false)
	e.files.fail["https://lists.example.com/allow.txt"] = &egresslist.Error{Class: egresslist.ClassFetchTimeout}
	lsWantReason(t, "failed fetch", e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))),
		http.StatusUnprocessableEntity, reasonListSourceFetchFailed)
	if _, ok := e.source(); ok {
		t.Fatal("a failed fetch stored a source")
	}
	delete(e.files.fail, "https://lists.example.com/allow.txt")
	lsWantReason(t, "Default unit", e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(store.DefaultUnitID))),
		http.StatusBadRequest, reasonListSourceInvalid)
	plain := strings.Replace(lsBody("allowed_domains"), "https://", "http://", 1)
	lsWantReason(t, "http URL", e.call(e.alice, http.MethodPut, lsPath, plain), http.StatusBadRequest, reasonListSourceInvalid)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	lsWantReason(t, "a knob another source holds",
		e.call(e.alice, http.MethodPut, "/api/v1/governance/list-sources/other", lsBody("allowed_domains", lsUnit(e.unit.ID))),
		http.StatusConflict, reasonKnobSourceBound)
}

// A delete removes the source, leaves the target's values, clears the stamp with an unbind row, and frees the knob.
func TestListSourceDeleteUnbinds(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodDelete, lsPath, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if _, ok := e.source(); ok {
		t.Fatal("the source is still stored")
	}
	u := e.profile(e.unit.ID)
	if len(u.ListStamps) != 0 || !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("unit after delete = %q %+v, want the list kept and no stamp", u.Ceiling.AllowedDomains, u.ListStamps)
	}
	if rows := e.rows(listSourceUnbindAction); len(rows) != 1 || rows[0].Data["cause"] != "source_deleted" {
		t.Fatalf("unbind rows = %+v", rows)
	}
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+e.unit.ID.String(), profileBody("ls-unit", "c.example")); w.Code != http.StatusOK {
		t.Fatalf("hand write after the delete = %d %s, want 200", w.Code, w.Body)
	}
}

// lsMoveStore moves the governance state before each write or decision transaction while moves is above zero: the
// commit then finds the state changed since its plan.
type lsMoveStore struct {
	PG    store.PG
	moves *int
	ran   *int
	move  func()
}

func (s lsMoveStore) step() {
	if *s.moves > 0 {
		*s.moves--
		*s.ran++
		s.move()
	}
}

func (s lsMoveStore) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	s.step()
	return s.PG.WriteGovernance(ctx, fn)
}

func (s lsMoveStore) DecideGovernanceChange(ctx context.Context, id uuid.UUID, d store.GovernanceDecision, fn store.GovernanceDecideFunc) (types.GovernanceChange, error) {
	s.step()
	return s.PG.DecideGovernanceChange(ctx, id, d, fn)
}

func (e *lsEnv) moving(moves int) *int {
	ran, n := 0, moves
	e.srv.cfg.Store = overPG(lsMoveStore{PG: e.served, moves: &n, ran: &ran, move: func() { e.seedProfile("ls-move-" + uuid.NewString()[:8]) }})
	return &ran
}

// The three attempts of a direct write: moved before every commit, it answers 409 governance_change_stale with
// nothing written; moved once, it is written once.
func TestListSourceDirectWriteMovedState(t *testing.T) {
	e := newLSEnv(t, false)
	ran := e.moving(99)
	lsWantReason(t, "moved every attempt", e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))),
		http.StatusConflict, reasonGovernanceChangeStale)
	if *ran != listAttempts {
		t.Fatalf("attempts = %d, want %d", *ran, listAttempts)
	}
	if _, ok := e.source(); ok || len(e.listRows()) != 0 || len(e.rows(listSourceWriteAction)) != 0 || len(e.sink.sent()) != 0 {
		t.Fatal("a write that moved every attempt wrote something")
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"pypi.org"}) || len(u.ListStamps) != 0 {
		t.Fatalf("unit = %q %+v, want it untouched", u.Ceiling.AllowedDomains, u.ListStamps)
	}
	ran = e.moving(1)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("moved once = %d %s, want 200", w.Code, w.Body)
	}
	if *ran != 1 || len(e.listRows()) != 1 || len(e.rows(listSourceWriteAction)) != 1 || len(e.sink.sent()) != 2 {
		t.Fatalf("moved once: moves %d, target rows %d, write rows %d, sent %d; want 1, 1, 1 and 2 (target and write rows)",
			*ran, len(e.listRows()), len(e.rows(listSourceWriteAction)), len(e.sink.sent()))
	}
}

// A held write: the proposal stores the definition only; the approval fetches again, then applies once. Moved
// before every decision it answers 409 governance_change_stale and the change stays pending; moved once it applies.
func TestListSourceHeldApply(t *testing.T) {
	e := newLSEnv(t, true)
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
	if _, ok := e.source(); ok || e.files.calls != 1 {
		t.Fatalf("a held write stored a source, or fetched %d times", e.files.calls)
	}
	ran := e.moving(99)
	approve := "/api/v1/governance/changes/" + ch.ID.String() + "/approve"
	lsWantReason(t, "moved every attempt", e.call(e.bob, http.MethodPost, approve, ""), http.StatusConflict, reasonGovernanceChangeStale)
	if *ran != listAttempts {
		t.Fatalf("attempts = %d, want %d", *ran, listAttempts)
	}
	if got, err := e.pg.GetGovernanceChange(context.Background(), ch.ID); err != nil || got.State != types.GovernanceChangePending {
		t.Fatalf("change after moved attempts = %+v, %v, want pending", got, err)
	}
	if _, ok := e.source(); ok || len(e.listRows()) != 0 {
		t.Fatal("a moved approval wrote something")
	}
	e.moving(1)
	e.files.bodies["https://lists.example.com/allow.txt"] = "c.example\nd.example\n"
	calls := e.files.calls
	if w := e.call(e.bob, http.MethodPost, approve, ""); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	if e.files.calls != calls+1 {
		t.Fatalf("the approval fetched %d times, want once", e.files.calls-calls)
	}
	if _, ok := e.source(); !ok || len(e.listRows()) != 1 || len(e.rows(listSourceWriteAction)) != 1 {
		t.Fatalf("approved: target rows %d, write rows %d, want 1 each", len(e.listRows()), len(e.rows(listSourceWriteAction)))
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example", "d.example"}) {
		t.Fatalf("unit = %q, want the list the approval fetched, not the proposal's", u.Ceiling.AllowedDomains)
	}
}

// A held approval whose fetch fails answers 422 and leaves the change pending, with no lock taken.
func TestListSourceHeldApprovalFetchFails(t *testing.T) {
	e := newLSEnv(t, true)
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
	e.files.fail["https://lists.example.com/allow.txt"] = &egresslist.Error{Class: egresslist.ClassFetchTLS}
	lsWantReason(t, "approval fetch", e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", ""),
		http.StatusUnprocessableEntity, reasonListSourceFetchFailed)
	if got, _ := e.pg.GetGovernanceChange(context.Background(), ch.ID); got.State != types.GovernanceChangePending {
		t.Fatalf("change state = %s, want pending", got.State)
	}
}

// The refresh: a fence drop writes nothing; a failure enters failing with one row and a second writes none; a
// store write of the bound knob outside the list is refused by the database; a recovery that finds a target
// changed outside the API repairs it and says so.
func TestListSourceRefresh(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	ctx := context.Background()
	stale := src
	stale.Generation++
	if err := e.srv.refreshListSource(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); !got.LastAttemptAt.Equal(src.LastAttemptAt) {
		t.Fatal("a refresh of another generation wrote the source")
	}
	e.files.fail["https://lists.example.com/allow.txt"] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
	for range 2 {
		cur, _ := e.source() // the second reads the first's attempt, as the next tick does
		if err := e.srv.refreshListSource(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := e.source()
	if got.FailingSince == nil || got.LastError != egresslist.ClassFetchStatus || len(e.rows(listSourceRefreshAction)) != 1 {
		t.Fatalf("after two failures: %+v, %d refresh rows; want failing with one row", got, len(e.rows(listSourceRefreshAction)))
	}
	gauge := func() string {
		e.srv.fleet.mu.Lock()
		e.srv.fleet.at = time.Time{}
		e.srv.fleet.mu.Unlock()
		var b strings.Builder
		e.srv.writeFleetGauges(ctx, &b)
		return b.String()
	}
	if g := gauge(); !strings.Contains(g, "\nwardyn_egress_list_sources_failing 1\n") {
		t.Fatalf("gauge while failing:\n%s", g)
	}
	if chk, ok := e.srv.listSourcesSetupRow(ctx); !ok || chk.Status != "warn" || chk.Cause != causeListSourcesFailing ||
		!strings.Contains(chk.Detail, "`corp-allow` ("+egresslist.ClassFetchStatus) {
		t.Fatalf("setup row while failing = %+v, %v", chk, ok)
	}
	if w := e.call(e.super, http.MethodGet, "/api/v1/setup/status", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"egress_list_sources"`) {
		t.Fatalf("/setup/status while failing = %d %s, want the egress_list_sources row", w.Code, w.Body)
	}
	delete(e.files.fail, "https://lists.example.com/allow.txt")
	u := e.profile(e.unit.ID)
	u.Ceiling.AllowedDomains = []string{"z.example"}
	// The store write an older release would make is refused by the database's bound-knob guard; the change below
	// is one the guard lets through, standing in for a write made with the guard off.
	var pe *pgconn.PgError
	if _, err := e.pg.UpsertGovernanceUnit(ctx, u); !errors.As(err, &pe) || pe.ConstraintName != "egress_list_bound_knob" {
		t.Fatalf("an unmarked write of the bound knob = %v, want the bound-knob refusal", err)
	}
	if err := e.pg.WriteGovernance(ctx, func(q store.Querier) error {
		if err := store.MarkListWriteQ(ctx, q); err != nil {
			return err
		}
		_, err := store.WriteGovernanceUnitQ(ctx, q, u.ID, func([]types.GovernanceUnit, []types.GovernanceMembership) (types.GovernanceUnit, error) {
			return u, nil
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.refreshListSource(ctx, got); err != nil {
		t.Fatal(err)
	}
	rows := e.rows(listSourceRefreshAction)
	if len(rows) != 2 || rows[1].Data["recovered"] != true || rows[1].Data["repaired"] == nil {
		t.Fatalf("recovery rows = %+v, want a recovery naming the repaired target", rows)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("unit = %q, want the list back", u.Ceiling.AllowedDomains)
	}
	if got, _ := e.source(); got.FailingSince != nil || got.LastError != "" {
		t.Fatalf("source after recovery = %+v, want the status cleared", got)
	}
	if g := gauge(); !strings.Contains(g, "\nwardyn_egress_list_sources_failing 0\n") {
		t.Fatalf("gauge after recovery:\n%s", g)
	}
	if chk, ok := e.srv.listSourcesSetupRow(ctx); ok {
		t.Fatalf("setup row after recovery = %+v, want none", chk)
	}
	var sent int
	for _, ev := range e.sink.sent() {
		if ev.Action == listSourceRefreshAction {
			sent++
		}
	}
	if sent != 2 {
		t.Fatalf("refresh rows at the audit sink = %d, want the failure and the recovery", sent)
	}
}

// lsOneConnection serves e from a pool of one connection under full sealing, whose subject lookup reads that pool.
func lsOneConnection(t *testing.T, e *lsEnv) {
	t.Helper()
	cfg := e.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	solo, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(solo.Close)
	pg := store.NewPG(solo)
	pg.SIEM = e.sink
	e.srv.cfg.Store = pg
	gone, down := false, false
	sealer := &audit.Sealer{Keys: egcKeys{gone: &gone, down: &down}, Subjects: egcPoolSubjects{egcSubjects{gone: &gone}, pg}, SealActor: true,
		Pending: func() []byte { return make([]byte, 32) }}
	e.srv.cfg.RunnerAuditPrepare = egcPrepare(secretmask.NewRegistry(), sealer)
}

// Under full sealing every row is prepared before the locks, so a direct write and a held apply finish on a pool of
// one connection.
func TestListSourceSealedOnOneConnection(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held=%v", held), func(t *testing.T) {
			e := newLSEnv(t, held)
			priv := ssoSession(t, "ls.person@corp.example", "ls.person@corp.example", oidc.RoleSecurityAdmin)
			var ch types.GovernanceChange
			if held {
				ch = e.pending(e.call(priv, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
			}
			lsOneConnection(t, e)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var w interface{ Result() *http.Response }
			if held {
				w = doSSOCtx(t, e.srv, ctx, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", e.bob, "")
			} else {
				w = doSSOCtx(t, e.srv, ctx, http.MethodPut, lsPath, priv, lsBody("allowed_domains", lsUnit(e.unit.ID)))
			}
			if ctx.Err() != nil || w.Result().StatusCode != http.StatusOK {
				t.Fatalf("on one connection = %d (deadline: %v), want 200 before the deadline", w.Result().StatusCode, ctx.Err())
			}
			if len(e.listRows()) != 1 {
				t.Fatalf("target rows = %d, want 1", len(e.listRows()))
			}
		})
	}
}

// A held update of a source stored before writes refused credentials in its URL stores and returns a before-image
// with neither the URL's user name and password nor its query, as a read of the source shows it.
func TestListSourceHeldUpdateBeforeImageRedactsStoredURL(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	const legacy = "https://u:p-secret@lists.example.com/x?y=q-secret"
	if _, err := e.pool.Exec(context.Background(), `UPDATE egress_list_sources SET url = $1 WHERE name = 'corp-allow'`, legacy); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envGovernanceSecondHuman, "true")
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
	var stored []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT diff FROM governance_changes WHERE id = $1`, ch.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for what, diff := range map[string]string{"returned": string(ch.Diff), "stored": string(stored)} {
		if strings.Contains(diff, "p-secret") || strings.Contains(diff, "q-secret") || strings.Contains(diff, "u:p") {
			t.Errorf("the %s change carries the stored URL's credentials or query: %s", what, diff)
		}
		if !strings.Contains(diff, "https://lists.example.com/x") {
			t.Errorf("the %s change's before-image does not show the redacted location: %s", what, diff)
		}
	}
}

// A direct write and delete commit with their own rows: a write, delete or break-glass row the store cannot append
// leaves the source as it was, and a committed break-glass write has exactly one write row and one bypass row.
func TestListSourceDirectWriteCommitsWithItsRows(t *testing.T) {
	e := newLSEnv(t, true)
	var broken string
	e.srv.cfg.RunnerAuditPrepare = func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		if ev.Action == broken {
			ev.Data = json.RawMessage("{") // not JSON: the append fails inside the write's transaction
		}
		return ev, nil
	}
	for _, action := range []string{listSourceWriteAction, "governance.change.bypass"} {
		broken = action
		if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusInternalServerError {
			t.Fatalf("break-glass write whose %s row cannot be appended = %d %s, want 500", action, w.Code, w.Body)
		}
		if _, ok := e.source(); ok || len(e.listRows()) != 0 {
			t.Fatalf("a write whose %s row was not appended stored the source or its target rows", action)
		}
	}
	broken = ""
	if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("break-glass write = %d %s", w.Code, w.Body)
	}
	if n, m := len(e.rows(listSourceWriteAction)), len(e.rows("governance.change.bypass")); n != 1 || m != 1 {
		t.Fatalf("write rows %d, bypass rows %d; want 1 each", n, m)
	}
	broken = listSourceDeleteAction
	if w := e.admin(http.MethodDelete, lsPath, ""); w.Code != http.StatusInternalServerError {
		t.Fatalf("delete whose row cannot be appended = %d %s, want 500", w.Code, w.Body)
	}
	if _, ok := e.source(); !ok || len(e.rows(listSourceDeleteAction)) != 0 {
		t.Fatal("a delete whose row was not appended removed the source or left its row")
	}
}
