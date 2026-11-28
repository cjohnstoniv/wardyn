/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Onboarded workspaces + the guided Import flow (scan/record). Verify/finalize
// are retired from the interim import panel; env-as-code generation stays
// available standalone via getEnvAsCode below. Run-creation pickers offer
// ONLY these onboarded workspaces; a run may not reference any other source.
import type {
  Workspace,
  WorkspaceBaseImageInput,
  WorkspaceKind,
  WorkspaceLLMCred,
  WorkspaceRequirementsMap,
  WorkspaceSourceInput,
  WorkspaceWriteResult,
} from "../types";
import { asJson, errEnvelope, errText, HttpError, launchDeadlineMs, unwrapList, wfetch, withLimit } from "./core";
import { setup } from "./setup";

// The deadline for a launch call that blocks on CreateSandbox, read from the deployment's own
// start deadlines (/setup/status). getSetupStatus never throws but a 401, and a status that
// carries none (older daemon, not Kubernetes) yields the LAUNCH_DEADLINE_MS floor.
async function launchDeadline(): Promise<number> {
  return launchDeadlineMs((await setup.getSetupStatus()).runner?.sandbox_start);
}

// ---- Composition + requirements-contract wire types ----
// These moved home to lib/types/workspaces.ts when the shared Workspace type
// caught up with the three-tier model; the re-exports below keep every
// existing `from "../api/workspaces"` importer compiling unchanged.
// One workspace's image-build view (GET/POST /workspaces/{id}/build).
export interface WorkspaceBuildState {
  state: "building" | "done" | "failed" | "none" | "nothing_to_build";
  image?: string;
  detail?: string;
  started_at?: string;
  // The build's output tail (bounded server-side) — present while the build
  // ran on THIS control-plane process; absent for a cache-hit "done" (nothing
  // was streamed this process) or a state with nothing built yet.
  log?: string[];
  // Present on done while the build record is current (workspace_image_record.go withBuildRecord).
  record?: { built_at: string };
}

export type {
  WorkspaceSourceKind,
  WorkspaceSourceInput,
  WorkspaceBaseImageKind,
  WorkspaceBaseImageInput,
  RequirementLevel,
  RequirementProvenance,
  WorkspaceRequirement,
  WorkspaceRequirementsMap,
} from "../types";

export const workspaces = {
  // GET /api/v1/workspaces — onboarded local dirs + repos (admin-gated). Run-
  // creation pickers offer ONLY these; a run may not reference any other source.
  async listWorkspaces(): Promise<Workspace[]> {
    const res = await wfetch(withLimit("/workspaces"), { method: "GET" });
    return unwrapList<Workspace>(await asJson<unknown>(res));
  },

  // POST /api/v1/workspaces  { name, kind, source, ref?, default_target?, llm_cred? } ->
  // 201 created workspace (status starts "pending_scan" until scanned).
  // llm_cred is the ONLY way to set a model/harness binding at create time —
  // editing an existing workspace's binding goes through setWorkspaceLLMCred
  // instead (updateWorkspace below ignores it, mirroring the server).
  //
  // sources/base_image are the composition-model shape (see the wire types
  // above) — mutually exclusive with kind/source/ref/default_target/writable
  // server-side (decodeWorkspaceRequest 400s if both are set); omit the legacy
  // scalar fields when passing sources. Optional and additive so every
  // existing single-source caller of this function is unaffected.
  async createWorkspace(input: {
    name: string;
    kind?: WorkspaceKind;
    source?: string;
    ref?: string;
    default_target?: string;
    writable?: boolean;
    llm_cred?: WorkspaceLLMCred;
    sources?: WorkspaceSourceInput[];
    base_image?: WorkspaceBaseImageInput;
    // The 201 carries the workspace PLUS any advisory `warnings` — the
    // legacy-scm_hosts grace is the one that reaches this door (F1). Callers
    // surface them; they never mean the create failed.
  }): Promise<WorkspaceWriteResult> {
    const res = await wfetch("/workspaces", { method: "POST", asPerson: true, body: JSON.stringify(input) });
    return asJson<WorkspaceWriteResult>(res);
  },

  // PUT /api/v1/workspaces/{id}  same body shape -> updated workspace.
  // Accepts the composition shape too (sources/base_image), like create: the
  // wizard persists its step-② base-image pick through here. Server-side, a
  // SOURCES change resets the reviewed state; an image-only change clears
  // just the build cache.
  async updateWorkspace(
    id: string,
    input: {
      name: string;
      kind?: WorkspaceKind;
      source?: string;
      ref?: string;
      default_target?: string;
      writable?: boolean;
      sources?: WorkspaceSourceInput[];
      base_image?: WorkspaceBaseImageInput;
    },
  ): Promise<WorkspaceWriteResult> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify(input),
    });
    return asJson<WorkspaceWriteResult>(res);
  },

  // The wizard's BUILD step. POST kicks the image build asynchronously
  // (202 building; 200 done / nothing_to_build / an honest none when this
  // host has no builder); GET polls it. A session launched after a
  // successful build hits the cache and starts immediately. refresh asks for
  // a build from fresh inputs even when the image is done (the Rebuild
  // button); without it a built workspace answers its cached done.
  async buildWorkspace(id: string, refresh = false): Promise<WorkspaceBuildState> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/build`, {
      method: "POST",
      ...(refresh && { body: JSON.stringify({ refresh: true }) }),
    });
    return asJson<WorkspaceBuildState>(res);
  },
  async getWorkspaceBuild(id: string): Promise<WorkspaceBuildState> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/build`, { method: "GET" });
    return asJson<WorkspaceBuildState>(res);
  },

  // PUT /api/v1/workspaces/{id}/approved-egress  { domains } -> the updated
  // workspace (same shape as GET /workspaces/{id}). FULL replacement + idempotent:
  // send the WHOLE desired allowlist, not a delta. These operator-approved hosts
  // are unioned into a run's egress allowlist at launch (like the profile's
  // egress_domains). The needs panel calls this to approve/remove a host.
  // version is the workspace's `updated_at` the list was read at, sent as If-Match: a save
  // from a page older than a decision made since answers 412 instead of dropping that decision.
  async setApprovedEgress(id: string, domains: string[], version?: string): Promise<Workspace> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/approved-egress`, {
      method: "PUT",
      asPerson: true,
      headers: version ? { "If-Match": version } : undefined,
      body: JSON.stringify({ domains }),
    });
    return asJson<Workspace>(res);
  },

  // PUT /api/v1/workspaces/{id}/denied-egress  { domains } -> the updated
  // workspace. setApprovedEgress's mirror for the operator-owned denied-egress
  // list (Phase 4 revocation): FULL replacement + idempotent, same shape. This
  // is the only way to undo a `deny · always` decision — including one that
  // bricked the workspace's model-provider credential injection (deny beats
  // allow at the proxy) — so the workspace detail screen's Denied hosts card
  // is the promised cure for the copy in denyDialogCopy/egressBlastRadius's
  // "always" cases (operator-only, like the route itself).
  async setDeniedEgress(id: string, domains: string[], version?: string): Promise<Workspace> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/denied-egress`, {
      method: "PUT",
      asPerson: true,
      headers: version ? { "If-Match": version } : undefined,
      body: JSON.stringify({ domains }),
    });
    return asJson<Workspace>(res);
  },

  // PUT /api/v1/workspaces/{id}/requirements  { requirements } -> the updated
  // workspace. FULL replacement, like setApprovedEgress above: send the whole
  // desired contract, not a delta. Keys are "secret:<name>" | "egress:<host>" |
  // "write:<host-path>" | "integration:<id>" (Workspace.Requirements' grammar
  // — integration:<id> is the one key that makes a non-AI integration
  // reachable at runtime); the server 400s on anything else
  // (internal/api/workspace_requirements_test.go). `person`: when this write follows another request, the person
  // that began under (core.ts WfetchInit.asPerson).
  async setRequirements(id: string, requirements: WorkspaceRequirementsMap, person?: string): Promise<Workspace> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/requirements`, {
      method: "PUT",
      asPerson: person ?? true,
      body: JSON.stringify({ requirements }),
    });
    return asJson<Workspace>(res);
  },

  // GET /api/v1/workspaces/{id} -> the single onboarded workspace, or undefined on
  // 404. The import panel polls this to watch one workspace's status advance
  // (scanning → scanned; building/verifying/ready are legacy-only now) without
  // re-listing every workspace.
  async getWorkspace(id: string): Promise<Workspace | undefined> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}`, { method: "GET" });
    if (res.status === 404) return undefined;
    return asJson<Workspace>(res);
  },

  // PUT /api/v1/workspaces/{id}/llm-cred  body = the WorkspaceLLMCred -> updated
  // Workspace. Sets/clears the operator-owned model/harness credential binding
  // for an EXISTING workspace/container (mode:"" clears it). A run that later
  // picks this workspace/container inherits it, injected proxy-side at
  // dispatch — never resident. The one way to change the binding post-create;
  // updateWorkspace's generic PUT does not touch it.
  async setWorkspaceLLMCred(id: string, cred: WorkspaceLLMCred): Promise<Workspace> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/llm-cred`, {
      method: "PUT",
      asPerson: true,
      body: JSON.stringify(cred),
    });
    return asJson<Workspace>(res);
  },

  // POST /api/v1/workspaces/{id}/record { name, confined }. Kicks an OPEN
  // (allow-all-egress) recording sandbox for one task under the strongest available
  // confinement.
  //   202 -> { run_id }: recording started; poll the workspace for the outcome.
  //   422 -> the agent is not enabled, or the person's Git sign-in is not connected
  //   503 -> reason record_no_runner: this control plane has no runner; any other
  //          reason is a read that failed just now (a credential, the providers)
  //   409 -> another import step (record/verify/…) is already running
  // A refusal carries the server's sentence (detail) and its reason.
  // Same 422/503/409-inline pattern as this file's other governed-run kickoffs:
  // EXPECTED, actionable states the pane renders inline as { ok:false, status,
  // detail }; any OTHER non-2xx throws.
  async recordTask(
    id: string,
    name: string,
    confined = false,
  ): Promise<{
    ok: boolean;
    status: number;
    record_run_id?: string;
    detail?: string;
    reason?: string;
    // The launched run's REAL confinement class (handleRecordWorkspace's own
    // `run.ConfinementClass`) — the caller's honest source for e.g. a CC1
    // open-egress banner, instead of guessing from the operator's persisted
    // default tier (which can disagree with what this particular runner/run
    // actually resolved to).
    confinement_class?: string;
    // Server-stated caveats about THIS launch (open-egress exfiltration
    // window on weak confinement, the masking caveat) — always present on a
    // 202, never silently dropped.
    warnings?: string[];
  }> {
    // Named interactive session (the server slugs `name` → the record_results key).
    // The operator drives the real activity in the attach shell. `confined` picks a
    // VERIFY session (default-deny egress, limited to the approved set) over an open
    // learning session — off-policy hosts are denied live in the confined case.
    // launchDeadlineMs: a record session IS a sandbox launch — same
    // CreateSandbox, same cold pull, and the same capacity wait on a full
    // cluster (see the constant's note in core.ts).
    const launchMs = await launchDeadline();
    const res = await wfetch(
      `/workspaces/${encodeURIComponent(id)}/record`,
      { method: "POST", asPerson: true, body: JSON.stringify({ name, confined }) },
      launchMs,
    );
    if (res.status === 202) {
      const body = await asJson<{ record_run_id?: string; confinement_class?: string; warnings?: string[] }>(res);
      return {
        ok: true,
        status: 202,
        record_run_id: body?.record_run_id,
        confinement_class: body?.confinement_class,
        warnings: body?.warnings,
      };
    }
    if (res.status === 422 || res.status === 503 || res.status === 409) {
      const env = await errEnvelope(res);
      return { ok: false, status: res.status, detail: env.message, ...(env.reason && { reason: env.reason }) };
    }
    if (!res.ok) throw new HttpError(res.status, await errText(res));
    return { ok: true, status: res.status };
  },

  // POST /api/v1/workspaces/{id}/record/{task}/promote-egress -> the updated
  // Workspace (record_results[task].egress_promoted flips true + egress:<host>
  // requirement rows folded in server-side). `hosts` is the SUBSET the operator
  // approved in the confirm dialog: the server validates every entry against
  // the recording's own promotable set (a model provider row's host is skipped,
  // not refused) and 422s any other host, so this can only ever narrow, never
  // widen. The skipped hosts come back in X-Wardyn-Record-Skipped-Hosts and are
  // returned as `skipped_hosts` (absent when none).
  //
  // No 404 fallback. The console ships baked into the server image, so a
  // backend without this endpoint is not a real deployment — and the fallback
  // that used to cover it PUT the full observed union onto approved_egress,
  // re-approving exactly the hosts the operator had just unchecked. A 404 is
  // now the error it is.
  async promoteRecordEgress(id: string, task: string, hosts: string[]): Promise<Workspace & { skipped_hosts?: string[] }> {
    const res = await wfetch(
      `/workspaces/${encodeURIComponent(id)}/record/${encodeURIComponent(task)}/promote-egress`,
      { method: "POST", asPerson: true, body: JSON.stringify({ hosts }) },
    );
    const skipped = (res.headers.get("X-Wardyn-Record-Skipped-Hosts") ?? "").split(",").map((h) => h.trim()).filter(Boolean);
    const ws = await asJson<Workspace>(res);
    return skipped.length ? { ...ws, skipped_hosts: skipped } : ws;
  },

  // GET /api/v1/workspaces/{id}/env-as-code -> { emitted_files } (same key as
  // finalize) — regenerates the committable files any time, so a repo
  // workspace's env-as-code does not die with the one-shot finalize response.
  // 422 (no scanned profile yet) surfaces via HttpError with the server's text.
  async getEnvAsCode(id: string): Promise<Record<string, string>> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/env-as-code`);
    const body = await asJson<{ emitted_files?: Record<string, string> }>(res);
    return body.emitted_files ?? {};
  },

  // POST /api/v1/workspaces/{id}/env-as-code/write -> { written_files }. Writes
  // the SAME generated files into the workspace's first local_dir source on
  // this host. LOCAL-DIR ONLY: a repo/ephemeral-only workspace has no host path
  // to write into — the server 422s and that surfaces via HttpError's message
  // (regenerate + commit yourself via getEnvAsCode above instead).
  // skipped names a file writeEnvAsCode refused to overwrite because it
  // already existed (today, exactly ".devcontainer/Dockerfile" when an
  // operator's own file is there) — written is filtered server-side so it
  // names only what was actually written.
  async writeEnvAsCode(id: string): Promise<{ written: Record<string, string>; skipped: string[] }> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}/env-as-code/write`, { method: "POST" });
    const body = await asJson<{ written_files?: Record<string, string>; skipped_files?: string[] }>(res);
    return { written: body.written_files ?? {}, skipped: body.skipped_files ?? [] };
  },

  // DELETE /api/v1/workspaces/{id} -> 204.
  async deleteWorkspace(id: string): Promise<void> {
    const res = await wfetch(`/workspaces/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (!res.ok && res.status !== 404) {
      throw new HttpError(res.status, await errText(res));
    }
  },

  // POST /api/v1/workspaces/{id}/scan — kick off a (re-)scan across every
  // attached source (internal/api/source_scan.go's handleScanWorkspace /
  // scanAttachedSources). The response body shape DIFFERS by outcome and is
  // NOT a Workspace: everything scanned INLINE (local dirs, ephemeral) comes
  // back 200 with the freshly-merged Workspace, while ANY repo source
  // launches a governed scan run per source (202 { scan_run_ids: [...],
  // workspace_id } — PLURAL, one id per launched run; the profile/status
  // updates asynchronously as each finishes). So callers must NOT treat the
  // body as a Workspace; re-fetch the list for the authoritative status.
  // F6-F4: the old stub read a singular `scan_run_id`, a DIFFERENT route's
  // key (the single-source handleScanSource) — this endpoint never sends it,
  // so every governed scan silently reported no run ids.
  async scanWorkspace(id: string): Promise<{ async: boolean; scanRunIds: string[] }> {
    // launchDeadlineMs: a repo scan launches a governed run per source and
    // blocks on its CreateSandbox before the 202 (scanAttachedSources ->
    // dispatchAndSettle) — the same cold-pull and capacity-wait exposure as
    // recordTask above.
    const launchMs = await launchDeadline();
    const res = await wfetch(
      `/workspaces/${encodeURIComponent(id)}/scan`,
      { method: "POST" },
      launchMs,
    );
    const body = await asJson<{ scan_run_ids?: string[] }>(res);
    return { async: res.status === 202, scanRunIds: body?.scan_run_ids ?? [] };
  },
};
