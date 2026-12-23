// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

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

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The pins of the sponsor cap on a service identity: with sponsor_cap, each request is met with what the same
// request would give its sponsor, and with it off nothing changes.

const (
	capSponsor      = "cap-sponsor"
	capSponsorEmail = "cap-sponsor@corp.example"
	capBot          = "cap-bot"
	capHost         = "x.example"
)

type sponsorCapEnv struct {
	*govEnv
	sponsor string
}

// newSponsorCapEnv is a deployment with one service identity, capBot, sponsored by a person who has signed in
// (sponsor, with sponsorEmail's role: a member unless the email is one the test authenticator maps higher).
func newSponsorCapEnv(t *testing.T, sponsor, sponsorEmail string, mutate ...func(*Config)) *sponsorCapEnv {
	t.Helper()
	pool := throwawayPGPool(t)
	opts := append([]func(*Config){func(c *Config) { c.OIDC = newPeopleAuth(t) }}, mutate...)
	e := &sponsorCapEnv{govEnv: newGovEnvOn(t, pool, opts...), sponsor: sponsor}
	ctx := context.Background()
	if _, err := e.pg.IssueLoginIdentity(ctx, store.LoginIdentity{Principal: sponsor, Issuer: "https://idp.example", TenantID: "t",
		ObjectID: "o-" + sponsor, Email: sponsorEmail}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pg.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: capBot, Sponsor: sponsor, UserType: types.UserTypeStandard, CreatedBy: "seed"}); err != nil {
		t.Fatal(err)
	}
	e.signedIn(sponsorEmail, nil, false)
	return e
}

// signedIn records the sponsor's last sign-in.
func (e *sponsorCapEnv) signedIn(email string, groups []string, truncated bool) {
	e.t.Helper()
	if groups == nil {
		groups = []string{}
	}
	if err := e.pg.PutPrincipalGroups(context.Background(), e.sponsor, "", email, groups, truncated, time.Time{}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *sponsorCapEnv) setCap(on bool) {
	e.t.Helper()
	if _, err := e.pg.UpdateServiceIdentity(context.Background(), capBot, store.ServiceIdentityChange{SponsorCap: &on, By: "seed"}); err != nil {
		e.t.Fatal(err)
	}
}

// svcCtx is capBot's request, as serviceTokenAuth publishes it.
func (e *sponsorCapEnv) svcCtx() context.Context {
	return withServiceIdentity(withHumanIdentity(context.Background(), types.ServicePrincipalPrefix+capBot, "", "user", types.UserTypeStandard, []string{}, false), capBot, e.sponsor)
}

// denyForSponsor is a restriction denying host to the sponsor alone.
func (e *sponsorCapEnv) denyForSponsor(host string) {
	e.t.Helper()
	seedRestriction(e.t, e.govEnv, "deny-"+strings.ReplaceAll(host, ".", "-"), types.RestrictionSpec{DeniedDomains: strs(host)}, types.RestrictionLimits{}, userMember(e.sponsor))
}

// refusals are the authz.denied rows with reason, as their data.
func (e *sponsorCapEnv) refusals(reason authz.Reason) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == authz.AuditAction && strings.Contains(string(ev.Data), `"reason":"`+string(reason)+`"`) {
			out = append(out, ev)
		}
	}
	return out
}

func (e *sponsorCapEnv) grantHost(subject string, host string) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.pg.UpsertCapabilityGrant(ctx, types.CapabilityGrant{SubjectType: types.CapabilitySubjectUser, Subject: subject,
		Capability: capEgressHost, Value: host, Effect: types.CapabilityAllow, CreatedBy: "seed"}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pg.PutCapabilityEnforcement(ctx, map[string]bool{capEgressHost: true}); err != nil {
		e.t.Fatal(err)
	}
}

func deniedHost(c governanceCeiling, host string) bool {
	return slices.Contains(c.Spec.DeniedDomains, host)
}

func TestPG_ServiceIdentitySponsorCapOffByDefault(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	si, err := e.pg.GetServiceIdentity(context.Background(), capBot)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(si); !strings.Contains(string(b), `"sponsor_cap":false`) {
		t.Errorf("identity JSON %s, want sponsor_cap false shown", b)
	}
	e.denyForSponsor(capHost)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil {
		t.Fatal(err)
	}
	if deniedHost(c, capHost) {
		t.Errorf("an uncapped service's ceiling denies %s, which only its sponsor's restriction does", capHost)
	}
}

func TestPG_ServiceIdentitySponsorCapNarrowsCeiling(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.denyForSponsor(capHost)
	e.setCap(true)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil {
		t.Fatal(err)
	}
	if !deniedHost(c, capHost) {
		t.Errorf("capped ceiling denies %v, want %s", c.Spec.DeniedDomains, capHost)
	}
	if !slices.ContainsFunc(c.Warnings, func(w string) bool { return strings.Contains(w, "sponsor cap") }) {
		t.Errorf("warnings %v, want one naming the sponsor cap", c.Warnings)
	}
	named := false
	for _, p := range c.restrictionKnobs {
		named = named || p.Layer == policyref.LayerSponsorCap
	}
	if !named {
		t.Errorf("knob provenance %+v names no sponsor_cap layer", c.restrictionKnobs)
	}
}

func TestPG_ServiceIdentitySponsorCapIgnoresIdentityModeSwitch(t *testing.T) {
	t.Setenv(envIdentityNarrowing, identityNarrowingAudit)
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.denyForSponsor(capHost)
	e.setCap(true)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil || !deniedHost(c, capHost) {
		t.Errorf("under audit the capped ceiling = %v, %v; want %s denied: the cap is its own opt-in", c.Spec.DeniedDomains, err, capHost)
	}
}

func TestPG_ServiceIdentitySponsorCapNarrowsCapability(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	svc := types.ServicePrincipalPrefix + capBot
	e.grantHost(svc, capHost)
	ctx := e.svcCtx()
	allowed := func() bool {
		t.Helper()
		ok, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !allowed() {
		t.Fatal("an uncapped service granted the host is refused")
	}
	e.setCap(true)
	if allowed() {
		t.Error("a capped service is allowed a host its sponsor is not granted")
	}
	e.grantHost(capSponsor, capHost)
	if !allowed() {
		t.Error("a capped service is refused a host both it and its sponsor are granted")
	}
}

// One batch decides twice, the first decide's ctx ended before the second: the second still meets the
// sponsor and is not a context error.
func TestPG_ServiceIdentitySponsorCapCapabilityLaterDecide(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
	e.grantHost(capSponsor, capHost)
	e.setCap(true)
	first, cancel := context.WithCancel(e.svcCtx())
	b := e.srv.newCapBatch(first)
	if ok, err := b.allowed(first, capEgressHost, capHost); err != nil || !ok {
		t.Fatalf("first decide = %v, %v, want allowed", ok, err)
	}
	cancel()
	second := e.svcCtx()
	if ok, err := b.allowed(second, capEgressHost, capHost); err != nil || !ok {
		t.Errorf("second decide = %v, %v, want allowed with no context error", ok, err)
	}
}

// The sponsor's context never carries the service marker, so the sponsor's other matched user types are not
// skipped by the service skip, and the cap does not recurse.
func TestPG_ServiceIdentitySponsorCapContextCarriesNoServiceMarker(t *testing.T) {
	svc := withServiceIdentity(context.Background(), capBot, capSponsor)
	sctx, stop := sponsorContext(svc, sponsorIdentity{sub: capSponsor, email: capSponsorEmail, role: "user", userType: "standard", groups: []string{"g"}}, contextChoice{})
	defer stop()
	if _, _, ok := serviceIdentityFromContext(sctx); ok {
		t.Error("the sponsor's context carries the service marker")
	}
	if got := oidcHumanFromContext(sctx); got != capSponsor || !isDisplayRead(sctx) {
		t.Errorf("sponsor context human %q display-read %v, want the sponsor and a silenced read", got, isDisplayRead(sctx))
	}
}

func TestPG_ServiceIdentitySponsorCapAdminSponsor(t *testing.T) {
	for _, tc := range []struct {
		name   string
		govern bool
	}{{"ungoverned", false}, {"governed", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSponsorCapEnv(t, capSponsor, "boss@corp.example", func(c *Config) { c.GovernAdminRuns = tc.govern })
			e.denyForSponsor(capHost)
			e.setCap(true)
			c, err := e.srv.effectiveCeiling(e.svcCtx())
			if err != nil {
				t.Fatal(err)
			}
			if got := deniedHost(c, capHost); got != tc.govern {
				t.Errorf("GovernAdminRuns=%v: capped service denies %s = %v, want %v", tc.govern, capHost, got, tc.govern)
			}
		})
	}
}

// The sponsor's context is the one the request names: a unit the service runs in applies to the sponsor too.
func TestPG_ServiceIdentitySponsorCapMeetsTheRequestedContext(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	home := e.seedProfile("cap-home", "x.example")
	other := e.seedProfile("cap-other", "pypi.org")
	treeMember(t, e.govEnv, home, types.CapabilitySubjectUser, capSponsor, 10, true)
	treeMember(t, e.govEnv, other, types.CapabilitySubjectUser, capSponsor, 1, false)
	treeMember(t, e.govEnv, other, types.CapabilitySubjectUser, types.ServicePrincipalPrefix+capBot, 1, true)
	e.setCap(true)
	t.Run("run_in", func(t *testing.T) {
		ctx := withContextChoice(e.svcCtx(), contextChoice{RunIn: other.ID})
		c, err := e.srv.effectiveCeiling(ctx)
		if err != nil || !slices.Contains(c.Spec.AllowedDomains, "pypi.org") {
			t.Errorf("run_in the shared unit: allowed %v, %v; want pypi.org kept (the sponsor meets in that unit)", c.Spec.AllowedDomains, err)
		}
	})
	t.Run("no_choice", func(t *testing.T) {
		c, err := e.srv.effectiveCeiling(e.svcCtx())
		if err != nil || slices.Contains(c.Spec.AllowedDomains, "pypi.org") {
			t.Errorf("no choice: allowed %v, %v; want pypi.org dropped (the sponsor's own launch lands in its home unit)", c.Spec.AllowedDomains, err)
		}
	})
}

func TestPG_ServiceIdentitySponsorCapRefusesAContextTheSponsorLacks(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	only := e.seedProfile("cap-service-only", "pypi.org")
	treeMember(t, e.govEnv, only, types.CapabilitySubjectUser, types.ServicePrincipalPrefix+capBot, 1, true)
	e.setCap(true)
	_, err := e.srv.effectiveCeiling(withContextChoice(e.svcCtx(), contextChoice{RunIn: only.ID}))
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.cause != sponsorCauseNotAContext {
		t.Fatalf("err = %v, want service_sponsor_unresolved with cause not_a_context", err)
	}
	if ceilingErrorStatus(err) != http.StatusForbidden {
		t.Errorf("status %d, want 403", ceilingErrorStatus(err))
	}
}

// failingGroups is a store whose sign-in record read fails.
type failingGroups struct{ PG store.PG }

func (failingGroups) GetSignInRecord(context.Context, string) (store.SignInRecord, error) {
	return store.SignInRecord{}, errors.New("boom")
}

func TestPG_ServiceIdentitySponsorCapMapsEveryResolveError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause string
		setup func(e *sponsorCapEnv)
		mut   func(c *Config)
	}{
		{"no_sign_in", sponsorCauseNoSignIn, func(e *sponsorCapEnv) {
			if _, err := e.pool.Exec(context.Background(), `DELETE FROM principal_groups`); err != nil {
				e.t.Fatal(err)
			}
		}, nil},
		{"groups_snapshot_stale", sponsorCauseGroupsStale, func(e *sponsorCapEnv) {
			e.signedIn(capSponsorEmail, nil, true)
			seedRestriction(e.t, e.govEnv, "cap-group-deny", types.RestrictionSpec{DeniedDomains: strs(capHost)}, types.RestrictionLimits{},
				types.RestrictionMember{SubjectType: types.CapabilitySubjectGroup, Subject: "eng"})
		}, nil},
		{"unreadable", sponsorCauseUnreadable, nil, func(c *Config) { c.Store = overPG(failingGroups{PG: c.Store.(store.PG)}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*Config) // a case with no config change passes none: newGovEnvOn calls each one it is given
			if tc.mut != nil {
				mut = append(mut, tc.mut)
			}
			e := newSponsorCapEnv(t, capSponsor, capSponsorEmail, mut...)
			if tc.setup != nil {
				tc.setup(e)
			}
			e.setCap(true)
			_, err := e.srv.effectiveCeiling(e.svcCtx())
			var u *errServiceSponsorUnresolved
			if !errors.As(err, &u) || u.cause != tc.cause {
				t.Fatalf("err = %v, want service_sponsor_unresolved cause %s", err, tc.cause)
			}
			if ceilingErrorStatus(err) != http.StatusForbidden || strings.Contains(err.Error(), "sign in again") {
				t.Errorf("status %d, error %q: want 403 without the sponsor's own sentence", ceilingErrorStatus(err), err)
			}
			rows := e.refusals(authz.ReasonServiceSponsorUnresolved)
			if len(rows) != 1 || rows[0].Actor != types.ServicePrincipalPrefix+capBot || !strings.Contains(string(rows[0].Data), `"cause":"`+tc.cause+`"`) {
				t.Errorf("rows %+v, want one authz.denied by the service with cause %s", rows, tc.cause)
			}
			for _, ev := range e.h.audit.snapshot() {
				if ev.Actor == capSponsor {
					t.Errorf("row %s has the sponsor as actor", ev.Action)
				}
			}
		})
	}
}

// Two units that deny every placement between them have no common value: a named 409, never a 500.
func TestPG_ServiceIdentitySponsorCapConflictIs409(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	mk := func(name string, deny types.Placement) types.GovernanceUnit {
		u, err := e.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{Name: name, CreatedBy: "seed",
			Ceiling: types.RunPolicySpec{AllowedDomains: []string{"pypi.org"}, MinConfinementClass: types.CC2},
			Limits:  types.GovernanceLimits{DenyPlacements: []types.Placement{deny}}})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	treeMember(t, e.govEnv, mk("cap-no-remote", types.PlacementRemote), types.CapabilitySubjectUser, types.ServicePrincipalPrefix+capBot, 1, true)
	treeMember(t, e.govEnv, mk("cap-no-local", types.PlacementLocal), types.CapabilitySubjectUser, capSponsor, 1, true)
	e.setCap(true)
	_, err := e.srv.effectiveCeiling(e.svcCtx())
	var c *errServiceSponsorCapConflict
	if !errors.As(err, &c) || c.field == "" {
		t.Fatalf("err = %v, want service_sponsor_cap_conflict with a field", err)
	}
	if ceilingErrorStatus(err) != http.StatusConflict {
		t.Errorf("status %d, want 409", ceilingErrorStatus(err))
	}
	rows := e.refusals(authz.ReasonServiceSponsorCapConflict)
	if len(rows) != 1 || rows[0].Actor != types.ServicePrincipalPrefix+capBot || !strings.Contains(string(rows[0].Data), `"field":`) {
		t.Errorf("rows %+v, want one authz.denied by the service naming the field", rows)
	}
}

func TestPG_ServiceIdentitySponsorCapReviveMeetsSponsorDenies(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	reviver := memberCtxFor("reviver")
	t.Run("uncapped_unchanged", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.denyForSponsor(capHost)
		got, rerr := e.srv.sponsorCapRevive(reviver, run, ownerCeiling{})
		if rerr != nil || len(got.deny) != 0 {
			t.Errorf("uncapped revive = %+v, %v, want unchanged", got, rerr)
		}
	})
	t.Run("capped_meets_denies", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.denyForSponsor(capHost)
		e.setCap(true)
		got, rerr := e.srv.sponsorCapRevive(reviver, run, ownerCeiling{})
		if rerr != nil || !slices.Contains(got.deny, capHost) {
			t.Errorf("capped revive = %+v, %v, want %s denied", got, rerr, capHost)
		}
		if len(got.allowedMacOSBases) != 0 {
			t.Errorf("a sponsor with no allowed_macos_bases added %v: an empty list would refuse every macOS revive", got.allowedMacOSBases)
		}
	})
	t.Run("no_sign_in_refuses", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.setCap(true)
		if _, err := e.pool.Exec(context.Background(), `DELETE FROM principal_groups`); err != nil {
			t.Fatal(err)
		}
		_, rerr := e.srv.sponsorCapRevive(reviver, run, ownerCeiling{})
		if rerr == nil || rerr.status != http.StatusForbidden || rerr.reason != string(authz.ReasonServiceSponsorUnresolved) {
			t.Fatalf("revive = %+v, want 403 service_sponsor_unresolved", rerr)
		}
		if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || rows[0].Actor != "reviver" {
			t.Errorf("rows %+v, want one by the reviver", rows)
		}
	})
	t.Run("retired_unchanged", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.setCap(true)
		if _, err := e.pg.RetireServiceIdentity(context.Background(), capBot, "seed"); err != nil {
			t.Fatal(err)
		}
		got, rerr := e.srv.sponsorCapRevive(reviver, run, ownerCeiling{})
		if rerr != nil || len(got.deny) != 0 {
			t.Errorf("retired revive = %+v, %v, want unchanged", got, rerr)
		}
	})
}

func TestPG_ServiceIdentitySponsorCapNoSSOFailsClosed(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	t.Run("guard", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.setCap(true)
		e.srv.cfg.OIDC = nil
		_, err := e.srv.effectiveCeiling(e.svcCtx())
		var u *errServiceSponsorUnresolved
		if !errors.As(err, &u) || u.cause != sponsorCauseNoSSO {
			t.Fatalf("err = %v, want service_sponsor_unresolved cause no_single_sign_on", err)
		}
		if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || rows[0].Actor != types.ServicePrincipalPrefix+capBot {
			t.Errorf("rows %+v, want one by the service", rows)
		}
	})
	// A deployment with no single sign-on has no revocation store either: the token is refused before any cap.
	t.Run("deployment", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.setCap(true)
		e.srv.cfg.OIDC = nil
		e.srv.cfg.SessionRevocations = nil
		r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		tok := types.APIToken{Principal: types.ServicePrincipalPrefix + capBot, CreatedAt: time.Now().Add(time.Hour)}
		si, r2, verdict := e.srv.verifyServiceToken(httptest.NewRecorder(), r, tok)
		if si != nil || verdict != tokenRefused || oidc.SessionRejectedFromContext(r2.Context()) != authFailedServiceSponsorInactive {
			t.Errorf("verify = %v, verdict %v, auth.fail %q, want refused with %q", si, verdict, oidc.SessionRejectedFromContext(r2.Context()), authFailedServiceSponsorInactive)
		}
	})
	t.Run("revive", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.setCap(true)
		e.srv.cfg.OIDC = nil
		_, rerr := e.srv.sponsorCapRevive(memberCtxFor("reviver"), run, ownerCeiling{})
		if rerr == nil || rerr.status != http.StatusForbidden || rerr.reason != string(authz.ReasonServiceSponsorUnresolved) {
			t.Fatalf("revive = %+v, want 403 service_sponsor_unresolved", rerr)
		}
		e.setCap(false)
		if _, rerr := e.srv.sponsorCapRevive(memberCtxFor("reviver"), run, ownerCeiling{}); rerr != nil {
			t.Errorf("revive after the cap is turned off = %+v, want none", rerr)
		}
	})
}

// An approval rule approves a capped service's egress host only when the sponsor is granted it too.
func TestPG_ServiceIdentitySponsorCapApprovalRule(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	for _, tc := range []struct {
		name         string
		capped       bool
		sponsorHolds bool
		signedIn     bool
		want         bool
	}{
		{"cap_on_sponsor_lacks_host", true, false, true, false},
		{"cap_on_sponsor_granted", true, true, true, true},
		{"cap_off", false, false, true, true},
		{"cap_on_sponsor_unresolved", true, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
			e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
			if tc.sponsorHolds {
				e.grantHost(capSponsor, capHost)
			}
			if !tc.signedIn {
				if _, err := e.pool.Exec(context.Background(), `DELETE FROM principal_groups`); err != nil {
					t.Fatal(err)
				}
			}
			e.setCap(tc.capped)
			ok, err := e.srv.serviceEgressHostAllowed(context.Background(), run, capHost)
			if err != nil || ok != tc.want {
				t.Errorf("serviceEgressHostAllowed = %v, %v, want %v", ok, err, tc.want)
			}
			for _, ev := range e.h.audit.snapshot() {
				if ev.Actor == capSponsor {
					t.Errorf("row %s has the sponsor as actor", ev.Action)
				}
			}
		})
	}
}

func (e svcGovEnv) setCapStored(t *testing.T, name string, on bool) {
	t.Helper()
	if _, err := e.st.UpdateServiceIdentity(context.Background(), name, store.ServiceIdentityChange{SponsorCap: &on, By: "seed"}); err != nil {
		t.Fatal(err)
	}
}

// The PATCH hold, by value: a sponsor change or a cap-off on a capped identity is held whole; the rest applies.
func TestPG_ServiceIdentitySponsorCapPatchHold(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capped   bool
		switchOn bool
		body     string
		held     bool
		wantCap  bool // after the PATCH
	}{
		{"new_sponsor_is_held", true, true, `{"sponsor":"` + svcSponsor2 + `","description":"moved"}`, true, true},
		{"same_sponsor_applies", false, true, `{"sponsor":"` + svcSponsor + `"}`, false, false},
		{"cap_off_is_held", true, true, `{"sponsor_cap":false}`, true, true},
		{"cap_off_on_uncapped_applies", false, true, `{"sponsor_cap":false,"description":"d"}`, false, false},
		{"cap_on_applies", false, true, `{"sponsor_cap":true}`, false, true},
		{"description_only_applies", true, true, `{"description":"d"}`, false, true},
		{"same_sponsor_cap_off_is_held", true, true, `{"sponsor":"` + svcSponsor + `","sponsor_cap":false}`, true, true},
		{"switch_off_applies", true, false, `{"sponsor_cap":false}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSvcGovEnv(t)
			e.mustCreate(t, svcName, svcSponsor)
			if tc.capped {
				e.setCapStored(t, svcName, true)
			}
			if tc.switchOn {
				e.on(t)
			}
			w := e.patch(t, e.sec, svcName, tc.body)
			if tc.held {
				e.held(t, w)
			} else if w.Code != http.StatusOK {
				t.Fatalf("PATCH %s = %d %s, want 200", tc.body, w.Code, w.Body.String())
			}
			si := e.stored(t, svcName)
			if si.SponsorCap != tc.wantCap {
				t.Errorf("sponsor_cap after %s = %v, want %v", tc.body, si.SponsorCap, tc.wantCap)
			}
			if tc.held && (si.Sponsor != svcSponsor || si.Description == "moved") {
				t.Errorf("part of a held PATCH applied before approval: %+v", si)
			}
		})
	}
}

// A held cap-off shows sponsor_cap in the proposal and applies on approval, the row carrying the new value.
func TestPG_ServiceIdentitySponsorCapHeldOffApplies(t *testing.T) {
	e := newSvcGovEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	e.setCapStored(t, svcName, true)
	e.on(t)
	ch := e.held(t, e.patch(t, e.sec, svcName, `{"sponsor_cap":false}`))
	var diff struct {
		Changed []string        `json:"changed"`
		Before  json.RawMessage `json:"before"`
		After   json.RawMessage `json:"after"`
	}
	if err := json.Unmarshal(ch.Diff, &diff); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(diff.Changed, "sponsor_cap") || !strings.Contains(string(diff.Before), `"sponsor_cap":true`) || !strings.Contains(string(diff.After), `"sponsor_cap":false`) {
		t.Errorf("diff %s, want sponsor_cap changed from true to false", ch.Diff)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}
	if e.stored(t, svcName).SponsorCap {
		t.Error("the approved cap-off did not apply")
	}
	rows := e.audits("service_identity.update")
	if len(rows) == 0 || dataOf(t, rows[len(rows)-1])["sponsor_cap"] != false {
		t.Errorf("service_identity.update rows %+v, want one carrying sponsor_cap false", rows)
	}
}

func TestPG_ServiceIdentitySponsorCapHeldCreateKeepsCap(t *testing.T) {
	e := newSvcGovEnv(t)
	e.on(t)
	body := `{"name":"` + svcName + `","sponsor":"` + svcSponsor + `","sponsor_cap":true}`
	ch := e.held(t, doSSO(t, e.h.srv, http.MethodPost, "/api/v1/service-identities", e.sec, body))
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", w.Code, w.Body.String())
	}
	if !e.stored(t, svcName).SponsorCap {
		t.Error("the approved create lost sponsor_cap")
	}
	rows := e.audits("service_identity.create")
	if len(rows) != 1 || dataOf(t, rows[0])["sponsor_cap"] != true {
		t.Errorf("service_identity.create rows %+v, want one carrying sponsor_cap true", rows)
	}
}

// capSharedUnit puts the service and its sponsor in one unit, so each has a governed ceiling to meet.
func (e *sponsorCapEnv) capSharedUnit() {
	e.t.Helper()
	u := e.seedProfile("cap-shared", "pypi.org")
	treeMember(e.t, e.govEnv, u, types.CapabilitySubjectUser, e.sponsor, 1, true)
	treeMember(e.t, e.govEnv, u, types.CapabilitySubjectUser, types.ServicePrincipalPrefix+capBot, 1, true)
}

// A restriction that changes only a governance limit for the sponsor still reaches the capped service's checks:
// the exec denial is enforced on the launch path even though no policy knob and no end time differs.
func TestPG_ServiceIdentitySponsorCapEnforcesALimitOnlyTheSponsorHas_Exec(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.capSharedUnit()
	yes := true
	seedRestriction(t, e.govEnv, "cap-no-exec", types.RestrictionSpec{}, types.RestrictionLimits{DenyTaskModeExec: &yes}, userMember(capSponsor))
	posture := func() *runRefusal {
		t.Helper()
		ctx := e.svcCtx()
		c, err := e.srv.effectiveCeiling(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(ctx)
		return e.srv.runGovernancePosture(r, createRunRequest{TaskMode: "exec"}, c, true)
	}
	if posture() != nil {
		t.Fatal("an uncapped service is refused exec by a restriction on its sponsor alone")
	}
	e.setCap(true)
	if posture() == nil {
		t.Error("a capped service is not refused exec that its sponsor is refused")
	}
}

// The same for a numeric maximum only the sponsor has.
func TestPG_ServiceIdentitySponsorCapEnforcesALimitOnlyTheSponsorHas_Maximum(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.capSharedUnit()
	max := 2048
	seedRestriction(t, e.govEnv, "cap-small-disk", types.RestrictionSpec{}, types.RestrictionLimits{MaxEphemeralDiskMiB: &max}, userMember(capSponsor))
	disk := func() int {
		t.Helper()
		c, err := e.srv.effectiveCeiling(e.svcCtx())
		if err != nil {
			t.Fatal(err)
		}
		return ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded()).maxEphemeralDiskMiB
	}
	if got := disk(); got != 0 {
		t.Fatalf("uncapped service's disk maximum = %d, want none", got)
	}
	e.setCap(true)
	if got := disk(); got != max {
		t.Errorf("capped service's disk maximum = %d, want the sponsor's %d", got, max)
	}
}

// A service with no unit of its own, capped by a sponsor whose only bounds are restrictions, is refused as the
// sponsor is on the launch path: a denied placement and a denied exec mode.
func TestPG_ServiceIdentitySponsorCapUnassignedServiceRefusesAsTheSponsorDoes(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	yes := true
	deny := []types.Placement{types.PlacementRemote}
	seedRestriction(t, e.govEnv, "cap-limits", types.RestrictionSpec{},
		types.RestrictionLimits{DenyTaskModeExec: &yes, DenyPlacements: &deny}, userMember(capSponsor))
	e.setCap(true)

	// refusals is what each of the two refuses: the placement door's reason and the exec posture's.
	refusals := func(ctx context.Context) (placement, exec string) {
		t.Helper()
		c, err := e.srv.effectiveCeiling(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if f := e.srv.placementDeniedRefusal(ctx, types.PlacementRemote, c); f != nil && f.decision != nil {
			placement = string(f.decision.Reason) + "|" + f.decision.Target
		}
		r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(ctx)
		if f := e.srv.runGovernancePosture(r, createRunRequest{TaskMode: "exec"}, c, true); f != nil && f.decision != nil {
			exec = string(f.decision.Reason) + "|" + f.decision.Target
		}
		return placement, exec
	}
	sponsorCtx := withHumanIdentity(context.Background(), capSponsor, capSponsorEmail, "user", types.UserTypeStandard, []string{}, false)
	wantPlacement, wantExec := refusals(sponsorCtx)
	if wantPlacement == "" || wantExec == "" {
		t.Fatalf("setup: the sponsor itself is refused placement %q, exec %q, want both refused", wantPlacement, wantExec)
	}
	gotPlacement, gotExec := refusals(e.svcCtx())
	if gotPlacement != wantPlacement || gotExec != wantExec {
		t.Errorf("capped unassigned service refused placement %q, exec %q; the sponsor is refused %q and %q", gotPlacement, gotExec, wantPlacement, wantExec)
	}
	e.setCap(false)
	if p, x := refusals(e.svcCtx()); p != "" || x != "" {
		t.Errorf("uncapped service refused placement %q, exec %q by a restriction on its sponsor", p, x)
	}
}

// A domain taken off the sign-in allowlist after the sponsor's last sign-in gives the sponsor no authority, even
// with a role mapping that still matches: the cap refuses as the sponsor's own sign-in would now be refused.
func TestPG_ServiceIdentitySponsorCapDropsADomainRemovedFromTheAllowlist(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.setCap(true)
	withDomains := func(domains ...string) *oidc.Authenticator {
		return newPeopleAuth(t, func(c *oidc.Config) { c.AllowedEmailDomains = domains })
	}
	e.srv.cfg.OIDC = withDomains("corp.example")
	if err := e.pg.PutPrincipalSignInVerified(context.Background(), capSponsor, capSponsorEmail, []string{}, nil, false, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.effectiveCeiling(e.svcCtx()); err != nil {
		t.Fatalf("the sponsor's domain is on the allowlist: %v", err)
	}
	e.srv.cfg.OIDC = withDomains("other.example")
	_, err := e.srv.effectiveCeiling(e.svcCtx())
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.cause != sponsorCauseSignInRefused {
		t.Errorf("err = %v, want service_sponsor_unresolved cause sign_in_refused", err)
	}
}

// capMember puts who in unit, until end as an elevation, or permanently when end is nil. An elevation is written
// as an approval writes it: the upsert keeps no end (a written membership is permanent).
func (e *sponsorCapEnv) capMember(unit types.GovernanceUnit, who string, end *time.Time) {
	e.t.Helper()
	m := types.GovernanceMembership{SubjectType: types.CapabilitySubjectUser, Subject: who, UnitID: unit.ID, Priority: 1, CreatedBy: "seed"}
	if end != nil {
		m.ID, m.CreatedAt, m.ExpiresAt = uuid.New(), time.Now().UTC(), end
		if err := store.InsertGovernanceMembershipQ(context.Background(), e.pool, m); err != nil {
			e.t.Fatal(err)
		}
		return
	}
	if _, err := e.pg.UpsertGovernanceMembership(context.Background(), m); err != nil {
		e.t.Fatal(err)
	}
}

// capOf stores the run a launch under ctx would capture, reads it back, and returns the stored lifetime cap, its
// source and the run's end: what the database holds, not what captureRunLimits built.
func (e *sponsorCapEnv) capOf(ctx context.Context) (capAt *time.Time, source types.LimitSource, endsAt *time.Time) {
	e.t.Helper()
	c, err := e.srv.effectiveCeiling(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	id := uuid.New()
	now := time.Now().UTC()
	run := types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: types.ServicePrincipalPrefix + capBot, Agent: "claude-code", Task: "t",
		ConfinementClass: types.CC2, State: types.RunStopped, SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(), RunnerTarget: "docker"}
	e.srv.captureRunLimits(&run, c, nil)
	if _, err := e.pg.CreateRun(context.Background(), run); err != nil {
		e.t.Fatal(err)
	}
	got, err := e.pg.GetRun(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return got.LifetimeCapAt, got.LifetimeCapSource, got.EndsAt
}

// The earliest membership end of the service and its sponsor caps the run, whichever holds it.
func TestPG_ServiceIdentitySponsorCapRunCapIsTheEarlierElevation(t *testing.T) {
	soon := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	later := soon.Add(3 * time.Hour)
	for _, tc := range []struct {
		name            string
		service, sponsr *time.Time
		want            *time.Time
	}{
		{"permanent_service_temporary_sponsor", nil, &soon, &soon},
		{"shorter_service_elevation", &soon, &later, &soon},
		{"shorter_sponsor_elevation", &later, &soon, &soon},
		{"neither_temporary", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
			shared := e.seedProfile("cap-elevated", "pypi.org")
			e.capMember(shared, types.ServicePrincipalPrefix+capBot, tc.service)
			e.capMember(shared, capSponsor, tc.sponsr)
			e.setCap(true)
			// An elevation is a context only when the launch names its unit.
			ctx := withContextChoice(e.svcCtx(), contextChoice{RunIn: shared.ID})
			capAt, source, endsAt := e.capOf(ctx)
			switch {
			case tc.want == nil && (capAt != nil || endsAt != nil):
				t.Errorf("stored cap %v from %q, end %v, want neither", capAt, source, endsAt)
			case tc.want != nil && (capAt == nil || !capAt.Equal(*tc.want) || source != types.LimitSourceElevation):
				t.Errorf("stored cap %v from %q, want %v from %q", capAt, source, tc.want, types.LimitSourceElevation)
			case tc.want != nil && (endsAt == nil || !endsAt.Equal(*tc.want)):
				t.Errorf("stored end %v, want the cap %v", endsAt, tc.want)
			}
		})
	}
}

// The sponsor resolves from the whole sign-in record: a role the groups cap pushed out of the group list is
// kept beside it, and the cap reads it, so the service agrees with the sponsor's own derivation.
func TestPG_ServiceIdentitySponsorCapReadsTheRolesKeptBesideTheGroups(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	ctx := context.Background()
	if _, err := e.pg.UpsertRoleMapping(ctx, types.RoleMapping{Value: "cap-sec-admins", Role: oidc.RoleSecurityAdmin, CreatedBy: "seed"}); err != nil {
		t.Fatal(err)
	}
	// The mapped role is in the roles claim and not in the (trimmed) group list.
	if err := e.pg.PutPrincipalSignIn(ctx, capSponsor, capSponsorEmail, []string{"unrelated"}, []string{"cap-sec-admins"}, true); err != nil {
		t.Fatal(err)
	}
	id, err := e.srv.resolveSponsorIdentity(ctx, capSponsor)
	if err != nil || id.role != oidc.RoleSecurityAdmin {
		t.Fatalf("sponsor resolved as role %q, %v; want %q from the kept roles claim", id.role, err, oidc.RoleSecurityAdmin)
	}
	rec, err := e.pg.GetSignInRecord(ctx, capSponsor)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := e.pg.ListRoleMappings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	userTypes, err := e.pg.ListUserTypes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if direct := e.srv.deriveRecordRole(toOIDCRoleMappings(rows), userTypes, rec.Roles, rec.Groups, rec.Email); direct.Role != id.role {
		t.Errorf("sponsor's own derivation %q, the cap's %q: they must agree", direct.Role, id.role)
	}
	// A record from before the roles claim was kept derives from the groups alone, as it did.
	if _, err := e.pool.Exec(ctx, `UPDATE principal_groups SET roles = NULL WHERE principal = $1`, capSponsor); err != nil {
		t.Fatal(err)
	}
	if legacy, err := e.srv.resolveSponsorIdentity(ctx, capSponsor); err != nil || legacy.role == oidc.RoleSecurityAdmin {
		t.Errorf("legacy record resolved as role %q, %v; want the groups-only derivation", legacy.role, err)
	}
}

// A verified-email requirement turned on after the sponsor's sign-in refuses the cap until they sign in again:
// the record from before it kept the claim has no positive verification, and a record that kept one is admitted.
func TestPG_ServiceIdentitySponsorCapRequiresStoredEmailVerification(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.setCap(true)
	ctx := context.Background()
	e.srv.cfg.OIDC = newPeopleAuth(t, func(c *oidc.Config) { c.RequireEmailVerified = true })
	refused := func() bool {
		_, err := e.srv.effectiveCeiling(e.svcCtx())
		var u *errServiceSponsorUnresolved
		return errors.As(err, &u) && u.cause == sponsorCauseSignInRefused
	}
	// newSponsorCapEnv's record was written without the claim (as a record from before it was kept).
	if !refused() {
		t.Error("a record with no stored verification was admitted under RequireEmailVerified")
	}
	if err := e.pg.PutPrincipalSignInVerified(ctx, capSponsor, capSponsorEmail, []string{}, nil, false, true); err != nil {
		t.Fatal(err)
	}
	if refused() {
		t.Error("a record with a stored verification was refused under RequireEmailVerified")
	}
	// Without the requirement the unverified record resolves as before.
	if err := e.pg.PutPrincipalSignInVerified(ctx, capSponsor, capSponsorEmail, []string{}, nil, false, false); err != nil {
		t.Fatal(err)
	}
	e.srv.cfg.OIDC = newPeopleAuth(t)
	if refused() {
		t.Error("an unverified record was refused with no verified-email requirement")
	}
}

// A capped service with no unit, whose sponsor names no push rule, is put in the Default unit by the meet's refuse,
// so a stored policy that holds an unattended push is clamped to refuse as the sponsor's own run would be.
func TestPG_ServiceIdentitySponsorCapUnassignedServiceRefusesAStoredUnattendedHold(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail, func(c *Config) { c.DefaultPolicy.PushRules = nil })
	e.setCap(true)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil {
		t.Fatal(err)
	}
	if !restrictionDefaultUnit(c.Unit) {
		t.Fatalf("capped unassigned service's unit = %v, want the Default unit", c.Unit)
	}
	row, err := e.pg.CreatePolicy(t.Context(), types.RunPolicy{Name: "cap-hold-row", Spec: *pushHoldPolicy(types.HoldUnattendedHold)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := e.svcCtx()
	req := createRunRequest{Agent: "claude-code", Repo: "acme/widgets", PolicyID: &row.ID}
	spec, _, _, _, ok := e.srv.resolveRunPolicy(ctx, httptest.NewRecorder(), governReq(ctx), &req, true)
	if !ok {
		t.Fatal("resolve refused the request")
	}
	if spec.PushRules == nil || spec.PushRules.HoldUnattended != types.HoldUnattendedRefuse {
		t.Errorf("stored hold resolved to push_rules %+v, want hold_unattended %q", spec.PushRules, types.HoldUnattendedRefuse)
	}
}
