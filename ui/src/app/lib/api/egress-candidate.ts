/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A unit's candidate egress allowlist (internal/api/governance_egress_candidate.go): a list checked against every
// allowed request of the unit's runs, enforcing nothing. It arrives on GET /governance as a unit's
// `egress_candidate`, is set by PUT /governance/units/{id}/egress-candidate and cleared by DELETE on the same route.
// Both writes apply at once; neither is held for a second person.

import { asJson, asNoContent, wfetch } from "./core";

/** unitEgressCandidateView: the stored list (sorted, lower-cased) and its revision, `sha256:` and 64 hex. */
export interface UnitEgressCandidate {
  revision: string;
  allowed_domains: string[];
  set_by: string;
  set_at: string;
}

const path = (unitId: string) => `/governance/units/${encodeURIComponent(unitId)}/egress-candidate`;

/** PUT: sets or replaces the unit's candidate. `[]` is a valid list that allows nothing. A refusal throws HttpError
 *  with reason egress_candidate_invalid, naming the entry. */
export async function putUnitEgressCandidate(unitId: string, allowedDomains: string[]): Promise<UnitEgressCandidate> {
  const res = await wfetch(path(unitId), { method: "PUT", asPerson: true, body: JSON.stringify({ allowed_domains: allowedDomains }) });
  return asJson<UnitEgressCandidate>(res);
}

/** DELETE: clears the unit's candidate; 204 whether or not it had one. */
export async function deleteUnitEgressCandidate(unitId: string): Promise<void> {
  const res = await wfetch(path(unitId), { method: "DELETE", asPerson: true });
  await asNoContent(res);
}

/** The revision as the console shows it: the first 12 hex characters after `sha256:`. */
export function shortRevision(revision: string): string {
  return revision.replace(/^sha256:/, "").slice(0, 12);
}
