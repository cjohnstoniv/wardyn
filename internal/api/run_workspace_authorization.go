// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func (s *Server) repoAdmissionRefusal(r *http.Request, repos ...string) *runRefusal {
	repos = presentRepos(repos)
	if refusal := repoURLUserinfoRefusal(repos...); refusal != nil {
		return refusal // in every provider mode, before anything reads or echoes the URL
	}
	if len(repos) == 0 || s.cfg.Store == nil {
		return nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		return runServerError("get site config", err)
	}
	if !providersConfigured(sc) {
		return nil // legacy open mode — byte-identical to 0.7.1
	}
	operator := s.runUngoverned(r.Context())
	for _, repo := range repos {
		if msg := admissionRefusal(sc, repo, operator); msg != "" {
			return runError(admissionRefusalStatus(operator), reasonWorkspaceRepoNotAdmitted, msg)
		}
	}
	s.auditLegacyHostAdmissions(r.Context(), sc, repos)
	return nil
}

func (s *Server) workspaceProvidersRefusal(r *http.Request, target string, repos ...string) *runRefusal {
	if len(repos) == 0 || s.cfg.Store == nil || s.runUngoverned(r.Context()) {
		return nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		return runServerError("get site config", err)
	}
	if !providersConfigured(sc) {
		return nil // legacy open mode — byte-identical to 0.7.1
	}
	seen := map[string]bool{}
	for _, repo := range repos {
		row := admitRepoURL(sc, repoCloneURL(repo)).Provider
		if row.ID == "" || seen[row.ID] {
			continue
		}
		seen[row.ID] = true
		if refusal := s.runCapabilityRefusal(r, capWorkspaceProvider, row.ID, target,
			fmt.Sprintf(capProvider403, row.Kind)); refusal != nil {
			return refusal
		}
	}
	return nil
}

// workspaceSavedImage names the image a workspace's base image chose, for a run whose request named none. That
// reference is the workspace owner's registry coordinate, which a member who may launch the workspace is not
// served, so a refusal never carries it, whatever its length or characters.
const workspaceSavedImage = "The workspace's saved base image"

// workspaceBaseImageNoBuilderMsg refuses a run whose image a workspace's base
// image chose, on a control plane with no image builder. No kind is used as-is:
// every run's work starts through agent-run, which only the wrap puts in the image
// (FinalizeBase). It names what works instead.
const workspaceBaseImageNoBuilderMsg = workspaceSavedImage + " needs Wardyn's runner tools added by the image builder " +
	"before a run can use it, and this control plane has no image builder wired, so no run was created. " +
	"An admin wires the builder (Docker substrate only), or sets the workspace's base image to recommended. " +
	"A command that needs no model then runs on the stock agent image " +
	"(or the workspace's convention image where a builder is wired) and needs no model provider."

// workspacePrewrappedTail follows a prewrapped hint on the workspace door: a ready registered digest runs as is, so
// no wrap or builder is asked for, and the workspace is pointed at the digest.
const workspacePrewrappedTail = "For a workspace, select the checked digest as its saved base image, or run that digest explicitly, " +
	"then retry; no run was created."

// workspaceNoBuilderMsg is workspaceBaseImageNoBuilderMsg for the image a workspace chose, or, when msg,
// imageBuildRefusal's refusal, starts with the prewrappedHint for it, that hint (naming the saved base
// image, not its reference) and workspacePrewrappedTail alone.
func workspaceNoBuilderMsg(msg, image string) string {
	if strings.HasPrefix(msg, prewrappedHint(image)) {
		return prewrappedHintFor(workspaceSavedImage, image) + " " + workspacePrewrappedTail
	}
	return workspaceBaseImageNoBuilderMsg
}

func (s *Server) seedAuthorizedWorkspace(ctx context.Context, r *http.Request, spec *types.RunPolicySpec, req *createRunRequest) (workspaceSeed, *runRefusal) {
	// First, before a single source is folded: authorize EVERY selection against
	// the CALLER. Everything below this line reasons about host paths that are
	// about to become binds, and until now nothing on the path asked whose
	// workspace they came from — the only member-mount check downstream is
	// evaluated against the workspace OWNER, so any member (and a security
	// admin, a tier defined never to reach the host) could name another
	// member's workspace id and get their directory bound inside a sandbox they
	// control. The store-less case is left to seedRequestWorkspace, which
	// answers it with its own 422.
	if s.cfg.Store != nil {
		for _, id := range attachedWorkspaceIDs(*req) {
			if _, refusal := s.workspaceLaunchSelection(r, id); refusal != nil {
				return workspaceSeed{}, refusal
			}
		}
	}
	seed, refusal := s.seedRequestWorkspace(ctx, spec, req)
	if refusal != nil {
		return workspaceSeed{}, refusal
	}
	if refusal := s.seededImageRefusal(r, seed, req.Image); refusal != nil {
		return workspaceSeed{}, refusal
	}
	if msg, reason := validateImageShape(*req); msg != "" {
		return workspaceSeed{}, runError(http.StatusBadRequest, reason, msg)
	}
	// The builder or registration refusal is carried on the seed, not returned: stepImageBuild answers it
	// after the confinement floor and the placement gates, which name what the caller can fix first.
	if msg, reason := s.imageBuildRefusal(ctx, *req); msg != "" {
		if reason == reasonImageBuilderUnavailable && seed.imageOpen {
			msg = workspaceNoBuilderMsg(msg, req.Image)
		}
		if reason == reasonPrewrappedImageNotRegistered && seed.imageOpen {
			msg = prewrappedNotReadyMsg(workspaceSavedImage)
		}
		seed.buildRefusal = runError(http.StatusBadRequest, reason, msg)
	}
	if code, reason, err := s.validateWorkspaceSources(ctx, *spec, s.launchCarrierRule(r, seed.attached)); err != nil {
		return workspaceSeed{}, runError(code, reason, "workspace: "+err.Error())
	}
	// The caller-scoped twin of the onboarding gate above: onboarded is not the
	// same question as "onboarded BY SOMEONE THIS CALLER MAY LAUNCH AS", and a
	// policy naming a host path directly never passes through the workspace_id
	// door that answers the second one.
	//
	// #656 H1: the not-onboarded arm of BOTH this check and validateWorkspaceSources
	// above answers with the SAME reason (reasonWorkspaceSourceNotOnboarded) —
	// deliberately, since the message is already byte-identical for the same
	// cross-member existence-oracle reason (see authorizeSpecWorkspaceSources' own
	// doc comment): a distinguishable reason would reopen exactly what the shared
	// sentence closes.
	if code, reason, err := s.authorizeSpecWorkspaceSources(ctx, r, *spec); err != nil {
		return workspaceSeed{}, runError(code, reason, "workspace: "+err.Error())
	}
	// Both provider gates sit at this chokepoint, over the RESOLVED spec's repos
	// — the un-bypassable one, reached alike by workspace_id, a stored policy and
	// a hand-authored inline policy. ADMISSION runs first (the operator-binding
	// question), then the member capability.
	//
	// HERE and not in validateWorkspaceSources above, which is the other function
	// that sees the resolved spec: this scope holds the request, so the refusal
	// can read the caller's tier (a member's 403 names the kind, an operator's 422
	// lists the addresses) and answer the frozen sentence verbatim rather than
	// through that function's "workspace: " error prefix. Its other two callers
	// are the POLICY write doors (policies.go), where nothing clones.
	repos := repoLocatorsOf(spec.WorkspaceRepos)
	if refusal := s.repoAdmissionRefusal(r, repos...); refusal != nil {
		return workspaceSeed{}, refusal
	}
	if refusal := s.workspaceProvidersRefusal(r, "runs.workspace_provider", repos...); refusal != nil {
		return workspaceSeed{}, refusal
	}
	return seed, nil
}

// Missing and foreign selections share a 404 before seeding; the seed helper
// otherwise answers a missing row with 422, revealing whether it exists.
func (s *Server) workspaceLaunchSelection(r *http.Request, id uuid.UUID) (types.Workspace, *runRefusal) {
	if s.cfg.Store == nil {
		return types.Workspace{}, runError(http.StatusInternalServerError, reasonWorkspaceStoreUnavailable, "get workspace: no store configured")
	}
	ws, err := s.cfg.Store.GetWorkspace(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return types.Workspace{}, runError(http.StatusNotFound, reasonWorkspaceNotFound, "workspace not found")
	}
	if err != nil {
		return types.Workspace{}, runServerError("get workspace", err)
	}
	if !s.mayLaunchWorkspace(r, ws) {
		return types.Workspace{}, runDenied(authz.Deny(authz.ReasonNotOwner, ws.ID.String(), "workspace not found").AsIf(authz.Reason(reasonWorkspaceNotFound)))
	}
	return ws, nil
}
