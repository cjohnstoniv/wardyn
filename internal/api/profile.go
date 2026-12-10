// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/recordmode"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// composeProposed is the proposed run setup in the EXACT shape the New Run
// wizard's buildSpec emits — the same {run, inline_policy} shape POST /runs
// takes — so the review UI can launch it via the unchanged createRun path.
type composeProposed struct {
	Run          composer.RunInput   `json:"run"`
	InlinePolicy types.RunPolicySpec `json:"inline_policy"`
}

// profileResponse is the Recording Mode synthesis output for human review: the
// proposed least-privilege sandbox profile derived from what the run ACTUALLY
// did, Wardyn's DETERMINISTIC risk grade, and the raw observations the proposal
// was built from.
type profileResponse struct {
	Kind           string                  `json:"kind"` // always "profile_proposal"
	Proposed       composeProposed         `json:"proposed"`
	RiskAssessment []composer.RiskItem     `json:"risk_assessment"`
	OverallRisk    composer.RiskLevel      `json:"overall_risk"`
	Observations   recordmode.Observations `json:"observations"`
	Warnings       []string                `json:"warnings,omitempty"`
}

// maxProfileSyntheses bounds the profile syntheses running at once on one replica.
const maxProfileSyntheses = 2

// handleSynthesizeProfile is the Recording Mode endpoint: from a run's already-
// captured audit / egress-decision / eBPF-ground-truth events it synthesizes a
// tightened, reusable RunPolicy (a "sandbox profile"). It is ADVISORY and
// READ-ONLY — it mints nothing and creates no policy; a human reviews the
// proposal and saves it via the normal POST /api/v1/policies path. The
// synthesized spec flows through the SAME clamp+validate+grade pipeline as a
// composer proposal, so a recording can never produce a profile beyond operator
// policy, and the risk grade is computed from the spec fields — never from
// anything the (possibly prompt-injected) recorded session "said".
func (s *Server) handleSynthesizeProfile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	// Owner-or-admin (getRunForInspectOrStop): a member synthesizing a profile from a
	// run they did not create gets the same 404 a missing run would.
	run, ok := s.getRunForInspectOrStop(w, r, id)
	if !ok {
		return
	}

	// Each synthesis holds the run's audit trail in memory (up to maxCaptureAuditEvents rows), so only
	// maxProfileSyntheses run at once on this replica; the rest are refused rather than queued.
	if s.profileSynth.Add(1) > maxProfileSyntheses {
		s.profileSynth.Add(-1)
		w.Header().Set("Retry-After", "5")
		writeErrorReason(w, http.StatusTooManyRequests, reasonProfileSynthesisBusy, "profile syntheses are already running; retry when one finishes")
		return
	}
	defer s.profileSynth.Add(-1)

	events, err := s.cfg.Store.QueryAuditEvents(ctx, id, maxCaptureAuditEvents)
	if err != nil {
		writeServerError(w, r, "query audit events", err)
		return
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, id)
	if err != nil {
		writeServerError(w, r, "list grants", err)
		return
	}

	// confined defaults false: AgentRun carries no frozen AllowAllEgress to
	// derive it from at this call site, and treating a deny as an anomaly a
	// synthesis must not silently bless is the conservative default for a run
	// whose confinement mode is otherwise unknown here. But a "workspace
	// record" run DOES know its mode — its record_results entry (keyed by
	// RunID, same discriminator reconcileRecordRun uses in workspace_run.go)
	// carries the session's actual Confined flag. Without this, a confined
	// verify run's containment-proof denials (the entire point of the replay)
	// get mislabeled as anomalies "during open recording".
	confined := false
	if run.WorkspaceID != nil && run.Task == "workspace record" {
		if ws, werr := s.cfg.Store.GetWorkspace(ctx, *run.WorkspaceID); werr == nil {
			for _, v := range recordResultsMap(ws) {
				if v.RunID == id {
					confined = v.Confined
					break
				}
			}
		}
	}
	obs := recordmode.Capture(events, confined, s.kernelWindow(ctx, run))
	var mintWarns []string
	if len(obs.MintedGrantIDs) > 0 { // only an unstamped mint needs the servers' grants read
		// The response returns these attributed observations, so a server's mint is never shown as the agent's.
		obs, mintWarns = recordmode.AttributeMints(obs, s.runServerGrants(ctx, id))
	}
	synth, synthWarns := recordmode.Synthesize(obs, grants, run)
	synthWarns = append(mintWarns, synthWarns...)

	// The control plane itself shows up in every capture (the sandbox's
	// brokered result upload is a real, logged egress.allow) — same plumbing
	// the promote-egress path (record.go) excludes via selfHost. A synthesized
	// profile must not allowlist wardynd itself, even when the run's ceiling
	// was allow-all.
	if selfHost := controlPlaneHost(s.cfg.ControlPlaneURL); selfHost != "" {
		var kept []string
		for _, d := range synth.AllowedDomains {
			if strings.ToLower(strings.TrimSpace(d)) == selfHost {
				synthWarns = append(synthWarns, "host "+d+" is the Wardyn control plane itself; excluded from allowed_domains (plumbing, not a task need)")
				continue
			}
			kept = append(kept, d)
		}
		synth.AllowedDomains = kept
	}

	// Clamp to the operator ceiling, validate, and deterministically grade so a
	// recording can never mint a profile beyond operator policy and the grade
	// is spec-derived.
	//
	// composer.Clamp treats an EMPTY ceiling github_token repo
	// list as deny-all (the RBAC floor a hand-authored/member inline_policy
	// needs). synth's own github_token grant repos, if any, are already
	// provably real (recordmode.Synthesize derives them from grants the
	// SOURCE run actually held, themselves already clamped once at creation —
	// see synthGitHubRepos), so widen this call's own ceiling copy to that set
	// when the operator's ceiling itself sets none, or the new deny-all floor
	// would strip access this synthesis already proved legitimate.
	//
	// The base is the ACTING PRINCIPAL's ceiling (effectiveCeiling), not the
	// deployment's. A synthesized profile is a PROPOSAL a human promotes into a
	// stored policy, so grading it against a ceiling wider than the one its
	// author actually runs under would hand them a green proposal their own
	// next run then clamps away. The widenCeilingRepoAllowlist wrapper stays
	// exactly where it was — it is about this synthesis's own already-proven
	// repos and applies to whichever ceiling sits underneath it.
	base, cerr := s.effectiveCeiling(ctx)
	if cerr != nil {
		writeCeilingError(w, r, cerr)
		return
	}
	ceiling := widenCeilingRepoAllowlist(base.Spec, synthGitHubRepos(synth))
	clamped, clampWarns := composer.Clamp(synth, ceiling, base.Limits)
	if verr := validatePolicySpecLenient(clamped); verr != nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSynthesizedProfileInvalid, "synthesized profile invalid: "+verr.Error())
		return
	}
	runInput := composer.RunInput{
		Agent:            run.Agent,
		Repo:             run.Repo,
		Task:             run.Task,
		ConfinementClass: string(run.ConfinementClass),
		Interactive:      run.Interactive,
	}
	// Raise the run's confinement class to the clamped floor so the synthesized
	// profile is self-consistent (a run weaker than its policy floor is 422'd).
	var confWarn string
	runInput.ConfinementClass, confWarn = composer.ClampRunConfinement(runInput.ConfinementClass, clamped.MinConfinementClass)
	baseline, ok := s.baselineOr500(w, r)
	if !ok {
		return
	}
	runInput.Baseline = baseline
	items := composer.Grade(runInput, clamped)
	overall := composer.OverallLevel(items)

	warnings := append(append([]string{}, synthWarns...), clampWarns...)
	if confWarn != "" {
		warnings = append(warnings, confWarn)
	}
	if len(events) >= maxCaptureAuditEvents {
		warnings = append(warnings, captureAuditTruncatedNote)
	}
	// The same eBPF sensor notes reconcileRecordRun stamps onto
	// RecordTaskResult.Caveats — a synthesized profile is reviewed on this SAME
	// evidence, so it carries the same honesty note about how much of it is
	// kernel-corroborated (and the same split between what this capture shows
	// and what the host sensor is doing at review time).
	warnings = append(warnings, s.groundtruthCaveats(ctx, obs)...)

	s.recordAudit(ctx, s.auditEvent(&id, actorTypeFromRequest(r), principalFromRequest(r), "run.record.synthesize",
		id.String(), "success", mustJSON(map[string]any{
			"allowed_domains": clamped.AllowedDomains,
			"eligible_grants": len(clamped.EligibleGrants),
			"anomalies":       len(obs.Anomalies),
		})))

	writeJSON(w, http.StatusOK, profileResponse{
		Kind:           "profile_proposal",
		Proposed:       composeProposed{Run: runInput, InlinePolicy: clamped},
		RiskAssessment: items,
		OverallRisk:    overall,
		Observations:   obs,
		Warnings:       warnings,
	})
}

// runServerGrants is what a synthesis knows of the grants runID's MCP servers hold, which decides whose an
// unstamped mint was. A store that keeps no server rows, a failed read, or a run gone after an empty read is
// unknown, never an empty set (unlike mcpSandboxRowsOf): an empty set would credit the agent with every server's
// mint.
func (s *Server) runServerGrants(ctx context.Context, runID uuid.UUID) recordmode.MintAttribution {
	st, ok := s.cfg.Store.(store.RunMCPSandboxStore)
	if !ok {
		return recordmode.UnknownServerGrants("this store keeps no MCP server records")
	}
	rows, err := st.ListRunMCPSandboxes(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "profile: the run's MCP server rows could not be read; its minted grants are not attributed", slog.Any("err", err))
		return recordmode.UnknownServerGrants("the run's MCP server records could not be read")
	}
	if len(rows) == 0 {
		// Empty is a run with no server only while the run is there: retention deletes a run with its server
		// rows, and for good, so a run found after the read had none when it was read.
		if _, err := s.cfg.Store.GetRun(ctx, runID); err != nil {
			slog.WarnContext(ctx, "profile: the run could not be read after its MCP server rows read empty; its minted grants are not attributed", slog.Any("err", err))
			return recordmode.UnknownServerGrants("the run could not be found again after its MCP server records read empty")
		}
	}
	var ids []uuid.UUID
	for _, row := range rows {
		ids = append(ids, row.GrantIDs...)
	}
	return recordmode.KnownServerGrants(ids)
}
