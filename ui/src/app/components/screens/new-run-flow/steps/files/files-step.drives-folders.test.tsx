/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { NR_FILES } from "../../../../wardyn/copy/new-run/files";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import { filesPreflight, MAIN_DRIVE_FACTS, SCENARIO_FILES_WORKSPACES } from "../../../../../lib/new-run-fixtures/scenarios/files";
import type { RepoBranches } from "../../../../../lib/api/repo-branches";
import type { MeDrive, MeDriveCatalogue } from "../../../../../lib/api/me-drives";
import type { Workspace } from "../../../../../lib/types/workspaces";
import type { RunIntent } from "../../draft/run-intent";
import { NewRunDraftProvider, useNewRunDispatch, useNewRunDraft } from "../../new-run-route";
import { FilesStep } from "./files-step";

const wfetchMock = vi.fn();
const go = vi.fn();
vi.mock("../../../../../lib/api/core", async (orig) => ({ ...(await orig<typeof import("../../../../../lib/api/core")>()), wfetch: (...a: unknown[]) => wfetchMock(...a) }));
// The shared checks hook is faked: it owns debounce and identity fencing, which are its own tests'.
const checks = vi.hoisted(() => ({ bodies: [] as (Record<string, unknown> | null)[], result: null as unknown, principal: "alice" }));
vi.mock("../../draft/use-intent-checks", () => ({
  useDraftIdentity: () => ({ principal: checks.principal, resolved: true, revision: 0, authGeneration: 0 }),
  useIntentChecks: (params: { body: Record<string, unknown> | null }) => {
    checks.bodies.push(params.body);
    return { preflightResult: params.body === null ? null : checks.result };
  },
}));

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
const LISTED: RepoBranches = { listing: "listed", branches: ["main", "dev"], default: "main", truncated: false };
const YOUR_DRIVE: MeDrive = {
  id: "11111111-1111-4111-8111-111111111111", name: "Your drive", section: "user", source: "personal", backend: "docker_volume",
  target: "/home/agent/drive", writable: true, enforcement: "filesystem", legacy: true, owned: false, team: false,
};
const TEAM_SHARE: MeDrive = {
  id: "22222222-2222-4222-8222-222222222222", name: "Data team share", section: "shared", source: "team", backend: "host_path",
  target: "/home/agent/shared/data-team-share", writable: false, enforcement: "none", legacy: false, owned: false, team: false,
};
const FINANCE: MeDrive = { ...TEAM_SHARE, id: "33333333-3333-4333-8333-333333333333", name: "Finance archive", target: "/home/agent/shared/finance-archive", unavailable_reason: "not_in_pool" };
const CATALOGUE: MeDriveCatalogue = { drives: [YOUR_DRIVE, TEAM_SHARE, FINANCE], pool_checked: true };
/** No drive of the person's own: an Environment opens with nothing chosen. */
// A workspace with a repository and one host folder: adding its folder clones none of its repositories.
const FOLDER_WS: Workspace = {
  ...SCENARIO_FILES_WORKSPACES.member[0], id: "ws-data", name: "data", source: "github.com/acme/data",
  sources: [{ type: "repo", source: "github.com/acme/data", ref: "main", clone_target: "/home/agent/work/data" }, { type: "local_dir", path: "/srv/datasets", writable: true }],
};
const INTERACTIVE: RunIntent = { shape: "environment", experience: "interactive" };
const BACKGROUND: RunIntent = { shape: "application", experience: "background", workload: { kind: "command", command: "make" } };

let branches: RepoBranches | Response;
let workspaceList: Workspace[];
let catalogue: MeDriveCatalogue;
let k8s: boolean;
let drivesDown = false;
// "Your computer": WARDYN_COMPUTER_FOLDERS, the person's runners, and the folders their runner lists by path.
let computerFolders: boolean;
let myRunners: object[];
const HOME = "/Users/alice";
const dir = (name: string, path: string, files: number, bytes: number) => [{ name, path, files, bytes }];
const TREE: Record<string, object[]> = { "": dir("alice", HOME, 9000, 9e9), [HOME]: dir("code", `${HOME}/code`, 2000, 5e7),
  [`${HOME}/code`]: dir("payments-service", `${HOME}/code/payments-service`, 1284, 46 * 1024 * 1024) };
const LAPTOP = { id: "rn-laptop", name: "laptop-7f2", state: "claimed", online: true, folders: true, last_seen_at: new Date().toISOString() };
beforeEach(() => {
  workspaceList = [...SCENARIO_FILES_WORKSPACES.member, FOLDER_WS];
  catalogue = CATALOGUE;
  drivesDown = false;
  k8s = false;
  computerFolders = false;
  myRunners = [];
  checks.result = filesPreflight(MAIN_DRIVE_FACTS.filesystem);
  branches = LISTED;
  checks.bodies.length = 0;
  checks.principal = "alice";
  go.mockReset();
  wfetchMock.mockImplementation(async (path: string) => {
    if (path.includes("/branches")) return branches instanceof Response ? branches : json(branches);
    if (path.startsWith("/workspaces")) return json(workspaceList);
    if (path.startsWith("/me/drives")) return drivesDown ? json({ error: "drives unavailable" }, 503) : json(catalogue);
    if (path.startsWith("/setup/status")) return json({ runner: { driver: "", confinement_classes: [], kubernetes: k8s, computer_folders: computerFolders } });
    if (path.startsWith("/me/runners/rn-laptop/folders")) {
      const q = new URLSearchParams(path.split("?")[1] ?? "");
      const at = q.get("path") ?? "";
      const survey = q.get("survey") === "1" ? { files: 1284, bytes: 46 * 1024 * 1024, left_out: [".git"], ignored: 3 } : undefined;
      return json({ path: at, runner: "laptop-7f2", folders: TREE[at] ?? [], survey });
    }
    if (path.startsWith("/me/runners")) return json(myRunners);
    throw new Error(`unexpected ${path}`);
  });
});
afterEach(() => {
  cleanup();
  wfetchMock.mockReset();
});

function Seed({ intent }: { intent: RunIntent }) {
  const dispatch = useNewRunDispatch();
  React.useEffect(() => dispatch({ type: "seed", origin: { kind: "scratch" }, intent }), [dispatch, intent]);
  return null;
}
const Drawn = () => <p data-testid="intent">{JSON.stringify(useNewRunDraft().intent)}</p>;
const drawn = (): RunIntent => JSON.parse(screen.getByTestId("intent").textContent!);
// The refs the person typed rather than picked (#2107): UI-only facts that never reach the intent.
const TypedRefs = () => <p data-testid="typed-refs">{JSON.stringify(useNewRunDraft().guided.refText)}</p>;
// An edit to the draft from outside the step (another screen, a document), as the reducer takes it.
const external = { edit: (_apply: (i: RunIntent) => RunIntent) => {} };
function External() {
  const dispatch = useNewRunDispatch();
  React.useEffect(() => { external.edit = (apply) => dispatch({ type: "edit", apply }); }, [dispatch]);
  return null;
}

function show(intent: RunIntent = INTERACTIVE, createUserDrive?: React.ComponentProps<typeof FilesStep>["createUserDrive"]) {
  render(
    <MemoryRouter>
      <NewRunDraftProvider owner="alice">
        <Seed intent={intent} />
        <FilesStep location={{ screen: "step", step: "files" }} go={go} startFromScratch={() => {}} createUserDrive={createUserDrive} />
        <Drawn />
        <TypedRefs />
        <External />
      </NewRunDraftProvider>
    </MemoryRouter>,
  );
}
const dialog = () => screen.getByRole("dialog");
const openAdd = async () => userEvent.click(await screen.findByRole("button", { name: NR_FILES.ADD_ARIA }));
const pickType = (title: string) => userEvent.click(within(dialog()).getByRole("button", { name: new RegExp(`^${title}`) }));
const pickSource = async (name: string) => userEvent.click(await within(dialog()).findByRole("radio", { name: new RegExp(`^${name}`) }));
const dialogButton = (name: string | RegExp) => within(dialog()).getByRole("button", { name });
/** Adds one item through Type, Choose and Mount path with the defaults. */
async function add(type: string, name: string) {
  await openAdd();
  await pickType(type);
  await pickSource(name);
  await userEvent.click(dialogButton(/^Continue/));
  await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
}
const card = (name: string) => screen.getAllByTestId("nr-attach-card").find((c) => within(c).queryByText(name, { selector: "strong" }))!;

describe("drives (GET /me/drives)", () => {
  it("adds the person's drive by its catalogue id, at the path Wardyn assigns, narrowed to read-only when asked", async () => {
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.KIND_USER_DRIVE);
    await pickSource("Your drive");
    await userEvent.click(dialogButton(/^Continue/));
    expect(within(dialog()).queryByRole("textbox")).toBeNull();
    expect(within(dialog()).getByTitle("/home/agent/drive")).toBeInTheDocument();
    await userEvent.selectOptions(within(dialog()).getByLabelText(NR_FILES.ACCESS_LABEL), NR_FILES.ACCESS_READ);
    await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
    expect(drawn().drives).toEqual([{ drive_id: YOUR_DRIVE.id, read_only: true }]);
    expect(drawn().drive).toBeUndefined();
    expect(drawn().start_folder).toEqual({ kind: "attachment", drive_id: YOUR_DRIVE.id });
    const c = card("Your drive");
    expect(within(c).getByText(NR_FILES.ACCESS_READ)).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.STORED_ON)).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.SOURCE_PERSONAL)).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.FAMILY_DOCKER_VOLUME)).toBeInTheDocument();
  });

  it("offers shared drives with their source and storage, a locked one as read-only by the admin, and one off this pool disabled", async () => {
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.KIND_SHARED_DRIVE);
    expect(await within(dialog()).findByRole("radio", { name: /^Finance archive/ })).toBeDisabled();
    // #3045: "+ Create shared drive" was a disabled button with a chip; it is not drawn.
    expect(within(dialog()).queryByRole("button", { name: /create shared drive/i })).toBeNull();
    await pickSource("Data team share");
    await userEvent.click(dialogButton(/^Continue/));
    expect(within(dialog()).queryByLabelText(NR_FILES.ACCESS_LABEL, { selector: "select" })).toBeNull();
    expect(within(dialog()).getByRole("button", { name: NR_FILES.LOCKED_ARIA })).toBeInTheDocument();
    await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
    expect(drawn().drives).toEqual([{ drive_id: TEAM_SHARE.id }]);
    expect(within(card("Data team share")).getByText(NR_FILES.KIND_SHARED_DRIVE)).toBeInTheDocument();
  });

  it("a draft carrying the older drive flag is moved to drives[] on the next drive edit, never sent beside it", async () => {
    show({ ...BACKGROUND, drive: { enabled: true }, start_folder: { kind: "attachment", attachment: "drive" } });
    expect(await screen.findByText("Your drive", { selector: "strong" })).toBeInTheDocument();
    await add(NR_FILES.KIND_SHARED_DRIVE, "Data team share");
    const after = drawn();
    expect(after.drive).toBeUndefined();
    expect(after.drives).toEqual([{ drive_id: YOUR_DRIVE.id }, { drive_id: TEAM_SHARE.id }]);
    expect(after.start_folder).toEqual({ kind: "attachment", drive_id: YOUR_DRIVE.id });
  });

  it("renders the person-created drive seam under the user drives, and only there", async () => {
    show(BACKGROUND, () => <p data-testid="create-seam">seam</p>);
    await openAdd();
    await pickType(NR_FILES.KIND_USER_DRIVE);
    expect(await within(dialog()).findByTestId("create-seam")).toBeInTheDocument();
    await userEvent.click(dialogButton(NR_SHARED.BACK));
    await pickType(NR_FILES.KIND_SHARED_DRIVE);
    expect(within(dialog()).queryByTestId("create-seam")).toBeNull();
  });

  it("says why no drive can be attached when the catalogue refuses", async () => {
    catalogue = { drives: [], denied_by_unit: "Contractors", pool_checked: false };
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.KIND_USER_DRIVE);
    expect(await within(dialog()).findByTestId("nr-drive-reason")).toHaveTextContent("Contractors");
  });

  it("an Environment opens with the person's own drive attached and starting there, once (A18)", async () => {
    show({ shape: "environment", experience: "interactive" });
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: YOUR_DRIVE.id }]));
    expect(drawn().start_folder).toEqual({ kind: "attachment", drive_id: YOUR_DRIVE.id });
    await userEvent.click(await screen.findByRole("button", { name: NR_FILES.REMOVE_NAMED("Your drive") }));
    expect(drawn().drives).toBeUndefined();
  });

  it("does not attach the person's own drive again when the step is opened again after they removed it (FR-0109)", async () => {
    function Remountable() {
      const [n, setN] = React.useState(0);
      return (
        <>
          <button type="button" onClick={() => setN(n + 1)}>remount</button>
          <FilesStep key={n} location={{ screen: "step", step: "files" }} go={go} startFromScratch={() => {}} />
        </>
      );
    }
    render(
      <MemoryRouter>
        <NewRunDraftProvider owner="alice">
          <Seed intent={{ shape: "environment", experience: "interactive" }} />
          <Remountable />
          <Drawn />
        </NewRunDraftProvider>
      </MemoryRouter>,
    );
    await waitFor(() => expect(drawn().drives).toEqual([{ drive_id: YOUR_DRIVE.id }]));
    await userEvent.click(await screen.findByRole("button", { name: NR_FILES.REMOVE_NAMED("Your drive") }));
    expect(drawn().drives).toBeUndefined();
    await userEvent.click(screen.getByRole("button", { name: "remount" }));
    await screen.findByRole("button", { name: NR_FILES.ADD_ARIA });
    await act(async () => {});
    expect(drawn().drives).toBeUndefined();
  });
});

describe("folders", () => {
  it("adds a workspace's folder with none of its repositories, at /home/agent/folders/<name>", async () => {
    show(BACKGROUND);
    await add(NR_FILES.FOLDER_TITLE, "datasets");
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [], target: "/home/agent/folders/datasets" }]);
    expect(drawn().start_folder).toEqual({ kind: "attachment", attachment: "ws-data" });
    const c = card("datasets");
    expect(within(c).getByText(NR_FILES.KIND_FOLDER)).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.FOLDER_BODY)).toBeInTheDocument();
    expect(within(c).getByTitle("/home/agent/folders/datasets")).toBeInTheDocument();
    await userEvent.click(within(c).getByRole("button", { expanded: true }));
    await userEvent.click(within(c).getByRole("button", { expanded: false }));
    expect(within(c).getByTitle("/srv/datasets")).toBeInTheDocument();
  });

  it("(a) shows every folder a repository's workspace brings, one card each", async () => {
    workspaceList = [...SCENARIO_FILES_WORKSPACES.member, { ...FOLDER_WS, sources: [...FOLDER_WS.sources!, { type: "local_dir", path: "/srv/models", target: "/home/agent/models", writable: true }] }];
    show(BACKGROUND);
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [{ repo: "github.com/acme/data" }] }]);
    expect(card("datasets")).toBeDefined();
    expect(card("models")).toBeDefined();
    expect(screen.getAllByTestId("nr-attach-card")).toHaveLength(3);
  });

  it("(b) a folder that comes with attached repositories cannot be removed, and says why on a tap", async () => {
    show({ ...BACKGROUND, workspaces: [{ workspace_id: "ws-data", repos: [{ repo: "github.com/acme/data" }] }], start_folder: { kind: "attachment", attachment: "ws-data", repo: "github.com/acme/data" } });
    const remove = await screen.findByRole("button", { name: NR_FILES.REMOVE_NAMED("datasets") });
    expect(remove).toBeDisabled();
    await userEvent.click(within(card("datasets")).getByRole("button", { name: NR_FILES.FOLDER_WITH_REPOS("data") }));
    expect(await screen.findByText(NR_FILES.FOLDER_WITH_REPOS("data"), { selector: ":not(button)" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: NR_FILES.REMOVE_NAMED("data") })).toBeEnabled();
  });

  it("(c) removing a workspace's last repository detaches it, unless the person added one of its folders", async () => {
    show(BACKGROUND);
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    await userEvent.click(screen.getByRole("button", { name: NR_FILES.REMOVE_NAMED("data") }));
    expect(drawn().workspaces).toBeUndefined();
    expect(screen.queryAllByTestId("nr-attach-card")).toHaveLength(0);
    await add(NR_FILES.FOLDER_TITLE, "datasets");
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    expect(screen.getByRole("button", { name: NR_FILES.REMOVE_NAMED("datasets") })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: NR_FILES.REMOVE_NAMED("data") }));
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [], target: "/home/agent/folders/datasets" }]);
    expect(card("datasets")).toBeDefined();
  });

  it("a folder set Read-only stays read-only when the last repository of its workspace is removed", async () => {
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.FOLDER_TITLE);
    await pickSource("datasets");
    await userEvent.click(dialogButton(/^Continue/));
    await userEvent.selectOptions(within(dialog()).getByLabelText(NR_FILES.ACCESS_LABEL), "read");
    await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    await userEvent.click(screen.getByRole("button", { name: NR_FILES.REMOVE_NAMED("data") }));
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [], read_only: true, target: "/home/agent/folders/datasets" }]);
    expect(within(card("datasets")).getByText(NR_FILES.ACCESS_READ)).toBeInTheDocument();
  });

  it("a folder that shares its workspace shows where the server mounts it: its source's target, else /home/agent/work", async () => {
    show(BACKGROUND);
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    // No target is sent for it (the request can place only a workspace's one thing), so the server's default is its path.
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [{ repo: "github.com/acme/data" }] }]);
    expect(within(card("datasets")).getByTitle("/home/agent/work")).toBeInTheDocument();
    expect(within(card("datasets")).queryByTitle("/home/agent/folders/datasets")).toBeNull();
    cleanup();
    workspaceList = [...SCENARIO_FILES_WORKSPACES.member, { ...FOLDER_WS, sources: [FOLDER_WS.sources![0], { type: "local_dir", path: "/srv/datasets", target: "/home/agent/sets", writable: true }] }];
    show(BACKGROUND);
    await add(NR_FILES.REPOSITORY_BADGE, "data");
    expect(within(card("datasets")).getByTitle("/home/agent/sets")).toBeInTheDocument();
  });

  it("a folder is read-only unless its source says writable, with no choice to widen it", async () => {
    workspaceList = [...SCENARIO_FILES_WORKSPACES.member, { ...FOLDER_WS, sources: [{ type: "local_dir", path: "/srv/datasets" }] }];
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.FOLDER_TITLE);
    await pickSource("datasets");
    await userEvent.click(dialogButton(/^Continue/));
    expect(within(dialog()).queryByRole("combobox", { name: NR_FILES.ACCESS_LABEL })).toBeNull();
    expect(within(dialog()).queryByRole("button", { name: NR_FILES.LOCKED_ARIA })).toBeNull();
    await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
    expect(drawn().workspaces).toEqual([{ workspace_id: "ws-data", repos: [], target: "/home/agent/folders/datasets" }]);
    expect(within(card("datasets")).getByText(NR_FILES.ACCESS_READ)).toBeInTheDocument();
    expect(within(card("datasets")).queryByText(NR_FILES.ACCESS_EDIT)).toBeNull();
  });

  it("says none are onboarded when no workspace has a folder (W-48)", async () => {
    workspaceList = [...SCENARIO_FILES_WORKSPACES.member];
    show(BACKGROUND);
    await openAdd();
    await pickType(NR_FILES.FOLDER_TITLE);
    expect(within(dialog()).getByText(NR_FILES.FOLDERS_NONE)).toBeInTheDocument();
    expect(within(dialog()).queryByRole("radio")).toBeNull();
  });

  it("is hidden, not refused, when the server runs its sandboxes on Kubernetes (M4)", async () => {
    k8s = true;
    show(BACKGROUND);
    await openAdd();
    await waitFor(() => expect(within(dialog()).queryByRole("button", { name: new RegExp(`^${NR_FILES.FOLDER_TITLE}`) })).toBeNull());
    expect(within(dialog()).queryByText(NR_FILES.FOLDER_REMOTE)).toBeNull();
    expect(dialogButton(new RegExp(`^${NR_FILES.COMPUTER_TITLE}`))).toBeInTheDocument();
  });
});

describe("Your computer (M4)", () => {
  const toComputer = async () => {
    show(BACKGROUND);
    await openAdd();
    const tile = dialogButton(new RegExp(`^${NR_FILES.COMPUTER_TITLE}`));
    await waitFor(() => expect(tile).toBeEnabled());
    await userEvent.click(tile);
  };

  it("with no runner that shares folders, says so and links to setting one up", async () => {
    computerFolders = true;
    myRunners = [{ ...LAPTOP, folders: false }];
    await toComputer();
    expect(await within(dialog()).findByText(NR_FILES.COMPUTER_NO_RUNNER)).toBeInTheDocument();
    expect(within(dialog()).getByText(NR_FILES.COMPUTER_NO_RUNNER_BODY)).toBeInTheDocument();
    expect(within(dialog()).getByRole("link", { name: NR_FILES.COMPUTER_SET_UP })).toHaveAttribute("href", "/account");
    await userEvent.click(dialogButton(NR_FILES.COMPUTER_NOT_NOW));
    expect(within(dialog()).getByRole("heading", { name: NR_FILES.DIALOG_TITLE })).toBeInTheDocument();
  });

  it("with the runner offline, names it and what to do", async () => {
    computerFolders = true;
    myRunners = [{ ...LAPTOP, online: false }];
    await toComputer();
    expect(await within(dialog()).findByText(NR_FILES.COMPUTER_OFFLINE)).toBeInTheDocument();
    expect(within(dialog()).getByText(NR_FILES.COMPUTER_OFFLINE_BODY("laptop-7f2"))).toBeInTheDocument();
    expect(dialogButton(NR_FILES.COMPUTER_NEXT)).toBeDisabled();
  });

  it("browses the runner's folders, shows what the sandbox will see, and adds the folder Copy in only", async () => {
    computerFolders = true;
    myRunners = [LAPTOP];
    await toComputer();
    const openHome = await within(dialog()).findByRole("button", { name: NR_FILES.COMPUTER_OPEN("alice") });
    expect(within(dialog()).queryByRole("radio", { name: "alice" })).toBeNull(); // a shared root is opened, never picked
    await userEvent.click(openHome);
    await userEvent.click(await within(dialog()).findByRole("button", { name: NR_FILES.COMPUTER_OPEN("code") }));
    await userEvent.click(await within(dialog()).findByRole("radio", { name: "payments-service" }));
    const seen = await within(dialog()).findByTestId("nr-computer-will-see");
    await waitFor(() => expect(seen).toHaveTextContent(NR_FILES.COMPUTER_COUNT("1,284", "46.0 MB")));
    expect(seen).toHaveTextContent(`${NR_FILES.COMPUTER_LEFT_OUT}: ${NR_FILES.LIST_AND(".git", NR_FILES.COMPUTER_IGNORED("3"))}`);
    expect(within(dialog()).getByText(NR_FILES.COMPUTER_BROWSE_NOTE)).toBeInTheDocument();
    await userEvent.click(dialogButton(NR_FILES.COMPUTER_NEXT));
    expect(within(dialog()).getByRole("textbox", { name: NR_FILES.STEP_MOUNT })).toHaveValue("/home/agent/work");
    await userEvent.click(within(dialog()).getByRole("radio", { name: new RegExp(`^${NR_FILES.COMPUTER_COPY_IN}`) }));
    await userEvent.click(dialogButton(NR_FILES.ADD_CONFIRM));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(drawn().local_folder).toEqual({
      runner_id: "rn-laptop", path: `${HOME}/code/payments-service`, name: "payments-service", remote_dir: "/home/agent/work", direction: "in",
    });
    const c = screen.getByTestId("nr-computer-card");
    expect(within(c).getByText(NR_FILES.COMPUTER_TITLE)).toBeInTheDocument();
    expect(await within(c).findByText(NR_FILES.COMPUTER_ON("laptop-7f2"))).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.COMPUTER_ONLINE)).toBeInTheDocument();
    expect(within(c).getByText(NR_FILES.COMPUTER_FIRST_SYNC_BODY)).toBeInTheDocument();
    // A computer folder is a choice: No extra files is not asked for beside it.
    expect(screen.queryByRole("checkbox", { name: NR_FILES.NO_EXTRA })).toBeNull();
    await userEvent.click(within(c).getByRole("radio", { name: new RegExp(`^${NR_FILES.COMPUTER_BOTH}`) }));
    expect(drawn().local_folder?.direction).toBe("both");
    await userEvent.click(within(c).getByRole("button", { name: NR_FILES.REMOVE_NAMED("payments-service") }));
    expect(drawn().local_folder).toBeUndefined();
  });

  it("reads again for a second picked folder and for another runner, and shows none of the first runner's rows meanwhile", async () => {
    computerFolders = true;
    const DESK = { ...LAPTOP, id: "rn-desk", name: "desk-1c9" };
    myRunners = [LAPTOP, DESK];
    const base = wfetchMock.getMockImplementation()!;
    let releaseSecond: () => void = () => {};
    const heldSurvey = new Promise<void>((resolve) => { releaseSecond = resolve; });
    wfetchMock.mockImplementation(async (path: string) => {
      const q = new URLSearchParams(path.split("?")[1] ?? "");
      if (path.startsWith("/me/runners/rn-laptop/folders") && q.get("path") === HOME) {
        return json({ path: HOME, runner: "laptop-7f2", folders: [...TREE[HOME], ...dir("notes", `${HOME}/notes`, 3, 1024)] });
      }
      if (path.startsWith("/me/runners/rn-laptop/folders") && q.get("survey") === "1" && q.get("path") === `${HOME}/notes`) {
        await heldSurvey;
      }
      if (path.startsWith("/me/runners/rn-desk/folders")) return new Promise<Response>(() => {}); // never answers
      return base(path);
    });
    const surveys = () => wfetchMock.mock.calls.map((c) => String(c[0])).filter((p) => p.includes("survey=1"));
    await toComputer();
    await userEvent.click(await within(dialog()).findByRole("button", { name: NR_FILES.COMPUTER_OPEN("alice") }));
    await userEvent.click(await within(dialog()).findByRole("radio", { name: "code" }));
    const seen = await within(dialog()).findByTestId("nr-computer-will-see");
    await waitFor(() => expect(seen).toHaveTextContent(NR_FILES.COMPUTER_COUNT("1,284", "46.0 MB")));
    expect(surveys()).toHaveLength(1);

    // A second folder is its own read: the first one's answer is not shown for it.
    await userEvent.click(within(dialog()).getByRole("radio", { name: "notes" }));
    await waitFor(() => expect(surveys()).toHaveLength(2));
    expect(surveys()[1]).toContain(encodeURIComponent(`${HOME}/notes`));
    expect(within(dialog()).getByTestId("nr-computer-will-see")).toHaveTextContent("…");
    expect(within(dialog()).getByTestId("nr-computer-will-see")).not.toHaveTextContent(NR_FILES.COMPUTER_COUNT("1,284", "46.0 MB"));
    releaseSecond();

    // Another runner is its own read: none of the first runner's folders show while it answers.
    await userEvent.selectOptions(within(dialog()).getByRole("combobox", { name: NR_FILES.COMPUTER_LABEL }), "rn-desk");
    await waitFor(() => expect(wfetchMock.mock.calls.some((c) => String(c[0]).startsWith("/me/runners/rn-desk/folders"))).toBe(true));
    expect(within(dialog()).queryAllByRole("radio", { name: /./ })).toHaveLength(0);
    expect(within(dialog()).queryByRole("button", { name: NR_FILES.COMPUTER_OPEN("alice") })).toBeNull();
  });
});
