/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { AutonomyLevel, AutonomyRubric } from "./governance";

// One of AutonomyRubric's ten level-capping field names — what internal/composer/
// autonomy.go's applicableAutonomyCaps names a cap by, and what
// AutonomyResolution.BoundBy (below) carries. keyof, not a hand-typed union,
// so the two can never drift apart.
export type AutonomyRubricRowKey = Exclude<keyof AutonomyRubric, "agent_guardrail_locks">;

// applicableAutonomyCaps' own fixed field order (internal/composer/
// autonomy.go) — egress, then secrets, then confinement — the order
// FoldAutonomy lists tied causes in, so a rendered bound_by sentence reads the
// same on Review and at launch. Also the row order profile-rubric.tsx draws
// the editor's three groups in.
export const AUTONOMY_RUBRIC_ROW_KEYS: AutonomyRubricRowKey[] = [
  "egress_open",
  "egress_reviewed",
  "egress_sealed",
  "secrets_powerful",
  "secrets_baseline",
  "secrets_none",
  "confinement_cc1",
  "confinement_cc2",
  "confinement_cc3",
  "self_defined_component",
];

// AutonomyLevel's own weakest -> strongest ladder (internal/types/
// governance.go's AutonomyLevel.Rank()) — mirrors lib/types/runs.ts's
// CC_ORDER for the same reason: lib/ may not import from components/, so the
// rank order lives here beside the type it orders, and the display labels
// (AUTONOMY_META) live in components/wardyn/autonomy-meta.ts instead.
export const AUTONOMY_LEVEL_ORDER: AutonomyLevel[] = ["L0", "L1", "L2", "L3"];

// types.AutonomyEgressPosture / types.AutonomySecretsPosture — the two graded
// halves of a run's three-axis posture (internal/composer/autonomy.go).
export type AutonomyEgressPosture = "open" | "reviewed" | "sealed";
export type AutonomySecretsPosture = "powerful" | "baseline" | "none";
