/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// User drives (0.7) — the six operatorOnly routes behind the /drives screen.
// Mirrors internal/api/user_drives.go + internal/types/user_drive.go; every
// route is under /api/v1 via wfetch.
//
// The wire types live HERE, beside the one consumer, for the reason
// lib/api/governance.ts states for its own: a second module holding interfaces
// nothing else imports is a file to keep in sync for no reader. They are a
// HAND-MAINTAINED MIRROR — every field name below is the Go json tag verbatim,
// and a removed wire field is a runtime TypeError the e2e lane catches, not a
// compile error here.
import type { CapabilitySubjectType } from "../types";
// The POST /drives/preview body is the governance preview's, not a second
// spelling of it: the same two claim lists, filled by drivePreviewClaims(),
// folded by the same server-side normalizer. Type-only, so it is erased at
// build and adds no import edge.
import type { GovernancePreviewInput } from "./governance";
import { asJson, errText, HttpError, unwrapList, wfetch } from "./core";

// types.DriveBackend — five backends: two per Docker or cluster runner, and a disk kept on one Mac.
export type DriveBackend = "docker_volume" | "host_path" | "k8s_pvc" | "k8s_pvc_static" | "mac_disk";
// types.HomeTemplate. There is deliberately NO whole-email template: an address
// carries an "@", which no directory segment (and no DNS-1123 label) can hold.
export type HomeTemplate = "hash" | "sub" | "email_local";
// types.DriveReclaim — a DECLARED INTENT the admin carries out by command.
export type DriveReclaim = "retain" | "delete";
// types.StorageEnforcement — what actually binds bytes. `filesystem` is in the
// vocabulary for a value no v1 backend yields (prompt §2.7). `eviction` (0.7.2,
// user-drives-prompt.md §7.2) is Kubernetes' word for ephemeral scratch: the
// kubelet measures periodically and evicts the pod over the limit — the write
// is never refused. Surfaced on runner.Capabilities.EphemeralDiskEnforcement
// and rendered by the Workspace Providers Storage tab.
export type StorageEnforcement = "filesystem" | "request" | "external" | "none" | "eviction";

// types.UserDrive — one admin-registered drive (migration 0054's row).
export interface UserDrive {
  id: string;
  name: string;
  backend: DriveBackend;
  host_root?: string;
  storage_class?: string;
  home_template: HomeTemplate;
  // types.DriveObjectScheme: which half of a minted object name carries the
  // drive. Server-owned; on the wire so a GET and a round-tripped PUT agree.
  object_scheme?: "slug" | "id";
  size_mib?: number;
  writable?: boolean;
  reclaim: DriveReclaim;
  created_at: string;
  updated_at: string;
  created_by?: string;
  // types.UserDrive.Team (#1988): the groups it is allocated to share ONE folder.
  // Meaningful only while storage.user_drive.team_drives is on.
  team?: boolean;
  // The drive's second place (M10, #112): the same share as one person's own
  // runner sees it. All three are absent on a drive with one place.
  alt_backend?: "host_path";
  alt_host_root?: string;
  alt_runner_id?: string;
  // types.UserDrive.HomeRunnerID: the Mac a mac_disk drive is kept on; absent on every other backend.
  home_runner_id?: string;
}

// types.UserDriveListItem — the row plus the count the delete dialog pre-fills
// from. The count is knowable ONLY here; the server's own 409 carries none.
export interface UserDriveListItem extends UserDrive {
  grant_count: number;
  // A team drive held in a Docker volume: runs on another host see a different folder.
  single_host?: boolean;
  // A share, which can be reached from more than one place (#113).
  placement_eligible?: boolean;
  // Where it mounts from, printed as it is (the Mounts from column).
  mounts_from?: string;
}

// types.UserDriveGrant — one subject bound to one drive, unique per subject.
//
// writable_override is a *bool on the wire: absent means "same as the drive",
// which is a THIRD state neither `true` nor `false` can carry.
export interface UserDriveGrant {
  id: string;
  subject_type: CapabilitySubjectType;
  subject: string;
  drive_id: string;
  priority: number;
  size_mib_override?: number;
  writable_override?: boolean | null;
  home_override?: string;
  // A team drive's write bit: absent, the group's runs mount it read-only.
  members_can_write?: boolean;
  enabled: boolean;
  created_at: string;
  created_by?: string;
}

// GET /drives's body: the whole screen in one read, plus the two DEPLOYMENT
// facts the console cannot derive — whether WARDYN_USER_DRIVE_HOST_ROOTS is set
// at all (a boolean, never the roots themselves) and which substrate this
// deployment dispatches to, so the backend picker offers the pair that can
// actually mount here.
export interface UserDrivesSnapshot {
  drives: UserDriveListItem[];
  /**
   * ONE PAGE of the deployment's allocations, not necessarily all of them.
   *
   * user_drive_grants holds one row per SUBJECT, so its size is the
   * deployment's headcount; the server bounds this read (default and hard cap
   * `maxListLimit`) because unbounded it sorted every allocation on every load
   * of this screen. A deployment at or under the cap is unaffected — the same
   * rows it always got.
   */
  grants: UserDriveGrant[];
  /**
   * How many allocations EXIST, against `grants.length` on this page. Free on
   * the server: every grant's drive_id is an FK to a drive, so the per-drive
   * `grant_count` values above sum to it.
   *
   * The two being unequal means this is a page, and the Allocations block says
   * so with the console's existing TruncatedNote (R4/F092). PAGING that table —
   * an offset control and the copy that names which window you are on — is
   * still a mock round, so `grant_count` per drive stays the number to trust for
   * "how many people hold this drive". Absent on a pre-0.7 daemon, which reads
   * as "unknown" and shows no note rather than an invented one.
   */
  grant_total?: number;
  host_roots_configured: boolean;
  runner_target: string;
  /**
   * The ORG SWITCH (`storage.user_drive.disabled` on the providers block,
   * 0.7.2/S2) — not the per-profile door, which is a member's own and answered
   * per principal on `/me`, and not derived from the rows below, which is
   * exactly why the console cannot compute it. `true` means every drive and
   * grant write answers 422 and no run mounts one; everything here is kept.
   */
  disabled: boolean;
  /**
   * The deployment's `storage.user_drive.team_drives` switch, for every reader of
   * this answer (a security admin's included): off, a drive marked `team` resolves
   * per person. Absent on a daemon older than the field, which reads as unknown.
   */
  team_drives?: boolean;
}

// pkg/client.MemberDriveAdminItem — one person's drive in GET /drives/member (super admin). The registry's own
// GET /drives never holds one: it lists only the drives an admin registered.
export interface MemberDriveAdminItem {
  id: string;
  name: string;
  owner: string;
  backend: DriveBackend;
  // The Mac a mac_disk drive's disk is kept on; absent on every other backend.
  home_runner_id?: string;
  size_mib?: number;
  storage_class?: string;
  // The Docker volume or claim name the drive stores into.
  object: string;
  created_at: string;
  // True while a delete of the drive is in flight (a disk drive whose Mac is offline stays so until it returns).
  deleting: boolean;
  // A person's own team drive, shared with a governance unit (#3459).
  team?: boolean;
  // The unit the team drive belongs to; absent when it is not a team drive or the unit was deleted.
  team_unit_id?: string;
  // A super admin let the unit write to the team drive.
  members_can_write?: boolean;
  // The team unit's name; absent when the unit is gone or could not be read.
  team_unit_name?: string;
}

// pkg/client.MemberDriveList — one page, by owner then name, and how many there are in all.
export interface MemberDriveList {
  drives: MemberDriveAdminItem[];
  total: number;
}

// pkg/client.MemberDriveDeleteResult — DELETE /drives/member/{id}'s answer. 202 when a disk drive's Mac is offline
// and the delete finishes when it returns; 200 otherwise, with outcome deleted, already_absent or record_only.
export interface MemberDriveDeleteResult {
  drive: string;
  drive_id: string;
  owner: string;
  backend: DriveBackend;
  object: string;
  outcome: string;
}

// userDriveRequest — the POST/PUT body. id/created_at/updated_at/created_by are
// never sent; the server assigns provenance.
export interface UserDriveInput {
  name: string;
  backend: DriveBackend;
  host_root?: string;
  storage_class?: string;
  home_template?: HomeTemplate;
  size_mib?: number;
  writable?: boolean;
  reclaim?: DriveReclaim;
  team?: boolean;
  // A second place: all three or none.
  alt_backend?: "host_path";
  alt_host_root?: string;
  alt_runner_id?: string;
  // PUT only: the version a confirmed move's warning was shown for; a drive saved since answers 409 user_drive_stale.
  expected_updated_at?: string;
}

// userDriveGrantRequest. `enabled`, `writable_override` and `home_override` are
// POINTERS on the Go side, so an omitted key is not the same as its zero value
// — the caller omits rather than sends a default it did not mean.
//
// `home_override` is the one where the zero value is destructive rather than
// merely wrong: the store's ON CONFLICT writes the column VERBATIM, so a sent
// "" CLEARS a directory name an admin pinned, and the member's next run mounts
// a different object while the one holding their work is left behind. Absent
// means "say nothing, keep it"; "" is a deliberate drop; and a repoint that is
// silent over a pinned name is refused with a 409 that says so, rather than
// re-homing anyone. Only a field the admin actually typed in states this key
// (allocations.tsx's homeTouched).
export interface UserDriveGrantInput {
  subject_type: CapabilitySubjectType;
  subject: string;
  drive_id: string;
  /** Allocates the drive beside the subject's others instead of replacing them. */
  additional?: boolean;
  priority: number;
  size_mib_override?: number;
  writable_override?: boolean;
  home_override?: string;
  enabled?: boolean;
  members_can_write?: boolean;
}

// userDrivePreviewResponse: which drive a principal carrying those claims would
// mount, and the exact OBJECT NAME an offboarding command needs.
//
// EVERY field is `omitempty`, so an EMPTY OBJECT is the answer for "no
// allocation matched". A paused winner answers with the drive, the tier and the
// folded size/mode but NO home or object name: nothing is derived above a
// paused row, because nothing would mount.
export interface UserDrivePreview {
  drive_name?: string;
  matched_tier?: CapabilitySubjectType;
  home_name?: string;
  object_name?: string;
  size_mib?: number;
  writable?: boolean;
  enforcement?: StorageEnforcement;
  paused?: boolean;
  // WHICH of the submitted claims the directory name was derived from — the
  // server's positional pick (the sign-in subject first, the email last) made
  // visible. The request cannot LABEL a claim: the console sends one kind-less
  // box, so an admin who pasted only an address against a `hash` or `sub` drive
  // gets a perfectly well-formed object name that NO RUN WILL EVER MOUNT.
  // Absent on a paused row, where nothing is derived at all.
  home_subject?: string;
  // A server-composed hint about the REQUEST — not a refusal, and deliberately
  // NOT one of §7's frozen strings: those are the member's doors, and this is an
  // admin's typo. Rendered verbatim, under its own heading, when it is present.
  //
  // Not rendered yet, and that is the point of typing it. Both keys have been on
  // the wire since the endpoint shipped and the console silently dropped them;
  // the type is where the gap becomes visible to the mock round that owns where
  // they belong on the "Who gets what" panel. A surface arrives through a mock
  // round, never through a type (CONSOLE-RULES §12).
  warning?: string;
  // The matched drive's, as GET /drives answers them (M10).
  placement_eligible?: boolean;
  mounts_from?: string;
}

// Whether a team drive's groups can WRITE it. The drive's own bit is not enough:
// a team allocation mounts read-only unless the allocation carries
// members_can_write too, so "writable" is claimed only when the drive and every
// allocation say so. A page of allocations shorter than the count cannot prove
// that, and then the answer is read-only: never imply a member can change it.
export function teamWritable(d: UserDriveListItem, grants: UserDriveGrant[]): boolean {
  if (!d.writable) return false;
  const own = grants.filter((g) => g.drive_id === d.id);
  if (d.grant_count === 0) return true;
  return teamGrantsKnown(d, grants) && own.every((g) => !!g.members_can_write);
}

// What the Mode column may say about a team drive: true (Writable), false (Read only) or null
// (not shown). Writability resolves per allocation, as the server does it: the allocation's
// writable_override first, then its members_can_write, and never on a drive that is itself read-only.
// It is not an AND across groups, so one false allocation does not make the drive read-only. The
// column claims a mode only when the page lists every allocation and every one resolves the same.
// This is display only; the editor keeps the conservative teamWritable.
export function teamMode(d: UserDriveListItem, grants: UserDriveGrant[]): boolean | null {
  if (!d.writable) return false;
  if (d.grant_count === 0) return true;
  if (!teamGrantsKnown(d, grants)) return null;
  const modes = grants.filter((g) => g.drive_id === d.id).map((g) => (g.writable_override ?? true) && !!g.members_can_write);
  if (modes.every(Boolean)) return true;
  if (modes.every((m) => !m)) return false;
  return null;
}

// Whether the grants page lists every allocation the drive has. The page is cut
// (at 1000 rows), and then the allocations it leaves out carry write bits the
// console cannot see: an editor must not seed or send a write bit for them.
export function teamGrantsKnown(d: UserDriveListItem, grants: UserDriveGrant[]): boolean {
  return grants.filter((g) => g.drive_id === d.id).length === d.grant_count;
}

// DriveBackend.Kind() — managed (Wardyn allocates the object) vs share (it
// exists already and Wardyn only binds it). Derived in Go from the backend and
// NEVER stored, so it is not on the wire and the console derives it too. An
// unknown backend reads as a share, the conservative half, exactly as Go does.
export const isManagedBackend = (b: DriveBackend): boolean =>
  b === "docker_volume" || b === "k8s_pvc" || b === "mac_disk";

// DriveObjectNamedByWardyn, inverted for the UI: whether Wardyn MINTS this
// backend's storage object name. host_path is the only backend on the other
// side — its object is `<host_root>/<home>`, a directory the share owner
// already made and named.
const objectNamedByWardyn = (b: DriveBackend): boolean => b !== "host_path";

// homeTemplateDisabled mirrors ManagedBackendRejectsTemplate /
// ShareBackendRejectsTemplate (internal/types/user_drive.go) as ONE predicate,
// so the editor's home-template picker cannot drift from what the server
// actually refuses (#808). THE AXIS IS WHO NAMES THE OBJECT, not the
// managed/share split isManagedBackend answers:
//   - docker_volume / k8s_pvc (managed, Wardyn-named): only `hash` — the home
//     segment is concatenated into the name `docker volume ls`/`kubectl get
//     pvc` print without an inspect or describe.
//   - k8s_pvc_static (a SHARE by Kind(), but STILL Wardyn-named — an admin
//     provisions the claim, Wardyn only Gets it, but still names it): `hash`
//     and `sub` are both fine (`hash` is the server's default and recommended
//     template here), only `email_local` is refused — it would fold two
//     principals' claims onto one pre-created volume.
//   - host_path (a share NOT named by Wardyn): `sub` and `email_local`, never
//     `hash` — a derived id would name a directory nobody made.
export function homeTemplateDisabled(b: DriveBackend, t: HomeTemplate): boolean {
  if (!objectNamedByWardyn(b)) return t === "hash";
  if (isManagedBackend(b)) return t !== "hash";
  return t === "email_local";
}

// types.EnforcementFor — what binds this backend's bytes. Also derived in Go
// and absent from the list wire type (the preview and /me carry the resolved
// value; a table row does not). An unknown backend reads as `none`: claiming
// enforcement for a row this build does not understand is the one answer that
// could mislead an admin into trusting a cap.
export function enforcementFor(b: DriveBackend): StorageEnforcement {
  if (b === "k8s_pvc") return "request";
  if (b === "host_path" || b === "k8s_pvc_static") return "external";
  return "none";
}

// DriveBackend.RunnerTarget(), inverted: the two backends this deployment's
// runner can mount. An unrecognised runner_target offers none rather than
// guessing a pair whose every save would 400.
export function backendsFor(runner: string): DriveBackend[] {
  if (runner === "docker") return ["docker_volume", "host_path"];
  if (runner === "k8s") return ["k8s_pvc", "k8s_pvc_static"];
  return [];
}

// Rows per page of the people's drives list.
export const MEMBER_DRIVES_PAGE = 50;

export const drives = {
  // GET /api/v1/drives -> the whole picture. Nil Go slices encode as null, so
  // both lists are coerced and every caller can map over them.
  async getDrives(): Promise<UserDrivesSnapshot> {
    const res = await wfetch("/drives", { method: "GET" });
    const body = await asJson<Partial<UserDrivesSnapshot>>(res);
    return {
      drives: unwrapList<UserDriveListItem>(body.drives),
      grants: unwrapList<UserDriveGrant>(body.grants),
      // R4/F092 — CARRIED, not rebuilt away. This projection is a fresh object
      // literal, so a declared key that is not named here is dropped before any
      // consumer can see it: `grant_total` was typed above and then discarded
      // right here, which is why the Allocations table rendered one bounded page
      // as if it were every allocation. Left as `undefined` for a pre-0.7 daemon
      // that never sends it — the absence is "unknown", not zero.
      grant_total: body.grant_total,
      host_roots_configured: !!body.host_roots_configured,
      runner_target: body.runner_target ?? "",
      disabled: !!body.disabled,
      // Carried as sent: absent (an older daemon) is "unknown", not off.
      team_drives: typeof body.team_drives === "boolean" ? body.team_drives : undefined,
    };
  },

  // POST /api/v1/drives -> 201. The 400s are composed by validateUserDrive and
  // reach the caller as an HttpError carrying the server's own message: the
  // host root outside the roots, the denied prefix, the backend/runner
  // mismatch, `hash` on a share, and a zero size on a k8s_pvc claim.
  // `person` on this and the drive and allocation writes below: a later step of the editor's save names the person
  // the save began under (core.ts WfetchInit.asPerson).
  async createDrive(input: UserDriveInput, person?: string): Promise<UserDrive> {
    return asJson<UserDrive>(await wfetch("/drives", { method: "POST", asPerson: person ?? true, body: JSON.stringify(input) }));
  },

  // PUT /api/v1/drives/{id} -> 200. Rename included: ON DELETE RESTRICT makes
  // delete-and-recreate impossible for an allocated drive.
  //
  // An identity-affecting edit (backend/host_root/storage_class/home_template)
  // on a drive with allocations answers 409 (driveRehomeGuard) UNLESS
  // `confirmRehome` is set, which re-sends the SAME body with `?confirm=rehome`
  // — the one query param the guard reads (user_drives.go's driveRehomeConfirm).
  async updateDrive(id: string, input: UserDriveInput, confirmRehome = false, person?: string): Promise<UserDrive> {
    const qs = confirmRehome ? "?confirm=rehome" : "";
    const res = await wfetch(`/drives/${encodeURIComponent(id)}${qs}`, { method: "PUT", asPerson: person ?? true, body: JSON.stringify(input) });
    return asJson<UserDrive>(res);
  },

  // GET /api/v1/drives/member?limit&offset: one page of every person's drives (super admin; a member's read is a 403).
  async listMemberDrives(offset = 0, limit = MEMBER_DRIVES_PAGE): Promise<MemberDriveList> {
    const res = await wfetch(`/drives/member?limit=${limit}&offset=${offset}`, { method: "GET" });
    const body = await asJson<Partial<MemberDriveList>>(res);
    return { drives: unwrapList<MemberDriveAdminItem>(body.drives), total: body.total ?? 0 };
  },

  // DELETE /api/v1/drives/member/{id}: a person's drive and its files. The server's refusal (409, 422, 503) reaches
  // the caller as an HttpError with its own sentence.
  async deleteMemberDrive(id: string): Promise<MemberDriveDeleteResult> {
    const res = await wfetch(`/drives/member/${encodeURIComponent(id)}`, { method: "DELETE" });
    return asJson<MemberDriveDeleteResult>(res);
  },

  // PUT /api/v1/drives/member/{id}/team: a person's team drive's write bit (super admin), answered with its row.
  async setMemberTeamDriveWrite(id: string, on: boolean): Promise<MemberDriveAdminItem> {
    const res = await wfetch(`/drives/member/${encodeURIComponent(id)}/team`, { method: "PUT", asPerson: true, body: JSON.stringify({ members_can_write: on }) });
    return asJson<MemberDriveAdminItem>(res);
  },

  // DELETE /api/v1/drives/{id} -> 204.
  //
  // The 409 MUST reach the caller: it is the ON DELETE RESTRICT refusal and it
  // is authoritative for the race the console's own grant_count cannot see. A
  // 404 is tolerated as "already gone" — the row is absent either way.
  async deleteDrive(id: string): Promise<void> {
    const res = await wfetch(`/drives/${encodeURIComponent(id)}`, { method: "DELETE" });
    if (!res.ok && res.status !== 404) throw new HttpError(res.status, await errText(res));
  },

  // Every allocation of one drive, read whole: GET /drives pages its grants (limit/offset, 1000 a page,
  // X-Wardyn-Truncated while more remain), so a drive with more allocations than one page reads them page by
  // page. Used when the first page was cut, so a group typed in can be told from one already allocated.
  async driveGrants(driveId: string): Promise<UserDriveGrant[]> {
    const all: UserDriveGrant[] = [];
    for (let offset = 0; ; ) {
      const res = await wfetch(`/drives?limit=1000&offset=${offset}`, { method: "GET" });
      const page = unwrapList<UserDriveGrant>((await asJson<Partial<UserDrivesSnapshot>>(res)).grants);
      all.push(...page.filter((g) => g.drive_id === driveId));
      offset += page.length;
      if (page.length === 0 || res.headers.get("X-Wardyn-Truncated") !== "true") return all;
    }
  },

  // POST /api/v1/drives/grants -> the stored row, 201 for a genuinely new
  // allocation and 200 when an existing one was REPOINTED (the store returns
  // the existing row's id on conflict). The console renders ALLOC_REPLACED on
  // the 200, so the status is surfaced rather than swallowed.
  async upsertGrant(input: UserDriveGrantInput, person?: string): Promise<{ grant: UserDriveGrant; replaced: boolean }> {
    const res = await wfetch("/drives/grants", { method: "POST", asPerson: person ?? true, body: JSON.stringify(input) });
    const replaced = res.status === 200;
    return { grant: await asJson<UserDriveGrant>(res), replaced };
  },

  // DELETE /api/v1/drives/grants/{id} -> 204. Deletes no data: the directory
  // stays until the admin reclaims it.
  async deleteGrant(id: string, person?: string): Promise<void> {
    const res = await wfetch(`/drives/grants/${encodeURIComponent(id)}`, { method: "DELETE", asPerson: person });
    if (!res.ok && res.status !== 404) throw new HttpError(res.status, await errText(res));
  },

  // POST /api/v1/drives/preview -> 200, the resolved drive or {}.
  //
  // The dry run runs THE resolver server-side (the identical resolveUserDriveFor
  // the enforcement path takes), so there is deliberately no client-side
  // precedence here: a second implementation of the precedence rule is a second
  // implementation of the answer.
  async previewDrive(input: GovernancePreviewInput): Promise<UserDrivePreview> {
    const res = await wfetch("/drives/preview", { method: "POST", body: JSON.stringify(input) });
    return asJson<UserDrivePreview>(res);
  },
};
