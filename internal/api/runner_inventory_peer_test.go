// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// capsHolder is a runners page whose runners another replica holds: each caps read of one asks lookup for its
// holder, which counts the reads per runner.
type capsHolder struct {
	mu     sync.Mutex
	reads  map[uuid.UUID]int
	view   *remote.HolderView
	trans  *remote.PeerTransport
	routes map[uuid.UUID]remote.PeerRoute
}

func newCapsHolder(t *testing.T, lookup func(ctx context.Context, id uuid.UUID) error) *capsHolder {
	t.Helper()
	h := &capsHolder{reads: map[uuid.UUID]int{}, routes: map[uuid.UUID]remote.PeerRoute{}}
	h.view = remote.NewHolderView("this-replica", func(context.Context) (map[uuid.UUID]remote.PeerRoute, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		out := make(map[uuid.UUID]remote.PeerRoute, len(h.routes))
		for id, r := range h.routes {
			out[id] = r
		}
		return out, nil
	})
	h.trans = remote.NewPeerTransport(remote.PeerConfig{}, "this-replica", func(ctx context.Context, id uuid.UUID) (remote.PeerRoute, bool, error) {
		h.mu.Lock()
		h.reads[id]++
		r := h.routes[id]
		h.mu.Unlock()
		if err := lookup(ctx, id); err != nil {
			return remote.PeerRoute{}, false, err
		}
		return r, true, nil
	})
	return h
}

// hold registers runner id on srv as held by the other replica.
func (h *capsHolder) hold(t *testing.T, srv *Server, id uuid.UUID) {
	t.Helper()
	h.mu.Lock()
	h.routes[id] = remote.PeerRoute{ReplicaID: "holder-replica", PeerURL: "https://holder.invalid", SessionID: uuid.New()}
	h.mu.Unlock()
	if err := h.view.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	l := &remote.Link{}
	l.UsePeer(id, h.view, h.trans)
	srv.runnerStreams.subs[id] = runnerEndpoint{sub: remote.New(id.String(), l, remote.Options{}), link: l}
}

func (h *capsHolder) readsOf(id uuid.UUID) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads[id]
}

// holdHere registers runner id on srv with caps held in this process.
func holdHere(t *testing.T, srv *Server, id uuid.UUID, caps runnerwire.Caps) {
	t.Helper()
	data, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	srv.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
}

// A runners page reads each runner's caps once, for its capacity, folders, macOS VM and usage alike; a failed read
// from the replica holding one runner leaves that runner's fields empty and every other row whole.
func TestRunnersPageReadsCapsOncePerRunner(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	h := newCapsHolder(t, func(context.Context, uuid.UUID) error { return errors.New("the holder is unreachable") })
	caps := runnerwire.Caps{CPUMillisMax: 4000, MemoryMiBMax: 8192, Folders: true, MacOSVM: &runnerwire.MacVMCaps{MinCPUs: 4}}
	here1 := f.addRunner(srv, "alice", "here-1", types.RunnerClaimed, time.Hour)
	away1 := f.addRunner(srv, "alice", "away-1", types.RunnerClaimed, time.Hour)
	away2 := f.addRunner(srv, "alice", "away-2", types.RunnerClaimed, time.Hour)
	here2 := f.addRunner(srv, "alice", "here-2", types.RunnerClaimed, time.Hour)
	holdHere(t, srv, here1.ID, caps)
	holdHere(t, srv, here2.ID, caps)
	h.hold(t, srv, away1.ID)
	h.hold(t, srv, away2.ID)

	alice := memberModeSSOSession(t, "alice", "alice@example.com", oidc.RoleUser, false)
	views := viewIDs(runnerViewsOf(t, doSSO(t, srv, http.MethodGet, "/api/v1/me/runners", alice, "")))
	for _, id := range []uuid.UUID{away1.ID, away2.ID} {
		if n := h.readsOf(id); n != 1 {
			t.Errorf("runner %s: %d caps reads for one page, want 1", id, n)
		}
		if v := views[id]; v.Capacity != nil || v.Folders || v.MacOSVM != nil || v.Usage.Reported != nil {
			t.Errorf("runner %s with a failed caps read shows caps: %+v", id, v)
		}
	}
	for _, id := range []uuid.UUID{here1.ID, here2.ID} {
		if v := views[id]; v.Capacity == nil || !v.Folders || v.MacOSVM == nil || v.Usage.Reported == nil {
			t.Errorf("runner %s lost its caps beside a failed read: %+v", id, v)
		}
	}
}

// A runners page whose caller goes away stops every caps read it has pending: each one's wait ends with the
// request, not with the read's own limit.
func TestRunnersPageCapsReadsEndWithTheRequest(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	started := make(chan struct{}, 8)
	var mu sync.Mutex
	var ends []error
	h := newCapsHolder(t, func(ctx context.Context, _ uuid.UUID) error {
		started <- struct{}{}
		<-ctx.Done()
		mu.Lock()
		ends = append(ends, context.Cause(ctx))
		mu.Unlock()
		return ctx.Err()
	})
	var rows []types.Runner
	for _, name := range []string{"away-1", "away-2", "away-3"} {
		row := f.addRunner(srv, "alice", name, types.RunnerClaimed, time.Hour)
		h.hold(t, srv, row.ID)
		rows = append(rows, row)
	}
	rs, ok := srv.cfg.Store.(store.RunnerInventoryStore)
	if !ok {
		t.Fatal("the test store keeps no runner inventory")
	}
	ctx, cancel := context.WithCancel(t.Context())
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me/runners", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.runnerViews(httptest.NewRecorder(), r, rs, rows, false)
	}()
	<-started
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(ends) != len(rows) {
		t.Fatalf("%d caps reads ended, want one per runner (%d)", len(ends), len(rows))
	}
	for i, err := range ends {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("caps read %d ended with %v, want the request's cancel", i, err)
		}
	}
	for _, row := range rows {
		if n := h.readsOf(row.ID); n != 1 {
			t.Errorf("runner %s: %d caps reads, want 1", row.ID, n)
		}
	}
}

// A runners page reads its rows' capabilities under one shared budget with a bounded number in flight: holders that
// each answer slowly cost the page the budget once, not once per row, and every row still returns in order.
func TestRunnersPageSharesOneCapsBudgetAcrossRows(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	defer func(b time.Duration, w int) { runnerCapsPageBudget, runnerCapsPageWorkers = b, w }(runnerCapsPageBudget, runnerCapsPageWorkers)
	runnerCapsPageBudget, runnerCapsPageWorkers = 150*time.Millisecond, 2
	var mu sync.Mutex
	inFlight, peak := 0, 0
	h := newCapsHolder(t, func(ctx context.Context, _ uuid.UUID) error {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
			return errors.New("the holder answered late")
		}
	})
	var rows []types.Runner
	for _, name := range []string{"slow-1", "slow-2", "slow-3", "slow-4", "slow-5", "slow-6"} {
		row := f.addRunner(srv, "alice", name, types.RunnerClaimed, time.Hour)
		h.hold(t, srv, row.ID)
		rows = append(rows, row)
	}
	rs, ok := srv.cfg.Store.(store.RunnerInventoryStore)
	if !ok {
		t.Fatal("the test store keeps no runner inventory")
	}
	start := time.Now()
	views, ok := srv.runnerViews(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/me/runners", nil), rs, rows, false)
	if !ok {
		t.Fatal("the page failed")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("the page took %v for six slow holders, want about the shared %v budget", took, runnerCapsPageBudget)
	}
	mu.Lock()
	if peak > runnerCapsPageWorkers {
		t.Errorf("%d caps reads in flight at once, want at most %d", peak, runnerCapsPageWorkers)
	}
	mu.Unlock()
	if len(views) != len(rows) {
		t.Fatalf("%d views, want %d", len(views), len(rows))
	}
	for i, row := range rows {
		if views[i].ID != row.ID || views[i].Name != row.Name || views[i].Capacity != nil {
			t.Errorf("view %d = %+v, want runner %s with its stored fields and no reported capacity", i, views[i], row.ID)
		}
	}
}

// A runners page shows a Kubernetes runner's own NetworkPolicy verdict and its check time: present for caps that
// carry one (an old check time too, left to the reader to age), the verdict alone when the check time is ahead of
// this server's clock, and absent for a runner that is not a Kubernetes runner, one that sent no verdict, one whose
// verdict this build does not know, and one whose caps this replica cannot read.
func TestRunnersPageShowsEachRunnersNetworkPolicy(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	srv.cfg.Now = func() time.Time { return now }
	k8s := func(v string, at time.Time) runnerwire.Caps {
		return runnerwire.Caps{RunsNamespaces: []string{"wardyn-runs"},
			Support: substrate.ClassSupport{NetworkPolicyCheck: runner.NetPolCheck{Verdict: v, At: at}}}
	}
	fresh, old, ahead := now.Add(-time.Minute), now.Add(-72*time.Hour), now.Add(2*time.Hour)
	cases := map[string]runnerwire.Caps{
		"present":       k8s(runner.NetPolEnforced, fresh),
		"stale":         k8s(runner.NetPolNotProven, old),
		"ahead":         k8s(runner.NetPolRefused, ahead),
		"no-verdict":    {RunsNamespaces: []string{"wardyn-runs"}},
		"unknown":       k8s("something-new", fresh),
		"not-k8s":       {Support: substrate.ClassSupport{NetworkPolicyCheck: runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: fresh}}},
		"no-caps-here":  {},
		"away-unread":   {},
		"present-again": k8s(runner.NetPolUnenforced, fresh),
	}
	ids := map[string]uuid.UUID{}
	h := newCapsHolder(t, func(context.Context, uuid.UUID) error { return errors.New("the holder is unreachable") })
	for name, caps := range cases {
		row := f.addRunner(srv, "alice", name, types.RunnerClaimed, time.Hour)
		ids[name] = row.ID
		switch name {
		case "away-unread":
			h.hold(t, srv, row.ID)
		case "no-caps-here":
			// no endpoint: this replica holds nothing for it
		default:
			holdHere(t, srv, row.ID, caps)
		}
	}
	alice := memberModeSSOSession(t, "alice", "alice@example.com", oidc.RoleUser, false)
	views := viewIDs(runnerViewsOf(t, doSSO(t, srv, http.MethodGet, "/api/v1/me/runners", alice, "")))
	want := map[string]struct {
		verdict string
		at      *time.Time
	}{
		"present": {runner.NetPolEnforced, &fresh}, "stale": {runner.NetPolNotProven, &old},
		"ahead": {runner.NetPolRefused, nil}, "present-again": {runner.NetPolUnenforced, &fresh},
		"no-verdict": {}, "unknown": {}, "not-k8s": {}, "no-caps-here": {}, "away-unread": {},
	}
	for name, w := range want {
		v := views[ids[name]]
		if v.NetworkPolicy != w.verdict {
			t.Errorf("%s: network_policy %q, want %q", name, v.NetworkPolicy, w.verdict)
		}
		switch {
		case w.at == nil && v.NetworkPolicyCheckedAt != nil:
			t.Errorf("%s: network_policy_checked_at %v, want none", name, *v.NetworkPolicyCheckedAt)
		case w.at != nil && (v.NetworkPolicyCheckedAt == nil || !v.NetworkPolicyCheckedAt.Equal(*w.at)):
			t.Errorf("%s: network_policy_checked_at %v, want %v", name, v.NetworkPolicyCheckedAt, *w.at)
		}
	}
}
