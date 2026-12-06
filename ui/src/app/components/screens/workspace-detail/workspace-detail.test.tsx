/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from "react-router-dom";
import type { RecordResult, SetupModelProvider, SetupStatus, Workspace } from "../../../lib/types";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ModelAccessProvider } from "../../wardyn/model-access-context";
import { OPERATOR_ONLY_REASON } from "../../wardyn/copy";

const getWorkspaceMock = vi.fn();
const deleteWorkspaceMock = vi.fn();
const setRequirementsMock = vi.fn();
const setWorkspaceLLMCredMock = vi.fn();
const recordTaskMock = vi.fn();
const promoteRecordEgressMock = vi.fn();
const setApprovedEgressMock = vi.fn();
const setDeniedEgressMock = vi.fn();
const buildWorkspaceMock = vi.fn();
vi.mock("../../../lib/api/workspaces", () => ({
  workspaces: {
    getWorkspace: (...a: unknown[]) => getWorkspaceMock(...a),
    deleteWorkspace: (...a: unknown[]) => deleteWorkspaceMock(...a),
    setRequirements: (...a: unknown[]) => setRequirementsMock(...a),
    setWorkspaceLLMCred: (...a: unknown[]) => setWorkspaceLLMCredMock(...a),
    recordTask: (...a: unknown[]) => recordTaskMock(...a),
    promoteRecordEgress: (...a: unknown[]) => promoteRecordEgressMock(...a),
    setApprovedEgress: (...a: unknown[]) => setApprovedEgressMock(...a),
    setDeniedEgress: (...a: unknown[]) => setDeniedEgressMock(...a),
    buildWorkspace: (...a: unknown[]) => buildWorkspaceMock(...a),
    createWorkspace: vi.fn(),
  },
}));
const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));
const killRunMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({ runs: { killRun: (...a: unknown[]) => killRunMock(...a) } }));
vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn(), info: vi.fn(), warning: vi.fn() } }));
const getAvailabilityMock = vi.fn();
const getMyCapabilitiesMock = vi.fn();
vi.mock("../../../lib/api/permissions", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/permissions")>("../../../lib/api/permissions");
  return {
    ...actual,
    permissions: {
      ...actual.permissions,
      getAvailability: (...a: unknown[]) => getAvailabilityMock(...a),
      getMyCapabilities: (...a: unknown[]) => getMyCapabilitiesMock(...a),
    },
  };
});

import { toast } from "sonner";
import { AVAILABILITY } from "../../../lib/availability-copy";
import { WorkspaceDetailScreen } from "./workspace-detail";
import { STATES } from "../../wardyn/states";
import { HttpError, setExpectedPrincipal } from "../../../lib/api/core";

function ws(over: Partial<Workspace> = {}): Workspace {
  return {
    id: "ws-1",
    name: "payments",
    kind: "repo",
    source: "acme/payments",
    ref: "main",
    status: "scanned",
    created_at: "",
    updated_at: "",
    ...over,
  };
}

function setupStatus(overrides: Partial<SetupStatus> = {}): SetupStatus {
  return {
    ready: false,
    checks: [],
    auth: { mode: "local", local_loopback: true },
    runner: { driver: "docker", confinement_classes: ["CC1"] },
    providers: [],
    secrets: { present: [], github_app: false },
    age_key: { durable: false },
    has_runs: false,
    platform: { os: "linux", wsl: false, kvm: true },
    ...overrides,
  };
}

// Reads location.state so the CTA's contract with /runs (#10/D14: route
// state opens the New-Run dialog on arrival) is provable from THIS side
// without depending on the real RunsScreen or its own API surface.
function RunsRouteProbe() {
  const location = useLocation();
  const state = location.state as { openNewRun?: boolean } | null;
  return <div>runs screen{state?.openNewRun ? " (openNewRun)" : ""}</div>;
}

// modelProviders is undefined by default — no <ModelAccessProvider> mounted
// at all, the exact shape every case but #922's model-provider-arm ones
// renders (and behaviorally identical to a mounted Provider whose own status
// carries no model_providers key: both mean "no answer", resolvedModelProviders's
// own fail-open). Pass an array (including `[]`, a REAL loaded answer) to
// mount one, matching workspaces.test.tsx's own idiom.
function renderDetail(
  id = "ws-1",
  operator = true,
  securityOperator = operator,
  modelProviders?: SetupModelProvider[],
) {
  const screen = (
    <MemoryRouter initialEntries={[`/workspaces/${id}`]}>
      {/* 0.7 §B: the Sessions pane and both host cards moved to
          useSecurityOperator, so this fixture's viewer must be a MEMBER on
          both predicates; the workspace Delete/Rebuild controls it also
          asserts stay on useOperator. `securityOperator` defaults to
          `operator` so every existing caller is unchanged, and splits for the
          SECURITY-ADMIN persona (operator=false, securityOperator=true) — the
          caller F030 is about, which this fixture could not express. */}
      <OperatorProvider operator={operator} securityOperator={securityOperator}>
        <Routes>
          <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          <Route path="/workspaces" element={<div>back on the list</div>} />
          <Route path="/runs" element={<RunsRouteProbe />} />
          <Route path="/runs/:id" element={<div>run detail screen</div>} />
        </Routes>
      </OperatorProvider>
    </MemoryRouter>
  );
  if (modelProviders === undefined) return render(screen);
  return render(
    <ModelAccessProvider status={setupStatus({ model_providers: modelProviders })} onRefresh={() => {}}>
      {screen}
    </ModelAccessProvider>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  getSetupStatusMock.mockResolvedValue(setupStatus());
  // Never settles by default, so the Availability card stays empty in every
  // test that isn't about it.
  getAvailabilityMock.mockReturnValue(new Promise(() => {}));
  // Same idiom, same reason (#922): a test that isn't about "Start a run"'s
  // own availability must render byte-identical to before this hook existed —
  // caps stays null forever, and capabilityAllowed's own fail-open default
  // (null caps => allowed) is what that renders as.
  getMyCapabilitiesMock.mockReturnValue(new Promise(() => {}));
});

// The F031 case below queues two mockResolvedValueOnce answers on
// getWorkspaceMock. vi.clearAllMocks() above clears calls/results, not a
// queued ONCE implementation, so a failure before both are consumed (e.g. the
// first findByTestId times out) would otherwise leave the second queued and
// leak it into the very next test's first getWorkspace() call, failing it for
// an unrelated reason. Reset it every time, pass or fail.
afterEach(() => {
  getWorkspaceMock.mockReset();
});

describe("WorkspaceDetailScreen — not found", () => {
  it("a read the server worded shows its sentence, not the default line", async () => {
    getWorkspaceMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
    renderDetail();
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("shows a not-found state and navigates back to the list", async () => {
    getWorkspaceMock.mockResolvedValue(undefined);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    expect(await screen.findByText(/workspace not found/i)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /back to workspaces/i }));
    expect(await screen.findByText("back on the list")).toBeInTheDocument();
  });
});

describe("WorkspaceDetailScreen — header: name, source line, and Start a run", () => {
  it("shows the muted mono kind · source · ref line and offers Start a run unconditionally — no scan/status gating", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    expect(await screen.findByRole("heading", { name: "payments" })).toBeInTheDocument();
    expect(screen.getByText("repo · acme/payments · main")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /^start a run$/i }));
    expect(await screen.findByText("runs screen (openNewRun)")).toBeInTheDocument();
  });
});

describe("WorkspaceDetailScreen — header of a multi-source workspace (#2587)", () => {
  it("names the composition, never 'empty — discarded after the run'", async () => {
    getWorkspaceMock.mockResolvedValue(
      ws({
        kind: "",
        source: "",
        ref: undefined,
        sources: [
          { type: "local_dir", path: "/src/app" },
          { type: "repo", source: "org/lib" },
        ],
      }),
    );
    renderDetail();
    await screen.findByRole("heading", { name: "payments" });
    expect(screen.getByText("1 dir · 1 repo")).toBeInTheDocument();
    expect(screen.queryByText(/discarded after the run/)).not.toBeInTheDocument();
  });
});

// #922 (UT-7c), the person side: "Start a run" only NAVIGATES (it launches
// nothing itself), so this is the one place on this page a member-facing
// launch consequence belongs. Both reasons fold into the SAME generic
// sentence — see DENIED.WORKSPACE_NOT_AVAILABLE's own doc comment
// (permissions-copy.ts) for why neither ever names the resource.
describe("WorkspaceDetailScreen — Start a run, unavailable to this person (#922)", () => {
  it("disables Start a run and names the consequence when this workspace carries no allow for a non-operator caller", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    getMyCapabilitiesMock.mockResolvedValue({
      grants: [],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderDetail("ws-1", false);
    expect(await screen.findByRole("heading", { name: "payments" })).toBeInTheDocument();
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeDisabled());
    expect(screen.getByText("This workspace isn't available to you.")).toBeInTheDocument();
  });

  it("stays enabled for the same caller once an allow names them", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    getMyCapabilitiesMock.mockResolvedValue({
      grants: [
        {
          id: "g1",
          subject_type: "user_type",
          subject: "standard",
          capability: "workspace",
          value: "ws-1",
          effect: "allow",
          created_at: "",
        },
      ],
      enforcement: { workspace: true },
      session_groups: [],
      groups_snapshot_stale: false,
    });
    renderDetail("ws-1", false);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeEnabled());
    expect(screen.queryByText("This workspace isn't available to you.")).toBeNull();
  });

  it("stays enabled for an operator regardless — never asks /me/capabilities", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    expect(button).toBeEnabled();
    expect(getMyCapabilitiesMock).not.toHaveBeenCalled();
  });
});

// review round 3 (R3-1, R3-5): the model-provider arm had no coverage on
// this page at all. R3-6: this page has no run-type of its own — "Start a
// run" only NAVIGATES to New Run, it never picks Shell vs Agent itself — so,
// unlike the picker card and New Run's own Launch button, there is no
// isAgent to gate this arm on here; it applies unconditionally.
describe("WorkspaceDetailScreen — Start a run, the model-provider arm (#922)", () => {
  it("disables and names the consequence when a provider block exists but the pin isn't in it", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ llm_cred: { provider_ref: "bloomberg-gateway" } }));
    renderDetail("ws-1", true, true, []);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeDisabled());
    expect(screen.getByText("This workspace isn't available to you.")).toBeInTheDocument();
  });

  it("stays enabled when the pin IS in the caller's own filtered list", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ llm_cred: { provider_ref: "corp-gateway" } }));
    renderDetail("ws-1", true, true, [
      { id: "corp-gateway", kind: "anthropic_api_key", harnesses: [], host: "api.anthropic.com" },
    ]);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeEnabled());
    expect(screen.queryByText("This workspace isn't available to you.")).toBeNull();
  });

  it("stays enabled for a pinned workspace when there is no provider block at all", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ llm_cred: { provider_ref: "bloomberg-gateway" } }));
    renderDetail("ws-1", true, true, undefined);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeEnabled());
    expect(screen.queryByText("This workspace isn't available to you.")).toBeNull();
  });
});

// #1267: the server's own available_to_you — a per-value "Available to"
// restriction and a git-provider pin, neither of which this page's own two
// local checks (capabilityAllowed, workspaceModelProviderUnavailable) could
// ever answer for on their own (no grant, no llm_cred pin at all here).
describe("WorkspaceDetailScreen — Start a run, reads the server's available_to_you (#1267)", () => {
  it("disables Start a run when available_to_you is false, though no other reason here applies", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ available_to_you: false }));
    renderDetail("ws-1", false);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeDisabled());
    expect(screen.getByText("This workspace isn't available to you.")).toBeInTheDocument();
  });

  it("stays enabled when available_to_you is true", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ available_to_you: true }));
    renderDetail("ws-1", false);
    const button = await screen.findByRole("button", { name: /^start a run$/i });
    await waitFor(() => expect(button).toBeEnabled());
    expect(screen.queryByText("This workspace isn't available to you.")).toBeNull();
  });
});

// F1 (PR #1285 review): every WRITE response (promote-egress, set-requirements)
// never goes through either GET stamper, so the server now omits the key
// entirely rather than sending `false` — a pointer field with `omitempty`
// (internal/types/workspace.go). This pins the console's OWN half of that
// contract through the real write path: an operator who approves an observed
// host must keep seeing Start a run enabled, since :366's `!operator &&` guard
// was removed and workspaceUnavailableToCaller now reads this field for
// everyone.
describe("WorkspaceDetailScreen — Start a run survives a write response with no available_to_you key (F1)", () => {
  it("stays enabled for an operator after promoting observed egress", async () => {
    const rr: RecordResult = {
      run_id: "r1",
      label: "build & test",
      mode: "interactive",
      status: "recorded",
      observations: {
        domains: [{ host: "evil.example.com", allow_count: 1, deny_count: 0, pending_count: 0 }],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    getWorkspaceMock.mockResolvedValue(ws({ record_results: { "build-test": rr } }));
    // The write response carries no `available_to_you` key at all — exactly
    // what the server's omitempty *bool serializes when nothing stamped it.
    promoteRecordEgressMock.mockResolvedValue(ws({}));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();

    expect(await screen.findByRole("button", { name: /^start a run$/i })).toBeEnabled();

    await user.click(await screen.findByRole("button", { name: /approve 1 observed host/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(promoteRecordEgressMock).toHaveBeenCalled());

    expect(screen.getByRole("button", { name: /^start a run$/i })).toBeEnabled();
    expect(screen.queryByText("This workspace isn't available to you.")).toBeNull();
  });

  it("a bulk approve that skipped model-provider hosts says so in the toast", async () => {
    const rr: RecordResult = {
      run_id: "r1",
      label: "build & test",
      mode: "interactive",
      status: "recorded",
      observations: {
        domains: [{ host: "evil.example.com", allow_count: 1, deny_count: 0, pending_count: 0 }],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    getWorkspaceMock.mockResolvedValue(ws({ record_results: { "build-test": rr } }));
    promoteRecordEgressMock.mockResolvedValue({ ...ws({}), skipped_hosts: ["bedrock-runtime.us-east-1.amazonaws.com"] });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();

    await user.click(await screen.findByRole("button", { name: /approve 1 observed host/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(promoteRecordEgressMock).toHaveBeenCalled());
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith(
      "Approved 0 hosts. Skipped 1 model-provider host: bedrock-runtime.us-east-1.amazonaws.com",
    ));
  });
});

describe("WorkspaceDetailScreen — image row: three honest variants, never a /build fetch to find out", () => {
  it("standard sandbox image: no base_image, nothing detected — no Rebuild action", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    expect(await screen.findByText("standard sandbox image")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Rebuild" })).not.toBeInTheDocument();
  });

  it("devcontainer.json: the scan detected one — Rebuild calls buildWorkspace", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ profile: { has_devcontainer: true } as unknown as Record<string, unknown> }));
    buildWorkspaceMock.mockResolvedValue({ state: "building" });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    expect(await screen.findByText(".devcontainer/devcontainer.json (this repo, @main)")).toBeInTheDocument();
    expect(screen.getByText("Built as written — we don't modify it.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Rebuild" }));
    await waitFor(() => expect(buildWorkspaceMock).toHaveBeenCalledWith("ws-1", true));
    await waitFor(() => expect(toast.info).toHaveBeenCalledWith('Rebuild in progress for "payments"'));
  });

  it("Rebuild says nothing was rebuilt when the server answers done, and why on none", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ profile: { has_devcontainer: true } as unknown as Record<string, unknown> }));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    expect(await screen.findByText(".devcontainer/devcontainer.json (this repo, @main)")).toBeInTheDocument();
    vi.mocked(toast.success).mockClear();
    buildWorkspaceMock.mockResolvedValueOnce({ state: "done", image: "img" });
    await user.click(screen.getByRole("button", { name: "Rebuild" }));
    await waitFor(() => expect(toast.info).toHaveBeenCalledWith('Nothing to rebuild for "payments".', { description: undefined }));
    buildWorkspaceMock.mockResolvedValueOnce({ state: "none", detail: "no image builder" });
    await user.click(screen.getByRole("button", { name: "Rebuild" }));
    await waitFor(() => expect(toast.warning).toHaveBeenCalledWith('"payments" was not rebuilt.', { description: "no image builder" }));
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("pinned ref: an explicit base_image — no Rebuild action, the ref renders mono", async () => {
    getWorkspaceMock.mockResolvedValue(ws({ base_image: { kind: "byo", image: "ghcr.io/acme/dev@sha256:ab12" } }));
    renderDetail();
    expect(await screen.findByText("ghcr.io/acme/dev@sha256:ab12")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Rebuild" })).not.toBeInTheDocument();
  });
});

describe("WorkspaceDetailScreen — Delete workspace", () => {
  it("deletes and navigates back to the list", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    deleteWorkspaceMock.mockResolvedValue(undefined);
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    await user.click(await screen.findByRole("button", { name: /delete this workspace/i }));
    await user.click(await screen.findByRole("button", { name: /^delete workspace$/i }));
    await waitFor(() => expect(deleteWorkspaceMock).toHaveBeenCalledWith("ws-1"));
    expect(await screen.findByText("back on the list")).toBeInTheDocument();
  });

  it("a viewer sees the trigger disabled", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail("ws-1", false);
    expect(await screen.findByRole("button", { name: /delete this workspace/i })).toBeDisabled();
  });

  // #2885: the reason is a paragraph beside the control, not text inside a 32px icon button.
  it("a viewer's reason is visible text outside the icon button", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail("ws-1", false);
    const trigger = await screen.findByRole("button", { name: /delete this workspace/i });
    const reason = screen.getAllByText(OPERATOR_ONLY_REASON).find((el) => !trigger.contains(el));
    expect(reason).toBeDefined();
    expect(trigger).toHaveTextContent("");
  });
});

describe("WorkspaceDetailScreen — three cards only", () => {
  it("renders 'Recorded sessions' (renamed from 'Sessions'), 'Allowed hosts', and 'Denied hosts', never the retired Requirements/Detected/Env-as-code cards", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    expect(await screen.findByText("Recorded sessions")).toBeInTheDocument();
    expect(screen.getByText(/Run a task once with everything open/)).toBeInTheDocument();
    expect(screen.getByText("Allowed hosts · 1")).toBeInTheDocument();
    expect(screen.getByText("Denied hosts · 0")).toBeInTheDocument();
    expect(screen.queryByText("Requirements")).not.toBeInTheDocument();
    expect(screen.queryByText("Detected, not required")).not.toBeInTheDocument();
    expect(screen.queryByText("Env as code")).not.toBeInTheDocument();
  });

  // ui-wsDetail-4: the header's source-path CopyButton must say what it
  // copies — a bare "Copy" accessible name doesn't tell a screen-reader user
  // what's on their clipboard.
  it("the source-path CopyButton's accessible name says what it copies", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    await screen.findByText("Recorded sessions");
    expect(screen.getByRole("button", { name: "Copy source path" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /^copy$/i })).not.toBeInTheDocument();
  });
});

// Ported from the retired import-panel.test.tsx's "egress approvals confirm
// before applying" coverage — a session's one-click "Approve N observed
// hosts" is untrusted-content-derived (a run's own observed traffic, not
// something the operator typed), so it must gate behind the same confirm the
// rest of the app uses before actually promoting it.
describe("WorkspaceDetailScreen — a session's egress promotion confirms before applying", () => {
  it("does not call promoteRecordEgress until the confirm dialog is accepted", async () => {
    const rr: RecordResult = {
      run_id: "r1",
      label: "build & test",
      mode: "interactive",
      status: "recorded",
      observations: {
        domains: [{ host: "evil.example.com", allow_count: 1, deny_count: 0, pending_count: 0 }],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    // A host approved EARLIER is in the workspace's allowlist but was not
    // observed by this recording. The retired 404-fallback computed
    // approved ∪ observed and PUT that whole union; the third argument is now
    // the promote SUBSET the confirm approved, so this host must not appear.
    getWorkspaceMock.mockResolvedValue(
      ws({ record_results: { "build-test": rr }, approved_egress: ["already.example.com"] }),
    );
    promoteRecordEgressMock.mockResolvedValue(ws({}));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();

    await user.click(await screen.findByRole("button", { name: /approve 1 observed host/i }));
    expect(await screen.findByText(/approve egress to evil\.example\.com/i)).toBeInTheDocument();
    expect(promoteRecordEgressMock).not.toHaveBeenCalled();

    await user.click(screen.getByRole("button", { name: /approve host/i }));
    await waitFor(() =>
      expect(promoteRecordEgressMock).toHaveBeenCalledWith("ws-1", "build-test", ["evil.example.com"]),
    );
  });

  // requestPromoteEgress must subtract both ws.approved_egress and
  // profile.egress_domains, matching session-helpers.ts's newEgressHosts
  // (which drives the button's own count) — otherwise the confirm could list
  // an auto-allowed host the button never asked about. The bulk list is not
  // read-only either: it checkboxes, and only the checked subset is posted
  // (the server's own optional {"hosts":[…]} field).
  it("the confirm lists exactly what the button counted, and promotes only the hosts left checked", async () => {
    const rr: RecordResult = {
      run_id: "r1",
      label: "build & test",
      mode: "interactive",
      status: "recorded",
      observations: {
        domains: [
          { host: "proxy.golang.org", allow_count: 1, deny_count: 0, pending_count: 0 },
          { host: "nexus.corp.internal", allow_count: 1, deny_count: 0, pending_count: 0 },
          { host: "files.pythonhosted.org", allow_count: 1, deny_count: 0, pending_count: 0 },
        ],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    getWorkspaceMock.mockResolvedValue(
      ws({
        record_results: { "build-test": rr },
        profile: { egress_domains: ["proxy.golang.org"] } as unknown as Record<string, unknown>,
      }),
    );
    promoteRecordEgressMock.mockResolvedValue(ws({}));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();

    // The button already excludes the auto-allowed host from its own count.
    await user.click(await screen.findByRole("button", { name: /approve 2 observed hosts/i }));
    const dialog = within(await screen.findByRole("alertdialog"));
    expect(dialog.getByText(/nexus\.corp\.internal/)).toBeInTheDocument();
    expect(dialog.queryByText(/proxy\.golang\.org/)).not.toBeInTheDocument();

    // Everything starts checked; unchecking one must drop it from the POST.
    await user.click(dialog.getByRole("checkbox", { name: /approve files\.pythonhosted\.org/i }));
    await user.click(dialog.getByRole("button", { name: /approve 1 host$/i }));
    await waitFor(() =>
      expect(promoteRecordEgressMock).toHaveBeenCalledWith("ws-1", "build-test", ["nexus.corp.internal"]),
    );
  });
});

// T-68 / F031 (workspace-detail.tsx:238-254) — approveHosts re-fetches the
// workspace at CLICK time and merges onto THAT overlay, not the `ws` this
// screen mounted with. The confirm dialog can sit open for minutes, and the
// PUT is a full replacement, so approving a caught host while a concurrent
// write has landed elsewhere must not silently revert it.
describe("WorkspaceDetailScreen — approveHosts merges onto the freshest overlay, not a stale one (F031)", () => {
  it("re-fetches the workspace right before the PUT, so a write that landed while the confirm dialog was open survives", async () => {
    const learning: RecordResult = { run_id: "o1", label: "build & test", mode: "interactive", status: "recorded" };
    // A settled confined replay with ONE off-policy, blocked host — the same
    // shape record-pane.test.tsx's "confined replay" fixture uses to reach
    // CaughtHosts' single-host Approve button.
    const confinedRR: RecordResult = {
      run_id: "vr1",
      label: "build & test",
      mode: "interactive",
      confined: true,
      status: "recorded",
      observations: {
        domains: [{ host: "evil.example.com", allow_count: 0, deny_count: 2, pending_count: 0 }],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    const recordResults = { "build-test": learning, "verify:build-test": confinedRR };
    const mounted = ws({ record_results: recordResults, requirements: {} });
    // The CONCURRENT write: a different operator approved a different host
    // between this screen's mount and the click below. approveHosts' own
    // fresh fetch (its second call to getWorkspace) must return this, and its
    // key must survive into the PUT.
    const concurrent = ws({
      record_results: recordResults,
      requirements: { "egress:concurrent.example.com": { level: "required", provenance: "operator_set" } },
    });
    getWorkspaceMock.mockResolvedValueOnce(mounted).mockResolvedValueOnce(concurrent);
    setRequirementsMock.mockResolvedValue(ws({}));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();

    const blocked = await screen.findByTestId("verify-session-blocked");
    await user.click(within(blocked).getByRole("button", { name: /^approve$/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));

    await waitFor(() => expect(setRequirementsMock).toHaveBeenCalledTimes(1));
    // Both the concurrent write's own key (proving the merge read the FRESH
    // fetch, not the empty requirements map this screen mounted with) and the
    // just-approved host are in the one PUT.
    expect(setRequirementsMock).toHaveBeenCalledWith("ws-1", {
      "egress:concurrent.example.com": { level: "required", provenance: "operator_set" },
      "egress:evil.example.com": { level: "required", provenance: "operator_set" },
    }, "");
  });

  it("the PUT after the fresh read still names the person who approved, when another signed in meanwhile", async () => {
    // The server then refuses it rather than approve the host as the next person.
    const learning: RecordResult = { run_id: "o1", label: "build & test", mode: "interactive", status: "recorded" };
    const confinedRR: RecordResult = {
      run_id: "vr1",
      label: "build & test",
      mode: "interactive",
      confined: true,
      status: "recorded",
      observations: {
        domains: [{ host: "evil.example.com", allow_count: 0, deny_count: 2, pending_count: 0 }],
        minted_grant_ids: [],
      } as unknown as RecordResult["observations"],
    };
    const mounted = ws({ record_results: { "build-test": learning, "verify:build-test": confinedRR }, requirements: {} });
    let fresh!: (w: unknown) => void;
    getWorkspaceMock.mockResolvedValueOnce(mounted).mockImplementationOnce(() => new Promise((done) => (fresh = done)));
    setRequirementsMock.mockResolvedValue(ws({}));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    const blocked = await screen.findByTestId("verify-session-blocked");
    setExpectedPrincipal("a@example.com");
    await user.click(within(blocked).getByRole("button", { name: /^approve$/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(getWorkspaceMock).toHaveBeenCalledTimes(2));

    setExpectedPrincipal("b@example.com");
    fresh(mounted);
    await waitFor(() => expect(setRequirementsMock).toHaveBeenCalledTimes(1));
    expect(setRequirementsMock.mock.calls[0][2]).toBe("a@example.com");
    setExpectedPrincipal("");
  });
});

// The server takes a stamped clean replay back on a later read when a decision of its run lands late, so the
// page keeps reading for a while after the stamp (cleanVerdictMayMove) and shows the verdict it now holds; a
// replay stamped long ago is not read again.
describe("WorkspaceDetailScreen — a clean replay the server takes back", () => {
  const learning: RecordResult = { run_id: "o1", label: "build & test", mode: "interactive", status: "recorded" };
  const replay = (finishedAgoMs: number): RecordResult => ({
    run_id: "vr1", label: "build & test", mode: "interactive", confined: true, status: "recorded",
    clean: true, caught: 0, finished_at: new Date(Date.now() - finishedAgoMs).toISOString(),
  });
  const withReplay = (rr: RecordResult) => ws({ record_results: { "build-test": learning, "verify:build-test": rr } });
  afterEach(() => vi.useRealTimers());

  it("keeps reading a clean verdict stamped a minute ago, and shows it taken back", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    const clean = replay(60_000);
    getWorkspaceMock.mockResolvedValueOnce(withReplay(clean)).mockResolvedValue(withReplay({ ...clean, clean: false, caught: 1 }));
    renderDetail();
    expect(await screen.findByText("Replayed clean")).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(2500);
    expect(await screen.findByText("Replayed — caught 1")).toBeInTheDocument();
    expect(screen.queryByText("Replayed clean")).not.toBeInTheDocument();
    const reads = getWorkspaceMock.mock.calls.length;
    await vi.advanceTimersByTimeAsync(3 * 2500);
    expect(getWorkspaceMock).toHaveBeenCalledTimes(reads);
  });

  it("does not read again a clean verdict stamped eleven minutes ago", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    getWorkspaceMock.mockResolvedValue(withReplay(replay(11 * 60_000)));
    renderDetail();
    expect(await screen.findByText("Replayed clean")).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(3 * 2500);
    expect(getWorkspaceMock).toHaveBeenCalledTimes(1);
  });
});

// This screen never read useOperator at all — a viewer saw enabled
// Delete/lane toggles/record controls that all 403 server-side.
// UT-7b: GET /permissions/availability is securityOps, so the card (and its
// read) is only there for a security admin or a super admin. A person who can
// open their own workspace's page gets neither a card nor a 403.
describe("WorkspaceDetailScreen — the Availability card", () => {
  it("is absent, and never read, for a caller below the security tier", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail("ws-1", false);

    await screen.findByText("Recorded sessions");
    expect(screen.queryByText(AVAILABILITY.WORKSPACE_CARD_TITLE)).not.toBeInTheDocument();
    expect(getAvailabilityMock).not.toHaveBeenCalled();
  });

  it("is there for a security admin, reading this workspace's own id", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    getAvailabilityMock.mockResolvedValue({ kind: "workspace", value: "ws-1", restricted: false, allowed_by: [] });
    renderDetail("ws-1", false, true);

    expect(await screen.findByText(AVAILABILITY.WORKSPACE_CARD_TITLE)).toBeInTheDocument();
    expect(await screen.findByText(AVAILABILITY.LABEL)).toBeInTheDocument();
    expect(getAvailabilityMock).toHaveBeenCalledWith("workspace", "ws-1");
  });
});

describe("WorkspaceDetailScreen — a viewer's write controls are disabled", () => {
  it("disables the Sessions card's session controls, the Allowed hosts remove control, and the Denied hosts remove control", async () => {
    getWorkspaceMock.mockResolvedValue(
      ws({
        approved_egress: ["registry.npmjs.org"],
        denied_egress: ["evil.example.com"],
        record_results: {
          "build-test": { run_id: "r1", label: "build & test", mode: "interactive", status: "recorded" },
        },
      }),
    );
    renderDetail("ws-1", false);

    await screen.findByText("Recorded sessions");
    // Unconfounded by any OTHER disabled condition (busyTask, empty name):
    // proves the operator gate itself, not something else that happens to
    // already disable the control.
    expect(screen.getByLabelText(/session name/i)).toBeDisabled();
    expect(screen.getByRole("button", { name: /re-record/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Remove registry.npmjs.org" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Remove evil.example.com" })).toBeDisabled();
  });

  // 0.7 §B: PUT .../approved-egress and .../denied-egress register on
  // securityOps (routes.go:363,368) — a security admin decides which hosts a
  // workspace's runs may reach. The workspace Delete button beside them stays
  // super-only (ownsWorkspaceOrAdmin is still isOperator), so this asserts BOTH
  // halves of the split on one render.
  it("leaves the host-list removes live for a security admin, but not the workspace Delete", async () => {
    getWorkspaceMock.mockResolvedValue(
      ws({ approved_egress: ["registry.npmjs.org"], denied_egress: ["evil.example.com"] }),
    );
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-1"]}>
        <OperatorProvider operator={false} securityOperator={true}>
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );

    expect(await screen.findByRole("button", { name: "Remove registry.npmjs.org" })).not.toBeDisabled();
    expect(screen.getByRole("button", { name: "Remove evil.example.com" })).not.toBeDisabled();
    expect(screen.getByRole("button", { name: /delete this workspace/i })).toBeDisabled();
  });
});

// X3-F2 / F5-F1 — the detail page's Delete and Rebuild are the same classOwner
// route the list's kebab is, so they follow the row's OWNER, not the caller's
// tier. Both legs fail closed: an operator-owned row (owned_by absent) and an
// unresolved /me leave a member with nothing live.
describe("WorkspaceDetailScreen — Delete and Rebuild follow the row's owner", () => {
  function renderOwned(principal: string, over: Partial<Workspace> = {}, operatorResolved = true) {
    getWorkspaceMock.mockResolvedValue(
      ws({ profile: { has_devcontainer: true } as unknown as Record<string, unknown>, ...over }),
    );
    return render(
      <MemoryRouter initialEntries={["/workspaces/ws-1"]}>
        <OperatorProvider
          operator={false}
          securityOperator={false}
          principal={principal}
          operatorResolved={operatorResolved}
        >
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
  }

  it("a member's OWN row: Delete and Rebuild are live", async () => {
    renderOwned("dana@corp.example", { owned_by: "dana@corp.example" });
    expect(await screen.findByRole("button", { name: /delete this workspace/i })).not.toBeDisabled();
    expect(screen.getByRole("button", { name: "Rebuild" })).not.toBeDisabled();
  });

  it("someone else's row, and an unresolved /me, leave both parked", async () => {
    renderOwned("dana@corp.example", { owned_by: "" });
    expect(await screen.findByRole("button", { name: /delete this workspace/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Rebuild" })).toBeDisabled();

    cleanup();
    renderOwned("dana@corp.example", { owned_by: "dana@corp.example" }, false);
    expect(await screen.findByRole("button", { name: /delete this workspace/i })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Rebuild" })).toBeDisabled();
  });
});

// F5-F10: the subtitle must not claim the record loop "writes the
// least-privilege policy" — it writes `egress:` requirement rows; the policy
// hand-off is the separate optional "Save session profile" action. The
// retired sentence must appear nowhere.
describe("WorkspaceDetailScreen — the Recorded-sessions subtitle stops overclaiming", () => {
  // ticket: F5-F10
  it("never says the loop writes the least-privilege policy", async () => {
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    await screen.findByText("Recorded sessions");
    expect(screen.queryByText(/writes the least-privilege policy/i)).not.toBeInTheDocument();
  });
});

// F6-F3 (site 2): getSetupStatus() degrades to the synthetic READY_FALLBACK
// (unreachable:true) on any non-401 failure — hasLlmPath(READY_FALLBACK) is
// always false, so `.then((s) => setLlmReady(hasLlmPath(s)))` alone would
// tell an operator "no model provider configured" for a daemon that simply
// never answered. `unreachable` must read as unknown, not "no".
describe("WorkspaceDetailScreen — an unreachable setup status never claims no model provider", () => {
  // ticket: F6-F3 (site 2)
  it("shows no model-provider warning when the setup status is the synthetic unreachable fallback", async () => {
    getSetupStatusMock.mockResolvedValue(setupStatus({ unreachable: true }));
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    await screen.findByText("Recorded sessions");
    expect(screen.queryByText(/no model provider is configured/i)).not.toBeInTheDocument();
  });

  it("neg: a genuinely reachable, provider-less status still warns", async () => {
    getSetupStatusMock.mockResolvedValue(setupStatus());
    getWorkspaceMock.mockResolvedValue(ws());
    renderDetail();
    await screen.findByText("Recorded sessions");
    expect(await screen.findByText(/no model provider is configured/i)).toBeInTheDocument();
  });
});

// F5-F7: `load` needs a request token across an `:id` change — the component
// is REUSED across a workspace-to-workspace navigation (react-router keeps
// the same element mounted, only the param changes), so a slow response for
// the OLD id that resolves after the NEW id's own load could paint stale data
// under the new URL. Copies audit.tsx's drillRequestId idiom.
function NavButton({ to }: { to: string }) {
  const navigate = useNavigate();
  return (
    <button type="button" onClick={() => navigate(to)}>
      go to {to}
    </button>
  );
}

describe("WorkspaceDetailScreen — a stale load can't clobber a newer one", () => {
  // ticket: F5-F7
  it("renders workspace B even when A's load resolves after B's", async () => {
    let resolveA: (w: ReturnType<typeof ws>) => void = () => {};
    const aPromise = new Promise<ReturnType<typeof ws>>((res) => {
      resolveA = res;
    });
    getWorkspaceMock.mockImplementation((id: string) => {
      if (id === "ws-a") return aPromise;
      if (id === "ws-b") return Promise.resolve(ws({ id: "ws-b", name: "beta" }));
      return Promise.resolve(undefined);
    });
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    // Navigate to B (same mounted component, new :id param) before A's fetch
    // ever resolves.
    await user.click(screen.getByRole("button", { name: /go to \/workspaces\/ws-b/i }));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    // A's stale response lands last — it must not clobber B's render.
    resolveA(ws({ id: "ws-a", name: "alpha" }));
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "alpha" })).not.toBeInTheDocument();
  });
});

describe("WorkspaceDetailScreen — an egress approval belongs to the workspace it was asked on", () => {
  const rr = {
    run_id: "r1",
    label: "build & test",
    mode: "interactive",
    status: "recorded",
    observations: { domains: [{ host: "evil.example.com", allow_count: 1, deny_count: 0, pending_count: 0 }], minted_grant_ids: [] },
  } as unknown as RecordResult;
  const alpha = () => ws({ id: "ws-a", name: "alpha", record_results: { "build-test": rr } });
  const mountOnAlpha = () => {
    getWorkspaceMock.mockImplementation((id: string) => Promise.resolve(id === "ws-a" ? alpha() : ws({ id: "ws-b", name: "beta" })));
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
  };
  const askOnAlpha = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(await screen.findByRole("button", { name: /approve 1 observed host/i }));
    expect(await screen.findByText(/approve egress to evil\.example\.com/i)).toBeInTheDocument();
  };

  it("names the workspace in the question, and closes it when the operator moves to another", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    mountOnAlpha();
    await askOnAlpha(user);
    expect(screen.getByText(/approved for "alpha" yet/)).toBeInTheDocument();
    // The open modal hides the rest of the page from the tree, as browser back or a link from elsewhere would bypass it.
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    expect(screen.queryByText(/approve egress to evil\.example\.com/i)).not.toBeInTheDocument();
    expect(promoteRecordEgressMock).not.toHaveBeenCalled();
  });

  it("a write still out for the first workspace neither repaints the second nor starts a replay", async () => {
    let landA: (w: Workspace) => void = () => {};
    promoteRecordEgressMock.mockReturnValue(new Promise<Workspace>((res) => (landA = res)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    mountOnAlpha();
    await askOnAlpha(user);
    await user.click(screen.getByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(promoteRecordEgressMock).toHaveBeenCalledWith("ws-a", "build-test", ["evil.example.com"]));
    // The open modal hides the rest of the page from the tree, as browser back or a link from elsewhere would bypass it.
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    landA(alpha());
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Approved observed egress on "alpha"'));
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "alpha" })).not.toBeInTheDocument();
  });

  // The guided path: approve the held host, then replay the session confined. It is the only approve that chains a
  // second write, so it is the one a left-behind screen could keep going.
  const blockedRR = {
    run_id: "vr1",
    label: "build & test",
    mode: "interactive",
    confined: true,
    status: "recorded",
    observations: { domains: [{ host: "evil.example.com", allow_count: 0, deny_count: 0, pending_count: 1 }], minted_grant_ids: [] },
  } as unknown as RecordResult;
  const learnedRR = { run_id: "o1", label: "build & test", mode: "interactive", status: "recorded" } as RecordResult;
  const mountGuided = () => {
    const withReplay = () => ws({ id: "ws-a", name: "alpha", requirements: {}, record_results: { "build-test": learnedRR, "verify:build-test": blockedRR } });
    getWorkspaceMock.mockImplementation((id: string) => Promise.resolve(id === "ws-a" ? withReplay() : ws({ id: "ws-b", name: "beta" })));
    recordTaskMock.mockResolvedValue({ ok: true });
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    return withReplay;
  };
  const approveAndReplay = async (user: ReturnType<typeof userEvent.setup>) => {
    await user.click(await screen.findByRole("button", { name: /^approve 1 selected host and replay again$/i }));
    await user.click(await screen.findByRole("button", { name: /approve host/i }));
    await waitFor(() => expect(setRequirementsMock).toHaveBeenCalled());
  };

  it("on screen, an approved host is followed by the confined replay (control)", async () => {
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    setRequirementsMock.mockResolvedValue(withReplay());
    await approveAndReplay(user);
    await waitFor(() => expect(recordTaskMock).toHaveBeenCalledWith("ws-a", "build & test", true));
    expect(toast.success).toHaveBeenCalledWith("Approved egress to evil.example.com");
  });

  it("an approve still out for the first workspace names it and starts no replay once the operator has moved", async () => {
    let landA: (w: Workspace) => void = () => {};
    setRequirementsMock.mockReturnValue(new Promise<Workspace>((res) => (landA = res)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    const withReplay = mountGuided();
    await approveAndReplay(user);
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    landA(withReplay());
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Approved egress to evil.example.com on "alpha"'));
    await new Promise((r) => setTimeout(r, 0));
    expect(recordTaskMock).not.toHaveBeenCalled();
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
  });

  it("a failed write for the first workspace names it, so it is not read as the second's", async () => {
    let failA: (e: unknown) => void = () => {};
    setRequirementsMock.mockReturnValue(new Promise<Workspace>((_, rej) => (failA = rej)));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    mountGuided();
    await approveAndReplay(user);
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    failA(new Error("refused"));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('Failed to approve host on "alpha"', { description: "refused" }));
  });

  it("a delete still out for the first workspace does not pull the operator off the second", async () => {
    let doneA: () => void = () => {};
    deleteWorkspaceMock.mockReturnValue(new Promise<void>((res) => (doneA = res)));
    getWorkspaceMock.mockImplementation((id: string) => Promise.resolve(id === "ws-a" ? ws({ id: "ws-a", name: "alpha" }) : ws({ id: "ws-b", name: "beta" })));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    render(
      <MemoryRouter initialEntries={["/workspaces/ws-a"]}>
        <OperatorProvider operator securityOperator>
          <NavButton to="/workspaces/ws-b" />
          <Routes>
            <Route path="/workspaces/:id" element={<WorkspaceDetailScreen />} />
            <Route path="/workspaces" element={<p>back on the list</p>} />
          </Routes>
        </OperatorProvider>
      </MemoryRouter>,
    );
    await user.click(await screen.findByRole("button", { name: /delete this workspace/i }));
    await user.click(await screen.findByRole("button", { name: /^delete workspace$/i }));
    await waitFor(() => expect(deleteWorkspaceMock).toHaveBeenCalledWith("ws-a"));
    await user.click(screen.getByText(/go to \/workspaces\/ws-b/i));
    expect(await screen.findByRole("heading", { name: "beta" })).toBeInTheDocument();
    doneA();
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith("Workspace “alpha” deleted"));
    expect(screen.queryByText("back on the list")).not.toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "beta" })).toBeInTheDocument();
  });
});
