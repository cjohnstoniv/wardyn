// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// imageBuildTimeout bounds a per-run sandbox image build (BYOI wrap, devcontainer,
// workspace profile). The build is detached from the request ctx so a client
// disconnect cannot abort it — which leaves it needing a deadline of its own, or a
// wedged docker pull would hold the detached launch forever. Generous: a cold
// devcontainer build pulls a base image and runs the repo's full setup.
const imageBuildTimeout = 30 * time.Minute

const (
	// createRunGrantAbortHint is the failure_hint a run carries when POST /runs
	// answered 500 AFTER the run row existed: the row is persisted and the
	// identity already minted, so the compensator has to say WHY the badge reads
	// FAILED. The driver's own error text is in the 500 body and in the audit
	// row; this is the one line the console shows under the badge.
	createRunGrantAbortHint = "The run's credential grants could not be recorded, so it was never started"
	// createRunComponentsAbortHint is the same for the run's component snapshot.
	createRunComponentsAbortHint = "The run's components could not be recorded, so it was never started"
	// createRunHarnessesAbortHint is the same for the run's harness set.
	createRunHarnessesAbortHint = "The run's harnesses could not be recorded, so it was never started"
	// createRunKeepAbortHint is the same for the drive keep_work_folder makes.
	createRunKeepAbortHint = "The drive for the run's work folder could not be made, so it was never started"
	// devcontainerNoBuilderWarning is the 201 warning for a devcontainer_repo run
	// on a deployment with no image builder wired: the build silently fell
	// through to the convention image, which is a different sandbox from the one
	// the caller asked for. Not a refusal — a hard fail would break every
	// no-builder deployment that has been launching this way.
	devcontainerNoBuilderWarning = "devcontainer_repo was ignored: no image builder is wired, so this run launches on the convention agent image instead of a devcontainer build"
)

// createRunRequest is the POST /api/v1/runs body. It is a TYPE ALIAS for the
// public SDK's request DTO — the SDK's declaration IS the server's declaration,
// so the wire contract is single-sourced and the compiler (not a parity test)
// enforces that the CLI, the SDK, and this handler all read/write the same
// fields. Field docs live on pkg/client.CreateRunRequest. The compile-time
// identity is pinned by TestCreateRunRequest_IsClientDTOAlias
// (internal/api/dto_alias_test.go); reverting this to a struct breaks that test.
type createRunRequest = client.CreateRunRequest

// parseConfinementClass validates a create-run request's confinement_class. An
// empty string is allowed (the caller inherits the policy minimum). A non-empty
// value must be one of the known classes (types.CC1/CC2/CC3); anything else is
// rejected (ok=false) so the handler can fail closed with HTTP 400.
func parseConfinementClass(s string) (types.ConfinementClass, bool) {
	if s == "" {
		return "", true
	}
	cc := types.ConfinementClass(s)
	if cc.Rank() == 0 { // unrecognised values rank 0 — see ConfinementClass.Rank
		return "", false
	}
	return cc, true
}

// warnWorkspaceCollision returns an advisory (never-blocking) warning when
// another non-terminal run already operates on workspacePath — two independent
// agents sharing a host directory could interfere — and records a collision
// audit event. Best-effort: an empty path, a store list error, or no collision
// yields no warning and the run still launches.
//
// The read is the question, not the whole table: the predicate is two
// columns, and Postgres can answer it with a WHERE (ActiveRunsAtPathReader)
// rather than a Seq Scan plus a full sort of agent_runs on EVERY run create,
// over a table nothing prunes and no retention policy bounds, to produce a
// sentence that is usually not printed. The in-Go fallback below exists for
// the test doubles that are not PG: the answer is identical either way, which
// is what makes an unconditional fallback safe here and not on the
// ownership-scoped list.
func (s *Server) warnWorkspaceCollision(r *http.Request, runID uuid.UUID, workspacePath string) []string {
	if workspacePath == "" {
		return nil
	}
	ctx := r.Context()
	// Two lists, and the split is the point. `others` is every colliding run and
	// belongs to the AUDIT row: an operator investigating two agents that fought
	// over a directory needs all of them, and that row is written by wardynd
	// (ActorSystem) for operators, not returned to the caller. `visible` is what
	// this CALLER may already see — the ownsRunOrAdmin rule handleObservedEgress
	// applies to the same class of cross-user run telemetry — and it is the only
	// half that reaches the response.
	//
	// This response must never enumerate every active run id at the path: any
	// member could otherwise learn another principal's run ids (and, by
	// repeating the create, watch them come and go) from an ADVISORY sentence.
	var others, visible []string
	note := func(e types.AgentRun) {
		others = append(others, e.ID.String())
		if s.ownsRunOrAdmin(r, e) {
			visible = append(visible, e.ID.String())
		}
	}
	if pr, ok := s.cfg.Store.(store.ActiveRunsAtPathReader); ok {
		active, lerr := pr.ActiveRunsAtWorkspacePath(ctx, workspacePath)
		if lerr != nil {
			return nil
		}
		for _, e := range active {
			// The state and the path are the STORE's now; only "not me" is left,
			// and it stays here because the run being created is this handler's
			// fact rather than a column the query could have filtered on.
			if e.ID != runID {
				note(e)
			}
		}
	} else {
		existing, lerr := s.cfg.Store.ListRuns(ctx)
		if lerr != nil {
			return nil
		}
		for _, e := range existing {
			if e.ID != runID && e.WorkspacePath == workspacePath && !isTerminalRunState(e.State) {
				note(e)
			}
		}
	}
	if len(others) == 0 {
		return nil
	}
	// Audited whenever it happens, not only when it is said out loud: the
	// operator's record of a collision must not shrink because the caller who
	// caused it owns none of the runs it collided with.
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.workspace.collide",
		workspacePath, "success", mustJSON(map[string]any{"other_runs": others})))
	if len(visible) == 0 {
		// Nothing to name that this caller may see. The advisory sentence is
		// canon and names its ids, so it is not re-worded here to carry a bare
		// count — a member-facing string change is the canon pass's, and it is
		// filed as one.
		return nil
	}
	return []string{fmt.Sprintf(
		"host workspace %q is already in use by %d active run(s) (%s); independent agents sharing a directory can interfere — proceeding anyway",
		workspacePath, len(visible), strings.Join(visible, ", "))}
}

// handleCreateRun validates policy, gates on confinement class against what the
// runner can actually enforce (fail closed), persists the run + its grants,
// mints the run identity, and (if a runner is wired) dispatches the sandbox.
// Without a runner the run stays PENDING with a clear status message (headless
// API-only operation is allowed for v0).
// refuseCreatedRun answers a run insert that failed: it settles the run the insert may have stored and the
// identity minted for it (settleRefusedInsert), then answers a pool refusal when the insert lost to a pool
// change, or a server error.
func (s *Server) refuseCreatedRun(w http.ResponseWriter, r *http.Request, runID uuid.UUID, pool types.ResolvedRunnerPool, err error) {
	s.settleRefusedInsert(r.Context(), runID, err, createRunInternalError)
	// A later request took this one's Idempotency-Key over, so its run is the key's.
	if errors.Is(err, store.ErrRunCreateKeySuperseded) {
		writeRunCreateKeyInFlight(w)
		return
	}
	if errors.Is(err, store.ErrRunnerPoolStale) {
		writePoolRefusal(w, runnerpool.Refusal{Reason: runnerpool.ReasonStale, Name: pool.Name})
		return
	}
	// The portal was revoked between the drive check and the insert: as every request of a revoked portal is answered.
	if errors.Is(err, store.ErrPortalRevoked) {
		writePortalRevoked(w)
		return
	}
	if errors.Is(err, store.ErrRunInputUnavailable) {
		writeRunInputUnavailable(w)
		return
	}
	// The parent or an ancestor ended between the checks and the insert.
	if errors.Is(err, store.ErrRunParentEnded) {
		writeErrorReason(w, http.StatusConflict, reasonChildRunParentEnded, childRunParentEndedMsg)
		return
	}
	// The lineage CHECK held a child past the deepest generation a tree has.
	if errors.Is(err, store.ErrRunChildDepth) {
		writeErrorReason(w, http.StatusConflict, reasonChildRunDepthExceeded, childRunDepthExceededMsg)
		return
	}
	if refusal := insertRoomRefusal(err, pool); refusal != nil {
		refusal.write(s, w, r)
		return
	}
	writeServerError(w, r, "create run", err)
}

func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	var asked []byte                                       // the request as asked, for the launch intent (launch_intent.go)
	r = withContextChoiceSlot(withAskedRequest(r, &asked)) // the slot is filled once the body is decoded (decodeAndValidateCreateRun)
	if s.refuseAdminViewLaunch(w, r) {
		return
	}
	r, ok := s.admitBreakGlass(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	req, ceiling, reqCC, taskWarning, ok := s.decodeAndValidateCreateRun(w, r)
	if !ok {
		return
	}
	// The request as the fold first sees it, kept for a launch that waits: the start folds it afresh.
	// Marshalled now because the fold may rewrite parts of what the request points at.
	original, _ := json.Marshal(req) //nolint:errcheck // a request that just decoded marshals

	// Every gate between the decoded request and the mint is the shared fold's
	// (runFoldSteps), the same sequence Review and the policy preview run. It
	// writes its own refusal and stops on false, before any identity or row.
	f, ok := s.foldRunRequest(w, r, foldCreate, &req, ceiling, reqCC)
	if !ok {
		return
	}
	// A child run's repositories and mounts are within its parent's (its whole policy is compared again at dispatch).
	if childRunFrom(ctx).widenRefusal(f.spec).write(s, w, r) {
		return
	}
	// mpChoice is this run's only source for ModelProviderID and the run.create
	// snapshot (#527), with a zero provider when none serves this agent.
	spec, wsRefs, comps, enforced, mpChoice, autonomy := f.spec, f.wsRefs, f.comps, f.enforced, f.mpChoice, f.autonomy
	// resolveRunPolicy's clamp and capability notes ride the 201 and the
	// run.create row; a member's bounded Azure DevOps list joins them (#1384).
	policyWarns := doorPolicyWarns(f.policyWarns, f.adoNarrowed, f.adoDecline)

	// The primary host workspace directory this run will operate in (if any), used
	// below to DISCOURAGE — warn, never block — sharing a directory with another
	// active run.
	workspacePath := primaryWorkspacePath(spec)

	createdByType, createdBy := actorFromRequest(r)
	runID := uuid.New()
	// The run's one target is chosen from its own id, before an identity exists to leak on a refusal.
	placed := types.AgentRun{ID: runID}
	childRunFrom(ctx).preferRunner(&placed)
	// A window at start is opened under the grant this create leaves (macWindowRecordPending), judged again at the open.
	if f.place.apply(&placed, enforced).write(s, w, r) || s.macWindowRecordPending(w, r, runID, req.DesktopWindow, createdByType, createdBy, true) {
		return
	}
	if s.runInputsRefusal(ctx, req, types.AgentRun{CreatedBy: createdBy, ConfinementClass: enforced}, f.place).write(s, w, r) {
		return
	}
	if childRunFrom(ctx).placementRefused(w, placed, f.queued) {
		return
	}
	intent := launchIntentFor(asked)
	// A run bound for a capped pool waits for a slot instead of starting: nothing is minted, renewed or
	// delivered for it, and the start does all of that when the pool has room.
	if f.queued {
		now := s.cfg.Now().UTC()
		row := newRunRow(ctx, runRowInput{runID: runID, now: now, createdBy: createdBy, req: req, f: f, placed: placed,
			enforced: enforced, workspacePath: workspacePath, runnerTarget: s.cfg.RunnerTarget, traceID: s.runTraceID(ctx)})
		row.LaunchIntent = intent.doc
		if ceiling.Unit != nil {
			row.ConcurrentRunLimit = ceiling.Limits.MaxConcurrentRuns // a waiting run counts toward it, as one going does
		}
		queuedCreate{run: row, req: req, original: original, f: f, reqCC: reqCC, createdByType: createdByType,
			taskWarning: taskWarning, workspacePath: workspacePath, intent: intent}.answer(s, w, r)
		return
	}
	// Subject vs attribution: createdBy is the ATTRIBUTION — the run row's
	// CreatedBy, the sponsor claim, every audit actor — and in LocalMode it may be
	// the DEV-ONLY X-Wardyn-Principal header. The SUBJECT is what selects the
	// secret namespace at mint/inject time, so it comes from runIdentitySubject,
	// which no request header can move.
	operatorOwned := operatorOwnedRequest(ctx)
	// The sponsor claim is the accountable person: createdBy for a person, the sponsor for a service identity.
	id, err := s.mintRunIdentity(ctx, runID, launchWorkloadFrom(ctx), runIdentitySubject(ctx, createdBy), requestSponsor(ctx, createdBy), operatorOwned)
	if err != nil {
		writeServerError(w, r, "mint run identity", err)
		return
	}

	now := s.cfg.Now().UTC()
	run := newRunRow(ctx, runRowInput{runID: runID, now: now, createdBy: createdBy, req: req, f: f, placed: placed,
		enforced: enforced, workspacePath: workspacePath, runnerTarget: s.cfg.RunnerTarget, traceID: s.runTraceID(ctx)})
	run.State, run.SPIFFEID = types.RunPending, id.SPIFFEID
	childRunFrom(ctx).stamp(&run)
	s.captureRunLimits(&run, ceiling, &f.end)
	if ceiling.Unit != nil {
		run.ConcurrentRunLimit = ceiling.Limits.MaxConcurrentRuns
	}
	run.LaunchIntent = intent.doc
	created, err := s.createRun(ctx, run)
	if lim := (*store.ConcurrentRunLimitError)(nil); errors.As(err, &lim) {
		// The insert counted the person's runs under the lock on them and found them at the limit.
		s.cfg.Identity.RevokeRun(context.WithoutCancel(ctx), runID) //nolint:errcheck // best-effort cleanup of the minted-but-unused token
		s.runQuotaDenial(r, ceiling, lim.Active).write(s, w, r)
		return
	}
	if err != nil {
		s.refuseCreatedRun(w, r, runID, f.place.pool, err)
		return
	}
	s.recordPolicyApplyAudits(ctx, f.source)

	// From here on a run row exists, so no early return may simply answer and
	// walk away: the row is PENDING, the identity minted above is live, and
	// nothing downstream will notice — finalizeUndispatchedRuns only reaps it
	// after undispatchedGrace. Every post-CreateRun early return goes
	// through abort, which is the same compensation launchRecordRun's own
	// abort() has made (workspace_run_launch.go, pinned by
	// TestLaunchRecordRun_CreateGrantFailureFinalizesRun).
	//
	// WithoutCancel lives INSIDE the closure, not at the client-disconnect
	// detach further down: the compensator runs on the REQUEST's context, and a
	// 500 is very often being answered to a client that has already gone — its
	// cancelled ctx cannot write the FAILED state the compensator exists to
	// write, so the run would strand PENDING with un-revoked credentials on
	// exactly the path this closure exists for. Detaching here and again below
	// is harmless (WithoutCancel of a detached ctx is a no-op in effect) and
	// keeps the two concerns independent.
	abort := s.abortHalfBuiltRun(ctx, runID, f.keep != nil)

	// The kept work folder's drive, counted again at the insert: a race past the
	// fold's count is refused here and the run is never started.
	if !s.keepWorkFolderOrAbort(w, r, f.keep, created, abort) {
		return
	}

	// The components this run launched with, recorded before anything else is
	// built on the row: a revive re-checks the doors they needed from this
	// snapshot, so a run that could not record it must not start.
	if err := s.persistRunComponents(ctx, runID, comps); err != nil {
		abort(createRunComponentsAbortHint)
		writeServerError(w, r, "record run components", err)
		return
	}
	// The same for the harness set: it is the run's authorisation record of
	// every harness and the provider each was granted.
	if err := s.persistRunHarnesses(ctx, runID, f.harnesses); err != nil {
		abort(createRunHarnessesAbortHint)
		writeServerError(w, r, "record run harnesses", err)
		return
	}

	// resolveRunPolicy's own notes come FIRST: they are the ones that say the
	// run is narrower than what the caller asked for, and launch is the ONLY
	// place a member sees that — preflight, which carries the same notes, is
	// never called by the console. The strings are
	// narrowUserInlinePolicy's/filterUserGrants' own: they name the kind
	// and the dropped VALUE (a host, a secret NAME), never a secret value.
	warnings := withUnpublishedImageWarning(append(policyWarns, s.warnWorkspaceCollision(r, runID, workspacePath)...), req.Agent, s.cfg.AgentImages)
	if taskWarning != "" {
		warnings = append(warnings, taskWarning)
	}
	// The autonomy gate's own sentences (a derived hold; an agent with no
	// agent-side tool-approval lane), raised before the run id existed and
	// carried here — this is the only channel that reaches the caller.
	warnings = append(warnings, f.autonomyWarns...)
	// …and the managed-settings one, read off the run's bound runner and the
	// settled tool lane, which the gate above could not see.
	warnings = append(warnings, s.managedSettingsUndeliveredWarning(ctx, managedSettingsRun{req: &req, spec: spec, harnesses: f.harnesses, level: autonomy.Level,
		locked: ceilingForDispatch(ceiling, f.adoGrade, f.bedrockGrade).agentGuardrailLocks, class: enforced, place: f.place, comps: comps}, &run)...)
	// The two things provider admission ADMITTED rather than refused; see
	// repoSourceWarnings.
	warnings = append(warnings, s.repoSourceWarnings(ctx, runID, spec, req)...)
	// The fit warnings, then whether its runner will start it without call tracing (dispatchTraceDrop).
	warnings = append(append(warnings, f.fitWarnings...), s.traceDropWarning(created)...)
	// The end as stored: the insert decides it again on the database's clock (store stampRunTimes).
	warnings = append(append(warnings, f.end.warnings(created)...), serviceCreateWarnings(run)...)

	// The requirements fold that ran ABOVE the confinement floor, audited now
	// that the run id exists. See recordCreateFolds.
	s.recordCreateFolds(ctx, runID, f.reqEvents)

	// Persist the eligibility records + derive the non-secret sandbox wiring
	// (github/git_pat/ssh grant ids, api_key proxy injections, SCM egress) —
	// see persistRunGrants. A grant write failure has already answered 500.
	gw, grantWarnings, ok := s.wireRunGrants(ctx, w, r, run, now, spec, req, comps, f.localDelivery)
	if !ok {
		abort(createRunGrantAbortHint)
		return
	}
	warnings = append(warnings, grantWarnings...)

	// credentialConfinementAdvisory (#150): a run whose model credential just
	// graded as the captured-AWS-SSO lane (f.modelCred.Kind, stepModelProvider) but
	// whose enforced confinement is weaker than CC3 gets that said on every
	// surface a person or an incident review reads — the 201, and (below) the
	// audit row's closed-vocabulary credential_confinement field. WARN, never
	// refuse: RequiredConfinementFloor above is untouched, on purpose.
	warnings, belowFloor := appendCredentialConfinementAdvisory(warnings, spec, enforced, f.modelCred.Kind)

	draftedID, draftedBy, _ := s.assistantProvenance(r, types.AssistantTargetRun, "create", provenanceNewKey)
	createData := s.runCreateAuditData(ctx, runCreateAudit{drafted: draftedID, draftedBy: draftedBy, req: req, f: f, created: created, enforced: enforced, reqCC: reqCC,
		jti: id.JTI, policyWarns: policyWarns, autonomy: autonomy, belowFloor: belowFloor, mpChoice: mpChoice, gw: gw, comps: comps,
		intent: intent, runID: runID, createdByType: createdByType, createdBy: createdBy})
	s.recordRunCreate(ctx, created, run.UserType, createdByType, createdBy, comps, createData)

	// Model-resolution fail-fast, as a warning; see noModelAccessWarning.
	warnings = append(warnings, noModelAccessWarning(req, mpChoice)...)

	// Widen the RESOLVED spec's egress from the deterministic operator-trusted
	// sources (onboarded-workspace registries, site-config SCM hosts, the SSH and
	// ADO SCM lanes) — never the LLM; see unionRunEgress.
	s.unionRunEgress(ctx, runID, &spec, gw, wsRefs, req.Repo, f.scmSite, f.directGitHubAdded, comps, f.ceiling.Spec.AllowedDomains)

	// …and say so when one of those operator-approved workspace hosts is walled
	// off by the caller's own governance profile. The union above still happened
	// and the deny still wins at the proxy: this is the sentence that keeps the
	// mid-run refusal from arriving as a support ticket.
	warnings = append(warnings, warnCeilingDeniedWorkspaceEgress(ceiling, wsRefs)...)

	// …and the LATE drop nothing else says: a STORED policy is handed to dispatch
	// verbatim (resolvePolicy), so a workspace_repos target the write door now
	// refuses — /home/agent/drive, a reserved path — still reaches
	// buildRepoRecords, which drops the repo. Without this, that would produce
	// a 201, an empty WARDYN_REPOS and an agent hunting for a repo that was
	// never cloned.
	// Same inputs dispatch will use (run.Repo is req.Repo), so the sentence and
	// the drop cannot disagree. Inline policies are unaffected: they still 400.
	// The no-builder devcontainer fall-through follows it (appendLateCreateWarnings).
	warnings = s.appendLateCreateWarnings(warnings, req, spec)

	// The split point: the run row exists and every refusal above has answered.
	// Nothing below can become a 4xx, so the caller gets its run now and the
	// image build + dispatch continue server-side (runs_create_launch.go).
	s.answerCreatedRun(w, r, created, warnings, ceiling, &f.place.applied, f.adopted, f.adoptionTicket, enforced)
	launch := f.launch(req, spec, ceiling, gw, id.Token, created)
	launchCtx := context.WithoutCancel(ctx)
	s.goBackground(func() { s.finishCreateRunLaunch(launchCtx, launch) })
}

// doorPolicyWarns is the fold's policy notes, then the Azure DevOps lane's own. They are appended per door,
// not in the step: each door's warning order differs.
func doorPolicyWarns(warns []string, narrowed string, decline adoLaneDecline) []string {
	if narrowed != "" {
		warns = append(warns, narrowed)
	}
	if decline != "" {
		warns = append(warns, decline.sentence())
	}
	return warns
}

// recordRunCreate writes the run.create row, under a child run's parent where there is one, and the run's
// created event.
func (s *Server) recordRunCreate(ctx context.Context, created types.AgentRun, userType string, createdByType types.ActorType,
	createdBy string, comps runComponents, data map[string]any,
) {
	childRunFrom(ctx).auditInto(data)
	auditType, auditActor := childRunFrom(ctx).auditActor(createdByType, createdBy)
	s.recordAudit(ctx, s.auditEvent(&created.ID, auditType, auditActor, "run.create",
		created.ID.String(), "success", mustJSON(withRunUserType(ctx, userType, data))))
	s.auditRunCreated(ctx, created, createdByType, createdBy, comps)
}

// appendLateCreateWarnings adds the repositories a stored policy's targets drop (buildRepoRecords) and the
// no-builder devcontainer fall-through, which is otherwise visible only as an INFO setup row no CLI or API
// caller ever reads, so it rides the 201: the only channel this door has.
func (s *Server) appendLateCreateWarnings(warnings []string, req createRunRequest, spec types.RunPolicySpec) []string {
	_, repoDrops := buildRepoRecords(req.Repo, spec.WorkspaceRepos)
	return s.appendDevcontainerNoBuilderWarning(append(warnings, repoDrops...), req)
}

// answerCreatedRun writes the 201. An adopted run's ticket is shown here and nowhere else: not in the audit
// row, a log line, a kept answer or a later read.
func (s *Server) answerCreatedRun(w http.ResponseWriter, r *http.Request, created types.AgentRun, warnings []string,
	ceiling governanceCeiling, applied *client.AppliedResources, adopted *types.RunPodAdoption, ticket string,
	enforced types.ConfinementClass,
) {
	w.Header().Set("Location", s.cfg.BasePath+"/api/v1/runs/"+created.ID.String())
	resp := createRunResponse{AgentRun: created, Warnings: warnings,
		WarningContext: s.warningContexts(r.Context(), ceiling, warnings), ResourcesApplied: applied}
	if adopted != nil {
		resp.AdoptionTicket, resp.Adoption = ticket, s.adoptionView(r.Context(), created.ID, enforced, *adopted)
	}
	writeJSON(w, http.StatusCreated, resp)
}

// wireRunGrants persists the run's eligibility records and derives the non-secret sandbox wiring
// (persistRunGrants), then applies the lanes' honesty rules: a credential lane the deployment's
// provider row does not permit was not wired, and the sentences say so; the SSH lane is dropped for
// agents with no SSH clone lane (codex-cli) and BYOI images are advised about the required tools; and
// the run's declared GitHub clone set is mapped to its github grant so the proxy's /wardyn/gh/ route
// serves exactly these repos (github.com is dropped from egress; an un-granted github repo is denied).
// Create and the pool queue's start wire a run the same way. A grant write failure has already
// answered 500 (ok is false).
func (s *Server) wireRunGrants(ctx context.Context, w http.ResponseWriter, r *http.Request, run types.AgentRun, now time.Time, spec types.RunPolicySpec,
	req createRunRequest, comps runComponents, delivery localJudgement,
) (grantWiring, []string, bool) {
	// A run whose capabilities leave out code_write gets read-only GitHub tokens, and its proxy
	// refuses the push itself (gitPushWithheld).
	withheld, refusal := s.gitPushWithheldFor(ctx, run, spec)
	if refusal.write(s, w, r) {
		return grantWiring{}, nil, false
	}
	if withheld.github {
		spec.EligibleGrants = readOnlyGitHubGrants(spec.EligibleGrants)
	}
	gw, ok := s.persistRunGrants(ctx, w, r, run.ID, now, spec, run.Placement, delivery)
	// The git broker's repositories, then the GitHub CLI's grants over them.
	if !ok || !s.persistGitHubCLIGrants(ctx, w, r, run, now, req.Repo, spec.WorkspaceRepos, spec.GitHubCapabilities, comps, &gw) {
		return grantWiring{}, nil, false
	}
	gw.gitPushWithheld = withheld.hosts(gw.adoGitHosts)
	warnings := append([]string(nil), gw.warnings...)
	warnings = append(warnings, s.applySSHLaneWarnings(ctx, req, run.ID, &gw)...)
	return gw, warnings, true
}

// runRowInput is what newRunRow reads: the fold's outputs and the door's own facts.
type runRowInput struct {
	runID         uuid.UUID
	now           time.Time
	createdBy     string
	req           createRunRequest
	f             runFold
	placed        types.AgentRun
	enforced      types.ConfinementClass
	workspacePath string
	runnerTarget  string
	traceID       string // the run's trace id, "" for an untraced run
}

// newRunRow is the run row a launch inserts, without its state, its identity and the limits it
// captures: create sets them (PENDING, the minted SPIFFE ID, captureRunLimits) and the pool queue
// leaves them to the start (QUEUED, no identity, nothing captured). One literal for both doors, so a
// waiting run carries exactly the facts a running one does.
func newRunRow(ctx context.Context, in runRowInput) types.AgentRun {
	req, f, placed := in.req, in.f, in.placed
	operatorOwned := operatorOwnedRequest(ctx)
	governed := !f.ceiling.Operator
	service, _ := frozenRunService(req.Service)                               // serviceRefusal has already held it valid
	imageInput := f.windowsImageInput(createDigestInput(req, f.carriedImage)) // what the digest rule was asked about, for a revive to ask again
	return types.AgentRun{
		ID:               in.runID,
		CreatedAt:        in.now,
		UpdatedAt:        in.now,
		CreatedBy:        in.createdBy,
		HumanAuthor:      requestSponsor(ctx, in.createdBy),
		Agent:            req.Agent,
		Repo:             req.Repo,
		Task:             req.Task,
		Title:            strings.TrimSpace(req.Title),
		Description:      strings.TrimSpace(req.Description),
		PolicyID:         f.policyID,
		ConfinementClass: in.enforced,
		RunnerTarget:     in.runnerTarget,
		Interactive:      req.Interactive,
		InputIDs:         req.Inputs,
		MachineKind:      types.MachineKind(req.MachineKind).Normalize(),
		GPU:              types.GPUKind(req.GPU),
		Image:            f.windowsRef,          // a Windows VM run's registered ref, which its insert takes a seat by; "" otherwise
		VMMachine:        macOSBaseMachine(req), // a macOS VM's picked base, until the Mac records its machine
		Experience:       req.Experience,
		ImageInput:       &imageInput,
		ImageAdmission:   f.admission,
		Containers:       f.containers,
		PodAdoption:      f.adopted,
		Shape:            storedRunShape(req),
		CorrelationID:    correlationID(req.CorrelationID),
		TraceID:          in.traceID,
		Service:          service,
		LocalFolder:      req.LocalFolder,
		WorkspacePath:    in.workspacePath,
		WorkspaceIDs:     workspaceIDsOf(f.wsRefs), // referencedWorkspaces above, same spec as WorkspacePath
		AutoStopAfterSec: f.spec.AutoStopAfterSec,
		// The LEVEL only. The posture and the bound field are provenance and
		// live on the create audit row (AgentRun.AutonomyLevel's own doc);
		// freezing them on the row would mirror a computation into a column
		// nothing reads back.
		AutonomyLevel: f.autonomy.Level,
		InnerWalls:    f.innerWalls,
		WallPreset:    f.source.wallPreset,
		// The id alone — mpChoice.provider.Kind rides on the audit snapshot
		// instead (AgentRun.ModelProviderID's own doc explains why).
		// provider.ID is "" when mpChoice.chosen is false.
		ModelProviderID: f.mpChoice.provider.ID,
		Model:           strings.TrimSpace(req.Model), // stepModelPick held it to the provider's list
		UserType:        runCreatorUserType(ctx),
		Preset:          req.Preset,
		PresetVersion:   req.PresetVersion,
		OperatorOwned:   operatorOwned,
		LaunchGoverned:  &governed,
		BreakGlass:      breakGlassReason(ctx) != "",
		CreatedVia:      createdVia(ctx),
		CreatedViaActor: createdViaActor(ctx),
		CreatedViaTrust: apiRunsTrustOf(ctx),
		PortalDrives:    runMountsPortalDrive(f.drives),
		// The pool binding is the run's own admission record: dispatch routes to exactly this target.
		Placement: placed.Placement, PlacementFilled: placed.PlacementFilled, RunnerID: placed.RunnerID, EvidenceSource: placed.EvidenceSource,
		RunnerPoolID: placed.RunnerPoolID, RunnerPoolRevision: placed.RunnerPoolRevision,
		RunnerPoolSelection: placed.RunnerPoolSelection, RunnerPoolExecutor: placed.RunnerPoolExecutor, SiteID: placed.SiteID,
		// What it holds on that runner: the CPU and memory it gets and its main drive (runner limits).
		Reserved: f.place.reserved(f.mainDrive),
	}
}

// seedAndAdmitWorkspace folds a named workspace onto the resolved spec and then
// re-runs every admission check that seeding can invalidate. It writes its own
// HTTP error and returns ok=false once it has responded.
//
// The ORDER is the whole point, and it is why these four live together rather
// than inline among a dozen unrelated steps. Seeding can set req.Image from a
// workspace's base_image, so the capability answer and the
// image/devcontainer XOR must both run AFTER it — an explicit --image was
// already checked before workspace_id was even resolved, which is exactly the
// gap a member-owned workspace could otherwise walk through. The onboarding gate runs
// LAST because it is the single chokepoint on the RESOLVED spec, which is what
// makes it un-bypassable by a hand-authored stored policy.
//
// gate is #386's launch door (review finding F5): LAUNCH (stepSeedWorkspace
// for foldCreate) passes true, so gitCredentialRefusal runs here TOO — over
// spec.WorkspaceRepos, the resolved set a workspace_id, a SECOND workspace,
// a non-first repo, a stored policy or a hand-authored inline policy all
// fold into, which requestRepoProviderRefusals' two free-text fields alone
// never see. Review (foldPreflight) passes false: see that gate's own doc
// comment.
func (s *Server) seedAndAdmitWorkspace(ctx context.Context, w http.ResponseWriter, r *http.Request, spec *types.RunPolicySpec, req *createRunRequest, gate bool) (workspaceSeed, bool) {
	seed, refusal := s.seedAuthorizedWorkspace(ctx, r, spec, req)
	if refusal.write(s, w, r) {
		return workspaceSeed{}, false
	}
	if gate && !adoServiceCaller(ctx) && s.gitCredentialRefusal(w, r, repoLocatorsOf(spec.WorkspaceRepos)...) {
		return workspaceSeed{}, false
	}
	return seed, true
}

// repoSourceWarnings is the pair of 201 sentences provider admission cannot
// state in a refusal, because in both cases it ADMITTED the request.
//
// The first: a host the legacy `scm_hosts` list still names and no provider row
// claims. Said ONCE here — the only run-create response with a warnings channel
// — over all three free-text inputs rather than at each door, so one host earns
// one sentence. The AUDIT half is not here: admitRepoSources records it at every
// one of the ten doors, so the eight with no warnings channel are not silent.
//
// The second: an SSH clone URL carries no path, so a provider row scoped to one
// org admitted it for the WHOLE host. Wider than the policy reads, and
// therefore never silent.
//
// Extracted from handleCreateRun for the function-size gate; the locator list
// is built once and read by both (neither retains it).
func (s *Server) repoSourceWarnings(ctx context.Context, runID uuid.UUID, spec types.RunPolicySpec, req createRunRequest) []string {
	locators := append(repoLocatorsOf(spec.WorkspaceRepos), req.Repo, req.DevcontainerRepo)
	return append(s.legacyHostAdmissionWarnings(ctx, locators...), s.sshHostLevelWarnings(ctx, runID, locators...)...)
}

// noModelAccessWarning is the model-resolution fail-fast, as a sentence on the
// 201: a non-interactive harness run whose agent needs a model but that no
// model provider serves boots and 404s on its FIRST model call.
//
// WARN, never hard-reject (edge cases); the CLI already prints warnings, so the
// operator sees it before the run wastes a sandbox. Computed through the SAME
// helper preflight's checklist uses (runLLMAccess), so the two agree.
func noModelAccessWarning(req createRunRequest, mp runProviderChoice) []string {
	if !runNeedsModelWarning(req) {
		return nil
	}
	if la := runLLMAccess(req, mp); la != nil && !la.Provisioned {
		return []string{la.Note}
	}
	return nil
}

// runCreateAudit is what the run.create row's data is built from, once the run row and its grants exist.
type runCreateAudit struct {
	req           createRunRequest
	f             runFold
	created       types.AgentRun
	enforced      types.ConfinementClass
	reqCC         types.ConfinementClass
	jti           string
	policyWarns   []string
	autonomy      types.AutonomyResolution
	belowFloor    bool
	mpChoice      runProviderChoice
	gw            grantWiring
	comps         runComponents
	intent        launchIntent
	runID         uuid.UUID
	createdByType types.ActorType
	createdBy     string
	// drafted is the assistant session the run was drafted in, when the server verified one: its id, empty for
	// none, and how it was found.
	drafted   uuid.UUID
	draftedBy string
}

// runCreateAuditData is handleCreateRun's run.create row data: createRunAuditData, then each stamp in turn.
func (s *Server) runCreateAuditData(ctx context.Context, a runCreateAudit) map[string]any {
	f := a.f
	createData := createRunAuditData(a.req, f.policyID, a.enforced, a.reqCC, a.jti, a.policyWarns, a.autonomy, a.belowFloor, a.mpChoice)
	createData["policy_source"], createData["end"] = f.source, f.end.audit(a.created) // the end as stored
	stampConfinementDefault(createData, a.reqCC, f.confinementDefault)
	stampConfinementRaisedBy(createData, f.confinementStrongest.by(confinementRaisedBy(*f.req, f.carriedImage, f.wsRefs, f.comps, f.spec, f.ceiling)))
	if len(a.gw.delivery) > 0 {
		createData["delivery"] = a.gw.delivery
	}
	stampDriveAudit(createData, f.drives, f.keep != nil, a.runID)
	a.intent.stamp(createData, a.created.LaunchIntent != nil)
	stampHarnessSet(createData, f.harnesses, f.image)
	a.comps.stampRunCreate(createData)
	maps.Copy(createData, f.place.auditFields(a.created, s.runnerNameOf(ctx, a.created)))
	s.stampRunnerLabels(ctx, a.created, createData)
	s.markRunCreateExempt(ctx, createDigestInput(a.req, f.carriedImage), createData)
	stampImageAdmission(createData, f.admission)
	s.stampRunContainers(ctx, createData, f.containers)
	stampPodAdoption(createData, f.adopted)
	stampWindowsLicence(createData, f.windowsLaunch)
	s.stampBreakGlass(ctx, a.runID, a.createdByType, a.createdBy, createData)
	stampIdempotencyKey(ctx, createData)
	if trust := apiRunsTrustOf(ctx); trust != nil {
		createData["inbound_trust"] = trust.String()
	}
	if a.drafted != uuid.Nil {
		stampDrafted(createData, a.drafted, a.draftedBy)
	}
	return createData
}

// createRunAuditData assembles the run.create event's payload.
//
// Extracted from handleCreateRun rather than inlined, and the reason is the
// same for all four conditional fields below: NONE of them is stored on the run
// row, so this event is their ONLY provenance record — which makes the payload
// a contract worth reading in one scope instead of a block interleaved with the
// dispatch sequence.
//
// confinement_source ("requested"/"defaulted", from reqCC, the pre-resolution
// request value — never re-derive it from enforced, which cannot tell a
// defaulted class from one the caller happened to name explicitly) is what
// makes `enforced` legible: an unspecified request's default is
// live-probed (the strongest class the runner advertises at or above the
// floor), so the SAME enforced value can mean "the caller asked for this" one
// day and "this is what today's runner offered" the next if a runtime
// disappears — the row is the one place that distinction survives.
//
// belowFloor (#150): the caller's own answer to whether
// credentialConfinementAdvisory fired for this run — a stored AWS SSO
// credential is delivered to the sandbox at DISPATCH, after `enforced` is
// already resolved, so it is never an eligible grant and never on the run row
// either; this event is its only provenance record too.
//
// mp (#527): the run's own model-provider choice, {id, kind} — the run row
// freezes the id alone (AgentRun.ModelProviderID), so this event is the only
// provenance for the KIND at the moment of choice, since a provider's kind
// can change later (a kind change mints a fresh UID, #521) and the row would
// then read a kind the id no longer has. Omitted entirely when mp.chosen is
// false — no provider block, or a block serving no provider for this agent —
// same as every other conditional field above.
func createRunAuditData(req createRunRequest, policyID *uuid.UUID, enforced types.ConfinementClass, reqCC types.ConfinementClass, jti string,
	clampWarnings []string, autonomy types.AutonomyResolution, belowFloor bool, mp runProviderChoice,
) map[string]any {
	confinementSource := "defaulted"
	if reqCC != "" {
		confinementSource = "requested"
	}
	data := map[string]any{
		"agent": req.Agent, "repo": redactRepoURL(req.Repo), "policy_id": policyID,
		"confinement_class": enforced, "confinement_source": confinementSource, "jti": jti,
		"inline_policy": req.InlinePolicy != nil, "confinement_boundary": confinementBoundary(types.MachineKind(req.MachineKind)),
	}
	if req.MachineKind != "" {
		data["machine_kind"] = req.MachineKind
	}
	if keys := policyOverlayKeys(req.PolicyOverlay); len(keys) > 0 {
		// The keys the run's policy_overlay laid onto its default, never their
		// values: binds policy.overlay.apply, which has no run id, to this run.
		data["policy_overlay"] = keys
	}
	if req.Preset != "" {
		// The preset stamp is also on the run row, but the chained audit row
		// outlives it: this ties the run to the preset version it came from.
		data["preset"] = req.Preset
		data["preset_version"] = req.PresetVersion
	}
	if service, _ := frozenRunService(req.Service); service != nil {
		data["service"] = service // the spec the run keeps, defaults filled
	}
	if len(req.Inputs) > 0 {
		data["inputs"] = req.Inputs // ids only: never a name, a digest or a byte
	}
	if req.Shape != "" {
		// The New Run choice the run was set up from. The run row keeps it too,
		// but the chained audit row outlives the run, so this row is what says a
		// run was started as an application (#1994).
		data["shape"] = req.Shape
	}
	if req.TaskMode == "exec" {
		// The run row doesn't store task_mode (request-scoped), so the audit
		// event is the provenance record that this run ran a plain command.
		data["task_mode"] = req.TaskMode
	}
	if req.Interactive && req.InteractiveStart != "" {
		// Same reason as task_mode above: interactive_start is request-scoped, so
		// the audit event is the only record that this sandbox opened straight
		// into the agent CLI rather than a bare shell.
		data["interactive_start"] = req.InteractiveStart
	}
	if req.Interactive && req.SeedAutoTools {
		// SeedAutoTools is request-scoped like interactive_start above; only
		// meaningful alongside a non-empty Task (the boot seed) — recorded
		// whenever requested regardless, since dispatch's own `interactive &&`
		// gate is what makes it structurally inert otherwise.
		data["seed_auto_tools"] = req.SeedAutoTools
	}
	if req.ToolApprovals != "" {
		// Request-scoped like task_mode: this is the only record that an
		// autonomous run's tool calls were routed to Wardyn approvals instead of
		// running unsupervised.
		data["tool_approvals"] = req.ToolApprovals
	}
	if len(clampWarnings) > 0 {
		// Every way launch NARROWED what the caller asked for (resolveRunPolicy's
		// clamp + capability notes). Request-scoped like the fields above, and this
		// RUN-BOUND row is the only place a member can read them back: an inline
		// policy's own policy.inline.apply row carries no run id, and run.policy.resolve
		// carries the merged policy, not the list of tightenings that produced it.
		// The run-detail "Effective policy" widget reads exactly this.
		data["clamp_warnings"] = clampWarnings
	}
	if autonomy.Level != "" {
		// The WHOLE resolution — level, the three-axis posture that produced
		// it, and EVERY rubric field that tied at it. The run row freezes the level
		// alone, so this event is the only record of WHY that level: a posture
		// is a function of a spec that is about to be widened (unionRunEgress
		// runs below) and of an enforced class that is live-probed, so it
		// cannot be re-derived from the row afterwards. Omitted entirely for a
		// run under no profile or no rubric, which keeps the payload
		// byte-for-byte what it was for every deployment that authors neither.
		data["autonomy"] = autonomy
	}
	if belowFloor {
		// Closed vocabulary (like confinement_source's requested/defaulted): an
		// incident review filtering "which runs carried an under-confined SSO
		// credential" needs to GROUP, which free text cannot do. Absent covers
		// everything else — no SSO-delivered credential, or one whose enforced
		// confinement already meets CC3.
		data["credential_confinement"] = credentialConfinementBelowFloor
	}
	if mp.chosen {
		snapshot := map[string]any{"id": mp.provider.ID, "kind": mp.provider.Kind}
		if mp.provider.Name != "" {
			// The name the run was launched under (#996): a provider deleted later
			// takes its name with it, and the row freezes the id alone.
			snapshot["name"] = mp.provider.Name
		}
		data["model_provider"] = snapshot
	}
	return data
}

// grantChecker is the optional grant-gating surface implemented by the embedded
// identity provider (CheckGrants). The API uses it to refuse policies whose
// grants require a different provider, without importing the embedded package.
type grantChecker interface {
	CheckGrants(grants []types.GrantSpec) error
}

// createRunResponse is the create-run reply: the run's fields at the TOP LEVEL
// (so existing AgentRun decoders are unaffected) plus optional advisory warnings
// (e.g. a workspace-directory collision with another active run — discouraged,
// never blocked).
type createRunResponse struct {
	types.AgentRun
	Warnings []string `json:"warnings,omitempty"`
	// WarningContext is preflight's, for these warnings.
	WarningContext []warningContext `json:"warning_context,omitempty"`
	// ResourcesApplied is the CPU, memory and PIDs the run asked for and got (stepResources).
	ResourcesApplied *client.AppliedResources `json:"resources_applied,omitempty"`
	// AdoptionTicket is an adopted run's ticket, which releases the pod the platform creates. It is in this answer
	// only: the store keeps its hash, never the ticket, and a kept or replayed answer has none.
	AdoptionTicket string `json:"adoption_ticket,omitempty"`
	// Adoption is an adopted run's view (GET /runs/{id} reads the same).
	Adoption *client.RunAdoption `json:"adoption,omitempty"`
}

// runLLMAccess is the deterministic model-access verdict for a run request —
// the SAME computation preflight's checklist uses, shared so the create-path
// warning and the preflight row can never disagree: the chosen provider's
// verdict, or "no provider serves it". nil for an agent Wardyn wires no model
// credential for (nothing to resolve).
func runLLMAccess(req createRunRequest, mp runProviderChoice) *composeLLMAccess {
	if _, needsModel := agentLLMProvider(req.Agent); !needsModel {
		return nil
	}
	return providerLLMAccess(req.Agent, mp)
}

// runNeedsModelWarning gates the create-time model-access check: a NON-interactive
// HARNESS run (not task_mode=exec, not interactive, not the server-set harness-login
// box) whose agent needs a model. An exec run runs a plain command (no harness); an
// interactive run surfaces a model failure to the operator live; the login box mints
// nothing — none warrant the boot-then-404 warning.
func runNeedsModelWarning(req createRunRequest) bool {
	if req.TaskMode == "exec" || req.Interactive || req.Task == harnessLoginTask {
		return false
	}
	_, needsModel := agentLLMProvider(req.Agent)
	return needsModel
}
