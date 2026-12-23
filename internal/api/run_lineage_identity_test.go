// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lineageStore is a store.RunTrees that holds run rows and each run's ancestors, nearest first; a run it holds no row
// for reads as store.ErrNotFound, as an ordinary create's does before its insert.
type lineageStore struct {
	unsupportedRunStore
	runs      map[uuid.UUID]types.AgentRun
	ancestors map[uuid.UUID][]types.AgentRun
}

var _ store.RunTrees = (*lineageStore)(nil)

func (s *lineageStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	if r, ok := s.runs[id]; ok {
		return r, nil
	}
	return types.AgentRun{}, store.ErrNotFound
}

func (s *lineageStore) RunAncestors(_ context.Context, id uuid.UUID) ([]types.AgentRun, error) {
	return s.ancestors[id], nil
}

func (*lineageStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}
func (*lineageStore) OrphanChildRuns(context.Context, int) ([]types.AgentRun, error) { return nil, nil }
func (*lineageStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return 0, false, nil
}
func (*lineageStore) SetRunTreeRootMax(context.Context, uuid.UUID, int64) error { return nil }
func (*lineageStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error)  { return 0, nil }

// actSubs is the sub of each act claim in token, outermost first, read without verifying it.
func actSubs(t *testing.T, token string) []string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	var subs []string
	for act, _ := m["act"].(map[string]any); act != nil; act, _ = act["act"].(map[string]any) {
		sub, _ := act["sub"].(string)
		subs = append(subs, sub)
	}
	return subs
}

func lineageRun(t *testing.T, parent *types.AgentRun, workloadForm bool) types.AgentRun {
	t.Helper()
	r := types.AgentRun{ID: uuid.New(), CreatedBy: "alice@example.com", State: types.RunRunning}
	r.SPIFFEID = "spiffe://wardyn.local/agent-run/" + r.ID.String()
	if workloadForm {
		r.SPIFFEID = testWorkloadRunID(t, r.ID)
	}
	if parent != nil {
		pid := parent.ID
		r.ParentRunID, r.ChildDepth = &pid, parent.ChildDepth+1
	}
	return r
}

func lineageServer(t *testing.T, st *lineageStore) (*Server, *harness) {
	t.Helper()
	h := newHarness(t)
	return New(baseTestConfig(h, st)), h
}

// A child run's create mints before its row is stored, with its parent and the parent's ancestors in hand: the token
// names them in act, nearest first, under its own, and still verifies as the child's.
func TestChildRunTokenCarriesLineage(t *testing.T) {
	root := lineageRun(t, nil, true)
	parent := lineageRun(t, &root, false)
	srv, h := lineageServer(t, &lineageStore{})
	ctx := withChildRunCreate(context.Background(), &childRunCreate{parent: parent, ancestors: []types.AgentRun{root}})
	runID := uuid.New()
	id, err := srv.mintRunIdentity(ctx, runID, testRunWorkload, "alice@example.com", "", false)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if got, want := actSubs(t, id.Token), []string{id.SPIFFEID, parent.SPIFFEID, root.SPIFFEID}; !slices.Equal(got, want) {
		t.Errorf("act chain = %v, want %v", got, want)
	}
	if cl, err := h.idp.Verify(context.Background(), id.Token, internalAudience); err != nil || cl.RunID != runID || cl.SPIFFEID != id.SPIFFEID {
		t.Errorf("Verify = %+v, %v; want the child's own claims", cl, err)
	}

	// A parent with no identity is no lineage to leave out: the mint is refused.
	noID := parent
	noID.SPIFFEID = ""
	ctx = withChildRunCreate(context.Background(), &childRunCreate{parent: noID, ancestors: []types.AgentRun{root}})
	if _, err := srv.mintRunIdentity(ctx, uuid.New(), identity.Workload{}, "alice@example.com", "", false); !errors.Is(err, errParentNoIdentity) {
		t.Errorf("a parent with no SPIFFE ID = %v, want errParentNoIdentity", err)
	}
}

// A revive, a renewal and an MCP sandbox's mint read the lineage from the stored run, so the new token names the same
// ancestors as the first.
func TestReviveKeepsLineage(t *testing.T) {
	root := lineageRun(t, nil, false)
	parent := lineageRun(t, &root, false)
	child := lineageRun(t, &parent, true)
	srv, _ := lineageServer(t, &lineageStore{
		runs:      map[uuid.UUID]types.AgentRun{root.ID: root, parent.ID: parent, child.ID: child},
		ancestors: map[uuid.UUID][]types.AgentRun{child.ID: {parent, root}},
	})
	id, rerr := srv.reviveMintIdentity(context.Background(), child)
	if rerr != nil {
		t.Fatalf("revive mint: %+v", rerr)
	}
	if got, want := actSubs(t, id.Token), []string{child.SPIFFEID, parent.SPIFFEID, root.SPIFFEID}; !slices.Equal(got, want) {
		t.Errorf("act chain = %v, want %v", got, want)
	}
	// A run with no parent, stored or not, is minted with no nested act.
	for _, st := range []*lineageStore{{runs: map[uuid.UUID]types.AgentRun{root.ID: root}}, {}} {
		srv, _ := lineageServer(t, st)
		id, rerr := srv.reviveMintIdentity(context.Background(), root)
		if rerr != nil || len(actSubs(t, id.Token)) != 1 {
			t.Errorf("a root's revive = %+v, %v; want its own act alone", actSubs(t, id.Token), rerr)
		}
	}
}

// A stored child run whose ancestors read as none is not minted: its token never leaves out its lineage, as its
// gateway token does not.
func TestChildRunMintRefusedWithoutAncestors(t *testing.T) {
	root := lineageRun(t, nil, false)
	child := lineageRun(t, &root, false)
	srv, _ := lineageServer(t, &lineageStore{runs: map[uuid.UUID]types.AgentRun{child.ID: child}})
	if _, err := srv.mintRunIdentity(context.Background(), child.ID, identity.Workload{}, "alice@example.com", "", false); !errors.Is(err, errChildRunNoAncestors) {
		t.Errorf("mint of a child with no ancestors = %v, want %v", err, errChildRunNoAncestors)
	}
}

// An ordinary create mints before its row is inserted: the read finds no run, which is no lineage, and the token has
// no nested act.
func TestOrdinaryCreateMintsWithoutLineage(t *testing.T) {
	srv, _ := lineageServer(t, &lineageStore{})
	id, err := srv.mintRunIdentity(context.Background(), uuid.New(), identity.Workload{}, "alice@example.com", "", false)
	if err != nil {
		t.Fatalf("mint run identity: %v", err)
	}
	if got := actSubs(t, id.Token); !slices.Equal(got, []string{id.SPIFFEID}) {
		t.Errorf("act chain = %v, want the run's own alone", got)
	}
}

// A child run's gateway token names its ancestors in act, nearest first, each in the form the run is named as its
// own actor, then the root's portal agent; the portal is the root's.
func TestGatewayTokenOfChildNamesAncestors(t *testing.T) {
	f := newGatewayFixture(t)
	root := lineageRun(t, nil, true)
	parent := lineageRun(t, &root, false)
	d := f.delegatedRunWithActor(t, &testActor)
	root.CreatedVia, root.CreatedViaActor = f.run.CreatedVia, &testActor
	child := f.run
	child.CreatedVia, child.CreatedViaActor = nil, nil
	child.ParentRunID, child.ChildDepth = &parent.ID, 2
	f.st.set(func(s *gatewayStore) { s.run = child })
	f.srv.cfg.Store = &gatewayLineageStore{gatewayStore: f.st, ancestors: []types.AgentRun{parent, root}}

	w := f.mint(t)
	if w.Code != 200 {
		t.Fatalf("mint = %d %s", w.Code, w.Body)
	}
	token := gatewayMintedToken(t, w.Body.Bytes())
	want := []string{"spiffe://wardyn.local/agent-run/" + child.ID.String(), parent.SPIFFEID, root.SPIFFEID, testActor.Sub}
	if got := actSubs(t, token); !slices.Equal(got, want) {
		t.Errorf("act chain = %v, want %v", got, want)
	}
	if _, m := gatewayClaimsOf(t, token); m["wardyn_delegate"] != d.ID.String() {
		t.Errorf("wardyn_delegate = %v, want the root's portal %s", m["wardyn_delegate"], d.ID)
	}
}

// gatewayLineageStore is the gateway fixture's store that also reads run trees.
type gatewayLineageStore struct {
	*gatewayStore
	ancestors []types.AgentRun
}

var _ store.RunTrees = (*gatewayLineageStore)(nil)

func (s *gatewayLineageStore) RunAncestors(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return s.ancestors, nil
}

func (*gatewayLineageStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}
func (*gatewayLineageStore) OrphanChildRuns(context.Context, int) ([]types.AgentRun, error) {
	return nil, nil
}
func (*gatewayLineageStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return 0, false, nil
}
func (*gatewayLineageStore) SetRunTreeRootMax(context.Context, uuid.UUID, int64) error { return nil }
func (*gatewayLineageStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error)  { return 0, nil }
