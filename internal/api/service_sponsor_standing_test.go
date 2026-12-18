// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// standingStore answers the service identity reads the standing checks make for one identity, as the real store
// does: ServiceSponsorStanding by the Go mirror of the sponsorship rule (types.ServiceIdentity.SponsorshipOf).
// The embedded double supplies tokens and runs; the embedded interface makes it a store.ServiceIdentityStore, which
// the server asserts before any service identity read (a method not written here panics).
type standingStore struct {
	*scimCovStore
	store.ServiceIdentityStore
	svc types.ServiceIdentity
}

func (s *standingStore) GetServiceIdentity(_ context.Context, name string) (types.ServiceIdentity, error) {
	if name != s.svc.Name {
		return types.ServiceIdentity{}, store.ErrNotFound
	}
	return s.svc, nil
}

func (s *standingStore) ListServiceIdentities(_ context.Context, sponsor string, _ store.Page) ([]types.ServiceIdentity, error) {
	if _, ok := s.svc.SponsorshipOf(sponsor); !ok {
		return nil, nil
	}
	return []types.ServiceIdentity{s.svc}, nil
}

func (s *standingStore) ServiceStillSponsored(ctx context.Context, name, sponsor string, openedAt time.Time) (bool, error) {
	return s.ServiceSponsorStanding(ctx, name, sponsor, openedAt, true)
}

func (s *standingStore) ServiceSponsorStanding(_ context.Context, name, sponsor string, asOf time.Time, anchored bool) (bool, error) {
	if name != s.svc.Name {
		return false, store.ErrNotFound
	}
	since, held := s.svc.SponsorshipOf(sponsor)
	if !s.svc.Usable() || !held || s.svc.SponsorSince.After(asOf) {
		return false, nil
	}
	return !anchored || !since.After(asOf), nil
}

// standingCuts is a session revocation store with one cut time per person: a session issued at or before it is
// revoked.
type standingCuts map[string]time.Time

func (c standingCuts) IsSessionRevoked(_ context.Context, sub, _ string, issuedAt time.Time) (bool, error) {
	cut, ok := c[sub]
	return ok && !cut.Before(issuedAt), nil
}
func (standingCuts) RevokeSub(context.Context, string) error { return nil }
func (standingCuts) RevokeAll(context.Context) error         { return nil }

// standingRig is the identity "bot" sponsored by sponsor-a, with co-sponsor sponsor-x since xSince, and the
// server that judges its standing. Times run from an hour ago (the sponsorship) to now.
type standingRig struct {
	srv   *Server
	st    *standingStore
	cuts  standingCuts
	start time.Time // the sponsorship began
	xFrom time.Time // sponsor-x became a co-sponsor
	run   time.Time // the runs and bindings were made
}

const (
	standingA = "sponsor-a"
	standingX = "sponsor-x"
)

func newStandingRig(t *testing.T) *standingRig {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	r := &standingRig{start: now.Add(-time.Hour), xFrom: now.Add(-50 * time.Minute), run: now.Add(-10 * time.Minute), cuts: standingCuts{}}
	r.st = &standingStore{scimCovStore: newSCIMCovStore(), svc: types.ServiceIdentity{
		Name: "bot", Sponsor: standingA, SponsorSince: r.start,
		CoSponsors: []types.ServiceSponsorship{{Sponsor: standingX, Since: r.xFrom}},
	}}
	r.srv = &Server{cfg: Config{Store: r.st, SessionRevocations: r.cuts, Now: time.Now}}
	return r
}

// removeX takes sponsor-x off the identity, as a removal does: the sponsorship epoch stays.
func (r *standingRig) removeX() { r.st.svc.CoSponsors = nil }

func (r *standingRig) botRun(author string) types.AgentRun {
	return types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + "bot", HumanAuthor: author, CreatedAt: r.run, State: types.RunRunning}
}

func (r *standingRig) cut(person string, at time.Time) { r.cuts[person] = at }

func (r *standingRig) runLive(t *testing.T, run types.AgentRun) bool {
	t.Helper()
	live, err := r.srv.serviceRunLive(context.Background(), run)
	if err != nil {
		t.Fatalf("serviceRunLive: %v", err)
	}
	return live
}

// A person removed as a co-sponsor leaves their runs running: the run falls back to the sponsor, judged by the
// sponsor's session, so the removal itself, and the removed person's own sign-out, end nothing here.
func TestRemovedCoSponsorRunKeepsRenewing(t *testing.T) {
	r := newStandingRig(t)
	run := r.botRun(standingX)
	if !r.runLive(t, run) {
		t.Fatal("the co-sponsor's run is not live before the removal")
	}
	r.removeX()
	if !r.runLive(t, run) {
		t.Error("the removed co-sponsor's run is not live: it should fall back to the sponsor")
	}
	if live, err := r.srv.resumeServiceLive(context.Background(), run, "bot"); err != nil || !live {
		t.Errorf("resumeServiceLive = %v, %v after the removal, want a resume under the sponsor", live, err)
	}
	r.cut(standingX, time.Now().Add(time.Minute))
	if !r.runLive(t, run) {
		t.Error("the removed person's later sign-out ended a run that now speaks for the sponsor")
	}
}

// A current co-sponsor whose session is cut after their run began loses the run at its next standing check.
func TestSignedOutCoSponsorRunEnds(t *testing.T) {
	r := newStandingRig(t)
	run := r.botRun(standingX)
	r.cut(standingX, r.run.Add(time.Minute))
	if r.runLive(t, run) {
		t.Error("a run of a signed-out co-sponsor is still live")
	}
}

// One sponsor's sign-out ends that sponsor's runs and leaves the other sponsor's alone. A run with no recorded
// author belongs to the sponsor.
func TestOtherSponsorsRunsSurviveSignOut(t *testing.T) {
	r := newStandingRig(t)
	byA, byX, unrecorded := r.botRun(standingA), r.botRun(standingX), r.botRun("")
	r.cut(standingA, r.run.Add(time.Minute))
	if r.runLive(t, byA) || r.runLive(t, unrecorded) {
		t.Error("a run of the signed-out sponsor is still live")
	}
	if !r.runLive(t, byX) {
		t.Error("the co-sponsor's run ended with the sponsor's sign-out")
	}
}

// A run that fell back to the sponsor is judged by the sponsor's session as of the run's start: a cut at any time
// since ends it.
func TestFallbackSponsorCutSinceRunStartEndsIt(t *testing.T) {
	r := newStandingRig(t)
	run := r.botRun(standingX)
	r.removeX()
	r.cut(standingA, r.run.Add(time.Second))
	if r.runLive(t, run) {
		t.Error("a fallback run survived a cut of the sponsor made since it began")
	}
	r.cuts[standingA] = r.run.Add(-time.Second)
	if !r.runLive(t, run) {
		t.Error("a cut of the sponsor from before the run ended it")
	}
}

// A run that waited in the queue holds the authority of the sponsor its token was made under, judged anchored: a
// removed sponsor is refused, and so is one who became a sponsor again after the launch was queued. The identity's
// own authority (identity mode) asks only that they are a sponsor now.
func TestQueuedRunOfRemovedSponsorRefused(t *testing.T) {
	r := newStandingRig(t)
	ctx := context.Background()
	queuedAt := r.run
	a := queueAuthority{Sub: types.ServicePrincipalPrefix + "bot", Service: "bot", Sponsor: standingX}
	live := func(a queueAuthority) bool {
		t.Helper()
		ok, err := r.srv.queueOwnerLive(ctx, a, queuedAt)
		if err != nil {
			t.Fatalf("queueOwnerLive: %v", err)
		}
		return ok
	}
	if !live(a) {
		t.Fatal("a queued launch of a current co-sponsor is refused")
	}
	r.removeX()
	if live(a) {
		t.Error("a queued launch of a removed sponsor was admitted")
	}
	r.st.svc.CoSponsors = []types.ServiceSponsorship{{Sponsor: standingX, Since: queuedAt.Add(time.Minute)}}
	if live(a) {
		t.Error("a queued launch of a sponsor who became one after it was queued was admitted")
	}
	a.identityMode = true
	if !live(a) {
		t.Error("in identity mode a current sponsor is refused for becoming one after the start")
	}
}

// A binding made under a sponsor who was removed is judged against the identity's sponsor, as of the binding's
// making.
func TestBindingFallsToSponsorAfterRemoval(t *testing.T) {
	r := newStandingRig(t)
	ctx := context.Background()
	b := store.WorkloadBinding{Service: "bot", Sponsor: standingX, CreatedAt: r.run}
	live := func() bool {
		t.Helper()
		ok, err := r.srv.bindingLive(ctx, b, r.st.svc)
		if err != nil {
			t.Fatalf("bindingLive: %v", err)
		}
		return ok
	}
	r.removeX()
	if !live() {
		t.Error("a binding of a removed sponsor is not live: it should fall back to the sponsor")
	}
	r.cut(standingA, r.run.Add(time.Second))
	if live() {
		t.Error("a binding survived a cut of the sponsor it fell back to, made since the binding")
	}
}

// A sign-out revokes the tokens the person made under their own sponsorship of the identity. The other sponsor's
// tokens stay, and a token from before the sponsor column belongs to the sponsor.
func TestSignOutRevokesOnlyOwnServiceTokens(t *testing.T) {
	r := newStandingRig(t)
	since := r.xFrom
	mk := func(sponsor string) *types.APIToken {
		tok := &types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + "bot", Sponsor: sponsor, CreatedAt: r.run}
		if sponsor != "" {
			tok.SponsorSince = &since
		}
		r.st.tokens = append(r.st.tokens, tok)
		return tok
	}
	byA, byX, legacy := mk(standingA), mk(standingX), mk("")
	revoked := func(tok *types.APIToken) bool { return tok.RevokedAt != nil }

	n, err := r.srv.revokeSponsoredTokens(context.Background(), standingX)
	if err != nil || n != 1 {
		t.Fatalf("revokeSponsoredTokens(co-sponsor) = %d, %v, want 1", n, err)
	}
	if !revoked(byX) || revoked(byA) || revoked(legacy) {
		t.Errorf("after the co-sponsor's sign-out revoked = {own %v, sponsor's %v, legacy %v}, want only their own", revoked(byX), revoked(byA), revoked(legacy))
	}
	n, err = r.srv.revokeSponsoredTokens(context.Background(), standingA)
	if err != nil || n != 2 {
		t.Fatalf("revokeSponsoredTokens(sponsor) = %d, %v, want 2", n, err)
	}
	if !revoked(byA) || !revoked(legacy) {
		t.Errorf("after the sponsor's sign-out revoked = {sponsor's %v, legacy %v}, want both", revoked(byA), revoked(legacy))
	}
}

// A deactivation kills the runs that speak for the leaver and no other sponsor's. A run with no recorded author
// speaks for the sponsor; a run of a removed sponsor falls back to the sponsor.
func TestScimSuspendKillsOnlyOwnServiceRuns(t *testing.T) {
	r := newStandingRig(t)
	scim := r.st.scimCovStore
	own := func(author string) uuid.UUID {
		run := r.botRun(author)
		scim.runs = append(scim.runs, &run)
		return run.ID
	}
	byA, byX, unrecorded, byGone := own(standingA), own(standingX), own(""), own("sponsor-gone")
	killed := func(target string) map[uuid.UUID]bool {
		t.Helper()
		services, err := r.srv.sponsoredServices(context.Background(), []string{target})
		if err != nil {
			t.Fatalf("sponsoredServices: %v", err)
		}
		keys, _, err := collectKillKeys(context.Background(), leaverOrigin{}, scim, uuid.New(), nil, []string{target}, services, nil)
		if err != nil {
			t.Fatalf("collectKillKeys: %v", err)
		}
		out := map[uuid.UUID]bool{}
		for _, k := range keys {
			id, perr := uuid.Parse(k.Target)
			if perr != nil {
				t.Fatalf("kill key target %q: %v", k.Target, perr)
			}
			out[id] = true
		}
		return out
	}
	if got := killed(standingX); len(got) != 1 || !got[byX] {
		t.Errorf("a deactivated co-sponsor's kill list = %v, want only their run %s", got, byX)
	}
	if got := killed(standingA); len(got) != 3 || !got[byA] || !got[unrecorded] || !got[byGone] {
		t.Errorf("a deactivated sponsor's kill list = %v, want their run, the unrecorded run and the removed sponsor's %s %s %s", got, byA, unrecorded, byGone)
	}
}
