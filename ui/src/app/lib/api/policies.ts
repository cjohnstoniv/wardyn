/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Run policies (admin-gated config): list/create/update/delete.
import type { ComponentRequirement, RunPolicy, RunPolicySpec } from "../types";
import type { PolicyContact } from "../types/site";
import type { RestrictionLimits, RestrictionSpec } from "./restrictions";
import { asJson, errText, HttpError, unwrapList, wfetch, withLimit } from "./core";

// GET /policies/default's body (internal/api/policies.go's
// defaultPolicyResponse): the resolved ceiling spec, EMBEDDED so the shape
// every existing consumer parses is unchanged, plus the name of the governance
// profile it came from.
//
// unit_name is ADDITIVE and OMITTED ENTIRELY for a caller with no
// assignment — absent, never "". That is what lets the member surfaces follow
// the absent-row doctrine: no profile ⇒ no chip, no line, no placeholder, and
// today's screens byte for byte.
// contexts (the caller's own units; absent for a caller no ceiling binds, or one the Default unit places who holds no live elevation) and
// unit_path (the answered unit and those above it, leaf first, names only; security admins only,
// absent for the Default unit) are the policy tree's.
export interface DefaultPolicyContext {
  unit_id: string;
  unit_name: string;
  home: boolean;
}
export interface DefaultPolicyRestriction {
  id: string;
  name: string;
  spec: RestrictionSpec;
  limits: RestrictionLimits;
  contact?: PolicyContact;
}
export type DefaultPolicy = RunPolicySpec & {
  // The restrictions that bind the caller in every unit (defaultPolicyRestriction).
  restrictions?: DefaultPolicyRestriction[];
  unit_name?: string;
  unit_path?: { id: string; name: string }[];
  contexts?: DefaultPolicyContext[];
};

// One thing a saved policy needs before a run can use it: the same row a
// component save answers (pkg/client's ComponentRequirement), a stored secret its
// grants name, present or missing in the saver's namespace. "missing" carries fix
// "add_secret". Advisory — a missing secret never refuses the save.
export type SaveRequirement = ComponentRequirement;

// POST /policies and PUT /policies/{id} answer the stored policy plus the list
// (pkg/client's PolicySaved). A RunPolicy for every existing caller.
export type PolicySaved = RunPolicy & { requirements: SaveRequirement[] };

export const policies = {
  // GET /api/v1/policies — all run policies (reverse creation order).
  async listPolicies(): Promise<RunPolicy[]> {
    const res = await wfetch(withLimit("/policies"), { method: "GET" });
    return unwrapList<RunPolicy>(await asJson<unknown>(res));
  },

  // POST /api/v1/policies  { name, spec } -> 201 created policy.
  // The server validates the spec; a 400 surfaces as an HttpError. restricted: the server restricts the new policy
  // ("Available to: Only these") before writing it, so it is never available to everyone; its list comes after.
  async createPolicy(name: string, spec: RunPolicySpec, opts: { restricted?: boolean } = {}): Promise<PolicySaved> {
    const res = await wfetch(opts.restricted ? "/policies?restricted=true" : "/policies", {
      method: "POST",
      asPerson: true,
      body: JSON.stringify({ name, spec }),
    });
    return asJson<PolicySaved>(res);
  },

  // GET /api/v1/policies/{id} -> one stored policy (the editor's reload after a refused save).
  async getPolicy(id: string): Promise<RunPolicy> {
    const res = await wfetch(`/policies/${encodeURIComponent(id)}`, { method: "GET" });
    return asJson<RunPolicy>(res);
  },

  // PUT /api/v1/policies/{id}  { name, spec, expected_updated_at } -> updated policy.
  // expectedUpdatedAt is the policy's updated_at exactly as it was read: a policy
  // saved since answers 409 policy_stale and nothing is written.
  async updatePolicy(id: string, name: string, spec: RunPolicySpec, expectedUpdatedAt: string): Promise<PolicySaved> {
    const res = await wfetch(`/policies/${encodeURIComponent(id)}`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify({ name, spec, expected_updated_at: expectedUpdatedAt }),
    });
    return asJson<PolicySaved>(res);
  },

  // GET /api/v1/policies/default — THE CALLER'S ceiling: the spec a run created
  // without a policy_id gets, and the ceiling their inline policy is clamped
  // against. Routed through effectiveCeiling since 0.7, so for a
  // member under a governance profile this answers with THAT profile's spec.
  // runIn answers for another of the caller's units (?run_in=, an id or exact name).
  async getDefaultPolicy(runIn?: string): Promise<DefaultPolicy> {
    const q = runIn ? `?run_in=${encodeURIComponent(runIn)}` : "";
    const res = await wfetch(`/policies/default${q}`, { method: "GET" });
    return asJson<DefaultPolicy>(res);
  },

  // DELETE /api/v1/policies/{id} -> 204.
  async deletePolicy(id: string): Promise<void> {
    const res = await wfetch(`/policies/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (!res.ok && res.status !== 404) {
      throw new HttpError(res.status, await errText(res));
    }
  },
};
