/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Wardyn boundary routes (internal/api/boundary.go), both securityOps. The PUT replaces the whole document,
// takes the GET's ETag as If-Match (a stale draft is a 412), and is held for a second person where one is
// required (202, thrown as PendingChangeError by asJson). The dry run writes nothing.
import { asJson, wfetch } from "./core";
import type { ConfinementClass } from "../types/runs";
import type { DesktopControls, GrantSpec, LocalFolderRules } from "../types/policy";
import type { PolicyContact } from "../types/site";
import type { ListBinding } from "./governance";

export type BoundaryMode = "no_limits" | "hard_limits";

/** types.BoundarySpec: every knob is optional; an unset knob narrows nothing. */
export interface BoundarySpec {
  allowed_domains?: string[];
  denied_domains?: string[];
  allow_all_egress?: boolean;
  min_confinement_class?: ConfinementClass;
  eligible_grants?: GrantSpec[];
  // The desktop directions every run is held to (#2967); a direction left unset is its default.
  desktop?: DesktopControls;
  // The least strict rule for content leaving any run; a run's own is at least this strict.
  data_out?: "allowed" | "review" | "blocked";
  // The walls for folders from a person's computer every run keeps; a run's own only add to them.
  local_folders?: LocalFolderRules;
  /** The Azure DevOps capabilities a run may hold, at launch, at each request and at each credential resolve. pr means its parts; absent is no cap. */
  azure_devops_capabilities?: string[];
  /** The GitHub capabilities the GitHub CLI and git pushes may use, at launch. Absent is no cap. */
  github_capabilities?: string[];
  /** The gateways whose secret-backed headers a run may send. Absent or [] allows none, in either mode. */
  provider_secret_headers?: BoundarySecretHeader[];
}

/** One provider_secret_headers entry: an exact gateway host, and optionally one header and the sources allowed. */
export interface BoundarySecretHeader {
  host: string;
  header?: string;
  sources?: string[];
}

/** boundarySecretHeaderStop: a provider's secret-backed header the drafted boundary stops. */
export interface BoundarySecretHeaderStop {
  provider: string;
  header: string;
  host: string;
}

export interface BoundaryLimits {
  max_end_ahead_sec?: number;
}

/** types.BoundaryWrite: the PUT body, and the part of the document a write replaces. */
export interface BoundaryWrite {
  mode: BoundaryMode;
  spec: BoundarySpec;
  limits: BoundaryLimits;
  contact?: PolicyContact;
  // The knobs no unit may change while the boundary is in hard_limits; absent keeps the stored locks.
  locked_knobs?: string[];
  // Absent keeps the stored reasons, less those of entries the list no longer holds; a map replaces them.
  domain_reasons?: Record<string, string>;
}

/** types.Boundary. */
export interface Boundary {
  mode: BoundaryMode;
  spec: BoundarySpec;
  limits: BoundaryLimits;
  contact?: PolicyContact;
  locked_knobs?: string[];
  domain_reasons?: Record<string, string>;
  updated_by?: string;
  updated_at?: string;
  /** This caller's save would be held for a second human; absent when it applies at once. */
  save_held_for_approval?: boolean;
}

/** The document with the ETag the response carried, which the next PUT sends back as If-Match. */
export type BoundarySnapshot = Boundary & { etag?: string | null };

/** boundaryChange: one knob the drafted boundary narrows, as the read redaction shows it. */
export interface BoundaryChange {
  knob: string;
  before: unknown;
  after: unknown;
}

export interface BoundaryReportRow {
  id: string;
  name: string;
  changes: BoundaryChange[];
}

export interface BoundaryReportAssign {
  id: string;
  subject_type: string;
  subject: string;
  unit_id: string;
  unit_name: string;
  changes: BoundaryChange[];
}

/** boundaryProviderCap: one Azure DevOps provider row the drafted cap narrows (the entries it removes, pr expanded). */
export interface BoundaryProviderCap {
  id: string;
  ceiling_removed: string[];
  default_profile_removed?: string[];
}

/** boundaryReport: only the rows the drafted boundary would narrow are listed. */
export interface BoundaryReport {
  target: "boundary";
  deployment: BoundaryChange[];
  units: BoundaryReportRow[];
  stored_policies: BoundaryReportRow[];
  memberships: BoundaryReportAssign[];
  provider_rows: BoundaryProviderCap[];
  provider_secret_headers: BoundarySecretHeaderStop[];
}

/** listSourceView, only the fields the boundary page reads. */
interface ListSourceRead {
  name: string;
  revision: string;
  fetched_at: string;
  failing_since?: string;
  bindings?: { target: "boundary" | "unit"; unit_id?: string; knob: string; revision?: string }[];
}

const withEtag = async (res: Response): Promise<BoundarySnapshot> => ({ ...(await asJson<Boundary>(res)), etag: res.headers.get("ETag") });

export const boundary = {
  // GET /api/v1/governance/boundary. No row reads as no_limits.
  async get(): Promise<BoundarySnapshot> {
    return withEtag(await wfetch("/governance/boundary", { method: "GET" }));
  },

  // PUT /api/v1/governance/boundary: 200 -> the stored document, 202 -> PendingChangeError, 400/409/412 -> HttpError.
  async put(body: BoundaryWrite, etag?: string | null): Promise<BoundarySnapshot> {
    return withEtag(
      await wfetch("/governance/boundary", {
        method: "PUT", asPerson: true,
        headers: etag ? { "If-Match": etag } : {},
        body: JSON.stringify(body),
      }),
    );
  },

  // GET /api/v1/governance/list-sources (securityOps), narrowed to the knobs a source keeps on the boundary, with
  // the revision the boundary holds.
  async listBindings(): Promise<ListBinding[]> {
    const r = await asJson<{ sources?: ListSourceRead[] }>(await wfetch("/governance/list-sources", { method: "GET" }));
    // The server always sends both arrays. A reply without them is not "nothing is kept": it is unread, and the
    // caller fails closed on it like any other failed read.
    if (!Array.isArray(r.sources) || r.sources.some((s) => !Array.isArray(s.bindings))) {
      throw new Error("The list sources answered without their sources or bindings.");
    }
    return r.sources.flatMap((s) =>
      s.bindings!
        .filter((b) => b.target === "boundary")
        .map((b) => ({ knob: b.knob, source: s.name, revision: b.revision || s.revision, fetched_at: s.fetched_at, ...(s.failing_since ? { failing_since: s.failing_since } : {}) })),
    );
  },

  // POST /api/v1/governance/dry-run: what the drafted spec and limits would narrow, judged as hard_limits.
  async dryRun(body: Pick<BoundaryWrite, "spec" | "limits">): Promise<BoundaryReport> {
    const res = await wfetch("/governance/dry-run", { method: "POST", asPerson: true, body: JSON.stringify(body) });
    const r = await asJson<Partial<BoundaryReport>>(res);
    return { target: "boundary", deployment: r.deployment ?? [], units: r.units ?? [], stored_policies: r.stored_policies ?? [], memberships: r.memberships ?? [], provider_rows: r.provider_rows ?? [],
      provider_secret_headers: r.provider_secret_headers ?? [] };
  },
};
