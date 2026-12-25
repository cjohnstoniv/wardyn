/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// GET /api/v1/me/drives — the drive catalogue New Run attaches from. Mirrors
// pkg/client/me_drives.go (wire-parity.test.ts pins the keys). Nothing here
// names a host path, a storage object or another person.
import type { DriveBackend, StorageEnforcement } from "./drives";
import { asJson, errText, HttpError, unwrapList, wfetch } from "./core";

export type MeDriveSection = "user" | "shared";
export type MeDriveSource = "personal" | "team" | "organisation";
export type MeDriveUnavailableReason = "paused" | "unmountable" | "placement_denied" | "not_in_pool" | "bound_elsewhere" | "deleting";

/** One drive of the caller's catalogue (pkg/client.MeDrive). */
export interface MeDrive {
  id: string;
  name: string;
  section: MeDriveSection;
  source: MeDriveSource;
  backend: DriveBackend;
  /** Where the drive mounts, derived by the server. */
  target: string;
  writable: boolean;
  size_mib?: number;
  enforcement: StorageEnforcement;
  /** The drive `drive.enabled` mounts at /home/agent/drive. */
  legacy: boolean;
  unavailable_reason?: MeDriveUnavailableReason;
  /** The caller created it; only an owned drive takes DELETE /me/drives/{id}. */
  owned: boolean;
  /** One folder shared by the groups it is allocated to; false while team drives are off. */
  team: boolean;
  /** On a team drive, the caller's own groups that carry its allocation. */
  shared_with?: string[];
  /** On a team drive a person made: shared with their governance unit and the units below it, not with groups. */
  shared_with_unit?: boolean;
  /** The run whose work folder this drive kept (keep_work_folder); absent on a drive made by hand. */
  kept_from_run?: string;
  /** That run's title when the catalogue was read; absent when the run is gone or untitled. */
  kept_from_run_title?: string;
  /** Where it mounts from, printed as it is (M10): "Organisation runners", and the bound runner when you own it. */
  mounts_from?: string;
  /** Set when the pool asked about holds the runner this drive is bound to: that runner, and its path there. */
  mounted_from?: { runner: string; path: string };
  /** The Mac a disk drive (backend mac_disk) is kept on, by name; absent on any other drive. */
  mac?: string;
}

/** GET /me/drives (pkg/client.MeDriveCatalogue). */
export interface MeDriveCatalogue {
  drives: MeDrive[];
  denied_by_unit?: string;
  unavailable?: string;
  pool_checked: boolean;
  /** Whether the caller may create a drive now; absent when the caller is not a person. */
  create?: MemberDriveCreate;
}

/** Why a person cannot create a drive now (pkg/client.MemberDriveCreateReason). */
export type MemberDriveCreateReason =
  | "disabled"
  | "denied_by_unit"
  | "limit_reached"
  | "unsupported"
  | "delete_unavailable"
  | "governance_unavailable"
  | "groups_snapshot_stale";

/** The catalogue's create availability (pkg/client.MemberDriveCreate). */
export interface MemberDriveCreate {
  allowed: boolean;
  /** Set exactly when allowed is false. */
  reason?: MemberDriveCreateReason;
  denied_by_unit?: string;
  /** The caller's drives, one being deleted included. */
  count: number;
  /** Drives per person; 0 when the switch is off. */
  limit: number;
  /** The keep_main_drive switch, reported whether or not allowed. */
  keep_work_folder: boolean;
  /** What binds a new drive's size here; "none" on Docker. */
  enforcement?: StorageEnforcement;
  /** Whether the caller may make a team drive now: both switches on, Docker, and a unit that is not Default. */
  team_drives_allowed: boolean;
}

/** Reads the caller's drive catalogue, checked against runnerPoolId when given. */
export async function myDrives(runnerPoolId?: string): Promise<MeDriveCatalogue> {
  const qs = runnerPoolId ? `?runner_pool_id=${encodeURIComponent(runnerPoolId)}` : "";
  const body = await asJson<MeDriveCatalogue>(await wfetch(`/me/drives${qs}`, { method: "GET" }));
  return { ...body, drives: unwrapList<MeDrive>(body.drives), pool_checked: !!body.pool_checked };
}

/**
 * POST /me/drives (pkg/client.MemberDriveCreateRequest): the caller's own new drive. A runnerId makes it
 * a disk kept on that Mac of theirs; team makes it a team drive shared with the person's governance unit.
 */
export async function createMyDrive(name: string, runnerId?: string, team?: boolean): Promise<MeDrive> {
  const body = runnerId ? { name, runner_id: runnerId } : team === true ? { name, team: true } : { name };
  return asJson<MeDrive>(await wfetch("/me/drives", { method: "POST", asPerson: true, body: JSON.stringify(body) }));
}

/** A disk drive's delete that did not finish on its Mac (pkg/client.MyDriveDeleteResult). */
export interface MyDriveDeleteResult {
  reason: "member_drive_delete_deferred" | "member_drive_record_only";
  message: string;
}

/**
 * DELETE /me/drives/{id}: deletes the caller's own drive and its files. A disk drive whose Mac is offline
 * (202) or no longer registered (200) answers with a MyDriveDeleteResult; any other delete answers 204, so null.
 */
export async function deleteMyDrive(id: string): Promise<MyDriveDeleteResult | null> {
  const res = await wfetch(`/me/drives/${encodeURIComponent(id)}`, { method: "DELETE", asPerson: true });
  if (!res.ok) throw new HttpError(res.status, await errText(res));
  return res.status === 204 ? null : asJson<MyDriveDeleteResult>(res);
}
