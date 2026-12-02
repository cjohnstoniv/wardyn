// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The assistant draft mark on the four saves it covers, on a unit save applied directly and on a new unit, on a
// real Postgres: the value table, the stored column, that a marked save is judged exactly as an unmarked one, and a new
// template saved twice from one session. Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// draftSaved is what one save answered and wrote: the status, the data of the audit row it wrote, the session id
// a held change stored, and a rendering of the verdict, risk, holds and approvals the save was judged by.
type draftSaved struct {
	status int
	audit  map[string]any
	stored *uuid.UUID
	judged string
}

// draftRoute is one of the four saves. role is the role of the person who saves, kind the session target kind a
// draft of it has, and prepare makes the target a person saves to and answers its key, empty for a new draft.
type draftRoute struct {
	name    string
	role    string
	kind    string
	prepare func(t *testing.T, f *draftFixture, person string, c *http.Cookie) string
	save    func(t *testing.T, f *draftFixture, c *http.Cookie, header, key string) draftSaved
}

type draftFixture struct {
	presetFixture
	n int
}

func (f *draftFixture) fresh(prefix string) string {
	f.n++
	return fmt.Sprintf("%s-%d", prefix, f.n)
}

// doSSOHeader is doSSO with one request header.
func doSSOHeader(t *testing.T, srv *Server, method, path string, c *http.Cookie, header, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.AddCookie(c)
	if header != "" {
		r.Header.Set(assistantSessionHeader, header)
	}
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	return w
}

// auditData is the data of the one row of action on target.
func (f *draftFixture) auditData(t *testing.T, action, target string) map[string]any {
	t.Helper()
	var out map[string]any
	for _, ev := range f.audit.snapshot() {
		if ev.Action == action && ev.Target == target {
			if out != nil {
				t.Fatalf("two %s rows on %s", action, target)
			}
			out = map[string]any{}
			if err := json.Unmarshal(ev.Data, &out); err != nil {
				t.Fatalf("decode the %s row: %v", action, err)
			}
		}
	}
	if out == nil {
		t.Fatalf("no %s row on %s", action, target)
	}
	return out
}

func draftRoutes() []draftRoute {
	newName := func(f *draftFixture) string { return f.fresh("prov") }
	templateSave := func(t *testing.T, f *draftFixture, c *http.Cookie, header, method, path string, body string, wantStatus int, action string) draftSaved {
		w := doSSOHeader(t, f.srv, method, path, c, header, body)
		if w.Code != wantStatus {
			t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body, wantStatus)
		}
		tpl := decodeTemplate(t, w.Body.String())
		return draftSaved{status: w.Code, audit: f.auditData(t, action, tpl.ID.String()), judged: fmt.Sprintf("%d %s %s %d", w.Code, tpl.Scope, tpl.Kind, tpl.Revision)}
	}
	return []draftRoute{
		{name: "run", role: oidc.RoleUser, kind: types.AssistantTargetRun,
			prepare: func(*testing.T, *draftFixture, string, *http.Cookie) string { return "" },
			save: func(t *testing.T, f *draftFixture, c *http.Cookie, header, _ string) draftSaved {
				w := doSSOHeader(t, f.srv, http.MethodPost, "/api/v1/runs", c, header, `{"agent":"claude-code","task":"t"}`)
				run := mustCreated(t, w)
				f.dispatched(t, run.ID)
				warnings, _ := json.Marshal(run.Warnings)
				return draftSaved{status: w.Code, audit: f.auditData(t, "run.create", run.ID.String()), judged: fmt.Sprintf("%d %s", w.Code, warnings)}
			}},
		{name: "template-create", role: oidc.RoleUser, kind: types.AssistantTargetTemplate,
			prepare: func(*testing.T, *draftFixture, string, *http.Cookie) string { return "" },
			save: func(t *testing.T, f *draftFixture, c *http.Cookie, header, _ string) draftSaved {
				return templateSave(t, f, c, header, http.MethodPost, "/api/v1/templates", templateSaveBody("person", "", newName(f)), http.StatusCreated, "template.create")
			}},
		{name: "template-update", role: oidc.RoleUser, kind: types.AssistantTargetTemplate,
			prepare: func(t *testing.T, f *draftFixture, _ string, c *http.Cookie) string {
				w := doSSOHeader(t, f.srv, http.MethodPost, "/api/v1/templates", c, "", templateSaveBody("person", "", newName(f)))
				if w.Code != http.StatusCreated {
					t.Fatalf("seed the template = %d %s", w.Code, w.Body)
				}
				return decodeTemplate(t, w.Body.String()).ID.String()
			},
			save: func(t *testing.T, f *draftFixture, c *http.Cookie, header, key string) draftSaved {
				b, _ := json.Marshal(map[string]any{"name": newName(f), "expected_revision": 1, "document": json.RawMessage(templateDocBody(templateIntentEgress))})
				return templateSave(t, f, c, header, http.MethodPut, "/api/v1/templates/"+key, string(b), http.StatusOK, "template.update")
			}},
		{name: "unit-propose", role: oidc.RoleSecurityAdmin, kind: types.AssistantTargetUnit,
			prepare: func(t *testing.T, f *draftFixture, _ string, _ *http.Cookie) string {
				return draftSeedUnit(t, f).ID.String()
			},
			save: func(t *testing.T, f *draftFixture, c *http.Cookie, header, key string) draftSaved {
				id := uuid.MustParse(key)
				u, err := f.pg.GetGovernanceUnit(context.Background(), id)
				if err != nil {
					t.Fatalf("read the unit: %v", err)
				}
				w := doSSOHeader(t, f.srv, http.MethodPut, "/api/v1/governance/units/"+key, c, header, profileBody(u.Name, "pypi.org", "api.anthropic.com"))
				if w.Code != http.StatusAccepted {
					t.Fatalf("held unit save = %d %s, want 202", w.Code, w.Body)
				}
				var body struct {
					Pending types.GovernanceChange `json:"pending_change"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Pending.ID == uuid.Nil {
					t.Fatalf("202 body %s: %v", w.Body, err)
				}
				stored, err := f.pg.GetGovernanceChange(context.Background(), body.Pending.ID)
				if err != nil {
					t.Fatalf("read the change: %v", err)
				}
				var diff struct {
					Review json.RawMessage `json:"review"`
				}
				_ = json.Unmarshal(stored.Diff, &diff)
				return draftSaved{status: w.Code, stored: stored.DraftedWithSession, audit: f.auditData(t, "governance.change.propose", stored.ID.String()),
					judged: fmt.Sprintf("%d %s %s %d %v", w.Code, stored.State, diff.Review, stored.RequiredApprovals, stored.RequireSecurity)}
			}},
	}
}

// draftSeedUnit is a unit whose ceiling allows pypi.org only, so a save that adds a host is held.
func draftSeedUnit(t *testing.T, f *draftFixture) types.GovernanceUnit {
	t.Helper()
	u, err := f.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{
		Name: f.fresh("prov-unit"), CreatedBy: "seed",
		Ceiling: types.RunPolicySpec{AllowedDomains: []string{"pypi.org"}, MinConfinementClass: types.CC2},
	})
	if err != nil {
		t.Fatalf("seed the unit: %v", err)
	}
	return u
}

// draftSession is a live session of person, with the events given, optionally ended at endedAt.
type draftSession struct {
	purpose  types.AssistantPurpose
	kind     string
	key      string
	proposal bool
	edit     bool
	endedAt  time.Time
}

func (f *draftFixture) seedSession(t *testing.T, person string, s draftSession) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	if s.purpose == "" {
		s.purpose = types.AssistantCompose
	}
	sess, err := f.pg.CreateAssistantSession(ctx, types.AssistantSession{ID: uuid.New(), Principal: person, Email: person + "@corp.example",
		Role: oidc.RoleUser, Groups: []string{}, Purpose: s.purpose, TargetKind: s.kind, TargetKey: s.key,
		Binding: types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"}, State: types.AssistantSessionFetching})
	if err != nil {
		t.Fatalf("seed the session: %v", err)
	}
	if s.proposal {
		if _, err := f.pg.AppendAssistantEvent(ctx, sess.ID, types.AssistantEventProposal, []byte(`{"parts":[]}`)); err != nil {
			t.Fatal(err)
		}
	}
	if s.edit {
		if _, err := f.pg.AppendAssistantEvent(ctx, sess.ID, types.AssistantEventPersonEdit, []byte(`{"changed":[{"field":"task","value":"x"}]}`)); err != nil {
			t.Fatal(err)
		}
	}
	if !s.endedAt.IsZero() {
		if _, err := f.pg.Pool.Exec(ctx, `UPDATE assistant_sessions SET state = 'ended', ended_at = $2, end_reason = 'person' WHERE id = $1`, sess.ID, s.endedAt); err != nil {
			t.Fatal(err)
		}
	}
	return sess.ID
}

// draftWant checks a save's row and column against whether and how it should be marked: by is empty for none.
func draftWant(t *testing.T, got draftSaved, session uuid.UUID, by string) {
	t.Helper()
	if by == "" {
		for _, k := range []string{"drafted_with_ai", "assistant_session", "detected_by"} {
			if _, ok := got.audit[k]; ok {
				t.Errorf("the audit row carries %s: %v", k, got.audit)
			}
		}
		if got.stored != nil {
			t.Errorf("the change stored session %s, want none", got.stored)
		}
		return
	}
	if got.audit["drafted_with_ai"] != true || got.audit["assistant_session"] != session.String() || got.audit["detected_by"] != by {
		t.Errorf("the audit row = %v, want drafted_with_ai, session %s, detected_by %s", got.audit, session, by)
	}
}

// draftRows is one row of the value table; the header and the sessions it needs are made by setup, which answers
// the session the save must name and how it was found.
type draftRow struct {
	name  string
	setup func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (header string, want uuid.UUID, by string)
}

func draftOtherKind(r draftRoute) (string, string) {
	if r.kind == types.AssistantTargetRun {
		return types.AssistantTargetTemplate, ""
	}
	return types.AssistantTargetRun, ""
}

func draftRows() []draftRow {
	ended := func(d time.Duration) func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
		return func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			id := f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key), proposal: true, edit: true, endedAt: time.Now().Add(-d)})
			return "", id, draftedBySession
		}
	}
	notMatched := func(d time.Duration, proposal, edit bool) func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
		return func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key), proposal: proposal, edit: edit, endedAt: time.Now().Add(-d)})
			return "", uuid.Nil, ""
		}
	}
	return []draftRow{
		{"own-compose-header", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			id := f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key)})
			return id.String(), id, draftedByHeader
		}},
		{"other-person", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			id := f.seedSession(t, f.fresh("sub-else"), draftSession{kind: r.kind, key: draftSessionKey(r, key)})
			return id.String(), uuid.Nil, ""
		}},
		{"own-review", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			id := f.seedSession(t, person, draftSession{purpose: types.AssistantReview, kind: types.AssistantTargetChange, key: uuid.NewString()})
			return id.String(), uuid.Nil, ""
		}},
		{"own-other-kind", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			kind, k := draftOtherKind(r)
			id := f.seedSession(t, person, draftSession{kind: kind, key: k})
			return id.String(), uuid.Nil, ""
		}},
		{"match-ended-1h", ended(time.Hour)},
		{"match-no-accepted-part", notMatched(time.Hour, true, false)},
		{"match-ended-3h", notMatched(3*time.Hour, true, true)},
		{"match-edit-no-proposal", notMatched(time.Hour, false, true)},
		{"match-other-kind-accepted", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			kind, k := draftOtherKind(r)
			f.seedSession(t, person, draftSession{kind: kind, key: k, proposal: true, edit: true, endedAt: time.Now().Add(-time.Hour)})
			return "", uuid.Nil, ""
		}},
		{"no-match", func(*testing.T, *draftFixture, draftRoute, string, string) (string, uuid.UUID, string) {
			return "", uuid.Nil, ""
		}},
		{"match-ended-2h00", notMatched(2*time.Hour, true, true)},
		{"match-ended-1h59", ended(time.Hour + 59*time.Minute)},
		{"header-beats-match", func(t *testing.T, f *draftFixture, r draftRoute, person, key string) (string, uuid.UUID, string) {
			f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key), proposal: true, edit: true, endedAt: time.Now().Add(-time.Hour)})
			id := f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key)})
			return id.String(), id, draftedByHeader
		}},
	}
}

// draftSessionKey is the target key a session has for the route's target: a new draft has none.
func draftSessionKey(r draftRoute, key string) string {
	if r.name == "template-update" || r.name == "unit-propose" {
		return key
	}
	return ""
}

// Every row of the value table on each of the four save routes, 11 on each.
func TestPG_AssistantProvenanceValue(t *testing.T) {
	t.Setenv(envGovernanceSecondHuman, "true")
	f := &draftFixture{presetFixture: newPresetFixture(t)}
	for _, r := range draftRoutes() {
		t.Run(r.name, func(t *testing.T) {
			for _, row := range draftRows() {
				t.Run(row.name, func(t *testing.T) {
					person := f.fresh("sub-prov")
					c := ssoSession(t, person, person+"@corp.example", r.role)
					key := r.prepare(t, f, person, c)
					header, want, by := row.setup(t, f, r, person, key)
					got := r.save(t, f, c, header, key)
					draftWant(t, got, want, by)
					if r.name == "unit-propose" {
						if by == "" && got.stored != nil || by != "" && (got.stored == nil || *got.stored != want) {
							t.Errorf("stored session = %v, want %v for %q", got.stored, want, by)
						}
					}
				})
			}
		})
	}
}

// draftUnitEnv is the unit-admin tree with the assistant on and a runner for its runs, so a session opens through
// POST /assistant/preview and POST /assistant/sessions, as the console opens one.
func draftUnitEnv(t *testing.T, secondHuman bool) *assistantPGEnv {
	t.Helper()
	a := newAssistantPGEnv(t, newUnitAdminEnv(t, secondHuman, func(c *Config) {
		c.Runner = &fakeRunner{}
		c.Secrets = &memSecrets{m: map[string][]byte{}}
		c.MaskRegistry = secretmask.NewRegistry()
	}))
	// The assistant acts at the security tier only for a person whose last sign-in record still holds it, so
	// alice, a security admin who reads a unit through no grant, needs the record a real sign-in leaves.
	if err := a.pg.PutPrincipalGroups(context.Background(), govSubAlice, "", "alice@corp.example", []string{}, false, time.Time{}); err != nil {
		t.Fatalf("seed alice's sign-in record: %v", err)
	}
	return a
}

// openUnitSession opens c's compose session on unit key through the routes the console calls: the preview, then
// the start with its digest. An empty key is a new unit's draft. It answers the session's id.
func openUnitSession(t *testing.T, a *assistantPGEnv, c *http.Cookie, key string) uuid.UUID {
	t.Helper()
	target := types.AssistantTarget{Kind: types.AssistantTargetUnit, ID: key}
	body := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	w := a.call(c, http.MethodPost, "/api/v1/assistant/preview", body(assistantPreviewRequest{Purpose: types.AssistantCompose, Target: target}))
	var preview types.AssistantPreview
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &preview) != nil || preview.Digest == "" {
		t.Fatalf("preview of unit %q = %d %s, want 200", key, w.Code, w.Body)
	}
	w = a.call(c, http.MethodPost, "/api/v1/assistant/sessions", body(assistantCreateRequest{Purpose: types.AssistantCompose, Target: target, PreviewDigest: preview.Digest}))
	var sess assistantSessionView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &sess) != nil || sess.ID == uuid.Nil {
		t.Fatalf("start a session on unit %q = %d %s, want 201", key, w.Code, w.Body)
	}
	return sess.ID
}

// unitWriteRowAfter is the data of the governance.unit.write row on id among rows[before:], the rows written
// after a save was sent. A row before that, such as the fixture's own create of the unit, never answers for it,
// so a save that wrote no row is an error here, not another save's row.
func unitWriteRowAfter(rows []types.AuditEvent, before int, id uuid.UUID) (map[string]any, error) {
	if before < 0 || before > len(rows) {
		return nil, fmt.Errorf("the recorder holds %d rows, not %d", len(rows), before)
	}
	for i := len(rows) - 1; i >= before; i-- {
		if rows[i].Target == id.String() {
			row := map[string]any{}
			if err := json.Unmarshal(rows[i].Data, &row); err != nil {
				return nil, fmt.Errorf("decode the row: %w", err)
			}
			return row, nil
		}
	}
	return nil, fmt.Errorf("no governance.unit.write row on %s after the first %d", id, before)
}

// unitWriteCount is how many governance.unit.write rows are recorded: the position to read a save's row from.
func unitWriteCount(a *assistantPGEnv) int { return len(a.audits("governance.unit.write")) }

// unitWriteRow is the row the save on id wrote after the first before rows, which unitWriteCount read just
// before the save was sent.
func unitWriteRow(t *testing.T, a *assistantPGEnv, id uuid.UUID, before int) map[string]any {
	t.Helper()
	row, err := unitWriteRowAfter(a.audits("governance.unit.write"), before, id)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// The row of a save is found only among the rows written after it: omit the update's own row and the create the
// fixture wrote earlier must not answer for it.
func TestUnitWriteRowAfterNeverTakesAnEarlierRow(t *testing.T) {
	id, other := uuid.New(), uuid.New()
	event := func(target uuid.UUID, data string) types.AuditEvent {
		return types.AuditEvent{Action: "governance.unit.write", Target: target.String(), Data: json.RawMessage(data)}
	}
	create, otherSave := event(id, `{"op":"create"}`), event(other, `{"op":"update"}`)
	before := 1 // the create is recorded, then the update is sent
	if _, err := unitWriteRowAfter([]types.AuditEvent{create}, before, id); err == nil {
		t.Error("an update that wrote no row took the create's row")
	}
	if _, err := unitWriteRowAfter([]types.AuditEvent{create, otherSave}, before, id); err == nil {
		t.Error("an update that wrote no row took another unit's row")
	}
	row, err := unitWriteRowAfter([]types.AuditEvent{create, event(id, `{"op":"update"}`)}, before, id)
	if err != nil || row["op"] != "update" {
		t.Errorf("the update's own row = %v, %v, want op update", row, err)
	}
}

// draftMarked checks an audit row's mark: by is empty for none.
func draftMarked(t *testing.T, row map[string]any, session uuid.UUID, by string) {
	t.Helper()
	if by == "" {
		if _, ok := row["drafted_with_ai"]; ok {
			t.Errorf("the row is marked: %v", row)
		}
		return
	}
	if row["drafted_with_ai"] != true || row["assistant_session"] != session.String() || row["detected_by"] != by {
		t.Errorf("the row = %v, want session %s detected by %s", row, session, by)
	}
}

// A unit save applied directly makes no change record, so the mark rides its audit row alone, whatever the
// switch says: off, or on for a unit admin's exempt save. An update is marked only from a session on its own
// unit. Every session here is opened through the routes the console calls.
func TestPG_AssistantProvenanceDirectWrite(t *testing.T) {
	update := func(t *testing.T, a *assistantPGEnv, c *http.Cookie, header string, id uuid.UUID, body string) map[string]any {
		t.Helper()
		before := unitWriteCount(a)
		w := doSSOHeader(t, a.srv, http.MethodPut, "/api/v1/governance/units/"+id.String(), c, header, body)
		if w.Code != http.StatusOK {
			t.Fatalf("direct unit save = %d %s, want 200", w.Code, w.Body)
		}
		return unitWriteRow(t, a, id, before)
	}
	t.Run("switch-off-header-own-unit", func(t *testing.T) {
		a := draftUnitEnv(t, false)
		sess := openUnitSession(t, a, a.alice, a.a.ID.String())
		draftMarked(t, update(t, a, a.alice, sess.String(), a.a.ID, a.restate(a.a, nil)), sess, draftedByHeader)
	})
	t.Run("switch-off-no-header", func(t *testing.T) {
		a := draftUnitEnv(t, false)
		openUnitSession(t, a, a.alice, a.a.ID.String())
		draftMarked(t, update(t, a, a.alice, "", a.a.ID, a.restate(a.a, nil)), uuid.Nil, "")
	})
	t.Run("switch-off-other-unit", func(t *testing.T) {
		a := draftUnitEnv(t, false)
		sess := openUnitSession(t, a, a.alice, a.a2.ID.String())
		draftMarked(t, update(t, a, a.alice, sess.String(), a.a.ID, a.restate(a.a, nil)), uuid.Nil, "")
	})
	t.Run("switch-off-new-unit-session-on-update", func(t *testing.T) {
		a := draftUnitEnv(t, false)
		sess := openUnitSession(t, a, a.alice, "")
		draftMarked(t, update(t, a, a.alice, sess.String(), a.a.ID, a.restate(a.a, nil)), uuid.Nil, "")
	})
	t.Run("switch-on-unit-admin-narrowing-header", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.adminA, a.a1.ID.String())
		body := uaUnitBody("ua-a1", a.a.ID, uaDomains("pypi.org"), nil)
		draftMarked(t, update(t, a, a.adminA, sess.String(), a.a1.ID, body), sess, draftedByHeader)
	})
}

// A new unit has no id until the server gives it one, so its draft is the person's own unit session opened with
// no id, through the routes the console calls. A held create stores that session and marks its proposal row; a
// unit admin's new unit, applied directly, marks its write row. A session on an existing unit, or another
// person's new-unit session, marks neither.
func TestPG_AssistantProvenanceNewUnit(t *testing.T) {
	post := func(t *testing.T, a *assistantPGEnv, c *http.Cookie, header, body string) *httptest.ResponseRecorder {
		t.Helper()
		return doSSOHeader(t, a.srv, http.MethodPost, "/api/v1/governance/units", c, header, body)
	}
	held := func(t *testing.T, a *assistantPGEnv, header string) (types.GovernanceChange, map[string]any) {
		t.Helper()
		ch := a.pending(post(t, a, a.alice, header, profileBody(a.fresh("prov-new"), "pypi.org")))
		if ch.Op != "create" {
			t.Fatalf("the held change's op = %q, want create", ch.Op)
		}
		stored, err := a.pg.GetGovernanceChange(context.Background(), ch.ID)
		if err != nil {
			t.Fatalf("read the change: %v", err)
		}
		for _, ev := range a.audits("governance.change.propose") {
			if ev.Target == ch.ID.String() {
				row := map[string]any{}
				if err := json.Unmarshal(ev.Data, &row); err != nil {
					t.Fatalf("decode the row: %v", err)
				}
				return stored, row
			}
		}
		t.Fatalf("no governance.change.propose row on %s", ch.ID)
		return stored, nil
	}
	direct := func(t *testing.T, a *assistantPGEnv, header string) map[string]any {
		t.Helper()
		before := unitWriteCount(a)
		w := post(t, a, a.adminA, header, uaUnitBody(a.fresh("ua-new"), a.a.ID, map[string]any{}, nil))
		var body governanceUnitResponse
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Unit.ID == uuid.Nil {
			t.Fatalf("a unit admin's new unit = %d %s, want 201", w.Code, w.Body)
		}
		return unitWriteRow(t, a, body.Unit.ID, before)
	}
	t.Run("held-create-own-new-unit-session", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.alice, "")
		stored, row := held(t, a, sess.String())
		if stored.DraftedWithSession == nil || *stored.DraftedWithSession != sess {
			t.Errorf("the change stored session %v, want %s", stored.DraftedWithSession, sess)
		}
		draftMarked(t, row, sess, draftedByHeader)
	})
	t.Run("unit-admin-direct-create-own-new-unit-session", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.adminA, "")
		draftMarked(t, direct(t, a, sess.String()), sess, draftedByHeader)
	})
	t.Run("held-create-another-persons-new-unit-session", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.bob, "")
		stored, row := held(t, a, sess.String())
		if stored.DraftedWithSession != nil {
			t.Errorf("the change stored session %s, want none", stored.DraftedWithSession)
		}
		draftMarked(t, row, uuid.Nil, "")
	})
	t.Run("direct-create-another-persons-new-unit-session", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.adminA1, "")
		draftMarked(t, direct(t, a, sess.String()), uuid.Nil, "")
	})
	t.Run("direct-create-own-session-on-an-existing-unit", func(t *testing.T) {
		a := draftUnitEnv(t, true)
		sess := openUnitSession(t, a, a.adminA, a.a1.ID.String())
		draftMarked(t, direct(t, a, sess.String()), uuid.Nil, "")
	})
}

// A marked save is judged as the same save unmarked: the verdict, risk, holds and approvals needed are equal,
// on each of the four routes.
func TestPG_AssistantProvenanceEquality(t *testing.T) {
	t.Setenv(envGovernanceSecondHuman, "true")
	f := &draftFixture{presetFixture: newPresetFixture(t)}
	for _, r := range draftRoutes() {
		t.Run(r.name, func(t *testing.T) {
			saveAs := func(t *testing.T, mark bool) draftSaved {
				person := f.fresh("sub-eq")
				c := ssoSession(t, person, person+"@corp.example", r.role)
				key := r.prepare(t, f, person, c)
				header := ""
				if mark {
					header = f.seedSession(t, person, draftSession{kind: r.kind, key: draftSessionKey(r, key)}).String()
				}
				return r.save(t, f, c, header, key)
			}
			with, without := saveAs(t, true), saveAs(t, false)
			if with.audit["drafted_with_ai"] != true || without.audit["drafted_with_ai"] != nil {
				t.Fatalf("the marks are %v and %v, want one marked save and one unmarked", with.audit, without.audit)
			}
			if with.judged != without.judged {
				t.Errorf("a marked save was judged %q, the unmarked one %q", with.judged, without.judged)
			}
		})
	}
}

// A new template saved twice from one compose session: the create moves the session its header named onto the
// template it made, so the update that follows is marked with that session by its header, as it is with the session
// that takes over on that template (Try again). Another of the person's sessions, on a new template or another
// template, claims no update, and a session the server found without the header is not moved.
func TestPG_AssistantProvenanceNewTemplateSavedTwice(t *testing.T) {
	f := &draftFixture{presetFixture: newPresetFixture(t)}
	person := func(t *testing.T) (string, *http.Cookie) {
		t.Helper()
		p := f.fresh("sub-prov-twice")
		return p, ssoSession(t, p, p+"@corp.example", oidc.RoleUser)
	}
	create := func(t *testing.T, c *http.Cookie, header string) (string, map[string]any) {
		t.Helper()
		w := doSSOHeader(t, f.srv, http.MethodPost, "/api/v1/templates", c, header, templateSaveBody("person", "", f.fresh("prov-twice")))
		if w.Code != http.StatusCreated {
			t.Fatalf("create = %d %s, want 201", w.Code, w.Body)
		}
		id := decodeTemplate(t, w.Body.String()).ID.String()
		return id, f.auditData(t, "template.create", id)
	}
	update := func(t *testing.T, c *http.Cookie, header, id string) map[string]any {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"name": f.fresh("prov-twice"), "expected_revision": 1, "document": json.RawMessage(templateDocBody(templateIntentEgress))})
		w := doSSOHeader(t, f.srv, http.MethodPut, "/api/v1/templates/"+id, c, header, string(b))
		if w.Code != http.StatusOK {
			t.Fatalf("update = %d %s, want 200", w.Code, w.Body)
		}
		return f.auditData(t, "template.update", id)
	}
	keyOf := func(t *testing.T, principal string, session uuid.UUID) string {
		t.Helper()
		sess, err := f.pg.GetAssistantSession(context.Background(), session, principal)
		if err != nil {
			t.Fatalf("read the session: %v", err)
		}
		return sess.TargetKey
	}
	// A person has one live compose session, so Try again ends the session that saved before it opens the next one.
	end := func(t *testing.T, session uuid.UUID) {
		t.Helper()
		if _, err := f.pg.Pool.Exec(context.Background(), `UPDATE assistant_sessions SET state = 'ended', ended_at = now(), end_reason = 'person' WHERE id = $1`, session); err != nil {
			t.Fatalf("end the session: %v", err)
		}
	}
	t.Run("own-session-saves-twice", func(t *testing.T) {
		p, c := person(t)
		sess := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate})
		id, row := create(t, c, sess.String())
		draftWant(t, draftSaved{audit: row}, sess, draftedByHeader)
		if got := keyOf(t, p, sess); got != id {
			t.Errorf("the session's target key = %q, want the template %s", got, id)
		}
		draftWant(t, draftSaved{audit: update(t, c, sess.String(), id)}, sess, draftedByHeader)
	})
	t.Run("another-new-template-session-claims-no-update", func(t *testing.T) {
		p, c := person(t)
		// A person has one live compose session, so the other one, on a new template too, is an ended one.
		other := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate, endedAt: time.Now().Add(-3 * time.Hour)})
		sess := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate})
		id, _ := create(t, c, sess.String())
		draftWant(t, draftSaved{audit: update(t, c, other.String(), id)}, uuid.Nil, "")
		if got := keyOf(t, p, other); got != "" {
			t.Errorf("the other session's target key = %q, want none", got)
		}
	})
	// Try again after the first save opens the session that takes over on the template that save made: the update
	// names that session's own id. A session on another template names nothing (a new one: the subtest above).
	t.Run("the-session-that-takes-over-on-the-made-template", func(t *testing.T) {
		p, c := person(t)
		sess := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate})
		id, _ := create(t, c, sess.String())
		end(t, sess)
		next := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate, key: id})
		draftWant(t, draftSaved{audit: update(t, c, next.String(), id)}, next, draftedByHeader)
	})
	t.Run("a-session-on-another-template-names-nothing", func(t *testing.T) {
		p, c := person(t)
		sess := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate})
		id, _ := create(t, c, sess.String())
		end(t, sess)
		elsewhere := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate, key: uuid.NewString()})
		draftWant(t, draftSaved{audit: update(t, c, elsewhere.String(), id)}, uuid.Nil, "")
	})
	t.Run("a-session-found-without-the-header-is-not-moved", func(t *testing.T) {
		p, c := person(t)
		sess := f.seedSession(t, p, draftSession{kind: types.AssistantTargetTemplate, proposal: true, edit: true})
		_, row := create(t, c, "")
		draftWant(t, draftSaved{audit: row}, sess, draftedBySession)
		if got := keyOf(t, p, sess); got != "" {
			t.Errorf("the session's target key = %q, want none", got)
		}
	})
}
