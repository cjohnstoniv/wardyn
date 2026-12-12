// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The pins of the sponsor cap with more than one sponsor: a capped service identity is bounded by the strictest
// of all its current sponsors, the first sponsor who blocks refuses and is named, and with one sponsor every
// answer is the one that sponsor alone gives.

const (
	capCoSponsor      = "cap-cosponsor"
	capCoSponsorEmail = "cap-cosponsor@corp.example"
	capAdminEmail     = "boss@corp.example" // an admin in newPeopleAuth: ungoverned while admin runs are
	capHostA          = "a.example"
	capHostB          = "b.example"
	capHostC          = "c.example"
	capThird          = "cap-third-sponsor"
	capThirdEmail     = "cap-third-sponsor@corp.example"
)

// coSponsorState is what coSponsorStore reports and counts: the identity's co-sponsors, set by the test, and
// the sign-in record reads made.
type coSponsorState struct {
	co      []types.ServiceSponsorship
	signIns int
}

// coSponsorStore is the Postgres store with the service identity's co-sponsors as the test sets them, and a
// count of the sign-in record reads.
type coSponsorStore struct {
	PG store.PG
	st *coSponsorState
}

func (s coSponsorStore) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	si, err := s.PG.GetServiceIdentity(ctx, name)
	if err == nil && len(s.st.co) > 0 {
		si.CoSponsors = slices.Clone(s.st.co)
	}
	return si, err
}

func (s coSponsorStore) GetSignInRecord(ctx context.Context, principal string) (store.SignInRecord, error) {
	s.st.signIns++
	return s.PG.GetSignInRecord(ctx, principal)
}

// newCoSponsorCapEnv is newSponsorCapEnv with a second person, capCoSponsor, signed in as coSponsorEmail and
// reported as capBot's co-sponsor. The cap is on.
func newCoSponsorCapEnv(t *testing.T, sponsorEmail, coSponsorEmail string, mutate ...func(*Config)) (*sponsorCapEnv, *coSponsorState) {
	t.Helper()
	st := &coSponsorState{}
	mutate = append(slices.Clone(mutate), func(c *Config) { c.Store = overPG(coSponsorStore{PG: c.Store.(store.PG), st: st}) })
	e := newSponsorCapEnv(t, capSponsor, sponsorEmail, mutate...)
	e.signInAs(capCoSponsor, coSponsorEmail)
	st.co = []types.ServiceSponsorship{{Sponsor: capCoSponsor, Since: time.Now()}}
	e.setCap(true)
	return e, st
}

// signInAs records principal's login identity and last sign-in as email.
func (e *sponsorCapEnv) signInAs(principal, email string) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.pg.IssueLoginIdentity(ctx, store.LoginIdentity{Principal: principal, Issuer: "https://idp.example", TenantID: "t",
		ObjectID: "o-" + principal, Email: email}, time.Now()); err != nil {
		e.t.Fatal(err)
	}
	if err := e.pg.PutPrincipalGroups(ctx, principal, "", email, []string{}, false, time.Time{}); err != nil {
		e.t.Fatal(err)
	}
}

// signOut deletes principal's sign-in record, so their access cannot be read.
func (e *sponsorCapEnv) signOut(principal string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM principal_groups WHERE principal = $1`, principal); err != nil {
		e.t.Fatal(err)
	}
}

// denyFor is a restriction denying host to principal alone.
func (e *sponsorCapEnv) denyFor(principal, host string) {
	e.t.Helper()
	seedRestriction(e.t, e.govEnv, "deny-"+principal+"-"+strings.ReplaceAll(host, ".", "-"), types.RestrictionSpec{DeniedDomains: strs(host)},
		types.RestrictionLimits{}, userMember(principal))
}

// blockedBy are the authz.denied rows with reason that name who as the blocking sponsor.
func (e *sponsorCapEnv) blockedBy(reason authz.Reason, who string) []types.AuditEvent {
	return slices.DeleteFunc(e.refusals(reason), func(ev types.AuditEvent) bool {
		return !strings.Contains(string(ev.Data), `"sponsor_blocking":"`+who+`"`)
	})
}

// chain is capBot's ceiling below the boundary before the cap, for ctx.
func (e *sponsorCapEnv) chain(ctx context.Context) governanceCeiling {
	e.t.Helper()
	c, err := e.srv.resolveChainCeiling(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// sponsorMeet is c met with capSponsor's ceiling alone: the answer the cap gave before it read co-sponsors.
func (e *sponsorCapEnv) sponsorMeet(ctx context.Context, c governanceCeiling) governanceCeiling {
	e.t.Helper()
	want, err := e.srv.meetSponsorCeiling(ctx, capSponsor, c)
	if err != nil {
		e.t.Fatal(err)
	}
	return want
}

// capWarnings are the sponsor cap's warnings in w.
func capWarnings(w []string) []string {
	return slices.DeleteFunc(slices.Clone(w), func(x string) bool { return !strings.HasPrefix(x, "the sponsor cap narrowed ") })
}

func TestPG_SponsorCapAllSponsors_SoleSponsorIsTheSponsorsOwnMeet(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.denyFor(capSponsor, capHostA)
	e.setCap(true)
	ctx := e.svcCtx()
	c := e.chain(ctx)
	got, err := e.srv.sponsorCapCeiling(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.sponsorMeet(ctx, c); !reflect.DeepEqual(got, want) {
		t.Errorf("sole sponsor ceiling\n got %+v\nwant %+v (the sponsor's own meet)", got, want)
	}
	if !deniedHost(got, capHostA) || len(capWarnings(got.Warnings)) == 0 {
		t.Errorf("sole sponsor: denied %v, warnings %v; want %s denied with a cap warning", got.Spec.DeniedDomains, got.Warnings, capHostA)
	}
	e.signOut(capSponsor)
	if _, err := e.srv.sponsorCapCeiling(e.svcCtx(), c); err == nil {
		t.Fatal("a sole sponsor with no sign-in record admitted the request")
	}
	if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capSponsor)) != 1 {
		t.Errorf("rows %+v, want one naming the sponsor as sponsor_blocking", rows)
	}
}

func TestPG_SponsorCapAllSponsors_CoSponsorNarrows(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.denyFor(capCoSponsor, capHostB)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil {
		t.Fatal(err)
	}
	if !deniedHost(c, capHostB) {
		t.Errorf("denied %v, want %s: the co-sponsor's narrowing applies", c.Spec.DeniedDomains, capHostB)
	}
	t.Run("both_narrow_one_knob_warn_once", func(t *testing.T) {
		e.denyFor(capSponsor, capHostA)
		ctx := e.svcCtx()
		c := e.chain(ctx)
		c.Warnings = append(slices.Clone(c.Warnings), "carried twice", "carried twice")
		got, err := e.srv.sponsorCapCeiling(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if !deniedHost(got, capHostA) || !deniedHost(got, capHostB) {
			t.Errorf("denied %v, want both %s and %s", got.Spec.DeniedDomains, capHostA, capHostB)
		}
		cw := capWarnings(got.Warnings)
		if len(cw) == 0 || len(slices.Compact(slices.Sorted(slices.Values(cw)))) != len(cw) {
			t.Errorf("cap warnings %v, want each once", cw)
		}
		n := 0
		for _, w := range got.Warnings {
			if w == "carried twice" {
				n++
			}
		}
		if n != 2 {
			t.Errorf("warnings %v carry the repeated warning %d times, want the 2 it came in with", got.Warnings, n)
		}
	})
}

func TestPG_SponsorCapAllSponsors_SponsorNarrows(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.denyFor(capSponsor, capHostA)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil || !deniedHost(c, capHostA) {
		t.Errorf("denied %v, %v; want %s: the sponsor's narrowing applies", c.Spec.DeniedDomains, err, capHostA)
	}
}

// The sponsor's meet leaves remote placements denied and the co-sponsor's denies local ones: nothing is left.
func TestPG_SponsorCapAllSponsors_DisjointRefusesNamingTheBlocker(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	mk := func(name string, deny types.Placement) types.GovernanceUnit {
		u, err := e.pg.UpsertGovernanceUnit(context.Background(), types.GovernanceUnit{Name: name, CreatedBy: "seed",
			Ceiling: types.RunPolicySpec{AllowedDomains: []string{"pypi.org"}, MinConfinementClass: types.CC2},
			Limits:  types.GovernanceLimits{DenyPlacements: []types.Placement{deny}}})
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	noRemote := mk("cap-no-remote", types.PlacementRemote)
	treeMember(t, e.govEnv, noRemote, types.CapabilitySubjectUser, types.ServicePrincipalPrefix+capBot, 1, true)
	treeMember(t, e.govEnv, noRemote, types.CapabilitySubjectUser, capSponsor, 1, true)
	treeMember(t, e.govEnv, mk("cap-no-local", types.PlacementLocal), types.CapabilitySubjectUser, capCoSponsor, 1, true)
	_, err := e.srv.effectiveCeiling(e.svcCtx())
	var conflict *errServiceSponsorCapConflict
	if !errors.As(err, &conflict) || conflict.sponsor != capCoSponsor {
		t.Fatalf("err = %v, want service_sponsor_cap_conflict blocked by the co-sponsor", err)
	}
	rows := e.refusals(authz.ReasonServiceSponsorCapConflict)
	if len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorCapConflict, capCoSponsor)) != 1 {
		t.Errorf("rows %+v, want one authz.denied naming the co-sponsor as sponsor_blocking", rows)
	}
}

func TestPG_SponsorCapAllSponsors_UngovernedCoSponsorBoundsNothing(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capAdminEmail, func(c *Config) { c.GovernAdminRuns = false })
	e.denyFor(capSponsor, capHostA)
	e.denyFor(capCoSponsor, capHostB)
	ctx := e.svcCtx()
	c := e.chain(ctx)
	got, err := e.srv.sponsorCapCeiling(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.sponsorMeet(ctx, c); !reflect.DeepEqual(got, want) || deniedHost(got, capHostB) {
		t.Errorf("ceiling\n got %+v\nwant %+v (the sponsor's meet alone)", got, want)
	}
}

func TestPG_SponsorCapAllSponsors_UnresolvedCoSponsorRefuses(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.signOut(capCoSponsor)
	_, err := e.srv.effectiveCeiling(e.svcCtx())
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.cause != sponsorCauseNoSignIn || u.sponsor != capCoSponsor || err.Error() != serviceSponsorUnresolvedMsg {
		t.Fatalf("err = %v, want service_sponsor_unresolved for the co-sponsor with cause no_sign_in", err)
	}
	rows := e.blockedBy(authz.ReasonServiceSponsorUnresolved, capCoSponsor)
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"cause":"`+sponsorCauseNoSignIn+`"`) {
		t.Errorf("rows %+v, want one naming the co-sponsor as sponsor_blocking with cause no_sign_in", e.refusals(authz.ReasonServiceSponsorUnresolved))
	}
}

// coSponsorRow inserts a co-sponsor row of capBot for principal: granted under the current sponsorship (granted_under
// is sponsor_since) when current, else under one an hour earlier.
func (e *sponsorCapEnv) coSponsorRow(principal string, current bool) {
	e.t.Helper()
	at := "sponsor_since - interval '1 hour'"
	if current {
		at = "sponsor_since"
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO service_identity_sponsors (service_name, sponsor, since, granted_under)
		SELECT name, $2::text, `+at+`, `+at+` FROM service_identities WHERE name = $1`, capBot, principal); err != nil {
		e.t.Fatal(err)
	}
}

// A co-sponsor row granted under an earlier sponsorship is not a sponsor: the store leaves it out.
func TestPG_SponsorCapAllSponsors_StaleEpochRowIsNotASponsor(t *testing.T) {
	e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	st.co = nil
	e.coSponsorRow(capCoSponsor, false)
	e.denyFor(capCoSponsor, capHostB)
	ctx := e.svcCtx()
	si, err := e.srv.serviceRecord(ctx, capBot)
	if err != nil {
		t.Fatal(err)
	}
	if got := si.Sponsors(); !slices.Equal(got, []string{capSponsor}) {
		t.Fatalf("sponsors %v, want only %s", got, capSponsor)
	}
	c := e.chain(ctx)
	got, err := e.srv.sponsorCapCeiling(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.sponsorMeet(ctx, c); !reflect.DeepEqual(got, want) || deniedHost(got, capHostB) {
		t.Errorf("ceiling\n got %+v\nwant %+v (the sponsor's meet alone)", got, want)
	}
}

// A co-sponsor row granted under the current sponsorship is a sponsor: the store joins it to the identity's row, and
// that co-sponsor's narrowing applies. The control for the stale row above.
func TestPG_SponsorCapAllSponsors_CurrentEpochRowIsASponsor(t *testing.T) {
	e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	st.co = nil
	e.coSponsorRow(capCoSponsor, true)
	e.denyFor(capCoSponsor, capHostB)
	ctx := e.svcCtx()
	si, err := e.srv.serviceRecord(ctx, capBot)
	if err != nil {
		t.Fatal(err)
	}
	if got := si.Sponsors(); !slices.Equal(got, []string{capSponsor, capCoSponsor}) {
		t.Fatalf("sponsors %v, want %s and %s", got, capSponsor, capCoSponsor)
	}
	c, err := e.srv.effectiveCeiling(ctx)
	if err != nil || !deniedHost(c, capHostB) {
		t.Errorf("denied %v, %v; want %s: the co-sponsor's narrowing applies", c.Spec.DeniedDomains, err, capHostB)
	}
}

// With three sponsors each one's narrowing applies, and a third who cannot be read refuses and is the one named.
func TestPG_SponsorCapAllSponsors_ThreeSponsors(t *testing.T) {
	e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.signInAs(capThird, capThirdEmail)
	st.co = append(st.co, types.ServiceSponsorship{Sponsor: capThird, Since: time.Now()})
	e.denyFor(capSponsor, capHostA)
	e.denyFor(capCoSponsor, capHostB)
	e.denyFor(capThird, capHostC)
	c, err := e.srv.effectiveCeiling(e.svcCtx())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{capHostA, capHostB, capHostC} {
		if !deniedHost(c, h) {
			t.Errorf("denied %v, want %s: every sponsor's narrowing applies", c.Spec.DeniedDomains, h)
		}
	}
	e.signOut(capThird)
	_, err = e.srv.effectiveCeiling(e.svcCtx())
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.sponsor != capThird {
		t.Fatalf("err = %v, want service_sponsor_unresolved for the third sponsor", err)
	}
	if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capThird)) != 1 {
		t.Errorf("rows %+v, want one naming the third sponsor as sponsor_blocking", rows)
	}
}

// The sponsor is asked before any co-sponsor: when neither can be read, the sponsor's refusal is the one recorded.
func TestPG_SponsorCapAllSponsors_SponsorFailsFirst(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	ctx := e.svcCtx()
	c := e.chain(ctx)
	e.signOut(capSponsor)
	e.signOut(capCoSponsor)
	_, err := e.srv.sponsorCapCeiling(ctx, c)
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.sponsor != capSponsor {
		t.Fatalf("err = %v, want service_sponsor_unresolved for the sponsor", err)
	}
	rows := e.refusals(authz.ReasonServiceSponsorUnresolved)
	if len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capSponsor)) != 1 {
		t.Errorf("rows %+v, want one naming the sponsor as sponsor_blocking", rows)
	}
}

func TestPG_SponsorCapAllSponsors_RemovedCoSponsorBoundsNothing(t *testing.T) {
	e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.denyFor(capCoSponsor, capHostB)
	if c, err := e.srv.effectiveCeiling(e.svcCtx()); err != nil || !deniedHost(c, capHostB) {
		t.Fatalf("before the removal: denied %v, %v; want %s", c.Spec.DeniedDomains, err, capHostB)
	}
	st.co = nil
	ctx := e.svcCtx()
	c := e.chain(ctx)
	got, err := e.srv.sponsorCapCeiling(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.sponsorMeet(ctx, c); !reflect.DeepEqual(got, want) || deniedHost(got, capHostB) {
		t.Errorf("ceiling\n got %+v\nwant %+v (the sponsor's meet alone)", got, want)
	}
}

func TestPG_SponsorCapAllSponsors_CapOffReadsNoSponsor(t *testing.T) {
	e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
	e.setCap(false)
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	if _, err := e.srv.effectiveCeiling(e.svcCtx()); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.srv.newCapBatch(e.svcCtx()).allowed(e.svcCtx(), capEgressHost, capHost); err != nil || !ok {
		t.Errorf("uncapped decide = %v, %v, want allowed", ok, err)
	}
	if _, rerr := e.srv.sponsorCapRevive(memberCtxFor("reviver"), run, ownerCeiling{}); rerr != nil {
		t.Errorf("uncapped revive = %+v", rerr)
	}
	if ok, err := e.srv.serviceEgressHostAllowed(context.Background(), run, capHost); err != nil || !ok {
		t.Errorf("uncapped approval rule = %v, %v, want true", ok, err)
	}
	if st.signIns != 0 {
		t.Errorf("%d sign-in record reads with the cap off, want none", st.signIns)
	}
	e.setCap(true)
	if _, err := e.srv.effectiveCeiling(e.svcCtx()); err != nil {
		t.Fatal(err)
	}
	if st.signIns < 2 {
		t.Errorf("%d sign-in record reads with the cap on, want one per sponsor", st.signIns)
	}
}

func TestPG_SponsorCapAllSponsors_DecideNeedsEverySponsor(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
	e.grantHost(capSponsor, capHost)
	ctx := e.svcCtx()
	if ok, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost); err != nil || ok {
		t.Errorf("decide = %v, %v, want denied: the co-sponsor is not granted the host", ok, err)
	}
	e.grantHost(capCoSponsor, capHost)
	if ok, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost); err != nil || !ok {
		t.Errorf("decide = %v, %v, want allowed once every sponsor is granted the host", ok, err)
	}
}

func TestPG_SponsorCapAllSponsors_DecideSoleSponsor(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
	e.setCap(true)
	ctx := e.svcCtx()
	if ok, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost); err != nil || ok {
		t.Errorf("decide = %v, %v, want denied: the sponsor is not granted the host", ok, err)
	}
	e.grantHost(capSponsor, capHost)
	b := e.srv.newCapBatch(ctx)
	if ok, err := b.allowed(ctx, capEgressHost, capHost); err != nil || !ok {
		t.Errorf("decide = %v, %v, want allowed", ok, err)
	}
	if len(b.sponsors) != 1 || len(b.sponsorIDs) != 1 || b.sponsorIDs[0].sub != capSponsor {
		t.Errorf("batch holds %d sponsor batches for %+v, want the sponsor's one", len(b.sponsors), b.sponsorIDs)
	}
	e.signOut(capSponsor)
	if _, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost); err == nil {
		t.Error("a sole sponsor with no sign-in record admitted the decide")
	}
	if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capSponsor)) != 1 {
		t.Errorf("rows %+v, want one naming the sponsor as sponsor_blocking", rows)
	}
}

func TestPG_SponsorCapAllSponsors_DecideUnresolvedCoSponsor(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
	for _, h := range []string{capHostA, capHostB} {
		e.grantHost(types.ServicePrincipalPrefix+capBot, h)
		e.grantHost(capSponsor, h)
		e.grantHost(capCoSponsor, h)
	}
	e.signOut(capCoSponsor)
	ctx := e.svcCtx()
	b := e.srv.newCapBatch(ctx)
	for _, h := range []string{capHostA, capHostB} {
		ok, err := b.allowed(ctx, capEgressHost, h)
		var u *errServiceSponsorUnresolved
		if ok || !errors.As(err, &u) || u.sponsor != capCoSponsor {
			t.Errorf("decide %s = %v, %v, want the co-sponsor's resolve error", h, ok, err)
		}
	}
	if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 1 || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capCoSponsor)) != 1 {
		t.Errorf("rows %+v, want one for the batch naming the co-sponsor as sponsor_blocking", rows)
	}
}

func TestPG_SponsorCapAllSponsors_DecideUngovernedCoSponsor(t *testing.T) {
	e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capAdminEmail, func(c *Config) { c.GovernAdminRuns = false })
	e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
	e.grantHost(capSponsor, capHost)
	ctx := e.svcCtx()
	if ok, err := e.srv.newCapBatch(ctx).allowed(ctx, capEgressHost, capHost); err != nil || !ok {
		t.Errorf("decide = %v, %v, want allowed: an ungoverned co-sponsor bounds nothing", ok, err)
	}
}

func TestPG_SponsorCapAllSponsors_Revive(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	reviver := memberCtxFor("reviver")
	in := ownerCeiling{deny: []string{"pre.example"}}
	t.Run("every_sponsors_denies", func(t *testing.T) {
		e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
		e.denyFor(capSponsor, capHostA)
		e.denyFor(capCoSponsor, capHostB)
		got, rerr := e.srv.sponsorCapRevive(reviver, run, in)
		if rerr != nil || !slices.Contains(got.deny, capHostA) || !slices.Contains(got.deny, capHostB) {
			t.Errorf("revive = %+v, %v, want %s and %s denied", got, rerr, capHostA, capHostB)
		}
	})
	t.Run("sole_sponsor_governed", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.denyFor(capSponsor, capHostA)
		e.setCap(true)
		got, rerr := e.srv.sponsorCapRevive(reviver, run, in)
		sc, err := e.srv.sponsorChainCeiling(reviver, sponsorIdentityOf(t, e, capSponsor), runContextChoice(run))
		if err != nil {
			t.Fatal(err)
		}
		if want := in.withSponsorDenies(sc); rerr != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("revive = %+v, %v, want %+v (the sponsor's denies folded)", got, rerr, want)
		}
	})
	t.Run("sole_sponsor_ungoverned", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capAdminEmail, func(c *Config) { c.GovernAdminRuns = false })
		e.denyFor(capSponsor, capHostA)
		e.setCap(true)
		if got, rerr := e.srv.sponsorCapRevive(reviver, run, in); rerr != nil || !reflect.DeepEqual(got, in) {
			t.Errorf("revive = %+v, %v, want %+v unchanged", got, rerr, in)
		}
	})
	t.Run("unresolved_co_sponsor", func(t *testing.T) {
		e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
		e.signOut(capCoSponsor)
		_, rerr := e.srv.sponsorCapRevive(reviver, run, in)
		if rerr == nil || rerr.status != http.StatusForbidden || rerr.reason != string(authz.ReasonServiceSponsorUnresolved) {
			t.Fatalf("revive = %+v, want 403 service_sponsor_unresolved", rerr)
		}
		rows := e.refusals(authz.ReasonServiceSponsorUnresolved)
		if len(rows) != 1 || rows[0].Actor != "reviver" || len(e.blockedBy(authz.ReasonServiceSponsorUnresolved, capCoSponsor)) != 1 {
			t.Errorf("rows %+v, want one by the reviver naming the co-sponsor as sponsor_blocking", rows)
		}
	})
	t.Run("ungoverned_co_sponsor", func(t *testing.T) {
		e, _ := newCoSponsorCapEnv(t, capSponsorEmail, capAdminEmail, func(c *Config) { c.GovernAdminRuns = false })
		e.denyFor(capSponsor, capHostA)
		e.denyFor(capCoSponsor, capHostB)
		got, rerr := e.srv.sponsorCapRevive(reviver, run, ownerCeiling{})
		if rerr != nil || !slices.Contains(got.deny, capHostA) || slices.Contains(got.deny, capHostB) {
			t.Errorf("revive = %+v, %v, want %s denied and %s not", got, rerr, capHostA, capHostB)
		}
	})
}

// sponsorIdentityOf is principal as the cap resolves them.
func sponsorIdentityOf(t *testing.T, e *sponsorCapEnv, principal string) sponsorIdentity {
	t.Helper()
	id, err := e.srv.resolveSponsorIdentity(context.Background(), principal)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPG_SponsorCapAllSponsors_ApprovalRule(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + capBot}
	for _, tc := range []struct {
		name               string
		coSponsor, granted bool
		coSignedIn         bool
		want               bool
	}{
		{"co_sponsor_lacks_host", true, false, true, false},
		{"co_sponsor_unresolved", true, true, false, false},
		{"every_sponsor_granted", true, true, true, true},
		{"sole_sponsor_granted", false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, st := newCoSponsorCapEnv(t, capSponsorEmail, capCoSponsorEmail)
			if !tc.coSponsor {
				st.co = nil
			}
			e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
			e.grantHost(capSponsor, capHost)
			if tc.granted {
				e.grantHost(capCoSponsor, capHost)
			}
			if !tc.coSignedIn {
				e.signOut(capCoSponsor)
			}
			ok, err := e.srv.serviceEgressHostAllowed(context.Background(), run, capHost)
			if err != nil || ok != tc.want {
				t.Errorf("serviceEgressHostAllowed = %v, %v, want %v with a nil error", ok, err, tc.want)
			}
		})
	}
	t.Run("sole_sponsor_lacks_host", func(t *testing.T) {
		e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
		e.grantHost(types.ServicePrincipalPrefix+capBot, capHost)
		e.setCap(true)
		if ok, err := e.srv.serviceEgressHostAllowed(context.Background(), run, capHost); err != nil || ok {
			t.Errorf("serviceEgressHostAllowed = %v, %v, want false", ok, err)
		}
	})
}

func TestPG_SponsorCapAllSponsors_AdmitsNoSignIn(t *testing.T) {
	e := newSponsorCapEnv(t, capSponsor, capSponsorEmail)
	err := e.srv.sponsorCapAdmits(context.Background(), "nobody")
	var u *errServiceSponsorUnresolved
	if !errors.As(err, &u) || u.cause != sponsorCauseNoSignIn || u.sponsor != "nobody" {
		t.Fatalf("sponsorCapAdmits = %v, want service_sponsor_unresolved for nobody with cause no_sign_in", err)
	}
	if rows := e.refusals(authz.ReasonServiceSponsorUnresolved); len(rows) != 0 {
		t.Errorf("rows %+v, want none: the caller records", rows)
	}
	if err := e.srv.sponsorCapAdmits(context.Background(), capSponsor); err != nil {
		t.Errorf("sponsorCapAdmits(signed-in sponsor) = %v, want nil", err)
	}
}
