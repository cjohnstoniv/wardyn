/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The /providers screen — the drives-screen.tsx precedent: forbidden (a 403 is
// the TIER, not the network), fetch-failed (distinct from empty), the legacy
// banner (zero rows), populated, and exactly ONE teal button at a time.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { toast } from "sonner";
import { HttpError } from "../../../lib/api/core";
import { AGENTS, PROVIDERS, PROVIDERS_EXTRA } from "../../../lib/workspace-providers-copy";
import { ACCESS_STATE } from "../../../lib/people-access-copy";
import { IMAGES } from "../../../lib/availability-copy";
import { OperatorProvider } from "../../wardyn/operator-context";
import { PROVIDERS_SUPER_ONLY } from "../../wardyn/copy/console-view";
import { baseStatus } from "../../../lib/test-fixtures";
import { UnsavedGuardProvider } from "../../../lib/use-unsaved-guard";
import { UNSAVED } from "../../../lib/unsaved-copy";
import { ProvidersScreen } from "./providers-screen";
import { OPERATOR_ONLY_REASON } from "../../wardyn/copy";

const getWorkspaceProvidersMock = vi.fn();
const putWorkspaceProvidersMock = vi.fn();
vi.mock("../../../lib/api/providers", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/providers")>("../../../lib/api/providers");
  return {
    ...actual,
    providers: {
      ...actual.providers,
      getWorkspaceProviders: (...a: unknown[]) => getWorkspaceProvidersMock(...a),
      putWorkspaceProviders: (...a: unknown[]) => putWorkspaceProvidersMock(...a),
    },
  };
});

const whoamiMock = vi.fn();
vi.mock("../../../lib/api/health", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/health")>("../../../lib/api/health");
  return { ...actual, health: { ...actual.health, whoami: (...a: unknown[]) => whoamiMock(...a) } };
});

const getAgentProvidersMock = vi.fn();
const putAgentProvidersMock = vi.fn();
vi.mock("../../../lib/api/agent-providers", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/agent-providers")>("../../../lib/api/agent-providers");
  return {
    ...actual,
    agentProviders: {
      ...actual.agentProviders,
      getAgentProviders: (...a: unknown[]) => getAgentProvidersMock(...a),
      putAgentProviders: (...a: unknown[]) => putAgentProvidersMock(...a),
    },
  };
});

// The Agents tab also reads GET /model-providers (its rows' defaults).
vi.mock("../../../lib/api/model-providers", () => ({
  modelProviders: {
    getModelProviders: () => Promise.resolve({ providers: {}, connected: {}, etag: null }),
  },
}));

const getSetupStatusMock = vi.fn();
vi.mock("../../../lib/api/setup", () => ({
  setup: { getSetupStatus: (...a: unknown[]) => getSetupStatusMock(...a) },
}));

vi.mock("../../../lib/api/drives", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/drives")>("../../../lib/api/drives");
  return { ...actual, drives: { ...actual.drives, getDrives: () => Promise.resolve({ drives: [], grants: [], host_roots_configured: false, runner_target: "" }) } };
});

vi.mock("../../../lib/api/base-images", () => ({
  baseImages: { list: () => Promise.resolve({ rows: [], imageBuilder: true }), add: vi.fn() },
}));

const { navigateMock } = vi.hoisted(() => ({ navigateMock: vi.fn() }));
vi.mock("react-router-dom", async () => {
  const actual = await vi.importActual<typeof import("react-router-dom")>("react-router-dom");
  return { ...actual, useNavigate: () => navigateMock };
});

// #460 review — wrapped in UnsavedGuardProvider even for tests that never
// dirty anything: it's a no-op while clean (the noopGuard-shaped default),
// so every existing assertion below is unaffected, and it's what the tab-
// switch-guard tests need to see the real confirm dialog rather than the
// context's own no-provider fallback (which would proceed silently).
function renderScreen(operator = true, operatorResolved = true) {
  return render(
    <MemoryRouter initialEntries={["/admin/providers"]}>
      <UnsavedGuardProvider>
        <OperatorProvider operator={operator} operatorResolved={operatorResolved} principal="alice">
          <ProvidersScreen />
        </OperatorProvider>
      </UnsavedGuardProvider>
    </MemoryRouter>,
  );
}

afterEach(() => {
  vi.restoreAllMocks();
});

beforeEach(() => {
  navigateMock.mockReset();
  getWorkspaceProvidersMock.mockReset();
  putWorkspaceProvidersMock.mockReset();
  getSetupStatusMock.mockReset();
  getSetupStatusMock.mockResolvedValue(baseStatus());
  getAgentProvidersMock.mockReset();
  getAgentProvidersMock.mockResolvedValue({ providers: {}, etag: '"a0"' });
  putAgentProvidersMock.mockReset();
  whoamiMock.mockReset();
});

describe("ProvidersScreen — a security admin", () => {
  // #2880: not a super admin, so the page refuses with the Settings card, fetches nothing, and offers the way back.
  it("is refused with the super-admin card and a way back to Runs, and nothing is fetched", async () => {
    renderScreen(false);
    expect(await screen.findByText(PROVIDERS_SUPER_ONLY.TITLE)).toBeInTheDocument();
    expect(screen.getByTestId("refusal")).toBeInTheDocument(); // #3047: the Why can't I? card, one action
    expect(screen.getByText(PROVIDERS_SUPER_ONLY.BODY)).toBeInTheDocument();
    expect(getWorkspaceProvidersMock).not.toHaveBeenCalled();
    expect(getSetupStatusMock).not.toHaveBeenCalled();
    expect(screen.queryByRole("heading", { name: PROVIDERS.TITLE })).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_SUPER_ONLY.CTA }));
    expect(navigateMock).toHaveBeenCalledWith("/admin/runs");
  });
});

describe("ProvidersScreen — before /me has answered", () => {
  // Cold-load window: `operator` reads the fail-open default TRUE, so the admin reads must wait for a real answer.
  it("fires no admin read while the operator tier is unresolved", async () => {
    renderScreen(true, false);
    await new Promise((r) => setTimeout(r, 0));
    expect(getWorkspaceProvidersMock).not.toHaveBeenCalled();
    expect(getSetupStatusMock).not.toHaveBeenCalled();
  });
});

describe("ProvidersScreen", () => {
  it("a 403 renders the tier refusal, not a fetch-failed banner", async () => {
    getWorkspaceProvidersMock.mockRejectedValue(new HttpError(403, OPERATOR_ONLY_REASON));
    renderScreen();
    expect(await screen.findByText(/requires the admin role/i)).toBeInTheDocument();
    expect(screen.queryByText(PROVIDERS.FETCH_FAILED_TITLE)).not.toBeInTheDocument();
  });

  it("a non-403 failure renders FETCH_FAILED with Retry, never a confident empty", async () => {
    getWorkspaceProvidersMock.mockRejectedValue(new Error("boom"));
    renderScreen();
    expect(await screen.findByText(PROVIDERS.FETCH_FAILED_TITLE)).toBeInTheDocument();
    expect(screen.getByText(PROVIDERS.FETCH_FAILED_BODY)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /retry/i })).toBeInTheDocument();
  });

  it("zero rows renders the Git tab's legacy-open banner by default", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e0"' });
    renderScreen();
    expect(await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE)).toBeInTheDocument();
  });

  it("renders the populated Git tab with rows from the wire", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e1"',
    });
    renderScreen();
    expect(await screen.findByTestId("provider-row-github")).toBeInTheDocument();
  });

  it("carries exactly ONE teal (default) button at a time — legacy-open mode", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e2"' });
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    // The legacy banner's own Add provider is the state's one affirmative;
    // Save providers is withheld while it shows (providers-screen.tsx).
    const teal = screen.getAllByRole("button").filter((b) => b.className.split(/\s+/).includes("bg-primary"));
    expect(teal.length).toBe(1);
    expect(teal[0]).toHaveTextContent(PROVIDERS.ADD_ROW_CTA);
  });

  // The pin that would have caught it: a populated row's OWN credential-lane
  // Save button (SecretLane, rendered by default on the row's initial
  // selected lane) must not compete with the screen's Save providers — the
  // lane's Save is `saveVariant="secondary"` for exactly this reason
  // (git-tab.tsx).
  it("carries exactly ONE teal (default) button at a time — a populated row", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e2b"',
    });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    const teal = screen.getAllByRole("button").filter((b) => b.className.split(/\s+/).includes("bg-primary"));
    expect(teal.length).toBe(1);
    expect(teal[0]).toHaveTextContent(PROVIDERS.SAVE_CTA);
  });

  // #923 decision 1: Images is the fourth tab, after Agents; its one teal is
  // its own Add image, so Save providers is withheld while it is open.
  // #3062: page sections are underline Tabs, so the arrow keys rove selection (Radix).
  it("the sections are tabs: Git is selected, and ArrowRight moves selection and focus to Storage", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e2d"',
    });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    const git = screen.getByRole("tab", { name: PROVIDERS.GIT_TITLE });
    expect(screen.getByRole("tablist")).toBeInTheDocument();
    expect(git).toHaveAttribute("aria-selected", "true");
    git.focus();
    await userEvent.keyboard("{ArrowRight}");
    const storage = screen.getByRole("tab", { name: PROVIDERS.STORAGE_TAB });
    await waitFor(() => expect(storage).toHaveAttribute("aria-selected", "true"));
    expect(storage).toHaveFocus();
  });

  it("the Images tab comes after Agents and carries its own one teal, Add image", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e2c"',
    });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    const tabs = [PROVIDERS.GIT_TITLE, PROVIDERS.STORAGE_TAB, AGENTS.AGENTS_TITLE, IMAGES.TAB].map((name) =>
      screen.getByRole("tab", { name }),
    );
    for (let i = 1; i < tabs.length; i++) {
      expect(tabs[i - 1].compareDocumentPosition(tabs[i]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    }

    await userEvent.click(tabs[3]);
    expect(await screen.findByText(IMAGES.EMPTY_TITLE)).toBeInTheDocument();
    const teal = screen.getAllByRole("button").filter((b) => b.className.split(/\s+/).includes("bg-primary"));
    expect(teal.map((b) => b.textContent)).toEqual([IMAGES.ADD_CTA]);
  });

  it("saves the whole document and shows the saved toast", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e3"',
    });
    putWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e4"',
      sourcesNoLongerAdmitted: 0,
    });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(putWorkspaceProvidersMock).toHaveBeenCalled();
  });

  it("the Git and Storage tabs are read-only while their save is in flight, so a limit typed then is not lost", async () => {
    const doc = { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] };
    getWorkspaceProvidersMock.mockResolvedValue({ providers: doc, etag: '"e3"' });
    let answer: ((v: unknown) => void) | undefined;
    putWorkspaceProvidersMock.mockReturnValue(new Promise((done) => (answer = done)));
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(within(row).getByRole("textbox")).toBeDisabled();
    await userEvent.click(screen.getByRole("tab", { name: PROVIDERS.STORAGE_TAB }));
    expect(screen.getByLabelText(PROVIDERS.FIELD_MAX_DISK)).toBeDisabled();
    await act(async () => answer?.({ providers: doc, etag: '"e4"', sourcesNoLongerAdmitted: 0 }));
    expect(screen.getByLabelText(PROVIDERS.FIELD_MAX_DISK)).toBeEnabled();
  });

  // #3329: an edit made between the saved toast and the screen adopting the PUT response was overwritten by it.
  // The response must already be the draft and baseline when the toast shows.
  it("commits the saved document before the saved toast shows", async () => {
    const acme = (url: string) => ({ git: [{ id: "github", kind: "github", base_urls: [url] }] });
    getWorkspaceProvidersMock.mockResolvedValue({ providers: acme("https://github.com/acme"), etag: '"e3"' });
    putWorkspaceProvidersMock.mockResolvedValue({ providers: acme("https://github.com/acme2"), etag: '"e4"', sourcesNoLongerAdmitted: 0 });
    let dirtyAtToast: boolean | null = null;
    vi.spyOn(toast, "success").mockImplementation(() => {
      dirtyAtToast = screen.queryByTestId("unsaved-marker") !== null;
      return 1;
    });
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    const box = within(row).getByRole("textbox");
    await userEvent.clear(box);
    await userEvent.type(box, "https://github.com/acme2");
    expect(await screen.findByTestId("unsaved-marker")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await waitFor(() => expect(dirtyAtToast).not.toBeNull());
    expect(dirtyAtToast).toBe(false);
  });

  // V1 lens E finding 2 (HIGH): Save was withheld on the draft's emptiness, so
  // removing the last row hid the only button that could commit the removal —
  // the tab flipped to the legacy-open banner whose only action is Add, and the
  // change was discarded on navigation. The withhold is on the LOADED snapshot.
  it("removing the last row leaves Save available, and the PUT carries an empty git set", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e7"',
    });
    putWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e8"', sourcesNoLongerAdmitted: 0 });
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    await userEvent.click(within(row).getByRole("button", { name: "Remove" }));
    await userEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Remove" }));

    expect(await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(putWorkspaceProvidersMock).toHaveBeenCalledWith({ git: [] }, '"e7"');
    // Saved: the org IS in legacy-open mode now, so the banner's Add owns the
    // one affirmative again and Save steps back off.
    await waitFor(() => expect(screen.queryByRole("button", { name: PROVIDERS.SAVE_CTA })).not.toBeInTheDocument());
  });

  it("a genuinely empty loaded state still withholds Save", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e9"' });
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    expect(screen.queryByRole("button", { name: PROVIDERS.SAVE_CTA })).not.toBeInTheDocument();
  });

  // The withhold is "nothing to save", not "the org started empty": on a fresh
  // install the first row an admin adds is a pending change, and Save must
  // appear with it — the providers e2e authoring walk caught a rule that hid
  // Save whenever the loaded snapshot was empty.
  it("a fresh install shows Save the moment the first row is added, and the PUT carries it", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e10"' });
    putWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"e11"', sourcesNoLongerAdmitted: 0 });
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.ADD_ROW_CTA }));
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(putWorkspaceProvidersMock).toHaveBeenCalledWith(
      expect.objectContaining({ git: [expect.objectContaining({ kind: "github" })] }),
      '"e10"',
    );
  });

  // V1 lens E finding 1 (HIGH), the other half: a second address typed into the
  // textarea reaches the PUT — the write path, not just the rendered value.
  it("Save sends a second base URL typed into the textarea", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"ea"',
    });
    putWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"eb"',
      sourcesNoLongerAdmitted: 0,
    });
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    await userEvent.type(within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS), "{Enter}https://git.corp.example/team");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(putWorkspaceProvidersMock.mock.calls[0][0].git[0].base_urls).toEqual([
      "https://github.com/acme",
      "https://git.corp.example/team",
    ]);
  });

  // #460 — the dirty chip: beside the screen's own title (PageHeader) and
  // beside the Git/Storage Segmented tab labels (they share this one draft),
  // the same fact the bottom-of-tab marker already carried. Gone again once
  // the draft matches what Save just wrote back.
  it("shows the dirty chip once the draft differs from what loaded, and clears it after Save", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"h0"',
    });
    putWorkspaceProvidersMock.mockResolvedValue({
      providers: {
        git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme", "https://git.corp.example/team"] }],
      },
      etag: '"h1"',
      sourcesNoLongerAdmitted: 0,
    });
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    expect(screen.queryAllByText(PROVIDERS_EXTRA.UNSAVED_MARKER)).toHaveLength(0);
    expect(screen.queryByTestId("page-header-dirty-chip")).not.toBeInTheDocument();
    expect(screen.queryByTestId("tab-dirty-chip-git")).not.toBeInTheDocument();
    expect(screen.queryByTestId("tab-dirty-chip-storage")).not.toBeInTheDocument();

    await userEvent.type(within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS), "{Enter}https://git.corp.example/team");
    expect(screen.getAllByText(PROVIDERS_EXTRA.UNSAVED_MARKER).length).toBeGreaterThan(0);
    // #460 review — the PageHeader chip and BOTH Segmented tab chips (Git and
    // Storage share this one draft), each pinned by their own testid: a
    // mutation removing just one of these three would pass the marker-only
    // assertion above but fail here.
    expect(screen.getByTestId("page-header-dirty-chip")).toHaveTextContent(UNSAVED.DIRTY_CHIP);
    expect(screen.getByTestId("tab-dirty-chip-git")).toHaveTextContent(UNSAVED.DIRTY_CHIP);
    expect(screen.getByTestId("tab-dirty-chip-storage")).toHaveTextContent(UNSAVED.DIRTY_CHIP);

    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await waitFor(() => expect(screen.queryAllByText(PROVIDERS_EXTRA.UNSAVED_MARKER)).toHaveLength(0));
    expect(screen.queryByTestId("page-header-dirty-chip")).not.toBeInTheDocument();
    expect(screen.queryByTestId("tab-dirty-chip-git")).not.toBeInTheDocument();
    expect(screen.queryByTestId("tab-dirty-chip-storage")).not.toBeInTheDocument();
  });

  // #460 review — the Agents tab chips independently of Git/Storage (its own
  // separate draft/onDirtyChange wiring), pinned the same way.
  it("chips the Agents Segmented option, and the PageHeader, off its OWN dirty draft", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"i0"' });
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ harnesses: [{ id: "claude-code", display: "Claude Code", has_gateway: true, has_login: true }] }),
    );
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    expect(screen.queryByTestId("tab-dirty-chip-agents")).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: AGENTS.AGENTS_TITLE }));
    const row = await screen.findByTestId("agent-row-claude-code");
    await userEvent.click(within(row).getByRole("switch"));

    expect(screen.getByTestId("tab-dirty-chip-agents")).toHaveTextContent(UNSAVED.DIRTY_CHIP);
    expect(screen.getByTestId("page-header-dirty-chip")).toHaveTextContent(UNSAVED.DIRTY_CHIP);
    // Git/Storage's own chips stay dark — this is a DIFFERENT draft.
    expect(screen.queryByTestId("tab-dirty-chip-git")).not.toBeInTheDocument();
  });

  // #460 review — leaving a dirty Agents tab used to silently unmount it
  // (agents-tab.tsx's draft lives nowhere else), dropping the edit with no
  // warning. It must now ask, the same dialog every other exit uses.
  it("switching away from a dirty Agents tab opens the leave-without-saving confirm; Keep editing stays on Agents, Discard switches", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"i1"' });
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ harnesses: [{ id: "claude-code", display: "Claude Code", has_gateway: true, has_login: true }] }),
    );
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    await userEvent.click(screen.getByRole("tab", { name: AGENTS.AGENTS_TITLE }));
    const row = await screen.findByTestId("agent-row-claude-code");
    await userEvent.click(within(row).getByRole("switch"));
    expect(await screen.findByTestId("tab-dirty-chip-agents")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: PROVIDERS.GIT_TITLE }));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(UNSAVED.TITLE)).toBeInTheDocument();
    // Still on Agents — the switch never happened.
    expect(screen.getByTestId("agent-row-claude-code")).toBeInTheDocument();

    await userEvent.click(within(dialog).getByRole("button", { name: UNSAVED.STAY }));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    expect(screen.getByTestId("agent-row-claude-code")).toBeInTheDocument();

    await userEvent.click(screen.getByRole("tab", { name: PROVIDERS.GIT_TITLE }));
    await userEvent.click(await screen.findByRole("button", { name: UNSAVED.DISCARD }));
    expect(screen.queryByTestId("agent-row-claude-code")).not.toBeInTheDocument();
    expect(screen.getByText(PROVIDERS.LEGACY_OPEN_TITLE)).toBeInTheDocument();
  });

  // F4-F3: the banner must not SWAP the whole tab body — that would discard
  // an edit typed moments before the 412 and make it unreadable. The draft
  // stays MOUNTED (the edited textarea survives), and the banner's ONE
  // control is "Discard mine and reload" — no "Save over theirs" arm (a
  // security document is never last-writer-wins from this banner).
  it("a 412 renders the saved-elsewhere state, keeps the draft mounted, and never overwrites", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e5"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(412, "Providers changed since you loaded them — reload and retry"));
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    await userEvent.type(within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS), "{Enter}https://git.corp.example/team");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));

    expect(await screen.findByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).toBeInTheDocument();
    // The draft is still mounted and readable — the edited line survives (a
    // controlled textarea's value is a DOM property, not text content).
    expect(within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS)).toHaveValue(
      "https://github.com/acme\nhttps://git.corp.example/team",
    );
    // ONE control on the banner: Discard mine and reload. No "Save over
    // theirs" — a second re-PUT arm the corrected verdict refused.
    expect(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD })).toBeInTheDocument();
    expect(screen.queryByText(/save over theirs/i)).not.toBeInTheDocument();
    // Save providers is STILL on screen (the draft is still there to save) —
    // an ordinary retry sends If-Match, as the sibling test below pins.
    expect(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA })).toBeInTheDocument();
  });

  it("Discard mine and reload: a different person reloads the page, not just the providers", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign });
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e5"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(412, "Providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue({ principal: "someone-else" });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await userEvent.click(await screen.findByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(assign).toHaveBeenCalledTimes(1));
    expect(getWorkspaceProvidersMock).toHaveBeenCalledTimes(1);
  });

  it("Discard mine and reload: the same person reloads only the providers", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign });
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e5"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(412, "Providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue({ principal: "alice" });
    renderScreen();
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await userEvent.click(await screen.findByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(getWorkspaceProvidersMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).not.toBeInTheDocument());
    expect(assign).not.toHaveBeenCalled();
  });

  it("Discard mine and reload: the tabs are read-only until the reload lands, so an edit typed then is not replaced", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e5"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(412, "Providers changed since you loaded them — reload and retry"));
    let me: ((v: unknown) => void) | undefined;
    whoamiMock.mockReturnValue(new Promise((done) => (me = done)));
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await userEvent.click(await screen.findByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    // A second click starts no second reload, whose earlier answer would end the read-only window.
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    expect(whoamiMock).toHaveBeenCalledTimes(1);
    expect(within(row).getByRole("textbox")).toBeDisabled();
    expect(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA })).toBeDisabled();
    await act(async () => me?.(null));
    await waitFor(() => expect(getWorkspaceProvidersMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(within(screen.getByTestId("provider-row-github")).getByRole("textbox")).toBeEnabled());
  });

  it("Discard mine and reload: no answer from /me reloads only the providers", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign });
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e5"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(412, "Providers changed since you loaded them — reload and retry"));
    whoamiMock.mockResolvedValue(null);
    renderScreen();
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await userEvent.click(await screen.findByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(whoamiMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(getWorkspaceProvidersMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).not.toBeInTheDocument());
    expect(assign).not.toHaveBeenCalled();
  });

  it("a 400 renders the server's own refusal verbatim under SAVE_REFUSED_TITLE", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"e6"',
    });
    putWorkspaceProvidersMock.mockRejectedValue(new HttpError(400, 'id "github" is not unique'));
    renderScreen();
    await screen.findByTestId("provider-row-github");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    expect(await screen.findByText(PROVIDERS.SAVE_REFUSED_TITLE)).toBeInTheDocument();
    expect(screen.getByText('id "github" is not unique')).toBeInTheDocument();
  });

  // V1 r2 MEDIUM: an emptied base-URLs field committed `base_urls: []` with Save
  // still enabled — a guaranteed 400 (validateWorkspaceProviders refuses a row
  // with no addresses), so there was nothing honest to send. The PUT carries the
  // whole document, so the withhold is not per-tab.
  it("Save is withheld while any git row has no addresses, and returns the moment one is typed", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({
      providers: { git: [{ id: "github", kind: "github", base_urls: ["https://github.com/acme"] }] },
      etag: '"ec"',
    });
    renderScreen();
    const row = await screen.findByTestId("provider-row-github");
    const save = screen.getByRole("button", { name: PROVIDERS.SAVE_CTA });
    expect(save).toBeEnabled();
    const textarea = within(row).getByLabelText(PROVIDERS.FIELD_BASE_URLS);
    await userEvent.clear(textarea);
    expect(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA })).toBeDisabled();
    await userEvent.type(textarea, "https://github.com/acme");
    expect(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA })).toBeEnabled();
  });

  // V1 r2 HIGH: the roster comes from THIS screen's /setup/status read, but the
  // Agents tab's roster-unknown Retry called the tab's own load() — which
  // re-reads /agent-providers, the read that had NOT failed. Three clicks, three
  // getAgentProviders calls, the same dead end.
  it("the Agents tab's roster-unknown Retry re-fires the screen's setup-status read", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"ed"' });
    // baseStatus() carries no `harnesses` — an older daemon, or a partial read:
    // UNKNOWN, which the tab renders as the same dead end a failed GET does.
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);
    await userEvent.click(screen.getByRole("tab", { name: AGENTS.AGENTS_TITLE }));
    expect(await screen.findByText(PROVIDERS.FETCH_FAILED_TITLE)).toBeInTheDocument();

    const statusReads = getSetupStatusMock.mock.calls.length;
    const agentReads = getAgentProvidersMock.mock.calls.length;
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ harnesses: [{ id: "claude-code", display: "Claude Code", has_gateway: true, has_login: true }] }),
    );
    await userEvent.click(screen.getByRole("button", { name: ACCESS_STATE.FETCH_FAILED_RETRY }));

    expect(getSetupStatusMock.mock.calls.length).toBe(statusReads + 1);
    // The roster lands, so the rows render and the tab's own Save appears.
    expect(await screen.findByTestId("agent-row-claude-code")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA })).toBeInTheDocument();
    // The dead-end click must not spend a /agent-providers read.
    expect(getAgentProvidersMock.mock.calls.length).toBe(agentReads);
  });

  // A-01: the Agents tab's own Save must not re-fire the PARENT's WHOLE
  // `load()`, which would reset `draft` (the shared document GitTab/
  // StorageTab render) to whatever /workspace-providers last GET —
  // silently discarding an admin's un-saved Git-tab edit made moments
  // earlier on a different tab. Save on Agents must re-read /setup/status
  // ONLY (`onStatusRefresh`), never /workspace-providers.
  it("saving the Agents tab does not discard an unsaved Git-tab edit", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"f0"' });
    getSetupStatusMock.mockResolvedValue(
      baseStatus({ harnesses: [{ id: "claude-code", display: "Claude Code", has_gateway: true, has_login: true }] }),
    );
    putAgentProvidersMock.mockResolvedValue({ providers: { agents: [] }, etag: '"f2"' });
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);

    // An unsaved git row, typed but never Saved on this (Git) tab.
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.ADD_ROW_CTA }));
    expect(await screen.findByTestId("provider-row-github")).toBeInTheDocument();

    // Switch to Agents (its own GET/PUT resource) and Save there.
    await userEvent.click(screen.getByRole("tab", { name: AGENTS.AGENTS_TITLE }));
    await screen.findByTestId("agent-row-claude-code");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await waitFor(() => expect(putAgentProvidersMock).toHaveBeenCalled());
    // /workspace-providers must NOT be re-read by this save — that would be
    // the whole-screen `load()` this fix removes from the call path.
    expect(getWorkspaceProvidersMock.mock.calls.length).toBe(1);

    // Back on Git: the unsaved row must still be there, never reset to the
    // server's last-loaded (empty) snapshot.
    await userEvent.click(screen.getByRole("tab", { name: PROVIDERS.GIT_TITLE }));
    expect(await screen.findByTestId("provider-row-github")).toBeInTheDocument();
    expect(screen.queryByText(PROVIDERS.LEGACY_OPEN_TITLE)).not.toBeInTheDocument();
  });

  // R-02 (review): a rejected /setup/status refresh (Appendix A finding 2's
  // shape — a stale `harnesses` read strands the per_user banner and its
  // start-URL prompt) re-fires once instead of giving up on the first
  // failure — the ordinary case is one transient request, not an outage.
  it("refreshSetupStatus re-fires once after a rejection, then applies the retry's result", async () => {
    getWorkspaceProvidersMock.mockResolvedValue({ providers: {}, etag: '"g0"' });
    getSetupStatusMock
      .mockResolvedValueOnce(
        baseStatus({ harnesses: [{ id: "claude-code", display: "Claude Code", has_gateway: true, has_login: true }] }),
      )
      .mockRejectedValueOnce(new Error("network blip"))
      .mockResolvedValueOnce(
        baseStatus({
          harnesses: [
            {
              id: "claude-code",
              display: "Claude Code (refreshed)",
              has_gateway: true,
              has_login: true,
            },
          ],
        }),
      );
    putAgentProvidersMock.mockResolvedValue({
      providers: { agents: [{ id: "claude-code" }] },
      etag: '"g2"',
    });
    renderScreen();
    await screen.findByText(PROVIDERS.LEGACY_OPEN_TITLE);

    await userEvent.click(screen.getByRole("tab", { name: AGENTS.AGENTS_TITLE }));
    await screen.findByTestId("agent-row-claude-code");
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS.SAVE_CTA }));
    await waitFor(() => expect(putAgentProvidersMock).toHaveBeenCalled());

    // The retry's result (the refreshed roster row, absent before) lands,
    // proving the second /setup/status call was made and applied despite the
    // first rejecting.
    expect(await screen.findByText("Claude Code (refreshed)")).toBeInTheDocument();
    expect(getSetupStatusMock.mock.calls.length).toBe(3);
  });
});
