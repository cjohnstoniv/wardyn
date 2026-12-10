/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import type { SetupStatus } from "../../../lib/types";
import { WithDoor } from "../../../../test/door-harness";
import { MODEL_PROVIDERS, baseMe, baseStatus, providerStatus } from "../../../lib/test-fixtures";

const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));

// The connect popup + poll (#386) — mocked so the chip's CONNECT_ADO tests
// below drive the click without a real window.
// GET /me/scm-access: every per-user row, where /setup/status carries only the first (#2146).
const getMineMock = vi.fn();
vi.mock("../../../lib/api/scm-access", () => ({
  scmAccess: { getMine: (...a: unknown[]) => getMineMock(...a) },
}));

const adoConnectMock = vi.fn();
let adoBlockedUrl: string | null = null;
vi.mock("../../../lib/hooks/use-ado-connect", () => ({
  useAdoConnect: () => ({ connecting: false, connect: adoConnectMock, connectFallback: adoConnectMock, blockedUrl: adoBlockedUrl }),
}));

// The add-token dialog Getting started shares with Settings (#1430).
const storeOwnTokenMock = vi.fn();
vi.mock("../../../lib/api/ado-pat", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api/ado-pat")>()),
  adoPat: { storeOwnToken: (...a: unknown[]) => storeOwnTokenMock(...a) },
}));

const listSecretsMineMock = vi.fn();
const setSecretMock = vi.fn();
const deleteSecretMock = vi.fn();
vi.mock("../../../lib/api/secrets", () => ({
  secrets: {
    listSecretsMine: (...a: unknown[]) => listSecretsMineMock(...a),
    setSecret: (...a: unknown[]) => setSecretMock(...a),
    deleteSecret: (...a: unknown[]) => deleteSecretMock(...a),
  },
}));

const listRunsMock = vi.fn();
const createRunMock = vi.fn();
const getRunMock = vi.fn();
const killRunMock = vi.fn();
const getGrantsMock = vi.fn();
vi.mock("../../../lib/api/runs", () => ({
  runs: {
    // An admin's unfiltered read sees every person's runs (internal/api/runs_policy.go handleListRuns).
    listRuns: () => Promise.resolve([{ id: "someone-elses" }]),
    listRunsFiltered: async (...a: unknown[]) => ({ runs: await listRunsMock(...a), truncated: false, hiddenOlder: 0, hiddenKilled: 0 }),
    createRunWire: (...a: unknown[]) => createRunMock(...a),
    getRun: (...a: unknown[]) => getRunMock(...a),
    killRun: (...a: unknown[]) => killRunMock(...a),
    getGrants: (...a: unknown[]) => getGrantsMock(...a),
  },
}));

// DemoDetail (setup/demos-step.tsx, React.lazy'd below this page's demo
// sections) drags in the same runner graph demos-step.test.tsx stubs —
// xterm, live approvals, audit and the profile sheet are irrelevant to
// whether the RIGHT demo row pre-opens, so they stay inert markers here too.
vi.mock("../../attach-terminal", () => ({
  AttachTerminal: ({ runId }: { runId: string }) => <div data-testid="attach-terminal">{runId}</div>,
}));
vi.mock("../../wardyn/live-approvals", () => ({
  LiveApprovals: ({ runId }: { runId: string }) => <div data-testid="live-approvals">{runId}</div>,
}));
const listAuditMock = vi.fn();
vi.mock("../../../lib/api/audit", () => ({
  audit: { listAudit: (...a: unknown[]) => listAuditMock(...a) },
  egressFromAudit: () => [],
  demoAuditRows: () => [],
}));
vi.mock("../profile-review", () => ({
  ProfileReview: ({ runId }: { runId: string | null }) =>
    runId ? <div data-testid="profile-review">{runId}</div> : null,
}));
vi.mock("sonner", () => ({ toast: { error: vi.fn() } }));

const listKeysMock = vi.fn();
vi.mock("../../../lib/api/ssh-keys", () => ({
  sshKeys: { listKeys: (...a: unknown[]) => listKeysMock(...a) },
}));

const listWorkspacesMock = vi.fn();
vi.mock("../../../lib/api/workspaces", () => ({
  workspaces: {
    listWorkspaces: (...a: unknown[]) => listWorkspacesMock(...a),
    scanWorkspace: vi.fn(),
  },
}));

// The member's own ceiling, named by GET /policies/default. The default answer
// carries no unit_name — an UNASSIGNED member, which is what
// every case below except the governance ones is.
const getDefaultPolicyMock = vi.fn();
vi.mock("../../../lib/api/policies", () => ({
  policies: { getDefaultPolicy: (...a: unknown[]) => getDefaultPolicyMock(...a) },
}));

import { MemberGettingStarted } from "./member-getting-started";
import type { Me } from "../../../lib/api/health";
import { OperatorProvider } from "../../wardyn/operator-context";
import { ViewAccessProvider, type ViewAccess } from "../../wardyn/console-view";
import { CONNECTIONS } from "../../wardyn/copy/door";

function status(overrides: Partial<SetupStatus> = {}): SetupStatus {
  return baseStatus({
    ready: true,
    llm_ready: false,
    runner: { driver: "docker", confinement_classes: ["CC1"] },
    auth: { mode: "local", local_loopback: true },
    ...overrides,
  });
}

// The page reads its drive off the shell's ONE GET /me (operator-context's
// MeIdentity.userDrive), not a fetch of its own — so a case states its /me body
// here, exactly as app-shell hands it down.
// `shell` is WithDoor's own /setup/status read — this page (since #541)
// mounts no door of its own, but WithDoor is still the harness every screen
// under the shared model-access context renders through. `search` is a
// `?step=<id>` deep link on the page's own URL.
function renderPage(me: Me = baseMe(), shell: SetupStatus | null = null, search = "", access: ViewAccess = "url") {
  return render(
    <WithDoor status={shell} path={`/setup${search}`} operator={false}>
      <ViewAccessProvider value={access}>
        <OperatorProvider
          operator={false}
          securityOperator={false}
          userDrive={me.user_drive}
          userDriveDeniedByUnit={me.user_drive_denied_by_unit}
          userType={me.user_type ?? null}
        >
          <MemberGettingStarted />
        </OperatorProvider>
      </ViewAccessProvider>
    </WithDoor>,
  );
}

describe("MemberGettingStarted", () => {
  beforeEach(() => {
    localStorage.clear();
    getSetupStatusMock.mockReset().mockResolvedValue(status());
    getMineMock.mockReset().mockResolvedValue([]);
    listSecretsMineMock.mockReset().mockResolvedValue({ names: [], mine: [] });
    setSecretMock.mockReset().mockResolvedValue(undefined);
    deleteSecretMock.mockReset().mockResolvedValue(undefined);
    listRunsMock.mockReset().mockResolvedValue([]);
    listKeysMock.mockReset().mockResolvedValue([]);
    listWorkspacesMock.mockReset().mockResolvedValue([]);
    getDefaultPolicyMock.mockReset().mockResolvedValue({ min_confinement_class: "CC1" });
  });

  // #541: the page's own passive summary chip — no
  // in-page action any more (that lives on Your model connections, reached
  // through the link below it). computed by connectionsSummary
  // (lib/model-connections.ts), the SAME predicate that page's own header
  // chip reads, so the two can never disagree.
  describe("the connections summary chip reads status.model_providers/provider_access", () => {
    it("no provider block: Not set up by your admin, and no sign-in button anywhere", async () => {
      renderPage();
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).toBeInTheDocument();
      expect(screen.queryByRole("button", { name: "Sign in to AWS" })).not.toBeInTheDocument();
    });

    it("a provider block with every default connected: Ready", async () => {
      const s = providerStatus([{ provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "live" }]);
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_READY)).toBeInTheDocument();
    });

    // "expiring" still signs today — Ready, not Needs you (model-connections.ts's
    // own CONNECTED_STATES).
    it("the default provider expiring still reads Ready", async () => {
      const s = providerStatus([
        { provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "expiring" },
      ]);
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_READY)).toBeInTheDocument();
    });

    it("the default provider not connected: Needs you", async () => {
      const s = providerStatus([
        { provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "not_configured" },
      ]);
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NEEDS_YOU)).toBeInTheDocument();
    });

    // Packet MP-D case (d): a non-default row sitting unconnected raises no
    // alarm — only the default's own state counts.
    it("a non-default row unconnected does not turn Ready into Needs you", async () => {
      const s = providerStatus([
        { provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "live" },
        { provider: MODEL_PROVIDERS.anthropicKey, state: "not_configured" },
      ]);
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_READY)).toBeInTheDocument();
    });

    // Every provider disabled: the row list is empty even though the block
    // itself is present — the same "No providers" state packet MP-D draws.
    it("every provider disabled reads Not set up by your admin, not Needs you", async () => {
      const s = providerStatus([
        { provider: { ...MODEL_PROVIDERS.bedrock, disabled: true }, defaultFor: ["claude-code"], state: "not_configured" },
      ]);
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).toBeInTheDocument();
    });

    // `model_providers: []` is a REAL block that grants this caller nothing.
    it("model_providers: [] (a block granting nothing): Not set up", async () => {
      const s = status({ model_providers: [], provider_access: [] });
      getSetupStatusMock.mockResolvedValue(s);
      renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).toBeInTheDocument();
    });

    // Since 0.8 (#548) no install carries a model credential outside a
    // provider: with no block at all there is nothing connected, whatever the
    // deployment-wide llm_ready says.
    it("no model-providers block reads Not set up, even with llm_ready", async () => {
      getSetupStatusMock.mockResolvedValue(status({ llm_ready: true }));
      renderPage();
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).toBeInTheDocument();
      expect(screen.queryByText(CONNECTIONS.SUMMARY_READY)).not.toBeInTheDocument();
    });

    it("renders no chip at all before status has loaded", () => {
      renderPage();
      expect(screen.queryByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).not.toBeInTheDocument();
      expect(screen.queryByText(CONNECTIONS.SUMMARY_READY)).not.toBeInTheDocument();
      expect(screen.queryByText(CONNECTIONS.SUMMARY_NEEDS_YOU)).not.toBeInTheDocument();
    });

    // Every model credential is the person's own since 0.8 (#548), so the lede is CONNECTIONS.LEDE for any
    // provider block, and it is left out under the "Not set up by your admin" chip, which it would contradict (#2906).
    it("the lede is CONNECTIONS.LEDE with a provider block, and absent when the chip says Not set up", async () => {
      const s = providerStatus([{ provider: MODEL_PROVIDERS.bedrock, defaultFor: ["claude-code"], state: "live" }]);
      getSetupStatusMock.mockResolvedValue(s);
      const { unmount } = renderPage(baseMe(), s);
      expect(await screen.findByText(CONNECTIONS.LEDE)).toBeInTheDocument();
      unmount();
      getSetupStatusMock.mockResolvedValue(status());
      renderPage();
      expect(await screen.findByText(CONNECTIONS.SUMMARY_NOT_SET_UP)).toBeInTheDocument();
      expect(screen.queryByText(CONNECTIONS.LEDE)).not.toBeInTheDocument();
    });
  });
});
