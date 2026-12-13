// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// extendPoolStore is the end-wait fixture's store plus the pool reads an extension makes: the catalogue the
// owner's pool check reads and the pool's members.
type extendPoolStore struct {
	*leaseStore
	store.RunnerPoolStore
	rows      []store.RunnerPoolCatalogueRow
	members   []types.RunnerPoolMember
	memberErr error
}

func (s *extendPoolStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	return s.rows, nil
}

func (s *extendPoolStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, s.memberErr
}

func (s *extendPoolStore) GetRunnerPool(_ context.Context, id uuid.UUID) (types.RunnerPool, error) {
	for _, row := range s.rows {
		if row.Pool.ID == id {
			return row.Pool, nil
		}
	}
	return types.RunnerPool{}, store.ErrNotFound
}

// TestPatchRunEnd_ExtensionKeepsTheRevivePoolDecisions: moving a run's end later asks the pool questions a
// revive asks: the owner's pool use permission and the run's runner still being a member of its pool. Each
// refusal answers as the revive does, writes one denied run.end.set row and leaves the end where it was; a
// shortening is never asked.
func TestPatchRunEnd_ExtensionKeepsTheRevivePoolDecisions(t *testing.T) {
	const rid = "laptop-farm"
	week := func(f *endWaitFixture) string { return endsAtBody(f.now.Add(7 * 24 * time.Hour)) }
	soon := func(f *endWaitFixture) string { return endsAtBody(f.now.Add(time.Hour)) }
	for _, tc := range []struct {
		name    string
		arrange func(*extendPoolStore)
		body    func(*endWaitFixture) string
		code    int
		reason  string
	}{
		{"still permitted and a member", func(*extendPoolStore) {}, week, http.StatusOK, ""},
		{"pool use permission withdrawn", func(s *extendPoolStore) { s.rows = nil }, week, runnerpool.ReasonNotFound.Status(), string(runnerpool.ReasonNotFound)},
		{"runner removed from the pool", func(s *extendPoolStore) { s.members = nil }, week, http.StatusConflict, reasonRunnerLeftPool},
		{"membership unreadable", func(s *extendPoolStore) { s.memberErr = errors.New("members unreadable") }, week, http.StatusServiceUnavailable, reasonOwnerUnverifiable},
		{"shorten, runner removed", func(s *extendPoolStore) { s.members = nil }, soon, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400})
			pool := uuid.New()
			ps := &extendPoolStore{leaseStore: f.st,
				rows:    []store.RunnerPoolCatalogueRow{{Pool: types.RunnerPool{ID: pool, Name: "Shared", Scope: types.RunnerPoolOrganization}}},
				members: []types.RunnerPoolMember{{PoolID: pool, RemoteRunnerID: rid}}}
			f.srv.cfg.Store = ps
			f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool, rid
			tc.arrange(ps)
			cookie := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
			if code, _ := f.patch(t, cookie, tc.body(f)); code != tc.code {
				t.Fatalf("PATCH = %d, want %d", code, tc.code)
			}
			if tc.reason == "" {
				return
			}
			if end, _ := f.stored(); end == nil || !end.Equal(f.end) {
				t.Errorf("stored end = %v; a refused extension moved it", end)
			}
			rows := f.rows(t, "run.end.set")
			if len(rows) != 1 || rows[0].Outcome != "denied" || leaseAuditData(t, rows[0])["reason"] != tc.reason {
				t.Errorf("run.end.set rows = %+v; want one denied row, reason %s", rows, tc.reason)
			}
		})
	}
}

// resumeUsePolicyStore is a resume fixture's pool store with a catalogue that no longer lists the run's pool: the
// owner may not use it now.
type resumeUsePolicyStore struct{ *resumePoolStore }

func (resumeUsePolicyStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	return nil, nil
}

// TestResumeRun_OwnerSessionAsksThePoolUsePolicy: the owner's own Resume of a paused run asks the pool use
// policy an extension asks, so a pool the owner may no longer use leaves the run paused, thaws nothing, answers
// as a revive does and writes one denied run.resume row. A resume that is not the owner's (here the system's) does not ask
// it: the runner is still a member, so the same run thaws.
func TestResumeRun_OwnerSessionAsksThePoolUsePolicy(t *testing.T) {
	f, ps := newResumePoolFixture(t, "laptop-farm")
	f.srv.cfg.Store = resumeUsePolicyStore{ps}
	owner := ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)

	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/resume", owner, "")
	want := string(runnerpool.ReasonNotFound)
	if w.Code != runnerpool.ReasonNotFound.Status() || reasonOf(t, w) != want {
		t.Fatalf("owner's resume with the pool's use withdrawn = %d %s, want %d %s", w.Code, w.Body.String(), runnerpool.ReasonNotFound.Status(), want)
	}
	if _, thaws := f.rn.counts(); thaws != 0 {
		t.Errorf("thaws = %d, want 0: a refused resume never thaws the agent", thaws)
	}
	if pausedAt, _ := f.st.paused(); pausedAt == nil {
		t.Error("the pause was cleared by a refused resume")
	}
	if rows := f.rows("run.resume", "denied"); len(rows) != 1 || leaseAuditData(t, rows[0])["refusal"] != want {
		t.Errorf("run.resume denied rows = %+v, want one with refusal %s", rows, want)
	}

	if err := f.srv.resumeRun(context.Background(), ps, f.st.run, types.ActorSystem, "wardynd", "request_closed"); err != nil {
		t.Fatalf("a resume that is not the owner's = %v, want nil: the use policy is the owner's alone", err)
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d, want 1", thaws)
	}
}
