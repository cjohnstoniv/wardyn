// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runUnattended reports whether nobody drives the run and its policy has review paths: the one case a
// push held for review is refused instead. It is a function to keep dispatchRun under its complexity limit.
func runUnattended(p dispatchParams, policy types.RunPolicySpec) bool {
	return !p.Interactive && pushReviewRules(policy, p.PushRuleSets)
}

// dispatchRun launches the sandbox via the runner and advances run state. On any
// failure it marks the run FAILED and audits — but never returns the failure to
// the create caller (the run row exists and is queryable). p.RunToken is passed
// to the proxy sidecar via ProxyConfig (verifiable, not a usable secret).
// p.Image is the resolved sandbox OCI image (convention image or a devcontainer
// build result). p.FirstGitHubGrantID, when non-nil, is surfaced in sandbox env
// as WARDYN_GITHUB_GRANT_ID so the git-credential helper can request the token
// via the proxy's local mint route without holding the run token directly.
//
// After Exec starts the agent, dispatchRun launches a DETACHED completion watcher
// goroutine (see startCompletionWatcher): it blocks on Runner.Wait(ref) and,
// when the agent process exits, transitions the run to COMPLETED (exit 0) or
// FAILED (non-zero) and tears the sandbox down — but only if the run is still
// RUNNING, so a concurrent kill/stop is never clobbered.
//
// Interactive mode: when p.Interactive is true, dispatchRun does CreateSandbox +
// set RUNNING but SKIPS the agent Exec entirely (no `claude -p`) and does NOT
// start the completion watcher (there is no agent process to wait on — the
// watcher would otherwise mark the idle run COMPLETED the moment Wait failed).
// The sandbox comes up idle (the container holds open via the TERM-aware idle
// loop, AgentIdleScript / `agent-run --idle`) so a human can `wardyn attach
// <id>` and drive it. A non-interactive run is
// unchanged. Pair an interactive run with a never-reap policy (AutoStopAfterSec
// < 0) or the idle reaper will stop the idle sandbox.
//
// Phase order is the contract: the policy phases below narrow `policy` in
// sequence, and confineGitBrokerEgress runs LAST of the phases that touch the
// ALLOWLIST so nothing above it can re-add a broker-managed host;
// the final seal then meets the result with the outer layers, and
// reassertCeilingDenies runs after the seal (it only adds denies and only
// removes credentials, so it cannot un-confine anything, and it has to sit
// below every WIDENING phase — see its own ordering argument), withholding
// every credential the ceiling or a sealed layer walls off. The ProxyConfig
// snapshot then captures that final policy, and the run.policy.resolve audit
// event discloses it. Keep new phases inside this sequence, in the right place
// — a phase hoisted into a caller silently loses the ordering guarantee.
//
//nolint:funlen // Deliberate: one linear provision → CAS → compensate sequence whose phase ORDER is the security contract (see above). Each phase already lives in its own helper; splitting the sequence would hide the ordering behind a call graph and make it unauditable in one scope. Low branching — passes gocyclo/gocognit, just long.
func (s *Server) dispatchRun(ctx context.Context, run types.AgentRun, ceiling dispatchCeiling, p dispatchParams) {
	ctx, root := withTraceRoot(ctx)
	defer s.endDispatchTraceRoot(context.WithoutCancel(ctx), run, root)
	if !s.dispatchStartable(ctx, &run, ceiling, p) {
		return
	}
	// The start's phases are timed from here (metrics_latency.go).
	dispatchedAt := s.cfg.Now()
	p.modelLimit, p.modelBudget = ceiling.modelLimit, ceiling.modelBudget // from the ceiling alone, whatever the lane passed
	// Only the values a phase below REBINDS get a local alias; everything else is
	// read straight off p (the named-field struct is already self-documenting).
	policy := p.Policy // local copy; the phases below mutate policy.AllowedDomains
	injections := p.Injections
	// The run's runner_resident values, each read where its placeholder is
	// authored; deliverResident hands them to the runner before the create.
	var resident []residentValue

	// Client-disconnect isolation: dispatch is invoked synchronously from the
	// create-run handler, so a client disconnect cancels ctx mid-flight — which would
	// also fail the compensating StopSandbox below on the same dead ctx and orphan a
	// live sandbox. Detach from cancellation (values preserved) so the whole
	// provision → CAS → compensate sequence always completes. The completion watcher
	// already runs on BaseCtx, not ctx.
	ctx = context.WithoutCancel(ctx)
	createCtx, endCreate := s.creates.track(ctx, run.ID) // a kill cancels only the create, below
	defer endCreate()

	// KILL-RACE GUARD (entry): claim PENDING->STARTING conditionally. A
	// POST /runs/{id}/kill landing in the pre-dispatch window (grant writes, the
	// ListRuns scan, a minutes-long devcontainer build) CASes PENDING->KILLED and
	// tears down identity/broker. A blind ->STARTING write here would RESURRECT that
	// killed run: the later STARTING->RUNNING CAS would then apply and the run would
	// boot and execute despite the 202 kill. So if the claim does not apply, the run
	// is no longer PENDING (killed/stopped) — abort without dispatching. Every
	// dispatch caller passes a freshly-created PENDING run.
	if !s.claimDispatch(ctx, run) {
		return
	}

	// The run's masking manifest opens before any value is resolved and completes
	// before the sandbox exists (mask_manifest.go); a resident value needs a runner that holds one.
	if !s.beginValueResolution(ctx, run) {
		return
	}

	// Read the operator-wide site-config ONCE per dispatch. Every consumer below
	// (the gVisor ask and the posture refusal here; artifact redirection and the upstream/corp proxy near ProxyConfig) share
	// this snapshot, so a concurrent admin PUT /api/v1/site-config can never compose
	// a single run from two different snapshots (e.g. new SCM hosts with stale
	// artifact overrides). Store is guaranteed non-nil in dispatch (the run-state
	// CAS transitions below are called unconditionally).
	// ONE retry on a failed read (siteConfigForDispatch): this read decides WHOSE
	// model credential the run may use, and a
	// failed read is refused downstream rather than degraded — correct for an
	// unreadable roster, needlessly harsh for one dropped pool connection.
	// The CC2 gVisor monitoring ask below and the posture check (refuseEgressPosture) take this same snapshot.
	siteCfg, siteCfgErr := s.siteConfigForDispatch(ctx)
	// The host sensor's blind spots (CC3 everywhere, CC2 under the Kubernetes
	// sensor, and every VM), recorded by wardynd itself; see recordSensorBypass.
	guestToken, guestProxyKey := s.guestSensorSecrets(run, siteCfg, siteCfgErr)
	gvisorMonitor := s.gvisorMonitorRequested(run, siteCfg, siteCfgErr)
	s.recordSensorBypass(ctx, run, guestToken != "", gvisorMonitor)

	// Sandbox env: non-secret values only (invariant 1). The run token never
	// appears here — the proxy holds it via ProxyConfig.RunToken and injects it
	// when forwarding internal API calls from inside the sandbox.
	// Per-run proxy sidecar (docker hostname) unless the config overrides it.
	proxyURL := cmp.Or(s.cfg.ProxyURL, "http://wardyn-proxy:3128")
	sandboxEnv := buildBaseSandboxEnv(run, proxyURL, p.Toolchains)
	// The withheld ssh_key / git_pat hosts are NEVER silent: the operator asked for
	// a credential and is not getting it, so say why — same shape as the codex-cli
	// drop (applySSHLaneWarnings, runs_create.go), minus the response warning,
	// which dispatch has no caller to return one to.
	// The never-resident git_pat lane, derived from the deployment's own flag and
	// stamped onto p before the call rather than taken from whatever a lane
	// happened to pass. See PATBroker's field doc for what the caller-supplied
	// version cost: a documented security posture that no code path delivered.
	//
	// Assigning through p rather than a local is what the RC's parameter-object
	// refactor of applyDispatchModeEnv asks for, and it is also the stronger
	// shape: one authoritative write, read by both the env half below and the
	// ProxyConfig half further down, with no second variable to fall out of step.
	p.PATBroker = !s.cfg.DisableGitPATBroker
	// The same ceiling the approval-expiry sweeper actually expires a PENDING
	// approval at, mirrored to a hold-mode run's own sandbox (see the field
	// doc above) — set here rather than by each caller, for the same "one
	// authoritative write" reason PATBroker is.
	p.ApprovalExpiryAfter = approvalExpiryCeiling(s.cfg.ApprovalExpiryAfter)
	// And the same stamp for the grants themselves, for the same reason. A
	// git_pat grant for a BROKERED forge is withheld from the sandbox and audited
	// as withheld (dropBrokeredGrants, below) — but ProxyConfig.PATGrants was
	// built further down from the UNFILTERED p.GitPATGrants, so the /wardyn/git/
	// route still published that very host. Dispatch then answered "which PAT may
	// this run use for this forge?" two ways: withheld on the sandbox half,
	// granted on the proxy half, with nothing in this package closing the gap —
	// only brokeredForgeMintKind's refusal one layer down in the mint handler,
	// which is a guard in another package standing in for a computation that
	// belongs here.
	//
	// Filtering ONCE, through p, is what makes "the git-broker route is its only
	// route to that forge" a property of dispatch rather than of a downstream
	// check: both halves now read the same map. applyDispatchModeEnv still runs
	// the same filter on its own copy — it is idempotent on an already-filtered
	// map, and it keeps that function correct (and pinned) when it is called
	// directly rather than through dispatchRun.
	patKept, droppedPAT := dropBrokeredGrants(p.GitPATGrants, p.GitGrants, brokeredForgeHost)
	p.GitPATGrants = patKept
	// The run's stored grants, read ONCE: the set of every git_pat grant id (see
	// brokeredPATGrantIDs) and each winning grant's scope (dispatchPATGrants) both
	// come from these rows.
	grantRows, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepListRunGrants, err, slog.String("run_id", run.ID.String()))})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: its credential grants could not be read. Launch it again.")
		return
	}
	// The unit's candidate allowlist (governance_egress_candidate.go) is read once, with the grants: a read that
	// fails fails the dispatch, so a run never starts unchecked against a list its unit set.
	candidate, err := s.runEgressCandidate(ctx, run)
	if err != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepReadEgressCandidate, err, slog.String("run_id", run.ID.String()))})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: its unit's candidate allowlist could not be read. Launch it again.")
		return
	}
	p.PATAPI = patAPIDoor(grantRows)
	brokeredPATIDs := brokeredPATGrantIDs(grantRows, p.PATBroker)
	droppedSSH, _ := applyDispatchModeEnv(sandboxEnv, run, p)
	s.applyRunInputsEnv(sandboxEnv, run)
	s.auditBrokeredGrantDrop(ctx, run.ID, "ssh_key", "run.ssh.drop", droppedSSH,
		"this run is brokered for a repo on this forge, so the git-broker route is its only route to it BY NAME "+
			"(confineGitBrokerEgress denies the forge and its SSH endpoint). Withholding the key is load-bearing, not "+
			"belt-and-braces: those denies are name-keyed, so under allow_all_egress a resident key could still have "+
			"reached the forge by raw IP. Drop the github_token grant to push with your own key instead")
	s.auditBrokeredGrantDrop(ctx, run.ID, "git_pat", "run.git_pat.drop", droppedPAT,
		"this run is brokered for a repo on this forge, so the git-broker route is its only route to it BY NAME "+
			"(confineGitBrokerEgress denies the forge's HTTPS hosts). Withholding the PAT is load-bearing, not "+
			"belt-and-braces: wardyn-git-helper's refusal only binds a caller that goes through git, and those denies "+
			"are name-keyed, so under allow_all_egress a resident PAT could still have reached the forge by raw IP — "+
			"and a GitHub PAT is typically a user PAT, wider than the repo-scoped installation token beside it. "+
			"Drop the github_token grant to push with your own PAT instead")
	applyRepoCloneEnv(sandboxEnv, run, policy)
	applyEphemeralDirsEnv(sandboxEnv, p.EphemeralDirs)
	applyUserDriveEnv(sandboxEnv, p.Drives)
	// The agent-side half of this run's autonomy level — see agentPolicyFor.
	agentPolicy, apErr := s.agentPolicyFor(ctx, run, p.Harnesses, p.holdLane(), ceiling.agentGuardrailLocks, p.attendedToolRules())
	// Codex's own sandbox, when the run's walls froze one (#2822).
	codexFiles, cxErr := s.codexSandbox(ctx, run, sandboxEnv)
	browserFiles, brErr := s.browserLockdown(ctx, run)
	if apErr = cmp.Or(apErr, cxErr, brErr); apErr != nil {
		// apErr wraps s.cfg.Runner.Capabilities' own error, which can carry
		// driver/substrate text (a Docker daemon socket error, a k8s API
		// error) — logged here for the operator, never handed to the member
		// as their FailureHint (the #445 class SD-4's guard exists to catch).
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": agentPolicyAuditError(ctx, run.ID, apErr)})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, agentPolicyFailureHint(apErr, run.AutonomyLevel, p.holdLane(), ceiling.agentGuardrailLocks))
		return
	}
	// Caller-supplied non-secret env (p.ExtraEnv): the AWS harness login's
	// pre-login WARDYN_AWS_SSO_CONFIG_B64, or the site-config probe's own
	// settings — the same "only a discriminator + non-secret payload changes;
	// clone/grants/EGRESS/recording/LLM-injection are identical" contract as
	// scan/verify/exec. resolveLLMInjections below sees an ordinary
	// (no-WorkspaceID) claude-code run and credentials it from the launcher's
	// own model provider.
	for k, v := range p.ExtraEnv {
		sandboxEnv[k] = v
	}

	// Artifact Repository Redirection (operator-wide site-config): for each
	// configured ecosystem, SUBSTITUTE the corp mirror host for the language's
	// public-registry hosts in this run's egress, deliver the per-tool config
	// (URL-only) into the sandbox, and — for a redirect WITH a token secret —
	// author a proxy-side injection so the token is added on the wire (the sandbox
	// never holds it). No-op when no override is configured. Planned below from the snapshot read once above (the
	// one composition layer every run — agent/verify/record/scan — funnels through).
	//
	// The same snapshot is refused here when it failed (refuseEgressPosture).
	if s.refuseEgressPosture(ctx, run, siteCfg, siteCfgErr) { // unread on any placement, or require on an unproven proxy
		return
	}

	// THE PER-PERSON AZURE DEVOPS LANE, decided from the roster this dispatch
	// already read and the run's own repositories (resolveADOEntraLane): its
	// workspace repositories and p.ADOLaneRepo, never run.Repo, which a
	// server-authored lane sets too. Decided HERE, ahead of the redirect plan,
	// which leaves a lane host's credential to the lane (laneCarriesHost), and of
	// the LLM phase, where the per-run CA this lane cannot run without is minted;
	// it is AUTHORED after both. A failed site-config read decides nothing — no
	// row, no lane — and says so for a run on an Azure DevOps Services host. A
	// decline is announced (run.ado_lane.skip and the sandbox env), never refused,
	// and only once the dispatch is going ahead: a run refused below was never
	// dispatched without the credential.
	adoDecision := s.decideADOLane(ctx, run, siteCfg, siteCfgErr, policy.WorkspaceRepos, p.ADOLaneRepo)
	adoRun := adoDecision.run
	adoInject := adoRun.rowID != ""

	artifactPlan := s.planArtifactRedirection(ctx, run, siteCfg, siteCfgErr, p.RedirectProbe, adoRun, adoInject, &policy, sandboxEnv, proxyURL)
	// Apple's background boot hosts are denied quietly on a macOS VM, so the guest's first minutes raise
	// no approval (run_macos_egress.go). A deny only: no allowed domain is added.
	policy.DeniedDomains = appendMacOSBootDenials(run.MachineKind, policy)
	artifactInject := len(artifactPlan.injections) > 0

	// LLM transport resolution (precedence: host-staged subscription > managed >
	// Bedrock > api-key gateway): sets the sandbox auth env (+ the codex-cli
	// OpenAI gateway route), may widen policy egress for Bedrock, and reports
	// which proxy-side injections / TLS-MITM this run needs.
	// LLM transport + every injection that follows from it — resolved as one
	// named phase (resolveLLMInjections, runs_dispatch_llm.go). It is a phase
	// rather than a split chosen to satisfy a counter: the transport decides
	// which proxy-side credentials this run needs, and the MITM CA, the
	// subscription sentinel, the Bedrock bearer and the artifact tokens are all
	// consequences of that one decision, each failing the run closed on its own
	// authoring failure. ok=false means the run is already marked FAILED.
	plan, ok := s.resolveLLMInjections(ctx, run, p, &policy, sandboxEnv, injections, proxyURL, artifactPlan, artifactInject, siteCfg, siteCfgErr == nil, adoInject, ceiling.bedrock)
	if !ok {
		return
	}
	llm, injections := plan.llm, plan.injections
	ado, ok := s.authorADOEntraLane(ctx, run, adoRun, adoInject, ceiling.adoEntra, ceiling.adoStanding, plan, &policy, sandboxEnv, injections)
	if !ok {
		return
	}
	injections = ado.injections
	// A narrowed git_pat grant this run could not enforce refuses the run here
	// (runs_dispatch_pat_scope.go).
	if !s.enforceablePATNarrowing(ctx, run, p, grantRows, siteCfg, adoRun, adoInject, ceiling.adoStanding.operator) {
		return
	}
	s.announceADODecline(ctx, run, adoDecision, sandboxEnv)

	// Brokered git: make the broker route the only route to the managed host names.
	// Last of the policy
	// phases so nothing above can re-add a managed host. See
	// confineGitBrokerEgress; the run.policy.resolve audit below records the
	// narrowed envelope, so the removal is disclosed, not silent.
	if confined := confineBrokerEgress(&policy, p, sandboxEnv); len(confined) > 0 {
		slog.InfoContext(ctx, "wardynd: git-broker run — broker-managed hosts confined to the /wardyn/gh/ route",
			slog.String("run_id", run.ID.String()), slog.Any("hosts", confined))
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.egress.confine",
			run.ID.String(), "success", mustJSON(map[string]any{"hosts": confined})))
	}

	// Governance ceiling re-assertion: union the acting principal's assigned
	// profile's denies into the policy, drop every injection rule and BROKERED
	// credential lane that reaches a denied host (and, after the seal below, one
	// the boundary withholds). Placed after
	// confineGitBrokerEgress and after every widening phase above, because a
	// create-time deny is defeated by those widenings — the artifact-redirect
	// phase adds corp hosts AND authors token injections for them mid-dispatch.
	// A no-op with no assigned profile. See reassertCeilingDenies.
	//
	// It is also handed the resolved LLM TRANSPORT and the plan's Bedrock MITM
	// entries, because the bearer injection was only ever the never-resident half
	// of that lane: the resident SigV4 keys in sandboxEnv, the secretEnvKeys that
	// move them onto SandboxSpec.SecretEnv, and the operator's host ~/.aws
	// bind-mount all survived a profile that walls off Bedrock. Narrowed
	// here, before buildRunMounts and splitSecretEnv read them below.
	//
	// Ephemeral disk, above the re-assertion so its row carries the effective size.
	diskSoft := settleMainDrive(ctx, run, &policy, siteCfg, ceiling, p.MainDrive)
	applySandboxSize(ctx, run, &policy, ceiling)
	s.recordRunDiskCap(ctx, run.ID, policy.Resources)
	// Record the reservation the driver will apply (best-effort, like the disk cap above).
	s.recordRunSizing(ctx, run, resourceLimitsToRunner(policy.Resources), len(plan.azure.gates) > 0)
	// The final seal, after every phase that adds a host: nothing below may widen
	// policy (run_policy_seal.go). The ceiling's re-assertion follows it and reads
	// the layers it sealed against, so a credential for a host the Wardyn boundary
	// denies or does not allow is withheld as one the profile denies is (#3238).
	layers := s.sealRunPolicy(ctx, run, &policy, p.Provenance)
	signsBedrock := llm.signsBedrock()
	withheldFrom := slices.Clone(injections) // the rules before the ceiling, for the gateway entries it leaves unpaired
	allGrantRows := grantRows                // before the ceiling drops any: a withheld grant's read_refs still narrow
	grantRows, unboundInjections := s.reassertCeilingDenies(ctx, run, &policy, &injections, ceiling, layers, grantRows, &p, sandboxEnv, &llm, &plan.bedrockMITMHosts, &p.Components.MITMHosts)
	plan.bedrockMITMHosts = keepModelGatewayInterception(p.modelLimit.set() || p.modelBudget.set(), plan, pruneWithheldGatewayInterception(withheldFrom, injections, plan.bedrockMITMHosts))
	withdrawADOLane(withholding{deny: ceiling.deny, layers: layers}, &ado, &policy, p.Policy.AllowedDomains) // no gate or interception entry ships for a withdrawn lane
	plan.withdrawSigV4(signsBedrock, llm)
	azureARM := plan.azureCLI.closeWithheld(&policy, injections) // the door, decided once; one the ceiling withheld takes its hosts with it
	s.signInADOAzureCLI(ctx, run, adoRun, &ado, azureARM, policy, withholding{deny: ceiling.deny, layers: layers}, sandboxEnv)
	kubeAPI := plan.kubectlCLI.closeWithheld(&policy, injections)

	// Host bind mounts (policy WorkspaceMounts + the host-mode Bedrock ~/.aws
	// read-only mount) — operator-authored, never agent-chosen; see buildRunMounts.
	mounts := buildRunMounts(policy, p.UserMounts)

	// Operator-wide upstream/corp proxy (site-config → ProxyConfig.UpstreamProxyURL);
	// fail SAFE to "" (direct egress) with an audit event — see resolveRunUpstreamProxy.
	// A No network run, and a run on a person's runner, get none.
	upstreamProxyURL := s.resolveRunUpstreamProxy(ctx, run.ID, siteCfg, siteCfgErr, upstreamNoHopReason(run))

	// LLM-inspection detection corpus: resolve WorkspaceSecretNames -> VALUES
	// from the secret store onto THIS dispatch's local policy copy only (never
	// a stored/ceiling spec) — see resolveLLMInspectionSecrets. Last-mile,
	// right before the ProxyConfig snapshot below captures policy: the proxy
	// sidecar is the only consumer that ever needs the resolved values.
	s.resolveLLMInspectionSecrets(ctx, run, &policy)

	// env_secret grants: stored secret -> sandbox ENV VAR, mask-registered. LAST
	// in the env composition (after applyDispatchModeEnv, the artifact config,
	// p.ExtraEnv and the model provider arm's auth vars) so its refusal to overwrite
	// an already-set variable covers every platform-authored key, not just the
	// ones written above it. See resolveEnvSecretGrants.
	// A server that starts from a command gets its own secrets in its own sandbox only (I5 c): off the agent's
	// grants and injections first, then resolved, before the masking manifest completes.
	mcpd, ok := s.mcpSandboxDispatchAt(ctx, run, p.Components.MCP, &policy, &injections, grantRows)
	if !ok {
		return
	}
	orgConfigKeys := s.applyComponentConfigEnv(ctx, run, p.Components.Config, sandboxEnv)
	// After the component config, which it overrides, and before the env-secret grants, which then refuse to override it.
	orgConfigKeys = withoutKeys(orgConfigKeys, s.applyRunTraceEnv(run, proxyURL, s.runTraceExport(run, policy), sandboxEnv))
	secretEnvKeys, resident, placedEnv := s.resolveEnvSecretValues(ctx, run, policy, grantRows, sandboxEnv)
	addPlacedSecrets(&policy, placedEnv...) // before the sidecar policy and the audited snapshot copy it
	// After every writer above, so a value an operator set for it stands.
	applyClaudeToolSearchDefault(run, sandboxEnv)

	// Split the composed environment into its non-secret and credential-bearing
	// halves — after EVERY writer above, so the "already set" guards each of them
	// runs saw the whole map. See splitSecretEnv (it moves, never copies).
	// Per-harness approval credentials: digests to the proxy config below, the
	// started harness's plaintext as a file only its own launch reads, never env.
	// MCP servers: their credentials move to the broker and each harness's
	// token goes into its own configuration (run_mcp.go).
	mcp := dispatchMCP(p.Components.MCP, withholding{deny: ceiling.deny, layers: layers}, &injections, proxyURL, p.Interactive, sandboxEnv)
	gatewayRoutes, gatewayRefusal := gatewayMCPRoutesOf(plan.gatewayRoutes, mcp)
	if gatewayRefusal != "" {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, gatewayRefusal)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create", run.ID.String(), "failure", mustJSON(map[string]any{"error": gatewayRefusal})))
		return
	}
	harnessCreds, credFiles, merr := s.holdLaneHarnessCredentials(ctx, run, p)
	if merr != nil {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "the run's tool-approval credential could not be made")
		return
	}
	// Last of the env writers' credential work, after every injection above is
	// authored, so its one-credential-per-host check sees them all.
	placeholderMITM := s.placeEnvSecrets(ctx, run, policy, p, grantRows, secretEnvKeys, sandboxEnv, &injections)
	resident = s.placeResidentEnvSecrets(ctx, run, policy, p, sandboxEnv, &injections, resident)
	secretEnv := splitSecretEnv(sandboxEnv, dispatchSecretEnvKeys(secretEnvKeys, llm))

	resources := s.runResources(ctx, run, policy.Resources, diskSoft)
	// The git_pat allowlist AFTER the ceiling re-assertion narrowed p.GitPATGrants,
	// with each narrowed grant's scope read from its stored row — and, with every
	// credential now authored, the one-credential-per-host re-check.
	patGrants, ok := s.settleCredentialHosts(ctx, run, &p, policy, siteCfg, grantRows, injections, unboundInjections)
	if !ok {
		return
	}

	// The per-entry sets replace the run-wide block on the sidecar's config
	// (the proxy refuses both together); the audited envelope below keeps it.
	proxyPolicy := sidecarPolicy(policy, p)

	// Desktop sign-ins (run_desktop_signin.go): the sign-in image, its store
	// and the proxy's signin_listen key, all or none. With the knob off, or on
	// a runner that cannot run a sign-in, the run gets the default image and
	// no key, which an older proxy would refuse.
	signins, image := s.desktopSigninDispatch(ctx, run, policy, p.Image, p.SigninImageUngranted)
	p.Image = image

	extras, outage, ok := s.dispatchExtrasAndOutage(ctx, run, siteCfg, siteCfgErr, policy)
	if !ok {
		return
	}
	spec := runner.SandboxSpec{
		RunID:            run.ID,
		Image:            p.Image,
		ConfinementClass: s.runLaunchClass(ctx, run), // a VM recorded CC3 by its own boundary launches at its target's class
		MachineKind:      run.MachineKind,
		MacOSBase:        macOSBaseOf(run),
		// "Sign-ins in a desktop" for the run's agent (run_desktop_vm_signin.go); only a VM reads it.
		DesktopSignInsOff: desktopSignInsOff(siteCfg, siteCfgErr, run.Agent),
		// The stored mode alone, not p.Interactive; only a macOS VM reads it.
		DesktopViewOnly: run.BackgroundOnly(),
		Env:             sandboxEnv,
		// The credential half (SandboxSpec.SecretEnv states the driver
		// obligations). Nil for a run with no env_secret grant and no resident
		// Bedrock credential, which is most of them.
		SecretEnv: secretEnv,
		Mounts:    mounts,
		Drives:    p.Drives,
		// The managed settings this run's autonomy level generates and the
		// started harness's approval credential; nil for a run with neither, or
		// on a runner that cannot deliver them.
		ManagedFiles: slices.Concat(agentPolicy.files, codexFiles, credFiles, mcp.files, browserFiles),
		Containers:   extras,
		GateAgent:    s.holdsExtras(extras),
		// runsc-trace or refused (runs_dispatch_sensor_bypass.go); false unless features.gvisor_monitor is on.
		GvisorMonitor: gvisorMonitor,
		// kernel.enforce: on, which kernelEnforceRefused let through only toward the server's own Kubernetes executor.
		KernelEnforce: policy.Kernel.EnforceOn(),
		// nil for an operator run (the driver then behaves exactly as it does
		// today); non-nil marks a member-owned-workspace run whose MEMBER-AUTHORED
		// binds (stamped above by buildRunMounts) the driver re-checks against
		// these roots — see runner/member_mount.go.
		UserMountRoots: p.UserMounts.Roots,
		UserWritable:   p.UserMounts.Writable,
		// Interactive runs come up idle for `wardyn attach`; the driver prepares the
		// workspace (clones the repo into ~/work) on the idle process so the attach
		// shell isn't empty. A non-interactive run's task exec does this itself.
		Interactive: p.Interactive,
		ProxyConfig: runner.ProxyConfig{
			RunToken:           p.RunToken,
			ControlPlaneURL:    s.cfg.ControlPlaneURL,
			ControlPlaneCAPEM:  s.cfg.ControlPlaneCAPEM,
			ControlPlanePeerID: s.proxyPeerID(run),
			// The in-guest kernel sensor's two secrets; both empty unless the run is a Linux VM and the switch is on.
			GuestSensorToken:    guestToken,
			GuestSensorProxyKey: guestProxyKey,
			// The proxy sidecar enforces THIS run's egress policy; a proxy
			// without a policy fails closed (no egress at all).
			Policy:    proxyPolicy,
			Injection: injections,
			// The unit's candidate allowlist: every allow is checked against it and labelled, nothing is refused
			// because of it. No key when the unit has none, so the config bytes are unchanged.
			EgressCandidate: egressCandidateProxyConfig(candidate),
			// Per-run TLS-MITM CA (empty unless intercept_tls): private key to the
			// proxy only; the sandbox trusts the public cert via the agent env.
			MITMCACertPEM: plan.mitmCACertPEM,
			MITMCAKeyPEM:  plan.mitmCAKeyPEM,
			// Operator-configured corp artifact hosts the proxy is allowed to
			// TLS-MITM (beyond the built-in LLM hosts) so a registry token injects on
			// the wire. Only hosts with a resolved token injection appear here — a
			// tight per-host allowlist, never a blanket. See isMITMHost widening.
			MITMHosts: slices.Concat(artifactPlan.mitmHosts, plan.bedrockMITMHosts, ado.mitmHosts, plan.azure.mitmHosts, p.Components.MITMHosts, placeholderMITM),
			// MITM the BUILT-IN LLM hosts only when that's actually intended for this
			// run — subscription OAuth injection or intercept_tls content inspection.
			// The CA above may also be minted purely for artifact-token injection, so
			// this keeps an artifact-only run from TLS-terminating a direct CONNECT to
			// Anthropic/OpenAI it never asked to intercept.
			MITMLLM: plan.mitmLLM,
			// Git-broker per-repo allowlist: the proxy's /wardyn/gh/ route serves only
			// these "<org>/<repo>" keys (each -> its github_token grant), minting the
			// scoped token proxy-side so it never enters the sandbox.
			GitGrants: p.GitGrants,
			// The ref-scoped repositories among them, from every stored grant.
			GitReadRefs: gitReadRefs(allGrantRows, p.GitGrants),
			// The hosts whose pushes the run's capabilities withhold (wireRunGrants).
			GitPushWithheld: p.GitPushWithheld,
			// git_pat per-HOST allowlist: the /wardyn/git/ route serves only these
			// hosts, minting the stored PAT proxy-side so it never enters the
			// sandbox. Empty when the lane is off, which makes the route 403 —
			// the same state as a run with no PAT grants at all.
			//
			// p.GitPATGrants is the map dropBrokeredGrants already filtered above,
			// not the caller's: a brokered forge's PAT is withheld from BOTH halves
			// of dispatch or from neither.
			PATGrants: patGrants,
			// Every git_pat grant id of the run, which the proxy refuses at the
			// raw mint relay (empty with the broker off).
			BrokeredPATGrantIDs: brokeredPATIDs,
			// The per-person Azure DevOps REST gate's grant (runs_dispatch_ado_inject.go): nil for every run not on that lane, which leaves the gate off.
			ADOGrant:  ado.proxyGate(injections),
			GitHubAPI: p.Components.GitHubAPI,
			// The Azure CLI door's grant (runs_dispatch_cli_azure.go): nil without the row, and nil when a later phase withheld its credential.
			AzureARM: azureARM,
			// The re-signed AWS lane's grant (runs_dispatch_aws_sigv4.go): nil while
			// WARDYN_AWS_SIGV4_AT_PROXY is off and on every lane it does not re-sign.
			AWSSigV4: plan.awsSigV4,
			// The kubectl door's grant (cli_kubectl.go), on the same terms.
			KubeAPI: kubeAPI,
			// The azure_foundry lane's route gate (provider_azure.go), and the hosts inspected as a model host without being a
			// brokered upstream: that lane's endpoint and a Claude subscription's route-through host. Empty on every other run.
			AzureGates:      plan.azure.gates,
			LLMChannelHosts: plan.channelHosts,
			// Resolved above from site-config.UpstreamProxySecretRef; "" when
			// unconfigured or unresolvable (direct dial, backward-compatible).
			UpstreamProxyURL: upstreamProxyURL,
			// WARDYN_TRUSTED_CA_FILE, forwarded verbatim so the sidecar's own
			// outbound TLS trusts it too. "" when the operator knob is unset.
			TrustedCAPEM: s.cfg.TrustedCAPEM,
			// Operator-declared internal hostnames eligible for the proxy's
			// private-IP-guard lift (site-config, read once above as siteCfg;
			// nil on a GetSiteConfig error — fail safe, no lift).
			InternalHosts:        proxyInternalHosts(siteCfg.InternalHosts),
			UpstreamProxyNoProxy: siteCfg.UpstreamProxyNoProxy,
			// Where this run's brokered LLM routes dial: the boot gateway(s) on the
			// legacy path, the chosen model provider's own address on the provider
			// path (see dispatchLLMPlan.llmUpstreams). Empty => the vendor host.
			LLMUpstreams: plan.llmUpstreams,
			LLMHeaders:   plan.llmHeaders,
			// What each local_model upstream above may be asked for (#2957);
			// nil, so no key is written, unless the run chose one.
			LocalModels: plan.localModels,
			// What each key lane's provider lists, when it lists models; nil, so no key is written, otherwise.
			ProviderModels: plan.providerModels,
			// The model routes each key lane's provider declares; nil, so no key is written, otherwise.
			InferencePaths: plan.inferencePaths,
			// Each key lane's deployment map and routes, and its provider's name; nil, so no key is written, otherwise.
			ProviderDeployments: plan.providerDeployments,
			ProviderNames:       plan.providerNames,
			AliasOrigins:        plan.aliasOrigins, // each provider alias's gateway; nil without aliases
			// The governed allowed-models list every hosted model request is held to, and the governed model budget;
			// nil, so no key is written, when none binds the run. Never an empty list.
			ModelLimit: plan.modelLimit, ModelBudget: p.modelBudget.proxyConfig(),
			// The routes that carry the run's signed identity; nil, so no key is written, with identity off.
			GatewayIdentity: gatewayRoutes,
			// What the brokered-LLM 404 says when this run reaches that route
			// with nothing behind it — compiled at dispatch because the sidecar
			// knows only that no injection matched (see llmUnavailableDetail).
			LLMUnavailableDetail: plan.llmUnavailableDetail,
			// Nobody drives a task run, so a push its push_rules would hold
			// for review is refused instead (push_hold.go). Set only when the
			// policy has review paths, the one thing it changes: an older
			// proxy refuses the key, and must not refuse every task run.
			Unattended:         runUnattended(p, policy),
			CanonicalPushRepos: s.cfg.CanonicalPushRepos,
			PushHoldRemovals:   pushHoldRemovalsFor(s.cfg.PushHoldRemovals, policy, p.PushRuleSets),
			PushRuleSets:       p.PushRuleSets,
			PushRuleBase:       pushRuleBase(policy, p.PushRuleSets),
			// The code hosts the proxy refuses while deny_all is in force (nil
			// otherwise, since an older proxy refuses the key).
			ForgeHosts:         denyAllForgeHosts(policy, p.PushRuleSets, siteCfg, grantRows),
			HarnessToolRules:   p.HarnessToolRules,
			HarnessCredentials: harnessCreds,
			MCPServers:         mcp.servers, MCPBindings: mcp.bindings,
			// Present exactly when a rule is approve_each: an older proxy refuses the key.
			MCPApproveEach: mcpApproveEachMarker(proxyPolicy, p.HarnessToolRules, run.CorrelationID != ""),
			// A macOS VM run's boot hosts; its proxy does not read their allowed traffic as the run working.
			ActivityIgnoreHosts: activityIgnoreHosts(run.MachineKind),
			// The policy a refusal names (runs_dispatch_attribution.go); nil when
			// the run has no profile and the site sets no policy_help, because an
			// older proxy refuses the key.
			Attribution: s.runAttribution(ctx, run, siteCfg, p.PolicyOverridden),
			// WARDYN_EGRESS_PORT_RULE, "" when off: an older proxy refuses the key.
			PortRule: s.cfg.EgressPortRule,
			// A run launched with the No network preset: its proxy refuses every request. A revive
			// replays it from the stored config. An older proxy refuses the key.
			NoNetwork: noNetworkPreset(run.WallPreset),
			// The organisation's egress.tls.post_quantum when require; "", so no key is written, for report: an
			// older proxy refuses the key, and an older runner is refused the run (ProxySettingTLSPostQuantum).
			TLSPostQuantum: siteCfg.EgressPostQuantum(),
			// Set only for a run this server's substrate starts, from a proxy image proven to load it: the proxy then
			// reserves its must-record sends here before it sends them. An older proxy refuses the key.
			ReserveMustRecord: s.reserveMustRecordFor(run),
			// The person's sign-in listener; false, so no key is written,
			// unless `signins` above.
			DesktopSignins: signins,
			// The run's outage terms; nil, so no key is written, for the default ones: an older proxy refuses the key.
			Outage: proxyOutage(outage),
			// A traced run's trace id, and whether its proxy serves the run's own span export; nil, so no key is
			// written, for an untraced run: an older proxy refuses the key.
			Trace: proxyTrace(run, s.runTraceExport(run, policy), s.runSpoolCalls(run)),
		},
		DesktopSignins: signins,
		// Hard resource caps. A nil policy block (or a zero field) becomes the
		// driver's conservative platform default, so EVERY sandbox is CPU/memory/
		// PID capped even when the policy sets nothing — a fleet of independent
		// agents must not be able to OOM-kill, fork-bomb, or disk-fill the host or
		// each other (C5). DiskMiB is whatever applyEphemeralDisk above settled on,
		// and DiskMiBSoft is its provenance: a driver that cannot enforce a cap
		// refuses a size the run's policy wrote and degrades one a request or a
		// default sized (runner.Resources.DiskMiBSoft).
		Resources: resources,
		Labels: map[string]string{
			"wardyn.run":   run.ID.String(),
			"wardyn.agent": run.Agent,
		},
	}
	// After the config is whole, and stored with it so a revive replays it: a runner too old for the scrub refuses
	// a run that carries it, and must not refuse one with nothing to scrub (scrubResponsesFor).
	spec.ProxyConfig.ScrubResponses = s.scrubResponsesFor(run, spec.ProxyConfig, grantRows)
	// A run created with inputs gets its memory volume, sized by the total dispatch read once with the count, and its
	// proxy serves the inputs' route; any other run has neither.
	spec.InputBytes, spec.ProxyConfig.RunInputs = run.InputBytes, run.InputCount > 0

	// Authorization envelope — the append-only answer to "what was this agent
	// actually allowed to do?". The run row cannot answer it: agent_runs.policy_id
	// has no FK and no spec column, run_policies.spec is overwritten in place, and
	// an inline/default policy has no stored row at all. Snapshotted HERE, at the one
	// funnel every dispatch flavour (agent/scan/verify/record/compose/exec) passes
	// through, and AFTER every widening phase above (artifact substitution, LLM
	// transport, subscription/Bedrock injection, the inspection gate) — so this is
	// the envelope the proxy really enforces (ProxyConfig.Policy below), never a
	// pre-union guess. One snapshot covers egress + first_use_approval +
	// LLMInspection + mount read-only flags + resource caps. auditablePolicy
	// redacts LLMInspection.WorkspaceSecretValues (which resolveLLMInspectionSecrets
	// just populated with the REAL resolved corpus for the proxy above) — that
	// field's own doc comment says NEVER logged, so the audited copy is a
	// Clone with the values replaced by a count; the live `policy` the ProxyConfig
	// snapshot below references still carries the real values.
	// The snapshot is taken here, with the policy as it stands; it is recorded below, once the
	// proxy config is final, so the host marks it carries describe the config the runner is sent.
	envelope := effectivePolicyDatum{
		RunPolicySpec: auditablePolicy(policy), DiskMiBFilled: diskSoft, DiskMiBBasis: p.MainDrive.basis(), DiskMiBDefaultSource: p.MainDrive.defaultSource(),
		Provenance: p.Provenance, LocalFolderLayers: p.LocalFolderLayers,
		dispatchEgressCandidateField: dispatchEgressCandidateField{EgressCandidate: egressCandidateDatum(candidate)},
		dispatchDomainReasonsField:   dispatchDomainReasonsField{DomainReasons: s.dispatchDomainReasons(policy.AllowedDomains, ceiling.reasonLayers)},
		dispatchListRevisionsField:   dispatchListRevisionsField{ListRevisions: ceiling.listRevisions},
	}

	// Held BEFORE CreateSandbox, not after: the row still carries the
	// heartbeat it was born with, which any image build/pull longer than the
	// stale window has already let expire — so without an early lease the next
	// reconcile sweep on any replica can adopt a run this dispatch is still
	// setting up (reconcile.go). CreateSandbox can block for the whole of the
	// sandbox start deadline plus the capacity wait (WARDYN_SANDBOX_START_TIMEOUT,
	// WARDYN_SANDBOX_CAPACITY_WAIT: 18 minutes by default on k8s, far past the
	// 90s stale window), on top of whatever image pull it was already doing, so
	// the lease is HELD, heartbeating, for exactly as long as CreateSandbox
	// blocks, not stamped once. It is released the moment CreateSandbox returns;
	// the hold below takes over from there. holdRunWatcherLease only touches
	// run.ID (no dependency on sb.Ref), so taking it earlier is safe.
	// sync.OnceFunc + defer: the explicit calls below stop it at the earliest point, and the
	// defer stops the heartbeat if CreateSandbox panics (ctx is WithoutCancel, so nothing else would).
	stopCreateLease := sync.OnceFunc(s.holdRunWatcherLease(ctx, run.ID))
	// A dispatch that returns with no sandbox created leaves no lease owner behind, which a
	// member-drive delete would read as a create still in flight until the heartbeat aged out.
	// Deferred first, so it runs after the create lease's ticker has stopped.
	created := false
	started := false // the run went RUNNING: its MCP servers are its own from then on
	// A macOS VM run that ends before its Mac is asked to create the sandbox claims the drive it kept in the
	// statement that ends it (store.EndUnstartedRun); the cleanup below finishes that claim. The marker is on both
	// contexts: the delivery's refusal fails the run on createCtx.
	if run.MachineKind.IsMacOSVM() {
		unstarted := &unstartedEnd{}
		ctx, createCtx = withUnstartedEnd(ctx, unstarted), withUnstartedEnd(createCtx, unstarted)
	}
	defer s.dropUncreatedMacKeptDrive(ctx, run, &created) // after the lease release below: defers run last-in first-out
	defer s.releaseUncreatedRunLease(ctx, run.ID, &created)
	defer stopCreateLease()
	defer s.endUnstartedMCPSandboxes(ctx, run, &started)
	// The run's kept machine: inserted or claimed here, before any runner work, and given back if no
	// sandbox is created (run_kept_machine.go).
	kept, ok := s.keptMachineAtDispatch(ctx, run, p.Machine)
	if !ok {
		return
	}
	defer s.releaseUnstartedKeptMachine(ctx, run, kept, &created)
	spec.KeptMachine = kept.spec()

	// What the substrate says it is waiting on, while it is still waiting; the
	// closer ends the last stretch wardyn_run_start_wait_seconds is timing, so
	// it runs on the failure path too (runStatusDetailWriter has the contract).
	// The proxy config is stored before any proxy holds it (#1176): a revive
	// rebuilds the proxy from this row alone.
	// So is the run's agent config request, so its load is audited whatever the sandbox does (keepAgentConfigRequest).
	if !s.keepPreCreateRows(ctx, run, spec.ProxyConfig, spec.Env[agentConfigDirsEnv], stopCreateLease) {
		return
	}
	onWaiting, endStartWait := s.runStatusDetailWriter(ctx, run.ID)
	spec.OnWaiting = s.runEvents.onWaiting(run.ID, onWaiting)
	// The file_secret files join the spec last, so the manifest completes over their values.
	if !s.completeSpecKeepFinal(ctx, createCtx, run, policy, grantRows, p.PATBroker, &spec, &resident, mcpd, layers, ceiling, siteCfg, siteCfgErr, stopCreateLease) {
		return
	}
	s.keepRunSandboxSpec(ctx, run.ID, spec, resident, orgConfigKeys, agentPolicy)
	if !s.admitAndStampPolicy(ctx, run, ceiling, siteCfg, siteCfgErr, &spec, orgConfigKeys, llm, p, &envelope, stopCreateLease) {
		return
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.policy.resolve",
		run.ID.String(), "success", mustJSON(envelope)))
	if !s.startRecordingThenMCPSandboxes(ctx, createCtx, &run, &spec, policy, ceiling, siteCfg, siteCfgErr, p.Interactive, mcpd, stopCreateLease) {
		return
	}
	s.recordRunnerOutputWatermark(ctx, run, spec.ExecOutput != nil)
	// The lease, the runner_resident values, then the create, in that order: a runner
	// refuses a create no lease authorizes, and the create names the values.
	createStart := s.cfg.Now()
	execution, sb, start, ok := s.createRunSandbox(ctx, createCtx, run, spec, resident, kept, p.RunToken, func() { endStartWait(); stopCreateLease() })
	if !ok {
		return
	}
	createEnd := s.cfg.Now()
	created = true
	s.keptMachineUp(ctx, run, kept, sb)

	// Drives attached — a no-op for the runs (most of them) that carry none.
	// See auditDriveMount.
	//
	// AFTER CreateSandbox, not beside the spec that carries the drive: the
	// driver has the last word on whether the drive is actually bound (the
	// host-root ceiling and the bind deny-list are re-run there, on the
	// symlink-resolved real path, as the last thing before the container is
	// created). Emitted before that decision, a `success` row claimed a mount
	// that the very next event — `run.create` `failure` — contradicted. Nothing
	// downstream of here can refuse the drive, so this row is now true when it
	// is written.
	// A held start's row is written at its release instead (releaseGatedStart).
	s.auditCreatedDrives(ctx, run, spec, sb, p)
	auditAgentPolicy := func() { s.auditAgentPolicy(ctx, run, agentPolicy, spec) }
	if !agentPolicy.execLess {
		auditAgentPolicy()
		auditAgentPolicy = nil
	}

	// HOLD the run's watcher lease for the rest of dispatch — starting the moment
	// there is a sandbox to watch and BEFORE SetSandboxRef publishes its ref, so a
	// run whose sandbox_ref is set is ALWAYS backed by a fresh lease while its
	// dispatcher lives. A single stamp would go stale after watcherLeaseStaleAfter
	// if the SetSandboxRef→completion-watcher window ran long (a slow BYOI
	// selftest before Exec), and a stale lease on a still-dispatching run is what
	// lets another replica's sweep adopt — and, with the strand guard's age gate
	// removed, FINALIZE — a run this dispatch is still setting up.
	// Holding it continuously makes a stale lease UNAMBIGUOUS: the dispatcher is
	// gone. That is exactly what lets sweepRunWatchers' strand guard finalize a
	// never-exec'd run with NO age gate — closing the fast-crash/multi-replica C3
	// strand the age gate left open (GAP-RECONCILE-2). The completion watcher starts
	// its OWN hold before this one stops (startCompletionWatcher), so lease coverage
	// is continuous across the handoff; this hold is released when dispatch returns.
	stopDispatchLease := s.holdRunWatcherLease(ctx, run.ID)
	defer stopDispatchLease()

	// The sandbox's ref, then the driver's hash of the bytes its proxy was handed: a start that must
	// confirm and cannot is stopped here, before the run goes RUNNING (run_proxy_readback.go). With
	// WARDYN_START_AFTER_READBACK=on the run also waits here for its proxy's report (run_start_after_readback.go).
	if !s.sandboxConfirmed(ctx, createCtx, run, spec, &sb, start, p) {
		return
	}

	// Kill-race guard: advance STARTING->RUNNING CONDITIONALLY. CreateSandbox can
	// be slow (image pull); a concurrent POST /runs/{id}/kill may have moved the
	// run out of STARTING (to KILLED/STOPPED) and already torn down identity +
	// broker while we were creating the sandbox. An unconditional RUNNING write
	// would resurrect a killed run AND leak the just-created container. So if the
	// conditional transition does NOT apply (the run is no longer STARTING), we
	// tear the sandbox we just created back down and stop — never running Exec or
	// the completion watcher. The kill path already revoked identity/broker; we
	// must not undo its work.
	applied, uerr := s.casRunState(ctx, run.ID, types.RunStarting, types.RunRunning)
	if uerr != nil || !applied {
		// Killed/stopped mid-dispatch (or a store error). Free the orphaned
		// sandbox and bail without resurrecting the run.
		s.stopSandboxOrAudit(ctx, run.ID, sb.Ref, "run.dispatch")
		s.auditLostStart(ctx, run.ID, sb.Ref, uerr)
		return
	}
	started = true

	// The run is live: record how long creation -> RUNNING took (image pull,
	// devcontainer build, sandbox create). This is the one operational number the
	// audit stream does not carry.
	running := s.cfg.Now()
	s.metrics.sandboxLaunched(running.Sub(run.CreatedAt))
	s.metrics.runStarted(run.ConfinementClass, run.CreatedAt, dispatchedAt, createStart, createEnd, running)
	s.metrics.warmStarted(sb.WarmPool, run.CreatedAt, createStart, createEnd, running)

	// A boot seed held for the readback starts now, after it (run_held_seed.go).
	if !s.releaseHeldSeed(ctx, run, sb.Ref, spec) {
		return
	}

	onPrepared := s.macWindowAtStartOrAfterPrep(ctx, run, p.Interactive, p.DesktopWindowAtStart) // the run is RUNNING

	// INTERACTIVE vs task exec vs BYOI selftest — see startAgentOrIdle.
	s.startAgentsOrIdle(ctx, run, p.Harnesses, sb.Ref, p.Image, p.Interactive, execution, auditAgentPolicy, onPrepared)
}

// admitAndStampPolicy is sandboxCreateAdmitted, then what must hold before dispatch writes the
// run.policy.resolve row. The host marks are set now, not at the snapshot: the file_secret
// placeholders and the placement classification are the last writers of the proxy config, and the
// host marks must describe the config the runner is sent. Nothing between the snapshot and here
// reads the envelope. The digest is recorded before the row, so the row is stamped too, and the
// run row's data_out rule is stored before it (keepRunDataOut). False when the run was refused or
// failed, which has answered.
func (s *Server) admitAndStampPolicy(ctx context.Context, run types.AgentRun, ceiling dispatchCeiling, siteCfg types.SiteConfig, siteCfgErr error,
	spec *runner.SandboxSpec, orgConfigKeys []string, llm llmTransport, p dispatchParams, envelope *effectivePolicyDatum,
	stopLease func(),
) bool {
	// A local run is judged against the organisation's machine_kind_denials, which an unreadable site config would
	// read as none: it fails closed here, as a revive does.
	if siteCfgErr != nil && !remotePlacement(run.Placement) {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "This run was not launched: the organisation's site configuration could not be read")
		return false
	}
	if !s.sandboxCreateAdmitted(ctx, run, ceiling, siteCfg, spec, orgConfigKeys, llm, p) {
		return false
	}
	if !s.holdReclaimableDrives(ctx, run, p.Drives) {
		return false
	}
	envelope.HostMarks = hostMarksOf(spec.ProxyConfig, envelope.AllowedDomains)
	s.recordRunPolicyDigest(ctx, run.ID, envelope.RunPolicySpec)
	return s.keepRunDataOut(ctx, run, envelope.DataOut, stopLease) && s.keepRunLocalFolderWalls(ctx, run, envelope.LocalFolders, envelope.Provenance["local_folders"], envelope.LocalFolderLayers, stopLease)
}

// auditablePolicy returns a Clone of policy safe to write to the append-only
// audit log: LLMInspection.WorkspaceSecretValues (the real resolved corpus, whose
// own doc comment says NEVER logged) is replaced by a redacted count.
// Grant scopes are recorded whole, a `shared` grant's secret name included:
// the security tier reads this row, on the audit feed and as the run's policy
// view and its export. A run's owner is served it without that name
// (sharedRefs on the audit reads, redactSpecForUser on the policy view).
// The caller's live policy is never mutated.
func auditablePolicy(policy types.RunPolicySpec) types.RunPolicySpec {
	out := policy.Clone()
	if out.LLMInspection != nil && len(out.LLMInspection.WorkspaceSecretValues) > 0 {
		out.LLMInspection.WorkspaceSecretValues = []string{
			fmt.Sprintf("<%d value(s) redacted>", len(out.LLMInspection.WorkspaceSecretValues)),
		}
	}
	return out
}

// dispatchAdmitted refuses, before anything is claimed or written, a run no
// lane may dispatch (a non-remote placement create bound to no runner) and a
// ceiling nobody resolved.
func (s *Server) dispatchAdmitted(ctx context.Context, run types.AgentRun, ceiling dispatchCeiling) bool {
	if s.unsupportedLocalDispatch(ctx, run) || s.dispatchPlacementDenied(ctx, run, ceiling) || s.dispatchBelowBoundaryFloor(ctx, run) {
		return false
	}
	// Fail closed on a ceiling nobody resolved. The compiler already forces a
	// lane to pass SOMETHING; this refuses the one thing it could pass without
	// deciding — the zero value — so "a new dispatch lane forgot the ceiling"
	// surfaces as a failed run with an audit row rather than as a sandbox that
	// quietly ran with no profile enforcement and no run.ceiling.reassert to
	// show for it. Unreachable from any lane in tree (a compile-time enumeration
	// of the construction sites is TestDispatchCeilingIsRequiredAtEveryLane).
	if ceiling.resolved {
		return true
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch",
		run.ID.String(), "failure", mustJSON(map[string]any{
			"note": "dispatch was handed an unresolved governance ceiling (the dispatchCeiling zero value); " +
				"refusing to launch rather than running with no profile enforcement",
		})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunPending,
		"This run was not launched: its dispatch lane did not resolve the acting principal's governance ceiling")
	return false
}

// dispatchSecretEnvKeys is every sandbox env key dispatch moves onto SandboxSpec.SecretEnv: the
// run's env_secret grants, the model transport's real credential keys and the Codex MCP broker URLs.
// The local placement parity test reads the same list, so a key added here needs a placement origin.
func dispatchSecretEnvKeys(envSecretKeys []string, llm llmTransport) []string {
	return slices.Concat(envSecretKeys, llm.secretEnvKeys, []string{codexMCPEnv})
}

// planArtifactRedirection is dispatch's artifact-repository redirection phase: with the site config read, it
// substitutes the corp mirror for the public registry hosts in policy's egress, denies each network-only
// redirect's From host, plans the redirect and puts its per-tool config, which names the run's proxy at proxyURL,
// in sandboxEnv. policy and sandboxEnv are changed in place. A failed site-config read (siteCfgErr) plans
// nothing and returns the zero plan.
func (s *Server) planArtifactRedirection(ctx context.Context, run types.AgentRun, siteCfg types.SiteConfig, siteCfgErr error,
	probe *types.EgressRedirect, adoRun adoEntraRun, adoInject bool, policy *types.RunPolicySpec, sandboxEnv map[string]string,
	proxyURL string,
) artifactRedirectPlan {
	var artifactPlan artifactRedirectPlan
	if siteCfgErr != nil {
		return artifactPlan
	}
	// Capture the run's PRE-substitution egress: it decides which redirects are
	// in scope for THIS run (GAP-EGRESS-2), used by both the egress substitution
	// and the token-injection plan so they can never disagree.
	preDomains := append([]string(nil), policy.AllowedDomains...)
	policy.AllowedDomains = substituteArtifactEgress(policy.AllowedDomains, siteCfg)
	// Deny each network-only redirect's From host so an allow_all_egress run
	// cannot keep reaching the public host the operator redirected away
	// (GAP-EGRESS-4); deny beats allow-all in the proxy's evaluator.
	policy.DeniedDomains = appendNetworkRedirectDenials(policy.DeniedDomains, siteCfg, preDomains)
	planCfg, planDomains := redirectPlanScope(siteCfg, preDomains, probe)
	artifactPlan = s.planArtifactRedirect(ctx, run, planCfg, planDomains, resolvedLaneHosts(adoRun, adoInject), proxyURL)
	for k, v := range artifactPlan.env {
		sandboxEnv[k] = v
	}
	if artifactPlan.configB64 != "" {
		sandboxEnv["WARDYN_ARTIFACT_CONFIG_B64"] = artifactPlan.configB64
	}
	return artifactPlan
}

// redirectPlanScope is what planArtifactRedirect plans over: the site config
// and the run's pre-substitution egress, or, for the redirect Test, only the
// probed row as for a run that names its public hosts. The probe's egress names
// only the mirror, so the run-scoped gate (artifactRedirectApplies) would
// otherwise withhold the row's token.
func redirectPlanScope(sc types.SiteConfig, preDomains []string, probe *types.EgressRedirect) (types.SiteConfig, []string) {
	if probe == nil {
		return sc, preDomains
	}
	sc.EgressRedirects = []types.EgressRedirect{*probe}
	return sc, redirectPublicHosts(*probe)
}

// sandboxConfirmed checks that a held start was held as asked, records the sandbox's confirmed start and, with
// WARDYN_START_AFTER_READBACK=on, waits for its proxy's report, then releases a held agent (run_gated_release.go);
// false means the run must not start: a failure and a stop were attempted, and a store or runner failure can
// leave the run STARTING or its stop unconfirmed.
func (s *Server) sandboxConfirmed(ctx, createCtx context.Context, run types.AgentRun, spec runner.SandboxSpec, sb *runner.Sandbox, start proxyStartRec, p dispatchParams) bool {
	sb.GuestSensor, sb.GuestSensorReason = runner.VetGuestSensorReply(spec.ProxyConfig.GuestSensorToken != "", sb.GuestSensor, sb.GuestSensorReason)
	return s.gateHonoured(ctx, run, spec, *sb) && s.recordConfirmedSandbox(ctx, run, *sb, start) &&
		s.awaitStartReadback(ctx, run, sb.Ref, start) && s.releaseGatedStart(ctx, createCtx, run, sb, start, p)
}

// createRunSandbox is dispatch's create: a fresh start's reset mark (keptMachineResetting), then
// leaseDeliverCreate, with done (the start wait's and the create lease's ends) called once either is
// over. false when the run was failed and no sandbox was created: the mark could not be written, the
// delivery refused the run (the mark is taken back: its Mac was never asked), or the create failed.
func (s *Server) createRunSandbox(ctx, createCtx context.Context, run types.AgentRun, spec runner.SandboxSpec,
	resident []residentValue, kept keptDispatch, token string, done func()) (runnerExecution, runner.Sandbox, proxyStartRec, bool) {
	if s.startAfterReadbackRefused(ctx, run, spec, done) {
		return runnerExecution{}, runner.Sandbox{}, proxyStartRec{}, false
	}
	// The pending proxy start is recorded before CreateSandbox, so a report the proxy sends while the
	// create is still running is held against it (run_proxy_readback.go).
	start, ok := s.beginDispatchProxyStart(ctx, run, token, done)
	if !ok {
		return runnerExecution{}, runner.Sandbox{}, start, false
	}
	if !s.keptMachineResetting(ctx, run, kept) {
		done()
		return runnerExecution{}, runner.Sandbox{}, start, false
	}
	execution, sb, refused, err := s.leaseDeliverCreate(ctx, createCtx, run, spec, resident)
	done()
	if refused {
		s.keptResetNotAsked(ctx, run, kept)
		s.unoweAgentCast(ctx, run)
		return execution, sb, start, false // deliverResident failed the run and recorded why; no create was asked for
	}
	if err != nil {
		// Conditional: only mark FAILED if still STARTING. A kill landing between the
		// entry claim and this failure moved the run to KILLED — don't clobber that
		// terminal state (mirrors the STARTING->RUNNING guard in dispatchRun).
		hint, reason := sandboxCreateFailure(err)
		s.failAndRevoke(ctx, run.ID, types.RunStarting, hint)
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, auditStepCreateSandbox, err, slog.String("run_id", run.ID.String())), "reason": reason})))
		s.unoweAgentCast(ctx, run)
		return execution, sb, start, false
	}
	return execution, sb, start, true
}

// dispatchExtrasAndOutage reads the run's extra containers, then fixes and records its outage terms (#4082,
// run_outage.go). false when either fails; the run is then already failed.
func (s *Server) dispatchExtrasAndOutage(ctx context.Context, run types.AgentRun, siteCfg types.SiteConfig, siteCfgErr error,
	policy types.RunPolicySpec) ([]runner.ExtraContainer, types.OutageTerms, bool) {
	extras, err := s.dispatchContainers(ctx, run.ID)
	if err != nil {
		s.failAndRevoke(ctx, run.ID, types.RunStarting, "the run's extra containers could not be read")
		return nil, types.OutageTerms{}, false
	}
	outage, ok := s.recordOutageTerms(ctx, run, siteCfg, siteCfgErr, policy)
	return extras, outage, ok
}
