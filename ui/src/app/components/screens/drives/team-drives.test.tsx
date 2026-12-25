/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Team drives on the admin Drives screen (#1988), behind
// storage.user_drive.team_drives. What is pinned is the security shape: a team
// drive is read-only unless the admin ticks Members can write, the one toggle
// is written to the drive AND its allocations (never claimed from the drive
// alone), allocations are groups only and sit beside the group's other drives,
// and with the switch off the screen is today's.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

const getDrivesMock = vi.fn();
const createDriveMock = vi.fn();
const updateDriveMock = vi.fn();
const upsertGrantMock = vi.fn();
const deleteGrantMock = vi.fn();
const driveGrantsMock = vi.fn();
vi.mock("../../../lib/api/drives", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/drives")>("../../../lib/api/drives");
  return {
    ...actual,
    drives: {
      getDrives: () => getDrivesMock(),
      createDrive: (...a: unknown[]) => createDriveMock(...a),
      updateDrive: (...a: unknown[]) => updateDriveMock(...a),
      upsertGrant: (...a: unknown[]) => upsertGrantMock(...a),
      deleteGrant: (...a: unknown[]) => deleteGrantMock(...a),
      driveGrants: (...a: unknown[]) => driveGrantsMock(...a),
      deleteDrive: vi.fn(),
      previewDrive: vi.fn().mockResolvedValue({}),
    },
  };
});

// The console no longer reads /workspace-providers for the team-drive switch: GET /drives carries it.
const getProvidersMock = vi.fn();
vi.mock("../../../lib/api/providers", () => ({ providers: { getWorkspaceProviders: () => getProvidersMock() } }));
// No directory configured: the group field is the plain input it falls back to.
vi.mock("../../../lib/api/directory", async () => {
  const actual = await vi.importActual<typeof import("../../../lib/api/directory")>("../../../lib/api/directory");
  return { ...actual, directory: { search: vi.fn().mockResolvedValue(null) } };
});

import { HttpError, setExpectedPrincipal } from "../../../lib/api/core";
import type { UserDriveGrant, UserDriveListItem, UserDrivesSnapshot } from "../../../lib/api/drives";
import { DRIVES, DRIVES_TEAM_UNKNOWN, PERM } from "../../../lib/user-drives-copy";
import { aheadByHours } from "../../../lib/test-clock";
import { OperatorProvider } from "../../wardyn/operator-context";
import { DrivesScreen } from "./drives-screen";

const when = aheadByHours(-1);

function drive(over: Partial<UserDriveListItem> = {}): UserDriveListItem {
  return {
    id: "t1",
    name: "platform-ref",
    backend: "docker_volume",
    home_template: "hash",
    size_mib: 10240,
    reclaim: "retain",
    grant_count: 1,
    team: true,
    created_at: when,
    updated_at: when,
    ...over,
  };
}

function grant(over: Partial<UserDriveGrant> = {}): UserDriveGrant {
  return {
    id: "g1",
    subject_type: "group",
    subject: "platform-team",
    drive_id: "t1",
    priority: 0,
    enabled: true,
    created_at: when,
    ...over,
  };
}

function snapshot(over: Partial<UserDrivesSnapshot> = {}): UserDrivesSnapshot {
  return { drives: [drive()], grants: [grant()], host_roots_configured: true, runner_target: "docker", disabled: false, ...over };
}

async function renderScreen(snap: UserDrivesSnapshot, teamDrivesOn = true) {
  // The switch rides GET /drives, so one read carries it.
  getDrivesMock.mockResolvedValue({ ...snap, team_drives: teamDrivesOn });
  render(<DrivesScreen />);
  await screen.findAllByRole("table");
  await act(async () => {});
}

// The chips and the Allocate button repeat names the allocations block below also carries.
const editor = () => within(screen.getByTestId("drives-drive-editor"));
const table = () => within(screen.getAllByRole("table")[0]);
const openEdit = async (name: string) => userEvent.click(await screen.findByRole("button", { name: `${DRIVES.EDIT} ${name}` }));

beforeEach(() => {
  for (const m of [getDrivesMock, createDriveMock, updateDriveMock, upsertGrantMock, deleteGrantMock, driveGrantsMock, getProvidersMock]) m.mockReset();
  createDriveMock.mockImplementation(async (input: object) => ({ id: "new1", ...input }));
  updateDriveMock.mockImplementation(async (id: string, input: object) => ({ id, ...input }));
  upsertGrantMock.mockResolvedValue({ grant: grant(), replaced: false });
  deleteGrantMock.mockResolvedValue(undefined);
});

describe("Drives list, team drive rows", () => {
  it("a team drive carries the Team drive chip, One host only, Kept (team drive) and its group names", async () => {
    await renderScreen(snapshot({ drives: [drive({ single_host: true, grant_count: 2 })], grants: [grant(), grant({ id: "g2", subject: "qa" })] }));
    expect(table().getByText(DRIVES.TEAM_CHIP)).toBeInTheDocument();
    expect(table().getByText(DRIVES.TEAM_ONE_HOST_CHIP)).toBeInTheDocument();
    expect(table().getByText(DRIVES.TEAM_RECLAIM_CELL)).toBeInTheDocument();
    expect(table().getByText("platform-team, qa")).toBeInTheDocument();
  });

  it("Mode says Writable only where the drive and every allocation let members write", async () => {
    const rw = drive({ writable: true });
    // The drive is writable but its allocation is not: the mount is read-only, so the row says so.
    await renderScreen(snapshot({ drives: [rw], grants: [grant()] }));
    expect(table().getByText(DRIVES.MODE_RO)).toBeInTheDocument();
    expect(table().queryByText(DRIVES.MODE_RW)).toBeNull();
  });

  it("Mode is Writable when the drive and its allocation both say so", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant({ members_can_write: true })] }));
    expect(table().getByText(DRIVES.MODE_RW)).toBeInTheDocument();
  });

  it("a page of allocations shorter than the count cannot prove write or read-only, so Mode says Not shown", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    const row = within(table().getByRole("row", { name: /platform-ref/ }));
    expect(row.queryByText(DRIVES.MODE_RO)).toBeNull();
    expect(row.queryByText(DRIVES.MODE_RW)).toBeNull();
    expect(row.getAllByText(DRIVES_TEAM_UNKNOWN.CELL)).toHaveLength(1);
    expect(table().getByText(DRIVES.ALLOCATED_COUNT(3))).toBeInTheDocument();
  });

  // Writability resolves per allocation (writable_override, then members_can_write), not as an AND across groups.
  const modeCell = (name: RegExp) => within(table().getByRole("row", { name }));

  it("a partial page with a read-only allocation and a hidden writer says Not shown, not Read only", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant()] }));
    const row = modeCell(/platform-ref/);
    expect(row.queryByText(DRIVES.MODE_RO)).toBeNull();
    expect(row.queryByText(DRIVES.MODE_RW)).toBeNull();
    expect(row.getAllByText(DRIVES_TEAM_UNKNOWN.CELL)).toHaveLength(1);
  });

  it("a complete page with a read-only and a writing allocation says Not shown", async () => {
    await renderScreen(
      snapshot({ drives: [drive({ writable: true, grant_count: 2 })], grants: [grant({ id: "gr", subject: "readers" }), grant({ id: "gw", subject: "writers", members_can_write: true })] }),
    );
    const row = modeCell(/platform-ref/);
    expect(row.queryByText(DRIVES.MODE_RO)).toBeNull();
    expect(row.queryByText(DRIVES.MODE_RW)).toBeNull();
    expect(row.getAllByText(DRIVES_TEAM_UNKNOWN.CELL)).toHaveLength(1);
  });

  it("a complete page whose only writer is overridden to read-only says Read only", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant({ members_can_write: true, writable_override: false })] }));
    expect(modeCell(/platform-ref/).getByText(DRIVES.MODE_RO)).toBeInTheDocument();
  });

  it("a complete page where no allocation lets members write says Read only", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 2 })], grants: [grant(), grant({ id: "g2", subject: "qa" })] }));
    expect(modeCell(/platform-ref/).getByText(DRIVES.MODE_RO)).toBeInTheDocument();
  });

  it("switch off: the same drive is today's row, with no chip and no team words", async () => {
    await renderScreen(snapshot({ drives: [drive({ single_host: true, writable: true })] }), false);
    expect(screen.queryByText(DRIVES.TEAM_CHIP)).toBeNull();
    expect(screen.queryByText(DRIVES.TEAM_ONE_HOST_CHIP)).toBeNull();
    expect(screen.queryByText(DRIVES.TEAM_RECLAIM_CELL)).toBeNull();
    expect(table().getByText(DRIVES.ALLOCATED_COUNT(1))).toBeInTheDocument();
    await openEdit("platform-ref");
    expect(screen.queryByRole("switch", { name: DRIVES.FIELD_TEAM })).toBeNull();
    expect(screen.getByRole("switch", { name: DRIVES.FIELD_WRITABLE })).toBeInTheDocument();
  });
});

describe("Drives list, the answer does not say whether team drives are on", () => {
  // A daemon older than the team_drives field: the answer carries no switch, which is not "off".
  async function renderUnread() {
    getDrivesMock.mockResolvedValue(snapshot({ drives: [drive({ writable: true, single_host: true }), drive({ id: "p1", name: "plain", team: false })], grants: [grant()] }));
    render(<DrivesScreen />);
    await screen.findAllByRole("table");
    return screen.findByText(DRIVES_TEAM_UNKNOWN.NOTE);
  }

  it("a team drive claims no access, cleanup or allocation, and the note offers Try again", async () => {
    await renderUnread();
    const row = within(table().getByRole("row", { name: /platform-ref/ }));
    expect(row.getAllByText(DRIVES_TEAM_UNKNOWN.CELL)).toHaveLength(3);
    // The chip is the server's own fact about the drive, so it shows; the claims that depend on the switch do not.
    expect(row.getByText(DRIVES.TEAM_CHIP)).toBeInTheDocument();
    for (const t of [DRIVES.TEAM_RECLAIM_CELL, DRIVES.RECLAIM_RETAIN, DRIVES.MODE_RW, DRIVES.MODE_RO, DRIVES.ALLOCATED_COUNT(1)]) {
      expect(row.queryByText(t)).toBeNull();
    }
    expect(within(table().getByRole("row", { name: /plain/ })).queryByText(DRIVES.TEAM_CHIP)).toBeNull();
    expect(screen.getByRole("button", { name: `${DRIVES.EDIT} platform-ref` })).toBeDisabled();
    // An ordinary drive is unaffected: the switch only changes what a team drive says.
    expect(within(table().getByRole("row", { name: /plain/ })).getByText(DRIVES.RECLAIM_RETAIN)).toBeInTheDocument();
  });

  it("Try again reads the drives again and then shows the team row", async () => {
    await renderUnread();
    getDrivesMock.mockResolvedValue(snapshot({ team_drives: true }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES_TEAM_UNKNOWN.RETRY }));
    expect(await screen.findByText(DRIVES.TEAM_CHIP)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES_TEAM_UNKNOWN.NOTE)).toBeNull();
    expect(screen.getByText(DRIVES.TEAM_RECLAIM_CELL)).toBeInTheDocument();
  });
});

describe("Drives list, a security admin's answer", () => {
  it("a team drive shows the Team chip when the answer carries team: true and team_drives: true", async () => {
    // The projection a security admin gets: no host_root, no storage_class, but the team facts.
    await renderScreen(snapshot({ drives: [drive({ team: true })], grants: [grant()] }), true);
    expect(table().getByText(DRIVES.TEAM_CHIP)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES_TEAM_UNKNOWN.NOTE)).toBeNull();
  });

  it("never offers Try again and never reads the providers page, whatever the switch says", async () => {
    for (const on of [true, false]) {
      getDrivesMock.mockResolvedValue({ ...snapshot(), team_drives: on });
      const { unmount } = render(<OperatorProvider operator={false} securityOperator><DrivesScreen /></OperatorProvider>);
      await screen.findAllByRole("table");
      await act(async () => {});
      expect(screen.queryByText(DRIVES_TEAM_UNKNOWN.NOTE)).toBeNull();
      expect(screen.queryByRole("button", { name: DRIVES_TEAM_UNKNOWN.RETRY })).toBeNull();
      expect(screen.queryByText(DRIVES_TEAM_UNKNOWN.CELL)).toBeNull();
      unmount();
    }
    expect(getProvidersMock).not.toHaveBeenCalled();
  });

  it("Mode follows each allocation's members_can_write, true or false, in that answer", async () => {
    const writers = drive({ id: "w1", name: "writers-ref", writable: true });
    const readers = drive({ id: "r1", name: "readers-ref", writable: true });
    await renderScreen(
      snapshot({
        drives: [writers, readers],
        grants: [
          grant({ id: "gw", drive_id: "w1", subject: "platform-team", members_can_write: true }),
          // The projection leaves a false bit out, so this allocation has no members_can_write at all.
          grant({ id: "gr", drive_id: "r1", subject: "qa" }),
        ],
      }),
      true,
    );
    expect(within(table().getByRole("row", { name: /writers-ref/ })).getByText(DRIVES.MODE_RW)).toBeInTheDocument();
    const ro = within(table().getByRole("row", { name: /readers-ref/ }));
    expect(ro.getByText(DRIVES.MODE_RO)).toBeInTheDocument();
    expect(ro.queryByText(DRIVES.MODE_RW)).toBeNull();
  });
});

describe("Drive forms read the team-drive switch from the drives answer", () => {
  it("the add form offers Team drive on the first paint when the answer says on", async () => {
    await renderScreen(snapshot({ drives: [drive({ id: "other", team: false, name: "home" })], grants: [] }), true);
    await userEvent.click(await screen.findByRole("button", { name: DRIVES.NEW_CTA }));
    expect(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM })).toBeInTheDocument();
  });

  it("the add form has no Team drive switch when the answer says off", async () => {
    await renderScreen(snapshot({ drives: [drive({ id: "other", team: false, name: "home" })], grants: [] }), false);
    await userEvent.click(await screen.findByRole("button", { name: DRIVES.NEW_CTA }));
    expect(screen.queryByRole("switch", { name: DRIVES.FIELD_TEAM })).toBeNull();
  });
});

describe("Drive editor, Team drive", () => {
  it("Team drive replaces Writable with the one Members can write toggle, off, and drops the per-person fields", async () => {
    await renderScreen(snapshot({ drives: [drive({ team: false, writable: true, grant_count: 0 })], grants: [] }));
    await openEdit("platform-ref");
    const team = screen.getByRole("switch", { name: DRIVES.FIELD_TEAM });
    expect(team).toHaveAttribute("aria-checked", "false");
    expect(screen.getByRole("switch", { name: DRIVES.FIELD_WRITABLE })).toHaveAttribute("aria-checked", "true");

    await userEvent.click(team);
    // Ticking Team drive starts the write toggle off even though the drive was writable.
    expect(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE })).toHaveAttribute("aria-checked", "false");
    expect(screen.queryByRole("switch", { name: DRIVES.FIELD_WRITABLE })).toBeNull();
    expect(screen.getByText(DRIVES.TEAM_NO_HOME)).toBeInTheDocument();
    expect(screen.getByText(DRIVES.TEAM_RECLAIM_KEPT)).toBeInTheDocument();
    expect(screen.getByText(DRIVES.TEAM_SIZE_HINT)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES.HOME_HINT)).toBeNull();
    expect(screen.queryByRole("radio", { name: DRIVES.RECLAIM_DELETE })).toBeNull();
    expect(screen.getByText(DRIVES.TEAM_ALLOC_HINT)).toBeInTheDocument();
  });

  it("the Docker-volume notes: one host only, and the read-only team drive that stays empty", async () => {
    await renderScreen(snapshot());
    await openEdit("platform-ref");
    expect(screen.getByText(DRIVES.TEAM_ONE_HOST)).toBeInTheDocument();
    expect(screen.getByText(DRIVES.TEAM_EMPTY_READ_ONLY)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE }));
    expect(screen.getByText(DRIVES.TEAM_ONE_HOST)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES.TEAM_EMPTY_READ_ONLY)).toBeNull();
  });

  it("a pre-created claim says ReadWriteMany and names the team in its option", async () => {
    await renderScreen(
      snapshot({ drives: [drive({ backend: "k8s_pvc_static" })], runner_target: "k8s" }),
    );
    await openEdit("platform-ref");
    expect(screen.getByText(DRIVES.TEAM_CLAIM_NOTE)).toBeInTheDocument();
    expect(screen.getByText(DRIVES.BACKEND_K8S_PVC_STATIC_TEAM)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES.BACKEND_K8S_PVC_STATIC)).toBeNull();
  });

  it("an existing team drive opens with Members can write off when its allocation lacks the bit", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant()] }));
    await openEdit("platform-ref");
    expect(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE })).toHaveAttribute("aria-checked", "false");
    expect(within(screen.getByTestId("drives-team-groups")).getByText("platform-team")).toBeInTheDocument();
  });

  it("saves a new team drive read-only and allocates the chosen group beside its other drives", async () => {
    await renderScreen(snapshot({ drives: [drive({ id: "other", team: false, name: "home" })], grants: [] }));
    await userEvent.click(await screen.findByRole("button", { name: DRIVES.NEW_CTA }));
    await userEvent.type(screen.getByLabelText(DRIVES.FIELD_NAME), "team-scratch");
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM }));
    expect(screen.getByRole("textbox", { name: PERM.SUBJECT_GROUP })).toHaveAttribute("placeholder", DRIVES.TEAM_GROUP_PLACEHOLDER);
    await userEvent.type(screen.getByRole("textbox", { name: PERM.SUBJECT_GROUP }), "data-team");
    await userEvent.click(editor().getByRole("button", { name: DRIVES.ADD_CTA }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));

    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(createDriveMock).toHaveBeenCalledWith(expect.objectContaining({ name: "team-scratch", team: true, writable: false, reclaim: "retain" }), "");
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject_type: "group", subject: "data-team", drive_id: "new1", additional: true, members_can_write: false }),
      "",
    );
    // The drive is written first, so an allocation never names a drive that is not there yet.
    expect(createDriveMock.mock.invocationCallOrder[0]).toBeLessThan(upsertGrantMock.mock.invocationCallOrder[0]);
  });

  it("a team drive is kept when a person leaves, whatever the drive said before", async () => {
    await renderScreen(snapshot({ drives: [drive({ team: false, reclaim: "delete", grant_count: 0 })], grants: [] }));
    await openEdit("platform-ref");
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.objectContaining({ team: true, reclaim: "retain" }), false, "");
  });

  it("Members can write is written to the drive and to every allocation, drive first", async () => {
    await renderScreen(snapshot({ drives: [drive({ grant_count: 2 })], grants: [grant({ priority: 4 }), grant({ id: "g2", subject: "qa", members_can_write: true, writable_override: false })] }));
    await openEdit("platform-ref");
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));

    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.objectContaining({ team: true, writable: true }), false, "");
    // Only the allocation that did not carry the bit is re-sent, with its priority kept.
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject: "platform-team", priority: 4, additional: true, members_can_write: true }),
      "",
    );
    expect(updateDriveMock.mock.invocationCallOrder[0]).toBeLessThan(upsertGrantMock.mock.invocationCallOrder[0]);
  });

  it("turning Members can write off takes the bit off the allocations", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    const toggle = screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE });
    expect(toggle).toHaveAttribute("aria-checked", "true");
    await userEvent.click(toggle);
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.objectContaining({ writable: false }), false, "");
    expect(upsertGrantMock).toHaveBeenCalledWith(expect.objectContaining({ members_can_write: false }), "");
  });

  it("a cut grants page never turns a writable team drive read-only on save", async () => {
    // 3 allocations, the page lists 1: the other two carry write bits the console cannot see.
    driveGrantsMock.mockResolvedValue([grant({ members_can_write: true }), grant({ id: "g8", subject: "qa" }), grant({ id: "g9", subject: "ops" })]);
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    const toggle = screen.getByRole("switch", { name: DRIVES.FIELD_TEAM_WRITE });
    expect(toggle).toHaveAttribute("aria-checked", "true");
    expect(toggle).toBeDisabled();
    expect(screen.getByText(DRIVES.TEAM_WRITE_UNKNOWN)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.objectContaining({ team: true, writable: true }), false, "");
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });

  it("an unrelated edit of a drive whose allocations differ leaves every write bit as stored", async () => {
    const mixed = [grant({ members_can_write: true }), grant({ id: "g2", subject: "qa", members_can_write: false })];
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 2 })], grants: mixed }));
    await openEdit("platform-ref");
    await userEvent.type(screen.getByLabelText(DRIVES.FIELD_SIZE), "0");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.objectContaining({ team: true, writable: true }), false, "");
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });

  it("a group added beside the known ones is allocated with the defaults and the toggle's write setting", async () => {
    // Every known allocation writes, so the toggle opens on and the new group follows it.
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    await userEvent.type(screen.getByRole("textbox", { name: PERM.SUBJECT_GROUP }), "data-team");
    await userEvent.click(editor().getByRole("button", { name: DRIVES.ADD_CTA }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject: "data-team", additional: true, priority: 0, enabled: true, members_can_write: true }),
      "",
    );
  });

  // 3 allocations exist and the page lists 1: the other two are read whole before anything is written.
  const hidden = grant({ id: "g9", subject: "hidden-team", priority: 7, enabled: false, members_can_write: true });
  const cut = async () => {
    driveGrantsMock.mockResolvedValue([grant({ members_can_write: true }), hidden, grant({ id: "g8", subject: "qa", members_can_write: false })]);
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
  };
  const addGroup = async (name: string) => {
    await userEvent.type(screen.getByRole("textbox", { name: PERM.SUBJECT_GROUP }), name);
    await userEvent.click(editor().getByRole("button", { name: DRIVES.ADD_CTA }));
  };

  it("a cut grants page still takes a genuinely new group, and leaves the hidden allocations as stored", async () => {
    await cut();
    await addGroup("new-team");
    // The disabled toggle reads ON; the note beside it says what the added group gets.
    expect(screen.getByText(DRIVES.TEAM_WRITE_UNKNOWN)).toHaveTextContent("A group you add here can't write.");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject: "new-team", additional: true, priority: 0, enabled: true, members_can_write: false }),
      "",
    );
    expect(deleteGrantMock).not.toHaveBeenCalled();
  });

  it("a cut grants page: a group whose allocation the page hid is not written again, so its stored values survive", async () => {
    await cut();
    await addGroup("hidden-team");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(driveGrantsMock).toHaveBeenCalledWith("t1"));
    expect(upsertGrantMock).not.toHaveBeenCalled();
    expect(deleteGrantMock).not.toHaveBeenCalled();
  });

  it("a cut grants page read with a row repeated and one missing writes nothing", async () => {
    const qa = grant({ id: "g8", subject: "qa" });
    driveGrantsMock.mockResolvedValue([grant({ members_can_write: true }), qa, qa]);
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    await addGroup("hidden-team");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(driveGrantsMock).toHaveBeenCalled());
    expect(updateDriveMock).not.toHaveBeenCalled();
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });

  it("a cut grants page that cannot be read in full writes nothing", async () => {
    driveGrantsMock.mockResolvedValue([grant({ members_can_write: true })]);
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    await addGroup("new-team");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(driveGrantsMock).toHaveBeenCalled());
    expect(updateDriveMock).not.toHaveBeenCalled();
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });

  it("removing a group chip unallocates it on save", async () => {
    await renderScreen(snapshot());
    await openEdit("platform-ref");
    await userEvent.click(editor().getByRole("button", { name: `${PERM.REMOVE} platform-team` }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(deleteGrantMock).toHaveBeenCalledWith("g1", ""));
    expect(upsertGrantMock).not.toHaveBeenCalled();
  });

  it("a save whose drive write answers after another person signed in still allocates as the person who saved", async () => {
    // Every later write names that person, so the server refuses them rather than allocate as the next person.
    let saved!: (d: unknown) => void;
    updateDriveMock.mockImplementationOnce(() => new Promise((done) => (saved = done)));
    await renderScreen(snapshot());
    await openEdit("platform-ref");
    await userEvent.click(editor().getByRole("button", { name: `${PERM.REMOVE} platform-team` }));
    await addGroup("data-team");
    setExpectedPrincipal("a@example.com");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));

    setExpectedPrincipal("b@example.com");
    saved(drive());
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.anything(), false, "a@example.com");
    expect(deleteGrantMock).toHaveBeenCalledWith("g1", "a@example.com");
    expect(upsertGrantMock).toHaveBeenCalledWith(expect.objectContaining({ subject: "data-team" }), "a@example.com");
    setExpectedPrincipal("");
  });

  it("a save that reads the cut allocations page first still writes the drive as the person who saved", async () => {
    // The read is out while another person signs in; the drive write after it names the first.
    const all = [grant({ members_can_write: true }), grant({ id: "g8", subject: "qa" }), grant({ id: "g9", subject: "ops" })];
    let held = false;
    let listed!: (g: unknown) => void;
    driveGrantsMock.mockImplementation(() => (held ? new Promise((done) => (listed = done)) : Promise.resolve(all)));
    await renderScreen(snapshot({ drives: [drive({ writable: true, grant_count: 3 })], grants: [grant({ members_can_write: true })] }));
    await openEdit("platform-ref");
    held = true;
    setExpectedPrincipal("a@example.com");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(listed).toBeDefined());
    expect(updateDriveMock).not.toHaveBeenCalled();

    setExpectedPrincipal("b@example.com");
    listed(all);
    await waitFor(() => expect(updateDriveMock).toHaveBeenCalledTimes(1));
    expect(updateDriveMock).toHaveBeenCalledWith("t1", expect.anything(), false, "a@example.com");
    setExpectedPrincipal("");
  });

  it("a group removed after its allocation was stored by a failed save is unallocated on the retry", async () => {
    await renderScreen(snapshot({ drives: [drive({ id: "other", team: false, name: "home" })], grants: [] }));
    await userEvent.click(await screen.findByRole("button", { name: DRIVES.NEW_CTA }));
    await userEvent.type(screen.getByLabelText(DRIVES.FIELD_NAME), "team-scratch");
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM }));
    await addGroup("alpha");
    await addGroup("beta");
    // The drive and alpha are stored; beta is refused.
    upsertGrantMock.mockImplementation(async (g: { subject: string }) => {
      if (g.subject === "beta") throw new HttpError(503, "try again");
      return { grant: grant({ id: "ga", subject: g.subject, drive_id: "new1" }), replaced: false };
    });
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(2));
    expect(deleteGrantMock).not.toHaveBeenCalled();

    await userEvent.click(editor().getByRole("button", { name: `${PERM.REMOVE} alpha` }));
    upsertGrantMock.mockImplementation(async (g: { subject: string }) => ({ grant: grant({ id: "gb", subject: g.subject, drive_id: "new1" }), replaced: false }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(deleteGrantMock).toHaveBeenCalledWith("ga", ""));
    // The drive is not created twice.
    expect(createDriveMock).toHaveBeenCalledTimes(1);
    expect(updateDriveMock).toHaveBeenCalledWith("new1", expect.anything(), false, "");
  });

  it("a group put back after a failed save took its allocation off is allocated again, with its own values", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [grant({ priority: 4, enabled: false, members_can_write: true })] }));
    await openEdit("platform-ref");
    await userEvent.click(editor().getByRole("button", { name: `${PERM.REMOVE} platform-team` }));
    await addGroup("beta");
    upsertGrantMock.mockRejectedValueOnce(new HttpError(503, "try again"));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    expect(await screen.findByText("try again")).toBeInTheDocument();
    expect(deleteGrantMock).toHaveBeenCalledTimes(1);

    await userEvent.click(editor().getByRole("button", { name: `${PERM.REMOVE} beta` }));
    await addGroup("platform-team");
    upsertGrantMock.mockClear();
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject: "platform-team", priority: 4, enabled: false, members_can_write: true }),
      "",
    );
    expect(deleteGrantMock).toHaveBeenCalledTimes(1);
  });

  it("changing Team drive on an allocated drive meets the server's refusal, not the re-home confirm", async () => {
    const refusal = "team cannot change while the drive is allocated to 1 subject: remove its allocations first";
    updateDriveMock.mockRejectedValue(new HttpError(409, refusal, "user_drive_rehome_invalid"));
    await renderScreen(snapshot({ drives: [drive({ team: false })], grants: [grant()] }));
    await openEdit("platform-ref");
    await userEvent.click(screen.getByRole("switch", { name: DRIVES.FIELD_TEAM }));
    await userEvent.click(screen.getByRole("button", { name: DRIVES.SAVE_CTA }));
    expect(await screen.findByText(refusal)).toBeInTheDocument();
    expect(screen.getByText(DRIVES.SAVE_REFUSED_TITLE)).toBeInTheDocument();
    expect(screen.queryByText(DRIVES.REHOME_TITLE)).toBeNull();
  });

  it("the allocation form sends a team drive's write bit and allocates beside the group's others", async () => {
    await renderScreen(snapshot({ drives: [drive({ writable: true })], grants: [] }));
    await userEvent.click(await screen.findByRole("combobox", { name: DRIVES.FIELD_DRIVE }));
    await userEvent.click(await screen.findByRole("option", { name: "platform-ref" }));
    await userEvent.type(screen.getByRole("textbox", { name: PERM.FIELD_WHO }), "qa");
    await userEvent.click(screen.getByRole("button", { name: DRIVES.ADD_CTA }));
    await waitFor(() => expect(upsertGrantMock).toHaveBeenCalledTimes(1));
    expect(upsertGrantMock).toHaveBeenCalledWith(
      expect.objectContaining({ subject_type: "group", subject: "qa", drive_id: "t1", additional: true, members_can_write: true }),
    );
  });
});
