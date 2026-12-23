/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { PolicyContact } from "./site";
import type { RunOverrides } from "./new-run-contract";

/** The recorded New Run edits; `clamped` lists, as "field value", the ones the ceiling then dropped. */
export type RunOverridesDiff = RunOverrides & { clamped?: string[] };

// internal/policyref.Provenance: the layer that set one value of a run's policy
// ("deployment", "unit" with the leaf's name, "member" or "operator"), the
// contact to ask, and locked once a layer forbids lower layers to change it
// (never set until a boundary or delegation can lock a knob).
export interface PolicyProvenance {
  layer: string;
  name?: string;
  contact?: PolicyContact;
  locked?: boolean;
}
