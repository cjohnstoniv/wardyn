// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// The detail of a source.scan failure row the server caused names the step that failed, never the error's text:
// a store or driver error can name hosts, users and databases. writeServerError and the log keep the cause.
const (
	scanAuditLaunchFault  = "Launch scan run"
	scanAuditRunnerUnread = "Read the folder's runner"
	scanAuditPersistFault = "Persist scan profile"
)

// source_scan.go — the tier-1 scan: a SOURCE scans itself. This is what
// structurally fixes the old whole-workspace scan's bug (a repo+dir workspace
// never scanned its dirs — the repo branch won on every call and the "later
// call" its comment promised re-entered the same branch). Each source owns its
// scan lifecycle: the fence is sources.active_run_id, the result lands on the
// source row, and a workspace's profile is the MERGE of its attached sources'
// profiles, computed at the store's hydrate pass.

// handleScanSource scans one library source.
//
//   - local_dir: host-side inline (bounded, read-only workspacescan.Scan),
//     exactly the old inline path one row over. A folder inside a member
//     workspace root, or one a member's workspace attaches, is opened as a
//     member's own scan opens it (openScanSource); one that open refuses (a
//     link out of the root, a missing folder, a file, a member workspace whose
//     owner's roots no longer hold it) persists status=error and 422s
//     workspace_source_mount_not_allowed. A missing/non-dir path outside
//     every member root persists status=error and 422s with the same
//     diagnosis the workspace scan gives. Never a false green.
//
//   - repo: a governed clone-and-scan run, fenced on the SOURCE's own
//     active_run_id. 202 with scan_run_id; the profile lands when the run
//     uploads its facts (handleUploadScanResult's source lane).
//
//     POST /api/v1/sources/{id}/scan
func (s *Server) handleScanSource(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "source")
	if !ok {
		return
	}
	src, err := s.cfg.Store.GetSource(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reasonSourceNotFound, "no such source")
		return
	}
	if err != nil {
		writeServerError(w, r, "get source", err)
		return
	}
	actorType, actor := actorFromRequest(r)

	// A folder bound to a runner lives on that machine, and the same path on this host is some other
	// folder or nothing: the library door reads none of it and leaves the source's status as it is.
	if src.RunnerID != nil {
		detail := sourceScanRunnerBoundMsg(*src.RunnerID)
		s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
			"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": detail})))
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSourceScanRunnerBound, detail)
		return
	}

	switch src.Kind {
	case types.SourceLocalDir:
		// A folder inside a member workspace root is one a member can replace with a
		// link, and its scan shows in every workspace that attaches it: it is checked
		// and opened as a member's own scan opens it, held to every member whose
		// workspace attaches it, and read only through the handle.
		dir, derr := s.openScanSource(r.Context(), "", src)
		if errors.Is(derr, errScanHoldersUnread) {
			// The row names the read that failed, never the store's text; writeServerError logs the cause.
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": errScanHoldersUnread.Error()})))
			writeServerError(w, r, "scan source", derr)
			return
		}
		if derr != nil {
			// A refused folder is a failed scan, as a missing one is: the row says error. A source
			// row has no field for why, so the reason and its sentence go on the audit row.
			_, _ = s.cfg.Store.SetSourceScanResultUnfenced(r.Context(), src.ID, src.Profile, types.WorkspaceError, nil)
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{
					"detail": derr.Error(), "reason": reasonWorkspaceSourceMountNotAllowed})))
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceSourceMountNotAllowed, derr.Error())
			return
		}
		profile, aiRan, aiChanged, detail, ok, fault := s.scanLocalDirSource(r.Context(), src, dir)
		if dir != nil {
			_ = dir.Close()
		}
		if fault != nil {
			// The scan ran and its result could not be saved: a server fault, which a retry may
			// clear, or not found when the row is gone.
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": scanAuditPersistFault})))
			if errors.Is(fault, store.ErrNotFound) {
				// The source was deleted while its scan ran: not a fault, the row is gone.
				writeErrorReason(w, http.StatusNotFound, reasonSourceNotFound, "no such source")
				return
			}
			writeServerError(w, r, scanAuditPersistFault, fault)
			return
		}
		if !ok {
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": detail})))
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonSourceScanFailed, detail)
			return
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
			"source.scan", id.String(), "success", mustJSON(map[string]any{
				"confidence": profile.Confidence, "secret_reqs": len(profile.RequiredSecrets),
				"suggested_egress": len(profile.SuggestedEgress), "leak_findings": len(profile.LeakFindings),
				// AI-advisor discriminator, same shape uploadSourceScanResult records
				// for a repo source (scanresult.go).
				"ai_advisor": aiRan, "ai_changed": aiChanged,
			})))
		writeJSON(w, http.StatusOK, profile)

	case types.SourceRepo:
		if s.cfg.Runner == nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonSourceScanNoRunner, "no runner configured to launch a governed scan run")
			return
		}
		run, lerr := s.launchSourceScanRun(r.Context(), actor, src, nil)
		if errors.Is(lerr, store.ErrConflict) {
			writeErrorReason(w, http.StatusConflict, reasonSourceScanAlreadyRunning, "a scan is already running for this source")
			return
		}
		// Provider admission refused the clone: the policy answer, not a daemon
		// fault — 422/403 with the same sentence every request door writes, never
		// the 500 below.
		if s.writeScanLaunchRefusal(w, r, lerr) {
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": lerr.Error()})))
			return
		}
		if lerr != nil {
			s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
				"source.scan", id.String(), "failure", mustJSON(map[string]any{"detail": scanAuditLaunchFault})))
			writeServerError(w, r, "launch scan run", lerr)
			return
		}
		s.recordAudit(r.Context(), s.auditEvent(&run.ID, actorType, actor,
			"source.scan", id.String(), "success", mustJSON(map[string]any{"scan_run_id": run.ID.String()})))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"scan_run_id": run.ID, "source_id": src.ID, "state": run.State,
			"detail": "governed scan run launched; the source profile updates when the scan completes",
		})

	default:
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSourceScanUnsupportedKind, "source kind has nothing to scan")
	}
}

// writeScanLaunchRefusal answers the policy refusals a scan launch can end in,
// the provider admission, the placement denial, a governance run limit and a stale
// group snapshot, and reports whether it did.
func (s *Server) writeScanLaunchRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	var denied *placementDeniedError
	if errors.As(err, &denied) {
		return denied.refusal.write(s, w, r)
	}
	// A limit refuses a well-formed request, so 403 with the limit's own
	// sentence, as the record and sign-in lanes answer it.
	if errors.Is(err, errRecordCeilingLimit) {
		writeErrorReasonPolicy(w, http.StatusForbidden, reasonRecordCeilingLimit, strings.TrimPrefix(err.Error(), errRecordCeilingLimit.Error()+": "), recordCeilingRef(err), recordCeilingKnob(err))
		return true
	}
	if errors.Is(err, errGroupsSnapshotStale) {
		writeCeilingError(w, r, err)
		return true
	}
	return s.writeAdmissionLaunchRefusal(w, r, err)
}

// seedSourceRequirements derives the requirement rows a scan DISCOVERS for
// the source's OWN contract — the wizard's client-side seeding rules moved to
// where they belong (the tier that was scanned): a detected secret is
// required unless the scan itself flagged it optional; an auto-allowed egress
// host is required (already reachable — the row just states it as contract);
// a directory's own write path is optional (mounted read-only until a run
// asks for more). Provenance scan_seeded throughout — the fold's trust
// boundary makes such rows poison auto-granting, so discovery can never mint
// a credential. The store REBUILDS the scan_seeded subset of the contract from
// this seed on every successful scan (a name a rescan no longer finds is
// dropped, not stuck forever), except that an incomplete scan's seed keeps the
// earlier scan_seeded rows (types.KeepScanSeeded); operator-edited/non-scan_seeded
// rows always win regardless; a nil seed (a failed scan) leaves the contract untouched.
func seedSourceRequirements(kind types.SourceKind, locator string, p workspacescan.WorkspaceProfile) map[string]types.WorkspaceRequirement {
	seed := map[string]types.WorkspaceRequirement{}
	for _, sec := range p.RequiredSecrets {
		// A scan reports the ENV-VAR name the code reads ("AWS_DEFAULT_REGION");
		// a secret: row names an entry in Wardyn's secret STORE, whose grammar
		// (secretNameRE) can never hold that shape — map onto the storable name
		// (compose.go's normalize-to-storable rule), skip what nothing maps.
		name := sanitizeSecretName(sec.Name)
		if name == "" {
			continue
		}
		// Two scanned names can map onto one stored name (SESSION_SECRET and
		// session_secret): a required one holds the row whichever sorts later.
		if seed["secret:"+name].Level == "required" {
			continue
		}
		level := "required"
		if sec.Optional {
			level = "optional"
		}
		seed["secret:"+name] = types.WorkspaceRequirement{Level: level, Provenance: "scan_seeded"}
	}
	for _, host := range p.EgressDomains {
		seed["egress:"+host] = types.WorkspaceRequirement{Level: "required", Provenance: "scan_seeded"}
	}
	if kind == types.SourceLocalDir && locator != "" {
		seed["write:"+locator] = types.WorkspaceRequirement{Level: "optional", Provenance: "scan_seeded"}
	}
	return seed
}

// scanLocalDirSource runs the bounded host-side scan for one directory source
// and persists the outcome on the source row. ok=false with a nil fault returns
// the 422 detail (already persisted as status=error) — the same
// never-a-false-green rule the workspace scan enforces, with the same
// sealed-daemon diagnosis. A fault is the write of the scanned profile failing:
// the row keeps its old status, and the caller answers it as a server fault. A row
// that is gone is not found for one source, and skipped in a fan-out.
//
// Consults the SAME opt-in ADVISORY AI gap-fill the sandboxed repo-scan upload
// lane does (applyScanAIAdvisor, scanresult.go) — WARDYN_SCAN_AI_ADVISOR
// also fires for a local_dir source, since the flag's own help text makes no
// such distinction between source kinds. aiRan/aiChanged mirror uploadSourceScanResult's own
// audit discriminator for the caller to record.
//
// dir is a source as openScanSource checked and opened it, and the scan reads
// only through it; nil reads by its path a source that no member root holds
// under the name memberLocation gives it and no member's workspace attaches.
func (s *Server) scanLocalDirSource(ctx context.Context, src types.Source, dir *os.Root) (profile workspacescan.WorkspaceProfile, aiRan, aiChanged bool, detail string, ok bool, fault error) {
	var facts workspacescan.ScanFacts
	if dir != nil {
		facts = workspacescan.CollectFactsIn(dir)
	} else if fi, serr := os.Stat(src.Locator); serr != nil || !fi.IsDir() {
		detail := localDirScanFailureDetail(src.Locator, serr == nil && !fi.IsDir(),
			os.Getenv("WARDYN_WORKSPACES_ROOT"), runningInContainer())
		_, _ = s.cfg.Store.SetSourceScanResultUnfenced(ctx, src.ID, src.Profile, types.WorkspaceError, nil)
		return workspacescan.WorkspaceProfile{}, false, false, detail, false, nil
	} else {
		facts = workspacescan.CollectFacts(src.Locator)
	}
	profile = workspacescan.DeriveProfile(facts)
	profile, aiRan, aiChanged = s.applyScanAIAdvisor(ctx, facts, profile)
	seed := seedSourceRequirements(src.Kind, src.Locator, profile)
	if profile.Incomplete {
		seed = types.KeepScanSeeded(seed, src.Requirements)
	}
	if _, err := s.cfg.Store.SetSourceScanResultUnfenced(ctx, src.ID, mustJSON(profile), types.WorkspaceScanned, seed); err != nil {
		return workspacescan.WorkspaceProfile{}, false, false, "", false, err // the caller's writeServerError logs it
	}
	return profile, aiRan, aiChanged, "", true, nil
}

// launchSourceScanRun is launchScanRun retargeted one tier down: the fence is
// the SOURCE's active_run_id (ClaimSourceActiveRun flips it to scanning), the
// run carries SourceID as its trusted linkage (never WorkspaceID — this run
// belongs to the library entry, not to any one aggregate attaching it), and
// the upload lands via handleUploadScanResult's source lane.
//
// ws is the workspace the scan was asked for, nil at the library door (operator-only). The clone
// host is bounded by the ceiling resolved below: for a member-owned workspace with its approved
// egress (boundCloneHosts), at the library door by the ceiling alone.
func (s *Server) launchSourceScanRun(ctx context.Context, actor string, src types.Source, ws *types.Workspace) (types.AgentRun, error) {
	url := repoCloneURL(src.Locator)
	if url == "" {
		return types.AgentRun{}, fmt.Errorf("repo %q has no derivable clone URL", src.Locator)
	}
	// Provider admission, at the launcher's own clone-URL derivation. This lane
	// creates a run without passing decodeAndValidateCreateRun or
	// validateWorkspaceSources, so the request doors above it cannot cover it: a
	// source onboarded before a provider row narrowed it must not keep cloning
	// through a scan. BEFORE the fence claim below, so a refusal costs no state
	// and needs no release() — the same siting the ceiling checks get.
	if aerr := s.admitLauncherRepo(ctx, src.Locator); aerr != nil {
		return types.AgentRun{}, aerr
	}
	if herr := s.admitHostCapacity(ctx, actor, "source_scan", true); herr != nil {
		return types.AgentRun{}, herr
	}
	// Detach from request cancellation before the durable launch work (the
	// launchRecordRun rationale: a client that walks away must
	// not cancel it).
	ctx = context.WithoutCancel(ctx)

	runID := uuid.New()
	if err := s.cfg.Store.ClaimSourceActiveRun(ctx, src.ID, runID); err != nil {
		return types.AgentRun{}, err
	}
	// From here every failure releases the fence and restores the source's
	// prior status — a launch that never dispatched must not strand the row
	// in `scanning`.
	runCreated := false
	release := func(cause error) error {
		// One write, fenced on this run's claim: it restores the status and clears the fence only
		// while the claim is still ours, so a newer claim's scan is never overwritten.
		_, _ = s.cfg.Store.SetSourceScanResult(ctx, src.ID, src.Profile, src.Status, runID, nil)
		if runCreated {
			// The PENDING row would otherwise hold its slot, run token and any
			// clone grant until the undispatched sweep (claimImportStep's compensator).
			s.failAndRevoke(ctx, runID, types.RunPending, "the source scan could not start")
		}
		return cause
	}

	// The ACTING PRINCIPAL's ceiling, resolved once and used twice: it supplies
	// the confinement floor below and the deny/injection re-assertion at
	// dispatch. This lane is reachable by a MEMBER — routes.go mounts
	// POST /workspaces/{id}/scan on the member group and handleScanWorkspace
	// authorizes owner-or-admin — and it dispatches a sandbox holding a
	// git-broker grant and SSH grants for the source's clone host, so running it
	// with no ceiling handed that member brokered credentials for the very host
	// their profile denies, at the deployment's floor rather than their own.
	// Resolved from ctx (the request's, values preserved across the
	// WithoutCancel above), and FAIL CLOSED on a resolver error.
	dc, ceiling, cerr := s.resolveDispatchCeiling(ctx)
	if cerr != nil {
		return types.AgentRun{}, release(cerr)
	}
	// A scan run is a remote sandbox created FOR the acting member over their
	// source, so a profile denying remote placement closes this door too.
	if ref := s.placementDeniedRefusal(ctx, types.PlacementRemote, ceiling); ref != nil {
		return types.AgentRun{}, release(&placementDeniedError{ref})
	}
	// Strongest advertised at or above the floor, not the bare floor: dispatching
	// at the bare floor unconditionally would have a gVisor/Kata host running
	// under a CC1 floor (the new shipped default) scan every source at the
	// weakest tier despite a stronger one being available.
	// handleScanSource already refused a nil s.cfg.Runner above this call, so
	// Capabilities is safe to read here.
	caps, caperr := s.cfg.Runner.Capabilities(ctx)
	if caperr != nil {
		return types.AgentRun{}, release(fmt.Errorf("runner capabilities unavailable: %w", caperr))
	}
	cc := strongestAdvertisedAtOrAbove(caps.ConfinementClasses, ceilingFloorClass(ceiling))
	srcID := src.ID
	// The limits axis. This lane creates a run FOR the acting member, so
	// max_concurrent_runs binds it; a scan run is server-authored and
	// unattachable, so deny_interactive does not. newStepRun requires this as an
	// explicit argument precisely so a scan run cannot go out unbound — a
	// member sitting at their cap must not be able to keep spawning scans.
	run, token, err := s.newStepRun(ctx, runID, actor, "source scan", cc, scanRunGovernance(ceiling), func(run *types.AgentRun) {
		run.SourceID = &srcID
		run.Repo = src.Locator
		run.AutoStopAfterSec = scanIdleCapSec
	})
	if err != nil {
		return types.AgentRun{}, release(err)
	}
	created, err := s.createRun(ctx, run)
	if err != nil {
		// A row the insert stored, its commit landed with the reply lost, is failed here; with no row the identity
		// minted for the run is revoked. release then only restores the source.
		s.settleRefusedInsert(ctx, runID, err, "the source scan could not start")
		return types.AgentRun{}, release(fmt.Errorf("create scan run: %w", s.stepRunInsertRefusal(ctx, ceiling, err)))
	}
	runCreated = true

	ghGrantID, sshGrants, gerr := s.workspaceSourceGrants(ctx, runID, run.CreatedAt, url)
	if gerr != nil {
		return types.AgentRun{}, release(fmt.Errorf("create scan clone grants: %w", gerr))
	}
	// Decision: a workspace's DeniedEgress deliberately does NOT reach
	// this policy, unlike confinedEgressDomains/workspace_run.go. src is a
	// LIBRARY-tier Source (source_scan.go's package doc), not a Workspace, and
	// it carries no back-reference to one: a Source is attached to zero, one, or
	// many workspaces via THEIR Attachments (one-directional), so there is no
	// single well-defined workspace whose DeniedEgress would even apply here —
	// unlike a workspace step run, which always has exactly one trusted
	// run.WorkspaceID. Resolving "the" owning workspace would mean a fresh store
	// scan per launch (indexWorkspacesBySource) for an ambiguous, possibly
	// multi-valued answer. And unlike confinedEgressDomains's deliberately WIDE
	// setup allowlist, AllowedDomains here is already minimal by construction
	// (scanEgressDomains: just this one repo's own clone host, GitHub excluded
	// entirely — it routes through the broker) — there is essentially nothing
	// for a deny to subtract from. If a per-source deny is ever wanted, it
	// belongs on Source itself (mirroring DeniedEgress), not borrowed from an
	// attaching workspace.
	// A library source has no owner and no approved egress, and a member's workspace write can have
	// pointed it anywhere, so at the library door (ws nil) the ceiling alone is authority.
	var clone, dropped []string
	if ws != nil {
		clone, dropped = boundCloneHosts(scanEgressDomains(url), *ws, ceiling.Spec.AllowedDomains)
	} else {
		clone, dropped = hostsWithinLiteralTrust(scanEgressDomains(url), ceiling.Spec.AllowedDomains)
	}
	for _, h := range dropped {
		// No response field carries a warning from this lane: the scan then fails as a refused clone.
		slog.WarnContext(ctx, "wardynd: "+cloneHostDropWarning(h, "source", src.Name), slog.String("run_id", runID.String()))
	}
	scanPolicy := types.RunPolicySpec{
		MinConfinementClass: cc,
		AllowedDomains:      clone,
		AutoStopAfterSec:    scanIdleCapSec,
	}
	return s.dispatchAndSettle(ctx, created, dc, dispatchParams{
		RunToken:           token,
		Image:              agentImage("claude-code", s.cfg.AgentImages),
		Policy:             scanPolicy,
		FirstGitHubGrantID: ghGrantID,
		GitGrants:          gitBrokerGrant(url, ghGrantID),
		SSHGrants:          sshGrants,
	}), nil
}

// handleScanWorkspace scans an onboarded workspace — a fan-out over its
// attached sources, each of which owns its own scan lifecycle (the tier-1
// retarget that fixed the old 3-branch switch's bug: a repo+dir workspace
// never scanned its dirs, because the repo branch won on every call):
//
//   - every attached local_dir scans HOST-SIDE inline (bounded, read-only
//     workspacescan.Scan), landing on the SOURCE row immediately;
//   - every attached repo launches its own governed clone-and-scan run,
//     fenced on that source's active_run_id (202 with scan_run_ids);
//   - ephemeral attachments have nothing to scan — an ephemeral-only
//     composition reads scanned with an empty profile straight from the
//     hydrate pass.
//
// The workspace's profile/status are DERIVED (merge/worst-of its sources) at
// the store's hydrate pass, so the 200 body is the freshly-merged profile.
func (s *Server) handleScanWorkspace(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "workspace")
	if !ok {
		return
	}
	ws, ok := s.getWorkspaceAuthorized(w, r, id)
	if !ok {
		return
	}
	// A scan is a SERVER-SIDE clone (launchSourceScanRun, repoCloneURL of each
	// attached source's locator), reachable by the workspace's member owner —
	// the same reason the Build step is gated. A workspace onboarded before a
	// row narrowed it, or owned by a member whose grant was taken away, must
	// not keep cloning through this door. The launcher itself re-asks
	// (admitLauncherRepo): this door is the one that answers a status a caller
	// can read, not the last line of defence.
	if s.admitRepoSources(w, r, repoSourceLocators(ws.Sources)...) {
		return
	}
	if s.denyUserWorkspaceProviders(w, r, "workspaces.source_provider", repoSourceLocators(ws.Sources)...) {
		return
	}
	// #386 review follow-up N4: a scan clones a repo server-side too — the
	// same gate the Build step and New Run door answer with, but worded for a scan.
	if s.scanCredentialRefusal(w, r, repoSourceLocators(ws.Sources)...) {
		return
	}
	s.scanAttachedSources(w, r, ws)
}

// sourceScanNoADOConnectionRefusal replaces the "connect and start the run again" sentences at the Scan door
// (#2276): a scan run never carries a person's Azure DevOps credential (TestSourceScan_NeverTakesTheADOLane), so
// connecting would not let it read the repository and the refusal must not offer it.
const sourceScanNoADOConnectionRefusal = "A scan doesn't use your Azure DevOps connection, so it can't read a private repository there yet — " +
	"connecting doesn't change that"

// scanCredentialRefusal is gitCredentialRefusal at the Scan door: the same gate and the same unreadable 503, with
// the refusal's sentence swapped for sourceScanNoADOConnectionRefusal and its cause dropped, since no cause
// (ended, consent needed, blocked) is repaired by connecting. The device caller's own sentence stays: it is not
// about connecting.
func (s *Server) scanCredentialRefusal(w http.ResponseWriter, r *http.Request, repos ...string) bool {
	err := s.gitCredentialRefusalForLauncher(r.Context(), oidcHumanFromContext(r.Context()), repos...)
	var gcErr *gitCredentialRefusalError
	switch {
	case errors.Is(err, errGitCredentialUnreadable):
		writeGitCredentialUnreadable(w, r, err)
	case !errors.As(err, &gcErr):
		return false
	case gcErr.Sentence == gitCredentialNoPersonRefusal:
		writeJSON(w, http.StatusUnprocessableEntity, gitCredentialErrorBody{Error: gcErr.Sentence, Reason: gitCredentialRefusalReason, Org: gcErr.Org})
	default:
		writeJSON(w, http.StatusUnprocessableEntity, gitCredentialErrorBody{Error: sourceScanNoADOConnectionRefusal, Reason: gitCredentialRefusalReason, Org: gcErr.Org})
	}
	return true
}

// fanoutFolder is how one local folder of the whole-workspace scan ended: scanned, gone from the store while its
// result was written (skipped like a dangling attachment), or answered, which stops the fan-out.
type fanoutFolder int

const (
	fanoutFolderScanned fanoutFolder = iota
	fanoutFolderGone
	fanoutFolderStopped
)

// scanFanoutFolder opens, scans and saves one local folder of scanAttachedSources. Every refusal and fault is
// answered here, with its audit row from partialAudit, and reported as fanoutFolderStopped.
func (s *Server) scanFanoutFolder(ctx context.Context, w http.ResponseWriter, r *http.Request, owner string, id uuid.UUID, src types.Source, partialAudit func(uuid.UUID, string)) fanoutFolder {
	// The member mount gate the run door re-runs (validateWorkspaceSources):
	// a scan reads the directory host-side, so roots narrowed after
	// onboarding, or a source repointed since, refuse it here too. A
	// member's directory is opened at that check and read only through
	// the handle, so a link swapped in after the check is not read through.
	// An operator's workspace holds a folder inside a member workspace
	// root to the same open: the scan lands on the folder's one library
	// row, which a member's workspace attaching it reads too, and every
	// member whose workspace attaches it holds it to their roots.
	dir, err := s.openScanSource(ctx, owner, src)
	if errors.Is(err, errScanHoldersUnread) {
		partialAudit(id, errScanHoldersUnread.Error()) // the read that failed, never the store's text
		writeServerError(w, r, "scan source", err)
		return fanoutFolderStopped
	}
	if err != nil {
		partialAudit(id, err.Error())
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceSourceMountNotAllowed, s.scanRefusalFor(r, err))
		return fanoutFolderStopped
	}
	_, _, _, detail, ok, fault := s.scanLocalDirSource(r.Context(), src, dir)
	if dir != nil {
		_ = dir.Close()
	}
	if fault != nil {
		if errors.Is(fault, store.ErrNotFound) {
			// Deleted while its scan ran: gone like a dangling attachment, so there is nothing to scan.
			return fanoutFolderGone
		}
		partialAudit(id, scanAuditPersistFault)
		writeServerError(w, r, scanAuditPersistFault, fault)
		return fanoutFolderStopped
	}
	if !ok {
		partialAudit(id, detail)
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSourceScanFailed, detail)
		return fanoutFolderStopped
	}
	return fanoutFolderScanned
}

// scanAttachedSources is the whole-workspace scan's attachment-backed branch:
// fan out over every attached non-ephemeral source — dirs inline, repos as
// their own governed runs. 202 when anything launched (the workspace's merged
// profile lands as the sources finish), 200 with the freshly-hydrated merge
// when everything was inline, 422 when any dir failed its stat (the same
// never-a-false-green rule, per source).
func (s *Server) scanAttachedSources(w http.ResponseWriter, r *http.Request, ws types.Workspace) {
	actorType, actor := actorFromRequest(r)
	sourceIDs := make([]uuid.UUID, 0, len(ws.Attachments))
	for _, att := range ws.Attachments {
		if att.SourceID != nil {
			sourceIDs = append(sourceIDs, *att.SourceID)
		}
	}
	sources, err := s.cfg.Store.GetSourcesByIDs(r.Context(), sourceIDs)
	if err != nil {
		writeServerError(w, r, "load attached sources", err)
		return
	}

	// Each folder read here is held to the workspaces that attach it: one list read for the request.
	ctx := context.WithValue(r.Context(), workspaceListKey{}, &workspaceListMemo{})
	// launched/scanned accumulate what already succeeded before a failing
	// source aborts the fan-out (bug-workspace-2): the moment source i fails,
	// every source 0..i-1 already scanned inline or already launched a
	// governed run keeps that side effect regardless — dirs already read,
	// runs already dispatched and billing/consuming egress. Without this,
	// the failure audit named only the ONE failing source, with no record
	// that N others actually succeeded first — a genuine gap for whoever
	// later asks "did source X get scanned" and finds no success event for
	// it, only the unrelated failure of source Y.
	launched := []uuid.UUID{}
	scanned := []uuid.UUID{}
	// skipped is every folder bound to a runner: it lives on that machine, never read here (its runner
	// checks it when a run starts), so it is named in the audit row rather than scanned.
	skipped := []uuid.UUID{}
	partialAudit := func(failedSourceID uuid.UUID, detail string) {
		data := map[string]any{"detail": detail, "failed_source_id": failedSourceID}
		if len(scanned) > 0 {
			data["scanned_source_ids"] = scanned
		}
		if len(skipped) > 0 {
			data["skipped_runner_bound_source_ids"] = skipped
		}
		if len(launched) > 0 {
			data["scan_run_ids"] = launched
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
			"workspace.scan", ws.ID.String(), "failure", auditWorkspaceData(r, ws.OwnedBy, data)))
	}
	for _, id := range sourceIDs {
		src, found := sources[id]
		if !found {
			// Dangling attachment: the mount gate reports this loudly at run
			// time; a scan simply has nothing to read.
			continue
		}
		switch src.Kind {
		case types.SourceLocalDir:
			if src.RunnerID != nil {
				// A binding that no longer holds refuses by name, as a run would; a live one is skipped.
				rn, state, err := s.boundRunnerState(r.Context(), *src.RunnerID, ws.OwnedBy)
				if err != nil {
					partialAudit(id, scanAuditRunnerUnread)
					writeServerError(w, r, "read the folder's runner", err)
					return
				}
				if state != types.WorkspaceSourceRunnerClaimed {
					msg := runnerUnavailableMsg(ws.Name, *src.RunnerID, rn, state)
					partialAudit(id, msg)
					writeErrorReason(w, http.StatusUnprocessableEntity, reasonWorkspaceSourceRunnerUnavailable, msg)
					return
				}
				skipped = append(skipped, id)
				continue
			}
			switch s.scanFanoutFolder(ctx, w, r, ws.OwnedBy, id, src, partialAudit) {
			case fanoutFolderGone:
				continue
			case fanoutFolderStopped:
				return
			}
			scanned = append(scanned, id)
		case types.SourceRepo:
			if src.Status == types.WorkspaceScanning {
				continue // its own fence already has a run in flight
			}
			if s.cfg.Runner == nil {
				partialAudit(id, "no runner configured to launch a governed scan run")
				writeErrorReason(w, http.StatusServiceUnavailable, reasonSourceScanNoRunner, "no runner configured to launch a governed scan run")
				return
			}
			run, lerr := s.launchSourceScanRun(r.Context(), actor, src, &ws)
			if errors.Is(lerr, store.ErrConflict) {
				continue // raced another claim — that run covers it
			}
			// Same mapping as handleScanSource's: a provider refusal is the policy
			// answering, so the fan-out stops with the admission status rather than
			// a 500 (the workspace door above refuses first; this covers a source
			// narrowed between that check and this launch).
			if s.writeScanLaunchRefusal(w, r, lerr) {
				partialAudit(id, lerr.Error())
				return
			}
			if lerr != nil {
				partialAudit(id, scanAuditLaunchFault)
				writeServerError(w, r, "launch scan run", lerr)
				return
			}
			launched = append(launched, run.ID)
		}
	}

	if len(launched) > 0 {
		data := map[string]any{"sources": len(sourceIDs), "scan_run_ids": launched}
		if len(skipped) > 0 {
			data["skipped_runner_bound_source_ids"] = skipped
		}
		s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
			"workspace.scan", ws.ID.String(), "success", auditWorkspaceData(r, ws.OwnedBy, data)))
		writeJSON(w, http.StatusAccepted, map[string]any{
			"scan_run_ids": launched, "workspace_id": ws.ID,
			"detail": "governed scan run(s) launched; the workspace profile updates as each source's scan completes",
		})
		return
	}
	// Everything was inline (or ephemeral/dangling): re-read so the response
	// carries the freshly-merged profile the hydrate pass computes.
	fresh, err := s.cfg.Store.GetWorkspace(r.Context(), ws.ID)
	if err != nil {
		writeServerError(w, r, "reload workspace", err)
		return
	}
	data := map[string]any{"sources": len(sourceIDs)}
	if len(skipped) > 0 {
		data["skipped_runner_bound_source_ids"] = skipped
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorType, actor,
		"workspace.scan", ws.ID.String(), "success", auditWorkspaceData(r, ws.OwnedBy, data)))
	writeJSON(w, http.StatusOK, json.RawMessage(fresh.Profile))
}
