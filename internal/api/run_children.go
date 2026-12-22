// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A run starts a child run under itself. The child is created by the ordinary create (handleCreateRun), called
// in-process as its owner, with a ceiling that is the parent's current authority met with the owner's current
// ceiling; every run-level choice is copied from the parent or narrowed from it. Nothing is clamped: a child that
// would be wider than either is refused.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// childRunBodyCap is the most a child run request may carry.
const childRunBodyCap = 64 << 10

// childRunMaxDepth is how many runs a tree holds below its first run.
const childRunMaxDepth = 3

// childRunMeetAllowed are the fields whose meet warnings a child run's ceiling tolerates: a create seeds the
// workspace's sources into the run's policy, and the child seeds the same sources again from the copied setup.
var childRunMeetAllowed = []string{"workspace_repos", "workspace_mounts"}

// childRunCreate is a child run's create, carried on the request handleCreateRun is called with: the parent, its
// ancestors nearest first, the ceiling the create resolves (the parent's current authority met with the
// owner's current ceiling), the policy the parent stored, the key of the context choice the ceiling was resolved
// for, whether the parent's agent asked (the internal route) or its owner did, and the parent's broker denies the meet
// set aside (childRunMeetSpec).
type childRunCreate struct {
	parent       types.AgentRun
	ancestors    []types.AgentRun
	ceiling      governanceCeiling
	parentSpec   types.RunPolicySpec
	choiceKey    string
	agentAsked   bool
	brokerDenies []string
}

// errChildRunCeilingConflict is a child run's create resolving its ceiling for another context choice than its start did.
var errChildRunCeilingConflict = errors.New("api: a child run's context choice changed between its start and its create")

// ceilingFor is the ceiling a child run's create resolves: the one its start met, and only for the context choice that
// start resolved for. Any other choice is refused, never answered with a ceiling it was not met for.
func (c *childRunCreate) ceilingFor(choice contextChoice) (governanceCeiling, error) {
	if choice.key() != c.choiceKey {
		return governanceCeiling{}, errChildRunCeilingConflict
	}
	return c.ceiling, nil
}

// widenRefusal is 403 child_run_widens when the child's repositories or mounts, after the create's fold (an overlay or a
// workspace's sources), are not within its parent's. Only those two are compared before the mint: dispatch never adds to
// either, so the fold's spec and the parent's dispatched policy read alike there. Every field, these two included, is
// compared again on the dispatched policy (refuseChildRunWidening).
func (c *childRunCreate) widenRefusal(spec types.RunPolicySpec) *runRefusal {
	if c == nil {
		return nil
	}
	sources := func(s types.RunPolicySpec) types.RunPolicySpec {
		return types.RunPolicySpec{WorkspaceRepos: s.WorkspaceRepos, WorkspaceMounts: s.WorkspaceMounts}
	}
	field, wider := policyWiderAt(sources(spec), sources(c.parentSpec))
	if !wider {
		return nil
	}
	return childRunWidensRefusal(fmt.Sprintf("The child run's policy is wider than its parent's at %s.", field))
}

// refuseChildRunWidening fails a child run whose dispatched policy is wider than its parent's, before its proxy config is
// stored or its sandbox created: spec is the child's run.policy.resolve policy, and the parent's is its own, with its live
// denies and data_out rule, read at the child's start. Both are the policy as dispatch left it, so a host or grant
// dispatch adds, confines, seals or withholds reads alike on the two sides. A policy the comparison cannot rule out is
// refused. False for every dispatch that is not a child run's.
func (s *Server) refuseChildRunWidening(ctx context.Context, run types.AgentRun, spec types.RunPolicySpec) bool {
	c := childRunFrom(ctx)
	if c == nil {
		return false
	}
	field, wider := policyWiderAt(withoutResolvedSecretValues(spec), withoutResolvedSecretValues(c.parentSpec))
	if !wider {
		return false
	}
	hint := fmt.Sprintf("This run was not launched: its policy is wider than its parent's at %s.", field)
	s.failAndRevoke(ctx, run.ID, types.RunStarting, hint)
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure",
		mustJSON(map[string]any{"error": hint, "reason": reasonChildRunWidens, "field": field, "parent_run_id": c.parent.ID.String()})))
	return true
}

// policyWiderAt reports whether policy a is wider than b, Leq's verdict, and the first field LeqWidenings names for it
// ("its policy" when no single field does).
func policyWiderAt(a, b types.RunPolicySpec) (string, bool) {
	if composer.Leq(a, b, types.GovernanceLimits{}, types.GovernanceLimits{}) {
		return "", false
	}
	if w := composer.LeqWidenings(a, b); len(w) > 0 {
		return w[0].Field, true
	}
	return "its policy", true
}

// withoutResolvedSecretValues is s without llm_inspection's resolved secret values. Dispatch derives them from what the
// comparison reads already, the inspection's own names and detectors (the rest of llm_inspection, compared whole) and the
// env and file secret grants it places (eligible_grants), and records them only as a count, which differs between two
// runs of one setup when a secret is rotated or gone.
func withoutResolvedSecretValues(s types.RunPolicySpec) types.RunPolicySpec {
	if s.LLMInspection != nil && s.LLMInspection.WorkspaceSecretValues != nil {
		li := *s.LLMInspection
		li.WorkspaceSecretValues = nil
		s.LLMInspection = &li
	}
	return s
}

type childRunCreateKey struct{}

func withChildRunCreate(ctx context.Context, c *childRunCreate) context.Context {
	return context.WithValue(ctx, childRunCreateKey{}, c)
}

// childRunFrom is the child run create ctx carries; nil for every other create. Every method is nil-safe.
func childRunFrom(ctx context.Context) *childRunCreate {
	c, _ := ctx.Value(childRunCreateKey{}).(*childRunCreate)
	return c
}

// root is the tree's first run: the last ancestor, or the parent when it has none.
func (c *childRunCreate) root() types.AgentRun { return treeRoot(c.parent, c.ancestors) }

// treeRoot is run's tree's first run: the last of its ancestors (nearest first), or run itself when it has none.
func treeRoot(run types.AgentRun, ancestors []types.AgentRun) types.AgentRun {
	if n := len(ancestors); n > 0 {
		return ancestors[n-1]
	}
	return run
}

// preferRunner puts the parent's runner on placed, so the pool binding keeps it (runPlacement.apply's prefer).
func (c *childRunCreate) preferRunner(placed *types.AgentRun) {
	if c == nil {
		return
	}
	if c.parent.RunnerID != nil {
		id := *c.parent.RunnerID
		placed.RunnerID = &id
	}
	placed.RunnerPoolExecutor = c.parent.RunnerPoolExecutor
}

// placementRefused answers 409 child_run_runner_unavailable when the run would wait in a queue, or was placed
// anywhere but the parent's pool, runner and placement.
func (c *childRunCreate) placementRefused(w http.ResponseWriter, placed types.AgentRun, queued bool) bool {
	if c == nil {
		return false
	}
	p := c.parent
	if !queued && placed.RunnerPoolID != nil && p.RunnerPoolID != nil && *placed.RunnerPoolID == *p.RunnerPoolID &&
		placed.Placement == p.Placement && sameRunID(placed.RunnerID, p.RunnerID) &&
		placed.RunnerPoolExecutor == p.RunnerPoolExecutor {
		return false
	}
	writeErrorReason(w, http.StatusConflict, reasonChildRunRunnerUnavailable, childRunRunnerUnavailableMsg)
	return true
}

// sameRunID reports whether a and b are both nil or name the same id.
func sameRunID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stamp writes the lineage on the run row: ParentRunID, RootRunID (the parent's root, or the parent), ChildDepth+1.
func (c *childRunCreate) stamp(run *types.AgentRun) {
	if c == nil {
		return
	}
	parent, root := c.parent.ID, c.root().ID
	run.ParentRunID, run.RootRunID, run.ChildDepth = &parent, &root, c.parent.ChildDepth+1
}

// auditActor is run.create's actor: the parent run (types.ActorAgent, its SPIFFE ID) when its agent asked,
// else t and actor unchanged.
func (c *childRunCreate) auditActor(t types.ActorType, actor string) (types.ActorType, string) {
	if c == nil || !c.agentAsked {
		return t, actor
	}
	return types.ActorAgent, c.parent.SPIFFEID
}

// auditInto adds parent_run_id, root_run_id and child_depth to run.create's data.
func (c *childRunCreate) auditInto(data map[string]any) {
	if c == nil {
		return
	}
	data["parent_run_id"] = c.parent.ID.String()
	data["root_run_id"] = c.root().ID.String()
	data["child_depth"] = c.parent.ChildDepth + 1
}

// tighterPositive is the smaller of two positive values, the positive one when the other is 0, and 0 when both are.
func tighterPositive(a, b int) int {
	switch {
	case a <= 0:
		return max(b, 0)
	case b <= 0:
		return a
	}
	return min(a, b)
}

// childRunParentConfig is the part of the parent's stored proxy config a child's limits are held to, the per-entry
// tool and push rules its proxy enforces, which a revive's seal narrows in that config (sealPerEntryRules), and the
// repositories its git broker serves.
type childRunParentConfig struct {
	LiveDenies       []string                 `json:"live_denies"`
	AllowedModels    *[]string                `json:"allowed_models"`
	ModelBudget      *proxy.ModelBudgetConfig `json:"model_budget"`
	HarnessToolRules []types.HarnessToolRules `json:"harness_tool_rules"`
	PushRuleSets     []types.PushRuleSet      `json:"push_rule_sets"`
	PushRuleBase     *types.PushRulesSpec     `json:"push_rule_base"`
	GitGrants        map[string]uuid.UUID     `json:"git_grants"`
}

// childRunMeetSpec is the parent's current authority as the meet with the owner's ceiling reads it, and the denies it
// set aside: the denies of the git broker's hosts while the parent's broker serves repositories (pc.GitGrants). Those
// denies are its dispatch's confinement (confineGitBrokerEgress), which makes the broker route the parent's only route
// to GitHub; they bound no access. Met into the child's ceiling they would read as GitHub walled off: the child's own
// built-in GitHub component is refused (admitBuiltinComponent) and its broker lane and github_token grants withheld at
// dispatch (reassertCeilingDenies). A host the parent was live-denied stays. Nothing widens: the owner's own denies are
// in the meet; the child's dispatch denies the set-aside hosts again, by its own confinement or, when its broker serves
// nothing, by denyUnbrokered; and its dispatched policy is still held to the parent's, these denies included
// (refuseChildRunWidening).
func childRunMeetSpec(spec types.RunPolicySpec, pc childRunParentConfig) (types.RunPolicySpec, []string) {
	if len(pc.GitGrants) == 0 {
		return spec, nil
	}
	confined := append(slices.Clone(gitBrokerManagedHosts), gitBrokerSSHHosts()...)
	var aside []string
	spec.DeniedDomains = slices.DeleteFunc(slices.Clone(spec.DeniedDomains), func(d string) bool {
		if slices.Contains(confined, d) && !slices.Contains(pc.LiveDenies, d) {
			aside = append(aside, d)
			return true
		}
		return false
	})
	return spec, aside
}

// denyUnbrokered adds to a child run's dispatched policy the parent's broker denies its meet set aside
// (childRunMeetSpec), when the child's own broker serves no repository (gitGrants), so its dispatch did not deny them
// itself (confineGitBrokerEgress), and returns the hosts it added. Nil for any run that is not a child's.
func (c *childRunCreate) denyUnbrokered(policy *types.RunPolicySpec, gitGrants map[string]uuid.UUID) []string {
	if c == nil || len(gitGrants) > 0 {
		return nil
	}
	return unionCeilingDenies(policy, c.brokerDenies)
}

// childRunCreated is the 201 of a child run's start.
type childRunCreated struct {
	ID          uuid.UUID      `json:"id"`
	State       types.RunState `json:"state"`
	ParentRunID *uuid.UUID     `json:"parent_run_id"`
	RootRunID   *uuid.UUID     `json:"root_run_id"`
	ChildDepth  int            `json:"child_depth"`
}

// childRunFieldRefusal is 400 child_run_field_refused naming field.
func childRunFieldRefusal(field, why string) *runRefusal {
	return runError(http.StatusBadRequest, reasonChildRunFieldRefused, fmt.Sprintf("A child run cannot set %s: %s.", field, why))
}

// childRunWidensRefusal is 403 child_run_widens with msg.
func childRunWidensRefusal(msg string) *runRefusal {
	return runError(http.StatusForbidden, reasonChildRunWidens, msg)
}

// childRunUnreadable is the 503 of a read the start could not make.
func childRunUnreadable(what string, err error) *runRefusal {
	slog.Error("api: read for a child run", slog.String("what", what), slog.Any("err", err))
	return runError(http.StatusServiceUnavailable, reasonChildRunParentUnreadable, childRunParentUnreadableMsg)
}

// handleInternalStartChildRun is POST /internal/runs/children: the run's own agent starts a child run; the
// token names the parent.
func (s *Server) handleInternalStartChildRun(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	parent, err := s.cfg.Store.GetRun(r.Context(), claims.RunID)
	if err != nil {
		writeServerError(w, r, "get run", err)
		return
	}
	s.startChildRun(w, r, parent, true)
}

// handleStartChildRun is POST /runs/{id}/children: the run's owner starts a child run under it; an admin may not.
func (s *Server) handleStartChildRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSuperAdmin)
	if !ok {
		return
	}
	if !s.ownsRun(r, run) {
		s.refuseRunOwnerOnly(w, r, run)
		return
	}
	s.startChildRun(w, r, run, false)
}

// childRunBody reads the request: only the fields a child may set, then the create request they make.
func childRunBody(raw []byte) (client.CreateRunRequest, *runRefusal) {
	var body client.CreateRunRequest
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return body, runError(http.StatusBadRequest, reasonInvalidRequestBody, "The child run request is not a JSON object.")
	}
	for _, k := range sortedKeys(keys) {
		if !slices.Contains(childRunSetFields, k) {
			return body, childRunFieldRefusal(k, "it is copied from the parent or not allowed")
		}
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return body, runError(http.StatusBadRequest, reasonInvalidRequestBody, "The child run request could not be read.")
	}
	return body, nil
}

// childRunParentRefusal refuses a parent that cannot have a child: not running (or past its own end), too deep, or not on a pooled runner
// the child can share.
func childRunParentRefusal(parent types.AgentRun) *runRefusal {
	switch {
	case (parent.State != types.RunRunning && parent.State != types.RunWaiting) || runPastItsEnd(parent):
		return runError(http.StatusConflict, reasonChildRunParentEnded, childRunParentEndedMsg)
	case parent.ChildDepth >= childRunMaxDepth:
		return runError(http.StatusConflict, reasonChildRunDepthExceeded, childRunDepthExceededMsg)
	case parent.RunnerPoolID == nil || parent.MachineKind.Normalize() != "":
		return runError(http.StatusConflict, reasonChildRunRunnerUnavailable, childRunRunnerUnavailableMsg)
	}
	return nil
}

// childRunTree reads the parent's ancestors; any that has ended refuses the child. A parent that is itself a child
// with no ancestors on record is unreadable: its tree's first run, whose portal the child answers to, is unknown.
func (s *Server) childRunTree(ctx context.Context, parent types.AgentRun) (store.RunTrees, []types.AgentRun, *runRefusal) {
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return nil, nil, runError(http.StatusForbidden, reasonChildRunsOff, childRunsOffMsg)
	}
	ancestors, err := rt.RunAncestors(ctx, parent.ID)
	if err == nil && parent.ParentRunID != nil && len(ancestors) == 0 {
		err = errChildRunNoAncestors
	}
	if err != nil {
		return nil, nil, childRunUnreadable("the run's ancestors", err)
	}
	for _, a := range ancestors {
		if runPastItsEnd(a) {
			return nil, nil, runError(http.StatusConflict, reasonChildRunParentEnded, childRunParentEndedMsg)
		}
	}
	return rt, ancestors, nil
}

// childRunParentSetup reads the setup the parent was launched with, as a create request. A command, adopted or
// exec-mode setup is never copied: the child would run its agent's text as a shell command, or take a pod the
// platform creates. An agent task's child names its own task.
func (s *Server) childRunParentSetup(ctx context.Context, parent types.AgentRun, body client.CreateRunRequest) (client.CreateRunRequest, *runRefusal) {
	var none client.CreateRunRequest
	unknown := runError(http.StatusConflict, reasonChildRunParentSetupUnknown, childRunParentSetupUnknownMsg)
	ls, ok := s.cfg.Store.(store.LaunchIntentStore)
	if !ok {
		return none, unknown
	}
	rec, err := ls.GetLaunchIntent(ctx, parent.ID, parent.CreatedBy)
	if errors.Is(err, store.ErrNotFound) {
		return none, unknown
	}
	if err != nil {
		return none, childRunUnreadable("the run's launch setup", err)
	}
	var doc client.TemplateDocument
	if json.Unmarshal(rec.Document, &doc) != nil {
		return none, unknown
	}
	intent, err := client.RunDocumentRequest(doc.Intent)
	if err != nil {
		return none, unknown
	}
	if intent.TaskMode == "exec" {
		return none, childRunWidensRefusal("A child run cannot copy a task_mode of exec.")
	}
	if w := intent.Workload; w != nil {
		switch w.Kind {
		case client.WorkloadCommand, client.WorkloadAdopted:
			return none, childRunWidensRefusal(childRunWorkloadMsg)
		case client.WorkloadAgentTask:
			if strings.TrimSpace(body.Task) == "" {
				return none, childRunFieldRefusal("task", "an agent task child names its own task")
			}
		}
	}
	return intent, nil
}

// childRunEnd narrows the child's end to the parent's: an unset ends_after_sec becomes what the parent has left.
func childRunEnd(parent types.AgentRun, body *client.CreateRunRequest, now time.Time) *runRefusal {
	if parent.EndsAt == nil {
		return nil
	}
	remaining := int(parent.EndsAt.Sub(now).Seconds())
	if remaining <= 0 {
		return runError(http.StatusConflict, reasonChildRunParentEnded, childRunParentEndedMsg)
	}
	if body.EndsAfterSec != nil && *body.EndsAfterSec > remaining {
		return childRunFieldRefusal("ends_after_sec", "it is later than the parent's end")
	}
	if body.EndsAfterSec == nil {
		body.EndsAfterSec = &remaining
	}
	return nil
}

// childRunEndRefusal refuses moving a child run's end past its parent's end, or to no end while the parent has
// one: the bound childRunEnd holds a child to at create. A run with no parent, or a parent with no end, has none.
func (s *Server) childRunEndRefusal(ctx context.Context, run types.AgentRun, end *time.Time) *runRefusal {
	if run.ParentRunID == nil {
		return nil
	}
	parent, err := s.cfg.Store.GetRun(ctx, *run.ParentRunID)
	if err != nil {
		return runServerError("read the parent run", err)
	}
	if parent.EndsAt == nil || (end != nil && !end.After(*parent.EndsAt)) {
		return nil
	}
	return childRunFieldRefusal("ends_at", "it is later than the parent's end")
}

// childRunResourcesRefusal refuses a size the parent's own policy does not already have room for.
func childRunResourcesRefusal(body client.CreateRunRequest, spec types.RunPolicySpec) *runRefusal {
	if body.Resources == nil {
		return nil
	}
	var have types.ResourceLimits
	if spec.Resources != nil {
		have = *spec.Resources
	}
	for _, f := range []struct {
		name      string
		ask, room int
	}{
		{"resources.cpu_millis", body.Resources.CPUMillis, have.CPUMillis},
		{"resources.memory_mib", body.Resources.MemoryMiB, have.MemoryMiB},
		{"resources.disk_mib", body.Resources.DiskMiB, have.DiskMiB},
	} {
		if f.ask != 0 && (f.room == 0 || f.ask > f.room) {
			return childRunFieldRefusal(f.name, "it is more than the parent has")
		}
	}
	return nil
}

// childRunOwnerStanding is the owner's standing a queued start checks, judged from the parent's creation: the
// owner is not deactivated, no session revocation since cuts them off, and a portal launch's portal still stands.
// The portal is root's, the tree's first run's: a child run is never launched through one, so a grandchild answers to
// the portal that launched its tree.
func (s *Server) childRunOwnerStanding(ctx context.Context, parent, root types.AgentRun, auth queueAuthority) *runRefusal {
	unresolved := runError(http.StatusConflict, reasonChildRunOwnerUnresolved, childRunOwnerUnresolvedMsg)
	live, err := s.queueOwnerLive(ctx, auth, parent.CreatedAt)
	if err != nil {
		return childRunUnreadable("the owner's standing", err)
	}
	if !live {
		return unresolved
	}
	if root.CreatedVia == nil {
		return nil
	}
	dr, ok := s.cfg.Store.(store.DelegateReader)
	if !ok {
		return unresolved
	}
	d, err := dr.GetDelegateByID(ctx, *root.CreatedVia)
	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && d.RevokedAt != nil:
		return unresolved
	case err != nil:
		return childRunUnreadable("the run's portal", err)
	}
	return nil
}

// childRunParentSide is the parent's own current authority: its policy in full (childRunParentPolicy) with its live
// denies and data_out rule, and the owner's limits held to the parent's own model limits, so the child's budget, rate
// and models are never wider than the parent's whatever the owner's profile allows now. allow_child_runs is the
// parent's own grant, recorded when it started (off when its envelope predates the grant), so the meet ANDs it with the
// owner's current one. pc is the parent's proxy config.
func (s *Server) childRunParentSide(ctx context.Context, parent types.AgentRun, oc governanceCeiling) (spec types.RunPolicySpec, limits types.GovernanceLimits, pc childRunParentConfig, refusal *runRefusal) {
	env, gen, _, ok, _, err := s.runRecordedPolicies(ctx, parent.ID)
	if err != nil {
		return spec, limits, pc, childRunUnreadable("the run's policy", err)
	}
	if !ok {
		return spec, limits, pc, childRunUnreadable("the run's policy", errors.New("no policy envelope"))
	}
	cfgJSON, err := s.loadRunProxyConfig(ctx, parent.ID)
	if err != nil {
		return spec, limits, pc, childRunUnreadable("the run's proxy config", err)
	}
	if err := json.Unmarshal(cfgJSON, &pc); err != nil {
		return spec, limits, pc, childRunUnreadable("the run's proxy config", err)
	}
	spec = childRunParentPolicy(env.RunPolicySpec, gen, pc)
	spec.DeniedDomains = slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(spec.DeniedDomains), pc.LiveDenies...))))
	rule, found, err := s.runDataOutRule(ctx, parent.ID)
	if err != nil {
		return spec, limits, pc, childRunUnreadable("the run's data_out rule", err)
	}
	if found {
		spec.DataOut = types.StricterTransfer(spec.DataOut, rule)
	}
	limits, fits := childRunModelLimits(oc.Limits, pc)
	if !fits {
		return spec, limits, pc, runError(http.StatusForbidden, reasonChildRunCeilingConflict, childRunCeilingConflictMsg)
	}
	limits.RunLimits = parent.RunLimits
	limits.AllowChildRuns = env.AllowChildRuns
	return spec, limits, pc, nil
}

// childRunParentPolicy is a parent's current policy in full. first is its dispatch envelope (generation 1); gen is the
// current generation a revive or a live egress edit recorded, nil at generation 1; pc is the parent's stored proxy
// config, the one its proxy runs on. gen is in the proxy's form, which leaves off what the proxy does not enforce, and a
// generation only narrows the policy it starts from, so:
//   - from gen: allowed_domains, allow_all_egress, denied_domains, host_rules and desktop (the proxy's form keeps them);
//   - tool_rules: from gen when it carries them (the run-wide form); else, when pc carries per-harness rules, the
//     stricter of generation 1's and the loosest of those (childRunHarnessToolRules); else from generation 1;
//   - push_rules: from gen when it carries them; else, when pc carries per-entry sets and a base, from that base
//     (generation 1's block as the seal narrowed it, sealPerEntryRules; no looser than any set); else generation 1;
//   - the stricter of the two: recording and data_out;
//   - from generation 1: every other field (recording_output, outage, local_folders, kernel, grants' owner_only_refs).
func childRunParentPolicy(first types.RunPolicySpec, gen *types.RunPolicySpec, pc childRunParentConfig) types.RunPolicySpec {
	if gen == nil {
		return first
	}
	p := first
	p.AllowedDomains, p.AllowAllEgress, p.DeniedDomains = gen.AllowedDomains, gen.AllowAllEgress, gen.DeniedDomains
	p.HostRules, p.Desktop = gen.HostRules, gen.Desktop
	switch {
	case gen.ToolRules != nil:
		p.ToolRules = gen.ToolRules
	case len(pc.HarnessToolRules) > 0:
		p.ToolRules = childRunHarnessToolRules(first.ToolRules, pc.HarnessToolRules)
	}
	switch {
	case gen.PushRules != nil:
		p.PushRules = gen.PushRules
	case len(pc.PushRuleSets) > 0 && pc.PushRuleBase != nil:
		base := *pc.PushRuleBase
		p.PushRules = &base
	}
	p.Recording = first.Recording.AtLeast(gen.Recording)
	if v := types.StricterTransfer(first.DataOut.DataOut(), gen.DataOut.DataOut()); v != p.DataOut.DataOut() {
		p.DataOut = v
	}
	return p
}

// childRunHarnessToolRules is a parent's per-harness tool rules as one run-wide list: for "*" and every tool either side
// names, the stricter of first's effect and the least strict effect any harness's set has for it. Each list is read as
// composer.Leq reads one (the exact rule, else "*", else hold), and a set as the proxy reads it (the exact rule, else its
// default, else hold). A rule every harness is held to, such as one a revive's seal met into each set, is kept.
func childRunHarnessToolRules(first []types.ToolRule, sets []types.HarnessToolRules) []types.ToolRule {
	orHold := func(e types.ToolEffect) types.ToolEffect {
		if e == "" {
			return types.ToolHold
		}
		return e
	}
	inSet := func(set types.HarnessToolRules, tool string) types.ToolEffect {
		if i := slices.IndexFunc(set.Rules, func(r types.ToolRule) bool { return r.Tool == tool }); i >= 0 {
			return set.Rules[i].Effect
		}
		return orHold(set.Default)
	}
	tools := []string{"*"}
	for _, r := range first {
		tools = append(tools, r.Tool)
	}
	for _, set := range sets {
		for _, r := range set.Rules {
			tools = append(tools, r.Tool)
		}
	}
	slices.Sort(tools)
	out := make([]types.ToolRule, 0, len(tools))
	for _, tool := range slices.Compact(tools) {
		loosest := inSet(sets[0], tool)
		for _, set := range sets[1:] {
			if e := inSet(set, tool); types.ToolEffectStrictness(e) < types.ToolEffectStrictness(loosest) {
				loosest = e
			}
		}
		out = append(out, types.ToolRule{Tool: tool, Effect: stricterToolEffect(orHold(effectiveToolEffect(first, tool)), loosest)})
	}
	return out
}

// childRunModelLimits is the owner's limits held to the parent's own model limits, so the child's token budget, call
// rate and models are never wider than the parent's, whatever the owner's profile allows now. It is false when the
// parent allows no model the owner's list allows: a limits list has no deny-all value (an empty one is no limit),
// while the proxy's empty list refuses every model.
func childRunModelLimits(limits types.GovernanceLimits, pc childRunParentConfig) (types.GovernanceLimits, bool) {
	if pc.ModelBudget != nil {
		limits.MaxRunModelTokens = tighterPositive(limits.MaxRunModelTokens, int(min(pc.ModelBudget.MaxTokens, int64(math.MaxInt))))
		limits.MaxRunModelRequestsPerMinute = tighterPositive(limits.MaxRunModelRequestsPerMinute, pc.ModelBudget.RequestsPerMinute)
	}
	if pc.AllowedModels != nil {
		models := slices.Clone(*pc.AllowedModels)
		if len(limits.AllowedModels) > 0 {
			models = slices.DeleteFunc(slices.Clone(limits.AllowedModels), func(m string) bool { return !slices.Contains(*pc.AllowedModels, m) })
		}
		if len(models) == 0 {
			return limits, false
		}
		limits.AllowedModels = models
	}
	return limits, true
}

// childRunMeetWarnings is the owner's current ceiling met with the parent's current authority: the result, every
// warning the meet raised (each starts with its field's name), and a meet or limits error. The open-egress meet seeds
// the parent's allowlist names on ports 80 and 443 into an owner ceiling that allows all egress.
func childRunMeetWarnings(oc governanceCeiling, spec types.RunPolicySpec, limits types.GovernanceLimits) (composer.Authority, []string, error) {
	res, warns, err := composer.ApplyUnitOverlay(composer.Authority{Ceiling: oc.Spec, Limits: oc.Limits},
		composer.OverlayOf(composer.Authority{Ceiling: spec, Limits: limits}))
	if err == nil && governanceLimitsRefusal(res.Limits) != "" {
		err = errors.New(governanceLimitsRefusal(res.Limits))
	}
	return res, warns, err
}

// childRunMeet is the owner's current ceiling met with the parent's current authority, refused (never clamped) when
// the parent holds anything the owner's ceiling no longer allows.
func childRunMeet(oc governanceCeiling, spec types.RunPolicySpec, limits types.GovernanceLimits) (governanceCeiling, *runRefusal) {
	conflict := runError(http.StatusForbidden, reasonChildRunCeilingConflict, childRunCeilingConflictMsg)
	res, warns, err := childRunMeetWarnings(oc, spec, limits)
	if err != nil {
		return oc, conflict
	}
	warns = slices.DeleteFunc(warns, func(w string) bool {
		field, _, _ := strings.Cut(w, ":")
		return slices.Contains(childRunMeetAllowed, field)
	})
	if len(warns) > 0 {
		field, _, _ := strings.Cut(warns[0], ":")
		return oc, childRunWidensRefusal(fmt.Sprintf("The parent's current authority is wider than the owner's current ceiling at %s.", field))
	}
	// A grant dropped here is less authority, not a dropped restriction, so it narrows silently.
	res.Ceiling.EligibleGrants = grantsBothHold(oc.Spec.EligibleGrants, spec.EligibleGrants)
	met := oc
	met.Spec, met.Limits = res.Ceiling, res.Limits
	if met.Operator || met.Unit == nil || !met.Limits.AllowChildRuns {
		return oc, runError(http.StatusForbidden, reasonChildRunsOff, childRunsOffMsg)
	}
	return met, nil
}

// childRunTreeBudget refuses a child under a first run with a token budget: the tree's ledger, and the first
// run's own usage from before the ledger existed, say how much of it is left, and a tree with none left starts
// no child. A tree that still has some starts one only where both proxies take a hold (probeTreeHolds), and the
// child's own token ceiling is then held to what is left.
func (s *Server) childRunTreeBudget(ctx context.Context, rt store.RunTrees, c *childRunCreate, pc childRunParentConfig) *runRefusal {
	root := c.root()
	rootCfg := pc
	if root.ID != c.parent.ID {
		cfgJSON, err := s.loadRunProxyConfig(ctx, root.ID)
		if errors.Is(err, store.ErrNotFound) {
			// The config goes when the first run ends, so a first run that ended after the ancestors were read has
			// none. No retry brings it back, so the child is refused as under an ended run, not told to try again.
			if cur, gerr := s.cfg.Store.GetRun(ctx, root.ID); gerr == nil && runPastItsEnd(cur) {
				return runError(http.StatusConflict, reasonChildRunParentEnded, childRunParentEndedMsg)
			}
		}
		if err != nil {
			return childRunUnreadable("the first run's proxy config", err)
		}
		rootCfg = childRunParentConfig{}
		if err := json.Unmarshal(cfgJSON, &rootCfg); err != nil {
			return childRunUnreadable("the first run's proxy config", err)
		}
	}
	if rootCfg.ModelBudget == nil || rootCfg.ModelBudget.MaxTokens <= 0 {
		return nil
	}
	rootMax := rootCfg.ModelBudget.MaxTokens
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	unsupported := runError(http.StatusConflict, reasonChildRunBudgetUnsupported, childRunBudgetUnsupportedMsg)
	if s.cfg.ModelUsageOff || !ok {
		return unsupported
	}
	tokens, exhausted, err := rt.RunTreeLedger(ctx, root.ID)
	if err != nil {
		return childRunUnreadable("the tree's token ledger", err)
	}
	// A first run that spent tokens before the ledger existed has a ledger that starts at 0: its own usage counts too,
	// and an uncounted or partial row of it reads as the whole budget spent.
	sum, err := us.RunModelUsage(ctx, root.ID)
	if err != nil {
		return childRunUnreadable("the first run's model usage", err)
	}
	tokens = max(tokens, spentModelTokens(sum, rootMax))
	if exhausted || rootMax-tokens <= 0 {
		return runError(http.StatusForbidden, reasonChildRunBudgetExhausted, childRunBudgetExhaustedMsg)
	}
	if st, reason, msg := s.probeTreeHolds(ctx, root, c.parent); st != 0 {
		return runError(st, reason, msg)
	}
	// The first run's config is dropped when it ends: its budget is kept on the ledger for the tree's hold (holdTree).
	if err := rt.SetRunTreeRootMax(ctx, root.ID, rootMax); err != nil {
		return childRunUnreadable("the tree's token budget", err)
	}
	rem := int(min(rootMax-tokens, int64(math.MaxInt)))
	c.ceiling.Limits.MaxRunModelTokens = tighterPositive(c.ceiling.Limits.MaxRunModelTokens, rem)
	return nil
}

// startChildRun starts a child run under parent for its agent (agentAsked) or its owner. Every refusal is written
// here, and nothing is minted or stored until the create itself.
func (s *Server) startChildRun(w http.ResponseWriter, r *http.Request, parent types.AgentRun, agentAsked bool) {
	ctx := r.Context()
	raw, ok := readCappedBody(w, r, childRunBodyCap, "child run request")
	if !ok {
		return
	}
	body, refusal := childRunBody(raw)
	if refusal.write(s, w, r) {
		return
	}
	if refusal = childRunParentRefusal(parent); refusal.write(s, w, r) {
		return
	}
	rt, ancestors, refusal := s.childRunTree(ctx, parent)
	if refusal.write(s, w, r) {
		return
	}
	intentReq, refusal := s.childRunParentSetup(ctx, parent, body)
	if refusal.write(s, w, r) {
		return
	}
	if refusal = childRunEnd(parent, &body, s.cfg.Now()); refusal.write(s, w, r) {
		return
	}

	// The owner, as a queued start knows them: from their last sign-in, never from the parent's request.
	if strings.HasPrefix(parent.CreatedBy, types.ServicePrincipalPrefix) || s.cfg.LocalMode {
		runError(http.StatusConflict, reasonChildRunOwnerUnresolved, childRunOwnerUnresolvedMsg).write(s, w, r)
		return
	}
	id, err := s.resolveSponsorIdentity(ctx, parent.CreatedBy)
	if err != nil {
		runError(http.StatusConflict, reasonChildRunOwnerUnresolved, childRunOwnerUnresolvedMsg).write(s, w, r)
		return
	}
	auth := queueAuthority{Sub: id.sub, Email: id.email, Role: id.role, UserType: id.userType, Groups: id.groups, GroupsTruncated: id.truncated}
	base, cancel := context.WithCancel(context.Background())
	stopAfter := context.AfterFunc(ctx, cancel)
	defer func() { stopAfter(); cancel() }()
	base, cancelTimeout := context.WithTimeout(base, queueStartPrepTimeout)
	defer cancelTimeout()
	if refusal = s.childRunOwnerStanding(base, parent, treeRoot(parent, ancestors), auth); refusal.write(s, w, r) {
		return
	}

	// The child's create request, and the context it makes: the unit it runs in, and the pins of the workspaces and
	// components it copies, as an ordinary create resolves them.
	childReq := childRunRequest(body, intentReq, parent)
	// The parent's client and environment are the child's: refused here, before the tree's budget is asked, as the
	// create would refuse them.
	if write, refused := s.runContextPeerRefusal(ctx, childReq.Client, childReq.Environment); refused {
		write(w)
		return
	}
	payload, err := json.Marshal(childReq)
	if err != nil {
		writeServerError(w, r, "write the child run request", err)
		return
	}
	choice, err := s.contextChoiceForRequest(base, childReq)
	if err != nil {
		ceilingRunRefusal(err).write(s, w, r)
		return
	}
	oc, err := s.effectiveCeiling(bindAuthority(base, auth, choice))
	if err != nil {
		ceilingRunRefusal(err).write(s, w, r)
		return
	}
	if oc.Operator || oc.Unit == nil || !oc.Limits.AllowChildRuns {
		runError(http.StatusForbidden, reasonChildRunsOff, childRunsOffMsg).write(s, w, r)
		return
	}

	// The parent's own current authority, then the meet of the two.
	spec, limits, pc, refusal := s.childRunParentSide(ctx, parent, oc)
	if refusal.write(s, w, r) {
		return
	}
	if refusal = childRunResourcesRefusal(body, spec); refusal.write(s, w, r) {
		return
	}
	meetSpec, brokerDenies := childRunMeetSpec(spec, pc)
	met, refusal := childRunMeet(oc, meetSpec, limits)
	if refusal.write(s, w, r) {
		return
	}
	cc := &childRunCreate{parent: parent, ancestors: ancestors, ceiling: met, parentSpec: spec, choiceKey: choice.key(), agentAsked: agentAsked,
		brokerDenies: brokerDenies}
	if refusal = s.childRunTreeBudget(ctx, rt, cc, pc); refusal.write(s, w, r) {
		return
	}

	// The create: the ordinary one, as the owner, with the child's ceiling. Its own context choice is read from the
	// request, and the ceiling answers only for the choice the start resolved it for.
	cr, err := http.NewRequestWithContext(withChildRunCreate(bindAuthority(base, auth, choice), cc), http.MethodPost, "/api/v1/runs", bytes.NewReader(payload))
	if err != nil {
		writeServerError(w, r, "start the child run", err)
		return
	}
	cr = withContextChoiceSlot(cr)
	cr.Header.Set("Content-Type", "application/json")
	cw := newQueueRefusalCapture()
	s.handleCreateRun(cw, cr)
	if cw.status != http.StatusCreated {
		if ct := cw.header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(cw.status)
		_, _ = w.Write(cw.body) //nolint:errcheck // the answer is written; a gone client cannot be told
		return
	}
	var created createRunResponse
	if err := json.Unmarshal(cw.body, &created); err != nil {
		writeServerError(w, r, "read the child run", err)
		return
	}
	// The tree's budget was read before the child's row committed: a hold of the tree in between missed it.
	s.holdJoinedRunIfSpent(created.ID)
	writeJSON(w, http.StatusCreated, childRunCreated{ID: created.ID, State: created.State,
		ParentRunID: created.ParentRunID, RootRunID: created.RootRunID, ChildDepth: created.ChildDepth})
}
