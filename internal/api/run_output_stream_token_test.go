// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// liveTokenStore answers the reads a followed stream's re-check makes: the admitting token's liveness by id, and for
// a service identity that it is still sponsored (always, here). Nothing else is asked.
type liveTokenStore struct {
	unsupportedRunStore
	store.ServiceIdentityStore
	live map[uuid.UUID]bool
	fail bool
}

func (s *liveTokenStore) GetLiveAPIToken(_ context.Context, id uuid.UUID) (types.APIToken, error) {
	if s.fail {
		return types.APIToken{}, errors.New("store down")
	}
	if !s.live[id] {
		return types.APIToken{}, store.ErrNotFound
	}
	return types.APIToken{ID: id}, nil
}

func (s *liveTokenStore) ServiceStillSponsored(context.Context, string, string, time.Time) (bool, error) {
	return true, nil
}

func (s *liveTokenStore) ServiceSponsorStanding(context.Context, string, string, time.Time, bool) (bool, error) {
	return true, nil
}

// A stream an API token admitted ends at its next re-check once that token can no longer authenticate (revoked,
// expired, or its CLI session ended all read as not live) or the store cannot say, for a person's token and a
// service identity's alike, while the principal's revocation cut, the sponsorship and the run all still hold. The
// output stream's release fence, the lifecycle stream's keepalive and the walls stream's tick ask the same check,
// beside an issuer cut too.
func TestStreamReaders_EndWhenTheAdmittingTokenDies(t *testing.T) {
	const person, service = "sub-member", "ops-bot"
	for _, tc := range []struct {
		name    string
		ctx     func(context.Context, uuid.UUID) context.Context
		creator string
	}{
		{"person token", func(ctx context.Context, id uuid.UUID) context.Context {
			return withAPITokenID(withHumanIdentity(ctx, person, "member@corp.example", oidc.RoleUser, "", nil, false), id)
		}, person},
		{"service token", func(ctx context.Context, id uuid.UUID) context.Context {
			si := types.ServiceIdentity{Name: service, Sponsor: "sub-sponsor"}
			ctx = withServiceAdmitted(ctx, si, si.Sponsor, si.SponsorSince)
			return withAPITokenID(ctx, id)
		}, types.ServicePrincipalPrefix + service},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			fs := &liveTokenStore{live: map[uuid.UUID]bool{id: true}}
			srv := &Server{cfg: Config{Store: fs, SessionRevocations: fakeAuthzSessionRevocations{}, Now: time.Now}}
			r := httptest.NewRequest(http.MethodGet, "/api/v1/runs/x/output/stream", nil)
			r = r.WithContext(tc.ctx(r.Context(), id))
			opened := time.Now().UTC()
			run := types.AgentRun{ID: uuid.New(), CreatedBy: tc.creator, State: types.RunRunning}
			st := &outputStream{s: srv, r: r, principal: tc.creator, openedAt: opened}
			cut := &streamCut{}
			ends := func() [5]bool {
				issuer := *st
				issuer.cut = cut
				return [5]bool{!st.stillAuthorized(run), !issuer.stillAuthorized(run),
					srv.eventsReaderGone(r, nil, tc.creator, opened), srv.eventsReaderGone(r, cut, tc.creator, opened),
					srv.wallsReaderGone(r, tc.creator, opened)}
			}
			if got := ends(); got != [5]bool{} {
				t.Fatalf("live token: ends = %v, want every stream to go on", got)
			}
			fs.live[id] = false
			if got := ends(); got != [5]bool{true, true, true, true, true} {
				t.Fatalf("token no longer live: ends = %v, want every stream to end", got)
			}
			fs.live[id], fs.fail = true, true
			if got := ends(); got != [5]bool{true, true, true, true, true} {
				t.Fatalf("token read failed: ends = %v, want every stream to end", got)
			}
		})
	}
	// A store that cannot re-read a token ends a token's stream; a stream no token admitted asks nothing of it.
	srv := &Server{cfg: Config{Store: unsupportedRunStore{}, Now: time.Now}}
	if !srv.admittedTokenGone(withAPITokenID(context.Background(), uuid.New())) {
		t.Fatal("a store without the token read kept a token's stream")
	}
	if srv.admittedTokenGone(context.Background()) {
		t.Fatal("a stream no API token admitted was ended by the token check")
	}
	walls := func(ctx context.Context) bool {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/walls/stream", nil)
		return srv.wallsReaderGone(r.WithContext(ctx), "", time.Now().UTC())
	}
	if !walls(withAPITokenID(context.Background(), uuid.New())) || walls(context.Background()) {
		t.Fatal("the walls stream does not ask the token check as the run streams do")
	}
}
