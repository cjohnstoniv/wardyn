// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// rereadStore answers the first read of an identity with a stale copy and every later read with the current row,
// as a co-sponsor removal or promotion that commits between two reads does.
type rereadStore struct {
	*standingStore
	first types.ServiceIdentity
	reads int
}

func (s *rereadStore) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	s.reads++
	if s.reads == 1 {
		return s.first, nil
	}
	return s.standingStore.GetServiceIdentity(ctx, name)
}

// newRereadRig is the standing rig after sponsor-a was removed and co-sponsor sponsor-x promoted. The first read of the
// identity still shows the sponsor and the co-sponsor, so a run, a binding or a workload that sponsor-a made names a
// sponsor who no longer stands.
func newRereadRig(t *testing.T) (*standingRig, *rereadStore) {
	t.Helper()
	r := newStandingRig(t)
	stale := r.st.svc
	r.st.svc = types.ServiceIdentity{Name: "bot", Sponsor: standingX, SponsorSince: r.start}
	rs := &rereadStore{standingStore: r.st, first: stale}
	r.srv.cfg.Store = rs
	return r, rs
}

// refusingWorkloads records the refusal of a restart that may not launch.
type refusingWorkloads struct{ store.WorkloadStore }

func (refusingWorkloads) RefuseUnclaimedLaunch(context.Context, uuid.UUID, store.WorkloadRefusal) (bool, error) {
	return true, nil
}

// A liveness check that reads the identity once and judges the sponsor that read names asks again on a "no", so a
// promotion that lands in between is not a false "not live". It reads the identity once more and no more, and a "no"
// on that read stays a "no".
func TestServiceLivenessRereadsTheIdentityOnANo(t *testing.T) {
	ctx := context.Background()
	sites := []struct {
		name      string
		wantReads int
		live      func(t *testing.T, r *standingRig) bool
	}{
		{"serviceRunLive", 2, func(t *testing.T, r *standingRig) bool {
			t.Helper()
			ok, err := r.srv.serviceRunLive(ctx, r.botRun(standingA))
			if err != nil {
				t.Fatalf("serviceRunLive: %v", err)
			}
			return ok
		}},
		{"bindingLive", 2, func(t *testing.T, r *standingRig) bool {
			t.Helper()
			stale, err := r.srv.serviceRecord(ctx, "bot") // the first read, as the caller made it
			if err != nil {
				t.Fatal(err)
			}
			b := store.WorkloadBinding{Service: "bot", Sponsor: standingA, CreatedAt: r.run}
			ok, err := r.srv.bindingLive(ctx, b, stale)
			if err != nil {
				t.Fatalf("bindingLive: %v", err)
			}
			return ok
		}},
		{"restartLaunch", 2, func(t *testing.T, r *standingRig) bool {
			t.Helper()
			wl := store.Workload{Owner: types.ServicePrincipalPrefix + "bot", Generation: 1, CurrentGeneration: 1, UpdatedAt: r.run}
			launch, err := r.srv.restartLaunch(httptest.NewRequest(http.MethodPost, "/", nil), refusingWorkloads{}, wl, store.ServiceRequester{})
			if err != nil {
				t.Fatalf("restartLaunch: %v", err)
			}
			return launch.State != client.WorkloadRefused
		}},
	}
	for _, c := range sites {
		t.Run(c.name+" promoted between the reads", func(t *testing.T) {
			r, rs := newRereadRig(t)
			if !c.live(t, r) {
				t.Error("a sponsor promoted between the two reads made the check say not live")
			}
			if rs.reads != c.wantReads {
				t.Errorf("identity reads = %d, want %d (one re-read)", rs.reads, c.wantReads)
			}
		})
		t.Run(c.name+" a real no stays no", func(t *testing.T) {
			r, rs := newRereadRig(t)
			r.cut(standingX, r.run.Add(time.Minute)) // the promoted sponsor signed out since the work began
			if c.live(t, r) {
				t.Error("a sponsor signed out since the work began was judged live")
			}
			if rs.reads != c.wantReads {
				t.Errorf("identity reads = %d, want %d (one re-read)", rs.reads, c.wantReads)
			}
		})
	}
}
