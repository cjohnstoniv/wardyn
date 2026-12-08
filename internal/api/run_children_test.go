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

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// childFakeStore answers the optional store interfaces a child run's start reads, each from a field.
type childFakeStore struct {
	store.Store
	intent      json.RawMessage
	intentErr   error
	blocked     bool
	blockedErr  error
	delegate    types.Delegate
	delegateErr error
	usage       store.ModelUsageSummary
	usageErr    error
	tokens      int64
	exhausted   bool
	ledgerErr   error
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

func (f *childFakeStore) GetDelegateByID(context.Context, uuid.UUID) (types.Delegate, error) {
	return f.delegate, f.delegateErr
}

func (f *childFakeStore) RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error) {
	return f.usage, f.usageErr
}

func (f *childFakeStore) RunAncestors(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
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

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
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
	for name, tc := range map[string]struct {
		run    types.AgentRun
		status int
		reason string
	}{
		"depth 3":   {deep, http.StatusConflict, reasonChildRunDepthExceeded},
		"ended":     {ended, http.StatusConflict, reasonChildRunParentEnded},
		"pending":   {pending, http.StatusConflict, reasonChildRunParentEnded},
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
		wantChildRefusal(t, name, childServer(tc.store).childRunOwnerStanding(context.Background(), tc.parent, auth), tc.status, tc.reason)
	}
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
		"an ended first run": {types.RunKilled, http.StatusConflict, reasonChildRunParentEnded},
		"a live first run":   {types.RunRunning, http.StatusServiceUnavailable, reasonChildRunParentUnreadable},
	} {
		ended := root
		ended.State = tc.state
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
// own, with the door on.
func childOverlayCreate(t *testing.T, srv *Server, overlay string) *httptest.ResponseRecorder {
	t.Helper()
	oc, err := srv.effectiveCeiling(bindAuthority(context.Background(), queueAuthority{Sub: govMemberSub, Email: govMemberSub + "@corp.example",
		Role: "user", UserType: "standard", Groups: []string{"eng"}}, contextChoice{}))
	if err != nil {
		t.Fatalf("resolve the member's ceiling: %v", err)
	}
	oc.Limits.AllowChildRuns = true
	ctx := withChildRunCreate(context.Background(), &childRunCreate{parent: childLiveParent(), ceiling: oc})
	return doSSOCtx(t, srv, ctx, http.MethodPost, "/api/v1/runs", ovCookie(t), ovOverlayBody(overlay))
}

func childReason(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body) //nolint:errcheck // a body with no reason reads as ""
	return body.Reason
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
	if childReason(t, w) == reasonChildRunWidens {
		t.Errorf("an overlay inside the ceiling = %d %s, want no widening refusal", w.Code, w.Body.String())
	}
	if w.Code != http.StatusConflict || childReason(t, w) != reasonChildRunRunnerUnavailable {
		t.Errorf("a fold that binds another runner = %d %s, want 409 %s", w.Code, w.Body.String(), reasonChildRunRunnerUnavailable)
	}
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.create" {
			t.Errorf("a refused child run wrote a run.create row: %+v", ev)
		}
	}
}
