// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func (s *Server) runCapabilityRefusal(r *http.Request, kind, value, target, msg string) *runRefusal {
	allowed, err := s.capSeamAllowed(r.Context(), kind, value)
	if err != nil {
		return runServerError("resolve capability", err)
	}
	if allowed {
		return nil
	}
	d := authz.Deny(capKinds[kind].reason, target, msg)
	if kind == capFeature {
		// The same body refuse writes, plus the feature the refusal is about (value is the feature id).
		return &runRefusal{status: d.Status, decision: &d, body: errorBody{Error: msg, Reason: string(d.Reason), Feature: value}}
	}
	return runDenied(d)
}

// inboundDeclaredRefusal is featureInbound at create, preflight and policy preview: asked when the REQUEST
// declares an inbound app, in its inline_policy or the keys of its policy_overlay. A stored policy's or a
// ceiling's inbound apps are the admin's choice, so a run that only inherits them is not asked (the capability
// doctrine, as for a stored policy's components). Operators never reach it (runRequestGovernance returns first).
func (s *Server) inboundDeclaredRefusal(r *http.Request, req createRunRequest) *runRefusal {
	spec, _ := requestPolicyRules(req)
	if spec == nil || !slices.ContainsFunc(spec.UIApps, func(a types.UIApp) bool { return a.Inbound }) {
		return nil
	}
	return s.runCapabilityRefusal(r, capFeature, featureInbound, "runs.ui_apps",
		"Inbound apps aren't turned on for you. Ask your admin, or declare the app without inbound.")
}

// seededImageRefusal re-checks the image an attached workspace's base image set (seed.imageOpen: the
// request named none). The digest rule binds it whoever owns the workspace. The grant re-check is only for a
// member-owned workspace's image: applying it to operator-owned workspaces would refuse their images
// wherever capImage is off.
func (s *Server) seededImageRefusal(r *http.Request, seed workspaceSeed, image string) *runRefusal {
	if !seed.imageOpen {
		return nil
	}
	// The digest rule first: a grant, exact or prefix, still needs a pinned ref while it is on.
	if refusal := s.imageDigestRefusal(r.Context(), image, true); refusal != nil {
		return refusal
	}
	if seed.imageOwner == "" {
		return nil
	}
	granted, err := s.capGranted(r.Context(), capImage, image)
	if err != nil {
		return runServerError("resolve capability", err)
	}
	if granted {
		return nil
	}
	// The SAME refusal the explicit --image branch raises (target, reason and
	// shape), because it is the same capability answered about the same value —
	// only the door differs, and the message says which one.
	return runDenied(authz.Deny(authz.ReasonBYOIUser, "runs.image",
		"image "+image+" comes from your own workspace's base image and is not granted to you — "+
			"ask an admin for an image grant that covers it, or launch with the agent's convention image"))
}

// imageGrantRefusal holds each image to the digest rule and to the caller's image grants. at names image i in a
// sentence (containers[0]); badShape is the refusal of an image that is not one bounded ref pinned by digest, which
// is answered before any sentence echoes the ref, since this door runs before the shape checks.
func (s *Server) imageGrantRefusal(ctx context.Context, images []string, at func(i int) string, badShape func(i int) *runRefusal) *runRefusal {
	for i, image := range images {
		if !containerImageOK(image) {
			return badShape(i)
		}
		if refusal := s.imageDigestRefusal(ctx, image, false); refusal != nil {
			return refusal
		}
		granted, err := s.capGranted(ctx, capImage, image)
		if err != nil {
			return runServerError("resolve capability", err)
		}
		if !granted {
			return runDenied(authz.Deny(authz.ReasonBYOIUser, "runs.image", fmt.Sprintf(
				"%s: image %s is not granted to you — ask an admin for an image grant that covers it", at(i), image)))
		}
	}
	return nil
}

func containerImages(cs []client.RunContainer) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Image
	}
	return out
}

func adoptedImages(cs []client.AdoptedContainer) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Image
	}
	return out
}

func (s *Server) runRequestGovernance(r *http.Request, req createRunRequest) (governanceCeiling, *runRefusal) {
	if s.runUngoverned(r.Context()) {
		c, err := s.boundaryOperatorCeiling(r.Context())
		if err != nil {
			return governanceCeiling{}, runServerError("read the Wardyn boundary", err)
		}
		return c, nil
	}
	// One capability snapshot for every field below (capBatch's ctx memo).
	r = r.WithContext(withCapBatch(r.Context()))
	if req.DevcontainerRepo != "" {
		return governanceCeiling{}, runDenied(authz.Deny(authz.ReasonBYOIUser, "runs.image",
			"a custom devcontainer repo (devcontainer_repo) is operator-only; launch with the agent's convention image or an onboarded workspace's base image"))
	}
	if req.Image != "" {
		// The digest rule first: a grant, exact or prefix, still needs a pinned ref while it is on.
		if refusal := s.imageDigestRefusal(r.Context(), req.Image, false); refusal != nil {
			return governanceCeiling{}, refusal
		}
		granted, err := s.capGranted(r.Context(), capImage, req.Image)
		if err != nil {
			return governanceCeiling{}, runServerError("resolve capability", err)
		}
		if !granted {
			// Read only on this refusal, never on a granted launch; the batch is in ctx, so the switch read is
			// memoized. An error keeps the plain sentence.
			if binds, berr := s.imageGrantWouldBind(r.Context(), req.Image); berr == nil && binds && s.imageRequestOfferedQuiet(r) {
				return governanceCeiling{}, runDenied(authz.Deny(authz.ReasonBYOIUser, "runs.image",
					"image "+req.Image+" is not granted to you — request it in Approvals, ask an admin for an image grant that covers it, "+
						"or launch with the agent's convention image or an onboarded workspace's base image"))
			}
			return governanceCeiling{}, runDenied(authz.Deny(authz.ReasonBYOIUser, "runs.image",
				"image "+req.Image+" is not granted to you — ask an admin for an image grant that covers it, "+
					"or launch with the agent's convention image or an onboarded workspace's base image"))
		}
	}
	if refusal := containersCountRefusal(req); refusal != nil {
		return governanceCeiling{}, refusal
	}
	if refusal := s.imageGrantRefusal(r.Context(), containerImages(req.Containers),
		func(i int) string { return fmt.Sprintf("containers[%d]", i) }, containerImageRefusal); refusal != nil {
		return governanceCeiling{}, refusal
	}
	// The count first, so the per-image loop never runs over an unbounded list: this door runs before the shape checks.
	if refusal := adoptedCountRefusal(req); refusal != nil {
		return governanceCeiling{}, refusal
	}
	if isAdoptedRun(req) {
		if refusal := s.imageGrantRefusal(r.Context(), adoptedImages(req.Workload.Containers),
			func(i int) string { return fmt.Sprintf("workload.containers[%d]", i) }, adoptedImageRefusal); refusal != nil {
			return governanceCeiling{}, refusal
		}
	}
	// Every workspace the request selects, workspace_id first, each once and in
	// request order, so the refusal names the first one not granted.
	ids := attachedWorkspaceIDs(req)
	if req.WorkspaceID != nil {
		ids = append([]uuid.UUID{*req.WorkspaceID}, ids...)
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			continue
		}
		if refusal := s.runCapabilityRefusal(r, capWorkspace, id.String(), "runs.workspace",
			"you are not granted workspace "+id.String()+" — ask an admin for access, or launch without a workspace"); refusal != nil {
			return governanceCeiling{}, refusal
		}
	}
	// An empty agent names nothing to bound — an exec run may legitimately omit
	// it (agentRequirementError), and gating "" would refuse those on a kind
	// that has nothing to say about them.
	if req.Agent != "" {
		if refusal := s.runCapabilityRefusal(r, capAgent, req.Agent, "runs.agent",
			"you are not granted agent "+req.Agent+" — ask an admin to grant it, or launch one you hold"); refusal != nil {
			return governanceCeiling{}, refusal.forTool(harnessRefusalTool(req))
		}
	}
	// The stored policy the caller SELECTED, and only that: a run naming no
	// policy runs under its own ceiling, which is nothing to bound.
	if req.PolicyID != nil {
		if refusal := s.runCapabilityRefusal(r, capPolicy, req.PolicyID.String(), "runs.policy",
			"Stored policy "+req.PolicyID.String()+" isn't available to you. Ask your admin, or launch without policy_id."); refusal != nil {
			return governanceCeiling{}, refusal
		}
	}
	if refusal := s.inboundDeclaredRefusal(r, req); refusal != nil {
		return governanceCeiling{}, refusal
	}
	ceiling, err := s.effectiveCeiling(r.Context())
	if err != nil {
		return governanceCeiling{}, ceilingRunRefusal(err)
	}
	return ceiling, nil
}

func (s *Server) runGovernancePosture(r *http.Request, req createRunRequest, ceiling governanceCeiling, complete bool) *runRefusal {
	if ceiling.Unit == nil {
		return nil
	}
	name := ceiling.Unit.Name
	policy := s.ceilingPolicy(r.Context(), ceiling)
	// exec runs a bare command: no agent, no toolgate, nothing for tool_rules to
	// bind. A profile that wants supervised tool use has to be able to close the
	// door that routes around the gate entirely.
	if ceiling.Limits.DenyTaskModeExec && req.TaskMode == "exec" {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.task_mode", fmt.Sprintf(
			"`task_mode=exec` is not allowed by your governance profile %q — an exec run carries no agent and no tool approvals, so nothing supervises it. Launch with an agent instead.", name)).WithPolicy(policy).OnKnob(ceiling.lockOf("deny_task_mode_exec")))
	}
	// The same door through an interactive run: a task with interactive_start
	// unset or "shell" is run by the image as `bash -lc` at boot, before anyone
	// attaches. Same predicate as the autonomy gate and dispatch, so the limit
	// and the seed cannot disagree; `!= "agent"` keeps an unknown value refused.
	if ceiling.Limits.DenyTaskModeExec && req.InteractiveStart != "agent" && interactiveBootSeed(requestIsInteractive(req), req.Task) != "" {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.interactive_start", fmt.Sprintf(
			"a shell startup command is not allowed by your governance profile %q — with `interactive_start` unset or `shell` the task runs as a shell command at sandbox boot, before anyone attaches, unattended the way exec does. Launch with `interactive_start=agent`, or without a task.", name)).WithPolicy(policy).
			OnKnob(ceiling.lockOf("deny_task_mode_exec")))
	}
	// An extra container runs what the agent sends it over the sandbox's loopback, outside tool approvals: the
	// same unsupervised door as exec.
	if ceiling.Limits.DenyTaskModeExec && len(req.Containers) > 0 {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.containers", fmt.Sprintf(
			"extra containers are not allowed by your governance profile %q — an extra container runs what the agent sends it inside the sandbox, outside tool approvals, unattended the way exec does. Launch without containers.", name)).
			WithPolicy(policy).OnKnob(ceiling.lockOf("deny_task_mode_exec")))
	}
	// A pod the platform creates runs what its image runs, with nobody at a prompt: the same unsupervised door.
	if ceiling.Limits.DenyTaskModeExec && isAdoptedRun(req) {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.workload", fmt.Sprintf(
			"adopted pods are not allowed by your governance profile %q: a pod your platform creates runs what its image runs, unattended, the way exec does", name)).
			WithPolicy(policy).OnKnob(ceiling.lockOf("deny_task_mode_exec")))
	}
	// Post-coercion, and that is the whole gate. req.Interactive is still the RAW
	// field here — this function runs before the empty-task→interactive coercion
	// — so reading it directly would be evaded by simply omitting the task, which
	// is the one request shape a deny_interactive profile most needs to refuse.
	if ceiling.Limits.DenyInteractive && (req.Interactive || (complete && requestIsInteractive(req))) {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.interactive", fmt.Sprintf(
			"interactive runs are not allowed by your governance profile %q, and a request with no task comes up interactive too. Launch with a task, and without `--interactive`.", name)).WithPolicy(policy).OnKnob(ceiling.lockOf("deny_interactive")))
	}
	return nil
}

func (s *Server) runGovernanceSupervision(r *http.Request, req createRunRequest, ceiling governanceCeiling) *runRefusal {
	if ceiling.Unit == nil {
		return nil
	}
	name := ceiling.Unit.Name
	policy := s.ceilingPolicy(r.Context(), ceiling)
	if !governanceHoldRules(ceiling) {
		return nil
	}
	// The pre-attach seed span runs skip-permissions with no toolgate and
	// no human at the pane yet, so the "interactive is human-supervised"
	// rationale above is explicitly false for it — which is why this refusal is NOT
	// scoped to the derivation's non-interactive lane the way the codex one is.
	if req.SeedAutoTools {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.seed_auto_tools", fmt.Sprintf(
			"`seed_auto_tools` is not allowed by your governance profile %q: its tool rules hold or deny, and the pre-attach seed runs before any human is at the pane. Launch without it.", name)).WithPolicy(policy).OnKnob(ceiling.lockOf("tool_rules")))
	}
	// A command run can start any harness it includes, and nothing pauses a
	// harness a command starts: the DenyTaskModeExec rationale, on the hold-rules
	// lane. Before the codex arm, which a command naming codex-cli would meet too.
	if req.TaskMode == "exec" {
		if t, ok := primaryHarness(req); ok {
			return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.tools", fmt.Sprintf(
				"A harness your command can start is not allowed under your governance profile %q: its tool rules hold or deny, and nothing can pause a harness a command starts. Remove the harness, or choose an interactive environment.", name)).WithPolicy(policy).OnKnob(ceiling.lockOf("tool_rules")).With("tool", t.ID))
		}
	}
	// Scoped to exactly the case where effectiveToolApprovals WOULD derive
	// hold: codex-cli has no external tool-approval contract, so a derived hold
	// there would silently ship the unsupervised run the explicit-hold refusal
	// exists to reject — the same contradiction, arriving through a
	// field the caller never set.
	if !requestIsInteractive(req) && slices.Contains(taskAgents(req), codexHarness) {
		return runDenied(authz.Deny(authz.ReasonGovernanceUnit, "runs.agent", fmt.Sprintf(
			"codex-cli is not supported under your governance profile %q: its tool rules hold or deny, and codex-cli has no external tool-approval contract. Launch a different agent.", name)).WithPolicy(policy).OnKnob(ceiling.lockOf("tool_rules")))
	}
	return nil
}

func (s *Server) runQuotaRefusal(r *http.Request, ceiling governanceCeiling) *runRefusal {
	limit := ceiling.Limits.MaxConcurrentRuns
	if ceiling.Unit == nil || limit <= 0 {
		return nil
	}
	active, err := s.cfg.Store.CountActiveRunsBy(r.Context(), principalFromRequest(r))
	if err != nil {
		return runServerError("count active runs", err)
	}
	if active < limit {
		return nil
	}
	return s.runQuotaDenial(r, ceiling, active)
}

// runQuotaDenial is POST /runs's refusal at max_concurrent_runs, with the count that refused it: the count before
// the insert, or the insert's own under the lock on the person.
func (s *Server) runQuotaDenial(r *http.Request, ceiling governanceCeiling, active int) *runRefusal {
	limit := ceiling.Limits.MaxConcurrentRuns
	return runDenied(authz.Deny(authz.ReasonRunQuota, "runs.quota", fmt.Sprintf(
		"too many runs at once (max %d) — your governance profile %q caps how many runs you can have going, and %d are still active. Stop one first.",
		limit, ceiling.Unit.Name, active)).WithPolicy(s.ceilingPolicy(r.Context(), ceiling)).OnKnob(ceiling.lockOf("max_concurrent_runs")))
}
