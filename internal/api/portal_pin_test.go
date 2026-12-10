// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pinPortalStore adds the unit tree to the exchange fake (delegation_portal_test.go), and answers the portal's row
// from its issuer-portal map, so a delegated request is walked behind the real authentication middleware without
// Postgres.
type pinPortalStore struct {
	*portalStore
	units []types.GovernanceUnit
}

func (s *pinPortalStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return s.units, nil
}

// portalPinFixture is a server whose bearer is a portal_grants grant of a person of an issuer portal pinned to
// unit pin, authenticated by the real middleware. The tree is the Default unit, the pin with a child, and an
// unrelated unit.
type portalPinFixture struct {
	srv                 *Server
	ast                 *authzStore
	ps                  *pinPortalStore
	h                   *exchHarness
	tok, person         string
	via                 types.DelegationVia
	pin, child, outside types.GovernanceUnit
	delegate            types.Delegate
}

func newPinFixture(t *testing.T) *portalPinFixture {
	t.Helper()
	h := newExchHarness(t)
	f := &portalPinFixture{h: h, srv: h.srv, ast: h.ps.authzStore, person: oidc.PortalPrincipal(portalTestIssuer, "uid-pin")}
	f.pin = types.GovernanceUnit{ID: uuid.New(), Name: "pin"}
	f.child = types.GovernanceUnit{ID: uuid.New(), Name: "child", ParentID: &f.pin.ID}
	f.outside = types.GovernanceUnit{ID: uuid.New(), Name: "outside"}
	f.delegate, _ = h.seedPortal(func(d *types.Delegate) { d.RunInUnder = &f.pin.ID })
	grant := types.PortalGrant{ID: uuid.New(), DelegateID: f.delegate.ID, Principal: f.person, UserType: f.delegate.UserType}
	f.tok = h.ps.seedGrant(grant)
	f.via = types.DelegationVia{Delegate: f.delegate.ID, Grant: grant.ID}
	f.ps = &pinPortalStore{portalStore: h.ps, units: []types.GovernanceUnit{{ID: store.DefaultUnitID, Name: "Default"}, f.pin, f.child, f.outside}}
	f.srv.cfg.Store = f.ps
	f.srv.router = f.srv.routes()
	return f
}

func (f *portalPinFixture) seed(owner string, unit *uuid.UUID) uuid.UUID {
	id := uuid.New()
	f.ast.mu.Lock()
	f.ast.runs[id] = types.AgentRun{ID: id, CreatedBy: owner, State: types.RunRunning, Agent: "claude-code", UnitID: unit}
	f.ast.mu.Unlock()
	return id
}

func idRoutes() []string {
	var out []string
	for key := range delegationAllowed {
		if strings.Contains(key, "{id}") {
			out = append(out, key)
		}
	}
	return out
}

func (f *portalPinFixture) request(t *testing.T, key string, id uuid.UUID) (code int, reason, body string) {
	t.Helper()
	method, pattern, _ := strings.Cut(key, " ")
	w := do(t, f.srv, method, buildPath(pattern, id.String()), f.tok, bodyFor(method, routeMatrix[key]))
	return w.Code, errorReason(w), w.Body.String()
}

// Every allow-listed run route that names {id} answers 403 portal_unit_scope for the person's own run outside
// the pin. It iterates delegationAllowed itself, so a route added to the list cannot skip the check.
func TestPortalPin_EveryAllowListedRunRoute(t *testing.T) {
	f := newPinFixture(t)
	routes := idRoutes()
	if len(routes) < 7 {
		t.Fatalf("delegationAllowed names %d {id} routes, want at least the seven run routes", len(routes))
	}
	outside := f.seed(f.person, &f.outside.ID)
	for _, key := range routes {
		t.Run(key, func(t *testing.T) {
			if code, reason, body := f.request(t, key, outside); code != http.StatusForbidden || reason != "portal_unit_scope" {
				t.Fatalf("own run outside the pin = %d %q %s, want 403 portal_unit_scope", code, reason, body)
			}
		})
	}
	inside := f.seed(f.person, &f.child.ID)
	if code, reason, _ := f.request(t, "GET /api/v1/runs/{id}", inside); code != http.StatusOK {
		t.Errorf("own run under the pin = %d %q, want 200", code, reason)
	}
	// The positive control: an in-pin run is authenticated, passes the pin and reaches each handler (whatever
	// the handler then answers), so the refusals above are the pin's and not the middleware's.
	for _, key := range routes {
		if code, reason, body := f.request(t, key, inside); code == http.StatusUnauthorized || reason == "portal_unit_scope" || reason == "delegation_scope" {
			t.Errorf("%s with an in-pin run = %d %q %s, want the handler's own answer", key, code, reason, body)
		}
	}
}

// A missing run and another person's run answer the same 404 with byte-identical bodies on every {id} route,
// whatever their unit; only the person's own run outside the pin is a 403.
func TestPortalPin_MissingAndForeignRunSame404(t *testing.T) {
	f := newPinFixture(t)
	foreign := f.seed(oidc.PortalPrincipal(portalTestIssuer, "uid-other"), &f.outside.ID)
	for _, key := range idRoutes() {
		t.Run(key, func(t *testing.T) {
			mc, mr, mb := f.request(t, key, uuid.New())
			fc, fr, fb := f.request(t, key, foreign)
			if mc != http.StatusNotFound || fc != mc || fr != mr || fb != mb {
				t.Fatalf("missing = %d %q %s, foreign = %d %q %s; want one identical 404", mc, mr, mb, fc, fr, fb)
			}
		})
	}
}

// A launch through a pinned portal that resolves outside the pin is refused 403 portal_unit_scope, and one
// under it passes; a queued start's own re-check is the queue tests'.
func TestPortalPin_CreateOutsidePinRefused(t *testing.T) {
	f := newPinFixture(t)
	ctx := audit.WithDelegation(context.Background(), f.via)
	outside := governanceCeiling{Unit: &ResolvedUnit{ID: f.outside.ID, Name: f.outside.Name}}
	if r := f.srv.portalUnitRefusal(ctx, outside, false); r == nil || r.status != http.StatusForbidden || r.body.Reason != "portal_unit_scope" {
		t.Fatalf("launch outside the pin = %+v, want 403 portal_unit_scope", r)
	}
	if r := f.srv.portalUnitRefusal(ctx, governanceCeiling{Unit: &ResolvedUnit{ID: f.child.ID, Name: f.child.Name}}, false); r != nil {
		t.Fatalf("launch under the pin = %+v, want none", r)
	}
}

// The ceiling a launch already resolved is the pin unit, and the pin unit is then deleted: an issuer portal's
// launch is refused (the equality onPath answers at once is not presence), a console portal keeps its contract,
// and an issuer row with no pin reaches nothing.
func TestPortalUnit_DeletedPinWithResolvedCeilingRefused(t *testing.T) {
	f := newPinFixture(t)
	ctx := audit.WithDelegation(context.Background(), f.via)
	resolved := governanceCeiling{Unit: &ResolvedUnit{ID: f.pin.ID, Name: f.pin.Name}}
	if r := f.srv.portalUnitRefusal(ctx, resolved, false); r != nil {
		t.Fatalf("the pin unit while it exists = %+v, want none", r)
	}
	f.ps.units = []types.GovernanceUnit{{ID: store.DefaultUnitID, Name: "Default"}, f.outside}
	if r := f.srv.portalUnitRefusal(ctx, resolved, false); r == nil || r.status != http.StatusForbidden || r.body.Reason != "portal_unit_scope" {
		t.Fatalf("the pin unit after the delete = %+v, want 403 portal_unit_scope", r)
	}
	// A console portal on the same pin keeps today's answer.
	f.ps.pmu.Lock()
	d := f.ps.portals[f.via.Delegate]
	d.Issuer, d.IssuerKey = "", ""
	f.ps.portals[f.via.Delegate] = d
	f.ps.pmu.Unlock()
	if r := f.srv.portalUnitRefusal(ctx, resolved, false); r != nil {
		t.Errorf("a console portal with the resolved unit = %+v, want its contract kept (none)", r)
	}
	// An issuer portal row with no pin fails closed, in the launch and in the pin of every other door.
	f.ps.pmu.Lock()
	d.Issuer, d.IssuerKey, d.RunInUnder = portalTestIssuer, oidc.PortalIssuerKey(portalTestIssuer), nil
	f.ps.portals[f.via.Delegate] = d
	f.ps.pmu.Unlock()
	if r := f.srv.portalUnitRefusal(ctx, governanceCeiling{}, false); r == nil || r.status != http.StatusForbidden {
		t.Errorf("an issuer portal with no pin, launching = %+v, want 403", r)
	}
	pin, refusal := f.srv.portalPinOf(ctx)
	if refusal != nil || !pin.applies || pin.holds(nil) || len(pin.scope().IDs) != 0 {
		t.Errorf("an issuer portal with no pin = %+v (%v), want a pin that applies and holds nothing", pin, refusal)
	}
}

// unreadablePortalFake is the pin fixture's store with a portal read that fails with something other than not found.
type unreadablePortalFake struct{ *pinPortalStore }

func (unreadablePortalFake) GetDelegateByID(context.Context, uuid.UUID) (types.Delegate, error) {
	return types.Delegate{}, errors.New("portal row unreadable")
}

// noPortalReader is a store with no portal row read at all: it carries only store.Store's methods, and
// GetDelegateByID is not one of them.
type noPortalReader struct{ unsupportedRunStore }

// A store with no portal row read refuses the pin's read 503 portal_unit_unavailable, never as if the portal
// were unpinned.
func TestPortalPin_StoreWithoutPortalReadRefused503(t *testing.T) {
	f := newPinFixture(t)
	f.srv.cfg.Store = noPortalReader{}
	pin, refusal := f.srv.portalPinOf(audit.WithDelegation(context.Background(), f.via))
	if refusal == nil || refusal.status != http.StatusServiceUnavailable || refusal.body.Reason != "portal_unit_unavailable" || pin.applies {
		t.Fatalf("a store with no portal read = %+v (%+v), want 503 portal_unit_unavailable and no pin", pin, refusal)
	}
}

// A store that cannot read the portal's row refuses a delegated request 503 portal_unit_unavailable, never as if
// the portal were unpinned.
func TestPortalPin_UnreadablePortalRefused503(t *testing.T) {
	f := newPinFixture(t)
	own := f.seed(f.person, &f.child.ID)
	if code, reason, body := f.request(t, "GET /api/v1/runs/{id}", own); code != http.StatusOK {
		t.Fatalf("own run under the pin = %d %q %s, want 200", code, reason, body)
	}
	f.srv.cfg.Store = unreadablePortalFake{f.ps}
	f.srv.router = f.srv.routes()
	if code, reason, body := f.request(t, "GET /api/v1/runs/{id}", own); code != http.StatusServiceUnavailable || reason != "portal_unit_unavailable" {
		t.Fatalf("unreadable portal = %d %q %s, want 503 portal_unit_unavailable", code, reason, body)
	}
}
