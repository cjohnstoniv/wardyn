// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The written reason for a wildcard or shared-host allowlist entry of a unit or the boundary
// (internal/egressreason), on the PG store: the write rule, held changes at proposal and at approval, the
// boundary's ETag and changed paths, and the stored column.

const (
	drWild   = "*.example.com"
	drNarrow = "api.example.com"
)

// drUnitBody is a standalone unit write. reasons nil omits domain_reasons; any other map, {} included, is sent.
func drUnitBody(name string, domains []string, reasons map[string]string) string {
	m := map[string]any{"name": name, "ceiling": map[string]any{"allowed_domains": domains, "min_confinement_class": "CC2"}}
	if reasons != nil {
		m["domain_reasons"] = reasons
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// drComposedBody is a composed unit write on parent, with the overlay allowlist domains.
func drComposedBody(name string, parent uuid.UUID, domains []string, reasons map[string]string) string {
	m := map[string]any{"name": name, "parent_id": parent, "overlay": map[string]any{"allowed_domains": domains}}
	if reasons != nil {
		m["domain_reasons"] = reasons
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// drBoundaryBody is a no_limits boundary write with the allowlist domains and the run-limit maximum end (none
// when 0).
func drBoundaryBody(domains []string, reasons map[string]string, end int) string {
	limits := map[string]any{}
	if end > 0 {
		limits["max_end_ahead_sec"] = end
	}
	m := map[string]any{"mode": "no_limits", "spec": map[string]any{"allowed_domains": domains}, "limits": limits}
	if reasons != nil {
		m["domain_reasons"] = reasons
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// drSeedBase stores a standalone base for composed units, its wildcard with a reason.
func drSeedBase(t *testing.T, e *govEnv) types.GovernanceUnit {
	t.Helper()
	p, err := e.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{Name: "dr-base", CreatedBy: "seed",
		Ceiling:       types.RunPolicySpec{AllowedDomains: []string{drWild, drNarrow, "files.example", "other.example"}, MinConfinementClass: types.CC2},
		DomainReasons: map[string]string{drWild: "base reason"}})
	if err != nil {
		t.Fatalf("seed base: %v", err)
	}
	return p
}

// drSeedUnit stores a unit with domains and reasons: standalone, or composed on base when base is not nil.
func drSeedUnit(t *testing.T, e *govEnv, name string, base *uuid.UUID, domains []string, reasons map[string]string) types.GovernanceUnit {
	t.Helper()
	u := types.GovernanceUnit{Name: name, CreatedBy: "seed", DomainReasons: reasons}
	if base != nil {
		d := slices.Clone(domains)
		u.ParentID, u.Overlay = base, &types.CeilingOverlay{AllowedDomains: &d}
	} else {
		u.Ceiling = types.RunPolicySpec{AllowedDomains: domains, MinConfinementClass: types.CC2}
	}
	p, err := e.pg.UpsertGovernanceUnit(context.Background(), u)
	if err != nil {
		t.Fatalf("seed unit %q: %v", name, err)
	}
	return p
}

// drUnitColumn is the unit's stored domain_reasons column.
func drUnitColumn(t *testing.T, e *govEnv, id uuid.UUID) map[string]string {
	t.Helper()
	var raw []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT domain_reasons FROM governance_units WHERE id = $1`, id).Scan(&raw); err != nil {
		t.Fatalf("read unit reasons: %v", err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode unit reasons %s: %v", raw, err)
	}
	return m
}

// drBoundaryColumn is the boundary's stored domain_reasons column.
func drBoundaryColumn(t *testing.T, e *govEnv) map[string]string {
	t.Helper()
	var raw []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT domain_reasons FROM governance_boundary WHERE singleton`).Scan(&raw); err != nil {
		t.Fatalf("read boundary reasons: %v", err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode boundary reasons %s: %v", raw, err)
	}
	return m
}

// drServedUnit is the unit as GET /governance serves it to a security admin.
func drServedUnit(t *testing.T, e *govEnv, id uuid.UUID) types.GovernanceUnit {
	t.Helper()
	w := e.call(e.alice, http.MethodGet, "/api/v1/governance", "")
	var body struct {
		Units []types.GovernanceUnit `json:"units"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("GET /governance = %d %s", w.Code, w.Body)
	}
	for _, u := range body.Units {
		if u.ID == id {
			return u
		}
	}
	t.Fatalf("GET /governance has no unit %s", id)
	return types.GovernanceUnit{}
}

// drServedBoundary is the boundary and its ETag as GET /governance/boundary serves them.
func drServedBoundary(t *testing.T, e *govEnv) (types.Boundary, string) {
	t.Helper()
	w := e.call(e.alice, http.MethodGet, "/api/v1/governance/boundary", "")
	var b types.Boundary
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &b) != nil {
		t.Fatalf("GET boundary = %d %s", w.Code, w.Body)
	}
	return b, w.Header().Get("ETag")
}

// drPutIfMatch is PUT /governance/boundary as c with an If-Match header.
func drPutIfMatch(t *testing.T, srv *Server, c *http.Cookie, body, etag string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPut, "/api/v1/governance/boundary", strings.NewReader(body))
	r.Header.Set("If-Match", etag)
	r.AddCookie(c)
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	return w
}

// drAuditReasons is the domain_reasons and domain_reasons_removed of a governance write row.
func drAuditReasons(t *testing.T, ev types.AuditEvent) (map[string]string, []string, bool) {
	t.Helper()
	var d struct {
		Reasons map[string]string `json:"domain_reasons"`
		Removed []string          `json:"domain_reasons_removed"`
		Changed []string          `json:"changed"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatalf("audit data %s: %v", ev.Data, err)
	}
	reasonPath := slices.ContainsFunc(d.Changed, func(p string) bool { return strings.HasPrefix(p, "domain_reasons") })
	return d.Reasons, d.Removed, reasonPath
}

func drWantRefusal(t *testing.T, what string, w *httptest.ResponseRecorder, status int, reason string) {
	t.Helper()
	if w.Code != status || wireReason(t, w) != reason {
		t.Errorf("%s = %d %s, want %d %s", what, w.Code, w.Body, status, reason)
	}
}

// TestDomainReasonsUnitWrites (CHECK e, g): a new wildcard needs a reason on a standalone and a composed unit; with
// one it is stored, served by GET and kept by a GET-then-PUT, and the audit row names only a changed reason. The
// old code stores the wildcard with no reason (no 400) and has no column to read.
func TestDomainReasonsUnitWrites(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	base := drSeedBase(t, e)
	bodies := map[string]func(name string, domains []string, reasons map[string]string) string{
		"standalone": drUnitBody,
		"composed": func(name string, domains []string, reasons map[string]string) string {
			return drComposedBody(name, base.ID, domains, reasons)
		},
	}
	for kind, body := range bodies {
		name := "dr-" + kind
		drWantRefusal(t, kind+" create without a reason", e.call(e.alice, http.MethodPost, "/api/v1/governance/units",
			body(name, []string{drNarrow, drWild}, nil)), http.StatusBadRequest, reasonDomainReasonRequired)
		w := e.call(e.alice, http.MethodPost, "/api/v1/governance/units", body(name, []string{drNarrow, drWild}, map[string]string{drWild: "mirrors"}))
		var created struct {
			Unit types.GovernanceUnit `json:"unit"`
		}
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
			t.Fatalf("%s create with a reason = %d %s, want 201", kind, w.Code, w.Body)
		}
		id := created.Unit.ID
		want := map[string]string{drWild: "mirrors"}
		if got := drUnitColumn(t, e, id); !maps.Equal(got, want) {
			t.Errorf("%s stored reasons = %v, want %v", kind, got, want)
		}
		served := drServedUnit(t, e, id)
		if !maps.Equal(served.DomainReasons, want) {
			t.Errorf("%s GET /governance reasons = %v, want %v", kind, served.DomainReasons, want)
		}
		// GET then PUT: the served fields sent back unchanged keep the reason.
		round := map[string]any{"name": served.Name, "domain_reasons": served.DomainReasons}
		if served.Overlay != nil {
			round["parent_id"], round["overlay"] = served.ParentID, served.Overlay
		} else {
			round["ceiling"], round["limits"] = served.Ceiling, served.Limits
		}
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+id.String(), string(mustJSON(round))); w.Code != http.StatusOK {
			t.Fatalf("%s GET-then-PUT = %d %s, want 200", kind, w.Code, w.Body)
		}
		if got := drUnitColumn(t, e, id); !maps.Equal(got, want) {
			t.Errorf("%s reasons after the round trip = %v, want %v", kind, got, want)
		}
		var rows []types.AuditEvent
		for _, ev := range e.audits("governance.unit.write") {
			if ev.Target == id.String() {
				rows = append(rows, ev)
			}
		}
		if len(rows) != 2 {
			t.Fatalf("%s: %d governance.unit.write rows, want 2", kind, len(rows))
		}
		if got, _, _ := drAuditReasons(t, rows[0]); !maps.Equal(got, want) {
			t.Errorf("%s create row domain_reasons = %v, want %v", kind, got, want)
		}
		if got, removed, _ := drAuditReasons(t, rows[1]); got != nil || removed != nil {
			t.Errorf("%s unchanged round trip row = %v / %v, want neither key", kind, got, removed)
		}
	}
}

// TestDomainReasonsUnitHeld (CHECK e): with the second human on, a held write adding a wildcard with no reason is
// refused at proposal; a held narrow entry that a restart made a shared host is refused at approval and the unit is
// unchanged; the dry run previews the 400; and a reason-only edit of a kept wildcard applies directly. The old code
// holds the first, applies the second, previews no refusal and holds the last.
func TestDomainReasonsUnitHeld(t *testing.T) {
	e := newGovEnv(t)
	u := drSeedUnit(t, e, "dr-held", nil, []string{drNarrow, drWild}, map[string]string{drWild: "kept"})
	path := "/api/v1/governance/units/" + u.ID.String()

	drWantRefusal(t, "held new wildcard without a reason", e.call(e.alice, http.MethodPut, path,
		drUnitBody(u.Name, []string{drNarrow, drWild, "*.other.example"}, nil)), http.StatusBadRequest, reasonDomainReasonRequired)
	if n := e.pendingCount(); n != 0 {
		t.Fatalf("%d pending changes after a refused proposal, want 0", n)
	}

	dry := map[string]any{"target": "unit", "id": u.ID, "name": u.Name,
		"ceiling": map[string]any{"allowed_domains": []string{drWild, "*.other.example"}, "min_confinement_class": "CC2"}}
	drWantRefusal(t, "dry run of a write missing a reason", e.call(e.alice, http.MethodPost, "/api/v1/governance/dry-run", string(mustJSON(dry))),
		http.StatusBadRequest, reasonDomainReasonRequired)

	// Apply time: proposed with no patterns, approved after a restart that makes files.example a shared host.
	ch := e.pending(e.call(e.alice, http.MethodPut, path, drUnitBody(u.Name, []string{drNarrow, drWild, "files.example"}, nil)))
	restarted := e.otherServer(func(c *Config) { c.EgressReasonPatterns = []string{"files.example"} })
	drWantRefusal(t, "approval after the restart", doSSO(t, restarted, http.MethodPost, approvePath(ch.ID), e.bob, ""),
		http.StatusBadRequest, reasonDomainReasonRequired)
	if got := e.profile(u.ID); slices.Contains(got.Ceiling.AllowedDomains, "files.example") {
		t.Errorf("the refused approval changed the unit: %v", got.Ceiling.AllowedDomains)
	}

	// A reason-only edit applies without a second human (another unit: the refused change still holds this one).
	v := drSeedUnit(t, e, "dr-reason-only", nil, []string{drNarrow, drWild}, map[string]string{drWild: "kept"})
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+v.ID.String(),
		drUnitBody(v.Name, []string{drNarrow, drWild}, map[string]string{drWild: "new text"})); w.Code != http.StatusOK {
		t.Fatalf("reason-only edit = %d %s, want 200 (applied directly)", w.Code, w.Body)
	}
	if got := drUnitColumn(t, e, v.ID); got[drWild] != "new text" {
		t.Errorf("reasons after the reason-only edit = %v", got)
	}
}

// TestDomainReasonsHeldOmittedMapKeeps (CHECK f, M1): a held change that changes another field and omits
// domain_reasons keeps the stored map at approval, for the boundary, a standalone unit and a composed unit, and so
// does a held payload with no domain_reasons key written straight to the store (one proposed before reasons). An
// apply that hands nil to the store stores {} and fails each.
func TestDomainReasonsHeldOmittedMapKeeps(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	stored := map[string]string{drWild: "wild reason", drNarrow: "narrow reason"}
	base := drSeedBase(t, e)
	standalone := drSeedUnit(t, e, "dr-omit-standalone", nil, []string{drWild, drNarrow}, stored)
	composed := drSeedUnit(t, e, "dr-omit-composed", &base.ID, []string{drWild, drNarrow}, stored)
	allowed := []string{drWild, drNarrow}
	if _, err := e.pg.PutBoundary(ctx, types.BoundaryWrite{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{AllowedDomains: &allowed},
		DomainReasons: &stored}, "seed"); err != nil {
		t.Fatal(err)
	}
	approve := func(what string, ch types.GovernanceChange) {
		t.Helper()
		if w := e.call(e.bob, http.MethodPost, approvePath(ch.ID), ""); w.Code != http.StatusOK {
			t.Fatalf("%s: approve = %d %s", what, w.Code, w.Body)
		}
	}

	ch := e.pending(e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody(allowed, nil, 7200)))
	approve("boundary", ch)
	if got := drBoundaryColumn(t, e); !maps.Equal(got, stored) {
		t.Errorf("boundary reasons after a held limits change = %v, want %v", got, stored)
	}
	if b, _ := drServedBoundary(t, e); !maps.Equal(b.DomainReasons, stored) || b.Limits.MaxEndAheadSec == nil || *b.Limits.MaxEndAheadSec != 7200 {
		t.Errorf("GET boundary = %+v, want both reasons and the new limit", b)
	}

	// A widening (files.example added, a narrow entry under no patterns) so the write is held, not exempt.
	wider := []string{drWild, drNarrow, "files.example"}
	widerBody := func(u types.GovernanceUnit, domains []string) string {
		if u.Overlay != nil {
			return drComposedBody(u.Name, base.ID, domains, nil)
		}
		return drUnitBody(u.Name, domains, nil)
	}
	for _, u := range []types.GovernanceUnit{standalone, composed} {
		approve(u.Name, e.pending(e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+u.ID.String(), widerBody(u, wider))))
		if got := drUnitColumn(t, e, u.ID); !maps.Equal(got, stored) {
			t.Errorf("%s reasons after a held change omitting them = %v, want %v", u.Name, got, stored)
		}
		if got := drServedUnit(t, e, u.ID); !maps.Equal(got.DomainReasons, stored) || len(unitAllowlist(got)) != 3 {
			t.Errorf("%s GET /governance = %v %v, want the wider list and both reasons", u.Name, unitAllowlist(got), got.DomainReasons)
		}
	}

	// A payload with no domain_reasons key, as one proposed before reasons existed: proposed with the map, then the
	// key taken out of the stored payload.
	ch = e.pending(e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+standalone.ID.String(),
		drUnitBody(standalone.Name, append(slices.Clone(wider), "other.example"), stored)))
	if _, err := e.pool.Exec(ctx, `UPDATE governance_changes SET payload = payload - 'domain_reasons' WHERE id = $1`, ch.ID); err != nil {
		t.Fatal(err)
	}
	approve("pre-reasons payload", ch)
	if got := drUnitColumn(t, e, standalone.ID); !maps.Equal(got, stored) {
		t.Errorf("reasons after a pre-reasons payload applied = %v, want %v", got, stored)
	}
}

// TestDomainReasonsBoundaryWrites (CHECK f): the boundary's write rule, its ETag and changed paths, and a held
// change refused at proposal and at approval. On the old code a new wildcard is stored with no reason, the ETag
// does not move with a reason, and a held change approved after the restart applies.
func TestDomainReasonsBoundaryWrites(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	const path = "/api/v1/governance/boundary"
	allowed := []string{drNarrow, drWild}
	drWantRefusal(t, "new wildcard without a reason", e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, nil, 3600)),
		http.StatusBadRequest, reasonDomainReasonRequired)
	if w := e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, map[string]string{drWild: "v1"}, 3600)); w.Code != http.StatusOK {
		t.Fatalf("write with a reason = %d %s", w.Code, w.Body)
	}
	b, etag1 := drServedBoundary(t, e)
	if b.DomainReasons[drWild] != "v1" {
		t.Fatalf("GET boundary reasons = %v", b.DomainReasons)
	}
	// Omitted keeps the stored map; the stored map sent back unchanged lists no reason path.
	if w := e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, nil, 1800)); w.Code != http.StatusOK {
		t.Fatalf("write omitting the map = %d %s", w.Code, w.Body)
	}
	if got := drBoundaryColumn(t, e); got[drWild] != "v1" {
		t.Errorf("reasons after a write omitting them = %v", got)
	}
	if w := e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, b.DomainReasons, 1200)); w.Code != http.StatusOK {
		t.Fatalf("write sending the stored map = %d %s", w.Code, w.Body)
	}
	rows := e.audits(boundaryWriteAction)
	if _, _, reasonPath := drAuditReasons(t, rows[len(rows)-1]); reasonPath {
		t.Errorf("a write sending the stored map lists a domain_reasons path: %s", rows[len(rows)-1].Data)
	}
	if got, _, _ := drAuditReasons(t, rows[0]); got[drWild] != "v1" {
		t.Errorf("the first write's audit domain_reasons = %v, want the new reason", got)
	}
	// A reason change moves the ETag: an If-Match from before it is 412.
	_, etag2 := drServedBoundary(t, e)
	if w := drPutIfMatch(t, e.srv, e.alice, drBoundaryBody(allowed, map[string]string{drWild: "v2"}, 1200), etag2); w.Code != http.StatusOK {
		t.Fatalf("reason change with the current If-Match = %d %s", w.Code, w.Body)
	}
	if _, etag3 := drServedBoundary(t, e); etag3 == etag2 || etag3 == etag1 {
		t.Errorf("the ETag did not move with the reason: %s -> %s", etag2, etag3)
	}
	drWantRefusal(t, "If-Match from before a reason change", drPutIfMatch(t, e.srv, e.alice, drBoundaryBody(allowed, nil, 1200), etag2),
		http.StatusPreconditionFailed, reasonBoundaryStale)
	// Removing the kept wildcard's reason is refused, by a sent {} and by a map without its key.
	for _, sent := range []map[string]string{{}, {drNarrow: "n"}} {
		drWantRefusal(t, "removing the kept wildcard's reason", e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, sent, 1200)),
			http.StatusBadRequest, reasonDomainReasonRequired)
	}
	drWantRefusal(t, "an invalid reason", e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, map[string]string{drWild: "two\nlines"}, 1200)),
		http.StatusBadRequest, reasonDomainReasonInvalid)
}

// TestDomainReasonsBoundaryEmptyMapNoPath (CHECK f, A4): {} sent to a boundary with no reasons lists no
// domain_reasons path. The old code refuses the unknown field.
func TestDomainReasonsBoundaryEmptyMapNoPath(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody([]string{drNarrow}, map[string]string{}, 600)); w.Code != http.StatusOK {
		t.Fatalf("write sending {} = %d %s", w.Code, w.Body)
	}
	rows := e.audits(boundaryWriteAction)
	if len(rows) != 1 {
		t.Fatalf("%d boundary rows, want 1", len(rows))
	}
	if got, removed, reasonPath := drAuditReasons(t, rows[0]); reasonPath || got != nil || removed != nil {
		t.Errorf("{} on a boundary with no reasons recorded %v / %v / path %v: %s", got, removed, reasonPath, rows[0].Data)
	}
}

// TestDomainReasonsBoundaryHeld (CHECK f): a held write adding a wildcard with no reason is refused at proposal, a
// held narrow entry made a shared host by a restart is refused at approval, and a held change goes stale when a
// direct write changes only a reason in between. The old code holds, applies and applies.
func TestDomainReasonsBoundaryHeld(t *testing.T) {
	e := newGovEnv(t)
	const path = "/api/v1/governance/boundary"
	allowed := []string{drNarrow, drWild}
	if _, err := e.pg.PutBoundary(context.Background(), types.BoundaryWrite{Mode: types.BoundaryNoLimits,
		Spec: types.BoundarySpec{AllowedDomains: &allowed}, DomainReasons: &map[string]string{drWild: "v1"}}, "seed"); err != nil {
		t.Fatal(err)
	}
	drWantRefusal(t, "held new wildcard without a reason", e.call(e.alice, http.MethodPut, path,
		drBoundaryBody(append(slices.Clone(allowed), "*.other.example"), nil, 600)), http.StatusBadRequest, reasonDomainReasonRequired)

	ch := e.pending(e.call(e.alice, http.MethodPut, path, drBoundaryBody(append(slices.Clone(allowed), "files.example"), nil, 600)))
	restarted := e.otherServer(func(c *Config) { c.EgressReasonPatterns = []string{"files.example"} })
	drWantRefusal(t, "approval after the restart", doSSO(t, restarted, http.MethodPost, approvePath(ch.ID), e.bob, ""),
		http.StatusBadRequest, reasonDomainReasonRequired)
	if got, _ := e.pg.GetBoundary(context.Background()); got.Spec.AllowedDomains == nil || slices.Contains(*got.Spec.AllowedDomains, "files.example") {
		t.Errorf("the refused approval changed the boundary: %+v", got.Spec.AllowedDomains)
	}

	// The refused change still holds the boundary: reject it, then hold another.
	if w := e.call(e.bob, http.MethodPost, rejectPath(ch.ID), `{"reason":"needs a reason"}`); w.Code != http.StatusOK {
		t.Fatalf("reject = %d %s", w.Code, w.Body)
	}
	ch = e.pending(e.call(e.alice, http.MethodPut, path, drBoundaryBody(allowed, nil, 900)))
	if w := e.admin(http.MethodPut, path, drBoundaryBody(allowed, map[string]string{drWild: "v2"}, 0)); w.Code != http.StatusOK {
		t.Fatalf("direct reason-only write = %d %s", w.Code, w.Body)
	}
	drWantRefusal(t, "approval after a reason-only write", e.call(e.bob, http.MethodPost, approvePath(ch.ID), ""),
		http.StatusConflict, reasonGovernanceChangeStale)
}

// TestDomainReasonsEmptyMapClears (CHECK f2, M1): a sent {} on a document whose only reason is on a narrow entry
// stores {} for the boundary, a standalone and a composed unit, and a held boundary change sending {} does the same
// on approval. Under a reading where {} means omitted, or a store that COALESCEs, the old reason stays.
func TestDomainReasonsEmptyMapClears(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	narrowOnly := map[string]string{drNarrow: "narrow"}
	allowed := []string{drNarrow, drWild}
	base := drSeedBase(t, e)
	for _, u := range []types.GovernanceUnit{
		drSeedUnit(t, e, "dr-clear-standalone", nil, allowed, narrowOnly),
		drSeedUnit(t, e, "dr-clear-composed", &base.ID, allowed, narrowOnly),
	} {
		body := drUnitBody(u.Name, allowed, map[string]string{})
		if u.Overlay != nil {
			body = drComposedBody(u.Name, base.ID, allowed, map[string]string{})
		}
		// Reasons only, and the legacy wildcard kept with none: applied directly.
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+u.ID.String(), body); w.Code != http.StatusOK {
			t.Fatalf("%s: {} = %d %s, want 200", u.Name, w.Code, w.Body)
		}
		if got := drUnitColumn(t, e, u.ID); len(got) != 0 {
			t.Errorf("%s stored %v after {}, want {}", u.Name, got)
		}
		if got := drServedUnit(t, e, u.ID); got.DomainReasons != nil {
			t.Errorf("%s GET serves %v after {}, want none", u.Name, got.DomainReasons)
		}
	}
	put := func() {
		if _, err := e.pg.PutBoundary(ctx, types.BoundaryWrite{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{AllowedDomains: &allowed},
			DomainReasons: &narrowOnly}, "seed"); err != nil {
			t.Fatal(err)
		}
	}
	put()
	if w := e.admin(http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody(allowed, map[string]string{}, 600)); w.Code != http.StatusOK {
		t.Fatalf("boundary {} = %d %s", w.Code, w.Body)
	}
	if got := drBoundaryColumn(t, e); len(got) != 0 {
		t.Errorf("boundary stored %v after {}, want {}", got)
	}
	put()
	ch := e.pending(e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody(allowed, map[string]string{}, 600)))
	if w := e.call(e.bob, http.MethodPost, approvePath(ch.ID), ""); w.Code != http.StatusOK {
		t.Fatalf("approve held {} = %d %s", w.Code, w.Body)
	}
	if got := drBoundaryColumn(t, e); len(got) != 0 {
		t.Errorf("boundary stored %v after a held {}, want {}", got)
	}
	if b, _ := drServedBoundary(t, e); b.DomainReasons != nil {
		t.Errorf("GET boundary serves %v, want none", b.DomainReasons)
	}
}

// TestDomainReasonsEmptyFinalMap (CHECK f3, M1): removing the only reasoned entry, omitting the map or sending it
// without the key, stores {}, and the entry added back with no reason comes back with none. A store that COALESCEs
// the empty map keeps the old key, and the old reason returns with the entry.
func TestDomainReasonsEmptyFinalMap(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	ctx := context.Background()
	const files = "files.example"
	with := []string{drNarrow, files}
	only := map[string]string{files: "files"}
	for i, sent := range []map[string]string{nil, {"unrelated.example": "dropped"}} {
		u := drSeedUnit(t, e, "dr-final-"+string(rune('a'+i)), nil, with, only)
		upath := "/api/v1/governance/units/" + u.ID.String()
		if w := e.call(e.alice, http.MethodPut, upath, drUnitBody(u.Name, []string{drNarrow}, sent)); w.Code != http.StatusOK {
			t.Fatalf("unit remove (%v) = %d %s", sent, w.Code, w.Body)
		}
		if got := drUnitColumn(t, e, u.ID); len(got) != 0 {
			t.Errorf("unit stored %v after the entry went (%v), want {}", got, sent)
		}
		if w := e.call(e.alice, http.MethodPut, upath, drUnitBody(u.Name, with, nil)); w.Code != http.StatusOK {
			t.Fatalf("unit add back = %d %s", w.Code, w.Body)
		}
		if got := drServedUnit(t, e, u.ID); got.DomainReasons != nil {
			t.Errorf("unit serves %v after the entry came back, want none", got.DomainReasons)
		}

		if _, err := e.pg.PutBoundary(ctx, types.BoundaryWrite{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{AllowedDomains: &with},
			DomainReasons: &only}, "seed"); err != nil {
			t.Fatal(err)
		}
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody([]string{drNarrow}, sent, 600)); w.Code != http.StatusOK {
			t.Fatalf("boundary remove (%v) = %d %s", sent, w.Code, w.Body)
		}
		if got := drBoundaryColumn(t, e); len(got) != 0 {
			t.Errorf("boundary stored %v after the entry went (%v), want {}", got, sent)
		}
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/boundary", drBoundaryBody(with, nil, 600)); w.Code != http.StatusOK {
			t.Fatalf("boundary add back = %d %s", w.Code, w.Body)
		}
		if b, _ := drServedBoundary(t, e); b.DomainReasons != nil {
			t.Errorf("boundary serves %v after the entry came back, want none", b.DomainReasons)
		}
	}
}

// TestDomainReasonsBoundaryRefusalsInsideTheTransaction (CHECK f): each check the PUT now runs inside its
// transaction answers as the old code did: 400 boundary_invalid, 412 boundary_stale, 409 unit_knob_locked and
// 400 domain_reason_required.
func TestDomainReasonsBoundaryRefusalsInsideTheTransaction(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	const path = "/api/v1/governance/boundary"
	drSeedUnit(t, e, "dr-locks", nil, []string{drNarrow}, nil)
	drWantRefusal(t, "no mode", e.call(e.alice, http.MethodPut, path, `{"spec":{},"limits":{}}`), http.StatusBadRequest, reasonBoundaryInvalid)
	drWantRefusal(t, "stale If-Match", drPutIfMatch(t, e.srv, e.alice, drBoundaryBody([]string{drNarrow}, nil, 600), `"not-the-etag"`),
		http.StatusPreconditionFailed, reasonBoundaryStale)
	drWantRefusal(t, "a lock a unit states", e.call(e.alice, http.MethodPut, path,
		`{"mode":"hard_limits","spec":{"allowed_domains":["pypi.org"]},"limits":{},"locked_knobs":["allowed_domains"]}`),
		http.StatusConflict, reasonUnitKnobLocked)
	drWantRefusal(t, "no reason", e.call(e.alice, http.MethodPut, path, drBoundaryBody([]string{drWild}, nil, 600)),
		http.StatusBadRequest, reasonDomainReasonRequired)
}
