// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// resolveRunAutonomy is THE autonomy gate (0.8 #97): one function called from both doors (stepAutonomy, after
// stepConfinement, for create and preflight), so the level Review shows is the level launch enforces
// (TestPreflightMirrorsLaunchGates). Both fold the SAME inputs through the pure composer.AutonomyPostureOf /
// FoldAutonomy; only the door-specific parts (403s, derived field, 201 warnings) live here. It MUTATES
// req.ToolApprovals before createRunAuditData reads the request and dispatchParams is built, or the audit row
// and sandbox env would say `auto` while the resolution said `hold`. It returns ok=false once it has written
// its own 403 (`governance_unit`, or `component_autonomy` when the cap on self-defined components alone bound
// the level) or its own 500 when site config could not be read. It also returns the site-config snapshot the
// SCM-host lane was graded from, which launch hands to unionRunEgress: one read, so an edit between two reads
// cannot grade a run `sealed` and dispatch it to a forge. modelCred, comps (zero value caps nothing) and
// baseline are the door's ONE resolution each; a second read could disagree.
func (s *Server) resolveRunAutonomy(w http.ResponseWriter, r *http.Request, req *createRunRequest,
	spec types.RunPolicySpec, wsRefs []types.Workspace, enforced types.ConfinementClass,
	ceiling governanceCeiling, modelCred modelCredentialFacts, comps runComponents, baseline composer.Baseline,
) (types.AutonomyResolution, []string, types.SiteConfig, adoEntraGrade, bedrockCredGrade, bool) {
	// Read for EVERY run that declares a repo, bound or not, because launch
	// dispatches from this snapshot whether or not a rubric graded it. Fail
	// closed, as admitRepoSources and siteConfigForLaneVeto do on the same
	// read: a posture graded on a site config nobody could read is a guess.
	scmSite, err := s.scmLaneSiteConfig(r.Context(), spec, req.Repo)
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return types.AutonomyResolution{}, nil, types.SiteConfig{}, adoEntraUngraded(), bedrockCredUngraded(), false
	}
	// No profile, or a profile with no rubric, and no org cap: the zero value
	// and no bound. An UNASSIGNED member — and every operator — is byte-for-byte
	// what they were before this gate existed, the same absent-row rule every
	// other GovernanceLimits field follows. Nothing below runs. The one sentence
	// that still applies is the managed-settings one: a hold run gets its file
	// at no level too (#358).
	capLevel := componentAutonomyCap(comps)
	rubric := ceiling.Unit != nil && ceiling.Limits.AutonomyRubric != nil
	if !rubric && capLevel == "" {
		// adoEntraUngraded: nothing capped this run, so dispatch has no grade to
		// be held to and resolves the lane exactly as it always did.
		return types.AutonomyResolution{}, nil, scmSite, adoEntraUngraded(), bedrockCredUngraded(), true
	}
	// THE PER-PERSON AZURE DEVOPS LANE, resolved ONCE here and used twice: the
	// posture is graded on it, and the frozen answer travels to dispatch on the
	// ceiling so the credential can only be authored for what was graded. One
	// resolve, two consumers, for the same reason the site-config snapshot is
	// read once — a gate and an author that resolved it separately could
	// disagree, and an admin's edit between them is exactly how they would.
	//
	// The SAME inputs dispatch resolves it from: the workspace repositories and
	// the run's own repo (dispatch's ADOLaneRepo is this request's Repo), for
	// adoLaneOwnerOf — the creator create records, and nobody for an operator
	// token, local mode or a service identity, which hold no connection.
	adoRun, adoOn := resolveADOEntraRun(scmSite, spec.WorkspaceRepos, req.Repo, adoLaneOwnerOf(r))
	grade := adoEntraGradedAs(adoRun, adoOn)
	bedrock := bedrockCredGradedAs(modelCred)
	posture := composer.AutonomyPostureOf(autonomyPostureSpec(spec, wsRefs, req.Repo, scmSite, grade, bedrock, ceiling.Spec.AllowedDomains), enforced, baseline)
	posture.CustomComponent = comps.selfDefined > 0 // selects the rubric's self_defined_component field
	var level types.AutonomyLevel
	var boundBy []string
	if rubric {
		level, boundBy = composer.FoldAutonomy(*ceiling.Limits.AutonomyRubric, posture)
	} else {
		// The org cap alone, with no rubric: the level does not depend on the
		// posture, so nothing graded here can be escaped at dispatch and there is
		// no grade to hold dispatch to — the no-profile answer above, kept. The
		// posture is still recorded, so the audit row says what reach was capped.
		grade, bedrock = adoEntraUngraded(), bedrockCredUngraded()
	}
	level, boundBy, src := s.foldComponentCap(r.Context(), ceiling, level, boundBy, capLevel)
	res := types.AutonomyResolution{Level: level, Posture: posture, BoundBy: boundBy}
	// An all-unset rubric — or one that leaves this posture's three fields
	// unset — caps nothing, identically to a nil rubric (AutonomyRubric's own
	// doc). The posture still travels, so the audit row and Review record what
	// was graded even when nothing bound it.
	if level == "" {
		return res, nil, scmSite, grade, bedrock, true
	}
	warnings, ok := s.autonomyLadder(w, r, req, level, autonomyBoundList(boundBy, grade, bedrock), src)
	return res, warnings, scmSite, grade, bedrock, ok
}

// autonomyLadder enforces a resolved level on the request: the refusals, then
// autonomyDerive's L1 half. Split from resolveRunAutonomy so that one owns the
// inputs (the snapshot, the posture, the fold) and this one owns the decisions.
//
// `bound` arrives rendered ONCE (autonomyBoundList), so the refusals and the
// derived-hold warning cannot drift into naming different causes for one
// resolution. `src` is who decided the level: the sentences name it, and the
// refusals carry its reason and its policy (foldComponentCap).
func (s *Server) autonomyLadder(w http.ResponseWriter, r *http.Request, req *createRunRequest,
	level types.AutonomyLevel, bound string, src autonomySource,
) ([]string, bool) {
	// requestIsInteractive, never req.Interactive: a request with no task
	// coerces to interactive inside decodeAndValidateCreateRun, and preflight
	// never runs that coercion at all — so the raw field would refuse runs that
	// are in fact interactive, and would refuse them on one door only.
	interactive := requestIsInteractive(*req)
	// The ladder, expressed as the LOWEST level that permits each capability
	// rather than one arm per rung. Separate arms are how a hole gets shipped:
	// L0 is the most supervised rung, so anything L1 refuses it must refuse
	// too, and two independently written arms drift the moment one grows a case.
	//
	//	task_mode=exec    L3   the door that routes around every other gate
	//	shell boot seed   L3   exec's reach, arriving through an interactive run
	//	seed_auto_tools   L2   the pre-attach span runs before any human is at the pane
	//	non-interactive   L1   unattended at all
	if level.Rank() < types.AutonomyL3.Rank() && req.TaskMode == "exec" {
		s.refuse(w, r, authz.Deny(src.reason, "runs.task_mode", fmt.Sprintf(
			"`task_mode=exec` is not allowed by %s at this run's posture: it permits autonomy level %s (bound by %s), "+
				"and an exec run carries no agent and no tool approvals, so nothing supervises it. Launch with an agent instead.",
			src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
		return nil, false
	}
	// An adopted pod ranks with exec too: it runs what its image runs, in a pod the platform made,
	// with no agent and no tool approvals, so no rung below L3 can supervise it.
	if s.refuseAdoptedBelowL3(w, r, req, level, bound, src) {
		return nil, false
	}
	// The shell boot seed ranks WITH exec, not with seed_auto_tools, because it
	// does what exec does: with interactive_start unset or `shell`, the image
	// runs the task as `bash -lc` at sandbox boot, as the agent user, before
	// anyone attaches — no agent, no tool approvals. Ranked any lower, a rung
	// that refuses `task_mode=exec` would hand the same command to anyone who
	// added `"interactive": true`, and the exec row above would be decoration.
	// The agent form (`claude "$seed"`) is left alone: it parks its own
	// approval prompt until a human joins, unless seed_auto_tools says otherwise.
	if level.Rank() < types.AutonomyL3.Rank() && req.InteractiveStart != "agent" && interactiveBootSeed(interactive, req.Task) != "" {
		s.refuse(w, r, authz.Deny(src.reason, "runs.interactive_start", fmt.Sprintf(
			"a startup command is not allowed by %s at this run's posture: it permits autonomy level %s (bound by %s), "+
				"and with `interactive_start` unset or `shell` an interactive run's task runs as a shell command at sandbox boot, before anyone attaches — "+
				"what `task_mode=exec` does. Launch with `interactive_start=agent` to hand the task to the agent as its first prompt, or without a task.",
			src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
		return nil, false
	}
	if level.Rank() < types.AutonomyL2.Rank() && req.SeedAutoTools {
		s.refuse(w, r, authz.Deny(src.reason, "runs.seed_auto_tools", fmt.Sprintf(
			"`seed_auto_tools` is not allowed by %s at this run's posture: it permits autonomy level %s (bound by %s), "+
				"and the pre-attach seed runs before any human is at the pane. Launch without it.",
			src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
		return nil, false
	}
	if level.Rank() < types.AutonomyL1.Rank() && !interactive {
		s.refuse(w, r, authz.Deny(src.reason, "runs.interactive", fmt.Sprintf(
			"unattended runs are not allowed by %s at this run's posture: it permits autonomy level %s (bound by %s), "+
				"which requires a human at the pane. Launch with `--interactive`, or narrow the run's egress, secrets or confinement.",
			src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
		return nil, false
	}
	return s.autonomyDerive(w, r, req, level, bound, src, interactive)
}

// refuseAdoptedBelowL3 answers a 403 for an adopted workload at a rung below L3 and reports whether it did.
func (s *Server) refuseAdoptedBelowL3(w http.ResponseWriter, r *http.Request, req *createRunRequest,
	level types.AutonomyLevel, bound string, src autonomySource,
) bool {
	if level.Rank() >= types.AutonomyL3.Rank() || !isAdoptedRun(*req) {
		return false
	}
	s.refuse(w, r, authz.Deny(src.reason, "runs.workload", fmt.Sprintf(
		"an adopted workload is not allowed by %s at this run's posture: it permits autonomy level %s (bound by %s), "+
			"and an adopted pod runs what its image runs, with no agent and no tool approvals, so nothing supervises it. Launch with an agent instead.",
		src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
	return true
}

// autonomyDerive is the gate's L1 half — the rung that PERMITS an unattended
// run but not an unsupervised one — plus the one warning that is true at every
// rung. Split from the refusals above so each function holds one decision (and
// so autonomyLadder stays under the complexity gate).
//
// Returns ok=false once it has written its 403, and otherwise the 201
// warnings. `bound` arrives already rendered (autonomyBoundList) so this half
// and autonomyLadder's refusals name the same causes by construction.
func (s *Server) autonomyDerive(w http.ResponseWriter, r *http.Request, req *createRunRequest,
	level types.AutonomyLevel, bound string, src autonomySource, interactive bool,
) ([]string, bool) {
	// An adopted run has no agent and no tool approvals to derive or warn about, and autonomyLadder
	// refuses it below L3 before this runs. Return early so no hold or warning can be written for it.
	if isAdoptedRun(*req) {
		return nil, true
	}
	var warnings []string
	// One honest sentence, whatever the rung: an agent with no hold lane has no
	// in-sandbox half at all, so the level is enforced at this door and at the
	// proxy and by nothing inside the container. Skipped for an exec run, which
	// has no agent process to say it about (and may legitimately name no agent).
	// Every agent a run with several agents starts is told about, and held to the level, as its own run would be.
	agents := taskAgents(*req)
	for _, agent := range agents {
		if req.TaskMode != "exec" && !agentHasHoldLane(agent) {
			warnings = append(warnings, fmt.Sprintf(
				"%s has no Wardyn tool-approval lane: autonomy level %s is enforced at launch and by the proxy, and nothing inside the sandbox gates this agent's tool calls",
				autonomyAgentLabel(agent), level))
		}
	}
	// Derivation is NON-INTERACTIVE ONLY, for the structural reason
	// effectiveToolApprovals states: applyDispatchModeEnv writes
	// WARDYN_TOOL_APPROVALS when !interactive alone, and an interactive run
	// REFUSES an explicit hold (interactiveToolApprovalsError), so deriving one
	// on that lane would answer 201 while delivering none of the supervision.
	if !levelHoldsTools(level, interactive) {
		return warnings, true
	}
	// Scoped to exactly the case where the hold WOULD be derived: an agent with
	// no external tool-approval contract cannot honour it, so a derived hold
	// there ships the unsupervised run the explicit-hold 400 already rejects —
	// the same contradiction, arriving through a field the caller never set.
	if i := slices.IndexFunc(agents, func(a string) bool { return !agentHasHoldLane(a) }); i >= 0 {
		s.refuse(w, r, authz.Deny(src.reason, "runs.agent", fmt.Sprintf(
			"%s is not supported under %s at this run's posture: it permits autonomy level %s (bound by %s), which routes an "+
				"unattended run's tool calls to a Wardyn approval, and this agent has no external tool-approval contract. Launch a different agent, or launch interactively.",
			autonomyAgentLabel(agents[i]), src.phrase, level, bound)).WithPolicy(src.policy).OnKnob(src.knob))
		return nil, false
	}
	if req.ToolApprovals == "hold" {
		return warnings, true // already what the caller asked for: nothing was derived, so there is nothing to report
	}
	req.ToolApprovals = "hold"
	return append(warnings, fmt.Sprintf(
		"tool_approvals was set to hold: %s permits autonomy level %s for this run's posture (bound by %s), "+
			"so this run's tool calls wait for your approval instead of running unsupervised",
		src.phrase, level, bound)), true
}

// levelHoldsTools is autonomyDerive's test, which holdImposedBy reads too: at L1 an unattended run's tool calls wait
// for a Wardyn approval, whatever the caller sent.
func levelHoldsTools(level types.AutonomyLevel, interactive bool) bool {
	return level == types.AutonomyL1 && !interactive
}

// autonomyBoundList renders the tied causes into the clause every refusal and the derived-hold warning
// carry: "egress_open", "egress_open and secrets_powerful", "egress_open, secrets_powerful and confinement_cc1".
// EVERY cause, never the first: a member reads this to learn what to narrow and an admin which rubric row to
// edit, and with a tie raising egress_open alone does not move the level. The order is FoldAutonomy's fixed
// field order, so Review and launch read the same sentence. The empty case is UNREACHABLE
// (resolveRunAutonomy returns before the ladder when nothing bound the level) and degrades to a readable
// phrase.
func autonomyBoundList(boundBy []string, ado adoEntraGrade, bedrock bedrockCredGrade) string {
	var list string
	switch len(boundBy) {
	case 0:
		list = "its rubric"
	case 1:
		list = boundBy[0]
	default:
		list = strings.Join(boundBy[:len(boundBy)-1], ", ") + " and " + boundBy[len(boundBy)-1]
	}
	return list + autonomyPowerfulSecretCause(boundBy, ado) + bedrockPowerfulSecretCause(boundBy, bedrock)
}

// autonomyPowerfulSecretCause names the per-person Azure DevOps credential when it is why the secrets axis
// graded POWERFUL, and returns "" otherwise. The member's request declared no secret on this lane (the
// credential is authored at dispatch from a provider row and their sign-in), so "narrow the run's secrets"
// named nothing actionable; this clause is the missing noun.
// It rides INSIDE autonomyBoundList's one rendering, the frozen-string rule `bound` follows: four call sites
// interpolate that value, and a cause spelled at three of them drifts at the fourth. It says "a" cause, not
// "the" cause: an ssh_key or env_secret grant on the same run also grades powerful. `secrets_powerful` is the
// rubric's own wire name (composer/autonomy.go).
func autonomyPowerfulSecretCause(boundBy []string, ado adoEntraGrade) string {
	if ado.org == "" || !slices.Contains(boundBy, "secrets_powerful") {
		return ""
	}
	return fmt.Sprintf(" — this run reaches Azure DevOps organisation %q through your own sign-in, "+
		"and that credential is graded a powerful secret", ado.org)
}

// agentHasHoldLane reports whether an agent can actually honour tool_approvals=hold, i.e. whether the image's
// launcher has the agent-side half (agent-run's hold branch runs claude under `--permission-mode manual` with
// wardyn-toolgate as the permission prompt tool; see applyDispatchModeEnv, runs_dispatch_mounts.go).
// An ALLOWLIST, not a codex-cli denylist, and the direction is the whole safety: a BYOA image or a
// WARDYN_AGENT_IMAGES-only custom agent has no Wardyn launcher, so a denylist would derive a hold into a
// sandbox that ignores it, the "field accepted and thrown away" failure interactiveToolApprovalsError
// refuses. The hard-coded 400 in decodeAndValidateCreateRun spells the same fact for the one agent a caller
// can name today.
func agentHasHoldLane(agent string) bool {
	return agent == "claude-code"
}

// autonomyAgentLabel names an agent in a refusal or a warning. An empty agent
// is a BYOA run — an image and no harness — and "" reads as a missing word.
func autonomyAgentLabel(agent string) string {
	if agent == "" {
		return "This run's image"
	}
	return "Agent " + agent
}

// autonomyPostureSpec returns the spec the posture is graded on: the FOLDED spec widened by every egress lane
// unionRunEgress adds. The widening makes the two doors agree: launch's unionRunEgress runs AFTER the create
// audit row (its spec at the gate is pre-union) while preflight, with no run id, unions the workspace lanes
// first, so grading each door as it stands would read an enterprise-forge host "sealed" at launch and "open"
// on Review. Here it is a no-op on preflight's spec and set-identical on launch's.
// Inputs: workspace registries and clone hosts; site-config SCM hosts whenever specDeclaresRepo (a
// github_token, git_pat or ssh_key grant counts, as in launch's declaresRepo); a git_pat's Azure DevOps
// bundle and an ssh_key's SSH-over-443 endpoint via grantLaneEgress, which persistRunGrants shares; and the
// two CREDENTIAL lanes written at dispatch, PER-PERSON AZURE DEVOPS (unionADOEntraLane) and the Bedrock MODEL
// credential (unionBedrockCredential), which the secrets axis must see at create or the level freezes a rung
// too high. Graded BEFORE the launch-only drops (the provider row's per-host veto, codex-cli's missing SSH
// lane): the graded allowlist is a superset of unionRunEgress's. It works on a copy with both domain slices cloned.
func autonomyPostureSpec(spec types.RunPolicySpec, wsRefs []types.Workspace, legacyRepo string,
	scmSite types.SiteConfig, ado adoEntraGrade, bedrock bedrockCredGrade, trusted []string,
) types.RunPolicySpec {
	out := spec
	out.AllowedDomains = slices.Clone(spec.AllowedDomains)
	out.DeniedDomains = slices.Clone(spec.DeniedDomains)
	unionWorkspaceEgress(&out, wsRefs)
	for _, ws := range wsRefs {
		kept, _ := runSelectedCloneEgress(ws, runRepoLocators(spec, legacyRepo), trusted)
		unionAllowedDomains(&out, kept)
	}
	// A run that declares no repo at all inherits no SCM lane at launch and
	// must inherit none here either, or a sealed local-dir run would grade
	// open on hosts it can never reach.
	if specDeclaresRepo(spec, legacyRepo) {
		unionSiteConfigScmHosts(&out, scmSite)
	}
	for _, g := range spec.EligibleGrants {
		unionAllowedDomains(&out, grantLaneEgress(g))
	}
	unionADOEntraLane(&out, spec, ado)
	unionBedrockCredential(&out, bedrock)
	// KNOWN RESIDUAL (#518): the resident ~/.claude subscription mount and the Wardyn-managed setup-token lane
	// are NOT folded in here, so a run that dispatches on either grades `secrets=none` on this axis rather than
	// `secrets=baseline`, unlike every OTHER model credential above. Left as a documented gap rather than a third
	// union (a baseline api_key to api.anthropic.com next to unionBedrockCredential): both lanes are the
	// OPERATOR's single shared credential today, and per-person credentials are when this posture must see WHOSE
	// credential a run gets; a placeholder grant now would be redone under that shape. autonomyPostureSpec's own
	// doc explains the pattern this gap should eventually follow.
	return out
}

// unionADOEntraLane folds the per-person Azure DevOps lane into the spec the posture is graded on: the
// api_key grants dispatch will write for it and the egress they ride on.
// The lane is AUTHORED at dispatch (authorADOEntraLane, runs_dispatch.go), after this gate froze the level,
// so without this fold the secrets axis reads a run that will hold a person's Entra bearer as `none`, and a
// rubric whose secrets_powerful row binds caps it at the wrong rung on BOTH doors (the parity test cannot see
// it). The lane arrives ALREADY RESOLVED (adoEntraGrade) from resolveADOEntraRun, dispatch's OWN predicate, on
// the identical inputs dispatch passes: the one site-config snapshot, the spec's workspace repositories
// (repoLocatorsOf; the legacy free-text repo is deliberately NOT added, since dispatch does not see it and a
// second organisation makes resolveADOEntraRun decline, grading LESS than dispatch authors) and the caller's
// subject. Dispatch is held to that same value, so grade and credential cannot be about different rows.
// Graded whenever the lane RESOLVES, not when it is finally authored: the dispatch-time refusals in front of
// it (token mode, capabilities, per-run CA) fail the run closed, while the reverse would exceed the cap.
func unionADOEntraLane(out *types.RunPolicySpec, spec types.RunPolicySpec, ado adoEntraGrade) {
	if ado.org == "" {
		return
	}
	out.EligibleGrants = append(slices.Clone(spec.EligibleGrants), adoEntraPostureGrants(ado.org, ado.tokenMode)...)
	unionAllowedDomains(out, adoEntraEgressEntries(ado.org))
}

// adoEntraPostureGrants are the grants createADOEntraGrants writes for one
// organisation, in the shape the secrets axis reads: one api_key per host in
// adoEntraHosts, authored from the same helper so the two cannot drift about
// which hosts the credential rides to.
//
// The dispatch-time snapshot is the one field left off. It is the immutable
// record of the provider row the credential was minted against, and nothing
// about it exists yet at create — nor is it graded: apiKeyToNonBaselineHost
// reads the host and the kind, and `dev.azure.com` is outside
// composer.safeBaselineDomains, which is what makes this lane POWERFUL.
func adoEntraPostureGrants(org string, mode types.ADOTokenMode) []types.GrantSpec {
	hosts := adoEntraHosts(org)
	out := make([]types.GrantSpec, 0, len(hosts))
	for _, host := range hosts {
		out = append(out, types.GrantSpec{Kind: types.GrantAPIKey, TTLSeconds: adoEntraGrantTTLSeconds,
			Scope: mustJSON(map[string]any{
				"host": host, "header": adoEntraInjectHeader, "format": adoInjectFormat(mode),
				"secret_name": types.ADOEntraAccessTokenSecret, "require_tls": true,
			})})
	}
	return out
}

// specDeclaresRepo is unionRunEgress's `declaresRepo` computed from the spec
// alone: a workspace repo, the legacy free-text `repo` field, or any grant of a
// kind that opens a git credential lane. Launch's own test reads grantWiring,
// which exists only after persistRunGrants has applied the provider-lane veto;
// this one counts the grant before the veto, so it is true whenever launch's
// is and possibly when a veto later makes launch's false.
func specDeclaresRepo(spec types.RunPolicySpec, legacyRepo string) bool {
	if len(spec.WorkspaceRepos) > 0 || strings.TrimSpace(legacyRepo) != "" {
		return true
	}
	return slices.ContainsFunc(spec.EligibleGrants, func(g types.GrantSpec) bool {
		switch g.Kind {
		case types.GrantGitHubToken, types.GrantGitPAT, types.GrantSSHKey:
			return true
		}
		return false
	})
}

// scmLaneSiteConfig is the one site-config read the SCM-host lane is decided
// from, per request (see resolveRunAutonomy for why one). Skipped — a zero
// value, no store round trip — when the spec declares no repo, since neither
// the posture nor unionRunEgress unions the lane then; specDeclaresRepo is a
// superset of launch's test, so every run launch unions the lane for was read.
func (s *Server) scmLaneSiteConfig(ctx context.Context, spec types.RunPolicySpec, legacyRepo string) (types.SiteConfig, error) {
	if s.cfg.Store == nil || !specDeclaresRepo(spec, legacyRepo) {
		return types.SiteConfig{}, nil
	}
	return s.cfg.Store.GetSiteConfig(ctx)
}
