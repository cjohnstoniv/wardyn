// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const lsURL = "https://lists.example.com/allow.txt"

func lsBodyAt(knob, url string, targets ...any) string {
	b, _ := json.Marshal(map[string]any{"kind": "https", "knob": knob, "url": url, "bindings": targets})
	return string(b)
}

func lsBoundary() map[string]any { return map[string]any{"target": "boundary"} }

// lockedBase is a standalone unit allowing domains, with a composed child below it holding childDomains. lock fixes
// allowed_domains on the base afterwards, so the child refuses any change to that knob.
func (e *lsEnv) lockedBase(name string, domains, childDomains []string) (base, child types.GovernanceUnit, lock func()) {
	e.t.Helper()
	base = e.seedProfile(name, domains...)
	child = e.seedComposed(name+"-child", base, types.CeilingOverlay{AllowedDomains: &childDomains})
	return base, child, func() {
		u := e.profile(base.ID)
		u.LockedKnobs = []string{"allowed_domains"}
		if _, err := e.pg.UpsertGovernanceUnit(context.Background(), u); err != nil {
			e.t.Fatal(err)
		}
	}
}

func overlayDomains(u types.GovernanceUnit) []string {
	if u.Overlay == nil || u.Overlay.AllowedDomains == nil {
		return nil
	}
	return *u.Overlay.AllowedDomains
}

func (e *lsEnv) boundary() types.Boundary {
	e.t.Helper()
	b, err := e.pg.GetBoundary(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func lsDomains(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

// (h) A composed unit's allowed knob and the boundary's denied knob, each bound by its own source, hold their lists,
// each with its write row naming the source and revision and its stamp; a hand change of the boundary's bound knob is
// 409 knob_source_bound.
func TestListSourceComposedAndBoundaryTargets(t *testing.T) {
	e := newLSEnv(t, false)
	base := e.seedProfile("ls-base", "a.example", "b.example", "pypi.org")
	composed := e.seedComposed("ls-composed", base, types.CeilingOverlay{AllowedDomains: &[]string{"pypi.org"}})
	e.files.bodies["https://lists.example.com/deny.txt"] = "x.example\n"
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(composed.ID))); w.Code != http.StatusOK {
		t.Fatalf("composed put = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/list-sources/corp-deny",
		lsBodyAt("denied_domains", "https://lists.example.com/deny.txt", lsBoundary())); w.Code != http.StatusOK {
		t.Fatalf("boundary put = %d %s", w.Code, w.Body)
	}
	allow, _ := e.source()
	deny, err := e.pg.GetEgressListSourceByName(context.Background(), "corp-deny")
	if err != nil {
		t.Fatal(err)
	}
	u := e.profile(composed.ID)
	if !slices.Equal(overlayDomains(u), []string{"a.example", "b.example"}) || u.ListStamps["allowed_domains"].Revision != allow.Revision {
		t.Fatalf("composed unit = %q %+v, want the list under its stamp", overlayDomains(u), u.ListStamps)
	}
	b := e.boundary()
	if !slices.Equal(lsDomains(b.Spec.DeniedDomains), []string{"x.example"}) || b.ListStamps["denied_domains"].SourceID != deny.ID {
		t.Fatalf("boundary = %q %+v, want the denied list under its stamp", lsDomains(b.Spec.DeniedDomains), b.ListStamps)
	}
	if rows := e.listRows(); len(rows) != 1 || rows[0].Data["list_source"] != "corp-allow" {
		t.Fatalf("unit rows = %+v, want one naming corp-allow", rows)
	}
	var brow []egcRow
	for _, r := range e.rows(boundaryWriteAction) {
		if r.Data["list_source"] == "corp-deny" && r.Data["list_revision"] == deny.Revision {
			brow = append(brow, r)
		}
	}
	if len(brow) != 1 {
		t.Fatalf("boundary rows naming the source = %d, want 1", len(brow))
	}
	hand := `{"mode":"no_limits","spec":{"denied_domains":["y.example"]},"limits":{}}`
	lsWantReason(t, "hand change of the boundary's bound knob", e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", hand),
		http.StatusConflict, reasonKnobSourceBound)
}

// (h2) A create whose list one of its two targets refuses writes neither: every target is built before any write.
func TestListSourceOneTargetRefusesTheCreate(t *testing.T) {
	e := newLSEnv(t, false)
	_, child, lock := e.lockedBase("ls-locked", []string{"a.example", "b.example", "c.example"}, []string{"c.example"})
	lock()
	lsWantReason(t, "a refused target", e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(child.ID))),
		http.StatusUnprocessableEntity, reasonListSourceFetchFailed)
	if _, ok := e.source(); ok || len(e.listRows()) != 0 {
		t.Fatal("a refused create stored a source or wrote a target")
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"pypi.org"}) || len(u.ListStamps) != 0 {
		t.Fatalf("the target that built = %q %+v, want it untouched", u.Ceiling.AllowedDomains, u.ListStamps)
	}
}

// (i) A refresh whose new list the later of two targets refuses (a lock above it) changes neither target nor the
// source's content and records target_refused once; the earlier target's build does not leak into the failure's
// plan, so the failure commits on its first attempt. Old code: the failure plan hashed the earlier target's build,
// every commit found the state moved, and the refresh returned an error with no status recorded.
func TestListSourceRefreshTargetRefused(t *testing.T) {
	e := newLSEnv(t, false)
	_, child, lock := e.lockedBase("ls-locked", []string{"a.example", "b.example", "c.example"}, []string{"c.example"})
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(child.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	lock()
	e.files.bodies[lsURL] = "a.example\nc.example\n"
	writes := 0
	e.srv.cfg.Store = overPG(lsCountStore{PG: e.served, n: &writes})
	if err := e.srv.refreshListSource(context.Background(), src); err != nil {
		t.Fatalf("refresh = %v, want the failure recorded", err)
	}
	got, _ := e.source()
	if got.Revision != src.Revision || !strings.HasPrefix(got.LastError, "target_refused") || got.FailingSince == nil {
		t.Fatalf("source = rev %s, error %q; want the old revision and target_refused", got.Revision, got.LastError)
	}
	if rows := e.rows(listSourceRefreshAction); len(rows) != 1 || rows[0].Data["outcome"] != "failing" {
		t.Fatalf("refresh rows = %+v, want one failing row", rows)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("earlier target = %q, want it unchanged", u.Ceiling.AllowedDomains)
	}
	if u := e.profile(child.ID); !slices.Equal(overlayDomains(u), []string{"a.example", "b.example"}) {
		t.Fatalf("refused target = %q, want it unchanged", overlayDomains(u))
	}
	if writes != 1 {
		t.Fatalf("governance transactions = %d, want the failure committed on its first attempt", writes)
	}
	e.files.bodies[lsURL] = "a.example\nb.example\n"
	if err := e.srv.refreshListSource(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	if rows := e.rows(listSourceRefreshAction); len(rows) != 2 || rows[1].Data["recovered"] != true {
		t.Fatalf("refresh rows = %+v, want a recovery row", rows)
	}
}

// (i2) A refresh that read the source before an edit replaced its location and bindings is dropped, whether its
// delayed fetch returns the old list or fails: the edit's list stays on every target and no refresh row is written.
func TestListSourceRefreshAcrossAnEdit(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	before, _ := e.source()
	other := e.seedProfile("ls-other", "pypi.org")
	e.files.bodies["https://lists.example.com/b.txt"] = "c.example\n"
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBodyAt("allowed_domains", "https://lists.example.com/b.txt", lsUnit(other.ID))); w.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", w.Code, w.Body)
	}
	edited, _ := e.source()
	for _, fail := range []bool{false, true} {
		if fail {
			e.files.fail[lsURL] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
		}
		if err := e.srv.refreshListSource(context.Background(), before); err != nil {
			t.Fatal(err)
		}
		got, _ := e.source()
		if got.Generation != edited.Generation || got.Revision != edited.Revision || got.FailingSince != nil || !got.LastAttemptAt.Equal(edited.LastAttemptAt) {
			t.Fatalf("fail=%v: source = %+v, want the edit's", fail, got)
		}
		if u := e.profile(other.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
			t.Fatalf("fail=%v: edited target = %q", fail, u.Ceiling.AllowedDomains)
		}
		if n := len(e.rows(listSourceRefreshAction)); n != 0 {
			t.Fatalf("fail=%v: %d refresh rows, want none", fail, n)
		}
	}
}

// (i3) A source deleted and re-created under its name: a refresh that read the old one is dropped, and a held
// approval that fetched against the old one is refused 409 source_changed even though the new one's generation
// matches. Old code: the fence compared presence and generation only, so the approval applied.
func TestListSourceDeleteAndRecreateIsFenced(t *testing.T) {
	e := newLSEnv(t, true)
	if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	old, _ := e.source()
	recreate := func() {
		if w := e.admin(http.MethodDelete, lsPath, ""); w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body)
		}
		if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
			t.Fatalf("re-create = %d %s", w.Code, w.Body)
		}
	}
	recreate()
	fresh, _ := e.source()
	if fresh.ID == old.ID || fresh.Generation != old.Generation {
		t.Fatalf("re-created = %+v, want a new id at the same generation", fresh)
	}
	e.files.bodies[lsURL] = "z.example\n"
	if err := e.srv.refreshListSource(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.Revision != fresh.Revision || len(e.rows(listSourceRefreshAction)) != 0 {
		t.Fatalf("an old refresh changed the new source: %+v", got)
	}
	e.files.bodies[lsURL] = "a.example\nb.example\n"
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(e.seedProfile("ls-two", "pypi.org").ID))))
	hook := func() { recreate() }
	e.srv.cfg.Store = overPG(lsDryHookStore{PG: e.served, hook: &hook})
	lsWantReason(t, "approval across a re-create", e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", ""),
		http.StatusConflict, reasonListSourceFetchFailed)
	if got, _ := e.pg.GetGovernanceChange(context.Background(), ch.ID); got.State != types.GovernanceChangePending {
		t.Fatalf("change = %s, want pending", got.State)
	}
}

// A held write whose definition was stale at the approval's precheck fetched nothing. If the stored state matches
// its base again by the time it is planned, it is refused 409 source_changed with no fetch, never applied with a
// list nobody fetched. Old code: the plan was built from the empty list and applied.
func TestListSourceHeldApprovalNeverFetched(t *testing.T) {
	e := newLSEnv(t, true)
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
	if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("direct put = %d %s", w.Code, w.Body)
	}
	calls := e.files.calls
	hook := func() {
		if w := e.admin(http.MethodDelete, lsPath, ""); w.Code != http.StatusNoContent {
			t.Fatalf("delete = %d %s", w.Code, w.Body)
		}
	}
	e.srv.cfg.Store = overPG(lsDryHookStore{PG: e.served, hook: &hook})
	lsWantReason(t, "never fetched", e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", ""),
		http.StatusConflict, reasonListSourceFetchFailed)
	if e.files.calls != calls {
		t.Fatalf("the approval fetched %d times, want none", e.files.calls-calls)
	}
	if _, ok := e.source(); ok {
		t.Fatal("a never-fetched approval stored a source")
	}
	if got, _ := e.pg.GetGovernanceChange(context.Background(), ch.ID); got.State != types.GovernanceChangePending {
		t.Fatalf("change = %s, want pending", got.State)
	}
}

// lsDryHookStore runs *hook once, right after the next unlocked governance read returns: in an approval, the
// precheck's read, so the hook lands between what the approval fetched against and what it plans on.
// lsCountStore counts the governance write transactions begun.
type lsCountStore struct {
	PG store.PG
	n  *int
}

func (s lsCountStore) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	*s.n++
	return s.PG.WriteGovernance(ctx, fn)
}

type lsDryHookStore struct {
	PG   store.PG
	hook *func()
}

func (s lsDryHookStore) DryRunGovernance(ctx context.Context, fn func(store.Querier) error) error {
	err := s.PG.DryRunGovernance(ctx, fn)
	if f := *s.hook; f != nil {
		*s.hook = nil
		f()
	}
	return err
}

// (k) A unit admin's hand change of a bound knob is 409 knob_source_bound; a held unit change proposed before the
// binding is refused at apply and the bound list stays; and every list-source route is 403 for a unit admin, who
// sees list_bindings without a location on their own unit. The binding writes the unit row, so the held change's
// base no longer matches: apply refuses it as stale before its bound-knob check, and either refusal is a 409 that
// leaves the list.
func TestListSourceUnitAdmin(t *testing.T) {
	files := &lsFiles{bodies: map[string]string{lsURL: "pypi.org\ngithub.com\n"}, fail: map[string]error{}}
	e := newUnitAdminEnv(t, true, func(c *Config) {
		c.RunnerAuditPrepare = egcIdentityPrepare
		c.ListSourceFetch = files.fetch
	})
	// A widening within ua-a's walls: a unit admin's narrowing applies directly (TestUnitAdminNarrowingDirect).
	held := e.pending(e.call(e.adminA1, http.MethodPut, "/api/v1/governance/units/"+e.a1.ID.String(),
		e.restate(e.a1, map[string]any{"overlay": uaDomains("pypi.org", "github.com", "npmjs.org")})))
	if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.a1.ID))); w.Code != http.StatusOK {
		t.Fatalf("bind = %d %s", w.Code, w.Body)
	}
	unitPath := "/api/v1/governance/units/" + e.a1.ID.String()
	t.Setenv(envGovernanceSecondHuman, "false")
	lsWantReason(t, "unit admin hand change", e.call(e.adminA1, http.MethodPut, unitPath, e.restate(e.a1, map[string]any{"overlay": uaDomains("github.com")})),
		http.StatusConflict, reasonKnobSourceBound)
	t.Setenv(envGovernanceSecondHuman, "true")
	w := e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+held.ID.String()+"/approve", "")
	var refusal struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &refusal)
	if w.Code != http.StatusConflict || (refusal.Reason != reasonKnobSourceBound && refusal.Reason != reasonGovernanceChangeStale) {
		t.Fatalf("held unit change at apply = %d %s, want 409 knob_source_bound or governance_change_stale", w.Code, w.Body)
	}
	if u := e.profile(e.a1.ID); !slices.Equal(overlayDomains(u), []string{"github.com", "pypi.org"}) {
		t.Fatalf("bound unit after the held change = %q, want the list", overlayDomains(u))
	}
	for _, rt := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/governance/list-sources", ""},
		{http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.a1.ID))},
		{http.MethodDelete, lsPath, ""},
		{http.MethodPost, lsPath + "/credentials", `{}`},
		{http.MethodPut, lsPath + "/credential", `{}`},
		{http.MethodDelete, lsPath + "/credentials/" + e.a1.ID.String(), ""},
	} {
		if w := e.call(e.adminA1, rt.method, rt.path, rt.body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s by a unit admin = %d, want 403", rt.method, rt.path, w.Code)
		}
	}
	v, raw := e.view(e.adminA1, e.a1.ID)
	if len(v.ListBindings) != 1 || strings.Contains(raw, "lists.example.com") {
		t.Fatalf("unit admin's list_bindings = %+v, want one without the location", v.ListBindings)
	}
}

// (l) A binding to a pass-through unit is refused 400 list_source_invalid before any fetch. The unit is stored as
// a pass-through row is: composed, with an empty overlay (the store keeps a row with no overlay as own_walls).
func TestListSourcePassThroughBindingRefused(t *testing.T) {
	e := newLSEnv(t, false)
	pt, err := e.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{
		Name: "ls-pass", CreatedBy: "seed", ParentID: &e.unit.ID, Mode: types.UnitModePassThrough, Overlay: &types.CeilingOverlay{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if pt.Mode != types.UnitModePassThrough {
		t.Fatalf("seeded unit mode = %q, want %q", pt.Mode, types.UnitModePassThrough)
	}
	lsWantReason(t, "pass-through unit", e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(pt.ID))),
		http.StatusBadRequest, reasonListSourceInvalid)
	if e.files.calls != 0 {
		t.Fatalf("the refused write fetched %d times, want none", e.files.calls)
	}
}

// (l2) A held write whose unit turned pass-through after the proposal is refused at approval as the plan refuses it,
// 400 list_source_invalid, before any fetch; the change stays pending and no source is stored.
func TestListSourceHeldApprovalPassThroughBindingRefused(t *testing.T) {
	e := newLSEnv(t, true)
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
	parent := e.seedProfile("ls-parent", "pypi.org")
	pt, err := e.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{
		ID: e.unit.ID, Name: e.unit.Name, CreatedBy: "seed", ParentID: &parent.ID, Mode: types.UnitModePassThrough, Overlay: &types.CeilingOverlay{},
	})
	if err != nil || pt.Mode != types.UnitModePassThrough {
		t.Fatalf("unit turned pass-through = %q (%v), want %q", pt.Mode, err, types.UnitModePassThrough)
	}
	e.files.calls = 0
	lsWantReason(t, "approval of a pass-through binding", e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", ""),
		http.StatusBadRequest, reasonListSourceInvalid)
	if e.files.calls != 0 {
		t.Fatalf("the refused approval fetched %d times, want none", e.files.calls)
	}
	if _, ok := e.source(); ok {
		t.Fatal("a refused approval stored a source")
	}
	if got, _ := e.pg.GetGovernanceChange(context.Background(), ch.ID); got.State != types.GovernanceChangePending {
		t.Fatalf("change = %s, want pending", got.State)
	}
}

// WU3.11 shrink: units A and B to B only unbinds A (its values kept, its stamp gone, one binding_removed row, its
// knob editable by hand); the next new revision changes B and not A.
func TestListSourceBindingShrink(t *testing.T) {
	e := newLSEnv(t, false)
	b := e.seedProfile("ls-b", "pypi.org")
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(b.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(b.ID))); w.Code != http.StatusOK {
		t.Fatalf("shrink = %d %s", w.Code, w.Body)
	}
	a := e.profile(e.unit.ID)
	if len(a.ListStamps) != 0 || !slices.Equal(a.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("A after the shrink = %q %+v, want its values and no stamp", a.Ceiling.AllowedDomains, a.ListStamps)
	}
	if rows := e.rows(listSourceUnbindAction); len(rows) != 1 || rows[0].Data["cause"] != "binding_removed" {
		t.Fatalf("unbind rows = %+v", rows)
	}
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+e.unit.ID.String(), profileBody("ls-unit", "q.example")); w.Code != http.StatusOK {
		t.Fatalf("hand write of A = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	e.files.bodies[lsURL] = "c.example\n"
	if err := e.srv.refreshListSource(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if u := e.profile(b.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
		t.Fatalf("B = %q, want the new revision", u.Ceiling.AllowedDomains)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"q.example"}) {
		t.Fatalf("A = %q, want its hand value", u.Ceiling.AllowedDomains)
	}
}

// (t) A boundary PUT built while the boundary held revision 1 of a bound list, whose transaction runs after a
// refresh committed revision 2: without If-Match it is 409 knob_source_bound, with the old If-Match 412, and either
// way the boundary keeps revision 2 under its stamp. The same PUT built from a fresh GET succeeds and keeps the stamp.
func TestListSourceBoundaryPutAgainstARefresh(t *testing.T) {
	e := newLSEnv(t, false)
	e.files.bodies["https://lists.example.com/deny.txt"] = "x.example\n"
	deny := "/api/v1/governance/list-sources/corp-deny"
	if w := e.call(e.alice, http.MethodPut, deny, lsBodyAt("denied_domains", "https://lists.example.com/deny.txt", lsBoundary())); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	body := func(denied ...string) string {
		b, _ := json.Marshal(map[string]any{"mode": "no_limits", "spec": map[string]any{"denied_domains": denied},
			"limits": map[string]any{"max_end_ahead_sec": 7200}})
		return string(b)
	}
	revision := 1
	var hook func()
	e.srv.cfg.Store = overPG(beforeWriteGovernanceStore{PG: e.served, hook: &hook})
	refresh := func() {
		revision++
		e.files.bodies["https://lists.example.com/deny.txt"] = strings.Repeat("r", revision) + ".example\n"
		src, err := e.pg.GetEgressListSourceByName(context.Background(), "corp-deny")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.srv.refreshListSource(context.Background(), src); err != nil {
			t.Fatal(err)
		}
	}
	keeps := func(what string) {
		t.Helper()
		src, _ := e.pg.GetEgressListSourceByName(context.Background(), "corp-deny")
		b := e.boundary()
		if want := strings.Repeat("r", revision) + ".example"; !slices.Equal(lsDomains(b.Spec.DeniedDomains), []string{want}) ||
			b.ListStamps["denied_domains"].Revision != src.Revision {
			t.Fatalf("%s: boundary = %q %+v, want %s under the source's stamp", what, lsDomains(b.Spec.DeniedDomains), b.ListStamps, want)
		}
	}
	hook = refresh
	lsWantReason(t, "stale PUT, no If-Match", e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", body("x.example")),
		http.StatusConflict, reasonKnobSourceBound)
	keeps("no If-Match")
	get := e.call(e.alice, http.MethodGet, "/api/v1/governance/boundary", "")
	etag, stale := get.Header().Get("ETag"), body(strings.Repeat("r", revision)+".example")
	hook = refresh
	r := httptest.NewRequest(http.MethodPut, "/api/v1/governance/boundary", strings.NewReader(stale))
	r.AddCookie(e.alice)
	r.Header.Set("If-Match", etag)
	w := httptest.NewRecorder()
	panicFails(t, e.srv.Handler()).ServeHTTP(w, r)
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match = %d %s, want 412", w.Code, w.Body)
	}
	keeps("old If-Match")
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", body(strings.Repeat("r", revision)+".example")); w.Code != http.StatusOK {
		t.Fatalf("fresh PUT = %d %s, want 200", w.Code, w.Body)
	}
	keeps("fresh PUT")
}

// The refresher's tick refreshes only the sources whose interval has passed; a fetch failure is that source's
// status and no tick error.
func TestListSourceRefreshTick(t *testing.T) {
	e := newLSEnv(t, false)
	other := e.seedProfile("ls-other", "pypi.org")
	e.files.bodies["https://lists.example.com/b.txt"] = "c.example\n"
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/list-sources/not-due",
		lsBodyAt("allowed_domains", "https://lists.example.com/b.txt", lsUnit(other.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `UPDATE egress_list_sources SET last_attempt_at = now() - interval '2 hours' WHERE name = 'corp-allow'`); err != nil {
		t.Fatal(err)
	}
	e.files.fail[lsURL] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
	calls := e.files.calls
	n, err := e.srv.RefreshListSources(ctx)
	if err != nil || n != 1 || e.files.calls != calls+1 {
		t.Fatalf("tick = %d, %v, %d fetches; want the one due source, no error", n, err, e.files.calls-calls)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassFetchStatus {
		t.Fatalf("due source = %q, want its failure recorded", got.LastError)
	}
	if n, err := e.srv.RefreshListSources(ctx); err != nil || n != 0 {
		t.Fatalf("second tick = %d, %v; want nothing due", n, err)
	}
}

// (m) A github source is refused fetch_denied_host when the boundary denies the GitHub API host, before the App
// is asked for anything; with the host allowed, the same write reads the file once.
func TestListSourceGitHubDeniedAPIHost(t *testing.T) {
	e := newLSEnv(t, false)
	gh := &broker.FakeGitHubMinter{RootFiles: []broker.File{{Name: "lists/allow.txt", Text: "a.example\n"}}}
	e.srv.cfg.ListSourceFetch = nil
	e.srv.cfg.GitHubListFiles = gh
	b, _ := json.Marshal(map[string]any{"kind": "github", "knob": "allowed_domains", "repo": "acme/lists",
		"path": "lists/allow.txt", "bindings": []any{lsUnit(e.unit.ID)}})
	boundary := func(host string) {
		t.Helper()
		body := `{"mode":"no_limits","spec":{"denied_domains":["` + host + `"]},"limits":{}}`
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", body); w.Code != http.StatusOK {
			t.Fatalf("boundary denying %s = %d %s", host, w.Code, w.Body)
		}
	}
	boundary(broker.GitHubAPIHost)
	w := e.call(e.alice, http.MethodPut, lsPath, string(b))
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonListSourceFetchFailed ||
		!strings.Contains(w.Body.String(), egresslist.ClassFetchDeniedHost) {
		t.Fatalf("source write with the API host denied = %d %s; want 422 naming %s", w.Code, w.Body, egresslist.ClassFetchDeniedHost)
	}
	if len(gh.LastReadRepos) != 0 || gh.Calls != 0 {
		t.Fatalf("the App was asked for %d reads and %d mints with its API host denied", len(gh.LastReadRepos), gh.Calls)
	}
	boundary("other.example")
	if w := e.call(e.alice, http.MethodPut, lsPath, string(b)); w.Code != http.StatusOK || len(gh.LastReadRepos) != 1 {
		t.Fatalf("source write with the API host allowed = %d %s, %d reads; want 200 and one read", w.Code, w.Body, len(gh.LastReadRepos))
	}
}

// A GitHub answer over the client's cap, on the way to the file (the installation lookup, the token, the
// repository), fails the fetch as fetch_too_large, as a file over the list cap does, not as fetch_failed.
func TestListSourceGitHubAnswerTooLargeIsFetchTooLarge(t *testing.T) {
	e := newLSEnv(t, false)
	e.srv.cfg.ListSourceFetch = nil
	e.srv.cfg.GitHubListFiles = &broker.FakeGitHubMinter{RootFilesErr: fmt.Errorf("read: %w", broker.ErrGitHubAnswerTooLarge)}
	b, _ := json.Marshal(map[string]any{"kind": "github", "knob": "allowed_domains", "repo": "acme/lists",
		"path": "lists/allow.txt", "bindings": []any{lsUnit(e.unit.ID)}})
	w := e.call(e.alice, http.MethodPut, lsPath, string(b))
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonListSourceFetchFailed ||
		!strings.Contains(w.Body.String(), egresslist.ClassFetchTooLarge) {
		t.Fatalf("source write whose GitHub answer is over the cap = %d %s; want 422 naming %s", w.Code, w.Body, egresslist.ClassFetchTooLarge)
	}
}
