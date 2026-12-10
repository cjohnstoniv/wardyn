// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The model-credential refusal class and the two questions every door asks
// before choosing a model provider: is this a model run, and what does the site
// config say. The declared-mechanism gate that used to live here compared a
// fixed lane precedence against the roster; the model provider a run chooses
// replaced both (multi-provider design §2.5).
package api

import (
	"context"
	"log/slog"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// llmRefusalAuditReason is the MACHINE-READABLE class on a model-provider
// refusal's run.create/failure audit row and 422: "the run was refused over a
// model credential". Not copy: a wire value the console grades an ending by
// (lib/api/audit.ts's CREDENTIAL_REASON), so it never changes with the wording.
//
// Deliberately NOT narrowed to "a sign-in repairs it": the server states the
// CLASS, and the console decides whether to offer a door from the same
// model-access grading every other surface reads — a refusal whose renewal
// merely did not complete ("launch again in a moment") grades live and gets no
// button, correctly, without this key knowing anything about it. Declared in
// reasons_routes.go, not here (#656 review round: the docs guard only reads
// the two reasons files).

// createDoorIsModelRun answers isModelRun's own question for a create-door REQUEST rather than a resolved run.
// Workspace id AND source id are nil by construction on this door: seedRequestWorkspace (runs_create.go) never sets
// run.WorkspaceID from req.WorkspaceID, because that column is the TRUSTED scan/verify/record linkage a user-facing create
// must never claim, and a source-bound run (record/verify/build) is launched by newStepRun, never decoded from this door's
// body. So this door never produces the (workspace_id/source_id + non-interactive) shape isModelRun reads as a scan, and
// passing req.WorkspaceID through would misclassify an ordinary `--workspace` launch as one. A login run is never a model
// run here, whatever isModelRun would answer. A run-mode command that includes a harness is a model run too: the command
// can start the harness, which needs its model access.
// enforceRunModelProvider (run_model_provider.go) asks exactly this (#767), so the create door and dispatch can never ask a
// different question.
func createDoorIsModelRun(req createRunRequest) bool {
	_, harness := primaryHarness(req)
	return req.Task != harnessLoginTask && (isModelRun(req.TaskMode, nil, nil, req.Interactive) || (req.TaskMode == "exec" && harness))
}

// siteConfigForDispatch reads the operator-wide site config for ONE dispatch, retrying a failed read exactly once.
//
// This one read decides which artifact redirects apply, which upstream proxy the run gets, and which model provider serves
// it; a failed read refuses a model run outright (resolveProviderLane's mpRunUnreadable) rather than guess. That is right
// for a really unreadable site config and wrong for one dropped connection (a pgx pool blip), hence the retry.
// ONE retry, immediately, no delay: a dead pool answers instantly so the second attempt costs nothing, and a loop would
// turn one Postgres hiccup into a create request that hangs; the sweep and the caller's own retry cover the rest.
// It does NOT widen what is served on failure: the refusal downstream is unchanged, so a deployment whose site config
// really cannot be read still fails its model runs closed.
func (s *Server) siteConfigForDispatch(ctx context.Context) (types.SiteConfig, error) {
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err == nil {
		return sc, nil
	}
	slog.WarnContext(ctx, "wardynd: the site config read failed at dispatch; retrying once before the model provider is decided",
		slog.Any("err", err))
	return s.cfg.Store.GetSiteConfig(ctx)
}
