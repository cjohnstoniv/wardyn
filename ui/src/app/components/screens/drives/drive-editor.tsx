/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The drive editor — the in-place form the /drives screen opens under its
// drives table (docs/design/user-drives-mock/index.html, state 3).
//
// Three things here are decisions, not styling:
//
//  1. It offers only this runner's two backends (Q3). A backend must match the
//     deployment's runner, so the picker never shows a pair whose every save
//     would meet a 400; on Docker with no WARDYN_USER_DRIVE_HOST_ROOTS the
//     `host_path` option is disabled with its reason rather than offered and
//     refused. The 400 stays on the API path, where `wardyn drive set` will
//     meet it.
//  2. The home-template rule is keyed on who NAMES the object, not on managed
//     vs share (#808): host_path names its own homes, so the derived (`hash`)
//     option is disabled there; docker_volume/k8s_pvc are the mirror — every
//     non-hash template is disabled, since the home segment is concatenated
//     into the object name `docker volume ls` / `kubectl get pvc` print, and a
//     subject-bearing template would publish the principal there. k8s_pvc_static
//     is a THIRD case: an admin provisions the claim but Wardyn still names it,
//     so `hash` and `sub` are both fine (`hash` is the server's default here)
//     and only `email_local` is refused. See `homeTemplateDisabled` (api/drives.ts)
//     for the one predicate all three enforcement points share. HOME_HINT says
//     why either way — the same refusal the server raises, avoided rather than met.
//  3. The server composes its own refusals. The roots are an env-borne ceiling
//     the console cannot read, so a host-root refusal is post-attempt: the
//     console contributes SAVE_REFUSED_TITLE and the body is the server's text,
//     verbatim. SAVE_ERROR is the other failure — no answer at all.
//  4. A 409 is not the same refusal (U3). An identity-
//     affecting edit on a drive with allocations meets driveRehomeGuard's
//     confirm gate, not "this is written wrong" — the confirm dialog owns it,
//     over the server's text verbatim, and retries the same save with
//     `?confirm=rehome` (api/drives.ts's `confirmRehome`) and the version that
//     warning was shown for, so a drive saved meanwhile is refused as stale.
//
// Every product string comes from user-drives-copy.ts. This file adds none.
import * as React from "react";
import { getExpectedPrincipal, HttpError } from "../../../lib/api/core";
import {
  backendsFor,
  drives as api,
  homeTemplateDisabled,
  type DriveBackend,
  type DriveReclaim,
  type HomeTemplate,
  type UserDriveGrant,
  type UserDriveInput,
  type UserDriveListItem,
  teamGrantsKnown,
  teamWritable,
} from "../../../lib/api/drives";
import { DRIVES, PEOPLE } from "../../../lib/user-drives-copy";
import { MAC_DRIVES } from "../../wardyn/copy/mac-drives";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../../ui/alert-dialog";
import { countChanged, FormActions } from "../../wardyn/form-actions";
import { Input } from "../../ui/input";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { Label } from "../../ui/label";
import { Field, Switch } from "../../wardyn/form-primitives";
import { RadioCardGroup, RadioOption } from "../../wardyn/radio-card";
import { useOperator } from "../../wardyn/operator-context";
import { Note, withMono } from "./display";
import { PlacesLabel, SecondPlace, type SecondPlaceValue } from "./second-place";
import { TeamDriveFields, TeamGroups, syncTeamGroups } from "./team-drive";

// The three templates in admin-surface order (types.HomeTemplates). There is no
// whole-email option: an address carries an "@", which no directory segment can
// hold, so it would validate and then refuse every real caller.
// The four long select-option labels — this editor is the only place they
// render; a table cell shows the kind chip over the backend's wire value
// instead. It lived in display.tsx until this stayed its one consumer.
const BACKEND_LABEL: Record<DriveBackend, string> = {
  docker_volume: DRIVES.BACKEND_DOCKER_VOLUME,
  host_path: DRIVES.BACKEND_HOST_PATH,
  k8s_pvc: DRIVES.BACKEND_K8S_PVC,
  k8s_pvc_static: DRIVES.BACKEND_K8S_PVC_STATIC,
  // Never offered here (a person makes one on their own Mac); it names the backend if one is ever shown.
  mac_disk: MAC_DRIVES.D16,
};

const HOME_OPTIONS: { value: HomeTemplate; label: string; hint: string }[] = [
  { value: "hash", label: DRIVES.HOME_HASH, hint: DRIVES.HOME_HASH_HINT },
  { value: "sub", label: DRIVES.HOME_SUB, hint: DRIVES.HOME_SUB_HINT },
  { value: "email_local", label: DRIVES.HOME_EMAIL_LOCAL, hint: DRIVES.HOME_EMAIL_LOCAL_HINT },
];

// The reason a Directory-name option is disabled, which depends only on the backend.
function homeUnavailable(b: DriveBackend): string {
  if (b === "host_path") return DRIVES.HOME_UNAVAILABLE_SHARE;
  return b === "k8s_pvc_static" ? DRIVES.HOME_UNAVAILABLE_CLAIM : DRIVES.HOME_UNAVAILABLE_MANAGED;
}

const RECLAIM_OPTIONS: { value: DriveReclaim; label: string }[] = [
  { value: "retain", label: DRIVES.RECLAIM_RETAIN },
  { value: "delete", label: DRIVES.RECLAIM_DELETE },
];

export function DriveEditor({
  drive,
  grants = [],
  teamDrives = false,
  runnerTarget,
  hostRootsConfigured,
  onCancel,
  onSaved,
}: {
  /** The drive being edited, or null for a new one. */
  drive: UserDriveListItem | null;
  /** GET /drives's allocations: a team drive's groups and write bit are read from them. */
  grants?: UserDriveGrant[];
  /** storage.user_drive.team_drives: the Team drive switch is offered only while it is on. */
  teamDrives?: boolean;
  /** GET /drives's runner_target — which two backends this deployment can mount. */
  runnerTarget: string;
  /** GET /drives's host_roots_configured — whether a host path may back a drive at all. */
  hostRootsConfigured: boolean;
  onCancel: () => void;
  onSaved: () => void;
}) {
  // The tier gate off the context this editor already sits inside, not drilled
  // from the screen — the same read the sibling UserDrivesCard makes.
  const disabled = !useOperator();
  const offered = backendsFor(runnerTarget);
  // Nothing this runner can mount is still an answer. wardynd's default runner
  // is `none` (cmd/wardynd/boot_deps.go), and backendsFor() offers no pair for
  // it — nor for a substrate this build does not know — rather than guessing
  // one whose every save would 400. types.ValidateUserDrive compares
  // Backend.RunnerTarget() against the deployment's, and no backend's target is
  // `none`, so on such a deployment every save is refused, create and update
  // alike. The `backend` state below therefore falls back to a type floor the
  // admin never picked, and saving it would meet a refusal naming a backend
  // that was never on screen — so the save is not offered at all. (An explicit
  // sentence for the empty field is filed: §7.2 freezes none.)
  const noBackend = offered.length === 0;
  const [name, setName] = React.useState(drive?.name ?? "");
  const [backend, setBackend] = React.useState<DriveBackend>(drive?.backend ?? offered[0] ?? "docker_volume");
  const [hostRoot, setHostRoot] = React.useState(drive?.host_root ?? "");
  const [storageClass, setStorageClass] = React.useState(drive?.storage_class ?? "");
  const [home, setHome] = React.useState<HomeTemplate>(drive?.home_template ?? "hash");
  const [size, setSize] = React.useState(String(drive?.size_mib ?? 0));
  // A team drive keeps its flag even while the switch is off, so a save through
  // an editor that cannot show it meets the server's refusal rather than
  // quietly turning the drive back into a folder per person.
  const [team, setTeam] = React.useState(!!drive?.team);
  // A cut grants page leaves some allocations' write bits unseen: the toggle then
  // keeps the drive's own bit and a save never re-sends an existing allocation.
  const writeUnknown = !!drive?.team && !teamGrantsKnown(drive, grants);
  const [writable, setWritable] = React.useState(drive?.team ? (writeUnknown ? !!drive.writable : teamWritable(drive, grants)) : !!drive?.writable);
  const [groups, setGroups] = React.useState(() =>
    drive?.team ? grants.filter((g) => g.drive_id === drive.id && g.subject_type === "group").map((g) => g.subject) : [],
  );
  // The operator changed a write setting. Until then a save keeps the drive's stored writability and
  // every allocation's own write bit, so a mixed list is never collapsed to one value.
  const [writeTouched, setWriteTouched] = React.useState(false);
  // A drive this editor created: the next save updates it rather than creating it again.
  const savedId = React.useRef(drive?.id);
  // The allocations this editor has stored or removed so far. A save that fails part way is retried
  // from the same editor, whose `grants` still predate them: they correct the retry's baseline (null
  // is one taken off), so a group removed after its allocation was stored is taken off, and one put
  // back after its allocation was taken off is allocated again.
  const written = React.useRef(new Map<string, UserDriveGrant | null>());
  const teamUI = teamDrives && team;
  const [reclaim, setReclaim] = React.useState<DriveReclaim>(drive?.reclaim ?? "retain");
  // M10: the drive's second place, a person's own runner. A save sends it only for a share.
  const [secondPlace, setSecondPlace] = React.useState<SecondPlaceValue | null>(
    drive?.alt_runner_id ? { runner: drive.alt_runner_id, path: drive.alt_host_root ?? "" } : null,
  );
  const share = backend === "host_path" || backend === "k8s_pvc_static";
  const [saving, setSaving] = React.useState(false);
  // `title` is set for a refusal the server composed; a transport failure has no
  // server text at all and renders SAVE_ERROR alone.
  const [error, setError] = React.useState<{ title?: string; message: string } | null>(null);
  // driveRehomeGuard's 409 (U3): an identity-affecting edit
  // (backend/host_root/storage_class/home_template) on a drive with
  // allocations. Its message is the confirm dialog's body verbatim — the
  // console contributes only the heading (REHOME_TITLE).
  const [rehome, setRehome] = React.useState<{ message: string; version?: string } | null>(null);

  // Leaving with edits that were not saved asks first; a save unmounts this editor (onSaved).
  const edited = JSON.stringify({ name, backend, hostRoot, storageClass, home, size, writable, reclaim }, null, 2);
  const initial = React.useRef(edited).current;
  useUnsavedGuard("drive-editor", edited !== initial, () => edited);

  // The rule runs both ways, and until 2026-09-03 only one way was gated here.
  // It is THREE cases, not a managed/share binary (#808): k8s_pvc_static is a
  // share by Kind() but is still Wardyn-NAMED, so it sits between the other
  // two — see homeTemplateDisabled's own comment for the full rule.
  const homeDisabled = (t: HomeTemplate) => homeTemplateDisabled(backend, t);
  // Selecting a backend while an incompatible template is chosen would author
  // exactly the row the server refuses, so the choice moves with the backend
  // rather than waiting to be refused. A template that is still valid under the
  // new backend (e.g. `hash` staying selected into k8s_pvc_static) is left
  // alone; `hash` is every Wardyn-named backend's own default otherwise.
  const pickBackend = (b: DriveBackend) => {
    setBackend(b);
    if (homeTemplateDisabled(b, home)) setHome(b === "host_path" ? "sub" : "hash");
  };

  // Ticking Team drive starts the one write toggle off: a drive that was
  // writable per person is not writable by a whole group until the admin says so.
  const pickTeam = (on: boolean) => {
    setTeam(on);
    setWriteTouched(!(on && drive?.team));
    setWritable(on ? !!(writeUnknown && drive?.writable) : !!drive?.writable);
  };

  // `confirmed` is the warning the person confirmed; its version is the drive that warning was about.
  const save = async (confirmed?: { version?: string }) => {
    // Read before the first request: every write of this save names this person, not whoever signs in meanwhile.
    const person = getExpectedPrincipal();
    setSaving(true);
    setError(null);
    const input: UserDriveInput = {
      name: name.trim(),
      backend,
      host_root: backend === "host_path" ? hostRoot.trim() : "",
      storage_class: backend === "k8s_pvc" ? storageClass.trim() : "",
      home_template: home,
      size_mib: Number(size) || 0,
      writable: team && drive?.team && !writeTouched ? !!drive.writable : writable,
      reclaim: team ? "retain" : reclaim,
      ...(team ? { team: true } : {}),
      ...(share && secondPlace
        ? { alt_backend: "host_path" as const, alt_host_root: secondPlace.path.trim(), alt_runner_id: secondPlace.runner }
        : {}),
    };
    try {
      // A cut grants page hides some allocations: read them all before anything is written, so a group typed
      // in that already holds one is told from a new group and its stored values are kept.
      let known = grants;
      if (writeUnknown && team && drive) {
        // By id: a page boundary that skipped one row and repeated another still adds up to the count.
        known = [...new Map((await api.driveGrants(drive.id)).map((g) => [g.id, g])).values()];
        if (known.length !== drive.grant_count) throw new Error(DRIVES.SAVE_ERROR);
      }
      const saved = savedId.current
        ? await api.updateDrive(savedId.current, { ...input, expected_updated_at: confirmed?.version }, !!confirmed, person)
        : await api.createDrive(input, person);
      savedId.current = saved.id;
      if (teamUI) {
        const stored = [...new Map([...known.map((g) => [g.id, g] as const), ...written.current]).values()].filter((g) => g !== null);
        const shown = [...grants, ...[...written.current.values()].filter((g) => g !== null)];
        await syncTeamGroups(saved.id, groups, writeUnknown && team || (drive?.team && !writeTouched) ? null : writable, stored, writeUnknown ? false : writable, shown, written.current, person);
      }
      onSaved();
    } catch (e) {
      // A 409 on an edit (never on create — there is no prior row to re-home)
      // is driveRehomeGuard's own confirm gate, not a "this is written wrong"
      // refusal: the confirm dialog owns it instead of SAVE_REFUSED_TITLE.
      // Every other 409 (a name or storage name in use, a drive or its allocations
      // changed meanwhile) has nothing to confirm and renders as the refusal it is.
      // So does changing Team drive on an allocated drive, which shares the reason.
      if (drive && e instanceof HttpError && e.reason === "user_drive_rehome_invalid" && !!drive.team === team) {
        setRehome({ message: e.message, version: e.driveUpdatedAt });
        return;
      }
      // The server names the path, the roots, the prefix, the backend and the
      // runner — all of which a frozen sentence would have had to drop. The
      // console contributes only the heading.
      setError(
        e instanceof HttpError
          ? { title: DRIVES.SAVE_REFUSED_TITLE, message: e.message }
          : { message: DRIVES.SAVE_ERROR },
      );
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="border-t border-border px-6 py-5" data-testid="drives-drive-editor">
      <h3 className="text-sm font-medium text-foreground">
        {drive ? DRIVES.EDITOR_TITLE_EDIT(drive.name) : DRIVES.EDITOR_TITLE_NEW}
      </h3>

      <div className="mt-4 grid gap-5 md:grid-cols-2">
        <Field label={DRIVES.FIELD_NAME} htmlFor="drive-name" hint={DRIVES.NAME_HINT} required>
          <Input
            id="drive-name"
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={disabled}
            autoComplete="off"
            required
          />
        </Field>

        <Field label={DRIVES.FIELD_BACKEND} hint={DRIVES.BACKEND_HINT}>
          <RadioCardGroup
            name="drive-backend"
            aria-label={DRIVES.FIELD_BACKEND}
            value={backend}
            onValueChange={(v) => pickBackend(v as DriveBackend)}
            className="gap-2"
          >
            {offered.map((b) => {
              // Docker with no roots set: offered-and-explained, never
              // offered-and-refused. The reason is the option's hint.
              const off = b === "host_path" && !hostRootsConfigured;
              return (
                <RadioOption
                  key={b}
                  value={b}
                  disabled={disabled || off}
                  title={teamUI && b === "k8s_pvc_static" ? DRIVES.BACKEND_K8S_PVC_STATIC_TEAM : BACKEND_LABEL[b]}
                  hint={off ? withMono(DRIVES.BACKEND_UNAVAILABLE_DOCKER_ROOTS) : undefined}
                />
              );
            })}
          </RadioCardGroup>
          {!noBackend && <PlacesLabel backend={backend} />}
        </Field>

        {backend === "host_path" && (
          <Field
            label={DRIVES.FIELD_HOST_ROOT}
            htmlFor="drive-host-root"
            hint={withMono(DRIVES.HOST_ROOT_HINT)}
          >
            <Input
              id="drive-host-root"
              value={hostRoot}
              onChange={(e) => setHostRoot(e.target.value)}
              disabled={disabled}
              className="font-mono"
              autoComplete="off"
            />
          </Field>
        )}

        {backend === "k8s_pvc" && (
          <Field label={DRIVES.FIELD_STORAGE_CLASS} htmlFor="drive-storage-class" hint={DRIVES.STORAGE_CLASS_HINT}>
            <Input
              id="drive-storage-class"
              value={storageClass}
              onChange={(e) => setStorageClass(e.target.value)}
              disabled={disabled}
              className="font-mono"
              autoComplete="off"
            />
          </Field>
        )}

        {!noBackend && (
          <SecondPlace backend={backend} value={secondPlace} onChange={setSecondPlace} adding={!drive?.alt_runner_id} disabled={disabled} />
        )}

        {teamDrives && (
          <TeamDriveFields team={team} onTeam={pickTeam} write={writable} onWrite={(on) => { setWritable(on); setWriteTouched(true); }} backend={backend} disabled={disabled} writeUnknown={writeUnknown && team} />
        )}

        {teamUI ? (
          <Field label={DRIVES.FIELD_HOME}>
            <p className="text-body text-muted-foreground">{DRIVES.TEAM_NO_HOME}</p>
          </Field>
        ) : (
          <Field
            label={DRIVES.FIELD_HOME}
            hint={
              <>
                <span className="block">{DRIVES.HOME_HINT}</span>
                {/* HOME_RULE renders under the field for every option: the rule is
                    what a claim is measured against whichever template names it. */}
                <span className="mt-1 block">{withMono(DRIVES.HOME_RULE)}</span>
              </>
            }
          >
            <RadioCardGroup
              name="drive-home"
              aria-label={DRIVES.FIELD_HOME}
              value={home}
              onValueChange={(v) => setHome(v as typeof home)}
              className="gap-2"
            >
              {HOME_OPTIONS.map((o) => (
                <RadioOption
                  key={o.value}
                  value={o.value}
                  disabled={disabled || homeDisabled(o.value)}
                  title={o.label}
                  hint={homeDisabled(o.value) ? homeUnavailable(backend) : o.hint}
                />
              ))}
            </RadioCardGroup>
          </Field>
        )}

        <Field
          label={DRIVES.FIELD_SIZE}
          htmlFor="drive-size"
          // Q7: a k8s_pvc claim cannot request zero, and there is no
          // required-marker glyph — the hint carries the word.
          hint={teamUI ? DRIVES.TEAM_SIZE_HINT : backend === "k8s_pvc" ? DRIVES.SIZE_HINT_REQUIRED : DRIVES.SIZE_HINT}
        >
          <Input
            id="drive-size"
            type="number"
            min={0}
            value={size}
            onChange={(e) => setSize(e.target.value)}
            disabled={disabled}
            className="font-mono"
          />
        </Field>

        {!teamUI && (
          <Field label={DRIVES.FIELD_WRITABLE} hint={DRIVES.WRITABLE_HINT}>
            <Switch
              checked={writable}
              onChange={setWritable}
              disabled={disabled}
              label={DRIVES.FIELD_WRITABLE}
            />
          </Field>
        )}

        {teamUI ? (
          <Field label={DRIVES.FIELD_RECLAIM}>
            <p className="text-body text-muted-foreground">{DRIVES.TEAM_RECLAIM_KEPT}</p>
          </Field>
        ) : (
          <Field label={DRIVES.FIELD_RECLAIM} hint={DRIVES.RECLAIM_HINT}>
            <RadioGroup
              value={reclaim}
              onValueChange={(v) => setReclaim(v as DriveReclaim)}
              disabled={disabled}
              className="flex flex-col gap-1.5"
            >
              {RECLAIM_OPTIONS.map((o) => (
                <span key={o.value} className="flex items-center gap-2">
                  <RadioGroupItem value={o.value} id={`drive-reclaim-${o.value}`} />
                  <Label htmlFor={`drive-reclaim-${o.value}`} className="cursor-pointer font-normal">
                    {o.label}
                  </Label>
                </span>
              ))}
            </RadioGroup>
          </Field>
        )}

        {teamUI && <TeamGroups groups={groups} onChange={setGroups} disabled={disabled}  />}
      </div>

      {error && (
        <Note tone="red" role="alert">
          {error.title && <b className="font-semibold">{error.title}</b>}
          {/* The server's own prose, verbatim and plain. It is a sentence that
              happens to quote a path, an env var and a wire value — monoing the
              whole of it says the sentence is a literal, which it is not, and
              the terms inside it are already set off by the server's own
              quotes and parentheses. */}
          <span>{error.message}</span>
        </Note>
      )}

      {/* The screen's one `default` button while the editor is open — the allocation form below
          collapses and takes its teal with it. */}
      <FormActions
        changeCount={countChanged(
          { name, backend, hostRoot, storageClass, home, size, writable, reclaim },
          {
            name: drive?.name ?? "",
            backend: drive?.backend ?? offered[0] ?? "docker_volume",
            hostRoot: drive?.host_root ?? "",
            storageClass: drive?.storage_class ?? "",
            home: drive?.home_template ?? "hash",
            size: String(drive?.size_mib ?? 0),
            writable: !!drive?.writable,
            reclaim: drive?.reclaim ?? "retain",
          },
        )}
        onCancel={onCancel}
        onSave={() => save()}
        saving={saving}
        saveDisabled={disabled || noBackend || !name.trim()}
        saveLabel={DRIVES.SAVE_CTA}
        cancelLabel={PEOPLE.CANCEL}
      />

      {/* U3: driveRehomeGuard's 409 on an identity-affecting edit
          of an allocated drive. The body is the server's text verbatim; the
          console contributes only REHOME_TITLE. Confirm reuses SAVE_CTA
          painted destructive — the action is saving the drive, and it strands
          every allocated person's work if confirmed. */}
      <AlertDialog open={!!rehome} onOpenChange={(o) => !o && setRehome(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{DRIVES.REHOME_TITLE}</AlertDialogTitle>
            <AlertDialogDescription>{rehome?.message}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{PEOPLE.CANCEL}</AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault();
                setRehome(null);
                void save(rehome ?? undefined);
              }}
              variant="destructive"
            >
              {DRIVES.SAVE_CTA}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
