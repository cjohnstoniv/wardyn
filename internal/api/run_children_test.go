// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// childFakeStore answers the optional store interfaces a child run's start reads, each from a field.
type childFakeStore struct {
	unsupportedRunStore
	intent      json.RawMessage
	intentErr   error
	blocked     bool
	blockedErr  error
	delegate    types.Delegate
	delegateErr error
	asked       []uuid.UUID // the portals GetDelegateByID was asked for
	ancestors   []types.AgentRun
	usage       store.ModelUsageSummary
	usageErr    error
	tokens      int64
	exhausted   bool
	ledgerErr   error
	// keptRootMax is the first run's token budget kept on the ledger, and rootMaxErr what keeping or reading it answers.
	keptRootMax int64
	rootMaxErr  error
}

func (f *childFakeStore) ListLaunchIntents(context.Context, string, int) ([]store.LaunchIntentRecord, error) {
	return nil, nil
}

func (f *childFakeStore) GetLaunchIntent(_ context.Context, id uuid.UUID, _ string) (store.LaunchIntentRecord, error) {
	return store.LaunchIntentRecord{RunID: id, Document: f.intent}, f.intentErr
}

func (f *childFakeStore) DeleteLaunchIntentsCreatedBy(context.Context, string) (int, error) {
	return 0, nil
}

func (f *childFakeStore) IdentityBlocked(context.Context, string, int64) (bool, error) {
	return f.blocked, f.blockedErr
}

func (f *childFakeStore) GetDelegateByID(_ context.Context, id uuid.UUID) (types.Delegate, error) {
	f.asked = append(f.asked, id)
	return f.delegate, f.delegateErr
}

func (f *childFakeStore) RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error) {
	return f.usage, f.usageErr
}

func (f *childFakeStore) RunAncestors(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return f.ancestors, nil
}

func (f *childFakeStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}

func (f *childFakeStore) OrphanChildRuns(context.Context, int) ([]types.AgentRun, error) {
	return nil, nil
}

func (f *childFakeStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return f.tokens, f.exhausted, f.ledgerErr
}

func (f *childFakeStore) SetRunTreeRootMax(_ context.Context, _ uuid.UUID, n int64) error {
	f.keptRootMax = n
	return f.rootMaxErr
}

func (f *childFakeStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error) {
	return f.keptRootMax, f.rootMaxErr
}

var (
	_ store.LaunchIntentStore = (*childFakeStore)(nil)
	_ store.DelegateReader    = (*childFakeStore)(nil)
	_ store.RunTrees          = (*childFakeStore)(nil)
)

// InsertModelUsage and RunOpaqueTunnels complete store.ModelUsageStore; a start reads neither.
func (f *childFakeStore) InsertModelUsage(context.Context, uuid.UUID, egress.ModelUsage, string, time.Time, string) (bool, error) {
	return false, errors.New("not used")
}

func (f *childFakeStore) RunOpaqueTunnels(context.Context, uuid.UUID) (int64, error) { return 0, nil }

func childServer(f *childFakeStore) *Server { return &Server{cfg: Config{Store: f}} }

// childRefusal is the status and reason of a refusal, 0 and "" for none.
func childRefusal(r *runRefusal) (int, string) {
	if r == nil {
		return 0, ""
	}
	return r.status, r.body.Reason
}

func wantChildRefusal(t *testing.T, what string, got *runRefusal, status int, reason string) {
	t.Helper()
	gs, gr := childRefusal(got)
	if gs != status || gr != reason {
		t.Errorf("%s = %d %q, want %d %q", what, gs, gr, status, reason)
	}
}

func childLiveParent() types.AgentRun {
	pool := uuid.New()
	return types.AgentRun{ID: uuid.New(), State: types.RunRunning, CreatedBy: "sub-owner", RunnerPoolID: &pool, SPIFFEID: "spiffe://wardyn/agent-run/p"}
}

func TestChildRunRefusesFieldsOutsideSetList(t *testing.T) {
	for _, key := range []string{"image", "policy_id", "interactive", "agent", "runner_id"} {
		_, refusal := childRunBody([]byte(`{"task":"t","` + key + `":1}`))
		wantChildRefusal(t, key, refusal, http.StatusBadRequest, reasonChildRunFieldRefused)
		if refusal != nil && !strings.Contains(refusal.body.Error, key) {
			t.Errorf("%s: the refusal does not name the field: %s", key, refusal.body.Error)
		}
	}
	body, refusal := childRunBody([]byte(`{"task":"t","title":"x","ends_after_sec":60,"resources":{"cpu_millis":500}}`))
	if refusal != nil || body.Task != "t" || body.Resources == nil || body.Resources.CPUMillis != 500 {
		t.Errorf("a body of set fields = %+v, %v", body, refusal)
	}
	if _, refusal := childRunBody([]byte(`[]`)); refusal == nil {
		t.Error("a body that is no object was accepted")
	}
}

func TestChildRunRefusesWiderResourcesAndEnd(t *testing.T) {
	spec := types.RunPolicySpec{Resources: &types.ResourceLimits{CPUMillis: 1000, MemoryMiB: 2048}}
	for name, tc := range map[string]struct {
		res  client.RunResources
		want bool
	}{
		"within":                    {client.RunResources{CPUMillis: 500, MemoryMiB: 1024}, false},
		"equal":                     {client.RunResources{CPUMillis: 1000}, false},
		"more cpu":                  {client.RunResources{CPUMillis: 2000}, true},
		"more memory":               {client.RunResources{MemoryMiB: 4096}, true},
		"disk the parent never set": {client.RunResources{DiskMiB: 10}, true},
	} {
		got := childRunResourcesRefusal(client.CreateRunRequest{Resources: &tc.res}, spec)
		if (got != nil) != tc.want {
			t.Errorf("%s: refusal = %v, want refused %v", name, got, tc.want)
		}
		if got != nil {
			wantChildRefusal(t, name, got, http.StatusBadRequest, reasonChildRunFieldRefused)
		}
	}

	now := time.Now().UTC()
	parent := types.AgentRun{EndsAt: ptr(now.Add(600 * time.Second))}
	later := 601
	body := client.CreateRunRequest{EndsAfterSec: &later}
	wantChildRefusal(t, "an end past the parent's", childRunEnd(parent, &body, now), http.StatusBadRequest, reasonChildRunFieldRefused)
	within := 300
	body = client.CreateRunRequest{EndsAfterSec: &within}
	if refusal := childRunEnd(parent, &body, now); refusal != nil || *body.EndsAfterSec != 300 {
		t.Errorf("an end within the parent's = %v, %d", refusal, *body.EndsAfterSec)
	}
	body = client.CreateRunRequest{}
	if refusal := childRunEnd(parent, &body, now); refusal != nil || body.EndsAfterSec == nil || *body.EndsAfterSec != 600 {
		t.Errorf("an unset end = %v, want the parent's 600 seconds", refusal)
	}
	wantChildRefusal(t, "a parent past its end", childRunEnd(parent, &client.CreateRunRequest{}, now.Add(time.Hour)), http.StatusConflict, reasonChildRunParentEnded)
	if refusal := childRunEnd(types.AgentRun{}, &client.CreateRunRequest{}, now); refusal != nil {
		t.Errorf("a parent with no end refused: %v", refusal)
	}
}

func TestChildRunParentRefusal(t *testing.T) {
	deep := childLiveParent()
	deep.ChildDepth = 3
	ended := childLiveParent()
	ended.State = types.RunCompleted
	pending := childLiveParent()
	pending.State = types.RunPending
	unpooled := childLiveParent()
	unpooled.RunnerPoolID = nil
	vm := childLiveParent()
	vm.MachineKind = types.MachineMacOSVM
	waiting := childLiveParent()
	waiting.State = types.RunWaiting
	second := childLiveParent()
	second.ChildDepth = 2
	// Still RUNNING after reaching its own end, then given a later end: the state alone does not say it ended.
	lostAt, laterEnd := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	pastEnd := childLiveParent()
	pastEnd.LostAt, pastEnd.LostReason, pastEnd.EndsAt = &lostAt, types.LostEnded, &laterEnd
	for name, tc := range map[string]struct {
		run    types.AgentRun
		status int
		reason string
	}{
		"depth 3":   {deep, http.StatusConflict, reasonChildRunDepthExceeded},
		"ended":     {ended, http.StatusConflict, reasonChildRunParentEnded},
		"pending":   {pending, http.StatusConflict, reasonChildRunParentEnded},
		"past end":  {pastEnd, http.StatusConflict, reasonChildRunParentEnded},
		"unpooled":  {unpooled, http.StatusConflict, reasonChildRunRunnerUnavailable},
		"a VM":      {vm, http.StatusConflict, reasonChildRunRunnerUnavailable},
		"running":   {childLiveParent(), 0, ""},
		"waiting":   {waiting, 0, ""},
		"depth two": {second, 0, ""},
	} {
		wantChildRefusal(t, name, childRunParentRefusal(tc.run), tc.status, tc.reason)
	}
}

func TestChildRunWorkloadCopy(t *testing.T) {
	doc := func(intent string) json.RawMessage {
		return json.RawMessage(`{"api_version":"wardyn/v1","kind":"Run","intent":` + intent + `}`)
	}
	parent := childLiveParent()
	for name, tc := range map[string]struct {
		intent string
		task   string
		status int
		reason string
	}{
		"command":            {`{"workload":{"kind":"command","command":"ls"}}`, "t", http.StatusForbidden, reasonChildRunWidens},
		"adopted":            {`{"workload":{"kind":"adopted","namespace":"ns"}}`, "t", http.StatusForbidden, reasonChildRunWidens},
		"exec task mode":     {`{"agent":"claude-code","task":"ls","task_mode":"exec"}`, "t", http.StatusForbidden, reasonChildRunWidens},
		"agent task no task": {`{"workload":{"kind":"agent_task","agent":"claude-code","task":"old"}}`, " ", http.StatusBadRequest, reasonChildRunFieldRefused},
		"agent task":         {`{"workload":{"kind":"agent_task","agent":"claude-code","task":"old"}}`, "new", 0, ""},
		"a plain harness":    {`{"agent":"claude-code","task":"old"}`, "new", 0, ""},
	} {
		s := childServer(&childFakeStore{intent: doc(tc.intent)})
		_, refusal := s.childRunParentSetup(context.Background(), parent, client.CreateRunRequest{Task: tc.task})
		wantChildRefusal(t, name, refusal, tc.status, tc.reason)
	}
	// The child's task is put on its own copy of the workload; the parent's setup is never changed.
	intent := client.CreateRunRequest{Workload: &client.RunWorkload{Kind: client.WorkloadAgentTask, Agent: "claude-code", Task: "old"}}
	req := childRunRequest(client.CreateRunRequest{Task: "new"}, intent, parent)
	if req.Workload.Task != "new" || intent.Workload.Task != "old" {
		t.Errorf("child task %q, parent's setup task %q, want new and old", req.Workload.Task, intent.Workload.Task)
	}

	none := childServer(&childFakeStore{intentErr: store.ErrNotFound})
	_, refusal := none.childRunParentSetup(context.Background(), parent, client.CreateRunRequest{Task: "t"})
	wantChildRefusal(t, "no setup kept", refusal, http.StatusConflict, reasonChildRunParentSetupUnknown)
	broken := childServer(&childFakeStore{intentErr: errors.New("store down")})
	_, refusal = broken.childRunParentSetup(context.Background(), parent, client.CreateRunRequest{Task: "t"})
	wantChildRefusal(t, "setup unreadable", refusal, http.StatusServiceUnavailable, reasonChildRunParentUnreadable)
}

func TestChildRunRefusedForRevokedOwner(t *testing.T) {
	parent := childLiveParent()
	auth := queueAuthority{Sub: "sub-owner"}
	portal := uuid.New()
	via := childLiveParent()
	via.CreatedVia = &portal
	revoked := time.Now()
	for name, tc := range map[string]struct {
		store  *childFakeStore
		parent types.AgentRun
		status int
		reason string
	}{
		"blocked identity":    {&childFakeStore{blocked: true}, parent, http.StatusConflict, reasonChildRunOwnerUnresolved},
		"identity read fails": {&childFakeStore{blockedErr: errors.New("down")}, parent, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
		"a standing owner":    {&childFakeStore{}, parent, 0, ""},
		"portal revoked":      {&childFakeStore{delegate: types.Delegate{RevokedAt: &revoked}}, via, http.StatusConflict, reasonChildRunOwnerUnresolved},
		"portal gone":         {&childFakeStore{delegateErr: store.ErrNotFound}, via, http.StatusConflict, reasonChildRunOwnerUnresolved},
		"portal read fails":   {&childFakeStore{delegateErr: errors.New("down")}, via, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
		"a standing portal":   {&childFakeStore{}, via, 0, ""},
	} {
		wantChildRefusal(t, name, childServer(tc.store).childRunOwnerStanding(context.Background(), tc.parent, tc.parent, auth), tc.status, tc.reason)
	}
}

// A grandchild's create answers to the portal that launched its tree's first run: the parent, a child run, has no
// portal of its own, so the root's revoke refuses the grandchild and the root's portal is the one read. A parent that
// is a child with no ancestors on record refuses as unreadable rather than as a first run with no portal.
func TestChildRunGrandchildJudgedByRootPortal(t *testing.T) {
	portal := uuid.New()
	root := childLiveParent()
	root.CreatedVia = &portal
	parent := childLiveParent()
	parent.ParentRunID, parent.RootRunID, parent.ChildDepth = &root.ID, &root.ID, 1
	auth := queueAuthority{Sub: "sub-owner"}
	revoked := time.Now()
	f := &childFakeStore{ancestors: []types.AgentRun{root}, delegate: types.Delegate{ID: portal, RevokedAt: &revoked}}
	srv := childServer(f)
	_, ancestors, refusal := srv.childRunTree(context.Background(), parent)
	wantChildRefusal(t, "the parent's tree", refusal, 0, "")
	got := srv.childRunOwnerStanding(context.Background(), parent, treeRoot(parent, ancestors), auth)
	wantChildRefusal(t, "a grandchild under a revoked root portal", got, http.StatusConflict, reasonChildRunOwnerUnresolved)
	if !slices.Equal(f.asked, []uuid.UUID{portal}) {
		t.Errorf("portals read = %v, want the root's %s", f.asked, portal)
	}
	f.delegate = types.Delegate{ID: portal}
	got = srv.childRunOwnerStanding(context.Background(), parent, treeRoot(parent, ancestors), auth)
	wantChildRefusal(t, "a grandchild under a standing root portal", got, 0, "")

	f.ancestors = nil
	_, _, refusal = srv.childRunTree(context.Background(), parent)
	wantChildRefusal(t, "a child parent with no ancestors", refusal, http.StatusServiceUnavailable, reasonChildRunParentUnreadable)
}

func TestChildRunDepth(t *testing.T) {
	p := childLiveParent()
	p.ChildDepth = 3
	wantChildRefusal(t, "a depth-3 parent", childRunParentRefusal(p), http.StatusConflict, reasonChildRunDepthExceeded)
	p.ChildDepth = 2
	c := &childRunCreate{parent: p}
	var child types.AgentRun
	c.stamp(&child)
	if child.ChildDepth != 3 {
		t.Errorf("a depth-2 parent's child is at depth %d, want 3", child.ChildDepth)
	}
}

func TestChildRunModelLimitsNeverWiderThanParent(t *testing.T) {
	owner := types.GovernanceLimits{AllowedModels: []string{"a", "b"}}
	pc := childRunParentConfig{
		AllowedModels: ptr([]string{"a"}),
		ModelBudget:   &proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 10},
	}
	got, ok := childRunModelLimits(owner, pc)
	if !ok || got.MaxRunModelTokens != 1000 || got.MaxRunModelRequestsPerMinute != 10 || !slices.Equal(got.AllowedModels, []string{"a"}) {
		t.Errorf("limits = %+v, %v, want 1000 tokens, 10 a minute and [a]", got, ok)
	}
	// The owner's own tighter budget stands.
	got, _ = childRunModelLimits(types.GovernanceLimits{MaxRunModelTokens: 500, MaxRunModelRequestsPerMinute: 60}, pc)
	if got.MaxRunModelTokens != 500 || got.MaxRunModelRequestsPerMinute != 10 {
		t.Errorf("limits = %+v, want the smaller of each", got)
	}
	// An owner list the parent's shares nothing with, and a parent that allows no model at all.
	if _, ok := childRunModelLimits(types.GovernanceLimits{AllowedModels: []string{"c"}}, pc); ok {
		t.Error("lists with no model in common were met")
	}
	if _, ok := childRunModelLimits(types.GovernanceLimits{}, childRunParentConfig{AllowedModels: ptr([]string{})}); ok {
		t.Error("a parent whose allowed_models is empty was met: every model would be refused")
	}
	// An unrestricted owner list takes the parent's.
	got, ok = childRunModelLimits(types.GovernanceLimits{}, pc)
	if !ok || !slices.Equal(got.AllowedModels, []string{"a"}) {
		t.Errorf("an unrestricted owner gave %+v, %v", got.AllowedModels, ok)
	}
	// A parent with neither leaves the owner's as they are.
	got, ok = childRunModelLimits(owner, childRunParentConfig{})
	if !ok || !slices.Equal(got.AllowedModels, owner.AllowedModels) {
		t.Errorf("limits = %+v, %v, want the owner's", got, ok)
	}
	for _, tc := range [][3]int{{0, 0, 0}, {0, 5, 5}, {5, 0, 5}, {3, 5, 3}, {5, 3, 3}} {
		if got := tighterPositive(tc[0], tc[1]); got != tc[2] {
			t.Errorf("tighterPositive(%d, %d) = %d, want %d", tc[0], tc[1], got, tc[2])
		}
	}
}

func childOwnerCeiling(spec types.RunPolicySpec) governanceCeiling {
	return governanceCeiling{Spec: spec, Limits: types.GovernanceLimits{AllowChildRuns: true}, Unit: &ResolvedUnit{ID: uuid.New(), Name: "walled"}}
}

func TestChildRunCeilingIsTheMeet(t *testing.T) {
	grant := types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"a.example","secret_name":"k"}`)}
	oc := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example", "b.example"}, EligibleGrants: []types.GrantSpec{grant}})
	spec := types.RunPolicySpec{AllowedDomains: []string{"b.example"}, DeniedDomains: []string{"a.example"}, DataOut: types.TransferBlocked}
	met, refusal := childRunMeet(oc, spec, oc.Limits)
	if refusal != nil {
		t.Fatalf("a parent inside the owner's ceiling was refused: %d %s", refusal.status, refusal.body.Error)
	}
	if !slices.Contains(met.Spec.DeniedDomains, "a.example") {
		t.Errorf("the parent's deny is not in the child's ceiling: %v", met.Spec.DeniedDomains)
	}
	if met.Spec.DataOut != types.TransferBlocked {
		t.Errorf("data_out = %q, want blocked", met.Spec.DataOut)
	}
	if len(met.Spec.EligibleGrants) != 0 {
		t.Errorf("a grant only the owner holds is in the child's ceiling: %v", met.Spec.EligibleGrants)
	}
	if slices.Contains(met.Spec.AllowedDomains, "a.example") {
		t.Errorf("the child's allowed hosts %v hold the parent's denied one", met.Spec.AllowedDomains)
	}
}

func TestChildRunMeetWarningRefused(t *testing.T) {
	// The owner's ceiling lost b.example after the parent started.
	oc := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example"}})
	_, refusal := childRunMeet(oc, types.RunPolicySpec{AllowedDomains: []string{"a.example", "b.example"}}, oc.Limits)
	wantChildRefusal(t, "an owner ceiling narrowed since", refusal, http.StatusForbidden, reasonChildRunWidens)
	if refusal != nil && !strings.Contains(refusal.body.Error, "allowed_domains") {
		t.Errorf("the refusal does not name allowed_domains: %s", refusal.body.Error)
	}
}

// A parent with no desktop block, or an empty one, holds the desktop defaults: under an owner with the defaults or
// a looser desktop the child's ceiling is the defaults, and under an owner who has since blocked paste-in the parent
// is wider, so the child is refused naming desktop.
func TestChildRunDesktopMeet(t *testing.T) {
	defaults := (*types.DesktopControls)(nil).Effective()
	open := &types.DesktopControls{PasteIn: types.TransferAllowed, CopyOut: types.TransferAllowed, Upload: types.TransferAllowed, Download: types.TransferAllowed}
	noPaste := &types.DesktopControls{PasteIn: types.TransferBlocked}
	for pname, parent := range map[string]*types.DesktopControls{"nil parent": nil, "empty parent": {}} {
		for oname, tc := range map[string]struct {
			owner   *types.DesktopControls
			refused bool
		}{
			"owner defaults":        {nil, false},
			"owner looser":          {open, false},
			"owner blocks paste-in": {noPaste, true},
		} {
			name := pname + ", " + oname
			oc := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example"}, Desktop: tc.owner})
			met, refusal := childRunMeet(oc, types.RunPolicySpec{AllowedDomains: []string{"a.example"}, Desktop: parent}, oc.Limits)
			if tc.refused {
				wantChildRefusal(t, name, refusal, http.StatusForbidden, reasonChildRunWidens)
				if refusal != nil && !strings.Contains(refusal.body.Error, "desktop") {
					t.Errorf("%s: the refusal does not name desktop: %s", name, refusal.body.Error)
				}
				continue
			}
			if refusal != nil {
				t.Fatalf("%s: refused: %d %s", name, refusal.status, refusal.body.Error)
			}
			if got := met.Spec.Desktop.Effective(); got != defaults {
				t.Errorf("%s: the child's desktop = %+v, want the defaults %+v", name, got, defaults)
			}
		}
	}
}

func TestChildRunAllowlistParentUnderOpenOwner(t *testing.T) {
	oc := childOwnerCeiling(types.RunPolicySpec{AllowAllEgress: true})
	met, refusal := childRunMeet(oc, types.RunPolicySpec{AllowedDomains: []string{"a.example"}}, oc.Limits)
	if refusal != nil {
		t.Fatalf("an allowlist parent under an owner that allows all egress was refused: %d %s", refusal.status, refusal.body.Error)
	}
	if met.Spec.AllowAllEgress || !slices.Contains(met.Spec.AllowedDomains, "a.example") {
		t.Errorf("the child's egress = all %v, allowed %v, want the parent's allowlist", met.Spec.AllowAllEgress, met.Spec.AllowedDomains)
	}
	_, refusal = childRunMeet(oc, types.RunPolicySpec{AllowedDomains: []string{"10.0.0.5"}}, oc.Limits)
	wantChildRefusal(t, "an IP literal", refusal, http.StatusForbidden, reasonChildRunWidens)
	if refusal != nil && !strings.Contains(refusal.body.Error, "allowed_domains") {
		t.Errorf("the refusal does not name allowed_domains: %s", refusal.body.Error)
	}
}

func TestChildRunDoorOffByDefault(t *testing.T) {
	off := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example"}})
	off.Limits.AllowChildRuns = false
	_, refusal := childRunMeet(off, types.RunPolicySpec{AllowedDomains: []string{"a.example"}}, off.Limits)
	wantChildRefusal(t, "a profile without allow_child_runs", refusal, http.StatusForbidden, reasonChildRunsOff)
	noUnit := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example"}})
	noUnit.Unit = nil
	_, refusal = childRunMeet(noUnit, types.RunPolicySpec{AllowedDomains: []string{"a.example"}}, noUnit.Limits)
	wantChildRefusal(t, "no profile", refusal, http.StatusForbidden, reasonChildRunsOff)
	operator := childOwnerCeiling(types.RunPolicySpec{})
	operator.Operator = true
	_, refusal = childRunMeet(operator, types.RunPolicySpec{}, operator.Limits)
	wantChildRefusal(t, "an operator", refusal, http.StatusForbidden, reasonChildRunsOff)
}

func TestChildRunUnderRootBudget(t *testing.T) {
	parent := childLiveParent()
	cc := &childRunCreate{parent: parent}
	pc := childRunParentConfig{ModelBudget: &proxy.ModelBudgetConfig{MaxTokens: 1000}}
	anthropic := func(tokens int64) store.ModelUsageSummary {
		return store.ModelUsageSummary{Groups: []store.ModelUsageGroup{{Vendor: "anthropic", Input: tokens}}}
	}
	for name, tc := range map[string]struct {
		fake   *childFakeStore
		pc     childRunParentConfig
		status int
		reason string
	}{
		"no token budget":              {&childFakeStore{}, childRunParentConfig{}, 0, ""},
		"a rate alone":                 {&childFakeStore{}, childRunParentConfig{ModelBudget: &proxy.ModelBudgetConfig{RequestsPerMinute: 5}}, 0, ""},
		"an exhausted ledger":          {&childFakeStore{tokens: 1000, exhausted: true}, pc, http.StatusForbidden, reasonChildRunBudgetExhausted},
		"a ledger past the budget":     {&childFakeStore{tokens: 1200}, pc, http.StatusForbidden, reasonChildRunBudgetExhausted},
		"a remainder":                  {&childFakeStore{tokens: 400}, pc, http.StatusConflict, reasonChildRunBudgetUnsupported},
		"spent before the ledger":      {&childFakeStore{usage: anthropic(1000)}, pc, http.StatusForbidden, reasonChildRunBudgetExhausted},
		"an uncounted root answer":     {&childFakeStore{usage: store.ModelUsageSummary{Groups: []store.ModelUsageGroup{{Vendor: "anthropic", UncountedCalls: 1}}}}, pc, http.StatusForbidden, reasonChildRunBudgetExhausted},
		"a ledger that cannot be read": {&childFakeStore{ledgerErr: errors.New("down")}, pc, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
		"usage that cannot be read":    {&childFakeStore{usageErr: errors.New("down")}, pc, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
	} {
		s := childServer(tc.fake)
		wantChildRefusal(t, name, s.childRunTreeBudget(context.Background(), tc.fake, cc, tc.pc), tc.status, tc.reason)
	}
	off := &Server{cfg: Config{Store: &childFakeStore{}, ModelUsageOff: true}}
	wantChildRefusal(t, "usage counting off", off.childRunTreeBudget(context.Background(), &childFakeStore{}, cc, pc), http.StatusConflict, reasonChildRunBudgetUnsupported)
}

// noRootConfigStore is a store that keeps no proxy config for any run and reads each run from its run field.
type noRootConfigStore struct {
	*childFakeStore
	run types.AgentRun
}

var _ store.RunProxyConfigs = (*noRootConfigStore)(nil)

func (s *noRootConfigStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return s.run, nil
}
func (s *noRootConfigStore) PutRunProxyConfig(context.Context, uuid.UUID, []byte) error { return nil }
func (s *noRootConfigStore) GetRunProxyConfig(context.Context, uuid.UUID) ([]byte, error) {
	return nil, store.ErrNotFound
}
func (s *noRootConfigStore) DeleteRunProxyConfig(context.Context, uuid.UUID) error { return nil }
func (s *noRootConfigStore) PurgeTerminalRunProxyConfigs(context.Context) (int64, error) {
	return 0, nil
}

// A first run's proxy config goes when it ends. A child under a first run that has ended is refused as under an
// ended run, which a retry cannot change; a live first run with no config keeps the "try again" answer.
func TestChildRunUnderRootWithNoConfig(t *testing.T) {
	parent := childLiveParent()
	root := childLiveParent()
	cc := &childRunCreate{parent: parent, ancestors: []types.AgentRun{root}}
	for name, tc := range map[string]struct {
		state  types.RunState
		status int
		reason string
	}{
		"an ended first run":       {types.RunKilled, http.StatusConflict, reasonChildRunParentEnded},
		"a live first run":         {types.RunRunning, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
		"a first run past its end": {types.RunRunning, http.StatusConflict, reasonChildRunParentEnded},
	} {
		ended := root
		ended.State = tc.state
		if name == "a first run past its end" {
			at := time.Now().Add(-time.Hour)
			ended.LostAt, ended.LostReason = &at, types.LostEnded
		}
		st := &noRootConfigStore{childFakeStore: &childFakeStore{}, run: ended}
		s := &Server{cfg: Config{Store: st, RunConfigKey: make([]byte, kek.DEKSize)}}
		wantChildRefusal(t, name, s.childRunTreeBudget(context.Background(), st, cc, childRunParentConfig{}), tc.status, tc.reason)
	}
}

func TestChildRunPlacementMustMatchParent(t *testing.T) {
	parent := childLiveParent()
	runner := uuid.New()
	parent.RunnerID = &runner
	parent.Placement = types.Placement("remote")
	parent.RunnerPoolExecutor = "exec-1"
	c := &childRunCreate{parent: parent}
	same := func() types.AgentRun {
		var p types.AgentRun
		c.preferRunner(&p)
		pool := *parent.RunnerPoolID
		p.RunnerPoolID, p.Placement = &pool, parent.Placement
		return p
	}
	otherPool, otherRunner := uuid.New(), uuid.New()
	for name, tc := range map[string]struct {
		run    func() types.AgentRun
		queued bool
		want   bool
	}{
		"the parent's own":  {same, false, false},
		"queued":            {same, true, true},
		"another pool":      {func() types.AgentRun { p := same(); p.RunnerPoolID = &otherPool; return p }, false, true},
		"no pool":           {func() types.AgentRun { p := same(); p.RunnerPoolID = nil; return p }, false, true},
		"another runner":    {func() types.AgentRun { p := same(); p.RunnerID = &otherRunner; return p }, false, true},
		"no runner":         {func() types.AgentRun { p := same(); p.RunnerID = nil; return p }, false, true},
		"another placement": {func() types.AgentRun { p := same(); p.Placement = "local"; return p }, false, true},
		"another executor":  {func() types.AgentRun { p := same(); p.RunnerPoolExecutor = "exec-2"; return p }, false, true},
	} {
		w := httptest.NewRecorder()
		if got := c.placementRefused(w, tc.run(), tc.queued); got != tc.want {
			t.Errorf("%s: refused = %v, want %v", name, got, tc.want)
		}
		if tc.want && (w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonChildRunRunnerUnavailable)) {
			t.Errorf("%s: answered %d %s", name, w.Code, w.Body.String())
		}
	}
	var nilCreate *childRunCreate
	if nilCreate.placementRefused(httptest.NewRecorder(), types.AgentRun{}, true) {
		t.Error("an ordinary create was refused")
	}
}

func TestChildRunCreateAudit(t *testing.T) {
	root, mid, parent := childLiveParent(), childLiveParent(), childLiveParent()
	mid.RootRunID, mid.ParentRunID, mid.ChildDepth = &root.ID, &root.ID, 1
	parent.RootRunID, parent.ParentRunID, parent.ChildDepth = &root.ID, &mid.ID, 2
	c := &childRunCreate{parent: parent, ancestors: []types.AgentRun{mid, root}, agentAsked: true}
	var child types.AgentRun
	c.stamp(&child)
	if child.ParentRunID == nil || *child.ParentRunID != parent.ID || child.RootRunID == nil || *child.RootRunID != root.ID || child.ChildDepth != 3 {
		t.Errorf("lineage = %v %v %d, want the parent, the first run and depth 3", child.ParentRunID, child.RootRunID, child.ChildDepth)
	}
	data := map[string]any{}
	c.auditInto(data)
	if data["parent_run_id"] != parent.ID.String() || data["root_run_id"] != root.ID.String() || data["child_depth"] != 3 {
		t.Errorf("run.create data = %v", data)
	}
	if at, actor := c.auditActor(types.ActorHuman, "sub-owner"); at != types.ActorAgent || actor != parent.SPIFFEID {
		t.Errorf("the agent's request audits as %s %q, want the parent's agent", at, actor)
	}
	c.agentAsked = false
	if at, actor := c.auditActor(types.ActorHuman, "sub-owner"); at != types.ActorHuman || actor != "sub-owner" {
		t.Errorf("the owner's request audits as %s %q, want the owner", at, actor)
	}
	var nilCreate *childRunCreate
	nilCreate.stamp(&child)
	nilCreate.auditInto(data)
	if at, actor := nilCreate.auditActor(types.ActorHuman, "x"); at != types.ActorHuman || actor != "x" {
		t.Error("an ordinary create's audit actor changed")
	}
	if got := (&childRunCreate{parent: parent}).root().ID; got != parent.ID {
		t.Errorf("the root of a parent with no ancestors is %s, want the parent", got)
	}
}

// childOverlayCreate posts a create as the fixture's member, carrying a child run's context whose ceiling is the member's
// own, with the door on, and whose parent's policy is that ceiling. mutate, when set, changes the context before the post.
func childOverlayCreate(t *testing.T, srv *Server, overlay string, mutate ...func(*childRunCreate)) *httptest.ResponseRecorder {
	t.Helper()
	return childCreateBody(t, srv, ovOverlayBody(overlay), mutate...)
}

// childCreateBody is childOverlayCreate for a whole request body.
func childCreateBody(t *testing.T, srv *Server, body string, mutate ...func(*childRunCreate)) *httptest.ResponseRecorder {
	t.Helper()
	oc, err := srv.effectiveCeiling(bindAuthority(context.Background(), queueAuthority{Sub: govMemberSub, Email: govMemberSub + "@corp.example",
		Role: "user", UserType: "standard", Groups: []string{"eng"}}, contextChoice{}))
	if err != nil {
		t.Fatalf("resolve the member's ceiling: %v", err)
	}
	oc.Limits.AllowChildRuns = true
	cc := &childRunCreate{parent: childLiveParent(), ceiling: oc, parentSpec: oc.Spec, choiceKey: contextChoice{}.key()}
	for _, m := range mutate {
		m(cc)
	}
	return doSSOCtx(t, srv, withChildRunCreate(context.Background(), cc), http.MethodPost, "/api/v1/runs", ovCookie(t), body)
}

func childReason(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body) //nolint:errcheck // a body with no reason reads as ""
	return body.Reason
}

// A pool with a run limit queues every run, even with room free, so a parent in one never starts a child.
func TestChildRunRefusedInCappedPoolWithFreeRoom(t *testing.T) {
	plan := runPlacement{pooled: true, row: types.RunnerPool{Limits: &types.RunnerPoolLimits{MaxConcurrentRuns: intp(5)}}}
	parent := childLiveParent()
	child := types.AgentRun{RunnerPoolID: parent.RunnerPoolID}
	w := httptest.NewRecorder()
	if c := (&childRunCreate{parent: parent}); !c.placementRefused(w, child, plan.queues()) {
		t.Fatal("a child in a capped pool was let through")
	}
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonChildRunRunnerUnavailable) {
		t.Errorf("answered %d %s, want 409 %s", w.Code, w.Body.String(), reasonChildRunRunnerUnavailable)
	}
}

// A child's own policy_overlay is held to its ceiling: a host the ceiling does not allow is refused, never dropped.
func TestChildRunOverlayWideningRefused(t *testing.T) {
	srv, _ := ovMemberFixture(t)
	w := childOverlayCreate(t, srv, `{"allowed_domains":["api.anthropic.com","`+ovHostOutside+`"]}`)
	if w.Code != http.StatusForbidden || childReason(t, w) != reasonChildRunWidens {
		t.Errorf("an overlay adding a host outside the ceiling = %d %s, want 403 %s", w.Code, w.Body.String(), reasonChildRunWidens)
	}
	// An overlay inside the ceiling is not refused for widening; this create ends at the placement check, as the
	// fixture's run is not on the parent's pool.
	w = childOverlayCreate(t, srv, `{"allowed_domains":["api.anthropic.com"]}`)
	if w.Code != http.StatusConflict || childReason(t, w) != reasonChildRunRunnerUnavailable {
		t.Errorf("an overlay inside the ceiling = %d %s, want 409 %s", w.Code, w.Body.String(), reasonChildRunRunnerUnavailable)
	}
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.create" {
			t.Errorf("a refused child run wrote a run.create row: %+v", ev)
		}
	}
}

// Before the mint a child's repositories and mounts are held to its parent's: a source the parent never had is refused, whoever
// added it. Every other field is compared on the dispatched policy, so a host the fold adds is accepted here.
func TestChildRunWidenRefusal(t *testing.T) {
	ro, rw := true, false
	repoA, repoB := types.WorkspaceRepo{Repo: "acme/a"}, types.WorkspaceRepo{Repo: "acme/b"}
	parent := types.RunPolicySpec{AllowedDomains: []string{"a.example"}, DeniedDomains: []string{"github.com"}, WorkspaceRepos: []types.WorkspaceRepo{repoA},
		WorkspaceMounts: []types.WorkspaceMount{{Source: "/srv/ops", Target: "/ops", ReadOnly: &ro}}}
	c := &childRunCreate{parentSpec: parent}
	for name, tc := range map[string]struct {
		child func(types.RunPolicySpec) types.RunPolicySpec
		field string // "" for accepted
	}{
		"an unchanged workspace": {func(s types.RunPolicySpec) types.RunPolicySpec { return s }, ""},
		"narrower": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.WorkspaceRepos, s.WorkspaceMounts = nil, nil
			return s
		}, ""},
		"a workspace that gained a repo after the parent started": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.WorkspaceRepos = []types.WorkspaceRepo{repoA, repoB}
			return s
		}, "workspace_repos"},
		"a repo the parent never had": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.WorkspaceRepos = []types.WorkspaceRepo{repoB}
			return s
		}, "workspace_repos"},
		"a mount the parent never had": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.WorkspaceMounts = append(slices.Clone(s.WorkspaceMounts), types.WorkspaceMount{Source: "/srv/other", Target: "/other"})
			return s
		}, "workspace_mounts"},
		"a mount made writable after the parent started": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.WorkspaceMounts = []types.WorkspaceMount{{Source: "/srv/ops", Target: "/ops", ReadOnly: &rw}}
			return s
		}, "workspace_mounts"},
		"a host the parent never had": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.AllowedDomains = []string{"a.example", "b.example"}
			return s
		}, ""},
		"a host the parent's dispatch confined, re-added by the fold": {func(s types.RunPolicySpec) types.RunPolicySpec {
			s.AllowedDomains = []string{"a.example", "github.com"}
			return s
		}, ""},
	} {
		refusal := c.widenRefusal(tc.child(parent))
		if tc.field == "" {
			if refusal != nil {
				t.Errorf("%s: refused %d %s", name, refusal.status, refusal.body.Error)
			}
			continue
		}
		wantChildRefusal(t, name, refusal, http.StatusForbidden, reasonChildRunWidens)
		if refusal != nil && !strings.Contains(refusal.body.Error, tc.field) {
			t.Errorf("%s: the refusal does not name %s: %s", name, tc.field, refusal.body.Error)
		}
	}
	var none *childRunCreate
	if none.widenRefusal(types.RunPolicySpec{AllowAllEgress: true}) != nil {
		t.Error("an ordinary create was refused")
	}
}

// An overlay naming a repository the parent never had is refused, though its workspace is one the owner may launch.
func TestChildRunOverlayWorkspaceRepoRefused(t *testing.T) {
	srv, st := ovMemberFixture(t)
	st.workspaces = []types.Workspace{{ID: uuid.New(), Name: "other", Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeRepo, Source: govWorkspaceRepo}}}}
	overlay := `{"workspace_repos":[{"repo":"` + govWorkspaceRepo + `"}]}`
	w := childOverlayCreate(t, srv, overlay)
	if w.Code != http.StatusForbidden || childReason(t, w) != reasonChildRunWidens {
		t.Errorf("an overlay adding a repository the parent lacks = %d %s, want 403 %s", w.Code, w.Body.String(), reasonChildRunWidens)
	}
	if !strings.Contains(w.Body.String(), "wider than its parent's at workspace_repos") {
		t.Errorf("an overlay adding a repository the parent lacks = %s, want the refusal to name workspace_repos", w.Body.String())
	}
	// The same repository in the parent's own policy is not a widening: the create goes on to the placement check,
	// as the fixture's run is not on the parent's pool.
	w = childOverlayCreate(t, srv, overlay, func(c *childRunCreate) {
		c.parentSpec.WorkspaceRepos = []types.WorkspaceRepo{{Repo: govWorkspaceRepo}}
	})
	if w.Code != http.StatusConflict || childReason(t, w) != reasonChildRunRunnerUnavailable {
		t.Errorf("a repository the parent has = %d %s, want 409 %s", w.Code, w.Body.String(), reasonChildRunRunnerUnavailable)
	}
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.create" {
			t.Errorf("a refused child run wrote a run.create row: %+v", ev)
		}
	}
}

// An overlay naming a mount is refused: a member's own overlay never adds one.
func TestChildRunOverlayWorkspaceMountRefused(t *testing.T) {
	srv, _ := ovOverlayFixture(t)
	w := childOverlayCreate(t, srv, `{"workspace_mounts":[{"source":"/srv/ops","target":"`+ovMount+`"}]}`)
	if w.Code != http.StatusForbidden || childReason(t, w) != reasonChildRunWidens {
		t.Errorf("an overlay naming a mount = %d %s, want 403 %s", w.Code, w.Body.String(), reasonChildRunWidens)
	}
}

// A workspace folder the parent's policy lacks is refused when the child's create seeds it again from the copied setup.
func TestChildRunReseededFolderSourceRefused(t *testing.T) {
	srv, st := ovOverlayFixture(t)
	body := `{"agent":"claude-code","task":"t","workspace_id":"` + st.workspaces[0].ID.String() + `"}`
	// A parent without the folder leaves none in the child's ceiling either (the meet keeps only mounts both hold), so
	// the folder reaches the child's policy only through the seed.
	w := childCreateBody(t, srv, body, func(c *childRunCreate) { c.parentSpec.WorkspaceMounts, c.ceiling.Spec.WorkspaceMounts = nil, nil })
	if w.Code != http.StatusForbidden || childReason(t, w) != reasonChildRunWidens || !strings.Contains(w.Body.String(), "workspace_mounts") {
		t.Errorf("a re-seeded folder the parent lacks = %d %s, want 403 %s naming workspace_mounts", w.Code, w.Body.String(), reasonChildRunWidens)
	}
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.create" {
			t.Errorf("a refused child run wrote a run.create row: %+v", ev)
		}
	}
}

// The create's own context choice must be the one the ceiling was resolved for: a pin the start did not see is refused,
// not answered with the old unit's ceiling.
func TestChildRunCeilingAnswersOnlyForItsContextChoice(t *testing.T) {
	srv, st := ovMemberFixture(t)
	ws, unit := uuid.New(), uuid.New()
	st.workspaces = []types.Workspace{{ID: ws, Name: "pinned"}}
	req := client.CreateRunRequest{Agent: "claude-code", WorkspaceID: &ws}
	unpinned, err := srv.contextChoiceForRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	st.workspaces = []types.Workspace{{ID: ws, Name: "pinned", OwningUnitID: &unit, OwningUnitStrict: true}}
	pinned, err := srv.contextChoiceForRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if unpinned.key() == pinned.key() {
		t.Fatalf("a strict pin left the choice's key at %q", pinned.key())
	}
	met := governanceCeiling{Spec: types.RunPolicySpec{AllowedDomains: []string{"a.example"}}}
	cc := &childRunCreate{ceiling: met, choiceKey: unpinned.key()}
	got, err := srv.resolveEffectiveCeiling(withChildRunCreate(withContextChoice(context.Background(), unpinned), cc))
	if err != nil || !slices.Equal(got.Spec.AllowedDomains, met.Spec.AllowedDomains) {
		t.Errorf("the choice the ceiling was met for = %v, %v, want the met ceiling", got.Spec.AllowedDomains, err)
	}
	_, err = srv.resolveEffectiveCeiling(withChildRunCreate(withContextChoice(context.Background(), pinned), cc))
	if !errors.Is(err, errChildRunCeilingConflict) {
		t.Fatalf("a choice with a pin the start did not see = %v, want errChildRunCeilingConflict", err)
	}
	wantChildRefusal(t, "a pin added after the parent started", ceilingRunRefusal(err), http.StatusForbidden, reasonChildRunCeilingConflict)
}

// childSideStore is the parent's own stored state a child's start reads: its policy envelope, its sealed proxy config and its
// row, over childFakeStore's optional interfaces.
type childSideStore struct {
	*childFakeStore
	events []types.AuditEvent
	sealed []byte
	run    types.AgentRun
}

func (s *childSideStore) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return s.events, nil
}

func (s *childSideStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return s.run, nil
}

func (s *childSideStore) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

func (s *childSideStore) PutRunProxyConfig(context.Context, uuid.UUID, []byte) error { return nil }

func (s *childSideStore) GetRunProxyConfig(context.Context, uuid.UUID) ([]byte, error) {
	return s.sealed, nil
}

func (s *childSideStore) DeleteRunProxyConfig(context.Context, uuid.UUID) error { return nil }

func (s *childSideStore) PurgeTerminalRunProxyConfigs(context.Context) (int64, error) { return 0, nil }

var (
	_ store.RunProxyConfigs = (*childSideStore)(nil)
	_ store.RunDataOuts     = (*childSideStore)(nil)
)

// The parent's side is its policy envelope with its live denies and its raised data_out rule, and the owner's limits held
// to the parent's own model limits and run limits.
func TestChildRunParentSideReadsTheParentsOwnState(t *testing.T) {
	parent := childLiveParent()
	parent.RunLimits = types.RunLimits{MaxEndAheadSec: 600}
	block := types.TransferBlocked
	parent.DataOut = &block
	key := make([]byte, kek.DEKSize)
	cfg := `{"live_denies":["z.example"],"allowed_models":["a"],"model_budget":{"max_tokens":1000,"requests_per_minute":10}}`
	sealed, err := kek.Seal(key, []byte(cfg), runProxyConfigAAD(parent.ID))
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{AllowedDomains: []string{"a.example"}, DeniedDomains: []string{"y.example"}}})
	if err != nil {
		t.Fatal(err)
	}
	st := &childSideStore{childFakeStore: &childFakeStore{}, sealed: sealed, run: parent,
		events: []types.AuditEvent{{ID: uuid.New(), Time: time.Now(), RunID: &parent.ID, Action: "run.policy.resolve", Outcome: "success", Data: envelope}}}
	srv := &Server{cfg: Config{Store: st, RunConfigKey: key}}
	spec, limits, pc, refusal := srv.childRunParentSide(context.Background(), parent, asChildCeiling(types.GovernanceLimits{AllowedModels: []string{"a", "b"}}))
	if refusal != nil {
		t.Fatalf("the parent's side was refused: %d %s", refusal.status, refusal.body.Error)
	}
	if !slices.Equal(spec.DeniedDomains, []string{"y.example", "z.example"}) {
		t.Errorf("denied hosts = %v, want the envelope's and the live deny", spec.DeniedDomains)
	}
	if spec.DataOut != types.TransferBlocked {
		t.Errorf("data_out = %q, want the parent's raised rule", spec.DataOut)
	}
	if limits.MaxRunModelTokens != 1000 || limits.MaxRunModelRequestsPerMinute != 10 || !slices.Equal(limits.AllowedModels, []string{"a"}) {
		t.Errorf("limits = %+v, want 1000 tokens, 10 a minute and [a]", limits)
	}
	if limits.MaxEndAheadSec != 600 {
		t.Errorf("run limits = %+v, want the parent's", limits.RunLimits)
	}
	if pc.ModelBudget == nil || pc.ModelBudget.MaxTokens != 1000 {
		t.Errorf("proxy config = %+v", pc)
	}
}

// A parent's allow_child_runs is its own grant, the one its run.policy.resolve row recorded when it started, and the
// owner's current one is the other side of the meet: a change to the owner's profile after the parent started opens
// nothing either way, and an envelope recorded before the grant was carries none.
func TestChildRunGrantIsTheParentsAndTheOwners(t *testing.T) {
	key := make([]byte, kek.DEKSize)
	for name, tc := range map[string]struct {
		envelope string // the parent's run.policy.resolve row
		ownerNow bool
		status   int
		reason   string
	}{
		"granted when it started and now":              {`{"allowed_domains":["a.example"],"allow_child_runs":true}`, true, 0, ""},
		"granted when it started, turned off since":    {`{"allowed_domains":["a.example"],"allow_child_runs":true}`, false, http.StatusForbidden, reasonChildRunsOff},
		"not granted when it started, turned on since": {`{"allowed_domains":["a.example"],"allow_child_runs":false}`, true, http.StatusForbidden, reasonChildRunsOff},
		"recorded before the grant was, turned on now": {`{"allowed_domains":["a.example"]}`, true, http.StatusForbidden, reasonChildRunsOff},
	} {
		parent := childLiveParent()
		sealed, err := kek.Seal(key, []byte(`{}`), runProxyConfigAAD(parent.ID))
		if err != nil {
			t.Fatal(err)
		}
		st := &childSideStore{childFakeStore: &childFakeStore{}, sealed: sealed, run: parent,
			events: []types.AuditEvent{{ID: uuid.New(), Time: time.Now(), RunID: &parent.ID, Action: "run.policy.resolve", Outcome: "success", Data: []byte(tc.envelope)}}}
		srv := &Server{cfg: Config{Store: st, RunConfigKey: key}}
		oc := childOwnerCeiling(types.RunPolicySpec{AllowedDomains: []string{"a.example"}})
		oc.Limits.AllowChildRuns = tc.ownerNow
		spec, limits, _, refusal := srv.childRunParentSide(context.Background(), parent, oc)
		if refusal != nil {
			t.Fatalf("%s: the parent's side was refused: %d %s", name, refusal.status, refusal.body.Error)
		}
		_, refusal = childRunMeet(oc, spec, limits)
		wantChildRefusal(t, name, refusal, tc.status, tc.reason)
	}
}

// asChildCeiling is limits as the owner's ceiling, for a test of the parent's side.
func asChildCeiling(l types.GovernanceLimits) governanceCeiling { return governanceCeiling{Limits: l} }

// childRevoked is a session store whose every session issued before cut is revoked.
type childRevoked struct {
	oidc.SessionRevocations
	cut time.Time
}

func (r childRevoked) IsSessionRevoked(_ context.Context, _, _ string, issuedAt time.Time) (bool, error) {
	return issuedAt.Before(r.cut), nil
}

// The owner's standing is judged from the parent's creation, so a revoke made after the parent started refuses the child.
func TestChildRunRefusedForSessionRevokedSinceTheParentStarted(t *testing.T) {
	parent := childLiveParent()
	parent.CreatedAt = time.Now().Add(-time.Hour)
	auth := queueAuthority{Sub: "sub-owner", Email: "owner@corp.example"}
	srv := &Server{cfg: Config{Store: &childFakeStore{}, SessionRevocations: childRevoked{cut: time.Now().Add(-time.Minute)}}}
	wantChildRefusal(t, "a revoke after the parent's create", srv.childRunOwnerStanding(context.Background(), parent, parent, auth), http.StatusConflict, reasonChildRunOwnerUnresolved)
	srv.cfg.SessionRevocations = childRevoked{cut: time.Now().Add(-2 * time.Hour)}
	wantChildRefusal(t, "a revoke before the parent's create", srv.childRunOwnerStanding(context.Background(), parent, parent, auth), 0, "")
}

// The public route is the run owner's alone: a super admin on a foreign run is refused, a member who does not own it gets the not-found answer.
func TestChildRunPublicRouteOwnerOnly(t *testing.T) {
	srv, ast, _, _ := newAuthzMatrixServer(t)
	const owner = "sub-member"
	id := uuid.New()
	ast.mu.Lock()
	ast.runs[id] = types.AgentRun{ID: id, CreatedBy: owner, State: types.RunRunning, Agent: "claude-code"}
	ast.mu.Unlock()
	path, body := "/api/v1/runs/"+id.String()+"/children", `{"task":"t"}`
	// The matrix run is on no pool, so the owner's start ends at the parent check: past authorization, before any create.
	w := doSSO(t, srv, http.MethodPost, path, ssoSession(t, owner, "member@corp.example", oidc.RoleUser), body)
	if w.Code != http.StatusConflict || childReason(t, w) != reasonChildRunRunnerUnavailable {
		t.Errorf("owner: status = %d, want 409 %s (its own start); body=%s", w.Code, reasonChildRunRunnerUnavailable, w.Body.String())
	}
	w = doSSO(t, srv, http.MethodPost, path, ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin), body)
	if w.Code != http.StatusForbidden || childReason(t, w) != "run_owner_only" {
		t.Errorf("super admin: status = %d, want 403 run_owner_only; body=%s", w.Code, w.Body.String())
	}
	w = doSSO(t, srv, http.MethodPost, path, ssoSession(t, "sub-other-member", "other@corp.example", oidc.RoleUser), body)
	if w.Code != http.StatusNotFound {
		t.Errorf("member: status = %d, want the run-not-found 404; body=%s", w.Code, w.Body.String())
	}
}

// An ordinary parent, started through the normal create fold with a workspace, tool approvals and the deployment's default
// policy, meets its owner's unchanged ceiling: the meet raises no warning but the two that a re-seeded workspace explains.
// Every warning is logged by field. A failure here is evidence for the lead; no exemption is added to make it pass.
func TestChildRunOrdinaryParentMeetsClean(t *testing.T) {
	srv, st := ovMemberFixture(t)
	ws := types.Workspace{ID: uuid.New(), Name: "hello", Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeRepo, Source: govWorkspaceRepo}}}
	st.workspaces = []types.Workspace{ws}
	body := `{"agent":"claude-code","task":"t","workspace_id":"` + ws.ID.String() + `","tool_approvals":"hold"}`
	w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", ovCookie(t), body)
	var created struct {
		ID uuid.UUID `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("create the parent = %d %v: %s", w.Code, err, w.Body.String())
	}
	waitForRecAudit(t, srv.cfg.Audit.(*recRecorder), created.ID, "run.policy.resolve", "success")
	ctx := context.Background()
	env, _, ok, _, err := srv.runEffectivePolicyGen(ctx, created.ID)
	if err != nil || !ok {
		t.Fatalf("the parent's stored policy = %v, %v", ok, err)
	}
	oc, err := srv.effectiveCeiling(bindAuthority(ctx, queueAuthority{Sub: govMemberSub, Email: govMemberSub + "@corp.example",
		Role: "user", UserType: "standard", Groups: []string{"eng"}}, contextChoice{}))
	if err != nil {
		t.Fatalf("resolve the owner's ceiling: %v", err)
	}
	oc.Limits.AllowChildRuns = true
	_, warns, err := childRunMeetWarnings(oc, env.RunPolicySpec, oc.Limits)
	if err != nil {
		t.Fatalf("the meet failed: %v", err)
	}
	for _, warn := range warns {
		field, _, _ := strings.Cut(warn, ":")
		t.Logf("meet warning, field %s: %s", field, warn)
	}
	if _, refusal := childRunMeet(oc, env.RunPolicySpec, oc.Limits); refusal != nil && refusal.body.Reason != reasonChildRunsOff {
		t.Errorf("an ordinary parent was refused %d %s: %s", refusal.status, refusal.body.Reason, refusal.body.Error)
	}
}

// ancestorsChildStore answers a fixed list of ancestors.
type ancestorsChildStore struct {
	*childFakeStore
	ancestors []types.AgentRun
}

func (f *ancestorsChildStore) RunAncestors(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return f.ancestors, nil
}

// An ancestor that is still RUNNING after reaching its own end, and has a later end set, refuses the child.
func TestChildRunTreeRefusesAnAncestorPastItsEnd(t *testing.T) {
	lostAt, laterEnd := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	live := childLiveParent()
	past := childLiveParent()
	past.LostAt, past.LostReason, past.EndsAt = &lostAt, types.LostEnded, &laterEnd
	for name, tc := range map[string]struct {
		ancestor types.AgentRun
		status   int
		reason   string
	}{
		"a live ancestor":          {live, 0, ""},
		"an ancestor past its end": {past, http.StatusConflict, reasonChildRunParentEnded},
	} {
		s := childServer(&childFakeStore{})
		s.cfg.Store = &ancestorsChildStore{childFakeStore: &childFakeStore{}, ancestors: []types.AgentRun{tc.ancestor}}
		_, _, refusal := s.childRunTree(context.Background(), childLiveParent())
		wantChildRefusal(t, name, refusal, tc.status, tc.reason)
	}
}
