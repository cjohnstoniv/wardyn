// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The pins of restrictions over every user type a person's sign-in matches (#4073). The person's groups
// match contractor (priority 1), intern (priority 2) and engineer (priority 10), so their session is
// stamped engineer; R names user_type contractor and denies x.example.

const utSub = "sub-ut-person"

// countingRoleMappings is the role mappings the authenticator reads, counting each read: a derivation
// reads them once.
type countingRoleMappings struct {
	rows  []oidc.RoleMapping
	reads *atomic.Int32
}

func (c countingRoleMappings) ListRoleMappings(context.Context) ([]oidc.RoleMapping, error) {
	c.reads.Add(1)
	return slices.Clone(c.rows), nil
}

type utEnv struct {
	*govEnv
	reads *atomic.Int32
	now   *time.Time
}

// newUTEnv is a govEnv whose authenticator derives over the role mappings above and the store's user
// types, with a clock the test moves. withR seeds R.
func newUTEnv(t *testing.T, mode string, withR bool, mutate ...func(*Config)) (*utEnv, types.Restriction) {
	t.Helper()
	t.Setenv(envIdentityNarrowing, mode)
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	for _, ut := range []types.UserType{{ID: "contractor", Priority: 1}, {ID: "intern", Priority: 2}, {ID: "engineer", Priority: 10}} {
		ut.Name, ut.CreatedBy = ut.ID, "seed"
		if _, err := pg.CreateUserType(context.Background(), ut); err != nil {
			t.Fatalf("seed user type %s: %v", ut.ID, err)
		}
	}
	reads := &atomic.Int32{}
	mappings := countingRoleMappings{reads: reads, rows: []oidc.RoleMapping{
		{Value: "ut-contractors", Role: oidc.RoleUser, UserType: "contractor"},
		{Value: "ut-interns", Role: oidc.RoleUser, UserType: "intern"},
		{Value: "ut-engineers", Role: oidc.RoleUser, UserType: "engineer"},
	}}
	auth := newAccessAuth(t, nil, "", nil, nil, func(c *oidc.Config) { c.RoleMappings, c.UserTypes = mappings, pg })
	now := time.Now().UTC()
	opts := append([]func(*Config){func(c *Config) {
		c.OIDC = auth
		c.Now = func() time.Time { return now }
	}}, mutate...)
	e := &utEnv{govEnv: newGovEnvOn(t, pool, opts...), reads: reads, now: &now}
	var r types.Restriction
	if withR {
		r = seedRestriction(t, e.govEnv, "ut-contractor-floor", types.RestrictionSpec{DeniedDomains: strs("x.example")}, types.RestrictionLimits{},
			types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "contractor"})
	}
	return e, r
}

// utPersonCtx is the person's own request: sub, email, the three groups and the stamped type.
func utPersonCtx() context.Context {
	return treeCtx(utSub, []string{"ut-contractors", "ut-engineers", "ut-interns"}, "engineer")
}

// utTruncated is utPersonCtx with a truncated group snapshot.
func utTruncated() context.Context { return withOIDCGroupsTruncated(utPersonCtx(), true) }

type utAlertRestriction struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
}

type utAlert struct {
	UserType     string               `json:"user_type"`
	UserTypes    []string             `json:"user_types"`
	Restrictions []utAlertRestriction `json:"restrictions"`
	Unresolvable bool                 `json:"unresolvable"`
	Mode         string               `json:"mode"`
}

func (e *utEnv) alerts(t *testing.T) []utAlert {
	t.Helper()
	var out []utAlert
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action != "governance.restriction.alert" {
			continue
		}
		if ev.Outcome != "success" || ev.Target != "governance.ceiling" || ev.Actor != utSub || ev.ActorType != types.ActorHuman {
			t.Errorf("alert row %+v, want success on governance.ceiling by the person", ev)
		}
		var a utAlert
		if err := json.Unmarshal(ev.Data, &a); err != nil {
			t.Fatalf("alert data %s: %v", ev.Data, err)
		}
		out = append(out, a)
	}
	return out
}

func (e *utEnv) staleRefusals() int {
	n := 0
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == authz.AuditAction && strings.Contains(string(ev.Data), `"reason":"`+string(authz.ReasonGroupsSnapshotStale)+`"`) {
			n++
		}
	}
	return n
}

func deniesX(c governanceCeiling) bool { return slices.Contains(c.Spec.DeniedDomains, "x.example") }

// assertAuditOnly: the ceiling resolves without R and one alert names R against the stamped type.
func assertAuditOnly(t *testing.T, e *utEnv, r types.Restriction) {
	t.Helper()
	c := treeCeiling(t, e.govEnv, utPersonCtx())
	if deniesX(c) || slices.Contains(c.RestrictionIDs, r.ID) {
		t.Errorf("audit: denied %v ids %v, want R not applied", c.Spec.DeniedDomains, c.RestrictionIDs)
	}
	a := e.alerts(t)
	if len(a) != 1 {
		t.Fatalf("audit: %d alert rows, want 1", len(a))
	}
	if a[0].UserType != "engineer" || !slices.Equal(a[0].UserTypes, []string{"contractor"}) || a[0].Mode != "audit" || a[0].Unresolvable ||
		len(a[0].Restrictions) != 1 || a[0].Restrictions[0].ID != r.ID || a[0].Restrictions[0].Name != r.Name {
		t.Errorf("audit: alert %+v, want R on contractor beside the stamped engineer, mode audit", a[0])
	}
}

func TestUserTypeRestrictions_LowerTypeAuditOnly(t *testing.T) {
	e, r := newUTEnv(t, identityNarrowingAudit, true)
	assertAuditOnly(t, e, r)
}

func TestUserTypeRestrictions_DefaultModeEnforces(t *testing.T) {
	e, r := newUTEnv(t, "", true)
	assertEnforced(t, e, r)
}

func TestUserTypeRestrictions_LowerTypeEnforced(t *testing.T) {
	e, r := newUTEnv(t, identityNarrowingEnforce, true)
	assertEnforced(t, e, r)
}

// assertEnforced: the ceiling resolves with R, names it as the restriction layer, the run captures it, and no
// alert row is written.
func assertEnforced(t *testing.T, e *utEnv, r types.Restriction) {
	t.Helper()
	c := treeCeiling(t, e.govEnv, utPersonCtx())
	if !deniesX(c) {
		t.Errorf("enforce: denied %v, want x.example", c.Spec.DeniedDomains)
	}
	if !slices.Contains(c.RestrictionIDs, r.ID) {
		t.Errorf("enforce: restriction ids %v, want R", c.RestrictionIDs)
	}
	if got := c.restrictionKnobs["denied_domains"]; got.Layer != policyref.LayerRestriction || got.Name != r.Name {
		t.Errorf("enforce: denied_domains provenance %+v, want the restriction layer naming R", got)
	}
	var run types.AgentRun
	e.srv.captureRunLimits(&run, c, nil)
	if !slices.Contains(run.RestrictionIDs, r.ID) {
		t.Errorf("enforce: the run captured %v, want R", run.RestrictionIDs)
	}
	if a := e.alerts(t); len(a) != 0 {
		t.Errorf("enforce: %d alert rows, want none", len(a))
	}
}

func TestUserTypeRestrictions_DisplayReadWritesNoAlert(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingAudit, true)
	if c := treeCeiling(t, e.govEnv, withDisplayRead(utPersonCtx())); deniesX(c) {
		t.Errorf("display read: denied %v, want R not applied", c.Spec.DeniedDomains)
	}
	if a := e.alerts(t); len(a) != 0 {
		t.Errorf("display read: %d alert rows, want none", len(a))
	}
	// The display read took no place in the day's set: the person's next real request writes the row.
	treeCeiling(t, e.govEnv, utPersonCtx())
	if a := e.alerts(t); len(a) != 1 {
		t.Errorf("a real request after the display read: %d alert rows, want 1", len(a))
	}
}

func TestUserTypeRestrictions_DisplayReadEnforceStaleWritesNoRow(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingEnforce, true)
	if _, err := e.srv.effectiveCeiling(withDisplayRead(utTruncated())); !errors.Is(err, errGroupsSnapshotStale) {
		t.Errorf("display read, truncated: %v, want %v", err, errGroupsSnapshotStale)
	}
	if n := e.staleRefusals(); n != 0 {
		t.Errorf("display read, truncated: %d authz.denied rows, want none", n)
	}
}

func TestUserTypeRestrictions_NoOtherTypeRestrictionSkipsDerivation(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingEnforce, false)
	seedRestriction(t, e.govEnv, "ut-engineer-floor", types.RestrictionSpec{DeniedDomains: strs("y.example")}, types.RestrictionLimits{},
		types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "engineer"})
	c := treeCeiling(t, e.govEnv, utPersonCtx())
	if !slices.Contains(c.Spec.DeniedDomains, "y.example") {
		t.Errorf("the stamped type's restriction: denied %v, want y.example", c.Spec.DeniedDomains)
	}
	if n := e.reads.Load(); n != 0 {
		t.Errorf("only the stamped type is restricted: %d role-mapping reads, want 0 (no derivation)", n)
	}
	seedRestriction(t, e.govEnv, "ut-contractor-floor", types.RestrictionSpec{DeniedDomains: strs("x.example")}, types.RestrictionLimits{},
		types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "contractor"})
	if c := treeCeiling(t, e.govEnv, utPersonCtx()); !deniesX(c) || e.reads.Load() == 0 {
		t.Errorf("another type restricted: denied %v after %d reads, want x.example from a derivation", c.Spec.DeniedDomains, e.reads.Load())
	}
}

func TestUserTypeRestrictions_StaleGroupsEnforceRefuses(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingEnforce, true)
	if _, err := e.srv.effectiveCeiling(utTruncated()); !errors.Is(err, errGroupsSnapshotStale) {
		t.Errorf("truncated: %v, want %v", err, errGroupsSnapshotStale)
	}
	if n := e.staleRefusals(); n != 1 {
		t.Errorf("truncated: %d authz.denied rows naming %s, want 1", n, authz.ReasonGroupsSnapshotStale)
	}
}

func TestUserTypeRestrictions_StaleGroupsAuditAlerts(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingAudit, true)
	c, err := e.srv.effectiveCeiling(utTruncated())
	if err != nil || deniesX(c) {
		t.Fatalf("audit, truncated: %v %v, want the ceiling resolved without R", c.Spec.DeniedDomains, err)
	}
	a := e.alerts(t)
	if len(a) != 1 || !a[0].Unresolvable || a[0].UserType != "engineer" || len(a[0].Restrictions) != 0 || a[0].Mode != "audit" {
		t.Errorf("audit, truncated: alerts %+v, want one unresolvable", a)
	}
	if n := e.staleRefusals(); n != 0 {
		t.Errorf("audit, truncated: %d refusal rows, want none", n)
	}
}

func TestUserTypeRestrictions_OwnerReviveEnforced(t *testing.T) {
	e, r := newUTEnv(t, identityNarrowingEnforce, true)
	run := types.AgentRun{ID: uuid.New(), CreatedBy: utSub, UserType: "engineer"}
	c, rerr := e.srv.reviveCeiling(utPersonCtx(), run, types.ActorHuman, utSub)
	if rerr != nil {
		t.Fatalf("owner revive: %+v", rerr)
	}
	if !slices.Contains(c.deny, "x.example") || !slices.Contains(c.restrictionIDs, r.ID) {
		t.Errorf("owner revive: deny %v ids %v, want R met", c.deny, c.restrictionIDs)
	}
}

// utFlakyStore is the store whose user-type read fails from its failFrom-th call on: a revive reads the
// owner's subjects once for the captured restrictions and once more for the derivation.
type utFlakyStore struct {
	PG       store.PG
	calls    atomic.Int32
	failFrom int32
}

func (f *utFlakyStore) GetUserType(ctx context.Context, id string) (types.UserType, error) {
	if f.calls.Add(1) >= f.failFrom {
		return types.UserType{}, errors.New("user type store down")
	}
	return f.PG.GetUserType(ctx, id)
}

// utRevivedOwnerRun is the owner's run launched before R existed: it captured nothing.
func utRevivedOwnerRun() types.AgentRun {
	return types.AgentRun{ID: uuid.New(), CreatedBy: utSub, UserType: "engineer"}
}

// TestUserTypeRestrictions_OwnerReviveUnusableSnapshot: a restriction on a second matched type, added after
// the run launched, binds the owner's revive as it binds a launch, whatever state the owner's group snapshot
// is in. Only an operator's revive, which has no owner identity, keeps the captured list.
func TestUserTypeRestrictions_OwnerReviveUnusableSnapshot(t *testing.T) {
	addR := func(e *utEnv) types.Restriction {
		return seedRestriction(t, e.govEnv, "ut-contractor-floor", types.RestrictionSpec{DeniedDomains: strs("x.example")}, types.RestrictionLimits{},
			types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "contractor"})
	}
	// A pre-snapshot session: no group snapshot at all, not an empty one.
	noSnapshot := func() context.Context {
		return withOIDCUserType(memberCtxFor(utSub), "engineer")
	}
	unusable := map[string]func() context.Context{"truncated": utTruncated, "stale": noSnapshot}
	for name, ctxFn := range unusable {
		t.Run("owner revive: "+name+" snapshot, enforce, is refused", func(t *testing.T) {
			e, _ := newUTEnv(t, identityNarrowingEnforce, false)
			addR(e)
			list, err := e.srv.reviveIdentityRestrictions(ctxFn(), utRevivedOwnerRun())
			if !errors.Is(err, errGroupsSnapshotStale) {
				t.Fatalf("owner revive: %v %v, want %v", list, err, errGroupsSnapshotStale)
			}
			if n := e.staleRefusals(); n != 1 {
				t.Errorf("owner revive: %d authz.denied rows naming %s, want 1", n, authz.ReasonGroupsSnapshotStale)
			}
			// What reaches the client: 403 groups_snapshot_stale, not a 503 for an unreadable owner.
			if _, rerr := e.srv.reviveCeiling(ctxFn(), utRevivedOwnerRun(), types.ActorHuman, utSub); rerr == nil ||
				rerr.status != http.StatusForbidden || rerr.reason != reasonGroupsSnapshotStale {
				t.Errorf("owner revive ceiling: %+v, want 403 %s", rerr, reasonGroupsSnapshotStale)
			}
		})
		t.Run("owner revive: "+name+" snapshot, audit, records the alert", func(t *testing.T) {
			e, _ := newUTEnv(t, identityNarrowingAudit, false)
			addR(e)
			list, err := e.srv.reviveIdentityRestrictions(ctxFn(), utRevivedOwnerRun())
			if err != nil || len(list) != 0 {
				t.Fatalf("owner revive: %v %v, want the captured list and no error", list, err)
			}
			a := e.alerts(t)
			if len(a) != 1 || !a[0].Unresolvable || a[0].UserType != "engineer" || a[0].Mode != "audit" {
				t.Errorf("owner revive: alerts %+v, want one unresolvable", a)
			}
			if n := e.staleRefusals(); n != 0 {
				t.Errorf("owner revive: %d refusal rows, want none", n)
			}
			if c, rerr := e.srv.reviveCeiling(ctxFn(), utRevivedOwnerRun(), types.ActorHuman, utSub); rerr != nil || slices.Contains(c.deny, "x.example") {
				t.Errorf("owner revive ceiling: deny %v %+v, want the revive resolved without R", c.deny, rerr)
			}
		})
	}
	// The owner's stamped type was deleted after sign-in: a launch refuses it in either mode, so does a revive.
	for _, mode := range []string{identityNarrowingEnforce, identityNarrowingAudit} {
		t.Run("owner revive: "+mode+", a deleted user type is refused", func(t *testing.T) {
			e, _ := newUTEnv(t, mode, false)
			addR(e)
			ghost := withOIDCUserType(utPersonCtx(), "ghost-type")
			if list, err := e.srv.reviveIdentityRestrictions(ghost, utRevivedOwnerRun()); !errors.Is(err, errUserTypeUnknown) {
				t.Fatalf("owner revive: %v %v, want %v", list, err, errUserTypeUnknown)
			}
			if _, rerr := e.srv.reviveCeiling(ghost, utRevivedOwnerRun(), types.ActorHuman, utSub); rerr == nil ||
				rerr.status != http.StatusForbidden || rerr.reason != string(authz.ReasonUserTypeUnknown) {
				t.Errorf("owner revive ceiling: %+v, want 403 %s", rerr, authz.ReasonUserTypeUnknown)
			}
		})
	}
	t.Run("owner revive: no restriction on another type, truncated snapshot, enforce, is not refused", func(t *testing.T) {
		e, _ := newUTEnv(t, identityNarrowingEnforce, false)
		seedRestriction(t, e.govEnv, "ut-engineer-floor", types.RestrictionSpec{DeniedDomains: strs("y.example")}, types.RestrictionLimits{},
			types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "engineer"})
		if _, err := e.srv.reviveIdentityRestrictions(utTruncated(), utRevivedOwnerRun()); err != nil {
			t.Errorf("owner revive: %v, want no refusal while no restriction names another type", err)
		}
	})
	t.Run("owner revive: a group restriction, an unusable snapshot, is refused as a launch is", func(t *testing.T) {
		e, _ := newUTEnv(t, identityNarrowingAudit, false)
		seedRestriction(t, e.govEnv, "ut-group-floor", types.RestrictionSpec{DeniedDomains: strs("x.example")}, types.RestrictionLimits{},
			types.RestrictionMember{SubjectType: types.CapabilitySubjectGroup, Subject: "ut-eng"})
		for name, ctxFn := range unusable {
			if list, err := e.srv.reviveIdentityRestrictions(ctxFn(), utRevivedOwnerRun()); !errors.Is(err, errGroupsSnapshotStale) {
				t.Errorf("owner revive, %s: %v %v, want %v", name, list, err, errGroupsSnapshotStale)
			}
		}
	})
	t.Run("owner revive: a failed subject read, enforce, is refused", func(t *testing.T) {
		e, _ := newUTEnv(t, identityNarrowingEnforce, false)
		addR(e)
		flaky := &utFlakyStore{PG: e.pg, failFrom: 2}
		srv := e.otherServer(func(c *Config) { c.Store = overPG(flaky) })
		list, err := srv.reviveIdentityRestrictions(utPersonCtx(), utRevivedOwnerRun())
		if err == nil {
			t.Fatalf("owner revive: %v, want the read failure returned", list)
		}
		if n := flaky.calls.Load(); n < 2 {
			t.Errorf("owner revive: %d subject reads, want the second one reached", n)
		}
	})
	t.Run("owner revive: a usable snapshot still adds the restriction", func(t *testing.T) {
		e, _ := newUTEnv(t, identityNarrowingEnforce, false)
		r := addR(e)
		list, err := e.srv.reviveIdentityRestrictions(utPersonCtx(), utRevivedOwnerRun())
		if err != nil || !slices.ContainsFunc(list, func(x types.Restriction) bool { return x.ID == r.ID }) {
			t.Errorf("owner revive: %v %v, want R", list, err)
		}
	})
	for _, mode := range []string{identityNarrowingEnforce, identityNarrowingAudit} {
		t.Run("operator revive: "+mode+", keeps the captured list", func(t *testing.T) {
			e, _ := newUTEnv(t, mode, false)
			addR(e)
			operator := withOIDCUserType(treeCtx("sub-operator", nil, ""), "engineer")
			list, err := e.srv.reviveIdentityRestrictions(operator, utRevivedOwnerRun())
			if err != nil || len(list) != 0 {
				t.Errorf("operator revive: %v %v, want the captured list and no error", list, err)
			}
			if a := e.alerts(t); len(a) != 0 {
				t.Errorf("operator revive: %d alert rows, want none", len(a))
			}
			if n := e.staleRefusals(); n != 0 {
				t.Errorf("operator revive: %d refusal rows, want none", n)
			}
		})
	}
}

func TestUserTypeRestrictions_NilOIDCChangesNothing(t *testing.T) {
	for _, mode := range []string{identityNarrowingAudit, identityNarrowingEnforce} {
		t.Run(mode, func(t *testing.T) {
			e, r := newUTEnv(t, mode, true, func(c *Config) { c.OIDC = nil })
			c, err := e.srv.effectiveCeiling(utPersonCtx())
			if err != nil {
				t.Fatalf("no sign-in: %v, want the ceiling resolved", err)
			}
			if deniesX(c) || slices.Contains(c.RestrictionIDs, r.ID) {
				t.Errorf("no sign-in: denied %v ids %v, want R not applied", c.Spec.DeniedDomains, c.RestrictionIDs)
			}
			q := contextQuery{users: []string{types.CanonicalUserSubject(utSub)}, groups: []string{"ut-contractors"}, userType: "engineer",
				own: true, email: utSub + "@corp.example"}
			if got, err := e.srv.userTypeRestrictions(utPersonCtx(), q, nil); err != nil || len(got) != 0 {
				t.Errorf("no sign-in: userTypeRestrictions = %v %v, want nothing added", got, err)
			}
			if a := e.alerts(t); len(a) != 0 {
				t.Errorf("no sign-in: %d alert rows, want none", len(a))
			}
			if n := e.reads.Load(); n != 0 {
				t.Errorf("no sign-in: %d role-mapping reads, want 0", n)
			}
		})
	}
}

func TestUserTypeRestrictions_AlertOncePerPersonSetAndDay(t *testing.T) {
	e, _ := newUTEnv(t, identityNarrowingAudit, true)
	treeCeiling(t, e.govEnv, utPersonCtx())
	treeCeiling(t, e.govEnv, utPersonCtx())
	if n := len(e.alerts(t)); n != 1 {
		t.Fatalf("two requests on one day: %d alert rows, want 1", n)
	}
	r2 := seedRestriction(t, e.govEnv, "ut-intern-floor", types.RestrictionSpec{DeniedDomains: strs("z.example")}, types.RestrictionLimits{},
		types.RestrictionMember{SubjectType: types.CapabilitySubjectUserType, Subject: "intern"})
	treeCeiling(t, e.govEnv, utPersonCtx())
	treeCeiling(t, e.govEnv, utPersonCtx())
	a := e.alerts(t)
	if len(a) != 2 {
		t.Fatalf("a second restriction on another matched type: %d alert rows, want 2", len(a))
	}
	if !slices.Equal(a[1].UserTypes, []string{"contractor", "intern"}) || len(a[1].Restrictions) != 2 ||
		!slices.ContainsFunc(a[1].Restrictions, func(x utAlertRestriction) bool { return x.ID == r2.ID }) {
		t.Errorf("the second alert %+v, want both restrictions on contractor and intern", a[1])
	}
	*e.now = e.now.Add(24 * time.Hour)
	treeCeiling(t, e.govEnv, utPersonCtx())
	if n := len(e.alerts(t)); n != 3 {
		t.Errorf("the next UTC day: %d alert rows, want 3", n)
	}
}

// utNoEmailCtx is the person's own request from a sign-in that carried no email claim.
func utNoEmailCtx() context.Context { return withOIDCEmail(utPersonCtx(), "") }

func TestUserTypeRestrictions_NoEmailEnforced(t *testing.T) {
	e, r := newUTEnv(t, identityNarrowingEnforce, true)
	c := treeCeiling(t, e.govEnv, utNoEmailCtx())
	if !deniesX(c) || !slices.Contains(c.RestrictionIDs, r.ID) {
		t.Errorf("no email, enforce: denied %v ids %v, want R from the groups", c.Spec.DeniedDomains, c.RestrictionIDs)
	}
}

func TestUserTypeRestrictions_NoEmailAuditAlerts(t *testing.T) {
	e, r := newUTEnv(t, identityNarrowingAudit, true)
	if c := treeCeiling(t, e.govEnv, utNoEmailCtx()); deniesX(c) {
		t.Errorf("no email, audit: denied %v, want R not applied", c.Spec.DeniedDomains)
	}
	if a := e.alerts(t); len(a) != 1 || len(a[0].Restrictions) != 1 || a[0].Restrictions[0].ID != r.ID {
		t.Errorf("no email, audit: alerts %+v, want one naming R", a)
	}
}

// The read-error and portal-person pins below need no database: utFakeStore stands in for the
// restrictions, and the authenticator's role mappings can fail.

type utFakeStore struct {
	unsupportedRunStore
	named             []string
	namedErr, listErr error
	byType            map[string][]types.Restriction
}

var _ store.RestrictionStore = (*utFakeStore)(nil)

func (f *utFakeStore) ListUserTypes(context.Context) ([]types.UserType, error) {
	return []types.UserType{{ID: types.UserTypeStandard, BuiltIn: true}, {ID: "contractor", Priority: 1},
		{ID: "intern", Priority: 2}, {ID: "engineer", Priority: 10}}, nil
}
func (f *utFakeStore) ListRestrictions(context.Context) ([]types.Restriction, error) { return nil, nil }
func (f *utFakeStore) GetRestriction(context.Context, uuid.UUID) (types.Restriction, error) {
	return types.Restriction{}, store.ErrNotFound
}
func (f *utFakeStore) PutRestriction(context.Context, types.Restriction, string) (types.Restriction, error) {
	return types.Restriction{}, store.ErrNotFound
}
func (f *utFakeStore) DeleteRestriction(context.Context, uuid.UUID) (types.Restriction, error) {
	return types.Restriction{}, store.ErrNotFound
}
func (f *utFakeStore) ListRestrictionsFor(_ context.Context, _, _ []string, userType string) ([]types.Restriction, error) {
	return f.byType[userType], f.listErr
}
func (f *utFakeStore) HasGroupTierRestrictions(context.Context) (bool, error) { return false, nil }
func (f *utFakeStore) CountRestrictions(context.Context) (int, error)         { return 0, nil }
func (f *utFakeStore) GetRestrictionsByID(context.Context, []uuid.UUID) ([]types.Restriction, error) {
	return nil, nil
}
func (f *utFakeStore) RestrictionUserTypes(context.Context) ([]string, error) {
	return slices.Clone(f.named), f.namedErr
}

type failingRoleMappings struct{ err error }

func (f failingRoleMappings) ListRoleMappings(context.Context) ([]oidc.RoleMapping, error) {
	return nil, f.err
}

// newUTFake is a server over f whose authenticator derives over the role mappings newUTEnv uses, or fails
// with mappingsErr when it is set.
func newUTFake(t *testing.T, mode string, f *utFakeStore, mappingsErr error) (*Server, *harness) {
	t.Helper()
	t.Setenv(envIdentityNarrowing, mode)
	var mappings oidc.RoleMappingSource = countingRoleMappings{reads: &atomic.Int32{}, rows: []oidc.RoleMapping{
		{Value: "ut-contractors", Role: oidc.RoleUser, UserType: "contractor"},
		{Value: "ut-engineers", Role: oidc.RoleUser, UserType: "engineer"},
	}}
	if mappingsErr != nil {
		mappings = failingRoleMappings{err: mappingsErr}
	}
	auth := newAccessAuth(t, nil, "", nil, nil, func(c *oidc.Config) { c.RoleMappings, c.UserTypes = mappings, f })
	h := newHarness(t)
	cfg := baseTestConfig(h, f)
	cfg.OIDC = auth
	return New(cfg), h
}

func utFakeQuery() contextQuery {
	return contextQuery{users: []string{types.CanonicalUserSubject(utSub)}, groups: []string{"ut-contractors", "ut-engineers"},
		userType: "engineer", own: true, email: utSub + "@corp.example"}
}

func utFakeAlerts(t *testing.T, h *harness) []utAlert {
	t.Helper()
	var out []utAlert
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "governance.restriction.alert" {
			var a utAlert
			if err := json.Unmarshal(ev.Data, &a); err != nil {
				t.Fatal(err)
			}
			out = append(out, a)
		}
	}
	return out
}

// TestUserTypeRestrictions_ReadErrors: each read the union makes, failing. enforce returns the error, so the
// ceiling fails as a store error does; audit keeps today's set and writes one unresolvable alert.
func TestUserTypeRestrictions_ReadErrors(t *testing.T) {
	boom := errors.New("store down")
	r := types.Restriction{ID: uuid.New(), Name: "ut-contractor-floor"}
	have := []types.Restriction{{ID: uuid.New(), Name: "ut-today"}}
	cases := map[string]struct {
		f           utFakeStore
		mappingsErr error
	}{
		"restriction user types": {f: utFakeStore{namedErr: boom}},
		"role mappings":          {f: utFakeStore{named: []string{"contractor"}}, mappingsErr: boom},
		"restrictions on a type": {f: utFakeStore{named: []string{"contractor"}, listErr: boom}},
	}
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		tc := cases[name]
		t.Run(name+"/enforce", func(t *testing.T) {
			f := tc.f
			srv, h := newUTFake(t, identityNarrowingEnforce, &f, tc.mappingsErr)
			if _, err := srv.userTypeRestrictions(utPersonCtx(), utFakeQuery(), have); !errors.Is(err, boom) {
				t.Errorf("enforce: %v, want the read error", err)
			}
			if a := utFakeAlerts(t, h); len(a) != 0 {
				t.Errorf("enforce: %d alert rows, want none", len(a))
			}
		})
		t.Run(name+"/audit", func(t *testing.T) {
			f := tc.f
			f.byType = map[string][]types.Restriction{"contractor": {r}}
			srv, h := newUTFake(t, identityNarrowingAudit, &f, tc.mappingsErr)
			got, err := srv.userTypeRestrictions(utPersonCtx(), utFakeQuery(), have)
			if err != nil || len(got) != 1 || got[0].ID != have[0].ID {
				t.Errorf("audit: %v %v, want today's set", got, err)
			}
			if a := utFakeAlerts(t, h); len(a) != 1 || !a[0].Unresolvable || a[0].UserType != "engineer" || len(a[0].Restrictions) != 0 {
				t.Errorf("audit: alerts %+v, want one unresolvable", a)
			}
		})
	}
}

// TestUserTypeRestrictions_PortalPersonSkipped: a portal person's type is their portal row's, not a
// sign-in's, so there is nothing to derive: both modes leave the stamped set as it is, with no alert and no
// refusal row. A delegated token's request, which carries its sign-in, is still derived.
func TestUserTypeRestrictions_PortalPersonSkipped(t *testing.T) {
	const person = types.PortalPersonPrefix + "ut-issuer-key:ut-person-1"
	via := types.DelegationVia{Delegate: uuid.New(), Grant: uuid.New()}
	ctx := func(sub string) context.Context {
		base := withHumanIdentity(context.Background(), sub, "", oidc.RoleUser, "engineer", []string{}, false)
		return audit.WithDelegation(base, via)
	}
	r := types.Restriction{ID: uuid.New(), Name: "ut-contractor-floor"}
	have := []types.Restriction{{ID: uuid.New(), Name: "ut-today"}}
	// The groups would match contractor if the person's sign-in were derived.
	q := contextQuery{users: []string{types.CanonicalUserSubject(person)}, groups: []string{"ut-contractors"}, userType: "engineer", own: true}
	for _, mode := range []string{identityNarrowingEnforce, identityNarrowingAudit} {
		t.Run(mode, func(t *testing.T) {
			srv, h := newUTFake(t, mode, &utFakeStore{named: []string{"contractor"},
				byType: map[string][]types.Restriction{"contractor": {r}}}, nil)
			got, err := srv.userTypeRestrictions(ctx(person), q, have)
			if err != nil || len(got) != 1 || got[0].ID != have[0].ID {
				t.Errorf("portal person, %s: %v %v, want the stamped set unchanged", mode, got, err)
			}
			if a := utFakeAlerts(t, h); len(a) != 0 {
				t.Errorf("portal person, %s: %d alert rows, want none", mode, len(a))
			}
			for _, ev := range h.audit.snapshot() {
				if ev.Action == authz.AuditAction {
					t.Errorf("portal person, %s: refusal row %s, want none", mode, ev.Data)
				}
			}
		})
	}
	t.Run("delegated token", func(t *testing.T) {
		srv, _ := newUTFake(t, identityNarrowingEnforce, &utFakeStore{named: []string{"contractor"},
			byType: map[string][]types.Restriction{"contractor": {r}}}, nil)
		dq := q
		dq.users = []string{types.CanonicalUserSubject(utSub)}
		if got, err := srv.userTypeRestrictions(ctx(utSub), dq, nil); err != nil || len(got) != 1 || got[0].ID != r.ID {
			t.Errorf("delegated token, enforce: %v %v, want R", got, err)
		}
	})
}
