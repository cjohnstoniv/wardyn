/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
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
vi.mock("../../attach-terminal", () => ({ AttachTerminal: () => null }));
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
import { TIMEOUT_STATUS } from "../../../lib/api/core";
import { END_RESULT_UNKNOWN } from "../../wardyn/copy/run-lifetime";
import { WorkspaceDetailScreen } from "./workspace-detail";
import { STATES } from "../../wardyn/states";
import { HttpError } from "../../../lib/api/core";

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

describe("WorkspaceDetailScreen — Done recording with no answer", () => {
  it("says the result is unknown, not that the stop failed, and reads the workspace again", async () => {
    const rr = { run_id: "run-1", status: "recording" } as unknown as NonNullable<Workspace["record_results"]>[string];
    getWorkspaceMock.mockResolvedValue(ws({ record_results: { "build-test": rr } }));
    killRunMock.mockRejectedValueOnce(new HttpError(TIMEOUT_STATUS, "no answer"));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    renderDetail();
    const done = await screen.findByRole("button", { name: /done recording/i });
    const reads = getWorkspaceMock.mock.calls.length;
    await user.click(done);
    await waitFor(() => expect(toast.info).toHaveBeenCalledWith(END_RESULT_UNKNOWN));
    expect(toast.error).not.toHaveBeenCalled();
    await waitFor(() => expect(getWorkspaceMock.mock.calls.length).toBeGreaterThan(reads));
  });
});
