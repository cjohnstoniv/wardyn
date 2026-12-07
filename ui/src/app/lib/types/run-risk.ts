/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The graded risk types and the proposed run scalars. Re-exported by ./runs.

import type { Agent, ConfinementClass } from "./runs";

// Deterministic risk grade + setup-readiness checklist — mirror
// internal/composer's RiskItem/SetupItem and internal/api's PreflightResult.
// Moved here from the (now-deleted) AI Run Composer's own types/compose.ts:
// the composer UI is gone (stage-1 refactor), but the grader/checklist these
// describe still runs server-side for the manual wizard's own preflight (POST
// /runs/preflight, wizard.tsx) and Record Mode's profile synthesis
// (types/profile.ts) — both of which survive it.

// The graded risk level for one config choice / the overall proposal.
export type RiskLevel = "low" | "medium" | "high";

// One DETERMINISTICALLY graded config choice. risk_level is Wardyn's grade —
// never the LLM's self-assessment.
export interface RiskItem {
  field: string;
  value: string;
  risk_level: RiskLevel;
  rationale: string;
  invariant_ref?: string;
}

// POST /api/v1/policies/grade response — composer.Grade of a bare spec with no
// run attached (the policy panel's live safety meter). Same wire fields as
// PreflightResult's risk pair, but NON-optional: the grade endpoint is new, so
// there is no older-server tolerance to preserve — it always returns both.
export interface PolicyGrade {
  risk_assessment: RiskItem[];
  overall_risk: RiskLevel;
}

// The proposed run scalars shared by the run-preview surfaces that echo them
// back for a human to review before anything launches: the (retired) AI Run
// Composer's proposal and Record Mode's profile synthesis (ProfileProposal,
// types/profile.ts). devcontainer_repo is composer-only, kept for that
// proposal shape's sake.
export interface ComposeRunProposal {
  agent: Agent;
  repo: string;
  task: string;
  confinement_class?: ConfinementClass;
  interactive?: boolean;
  devcontainer_repo?: string;
}
