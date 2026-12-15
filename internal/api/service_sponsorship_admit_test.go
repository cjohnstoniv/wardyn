// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The people of these tests: admitSponsor is the identity's sponsor, admitCoSponsor a co-sponsor of it, and
// admitOutsider sponsors nothing.
const (
	admitService   = "admit-bot"
	admitSponsor   = "sub-admit-sponsor"
	admitCoSponsor = "sub-admit-cosponsor"
	admitOutsider  = "sub-admit-outsider"
)

// sponsorAdmitStore is the matrix store with one service identity, si, which the test changes between steps.
type sponsorAdmitStore struct {
	*authzStore
	store.ServiceIdentityStore // only GetServiceIdentity and the standing checks are asked
	si                         types.ServiceIdentity
}

func (s *sponsorAdmitStore) GetServiceIdentity(_ context.Context, name string) (types.ServiceIdentity, error) {
	if name != s.si.Name {
		return types.ServiceIdentity{}, store.ErrNotFound
	}
	return s.si, nil
}

// ServiceSponsorStanding is the store's standing check over si, with no clock to translate: si is usable, was not
// re-sponsored after asOf, and sponsor sponsors it, since asOf too when anchored.
func (s *sponsorAdmitStore) ServiceSponsorStanding(ctx context.Context, name, sponsor string, asOf time.Time, anchored bool) (bool, error) {
	si, err := s.GetServiceIdentity(ctx, name)
	if err != nil {
		return false, err
	}
	since, held := si.SponsorshipOf(sponsor)
	if !si.Usable() || !held || si.SponsorSince.After(asOf) {
		return false, nil
	}
	return !anchored || !since.After(asOf), nil
}

func (s *sponsorAdmitStore) ServiceStillSponsored(ctx context.Context, name, sponsor string, openedAt time.Time) (bool, error) {
	return s.ServiceSponsorStanding(ctx, name, sponsor, openedAt, true)
}

// sponsorAdmitRevocations answers a session revoked for every sub it holds true, and live for any other.
type sponsorAdmitRevocations map[string]bool

func (r sponsorAdmitRevocations) IsSessionRevoked(_ context.Context, sub, _ string, _ time.Time) (bool, error) {
	return r[sub], nil
}
func (sponsorAdmitRevocations) RevokeSub(context.Context, string) error { return nil }
func (sponsorAdmitRevocations) RevokeAll(context.Context) error         { return nil }

// admitTimes are the identity's sponsor_since and the co-sponsor's since, an hour apart and in the past.
func admitTimes() (sponsorSince, coSince time.Time) {
	sponsorSince = time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	return sponsorSince, sponsorSince.Add(time.Hour)
}

// admitIdentity is the service identity of these tests: admitSponsor's since sponsorSince, with admitCoSponsor a
// co-sponsor since coSince.
func admitIdentity(sponsorSince, coSince time.Time) types.ServiceIdentity {
	return types.ServiceIdentity{Name: admitService, Sponsor: admitSponsor, SponsorSince: sponsorSince, UserType: types.UserTypeStandard,
		CoSponsors: []types.ServiceSponsorship{{Sponsor: admitCoSponsor, Since: coSince}}}
}

// newSponsorAdmitServer is a server whose store holds si and whose session revocations are rev.
func newSponsorAdmitServer(t *testing.T, si types.ServiceIdentity, rev sponsorAdmitRevocations) (*Server, *sponsorAdmitStore, *harness) {
	t.Helper()
	h := newHarness(t)
	st := &sponsorAdmitStore{authzStore: newAuthzStore(), si: si}
	cfg := baseTestConfig(h, st)
	cfg.SessionRevocations = rev
	return New(cfg), st, h
}

// verifyAdmit runs verifyServiceToken on tok and reports its verdict and, on a refusal, the auth.fail reason.
func verifyAdmit(t *testing.T, srv *Server, tok types.APIToken) (tokenVerdict, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	_, r, verdict := srv.verifyServiceToken(w, r, tok)
	return verdict, oidc.SessionRejectedFromContext(r.Context())
}

// A co-sponsor's token is judged by that co-sponsor's session, not the sponsor's: it dies on the co-sponsor's cut,
// lives on the sponsor's, and dies once the co-sponsor no longer holds the sponsorship it was made under.
func TestVerifyServiceTokenCoSponsorSessionIsTheirs(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	tok := types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + admitService, CreatedAt: coSince.Add(30 * time.Minute),
		Sponsor: admitCoSponsor, SponsorSince: &coSince}
	cases := []struct {
		name       string
		si         func(types.ServiceIdentity) types.ServiceIdentity
		revoked    string
		wantOK     bool
		wantReason string
	}{
		{name: "both sessions live", wantOK: true},
		{name: "the sponsor signed out everywhere", revoked: admitSponsor, wantOK: true},
		{name: "the co-sponsor signed out everywhere", revoked: admitCoSponsor, wantReason: authFailedServiceSponsorInactive},
		{name: "the co-sponsor was removed", si: func(si types.ServiceIdentity) types.ServiceIdentity {
			si.CoSponsors = nil
			return si
		}, wantReason: authFailedServiceIdentityInactive},
		{name: "the co-sponsor was removed and added again", si: func(si types.ServiceIdentity) types.ServiceIdentity {
			si.CoSponsors = []types.ServiceSponsorship{{Sponsor: admitCoSponsor, Since: coSince.Add(2 * time.Hour)}}
			return si
		}, wantReason: authFailedServiceIdentityInactive},
		{name: "a sponsor change ended the sponsorship", si: func(si types.ServiceIdentity) types.ServiceIdentity {
			si.SponsorSince, si.CoSponsors = coSince.Add(time.Hour), nil
			return si
		}, wantReason: authFailedServiceIdentityInactive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			si := admitIdentity(sponsorSince, coSince)
			if tc.si != nil {
				si = tc.si(si)
			}
			rev := sponsorAdmitRevocations{}
			if tc.revoked != "" {
				rev[tc.revoked] = true
			}
			srv, _, _ := newSponsorAdmitServer(t, si, rev)
			verdict, reason := verifyAdmit(t, srv, tok)
			if (verdict == tokenVerified) != tc.wantOK || (!tc.wantOK && reason != tc.wantReason) {
				t.Errorf("verdict %v reason %q, want ok %v reason %q", verdict, reason, tc.wantOK, tc.wantReason)
			}
		})
	}
}

// A token an earlier release made records no sponsor. It stands for the identity's sponsor: the sponsor's session
// decides, a co-sponsor's does not, and a promotion after its mint ends it.
func TestVerifyServiceTokenLegacyIsSponsors(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	tok := types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + admitService, CreatedAt: sponsorSince.Add(30 * time.Minute)}
	cases := []struct {
		name       string
		promoted   bool
		revoked    string
		wantOK     bool
		wantReason string
	}{
		{name: "both sessions live", wantOK: true},
		{name: "the co-sponsor signed out everywhere", revoked: admitCoSponsor, wantOK: true},
		{name: "the sponsor signed out everywhere", revoked: admitSponsor, wantReason: authFailedServiceSponsorInactive},
		{name: "the co-sponsor was promoted after the mint", promoted: true, wantReason: authFailedServiceIdentityInactive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			si := admitIdentity(sponsorSince, coSince)
			if tc.promoted {
				si.Sponsor, si.PrimarySince, si.CoSponsors = admitCoSponsor, &coSince, nil
			}
			rev := sponsorAdmitRevocations{}
			if tc.revoked != "" {
				rev[tc.revoked] = true
			}
			srv, _, _ := newSponsorAdmitServer(t, si, rev)
			verdict, reason := verifyAdmit(t, srv, tok)
			if (verdict == tokenVerified) != tc.wantOK || (!tc.wantOK && reason != tc.wantReason) {
				t.Errorf("verdict %v reason %q, want ok %v reason %q", verdict, reason, tc.wantOK, tc.wantReason)
			}
		})
	}
}

// A request made with a co-sponsor's token speaks for that co-sponsor: the run's human author (requestSponsor), the
// sponsor every audit row stamps, and the sponsorship the request's own writes are held to.
func TestRequestSponsorIsMintingSponsor(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	si := admitIdentity(sponsorSince, coSince)
	srv, _, _ := newSponsorAdmitServer(t, si, sponsorAdmitRevocations{})
	tok := types.APIToken{ID: uuid.New(), Principal: si.Principal(), CreatedAt: coSince.Add(30 * time.Minute),
		Sponsor: admitCoSponsor, SponsorSince: &coSince}
	var got context.Context
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Context() })
	rt := chi.NewRouter()
	rt.Get("/api/v1/me", func(w http.ResponseWriter, r *http.Request) { srv.serviceTokenAuth(w, r, tok, si, next) })
	w := httptest.NewRecorder()
	rt.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/me", nil))
	if got == nil {
		t.Fatalf("the request was not served: %d %s", w.Code, w.Body.String())
	}
	if author := requestSponsor(got, si.Principal()); author != admitCoSponsor {
		t.Errorf("requestSponsor (the run's HumanAuthor) = %q, want %q", author, admitCoSponsor)
	}
	var data map[string]any
	if err := json.Unmarshal(audit.StampSponsor(got, json.RawMessage(`{}`)), &data); err != nil || data["sponsor"] != admitCoSponsor {
		t.Errorf("audit data = %v (%v), want sponsor %q", data, err, admitCoSponsor)
	}
	if p, since, ok := serviceSponsorshipFromContext(got); !ok || p != admitCoSponsor || !since.Equal(coSince) {
		t.Errorf("serviceSponsorshipFromContext = %q, %v, %v, want %q, %v, true", p, since, ok, admitCoSponsor, coSince)
	}
	g := ownerGuard(got, si.Principal())
	if !g.ServiceSince.Equal(sponsorSince) || g.ServiceSponsor != admitCoSponsor || !g.ServiceSponsorSince.Equal(coSince) {
		t.Errorf("ownerGuard = %+v, want the epoch %v and %q since %v", g, sponsorSince, admitCoSponsor, coSince)
	}
}

// A context rebuilt for a queued launch names its sponsor but carries no sponsorship, so the insert guard skips
// the membership check as it skips the epoch; the queue's start judges the identity itself.
func TestQueuedContextHasNoSponsorship(t *testing.T) {
	ctx := withServiceIdentity(context.Background(), admitService, admitCoSponsor)
	if p, since, ok := serviceSponsorshipFromContext(ctx); ok {
		t.Errorf("serviceSponsorshipFromContext = %q, %v, true, want ok false", p, since)
	}
	if name, sponsor, ok := serviceIdentityFromContext(ctx); !ok || name != admitService || sponsor != admitCoSponsor {
		t.Errorf("serviceIdentityFromContext = %q, %q, %v, want %q, %q, true", name, sponsor, ok, admitService, admitCoSponsor)
	}
	if g := ownerGuard(ctx, types.ServicePrincipalPrefix+admitService); !g.ServiceSince.IsZero() || g.ServiceSponsor != "" || !g.ServiceSponsorSince.IsZero() {
		t.Errorf("ownerGuard = %+v, want no epoch and no sponsorship", g)
	}
}

// A re-minted run identity carries the run's author while they still sponsor the identity, and the identity's
// sponsor once they do not, or when the run records none. A run that began before its author became a co-sponsor
// keeps going, as does one whose author was promoted to sponsor or removed: only a hand-over or a retire ends it.
func TestLiveRunSponsorFallsBackWhenAuthorRemoved(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	srv, st, _ := newSponsorAdmitServer(t, admitIdentity(sponsorSince, coSince), sponsorAdmitRevocations{})
	ctx := context.Background()
	creator := types.ServicePrincipalPrefix + admitService
	check := func(author string, created time.Time, want string) {
		t.Helper()
		run := types.AgentRun{ID: uuid.New(), CreatedBy: creator, HumanAuthor: author, CreatedAt: created}
		if got, err := srv.liveRunSponsor(ctx, run); err != nil || got != want {
			t.Errorf("liveRunSponsor(author %q, created %v) = %q, %v, want %q", author, created, got, err, want)
		}
		if got := serviceRunSponsor(st.si, author); got != want {
			t.Errorf("serviceRunSponsor(author %q) = %q, want %q", author, got, want)
		}
	}
	now, beforeCo := time.Now().UTC(), coSince.Add(-time.Minute)
	check(admitCoSponsor, now, admitCoSponsor)
	check(admitCoSponsor, beforeCo, admitCoSponsor) // standing is the identity's: when they joined does not matter
	check(admitSponsor, now, admitSponsor)
	check("", now, admitSponsor)
	check(admitOutsider, now, admitSponsor)
	st.si.CoSponsors = nil // the co-sponsor was removed
	check(admitCoSponsor, now, admitSponsor)
	check(admitCoSponsor, beforeCo, admitSponsor)
	// The co-sponsor is promoted when the sponsor is removed: sponsor_since stays, so no run is handed over.
	st.si.Sponsor, st.si.PrimarySince = admitCoSponsor, &coSince
	check(admitSponsor, beforeCo, admitCoSponsor)
	check(admitCoSponsor, beforeCo, admitCoSponsor)
	person := types.AgentRun{ID: uuid.New(), CreatedBy: admitOutsider, HumanAuthor: admitCoSponsor, CreatedAt: now}
	if got, err := srv.liveRunSponsor(ctx, person); err != nil || got != admitOutsider {
		t.Errorf("liveRunSponsor of a person's run = %q, %v, want the person", got, err)
	}
	handedOver := types.AgentRun{ID: uuid.New(), CreatedBy: creator, HumanAuthor: admitCoSponsor, CreatedAt: sponsorSince.Add(-time.Minute)}
	if _, err := srv.liveRunSponsor(ctx, handedOver); !errors.Is(err, errServiceHandedOver) {
		t.Errorf("liveRunSponsor of a run from before the sponsorship = %v, want errServiceHandedOver", err)
	}
	retired := time.Now()
	st.si.RetiredAt = &retired
	if _, err := srv.liveRunSponsor(ctx, types.AgentRun{ID: uuid.New(), CreatedBy: creator, HumanAuthor: admitSponsor, CreatedAt: now}); !errors.Is(err, errServiceRetired) {
		t.Errorf("liveRunSponsor of a retired service = %v, want errServiceRetired", err)
	}
}

// sponsorRaceStore commits a change to the identity right after its first read, as a co-sponsor removal, a
// promotion, a hand-over or a retire that lands between a mint's read of the identity and its standing check.
type sponsorRaceStore struct {
	*sponsorAdmitStore
	commit func(*types.ServiceIdentity)
}

func (s *sponsorRaceStore) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	si, err := s.sponsorAdmitStore.GetServiceIdentity(ctx, name)
	if s.commit != nil {
		s.commit(&s.si)
		s.commit = nil
	}
	return si, err
}

// A mint whose read of the identity is overtaken by a co-sponsor removal or a promotion carries on under the
// sponsor the identity names after it, the one its standing was confirmed for; a hand-over or a retire that
// lands in the same gap still refuses, with its own refusal.
func TestLiveRunSponsorRereadsAfterASponsorChange(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	h := newHarness(t)
	st := &sponsorRaceStore{sponsorAdmitStore: &sponsorAdmitStore{authzStore: newAuthzStore()}}
	cfg := baseTestConfig(h, st)
	cfg.SessionRevocations = sponsorAdmitRevocations{}
	srv := New(cfg)
	ctx := context.Background()
	creator := types.ServicePrincipalPrefix + admitService
	now := time.Now().UTC()
	cases := []struct {
		name    string
		author  string
		commit  func(*types.ServiceIdentity)
		want    string
		wantErr error
	}{
		{"co-sponsor removed", admitCoSponsor, func(si *types.ServiceIdentity) { si.CoSponsors = nil }, admitSponsor, nil},
		{"sponsor removed, co-sponsor promoted", admitOutsider, func(si *types.ServiceIdentity) {
			si.Sponsor, si.PrimarySince, si.CoSponsors = admitCoSponsor, &coSince, nil
		}, admitCoSponsor, nil},
		{"handed over", admitCoSponsor, func(si *types.ServiceIdentity) {
			si.Sponsor, si.SponsorSince, si.CoSponsors = admitOutsider, now.Add(time.Minute), nil
		}, "", errServiceHandedOver},
		{"retired", admitCoSponsor, func(si *types.ServiceIdentity) {
			retired := now
			si.CoSponsors, si.RetiredAt = nil, &retired
		}, "", errServiceRetired},
	}
	for _, c := range cases {
		st.si, st.commit = admitIdentity(sponsorSince, coSince), c.commit
		run := types.AgentRun{ID: uuid.New(), CreatedBy: creator, HumanAuthor: c.author, CreatedAt: now}
		got, err := srv.liveRunSponsor(ctx, run)
		if c.wantErr != nil {
			if !errors.Is(err, c.wantErr) {
				t.Errorf("%s: liveRunSponsor = %q, %v, want %v", c.name, got, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: liveRunSponsor = %q, %v, want %q", c.name, got, err, c.want)
		}
	}
}

// For the second-human rule every current sponsor of a service run's identity is its author, as is the run's
// recorded human author; a removed co-sponsor is not, unless they authored it.
func TestRunAuthoredByCountsEveryCoSponsor(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	srv, st, _ := newSponsorAdmitServer(t, admitIdentity(sponsorSince, coSince), sponsorAdmitRevocations{})
	ctx := context.Background()
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + admitService, HumanAuthor: admitSponsor}
	check := func(run types.AgentRun, principal string, want bool) {
		t.Helper()
		if got, err := srv.runAuthoredBy(ctx, run, principal); err != nil || got != want {
			t.Errorf("runAuthoredBy(author %q, %q) = %v, %v, want %v", run.HumanAuthor, principal, got, err, want)
		}
	}
	check(run, admitSponsor, true)
	check(run, admitCoSponsor, true)
	check(run, admitOutsider, false)
	st.si.CoSponsors = nil // the co-sponsor was removed
	check(run, admitCoSponsor, false)
	coAuthored := run
	coAuthored.HumanAuthor = admitCoSponsor
	check(coAuthored, admitCoSponsor, true)
	check(coAuthored, admitSponsor, true)
}

// An exchange speaks for the trust's authority: the co-sponsor who confirmed it while they still sponsor the
// identity, whose session decides the late check and whom the refusal row names; once they are removed, the
// identity's sponsor.
func TestExchangeAuthorityIsConfirmingSponsor(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	trust := types.InboundTrust{ID: uuid.New(), Name: "ci", Issuer: "https://issuer.example", Subject: "repo:ci",
		ServiceIdentity: admitService, ConfirmedBy: admitCoSponsor, ConfirmedAt: coSince.Add(time.Minute)}
	cases := []struct {
		name       string
		removed    bool
		revoked    string
		wantOK     bool
		wantAuthor string
	}{
		{name: "both sessions live", wantOK: true, wantAuthor: admitCoSponsor},
		{name: "the confirming co-sponsor signed out everywhere", revoked: admitCoSponsor, wantAuthor: admitCoSponsor},
		{name: "the confirming co-sponsor was removed", removed: true, revoked: admitCoSponsor, wantOK: true, wantAuthor: admitSponsor},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			si := admitIdentity(sponsorSince, coSince)
			if tc.removed {
				si.CoSponsors = nil
			}
			rev := sponsorAdmitRevocations{}
			if tc.revoked != "" {
				rev[tc.revoked] = true
			}
			srv, _, h := newSponsorAdmitServer(t, si, rev)
			if got := si.TrustSponsor(trust.ConfirmedBy); got != tc.wantAuthor {
				t.Fatalf("TrustSponsor = %q, want %q", got, tc.wantAuthor)
			}
			w := httptest.NewRecorder()
			tr := trust
			_, _, ok := srv.inboundExchangeLateChecks(w, httptest.NewRequest(http.MethodPost, "/api/v1/inbound/exchange", nil), &tr, time.Now().UTC())
			if ok != tc.wantOK {
				t.Fatalf("late checks ok = %v (%d %s), want %v", ok, w.Code, w.Body.String(), tc.wantOK)
			}
			if ok {
				return
			}
			if w.Code != http.StatusConflict || errorReasonOf(w.Body.String()) != reasonInboundTrustUnconfirmed {
				t.Errorf("refusal = %d %s, want 409 %s", w.Code, w.Body.String(), reasonInboundTrustUnconfirmed)
			}
			var named bool
			for _, ev := range h.audit.snapshot() {
				var data map[string]any
				if ev.Action == "inbound.exchange" && ev.Outcome == "denied" && json.Unmarshal(ev.Data, &data) == nil {
					named = data["sponsor"] == tc.wantAuthor
				}
			}
			if !named {
				t.Errorf("no denied inbound.exchange row names sponsor %q: %+v", tc.wantAuthor, h.audit.snapshot())
			}
		})
	}
}

// A launch acting as the identity speaks for the sponsor it names while they still sponsor it, with their own
// since, so the run insert re-checks that sponsorship. A binding's sponsor who was removed falls back to the
// identity's sponsor, and neither refuses.
func TestServiceLaunchRequestCarriesSponsorship(t *testing.T) {
	sponsorSince, coSince := admitTimes()
	si := admitIdentity(sponsorSince, coSince)
	check := func(si types.ServiceIdentity, sponsor, wantSponsor string, wantSince time.Time) {
		t.Helper()
		r, cancel, err := serviceLaunchRequest(si, sponsor)
		if err != nil {
			t.Fatalf("serviceLaunchRequest(%q) = %v", sponsor, err)
		}
		defer cancel()
		ctx := r.Context()
		if p, since, ok := serviceSponsorshipFromContext(ctx); !ok || p != wantSponsor || !since.Equal(wantSince) {
			t.Errorf("sponsorship of %q = %q, %v, %v, want %q, %v, true", sponsor, p, since, ok, wantSponsor, wantSince)
		}
		if _, p, _ := serviceIdentityFromContext(ctx); p != wantSponsor {
			t.Errorf("the launch speaks for %q, want %q", p, wantSponsor)
		}
		g := ownerGuard(ctx, si.Principal())
		if !g.ServiceSince.Equal(si.SponsorSince) || g.ServiceSponsor != wantSponsor || !g.ServiceSponsorSince.Equal(wantSince) {
			t.Errorf("ownerGuard = %+v, want the epoch %v and %q since %v", g, si.SponsorSince, wantSponsor, wantSince)
		}
	}
	check(si, admitCoSponsor, admitCoSponsor, coSince)
	check(si, admitSponsor, admitSponsor, sponsorSince)
	removed := si
	removed.CoSponsors = nil
	check(removed, admitCoSponsor, admitSponsor, sponsorSince)
}
