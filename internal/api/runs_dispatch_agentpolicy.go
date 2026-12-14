// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/agentpolicy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runAgentPolicy is the agent-side half of one run's autonomy level: the
// managed file dispatch hands the runner, and what run.agent_policy.write records
// about it. The zero value is "this run has no agent-side layer".
type runAgentPolicy struct {
	path  string
	bytes int
	// files is what SandboxSpec.ManagedFiles carries: the generated document,
	// or nil when the runner cannot deliver it.
	files []runner.ManagedFile
	// withheld says why the row records delivered:false: the document is not
	// on the spec, or it is but this runtime's delivery is not verified
	// (managedFilesGap). Empty when the delivery is one the row can vouch for.
	withheld string
	// execLess: the runner creates this run's agent container at Exec, not at
	// CreateSandbox (krun), so delivery — or the driver's refusal — happens
	// there, and the row waits for it.
	execLess bool
	// hold: the run launches on agent-run's hold lane, which gets a document
	// whatever its level (agentpolicy.ForAgent, #358).
	hold bool
	// locked: the document ForAgent chose is the locked L2 one (agentpolicy.IsLocked).
	locked bool
	// toolRules counts the distinct tool names the interactive run's rules
	// wrote into the document (agentpolicy.WithToolRules); 0 when none.
	toolRules int
	// imposed is the hold's cause (holdImposedBy), "" for a hold the person chose; recorded so a move judges it too.
	imposed string
}

// agentPolicyRefusal is an agentPolicyFor error that is the run's failure hint
// as it stands: it names the run's own tool rules or its runner's missing
// capability, never a driver's error text.
type agentPolicyRefusal string

func (e agentPolicyRefusal) Error() string { return string(e) }

// agentPolicyFailureHint is what a run agentPolicyFor refused is told.
func agentPolicyFailureHint(err error, level types.AutonomyLevel, hold, locked bool) string {
	var refusal agentPolicyRefusal
	if errors.As(err, &refusal) {
		return string(refusal)
	}
	return fmt.Sprintf("This run was not launched: its runner's capabilities could not be confirmed, "+
		"so whether it can deliver this run's managed settings (%s) is unknown", agentPolicyBasis(level, hold, locked))
}

// attendedToolRules are the tool rules Claude Code enforces itself in an
// interactive run, through its managed settings: its own set when the run
// carries one per harness, else the run's. Nil off the interactive lane, where
// the gated lane's proxy enforces them, or nothing does. An approve_each rule is
// mapped first (mapAttendedApproveEach): Claude Code's settings cannot ask per call.
func (p dispatchParams) attendedToolRules() []types.ToolRule {
	if !p.Interactive {
		return nil
	}
	if i := slices.IndexFunc(p.HarnessToolRules, func(h types.HarnessToolRules) bool { return h.Harness == claudeCodeHarness }); i >= 0 {
		return mapAttendedApproveEach(p.HarnessToolRules[i].Rules, p.Components)
	}
	if len(p.HarnessToolRules) > 0 {
		return nil
	}
	return mapAttendedApproveEach(p.Policy.ToolRules, p.Components)
}

// holdLane is whether a run launches agent-run's hold lane: the one predicate
// the sandbox env (WARDYN_TOOL_APPROVALS), the managed settings and the 201's
// undelivered warning all read, so a run cannot get one without the other.
//
// Excludes task_mode=exec: maybe_exec_task_mode (agent-run-lib.sh) execs the
// plain shell command and never reaches the harness launch or its
// WARDYN_TOOL_APPROVALS check, so an exec run has no agent process to hold —
// delivering the hold lane's L1 managed-settings file to one anyway (#358's
// hold&&HoldTakesOver case, for a level that alone brings no document) hands a
// custom image's root-owned USER a file no agent reads, and the Docker driver
// refuses the launch outright (managed_files.go) on an image that worked
// before.
func holdLane(interactive bool, toolApprovals, taskMode string) bool {
	return !interactive && toolApprovals == "hold" && taskMode != "exec"
}

// holdLaneHarnessCredentials is stampHarnessCredential for a run on the hold
// lane alone: only that lane launches a harness through wardyn-toolgate, so no
// other run is minted any. Its proxy then carries no digest, and any tool-gate
// call from it is decided as a call from no harness is.
func (s *Server) holdLaneHarnessCredentials(ctx context.Context, run types.AgentRun, p dispatchParams) ([]types.HarnessCredential, []runner.ManagedFile, error) {
	if !p.holdLane() {
		return nil, nil, nil
	}
	return s.stampHarnessCredential(ctx, run, p.HarnessToolRules, p.Drives, startedAgents(run, p.Harnesses))
}

// holdLane is holdLane for this dispatch.
func (p dispatchParams) holdLane() bool {
	return holdLane(p.Interactive, p.ToolApprovals, p.TaskMode)
}

// agentPolicyBasis names what a run's managed settings were generated from,
// for a failure hint or a 201 warning: the hold lane when it, not the level,
// chose the document.
func agentPolicyBasis(level types.AutonomyLevel, hold, locked bool) string {
	switch {
	case hold && agentpolicy.HoldTakesOver(level, locked):
		return "tool approvals on hold"
	case level == "" || level == types.AutonomyL3:
		return "tool rules" // the level brings no document, so only an interactive run's rules do
	}
	return "autonomy level " + string(level)
}

// agentPolicyFor generates the agent-side half of this run's autonomy level (0.8 #95) and decides whether the sandbox gets it.
// Sited in dispatch, where the sandbox's inputs are composed. It reads the LEVEL off the run row (the value resolveRunAutonomy
// froze there), so the file, the sandbox env (WARDYN_AUTONOMY_LEVEL) and the create audit row's `autonomy` block all cite one
// source. A Capabilities error fails the run (err != nil): whether this runner can place the file is unknown, and launching
// anyway would be the one silent route to a gated run with no managed layer. A runner that does not advertise
// Capabilities.ManagedFiles gets no file and the run still launches, under its CLI-flag levers alone: refusing would make
// every L0-L2 claude-code run undeployable there, and the row records delivered:false with the reason. Handing it the file
// anyway would be worse: a driver that cannot make it root-owned would place a ceiling the agent can rewrite, reported as
// delivered. locked is the governance rubric's agent_guardrail_locks term, frozen on the dispatch ceiling. The document
// follows the harness set, not only the started agent. attended is attendedToolRules: in an interactive run Claude Code's
// managed settings enforce them, so they are written into the document (into the attended base where the level brings none); a
// run whose rules cannot be written exactly, or whose runner cannot deliver the document, is refused (agentPolicyRefusal).
// imposed is dispatchParams.HoldImposed: a hold run whose hold governance or its policy imposed is refused on such a runner
// too (imposedHoldUndelivered), since that hold is the organisation's and the approval gate relies on the document; a hold
// the person chose keeps the fallback above.
func (s *Server) agentPolicyFor(ctx context.Context, run types.AgentRun, harnesses []types.RunHarness, hold, locked bool, attended []types.ToolRule, imposed string) (runAgentPolicy, error) {
	doc, err := agentPolicyDocument(run.Agent, run.AutonomyLevel, harnesses, hold, locked, attended)
	if err != nil {
		return runAgentPolicy{}, err
	}
	if !doc.ok {
		return runAgentPolicy{}, nil
	}
	p := runAgentPolicy{path: doc.path, hold: hold, locked: doc.locked, toolRules: doc.toolRules, bytes: len(doc.content), imposed: imposed}
	caps, err := s.runCapabilities(ctx, run)
	if err != nil {
		return runAgentPolicy{}, fmt.Errorf("the runner's capabilities could not be read, so whether it can deliver this run's managed settings (%s) is unknown: %w",
			agentPolicyBasis(run.AutonomyLevel, hold, locked), err)
	}
	var deliverable bool
	p.withheld, deliverable = managedFilesGap(caps, run.ConfinementClass)
	if p.toolRules > 0 && (!deliverable || p.withheld != "") {
		// Withheld covers krun too: the file is placed there, but a guest that
		// runs as root could rewrite the rules it carries.
		return runAgentPolicy{}, agentPolicyRefusal("This run was not launched: Claude Code's managed settings enforce its tool rules in an interactive run, and this runner cannot vouch for them: " + p.withheld)
	}
	if imposedHoldUndelivered(imposed, hold, doc.harness, p.withheld) {
		return runAgentPolicy{}, imposedHoldRefusal(imposed, p.withheld)
	}
	if !deliverable {
		return p, nil
	}
	p.files = []runner.ManagedFile{{Path: p.path, Content: doc.content}}
	p.execLess = isExecLess(caps, run.ConfinementClass)
	return p, nil
}

// agentPolicyDoc is the managed-settings document a run's harness set brings.
type agentPolicyDoc struct {
	path    string
	content []byte
	// harness is the one the document belongs to: the label a warning names.
	harness string
	// toolRules counts the distinct tool names the attended rules wrote into it.
	toolRules int
	// locked is the generated document before the attended rules, the locked L2 one.
	locked bool
	ok     bool
}

// agentPolicyDocument is the one choice of document dispatch and the 201's
// warning both make: the started agent's, else the first harness of the set
// that brings one, with an interactive run's attended tool rules written in.
// An error is agentPolicyRefusal: rules that cannot be written exactly.
func agentPolicyDocument(agent string, level types.AutonomyLevel, harnesses []types.RunHarness, hold, locked bool, attended []types.ToolRule) (agentPolicyDoc, error) {
	d := agentPolicyDoc{harness: agent}
	d.path, d.content, d.ok = agentpolicy.ForAgent(agent, level, hold, locked)
	for _, h := range harnesses {
		if !d.ok {
			d.path, d.content, d.ok = agentpolicy.ForAgent(h.Harness, level, hold, locked)
			d.harness = h.Harness
		}
	}
	d.locked = agentpolicy.IsLocked(d.content)
	if agent == claudeCodeHarness || slices.ContainsFunc(harnesses, func(h types.RunHarness) bool { return h.Harness == claudeCodeHarness }) {
		withRules, err := agentpolicy.WithToolRules(d.content, attended)
		if err != nil {
			// The error quotes the member's own tool names and a parser's text, so the refusal is a fixed sentence and
			// agentPolicyAuditError logs the cause.
			return agentPolicyDoc{}, fmt.Errorf("%w: %v", agentPolicyRefusal("This run was not launched: its tool rules could not be written into Claude Code's managed settings"), err)
		}
		if !bytes.Equal(withRules, d.content) {
			d.path, d.content, d.ok, d.harness = agentpolicy.ClaudeCodeManagedSettingsPath, withRules, true, claudeCodeHarness
			d.toolRules = distinctToolNames(attended)
		}
	}
	return d, nil
}

// isExecLess reports an exec-less (krun) substrate for class: the same label
// byoiExecLessRefused reads.
func isExecLess(caps runner.Capabilities, class types.ConfinementClass) bool {
	return strings.HasPrefix(caps.Resolved[class], "oci/krun")
}

// krunManagedFilesUnverified is the ruling for the exec-less krun path: the
// file is still placed, but libkrun runs the guest init as root and does not
// apply the image's USER (the Docker driver's own note on that path), while
// the file's immutability rests on the agent NOT being root. Until that is
// verified on a krun host, the row does not vouch for it.
const krunManagedFilesUnverified = "unverified on this runtime: libkrun may run the guest as root"

// managedFilesGap is the one decision the audit row and the 201 warning both
// read, so they cannot drift: reason is why the row will record
// delivered:false ("" when it will not), and deliverable is whether the file
// goes on the spec at all.
func managedFilesGap(caps runner.Capabilities, class types.ConfinementClass) (reason string, deliverable bool) {
	switch {
	case !caps.ManagedFiles:
		return fmt.Sprintf("runner %q does not deliver managed files", caps.Driver), false
	case isExecLess(caps, class):
		return krunManagedFilesUnverified, true
	default:
		return "", true
	}
}

// The causes holdImposedBy names: tokens, since a run's sandbox spec record keeps one (hold_imposed), each rendered
// into the refusal sentence by holdCausePhrase.
const (
	holdByProfile     = "profile_tool_rules"
	holdByAutonomy    = "autonomy_l1"
	holdByInnerWalls  = "policy_inner_walls"
	holdByPolicyRules = "policy_tool_rules"
)

// holdByAgentRules is the cause for a hold an agent's rules carry, their tool rules or their harness_inner_walls: one
// token per agent, since the phrase names the agent whose rules a security admin changes.
func holdByAgentRules(harness string) string {
	return "agent_rules_" + strings.ReplaceAll(harness, "-", "_")
}

// holdCausePhrase is the words a refusal names a cause with; a token this release does not know reads as itself.
func holdCausePhrase(cause string) string {
	for _, d := range harnessCatalog {
		if cause == holdByAgentRules(d.ID) {
			who, _ := agentRulesLabel(d.ID)
			return who
		}
	}
	switch cause {
	case holdByProfile:
		return "your governance profile's tool rules"
	case holdByAutonomy:
		return "this run's autonomy level (L1)"
	case holdByInnerWalls:
		return "the run policy's harness_inner_walls.approvals"
	case holdByPolicyRules:
		return "the run policy's tool rules"
	}
	return cause
}

// holdImposedBy names the first of the causes that put a background run on the hold lane whatever the person sent: the
// governance profile's tool rules (effectiveToolApprovals), the autonomy level (autonomyDerive), the policy's
// harness_inner_walls (applyInnerWallsHold) or the policy's own tool rules (applyToolPosture). Each test is the one its
// site reads, so it holds when the caller also sent tool_approvals=hold. The policy's two count only where an admin
// wrote them (governanceAuthored): the run's policy must carry them, and so must the ceiling, the stored or default
// policy the run started from, or an agent rule that binds the run. An agent rule that carries the hold is named
// ahead of the ceiling and the stored policy (agentRulesHoldCause), since its sentence names the agent whose rules to
// change. "" when none holds: the hold, if any, is the person's own (tool_approvals=hold, their own tool rules, or
// rules in their inline_policy, New Run edits, walls or wall preset). spec is the fold's, before the person's rules
// are compiled into it (applyHarnessToolRules). A queued run reads the ceiling of its start, so a hold the profile
// derived when it was queued is the person's own at start if the profile no longer holds.
func holdImposedBy(req createRunRequest, spec types.RunPolicySpec, ceiling governanceCeiling, source policySourceRecord, level types.AutonomyLevel) string {
	authored := governanceAuthored(ceiling, source)
	byRule := agentRulesHoldCause(req, spec, source)
	switch {
	case profileHoldsTools(req, ceiling):
		return holdByProfile
	case levelHoldsTools(level, requestIsInteractive(req)) && !isAdoptedRun(req):
		return holdByAutonomy
	case byRule != "":
		return byRule
	case innerWallsHoldTools(req, spec) && slices.ContainsFunc(authored, innerWallsInWardyn):
		return holdByInnerWalls
	case toolLaneEligible(req) && policyRulesHoldTools(spec) && slices.ContainsFunc(authored, policyRulesHoldTools):
		return holdByPolicyRules
	}
	return ""
}

// agentRulesHoldCause is holdImposedBy's inner-walls and tool-rules tests with an agent rule as the authored spec: the
// cause naming the first rule that binds the run and carries its hold, in the order agentRulesRunStep met them, or "".
func agentRulesHoldCause(req createRunRequest, spec types.RunPolicySpec, source policySourceRecord) string {
	walls := innerWallsHoldTools(req, spec)
	rules := toolLaneEligible(req) && policyRulesHoldTools(spec)
	for _, rule := range source.agentRulesHold {
		held := agentRulesHoldSpec(rule)
		if walls && innerWallsInWardyn(held) || rules && policyRulesHoldTools(held) {
			return holdByAgentRules(rule.Harness)
		}
	}
	return ""
}

// governanceAuthored is the policy an admin wrote for a run: its governance ceiling (the profile's, or the deployment
// default for a person in none), and the stored policy, profile default or deployment default it started from, as
// policySourceRecord holds it before any overlay or card edit, and the rules of each agent the run includes
// (agentRulesRunStep), whatever its policy. Only an operator writes a stored policy (handleCreatePolicy,
// handleUpdatePolicy), and only a security admin an agent's rules (handlePutAgentRules). An inline_policy is the
// person's own.
func governanceAuthored(ceiling governanceCeiling, source policySourceRecord) []types.RunPolicySpec {
	authored := []types.RunPolicySpec{ceiling.Spec}
	for _, rule := range source.agentRulesHold {
		authored = append(authored, agentRulesHoldSpec(rule))
	}
	switch source.Kind {
	case policyKindStored, policyKindDefault, policyKindUnit:
		authored = append(authored, source.Spec)
	}
	return authored
}

// imposedHoldUndelivered is the one decision dispatch (agentPolicyFor) and the create door (managedSettingsRefusal) make
// about an imposed hold: Claude Code's document on the hold lane, for a hold holdImposedBy named, on a runner whose
// managedFilesGap reason is set (it does not deliver the file, or cannot vouch for it).
func imposedHoldUndelivered(imposed string, hold bool, harness, gap string) bool {
	return imposed != "" && hold && harness == claudeCodeHarness && gap != ""
}

// imposedHoldRefusal is the sentence both refuse with: the cause, the runner's gap, and what to change.
func imposedHoldRefusal(imposed, gap string) agentPolicyRefusal {
	cause := holdCausePhrase(imposed)
	return agentPolicyRefusal(fmt.Sprintf("This run was not launched: its tool calls wait for a Wardyn approval because of %s, "+
		"and Claude Code needs its managed settings for that, which this runner cannot deliver or vouch for: %s. "+
		"Launch it on a runner that delivers managed files, such as Docker or Kubernetes, or ask an admin to change %s.", cause, gap, cause))
}

// managedSettingsRun is what the 201's warning reads of a run: the create
// fold's outputs, plus the dispatch ceiling's guardrail-locks term.
type managedSettingsRun struct {
	req       *createRunRequest
	ceiling   governanceCeiling // the fold's, which holdImposedBy reads
	source    policySourceRecord
	spec      types.RunPolicySpec
	harnesses []types.RunHarness
	level     types.AutonomyLevel
	locked    bool
	class     types.ConfinementClass
	place     runPlacement
	comps     runComponents
}

// managedSettingsUndeliveredWarning is the 201's half of delivered:false: the same fact the run.agent_policy.write row
// records, said where the person launching the run reads it. None when the run generates no file or the row will say
// delivered, none for an exec run (no agent process to say it about), and none for a run dispatch refuses (agentPolicyFor:
// its attended tool rules need a runner that vouches for them), which fails with its own hint. A Capabilities error says
// nothing here: dispatch fails that run with the reason.
// It reads what dispatch reads: the document agentPolicyDocument picks for the harness set and the attended tool rules,
// and the capabilities of the runner the run is bound to. bound is the run's row; nil is a run waiting for a slot, whose
// runner is not chosen yet, so the warning stands only when every runner it could be bound to has the same gap. The run is
// read once the gate may have derived its hold and the tool lane has settled, through requestIsInteractive, so a task-less
// run takes the same lane here as at launch.
// A hold governance or the run's policy imposed says nothing here: create refuses it (managedSettingsRefusal), and
// a run waiting for a slot is refused at dispatch.
func (s *Server) managedSettingsUndeliveredWarning(ctx context.Context, f managedSettingsRun, bound *types.AgentRun) []string {
	doc, hold, reason, ok := s.managedSettingsGap(ctx, f, bound)
	if !ok || imposedHoldUndelivered(holdImposedBy(*f.req, f.spec, f.ceiling, f.source, f.level), hold, doc.harness, reason) {
		return nil
	}
	return []string{fmt.Sprintf(
		"%s's managed settings for %s are not delivered: %s, so this run's agent runs under its launch flags alone and a repository's own settings can let it run tools without asking",
		autonomyAgentLabel(doc.harness), agentPolicyBasis(f.level, hold, f.locked), reason)}
}

// managedSettingsRefusal is agentPolicyFor's imposed-hold refusal said by a door that knows the runner the run lands
// on (bound, as managedSettingsUndeliveredWarning reads it), before the run is answered: nil when dispatch would not
// refuse it, or when nothing could be read.
func (s *Server) managedSettingsRefusal(ctx context.Context, f managedSettingsRun, bound *types.AgentRun) *runRefusal {
	doc, hold, reason, ok := s.managedSettingsGap(ctx, f, bound)
	imposed := holdImposedBy(*f.req, f.spec, f.ceiling, f.source, f.level)
	if !ok || !imposedHoldUndelivered(imposed, hold, doc.harness, reason) {
		return nil
	}
	return runError(http.StatusUnprocessableEntity, reasonManagedSettingsUndelivered, string(imposedHoldRefusal(imposed, reason)))
}

// managedSettingsGap is what the create doors read of a run's managed settings: the document agentPolicyDocument picks,
// whether the run is on the hold lane, and the gap of the runner it lands on (placementManagedFilesGap). ok is false
// when there is nothing to say: an exec run, no document, no gap, a run dispatch refuses over its attended tool rules,
// or capabilities that could not be read.
func (s *Server) managedSettingsGap(ctx context.Context, f managedSettingsRun, bound *types.AgentRun) (doc agentPolicyDoc, hold bool, reason string, ok bool) {
	req := f.req
	if req.TaskMode == "exec" {
		return agentPolicyDoc{}, false, "", false
	}
	interactive := requestIsInteractive(*req)
	hold = holdLane(interactive, req.ToolApprovals, req.TaskMode)
	spec, harnessRules := applyHarnessToolRules(f.spec, req.Tools, toolLaneDefault(*req))
	attended := dispatchParams{Interactive: interactive, Policy: spec, HarnessToolRules: harnessRules, Components: f.comps.dispatch()}.attendedToolRules()
	doc, err := agentPolicyDocument(req.Agent, f.level, f.harnesses, hold, f.locked, attended)
	if err != nil || !doc.ok {
		return agentPolicyDoc{}, false, "", false
	}
	reason, ok = s.placementManagedFilesGap(ctx, f, bound)
	if !ok || reason == "" || doc.toolRules > 0 {
		return agentPolicyDoc{}, false, "", false
	}
	return doc, hold, reason, true
}

// placementManagedFilesGap is managedFilesGap for the runner a run lands on:
// its bound runner's, or the deployment's executor, as agentPolicyFor reads
// them. A run with no bound row answers for each runner it could be bound to
// and says nothing unless they agree. ok is false when nothing could be read.
func (s *Server) placementManagedFilesGap(ctx context.Context, f managedSettingsRun, bound *types.AgentRun) (reason string, ok bool) {
	if bound != nil {
		if bound.RunnerID == nil && s.cfg.Runner == nil {
			return "", false
		}
		caps, err := s.runCapabilities(ctx, *bound)
		if err != nil {
			return "", false
		}
		reason, _ = managedFilesGap(caps, f.class)
		return reason, true
	}
	targets := f.place.able(f.class)
	var deliverable bool
	for i, t := range targets {
		if t.runnerID == nil && s.cfg.Runner == nil {
			return "", false
		}
		caps, err := s.runCapabilities(ctx, types.AgentRun{RunnerID: t.runnerID})
		if err != nil {
			return "", false
		}
		r, d := managedFilesGap(caps, f.class)
		// The sentence names a driver, which differs per runner, so the runners
		// agree when they share the kind of gap; the first one's words stand.
		if i > 0 && (d != deliverable || (r == "") != (reason == "")) {
			return "", false
		}
		if i == 0 {
			reason, deliverable = r, d
		}
	}
	return reason, len(targets) > 0
}

// auditAgentPolicy records run.agent_policy.write once the agent's container exists,
// so `delivered` is the driver's answer rather than dispatch's intent: the
// driver refuses the run outright when it cannot place the file root-owned
// (the Docker driver's image USER and /etc checks), so a container that exists
// with the file on its spec is a container that has it. That is after
// CreateSandbox on most runners, and after the agent's Exec on an exec-less
// one (runAgentPolicy.execLess).
//
// SILENT for a run with no agent-side layer, which is the ordinary case: an
// unrestricted or unbound level, and every agent but claude-code. A row saying
// "no file, and there was never going to be one" would put a governance event
// on every run on every deployment that has authored no rubric.
func (s *Server) auditAgentPolicy(ctx context.Context, run types.AgentRun, p runAgentPolicy, spec runner.SandboxSpec) {
	if p.path == "" {
		return
	}
	delivered := false
	for _, f := range spec.ManagedFiles {
		if f.Path == p.path && p.withheld == "" {
			delivered = true
		}
	}
	data := map[string]any{
		"agent": run.Agent,
		"level": string(run.AutonomyLevel),
		"path":  p.path,
		// The size, not the content: the document is not a secret, but a
		// governance row that carries a file body invites the next one to.
		// Enough to tell the documents apart in a trail (L0 and L1 share their
		// bytes; `level` separates them).
		"bytes":     p.bytes,
		"delivered": delivered,
	}
	if p.locked {
		data["variant"] = "l2_locked"
	}
	if p.toolRules > 0 {
		// On every interactive run whose tool rules the document carries: what
		// says why a run with no level, or L3, has one.
		data["tool_rules"] = p.toolRules
	}
	if p.hold {
		// On every hold-lane run: what says why a run with no level, or an
		// L2/L3 one, got the gated document.
		data["tool_approvals"] = "hold"
	}
	if !delivered {
		reason := p.withheld
		if reason == "" {
			reason = "the sandbox spec did not carry the file"
		}
		data["reason"] = reason
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.agent_policy.write",
		run.ID.String(), "success", mustJSON(data)))
}

// distinctToolNames counts the tools rules name, "*" aside.
func distinctToolNames(rules []types.ToolRule) int {
	var names []string
	for _, r := range rules {
		if r.Tool != "*" {
			names = append(names, r.Tool)
		}
	}
	slices.Sort(names)
	return len(slices.Compact(names))
}
