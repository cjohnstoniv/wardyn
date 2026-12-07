// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// poolReviveStore is reviveStore plus the two reads the owner's pool re-check makes. The embedded pool
// and remote-runner stores are nil: any other method of those seams being called is a test failure
// worth a panic.
type poolReviveStore struct {
	*reviveStore
	store.RunnerPoolStore
	store.RemoteRunnerStore
	rows    []store.RunnerPoolCatalogueRow
	runners map[string]types.RemoteRunner
	members []types.RunnerPoolMember // the pool's members, as the run's runner pool membership check reads them
}

func (s *poolReviveStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, nil
}

func (s *poolReviveStore) GetRunnerPool(_ context.Context, id uuid.UUID) (types.RunnerPool, error) {
	for _, row := range s.rows {
		if row.Pool.ID == id {
			return row.Pool, nil
		}
	}
	return types.RunnerPool{}, store.ErrNotFound
}

func (s *poolReviveStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	return s.rows, nil
}

func (s *poolReviveStore) GetRemoteRunner(_ context.Context, id string) (store.RemoteRunnerRow, error) {
	rr, ok := s.runners[id]
	if !ok {
		return store.RemoteRunnerRow{}, store.ErrNotFound
	}
	return store.RemoteRunnerRow{Runner: rr}, nil
}

// reviveInPool puts the fixture's run in a pool the owner's catalogue holds (nil: the pool is gone from
// it), on remote runner executor when given.
func (f *reviveFixture) reviveInPool(row *store.RunnerPoolCatalogueRow, executor string, runners map[string]types.RemoteRunner) {
	ps := &poolReviveStore{reviveStore: f.rs, runners: runners}
	pool := uuid.New()
	if row != nil {
		row.Pool.ID = pool
		ps.rows = []store.RunnerPoolCatalogueRow{*row}
	}
	if executor != "" {
		ps.members = []types.RunnerPoolMember{{PoolID: pool, RemoteRunnerID: executor}}
	}
	f.srv.cfg.Store = ps
	f.st.run.UserType = types.UserTypeStandard
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool, executor
}

// reviveAsOwnerSession is the revive by the run's owner; truncated marks the group snapshot partial, and
// no groups at all (nil) is a session with no snapshot.
func (f *reviveFixture) reviveAsOwnerSession(t *testing.T, truncated bool, groups ...string) (int, string) {
	t.Helper()
	payload, err := json.Marshal(oidc.Session{V: oidc.SessionCodecVersion, Sub: f.run.CreatedBy, Email: ownerEmail, Role: oidc.RoleUser,
		UserType: types.UserTypeStandard, Groups: groups, GroupsTruncated: truncated, Expiry: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", signedSessionCookie(payload), "")
	return w.Code, w.Body.String()
}

// TestRevive_RechecksThePoolUsePolicyForTheOwner: a person a pool's use policy no longer names cannot
// revive a run on it, as they could not launch there. The owner's own session with a complete group
// snapshot is judged by their groups; anyone else's revive, and an owner whose snapshot is missing or
// truncated, by what the run records of the owner, so a group row never admits them and a user row only
// for the owner's sub.
func TestRevive_RechecksThePoolUsePolicyForTheOwner(t *testing.T) {
	group := func(g string) types.RunnerPoolSubject {
		return types.RunnerPoolSubject{SubjectType: types.CapabilitySubjectGroup, Subject: g}
	}
	user := func(u string) types.RunnerPoolSubject {
		return types.RunnerPoolSubject{SubjectType: types.CapabilitySubjectUser, Subject: u}
	}
	// theOwner stands for the run's owner in a row, filled in once the fixture's run exists.
	const theOwner = "<the owner>"
	for _, tc := range []struct {
		name    string
		policy  []types.RunnerPoolSubject // nil: no use policy
		gone    bool                      // the pool is no longer in the owner's catalogue
		asOwner bool
		groups  []string
		partial string // "truncated": the snapshot is partial; "none": the session has no snapshot
		refused bool
	}{
		{name: "owner still in a named group", policy: []types.RunnerPoolSubject{group("sre")}, asOwner: true, groups: []string{"sre"}},
		{name: "owner left the named group", policy: []types.RunnerPoolSubject{group("sre")}, asOwner: true, groups: []string{"design"}, refused: true},
		{name: "no use policy", asOwner: true, groups: []string{"design"}},
		{name: "pool gone from the catalogue", gone: true, asOwner: true, groups: []string{"sre"}, refused: true},
		{name: "owner, truncated snapshot, group row only", policy: []types.RunnerPoolSubject{group("sre")}, asOwner: true, groups: []string{"sre"}, partial: "truncated", refused: true},
		{name: "owner, no snapshot, group row only", policy: []types.RunnerPoolSubject{group("sre")}, asOwner: true, partial: "none", refused: true},
		{name: "owner, truncated snapshot, a user row names them", policy: []types.RunnerPoolSubject{group("sre"), user(theOwner)},
			asOwner: true, groups: []string{"sre"}, partial: "truncated"},
		{name: "admin, a group row never admits the owner", policy: []types.RunnerPoolSubject{group("sre")}, refused: true},
		{name: "admin, a user row names the owner", policy: []types.RunnerPoolSubject{user(theOwner)}},
		{name: "admin, a row for the owner's user type", policy: []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectUserType, Subject: types.UserTypeStandard}}},
		{name: "admin, a user row for another person", policy: []types.RunnerPoolSubject{user("someone.else")}, refused: true},
		{name: "admin, no use policy"},
		{name: "admin, pool gone from the catalogue", gone: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			var row *store.RunnerPoolCatalogueRow
			if !tc.gone {
				row = &store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{Name: "SRE", Scope: types.RunnerPoolOrganization}}
				if tc.policy != nil {
					subjects := slices.Clone(tc.policy)
					for i := range subjects {
						if subjects[i].Subject == theOwner {
							subjects[i].Subject = types.CanonicalUserSubject(f.run.CreatedBy)
						}
					}
					row.Policy = &types.RunnerPoolUsePolicy{Subjects: subjects}
				}
			}
			f.reviveInPool(row, "", nil)
			var code int
			var body string
			switch {
			case tc.asOwner && tc.partial == "none":
				code, body = f.reviveAsOwnerSession(t, false)
			case tc.asOwner:
				code, body = f.reviveAsOwnerSession(t, tc.partial == "truncated", tc.groups...)
			default:
				code, body = f.reviveAs(t, false)
			}
			if !tc.refused {
				if code != http.StatusOK {
					t.Fatalf("revive = %d %s, want 200", code, body)
				}
				return
			}
			if code != runnerpool.ReasonNotFound.Status() || !strings.Contains(body, runnerpool.NotFoundMsg()) {
				t.Fatalf("revive = %d %s; want %d with %q", code, body, runnerpool.ReasonNotFound.Status(), runnerpool.NotFoundMsg())
			}
			f.assertReviveRefused(t, string(runnerpool.ReasonNotFound))
		})
	}
}

// TestRevive_RechecksTheRemoteRunnerPeoplePolicyForTheOwner: a run on a remote-hosted runner in the
// owner's own pool is revived only while the runner's people policy still admits the owner.
func TestRevive_RechecksTheRemoteRunnerPeoplePolicyForTheOwner(t *testing.T) {
	const rid = "laptop-farm"
	for _, tc := range []struct {
		name    string
		runner  *types.RemoteRunner // nil: the runner is gone
		asOwner bool
		groups  []string
		// truncated marks the owner's group snapshot partial.
		truncated bool
		refused   bool
	}{
		{name: "everyone", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsEveryone}, asOwner: true, groups: []string{"design"}},
		{name: "policy switched off", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsOff}, asOwner: true, groups: []string{"design"}, refused: true},
		{name: "listed group, owner still in it", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsListed,
			PeopleSubjects: []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectGroup, Subject: "sre"}}}, asOwner: true, groups: []string{"sre"}},
		{name: "listed group, owner left it", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsListed,
			PeopleSubjects: []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectGroup, Subject: "sre"}}}, asOwner: true, groups: []string{"design"}, refused: true},
		{name: "runner gone", asOwner: true, groups: []string{"design"}, refused: true},
		{name: "admin, policy switched off", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsOff}, refused: true},
		{name: "admin, a listed group never admits the owner", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsListed,
			PeopleSubjects: []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectGroup, Subject: "sre"}}}, refused: true},
		{name: "admin, everyone", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsEveryone}},
		{name: "owner, truncated snapshot, listed group", runner: &types.RemoteRunner{ID: rid, PeoplePools: types.PeoplePoolsListed,
			PeopleSubjects: []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectGroup, Subject: "sre"}}},
			asOwner: true, groups: []string{"sre"}, truncated: true, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			runners := map[string]types.RemoteRunner{}
			if tc.runner != nil {
				runners[rid] = *tc.runner
			}
			f.reviveInPool(&store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{Name: "Mine", Scope: types.RunnerPoolUser, Owner: f.run.CreatedBy}}, rid, runners)
			var code int
			var body string
			if tc.asOwner {
				code, body = f.reviveAsOwnerSession(t, tc.truncated, tc.groups...)
			} else {
				code, body = f.reviveAs(t, false)
			}
			if !tc.refused {
				if code != http.StatusOK {
					t.Fatalf("revive = %d %s, want 200", code, body)
				}
				return
			}
			if code != runnerpool.ReasonMemberMismatch.Status() || !strings.Contains(body, runnerpool.RemoteNotAvailableMsg(rid)) {
				t.Fatalf("revive = %d %s; want %d with %q", code, body, runnerpool.ReasonMemberMismatch.Status(), runnerpool.RemoteNotAvailableMsg(rid))
			}
			f.assertReviveRefused(t, string(runnerpool.ReasonMemberMismatch))
		})
	}
}

// TestRevive_RefusesARunnerRemovedFromItsPool: a run on a remote-hosted runner whose runner has since left the
// pool the run was placed in is refused, naming the pool, with the run left lost; with the runner back in the
// pool the same revive goes through.
func TestRevive_RefusesARunnerRemovedFromItsPool(t *testing.T) {
	const rid = "laptop-farm"
	f, _ := newOwnerFixture(t)
	f.reviveInPool(&store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{Name: "Mine", Scope: types.RunnerPoolUser, Owner: f.run.CreatedBy}}, rid,
		map[string]types.RemoteRunner{rid: {ID: rid, PeoplePools: types.PeoplePoolsEveryone}})
	ps := f.srv.cfg.Store.(*poolReviveStore)
	joined := ps.members
	ps.members = nil // the runner was removed from the pool
	// The fixture's own sweep already stopped the lost run's proxy once; the refusal must add no stop or replace.
	stops := f.rr.proxyStopCount()

	code, body := f.reviveAs(t, false)
	if code != http.StatusConflict || !strings.Contains(body, runnerLeftPoolMsg("Mine")) {
		t.Fatalf("revive of a run whose runner left its pool = %d %s; want 409 with %q", code, body, runnerLeftPoolMsg("Mine"))
	}
	f.assertReviveRefused(t, reasonRunnerLeftPool)
	// The lost run stays lost: still RUNNING with its lost mark, its proxy neither replaced nor stopped.
	if got, n := f.st.State(), f.rr.proxyStopCount()-stops; got != types.RunRunning || n != 0 || len(f.rr.replaced) != 0 {
		t.Errorf("after the refusal: state %s, proxy stops %d, replaces %d; want RUNNING, 0 and 0", got, n, len(f.rr.replaced))
	}

	ps.members = joined // added back
	if code, body = f.reviveAs(t, false); code != http.StatusOK {
		t.Fatalf("revive with the runner back in its pool = %d %s, want 200", code, body)
	}
}

// readbackPoolStore is the readback store (the live egress edit's) with a remote-hosted runner's pool: its catalogue
// row, its runner and its members.
type readbackPoolStore struct {
	*readbackStore
	store.RunnerPoolStore
	store.RemoteRunnerStore
	pool    store.RunnerPoolCatalogueRow
	runners map[string]types.RemoteRunner
	members []types.RunnerPoolMember
}

func (s *readbackPoolStore) ListRunnerPoolCatalogue(context.Context, string, bool) ([]store.RunnerPoolCatalogueRow, error) {
	return []store.RunnerPoolCatalogueRow{s.pool}, nil
}

func (s *readbackPoolStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, nil
}

func (s *readbackPoolStore) GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error) {
	return s.pool.Pool, nil
}

func (s *readbackPoolStore) GetRemoteRunner(_ context.Context, id string) (store.RemoteRunnerRow, error) {
	rr, ok := s.runners[id]
	if !ok {
		return store.RemoteRunnerRow{}, store.ErrNotFound
	}
	return store.RemoteRunnerRow{Runner: rr}, nil
}

// TestEgressEdit_RefusesARunnerRemovedFromItsPool: a live run on a remote-hosted runner that has left its pool has
// its egress edit refused, naming the pool, with the run left RUNNING and live on its existing policy: no proxy is
// replaced or stopped.
func TestEgressEdit_RefusesARunnerRemovedFromItsPool(t *testing.T) {
	const rid = "laptop-farm"
	f := newEgressEditFixture(t)
	pool := types.RunnerPool{ID: uuid.New(), Name: "Mine", Scope: types.RunnerPoolUser, Owner: f.run.CreatedBy}
	ps := &readbackPoolStore{readbackStore: f.rb, pool: store.RunnerPoolCatalogueRow{Pool: pool},
		runners: map[string]types.RemoteRunner{rid: {ID: rid, PeoplePools: types.PeoplePoolsEveryone}}}
	f.srv.cfg.Store = ps
	f.st.run.UserType = types.UserTypeStandard
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool.ID, rid
	// The fixture's run was lost before it was made live again, and that sweep stopped its proxy once.
	stops := f.lr.proxyStopCount()

	w := f.editEgress(t, `{"deny_hosts":["evil.example"]}`)
	if w.Code != http.StatusConflict || errorReason(w) != reasonRunnerLeftPool || !strings.Contains(w.Body.String(), runnerLeftPoolMsg("Mine")) {
		t.Fatalf("edit of a run whose runner left its pool = %d %s, want 409 %s naming the pool", w.Code, w.Body.String(), reasonRunnerLeftPool)
	}
	if lostAt, _ := f.st.lost(); lostAt != nil || f.st.State() != types.RunRunning {
		t.Errorf("after the refusal: lost at %v, state %s; want a live RUNNING run", lostAt, f.st.State())
	}
	if n, stopped := len(f.rr.replaced), f.lr.proxyStopCount()-stops; n != 0 || stopped != 0 {
		t.Errorf("proxy replaces = %d, stops = %d; want 0 and 0: the live proxy was not touched", n, stopped)
	}
}
