// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// referencedWorkspaces resolves the onboarded workspaces a RESOLVED spec uses —
// local-dir mount sources (skipping system credential mounts) + repos, in
// selection order. The first entry is the PRIMARY (its profile drives image
// selection). Best-effort + never errors: a source with no matching onboarded row
// is skipped (the onboarding gate already rejected non-onboarded sources at
// run-create, so in practice every user source resolves here). Deduped by
// workspace id. The lookup is by workspaceSourceIndex (workspace_refs.go),
// built from EVERY workspace's Sources — not the single-source Kind/Source
// mirror, which is empty for a multi-source workspace.
// A source several workspaces carry resolves to one owner may launch (their own
// or an operator's; every one for owner "", an operator), and a repo to the
// carrier owner's admission was granted on, as at launch. A failed capability
// read references none, as a failed list does.
func (s *Server) referencedWorkspaces(ctx context.Context, owner string, spec types.RunPolicySpec) []types.Workspace {
	if s.cfg.Store == nil {
		return nil
	}
	all, err := s.cfg.Store.ListWorkspaces(ctx)
	if err != nil {
		return nil
	}
	var rule runCarrierRule
	if owner != "" {
		rule.mayLaunch = func(ws types.Workspace) bool { return ws.OwnedBy == "" || ws.OwnedBy == owner }
		rule.person = owner
		if rule.holdAdmittedRepos(ctx, s.capBatchFor(ctx), all, spec) != nil {
			return nil
		}
	}
	return referencedWorkspacesBy(rule.index(all), spec)
}

// referencedWorkspacesBy is referencedWorkspaces over an index already built.
func referencedWorkspacesBy(idx workspaceSourceIndex, spec types.RunPolicySpec) []types.Workspace {
	var out []types.Workspace
	seen := map[uuid.UUID]bool{}
	add := func(ws types.Workspace, ok bool) {
		if !ok || seen[ws.ID] {
			return
		}
		seen[ws.ID] = true
		out = append(out, ws)
	}
	for _, wm := range spec.WorkspaceMounts {
		ws, ok := idx.localDir[wm.Source]
		add(ws, ok)
	}
	for _, wr := range spec.WorkspaceRepos {
		ws, ok := idx.repo[wr.Repo]
		add(ws, ok)
	}
	return out
}

// attachedWorkspaceRefs is the run's workspaces: every one the request attaches,
// in its order (the primary first), then each other one the resolved spec's
// sources reference. A workspace attached with no mount or repo (scratch only)
// is still the run's.
func attachedWorkspaceRefs(attached, referenced []types.Workspace) []types.Workspace {
	out := slices.Clone(attached)
	for _, ws := range referenced {
		if !slices.ContainsFunc(out, func(a types.Workspace) bool { return a.ID == ws.ID }) {
			out = append(out, ws)
		}
	}
	return out
}

// workspaceIDsOf extracts the ids from referencedWorkspaces' result, in the
// same order — the slice handleCreateRun denormalizes onto
// AgentRun.WorkspaceIDs at create time. A nil/empty wsRefs yields a nil
// slice (not an empty-but-non-nil one), so the persisted column is SQL NULL
// exactly when this run references no onboarded workspace.
func workspaceIDsOf(wsRefs []types.Workspace) []uuid.UUID {
	var ids []uuid.UUID
	for _, ws := range wsRefs {
		ids = append(ids, ws.ID)
	}
	return ids
}

// workspaceSourcesOfType filters ws.Sources down to entries of typ, preserving
// order.
func workspaceSourcesOfType(ws types.Workspace, typ types.WorkspaceSourceType) []types.WorkspaceSource {
	var out []types.WorkspaceSource
	for _, src := range ws.Sources {
		if src.Type == typ {
			out = append(out, src)
		}
	}
	return out
}

// claimImportStep atomically claims the workspace's serial import-step slot for
// runID, CAS-ing active_run_id from the value the caller observed: two
// concurrent step launches that both saw the slot free cannot both dispatch —
// the loser gets errImportStepBusy. It returns the CLAIMED workspace row (the
// base any pre-dispatch status write must build on so it preserves the claim)
// and the release compensator EVERY pre-dispatch failure path must return
// through — it fails the persisted-but-undispatched run and frees the slot, so a
// failed launch never bricks the next step (failAndRevoke's CAS is conditional
// on PENDING, so it no-ops pre-CreateRun).
func (s *Server) claimImportStep(ctx context.Context, ws types.Workspace, runID uuid.UUID) (types.Workspace, func(error) error, error) {
	claimed, ok, err := s.cfg.Store.ClaimWorkspaceActiveRun(ctx, ws.ID, runID, ws.ActiveRunID)
	if err != nil {
		// An error does not say the claim did not land: the store hydrates the row after its update, and a failure
		// there leaves active_run_id naming a run that is never created, which every later start reads as busy. The
		// clear is fenced on this run's id, so a launch that won the slot meanwhile is untouched.
		cctx, cancel := detachedBounded(ctx)
		defer cancel()
		_, _ = s.cfg.Store.ClearWorkspaceActiveRun(cctx, ws.ID, runID)
		return types.Workspace{}, nil, fmt.Errorf("claim import-step slot: %w", err)
	}
	if !ok {
		return types.Workspace{}, nil, errImportStepBusy
	}
	return claimed, func(e error) error {
		// The hint is member-visible and e is usually a store error (host,
		// port, SQLSTATE), so the hint is fixed and e goes to the log.
		slog.ErrorContext(ctx, "wardynd: the workspace import step could not start",
			slog.String("run_id", runID.String()), slog.Any("err", e))
		// Each write under its own bound, so one that hangs does not take the other's time.
		fctx, cancelFail := detachedBounded(ctx)
		defer cancelFail()
		s.failAndRevoke(fctx, runID, types.RunPending, "the workspace import step could not start")
		cctx, cancelClear := detachedBounded(ctx)
		defer cancelClear()
		_, _ = s.cfg.Store.ClearWorkspaceActiveRun(cctx, ws.ID, runID)
		return e
	}, nil
}

// failRecordEntry writes a record session's failed entry with its specific hint, and comes BEFORE the run is made
// terminal: a read repair reads a `recording` entry whose run has ended and finalizes it with the generic hint. It runs
// under its own bound, and is fenced on the run's id as well as `recording`: once the slot is freed a later launch can
// hold the same key as `recording`, and a status guard alone would overwrite its entry.
func (s *Server) failRecordEntry(ctx context.Context, wsID uuid.UUID, sessionKey, label string, confined bool, runID uuid.UUID, reason error) {
	now := s.cfg.Now().UTC()
	dctx, cancel := detachedBounded(ctx)
	defer cancel()
	_, _, _ = s.putRecordResult(dctx, wsID, sessionKey, RecordTaskResult{
		RunID: runID, Label: label, Mode: recordModeInteractive, Confined: confined, Status: recordStatusFailed, StartedAt: now, FinishedAt: &now,
		FailureHint: recordLaunchFailureHint(reason),
	}, recordStatusRecording, runID)
}

// stepRunAgent is the agent EVERY server-launched step/probe/login run comes up
// as unless its own set() overrides it. Named rather than repeated because the
// agent-roster check in launchRecordRun has to ask about the same literal
// BEFORE newStepRun has built a row to read it off — two spellings of "which
// agent does a record session run" is exactly how a refusal drifts off the lane
// it was meant to guard.
const stepRunAgent = "claude-code"

// newStepRun mints the run identity and builds the run row every
// server-launched step/probe/login run shares: PENDING, State/SPIFFEID/
// RunnerTarget set, agent claude-code unless set overrides it. set customizes
// what differs (the trusted linkage, Task specifics, AutoStopAfterSec, the
// login lane's agent + Interactive) before the row is returned; callers take
// run.CreatedAt as the launch clock.
//
// It is also the limits-axis chokepoint. Every server-launched lane that
// creates a run passes through here, and gov is a REQUIRED argument with no
// usable zero value, so a lane added later cannot compile without saying which
// of the acting principal's governance limits bind the run it is about to
// create. Reading the limits per call site is exactly how POST /runs came to be
// the only lane that read them at all, while a member-reachable scan created
// runs for a walled principal that counted against nothing.
func (s *Server) newStepRun(ctx context.Context, runID uuid.UUID, actor, task string, cc types.ConfinementClass, gov stepRunGovernance, set func(*types.AgentRun)) (types.AgentRun, string, error) {
	if !gov.decided {
		// Fail closed on a zero value: a lane that did not decide must not
		// silently inherit "no limit binds".
		return types.AgentRun{}, "", fmt.Errorf("api: step run %q created with no governance decision (use stepRunGoverned)", task)
	}
	if err := s.stepRunCeilingLimits(ctx, actor, gov); err != nil {
		return types.AgentRun{}, "", err
	}
	// Subject vs attribution: actor stays the attribution (CreatedBy, the
	// sponsor claim); the identity's SUBJECT — the secret-namespace selector — is
	// runIdentitySubject's, so a LocalMode X-Wardyn-Principal header cannot point
	// a server-launched step/probe/login run at another principal's stored rows.
	operatorOwned := operatorOwnedRequest(ctx)
	if !gov.mintBy.IsZero() && !s.cfg.Now().Before(gov.mintBy) {
		return types.AgentRun{}, "", errStepRunMintLate
	}
	id, err := s.cfg.Identity.MintRunIdentity(ctx, runID, runIdentitySubject(ctx, actor), requestSponsor(ctx, actor), internalAudience, operatorOwned)
	if err != nil {
		return types.AgentRun{}, "", fmt.Errorf("mint run identity: %w", err)
	}
	now := s.cfg.Now().UTC()
	noImage := "" // a run Wardyn launches itself names no image: the digest rule passes it at revive as at create
	run := types.AgentRun{
		ID: runID, CreatedAt: now, UpdatedAt: now, CreatedBy: actor,
		Agent: stepRunAgent, Task: task, ImageInput: &noImage,
		ImageAdmission:   &types.ImageAdmissionVerdict{Origin: types.ImageOriginWardyn}, // insert-only: the record revive reads
		ConfinementClass: cc, State: types.RunPending, SPIFFEID: id.SPIFFEID,
		RunnerTarget: s.cfg.RunnerTarget, OperatorOwned: operatorOwned, HumanAuthor: requestSponsor(ctx, actor),
	}
	// No pool places a run Wardyn launches itself: it goes to the deployment's remote-hosted substrate
	// (createSandboxAtTarget). Where pools place runs, the row says so rather than reading as "not
	// recorded"; where they do not, it is left empty, as every unpooled run is (#3812).
	if s.poolsPlaceRuns() {
		run.Placement = types.PlacementRemote
	}
	governed := !gov.ceiling.Operator
	run.LaunchGoverned = &governed
	s.captureRunLimits(&run, gov.ceiling, nil)
	if gov.counted && gov.ceiling.Unit != nil {
		run.ConcurrentRunLimit = gov.ceiling.Limits.MaxConcurrentRuns
	}
	if set != nil {
		set(&run)
	}
	return run, id.Token, nil
}

// newWorkspaceStepRun is newStepRun linked to ws through WorkspaceID — the
// TRUSTED linkage each step's upload authorises on, never sandbox input.
func (s *Server) newWorkspaceStepRun(ctx context.Context, runID uuid.UUID, actor, task string, ws types.Workspace, cc types.ConfinementClass, gov stepRunGovernance) (types.AgentRun, string, error) {
	wsID := ws.ID
	return s.newStepRun(ctx, runID, actor, task, cc, gov, func(run *types.AgentRun) {
		run.WorkspaceID = &wsID
	})
}

// ceilingFloorClass is the ACTING PRINCIPAL's confinement floor (CC1 when their
// ceiling declares none) — what a scan inherits, as opposed to record's
// strongest-class.
//
// The principal's ceiling, never Config.DefaultPolicy directly: a governance
// profile REPLACES the deployment default rather than composing with it, so
// reading the deployment field here would run a walled member's sandbox at the
// deployment's floor instead of the floor their profile declares. For a
// principal with no assignment effectiveCeiling answers Config.DefaultPolicy, so
// this is byte-for-byte the old defaultFloorClass on every deployment that has
// authored no profile.
func ceilingFloorClass(ceiling governanceCeiling) types.ConfinementClass {
	if cc := ceiling.Spec.MinConfinementClass; cc != "" {
		return cc
	}
	return types.CC1
}

// dispatchAndSettle is the shared launch tail: dispatch, re-read the run so the
// caller returns the store's freshest row, and settle a launch that already
// reached a terminal state (see settleTerminalLaunch).
func (s *Server) dispatchAndSettle(ctx context.Context, created types.AgentRun, ceiling dispatchCeiling, p dispatchParams) types.AgentRun {
	s.dispatchRun(ctx, created, ceiling, p)
	created = s.refreshRun(ctx, created.ID, created)
	s.settleTerminalLaunch(ctx, created.ID, created)
	return created
}

// launchRecordRun starts one session's interactive sandbox.
//   - run.Task = "workspace record" (the server-side discriminator: uploads and
//     reconciles branch on it, and it keys the trusted run→workspace linkage);
//   - egress depends on `confined`: a LEARNING session (confined=false) is OPEN
//     (AllowAllEgress=true) so every host the task dials is logged egress.allow
//     (complete capture, no per-domain approvals); a CONFINED REPLAY session
//     (confined=true) is default-deny, limited to AllowedDomains, so re-running
//     the same steps proves least privilege and off-policy hosts are denied live.
//     AllowedDomains keeps the confined-egress union anyway — credential
//     injection fires ONLY on exact allowlist entries even under allow-all, and
//     clone needs its git hosts; private/metadata IPs stay denied by the
//     unconditional guard;
//   - confinement = the STRONGEST class the wired runner supports (an open
//     sandbox deserves the best isolation available), never the policy floor.
//     weakCC reports when that best is still CC1 so callers warn loudly —
//     refusing would make record unusable on Docker Desktop boxes.
//
// Sessions are always interactive: the sandbox comes up idle for the attach
// terminal (bounded — an abandoned OPEN-egress sandbox must not live forever);
// the operator's "Done recording" is the normal run kill, and capture happens
// at termination from the audit events.
//
// LAUNCH ORDER (concurrency-load-bearing): (1) CAS-claim active_run_id — the
// atomic serial gate; a concurrent step launch that also saw the slot free
// loses the CAS and never launches a sandbox. (2) Upsert the task's
// `recording` entry — BEFORE dispatch, so even a run that dies instantly has
// the entry its terminal capture keys on. (3) Create + dispatch.
// mintRecordAPIKeyInjections persists each auto-mint api_key grant in grants
// (skipping approval-gated and non-api_key kinds) and returns its proxy
// injection. The record path wires injections this way from two grant sources —
// the workspace's required-integration folds and the LLM fallback — so both go
// through here. A store error is returned for the caller's abort().
func (s *Server) mintRecordAPIKeyInjections(ctx context.Context, runID uuid.UUID, now time.Time, grants []types.GrantSpec) ([]runner.InjectionGrant, error) {
	var injections []runner.InjectionGrant
	for _, g := range grants {
		if g.Kind != types.GrantAPIKey || g.RequiresApproval {
			continue
		}
		grantID := uuid.New()
		if _, gerr := s.cfg.Store.CreateGrant(ctx, types.CredentialGrant{
			ID: grantID, RunID: runID, CreatedAt: now, Spec: g,
		}); gerr != nil {
			return nil, gerr
		}
		if rule, rerr := injectionRuleFromScope(g.Scope); rerr == nil {
			injections = append(injections, runner.InjectionGrant{GrantID: grantID, Rule: rule})
		}
	}
	return injections, nil
}

// recordLaunchFailureHint is the record card's hint for a launch that failed
// before dispatch. The card is member-visible, so only the two refusals written
// for that member (a governance limit, a stored source target) pass through.
// Anything else is a daemon fault, usually a store error carrying host, port
// and SQLSTATE: it gets a fixed sentence, and release logs the error.
func recordLaunchFailureHint(reason error) string {
	if errors.Is(reason, errRecordCeilingLimit) || errors.Is(reason, errWorkspaceSourceTarget) {
		return "launch failed: " + reason.Error()
	}
	return "launch failed: the run could not be recorded"
}

// errRecordCeilingLimit marks a refusal by the acting principal's governance
// profile rather than a daemon fault. Its own sentinel so the handler answers
// the status the create path answers for the same limit instead of a 500.
var errRecordCeilingLimit = errors.New("governance profile limit")

// stepRunGovernance is ONE step lane's answer to the Limits axis: which of the
// acting principal's governance limits bind a run that lane creates. It has NO
// usable zero value — newStepRun refuses one — so a lane added later cannot
// compile without deciding, which is the anti-forgetting device dispatchCeiling
// already gives the deny axis.
//
// Two questions, because the two limits ask different things of a lane:
//
//   - interactive: does this lane open an attachable session? deny_interactive
//     is about a human getting a terminal, and a lane's answer is structural
//     (a record session always is, a scan never is) rather than request-shaped,
//     which is why it is stated here and not derived from requestIsInteractive.
//   - counted: does the run this lane creates count against
//     max_concurrent_runs? "How many runs you can have going" means every run
//     attributed to that principal, so a lane says no only when the run is not
//     the principal's own work.
//
// deny_task_mode_exec is deliberately absent: no step lane runs `exec`.
type stepRunGovernance struct {
	ceiling     governanceCeiling
	interactive bool
	counted     bool
	// decided is set only by the constructors below, so the zero value is
	// distinguishable from a deliberate "neither limit binds".
	decided bool
	// mintBy, when set, is the server time (cfg.Now) by which the identity must be minted: at or past it the
	// start is refused before the mint (errStepRunMintLate).
	mintBy time.Time
}

// errStepRunMintLate refuses a step run whose start reached its mint at or past its mintBy.
var errStepRunMintLate = errors.New("api: the run's start reached its identity mint too late")

// stepRunGoverned is the general constructor: state both answers explicitly.
func stepRunGoverned(ceiling governanceCeiling, interactive, counted bool) stepRunGovernance {
	return stepRunGovernance{ceiling: ceiling, interactive: interactive, counted: counted, decided: true}
}

// recordRunGovernance: a record/verify session comes up idle for the attach
// terminal (always interactive) and is a run the principal has going.
func recordRunGovernance(ceiling governanceCeiling) stepRunGovernance {
	return stepRunGoverned(ceiling, true, true)
}

// scanRunGovernance: a scan run is server-authored and unattachable
// (deny_interactive has nothing to say about it) but it IS one of the runs the
// principal has going, so the quota binds it. This closes a real gap:
// POST /workspaces/{id}/scan is member-reachable, it creates a run for
// that member, and until this it read no limit at all — a member at their cap
// could keep spawning scans.
func scanRunGovernance(ceiling governanceCeiling) stepRunGovernance {
	return stepRunGoverned(ceiling, false, true)
}

// harnessLoginGovernance: the container-login box, which is the ONE step lane
// whose answer differs from the rest.
//
// deny_interactive does NOT bind it, deliberately and narrowly. That limit is
// about a person getting a shell for their own workload; this box carries no
// workload, mounts nothing, mints nothing, and its "terminal" shows a device
// code and a verification URL — it is a credential-capture step WARDYN authors
// and auto-types, not the member's session. It is also the only way a principal
// under a per_user roster row can obtain model access at all, so refusing it
// there would wall a member out of the product with a limit aimed at something
// else entirely.
//
// max_concurrent_runs DOES bind it: a login sandbox is a real run, attributed to
// that person, holding a real slot for up to its idle cap.
func harnessLoginGovernance(ceiling governanceCeiling) stepRunGovernance {
	return stepRunGoverned(ceiling, false, true)
}

// operatorStepGovernance: a lane mounted operator-only, whose run is the
// DEPLOYMENT's diagnostic rather than any principal's work (the site-config
// proxy probe, the managed-harness login). Neither limit binds — and the
// resolved ceiling is carried anyway so the value still says which profile the
// decision was made against.
func operatorStepGovernance(ceiling governanceCeiling) stepRunGovernance {
	return stepRunGoverned(ceiling, false, false)
}

// stepRunCeilingLimits applies the Limits axis to one step lane's launch,
// scoped by that lane's own stepRunGovernance answer.
//
// The scoping rule, stated once here the way ceilingForDispatch states the deny
// axis's, so "absent row => absent behaviour" cannot be re-decided per call
// site: the Limits axis binds POST /runs (runs_create_validate.go) and every
// lane that reaches newStepRun. An unassigned principal has no profile, so
// there is no limit to read and no deployment-wide default to fall back on
// (the `all` assignment IS the opt-in).
//
// The MESSAGES are the frozen member copy from the create path, reused verbatim
// rather than reworded: one limit means one sentence wherever a member meets it,
// and a second wording for the same refusal is how "your profile denies this"
// stops being recognisable. The interactive sentence's tail ("Launch with a
// task, and without `--interactive`") does not fit an always-interactive route
// and a reword is FILED for the canon owner rather than applied here.
//
// A quota COUNT failure is a store error, not a refusal, and is returned as
// itself so the handler keeps answering 500 for it — an outage must not read as
// a policy decision.
func (s *Server) stepRunCeilingLimits(ctx context.Context, actor string, gov stepRunGovernance) error {
	if gov.ceiling.Unit == nil {
		return nil
	}
	name := gov.ceiling.Unit.Name
	ceiling := gov.ceiling
	// gov.interactive, not requestIsInteractive: whether a step lane opens an
	// attachable session is STRUCTURAL (a record session always does, a scan
	// never can), so the lane states it rather than the request shape implying
	// it — there is no request shape here to inspect.
	if ceiling.Limits.DenyInteractive && gov.interactive {
		//lint:ignore ST1005 canon member sentence (docs/design/governance-prompt.md limits table), pinned verbatim by governance_limits_test.go; it ends the way the doc writes it
		return recordCeilingError{fmt.Errorf("%w: interactive runs are not allowed by your governance profile %q, and a request with no task comes up interactive too. Launch with a task, and without `--interactive`.", errRecordCeilingLimit, name), s.ceilingPolicy(ctx, ceiling), ceiling.lockOf("deny_interactive")}
	}
	if limit := ceiling.Limits.MaxConcurrentRuns; limit > 0 && gov.counted {
		active, err := s.cfg.Store.CountActiveRunsBy(ctx, actor)
		if err != nil {
			return fmt.Errorf("count active runs: %w", err)
		}
		if active >= limit {
			return s.stepRunQuotaError(ctx, ceiling, limit, active)
		}
	}
	return nil
}

// stepRunQuotaError is a counted step run's refusal at max_concurrent_runs, with the count that refused it.
func (s *Server) stepRunQuotaError(ctx context.Context, ceiling governanceCeiling, limit, active int) error {
	//lint:ignore ST1005 canon member sentence (docs/design/governance-prompt.md limits table), pinned verbatim by governance_limits_test.go; it ends the way the doc writes it
	return recordCeilingError{fmt.Errorf("%w: too many runs at once (max %d) — your governance profile %q caps how many runs you can have going, and %d are still active. Stop one first.", errRecordCeilingLimit, limit, ceiling.Unit.Name, active), s.ceilingPolicy(ctx, ceiling), ceiling.lockOf("max_concurrent_runs")}
}

// stepRunInsertRefusal is a counted step run's insert error: the insert's own count of the person's runs, taken
// under the lock on them (store.ConcurrentRunLimitError), refuses as the count before it does; any other error is
// returned as it is.
func (s *Server) stepRunInsertRefusal(ctx context.Context, ceiling governanceCeiling, err error) error {
	var lim *store.ConcurrentRunLimitError
	if ceiling.Unit == nil || !errors.As(err, &lim) {
		return err
	}
	return s.stepRunQuotaError(ctx, ceiling, lim.Limit, lim.Active)
}

// recordSessionPolicy is the spec one record session launches under. EXTRACTED
// from launchRecordRun rather than written new: that function sits at the
// funlen ratchet (.golangci.yml, 150 non-comment lines), and the agent-roster
// check it gained is what forced a block out. Nothing about the policy changed —
// the comments are the originals, moved with the code they explain.
func (s *Server) recordSessionPolicy(ws types.Workspace, cc types.ConfinementClass, confined bool, trusted []string) types.RunPolicySpec {
	// A confined verify HOLDS an off-policy host at the door (wait_for_review:
	// the connection parks while the approval surfaces in the verify panel's
	// live strip; approve releases it, deny/timeout fails it). The old
	// deny_with_review here leaned on a stale "unattended probe must fail
	// fast" rationale — every session is interactive now (the operator drives
	// the attach terminal), so the operator IS present to decide, and a held
	// request that gets approved both completes in-flight AND lands as an
	// egress: requirement row via the decide() hook. A learning session
	// (allow-all) makes this inert.
	verifyFirstUse := types.FirstUseAlwaysDeny
	if confined {
		verifyFirstUse = types.FirstUseWaitForReview
	}
	return types.RunPolicySpec{
		MinConfinementClass: cc,
		// A confined replay session is default-deny, limited to AllowedDomains
		// (baseline clone/registry hosts ∪ the workspace's approved egress) — so
		// re-running the same steps proves they work under least privilege. A
		// learning session (open) allows all egress so the capture is complete.
		// Same interactive attach either way.
		AllowAllEgress: !confined,
		AllowedDomains: s.confinedEgressDomains(ws, trusted),
		// The operator's permanent per-workspace denies (Phase 4's `deny · always`)
		// must reach BOTH branches above, not just the confined AllowedDomains set —
		// deny beats allow_all_egress at the proxy (docs/POLICIES.md), so this line
		// is what actually stops the AllowAllEgress:true LEARNING session from
		// reaching (and then durably LEARNING — offering for promotion) a host the
		// operator already permanently blocked, which is exactly the branch that
		// looks least like it needs a deny-list. Raw column, not routed through
		// confinedEgressDomains: that helper's return stays allow-only (mirrors
		// unionWorkspaceEgress's contract) and there is no per-source deny contract
		// to fold the way the required-egress loop inside it folds allows.
		DeniedDomains: ws.DeniedEgress,
		// In a confined replay, an off-policy host ESCALATES to the operator instead
		// of a silent hard-deny — so a "bad curl" surfaces an approve/reject decision
		// in the record panel as it happens. Inert under allow-all, so it's a no-op
		// for a learning session. (Cloud-metadata / private IPs stay unconditionally
		// blocked regardless.)
		FirstUseApproval: verifyFirstUse,
		// Generous but FINITE idle cap — an abandoned open-egress recording
		// self-terminates (and revokes) instead of living forever.
		AutoStopAfterSec: int(recordInteractiveIdleCap.Seconds()),
	}
}

func (s *Server) launchRecordRun(ctx context.Context, actor string, ws types.Workspace, sessionKey, sessionLabel string, confined bool) (types.AgentRun, bool, error) {
	if s.cfg.Runner == nil {
		return types.AgentRun{}, false, fmt.Errorf("no runner configured")
	}
	// The workspace image this launch selects stays held until its dispatch returns (runner.HoldImages).
	ctx, releaseImages := runner.HoldImages(ctx)
	defer releaseImages()
	// The acting principal's ceiling, resolved FIRST — before the
	// import-step CAS claim below, so a refusal costs no state and needs no
	// abort().
	//
	// This lane builds its OWN spec and deliberately skips the member clamp:
	// AllowAllEgress = !confined is Record Mode's learning posture (every host
	// the task dials is captured), and its operator-credential injections are
	// what make a confined replay authenticate the way a real run does. Both
	// stay. What must NOT follow from them is that a profile-walled principal
	// gets a server-authored, allow-all, credentialed sandbox they can attach
	// to on demand.
	//
	// POST /workspaces/{id}/record IS OPERATOR-ONLY (routes.go), not a
	// security-tier route.
	// requireOperator gates on s.isOperator and effectiveCeiling short-circuits
	// on that SAME predicate, so every principal who reaches this function
	// arrives with Profile == nil. A security admin gets 403 at the door:
	// mounting the lane on securityOps would hand the tier that is defined never
	// to reach credential material or the host exactly both, which is why the
	// route did not move to make the guard live.
	//
	// stepRunCeilingLimits below is therefore a backstop rather than a live
	// gate on this route: it reads the two named limits (deny_interactive and
	// max_concurrent_runs) off a resolved profile, and returns nil at its first
	// line for the nil-Profile ceiling every operator resolves. A re-mount of the
	// route, or a second caller, is what meets it; it does NOT refuse a profile
	// that sets neither limit.
	//
	// Which walls ride along, named rather than implied — the earlier wording
	// ("the same walls as their ordinary runs") was true of one axis and false
	// of the other, which is how the gap survived review:
	//   - the DENY axis rides into dispatch and the re-assertion phase applies
	//     it there (runs_dispatch_ceiling.go), same phase as an ordinary run;
	//   - the member CLAMP is deliberately skipped, for the reason just given;
	//   - the LIMITS axis is applied BELOW, in this function. It is read nowhere
	//     else that this lane passes through: dispatch never reads it, and
	//     denyUserGovernance/denyUserRunQuota sit on POST /runs.
	//     The scoping rule, stated once here the way ceilingForDispatch states
	//     the deny axis's, so it cannot be re-decided per call site: the Limits
	//     axis binds POST /runs and this lane, and this lane binds it limit by
	//     limit (stepRunCeilingLimits). The member CLAMP it skips is not a limit
	//     and can never be one, so the clamp's absence is closed by the route's
	//     operator-only tier, not by this check.
	//     deny_task_mode_exec genuinely does not apply: a record session runs an
	//     agent, never `exec`.
	//
	// Unwalled principals thread nothing: no assignment ⇒ no denies ⇒ Record
	// Mode byte-for-byte unchanged, moat workflow intact.
	// Detach from request cancellation before the durable launch work + image
	// build: a client that walks away mid-build must not cancel it (dispatch's
	// own WithoutCancel lands too late to protect the pre-dispatch work above it).
	// The ceiling resolve below sits UNDER it — values are preserved, so the
	// principal still resolves, and a client disconnect can no longer turn into
	// a spurious ceiling failure.
	ctx = context.WithoutCancel(ctx)
	ceiling, cerr := s.effectiveCeiling(ctx)
	if cerr != nil {
		// Fail closed, the call effectiveCeiling's own doc makes: carrying on
		// would silently substitute the deployment ceiling for a profile that
		// may be far narrower — a widening caused by a database hiccup, on the
		// one lane that hands out an open-egress sandbox.
		return types.AgentRun{}, false, fmt.Errorf("resolve governance ceiling: %w", cerr)
	}
	// BEFORE the CAS claim below, so a refusal costs no state and needs no
	// abort() — the same reason the ceiling resolve sits where it does.
	if lerr := s.stepRunCeilingLimits(ctx, actor, recordRunGovernance(ceiling)); lerr != nil {
		return types.AgentRun{}, false, lerr
	}
	// The agent roster, on the one step lane it binds (agent_providers.go), and
	// HERE for the same reason as the two refusals above it: a refusal costs no
	// state. newStepRun hardcodes stepRunAgent and calls Store.CreateRun/
	// dispatchRun directly, so every server-launched lane bypasses
	// decodeAndValidateCreateRun's identical check — and a RECORD session is an
	// interactive MODEL run, so a codex-only org must not be able to record
	// through claude-code.
	//
	// The other step lanes are exempt, deliberately: scan, verify, Build and the
	// harness-login capture are non-model steps Wardyn authors for its own
	// purposes, and refusing them on an agent roster would make a login run —
	// the very thing that repairs a credential — unreachable.
	//
	// Returned BARE, never through abort(): abort belongs to failures of a run
	// that was already claimed and persisted, and routing an org-policy refusal
	// through it burned the workspace's active-run slot, wrote a failed record
	// result and called failAndRevoke on a run row that never existed — and put
	// the internal sentinel prefix ("agent not enabled: ") in front of the
	// member's sentence in the record panel, the one thing handleRecordWorkspace
	// strips before answering 422. Nothing this check reads is built yet.
	//
	// And provider admission, which earns its place here for every one of
	// the reasons above: a record session's clone URLs are derived from
	// ws.Sources by wireWorkspaceSource below — a PURE function with no *Server
	// and no site config in scope — so the call belongs at this call site, ahead
	// of the server-side build clone; a workspace onboarded before a provider row
	// narrowed it must not keep recording through it; and its refusal is bare and
	// pre-claim for the identical reasons.
	//
	// Three lines, and a helper for the two refusals they would otherwise be:
	// this function is at the funlen ratchet (.golangci.yml, 150 non-comment
	// lines), so the next lane to add a statement here extracts a block first —
	// which is what recordLaunchRefusals is.
	if rerr := s.recordLaunchRefusals(ctx, actor, ws, stepRunAgent); rerr != nil {
		return types.AgentRun{}, false, rerr
	}
	// A record session is a model run, so under a provider block it chooses a
	// provider like any other — refused bare and pre-claim, for the reasons
	// above.
	mp, merr := s.recordProviderChoice(ctx, actor, ws)
	if merr != nil {
		return types.AgentRun{}, false, merr
	}
	caps, cerr := s.cfg.Runner.Capabilities(ctx)
	if cerr != nil {
		return types.AgentRun{}, false, fmt.Errorf("runner capabilities unavailable: %w", cerr)
	}
	cc := bestClass(caps.ConfinementClasses)
	if cc == "" {
		return types.AgentRun{}, false, fmt.Errorf("runner declares no confinement class")
	}
	weakCC := cc == types.CC1
	// The session's policy, built one function over (recordSessionPolicy) and met with the agent rules BEFORE the
	// claim: an org-policy refusal is returned bare, never through abort(), for the reason given above.
	policy, merr := s.recordBoundPolicy(ctx, ceiling, s.recordSessionPolicy(ws, cc, confined, ceiling.Spec.AllowedDomains), cc, caps)
	if merr != nil {
		return types.AgentRun{}, false, merr
	}

	runID := uuid.New()
	_, release, err := s.claimImportStep(ctx, ws, runID)
	if err != nil {
		return types.AgentRun{}, false, err
	}
	startedAt := s.cfg.Now().UTC()
	failEntry := func(reason error) { s.failRecordEntry(ctx, ws.ID, sessionKey, sessionLabel, confined, runID, reason) }
	if _, _, perr := s.putRecordResult(ctx, ws.ID, sessionKey, RecordTaskResult{
		RunID: runID, Label: sessionLabel, Mode: recordModeInteractive, Confined: confined, Status: recordStatusRecording, StartedAt: startedAt,
	}, "", uuid.Nil); perr != nil {
		// An error does not say the entry was not stored (a hydration failure follows the update), so the entry
		// is failed too; where the write did not land, the fenced write finds no entry of this run and changes nothing.
		reason := fmt.Errorf("persist record state: %w", perr)
		failEntry(reason)
		return types.AgentRun{}, false, release(reason)
	}
	// A CreateGrant failure AFTER CreateRun (below) would otherwise orphan the
	// persisted RunPending run + leave its minted run token / eligible grants
	// un-revoked, so every failure path from here on returns through abort.
	abort := func(reason error) error {
		failEntry(reason)
		return release(reason)
	}

	run, runToken, err := s.newWorkspaceStepRun(ctx, runID, actor, "workspace record", ws, cc, recordRunGovernance(ceiling))
	if err != nil {
		return types.AgentRun{}, false, abort(err)
	}
	now := run.CreatedAt
	run.Interactive = true
	run.ModelProviderID = mp.provider.ID
	run.AutoStopAfterSec = policy.AutoStopAfterSec // reaper reads the run row
	cloneURLs, ephemeralDirs, werr := wireWorkspaceSource(&run, &policy, ws)
	if werr != nil {
		// A refused source target leaves no row, so the release's cascade never runs: the identity is revoked here.
		s.cfg.Identity.RevokeRun(ctx, runID) //nolint:errcheck // best-effort cleanup of the minted-but-unused token
		return types.AgentRun{}, false, abort(werr)
	}
	// The workspace's REQUIRED contract rows ride a session the SAME way they
	// ride a real run: a confined replay whose install step needs
	// Artifactory (say) or a declared secret must reach AND authenticate to
	// it, not merely reach it — without this the held-then-approved request
	// the operator approves below goes out credential-less and 401s, and the
	// approve hook (learnVerifyEgress) durably writes a DUPLICATE egress: row
	// for a host a integration: or secret: row already provides. Folded
	// through the SAME chokepoint a real run uses (applyWorkspaceRequirements,
	// runs_create.go) — not a hand-rolled integration:-only loop, which
	// silently dropped required secret: rows even though the Verify carry
	// card promises "N required secrets ride proxy-side". nil
	// selections: only Required rows apply — a confined replay has no per-run
	// optional opt-in surface. Independent of the LLM mode below — a
	// requirement credential is never skipped just because this session
	// happens to be subscription-mounted.
	//
	// Folded before the run row is written: the fold refuses a write: row that
	// would make a member's directory writable past the member writable roots,
	// and a refused session leaves no run behind.
	before := len(policy.EligibleGrants)
	// Held to the launching operator's ceiling, as recordSessionPolicy's confinedEgressDomains is: a
	// required row the ceiling does not cover must not come back into the replay's AllowedDomains here.
	bound := &egressBound{trusted: ceiling.Spec.AllowedDomains}
	reqEvents, refusal := s.applyWorkspaceRequirementsFor(ctx, nil, &policy, "claude-code", []types.Workspace{ws}, []types.Workspace{ws}, nil, bound)
	if refusal != nil {
		// A refused requirement leaves no row either.
		s.cfg.Identity.RevokeRun(ctx, runID) //nolint:errcheck // best-effort cleanup of the minted-but-unused token
		return types.AgentRun{}, false, abort(refusal)
	}
	for _, warn := range bound.dropped {
		slog.WarnContext(ctx, "wardynd: "+warn, slog.String("run_id", runID.String()))
	}
	created, err := s.createRun(ctx, run)
	if err != nil {
		// A row the insert stored, its commit landed with the reply lost, is failed here so its slot is freed; with no
		// row the identity minted for the run is revoked.
		// The entry first, then the settle that ends the run: a read repair between the two would otherwise finalize
		// it with the generic hint.
		reason := fmt.Errorf("create record run: %w", s.stepRunInsertRefusal(ctx, ceiling, err))
		failEntry(reason)
		s.settleRefusedInsert(ctx, runID, err, "the recording session could not start")
		return types.AgentRun{}, false, release(reason)
	}
	// Clone grants only AFTER the run row exists — credential_grants.run_id has an
	// immediate FK to agent_runs(id). Only the FIRST repo source's clone gets an
	// auto-minted credential (see wireWorkspaceSource's doc comment) — matches
	// the pre-composition-model single-source behavior; an additional repo
	// source needs its own pre-existing access until multi-repo grant minting
	// is wired.
	var primaryCloneURL string
	if len(cloneURLs) > 0 {
		primaryCloneURL = cloneURLs[0]
	}
	ghGrantID, sshGrants, gerr := s.workspaceSourceGrants(ctx, runID, now, primaryCloneURL)
	if gerr != nil {
		return types.AgentRun{}, false, abort(fmt.Errorf("create record clone grants: %w", gerr))
	}

	// Record in the built devcontainer image so the task actually runs (its
	// toolchain isn't in the convention agent image) — same lane as verify.
	image, arches, ierr := s.workspaceRunImage(ctx, runID, ws)
	if ierr != nil {
		return types.AgentRun{}, false, abort(ierr)
	}
	// A prewrapped image's checked architectures go on the run before dispatch, which places it by them.
	if arches != nil {
		if err := s.cfg.Store.SetRunImageArches(ctx, runID, arches); err != nil {
			return types.AgentRun{}, false, abort(fmt.Errorf("record the prewrapped image's architectures: %w", err))
		}
		created.ImageArches = arches
	}

	// The chosen model provider's host joins at dispatch, like any run's; it is
	// part of the harness the operator configured, not per-workspace app egress
	// they approve.
	var injections []runner.InjectionGrant

	// Audited the way POST /runs audits them, before any grant is minted.
	s.recordCreateFolds(ctx, runID, reqEvents)
	minted, ierr := s.mintRecordAPIKeyInjections(ctx, runID, now, policy.EligibleGrants[before:])
	if ierr != nil {
		return types.AgentRun{}, false, abort(fmt.Errorf("create requirement grant: %w", ierr))
	}
	injections = append(injections, minted...)
	llmMode := recordSessionModelAccess(mp)

	// Save the resolved auth mode + model onto the session entry so it's visible and a
	// later confined replay reflects the SAME provider the operator configured (not a
	// guess). Guarded on `recording`: a superseding re-record must not resurrect this
	// entry.
	_, _, _ = s.putRecordResult(ctx, ws.ID, sessionKey, RecordTaskResult{
		RunID: runID, Label: sessionLabel, Mode: recordModeInteractive, Confined: confined,
		Status: recordStatusRecording, StartedAt: startedAt,
		LLMMode: llmMode,
		Caveats: repoDevcontainerImageCaveats(ws, image == agentImage("claude-code", s.cfg.AgentImages)),
	}, recordStatusRecording, runID)

	// Sessions are interactive (the operator drives the activity in the attach
	// shell); no auto command plan. The `--idle` path clones the repo + attaches.
	// adoEntraUngraded: the record/verify session door runs no autonomy gate —
	// it is operator-only and no rubric caps it — so there is no frozen grade
	// for dispatch to hold the Azure DevOps lane to.
	result := s.dispatchAndSettle(ctx, created, ceilingForDispatch(ceiling, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken:           runToken,
		Image:              image,
		Policy:             policy,
		FirstGitHubGrantID: ghGrantID,
		GitGrants:          gitBrokerGrant(primaryCloneURL, ghGrantID),
		SSHGrants:          sshGrants,
		Injections:         injections,
		Interactive:        true,
		// A record/verify session runs ONE workspace — its scans decide the
		// toolchain env, same rule as an ordinary workspace run.
		Toolchains: runToolchainNeeds([]types.Workspace{ws}),
		// Any ephemeral source's scratch target — wireWorkspaceSource's doc
		// comment — surfaced the same way the ordinary create-run path does.
		EphemeralDirs: ephemeralDirs,
		// A member-owned workspace's local_dir stays inside that member's roots
		// even on an ADMIN-launched record/verify session: the SOURCE was
		// member-authored, so the bind-time gate follows the source rather than
		// the launcher. The zero posture for an operator-owned workspace (today's
		// path) — and even for a member's, it gates that workspace's OWN binds
		// only, never the session's operator-staged credential mounts.
		UserMounts: s.userMountPosture([]types.Workspace{ws}),
	})
	return result, weakCC, nil
}
