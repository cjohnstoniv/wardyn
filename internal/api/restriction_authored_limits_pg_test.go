// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// authoredLimitsSpec is a restriction that turns push confinement on, denies first use and caps holds at
// 60 seconds and 8 holds.
func authoredLimitsSpec() types.RestrictionSpec {
	deny := types.FirstUseAlwaysDeny
	return types.RestrictionSpec{GitPushAnyBranch: ptr(false), FirstUseApproval: &deny, FirstUseHoldSeconds: ptr(60), MaxHolds: ptr(8)}
}

// authoredLimitsLoosenings are the replacements of authoredLimitsSpec that drop or loosen one limit, each
// with the field its held review names and the member's value once it is approved.
func authoredLimitsLoosenings() []struct {
	name, field string
	edit        func(*types.RestrictionSpec)
	approved    func(types.RunPolicySpec) bool
} {
	wait := types.FirstUseWaitForReview
	return []struct {
		name, field string
		edit        func(*types.RestrictionSpec)
		approved    func(types.RunPolicySpec) bool
	}{
		{"push confinement removed", "git_push_any_branch", func(s *types.RestrictionSpec) { s.GitPushAnyBranch = nil },
			func(p types.RunPolicySpec) bool { return p.GitPushAnyBranch }},
		{"first-use denial removed", "first_use_approval", func(s *types.RestrictionSpec) { s.FirstUseApproval = nil },
			func(p types.RunPolicySpec) bool { return p.FirstUseApproval == types.FirstUseWaitForReview }},
		{"first-use denial loosened", "first_use_approval", func(s *types.RestrictionSpec) { s.FirstUseApproval = &wait },
			func(p types.RunPolicySpec) bool { return p.FirstUseApproval == types.FirstUseWaitForReview }},
		{"hold time removed", "first_use_hold_seconds", func(s *types.RestrictionSpec) { s.FirstUseHoldSeconds = nil },
			func(p types.RunPolicySpec) bool { return p.FirstUseHoldSeconds == 120 }},
		{"hold time loosened", "first_use_hold_seconds", func(s *types.RestrictionSpec) { s.FirstUseHoldSeconds = ptr(90) },
			func(p types.RunPolicySpec) bool { return p.FirstUseHoldSeconds == 90 }},
		{"hold count removed", "max_holds", func(s *types.RestrictionSpec) { s.MaxHolds = nil },
			func(p types.RunPolicySpec) bool { return p.MaxHolds == 64 }},
		{"hold count loosened to an explicit zero", "max_holds", func(s *types.RestrictionSpec) { s.MaxHolds = ptr(0) },
			func(p types.RunPolicySpec) bool { return p.MaxHolds == 16 }},
	}
}

// TestRestrictionAuthoredLimitsHeldForWiderMember: for a member whose own unit allows pushes to any branch,
// waits on first use, holds 120 seconds and 64 holds, a replacement that drops or loosens the restriction's
// push, first-use, hold-time or hold-count limit waits for a second person, the member's walls stay as they
// were until it is approved, and the stored review names the field. An equal or stricter replacement applies
// directly, and a true git_push_any_branch is refused.
func TestRestrictionAuthoredLimitsHeldForWiderMember(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	wide := governanceCeiling{Unit: &ResolvedUnit{ID: uuid.New(), Name: "wide"}, Spec: types.RunPolicySpec{AllowedDomains: []string{"a.example"},
		GitPushAnyBranch: true, FirstUseApproval: types.FirstUseWaitForReview, FirstUseHoldSeconds: 120, MaxHolds: 64}}
	walls := func(id uuid.UUID) types.RunPolicySpec {
		t.Helper()
		r, err := e.pg.GetRestriction(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c, err := e.srv.withRestrictions(ctx, wide, []types.Restriction{r})
		if err != nil {
			t.Fatal(err)
		}
		return c.Spec
	}
	put := func(r types.Restriction, spec types.RestrictionSpec) *httptest.ResponseRecorder {
		t.Helper()
		return e.call(e.alice, http.MethodPut, "/api/v1/governance/restrictions/"+r.ID.String(), restrictionJSON(t, types.RestrictionWrite{
			Name: r.Name, Spec: spec, Contact: r.Contact, Members: r.Members}))
	}
	for i, c := range authoredLimitsLoosenings() {
		t.Run(c.name, func(t *testing.T) {
			r := seedRestriction(t, e, fmt.Sprintf("al-held-%d", i), authoredLimitsSpec(), types.RestrictionLimits{}, userMember("sub-al"))
			before := walls(r.ID)
			if before.GitPushAnyBranch || before.FirstUseApproval != types.FirstUseAlwaysDeny || before.FirstUseHoldSeconds != 60 || before.MaxHolds != 8 {
				t.Fatalf("walls under the restriction = %+v, want push confined, first use denied, 60 s and 8 holds", before)
			}
			spec := authoredLimitsSpec()
			c.edit(&spec)
			ch := e.pending(put(r, spec))
			if got := walls(r.ID); string(mustJSON(got)) != string(mustJSON(before)) {
				t.Errorf("walls while held = %+v, want unchanged %+v", got, before)
			}
			if rv := storedReview(t, e, ch.ID); rv == nil || rv.Verdict != verdictWidens || !reviewNames(rv, c.field) {
				t.Errorf("stored review = %+v, want widens naming %s", rv, c.field)
			}
			e.approve(ch.ID)
			if got := walls(r.ID); !c.approved(got) {
				t.Errorf("walls after the approval = %+v, want the loosened %s", got, c.field)
			}
		})
	}
	r := seedRestriction(t, e, "al-direct", authoredLimitsSpec(), types.RestrictionLimits{}, userMember("sub-al"))
	if w := put(r, authoredLimitsSpec()); w.Code != http.StatusOK {
		t.Errorf("an equal replacement: %d %s, want 200 direct", w.Code, w.Body)
	}
	stricter := authoredLimitsSpec()
	stricter.FirstUseHoldSeconds, stricter.MaxHolds = ptr(30), ptr(4)
	if w := put(r, stricter); w.Code != http.StatusOK {
		t.Errorf("a stricter replacement: %d %s, want 200 direct", w.Code, w.Body)
	}
	if got := walls(r.ID); got.FirstUseHoldSeconds != 30 || got.MaxHolds != 4 || got.GitPushAnyBranch || got.FirstUseApproval != types.FirstUseAlwaysDeny {
		t.Errorf("walls after the stricter replacement = %+v, want 30 s, 4 holds, push confined, first use denied", got)
	}
	open := authoredLimitsSpec()
	open.GitPushAnyBranch = ptr(true)
	if w := put(r, open); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("git_push_any_branch true: %d %s, want 422", w.Code, w.Body)
	}
	if n := e.pendingCount(); n != 0 {
		t.Errorf("%d changes pending after the direct writes, want 0", n)
	}
}

// TestRestrictionAuthoredLimitsLockedRecheck: the recheck a direct write makes under the target lock takes
// the same decision. A write the handler judged against a restriction that already matched it is refused
// with errHoldForApproval when the stored restriction has since authored the tighter limits, and an equal
// write still applies.
func TestRestrictionAuthoredLimitsLockedRecheck(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	write := func(r types.Restriction, spec types.RestrictionSpec) error {
		body := types.RestrictionWrite{Name: r.Name, Spec: spec, Contact: r.Contact, Members: r.Members}
		cur := types.Restriction{ID: r.ID, Name: r.Name, Spec: spec, Contact: r.Contact, Members: r.Members} // what the handler read
		return e.pg.WriteGovernance(ctx, func(q store.Querier) error {
			_, err := putRestrictionQ(ctx, q, r.ID, false, true, &cur, body, govSubAlice)
			return err
		})
	}
	for i, c := range authoredLimitsLoosenings() {
		r := seedRestriction(t, e, fmt.Sprintf("al-lock-%d", i), authoredLimitsSpec(), types.RestrictionLimits{}, userMember("sub-al"))
		spec := authoredLimitsSpec()
		c.edit(&spec)
		if err := write(r, spec); !errors.Is(err, errHoldForApproval) {
			t.Errorf("%s under the lock: %v, want errHoldForApproval", c.name, err)
		}
		if got, err := e.pg.GetRestriction(ctx, r.ID); err != nil || string(mustJSON(got.Spec)) != string(mustJSON(authoredLimitsSpec())) {
			t.Errorf("%s: stored spec %+v %v, want the authored limits kept", c.name, got.Spec, err)
		}
	}
	r := seedRestriction(t, e, "al-lock-equal", authoredLimitsSpec(), types.RestrictionLimits{}, userMember("sub-al"))
	if err := write(r, authoredLimitsSpec()); err != nil {
		t.Errorf("an equal write under the lock: %v, want applied", err)
	}
}
