/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one "Add workspace" dialog — replaces the retired 7-step
// workspace-wizard/ directory (Sources -> Base image -> Integrations -> Build
// -> Requirements -> Verify -> Done). A workspace is usable the instant it's
// created (internal/api/runs_create.go: "onboarding is a convenience, not a
// gate") — so this dialog does exactly one thing: POST /workspaces, then let
// the caller decide what happens next (navigate to the detail page, or
// attach it to a run already being built). No scan call, no build call, no
// progress state.
import * as React from "react";
import { ChevronDown } from "lucide-react";
import { toast } from "../../lib/account-toasts";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Checkbox } from "../ui/checkbox";
import { Label } from "../ui/label";
import { RadioGroup, RadioGroupItem } from "../ui/radio-group";
import { cn } from "../ui/utils";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { Field } from "../wardyn/form-primitives";
import { RadioCardGroup, RadioOption } from "../wardyn/radio-card";
import { useMemberLocalDirRoot, useOperator } from "../wardyn/operator-context";
import { getErrorMessage } from "../../lib/format";
import { adoRepoName } from "../../lib/scm-provider";
import { MEMBER_WORKSPACE } from "../../lib/permissions-copy";
import { PROVIDERS } from "../../lib/workspace-providers-copy";
import { FOLDER_RUNNER, WORKSPACE_DETAIL_EXTRA as WORKSPACE_COPY_EXTRA } from "../../lib/workspace-copy";
import { ADD_COMPUTER } from "../wardyn/copy/add-computer";
import { useMyCapabilities } from "../../lib/capabilities";
import { isFolderRunner, useMyRunners } from "../../lib/use-my-runners";
import { workspaces as workspacesApi } from "../../lib/api/workspaces";
import { useK8sRunner } from "../../lib/use-k8s-runner";
import type { Workspace, WorkspaceSourceInput } from "../../lib/types";

const DEFAULT_TARGET = "/home/agent/work";
// The radio value of the control plane's own host (a runner option carries its id).
const SERVER = "server";

type SourceKind = "repo" | "local_dir" | "ephemeral";
// F5-F6: "devcontainer" and "standard" would store byte-identical state
// ({kind:"recommended"} either way, since this dialog never scans) as two
// separate picks, so they collapse into one honest "auto" choice that stores
// nothing at all and lets the server/scan decide. Pinned stays the one real
// choice this dialog can actually promise.
type ImageChoice = "auto" | "pinned";

// Best-effort basename off a repo slug/URL or a local path — good enough to
// pre-fill Name; the operator can always type over it. An Azure DevOps
// repository pre-fills with its own name, never its URL escapes.
function baseNameFrom(value: string): string {
  const cleaned = value.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  const parts = cleaned.split(/[/:]/).filter(Boolean);
  return adoRepoName(cleaned) ?? parts[parts.length - 1] ?? "";
}

function deriveName(kind: SourceKind, sourceValue: string): string {
  return kind === "ephemeral" ? "" : baseNameFrom(sourceValue);
}

// Name is never required — it derives, or falls back to a numbered
// workspace-N that doesn't collide with an existing row.
function fallbackName(existingNames: string[]): string {
  const taken = new Set(existingNames.map((n) => n.toLowerCase()));
  let i = 1;
  while (taken.has(`workspace-${i}`)) i++;
  return `workspace-${i}`;
}

// A small collapsed/expanded disclosure — nothing like it existed in the
// codebase (ui/accordion, ui/collapsible) to reuse.
function Disclosure({
  summary,
  children,
}: {
  summary: React.ReactNode;
  children: React.ReactNode;
}) {
  const [open, setOpen] = React.useState(false);
  return (
    <div className="rounded-lg border border-border">
      <button
        type="button"
        onClick={() => setOpen((o) => !o)}
        aria-expanded={open}
        className="flex w-full items-center justify-between gap-2 px-3 py-2 text-left"
      >
        <span className="text-xs font-medium text-foreground">Advanced</span>
        <span className="flex items-center gap-1.5 text-meta text-muted-foreground">
          {!open && <span className="font-mono">{summary}</span>}
          <ChevronDown className={cn("size-3.5 transition-transform", open && "rotate-180")} />
        </span>
      </button>
      {open && <div className="space-y-3 border-t border-border p-3">{children}</div>}
    </div>
  );
}

export function AddWorkspaceDialog({
  existingNames,
  onClose,
  onCreated,
}: {
  /** Existing workspace names — feeds the workspace-N fallback + avoids collisions. */
  existingNames: string[];
  onClose: () => void;
  /** Fired once POST /workspaces succeeds. The caller decides what happens
   *  next (navigate to the detail page, or attach it to a run being built). */
  onCreated: (workspace: Workspace) => void;
}) {
  // M3 (0027f514): POST /workspaces is member-allowed now, so this dialog
  // carries no operator gate — only local_dir's root constraint below is
  // role-aware.
  //
  // 0.7 §B: this is `!operator`, NOT `role === "user"`. The constraint
  // follows the workspace-OWNERSHIP namespace — secretOwnerFromRequest stays
  // on isOperator deliberately — so a SECURITY ADMIN's workspaces are
  // owner-stamped like a member's, get a real member_local_dir_root from /me
  // (me.go keys it on !isOperator for exactly this reason), and are clamped by
  // userSourcesAllowed at authoring time and ValidateUserMountSource at
  // bind time. Byte-identical for the two pre-0.7 tiers (role === "member" ⟺
  // !operator when the only roles are admin and member); without it the third
  // tier is silently clamped with no hint ever shown.
  const operator = useOperator();
  const memberClamped = !operator;
  const memberLocalDirRoot = useMemberLocalDirRoot();
  // §DECISIONS O1: no per-member root AND no shared root ⇒ local_dir is
  // unavailable for this member. Presentational only — ValidateUserMountSource
  // at bind time is the real enforcement (member-role-desktop.md §c).
  const localDirUnavailable = memberClamped && memberLocalDirRoot === null;

  const [kind, setKind] = React.useState<SourceKind>("repo");
  const k8s = useK8sRunner();
  // A k8s control plane can't mount this host's folders into a pod, but a member's folder on their own
  // runner never touches the pod: on k8s, Local directory stays for a member, on their runners only.
  const serverFolders = !k8s;
  const localDirOffered = serverFolders || memberClamped;
  // If the probe answers k8s after mount while an administrator has local_dir selected, fall back rather
  // than leaving an unsubmittable kind selected with no visible control. A member's pick is kept.
  React.useEffect(() => {
    if (!localDirOffered && kind === "local_dir") setKind("repo");
  }, [localDirOffered, kind]);
  const [sourceValue, setSourceValue] = React.useState("");
  const [name, setName] = React.useState("");
  const [nameTouched, setNameTouched] = React.useState(false);
  const [branch, setBranch] = React.useState("");
  const [imageChoice, setImageChoice] = React.useState<ImageChoice>("auto");
  const [pinnedRef, setPinnedRef] = React.useState("");
  const [mountPath, setMountPath] = React.useState(DEFAULT_TARGET);
  const [writable, setWritable] = React.useState(false);
  // "" is the control plane's host; otherwise the id of one of the member's own runners.
  const [runnerId, setRunnerId] = React.useState("");
  const [submitting, setSubmitting] = React.useState(false);

  // Name auto-derives from the source and stops tracking the instant the
  // operator types their own.
  const derived = deriveName(kind, sourceValue);
  React.useEffect(() => {
    if (!nameTouched) setName(derived);
  }, [derived, nameTouched]);

  const localDirShown = kind === "local_dir" && !localDirUnavailable;
  // Only a member binds a folder to their own runner: the server refuses a runner_id from an administrator.
  const askWhere = localDirShown && memberClamped;
  const { runners: myRunners, failed: readFailed } = useMyRunners(askWhere);
  const caps = useMyCapabilities(askWhere);
  // Unknown (not read yet, or the read failed) never takes the options away: only an explicit false does.
  const selfHostOff = caps?.may_self_host_runner === false;
  const folderRunners = React.useMemo(() => (selfHostOff ? [] : (myRunners ?? []).filter(isFolderRunner)), [myRunners, selfHostOff]);
  const pickedRunner = folderRunners.find((r) => r.id === runnerId);
  // A runner that a successful read no longer lists is dropped; a failed read keeps the last list, so the pick stays.
  React.useEffect(() => {
    if (runnerId && myRunners !== null && !readFailed && !pickedRunner) setRunnerId("");
  }, [runnerId, myRunners, readFailed, pickedRunner]);
  // The no-runner line says what to do, so it waits for both answers; a failed read says nothing, not "none".
  const noRunnerLine = selfHostOff
    ? ADD_COMPUTER.SELF_HOST_OFF
    : caps !== null && myRunners !== null && !readFailed && folderRunners.length === 0
      ? FOLDER_RUNNER.NO_RUNNER
      : undefined;

  const sourceRequired = kind !== "ephemeral";
  // No path field renders when local directories are unavailable, so a value typed under another kind is not theirs to send.
  const canSubmit =
    (!sourceRequired || sourceValue.trim().length > 0) &&
    !(kind === "local_dir" && (localDirUnavailable || (!serverFolders && !pickedRunner)));

  const mountPathOrDefault = mountPath.trim() || DEFAULT_TARGET;
  const summaryImage =
    imageChoice === "pinned"
      ? pinnedRef.trim() || "pinned image"
      : WORKSPACE_COPY_EXTRA.ADD_WORKSPACE_IMAGE_AUTO_TITLE;

  const submit = async () => {
    if (!canSubmit || submitting) return;
    setSubmitting(true);
    const effectiveName = name.trim() || fallbackName(existingNames);
    const target = mountPathOrDefault;
    const sourceInput: WorkspaceSourceInput =
      kind === "repo"
        ? { type: "repo", source: sourceValue.trim(), ref: branch.trim() || undefined, target, writable: writable || undefined }
        : kind === "local_dir"
          ? {
              type: "local_dir",
              path: sourceValue.trim(),
              runner_id: pickedRunner?.id,
              target,
              // The writable checkbox unmounts (not resets) for a
              // member-clamped caller — same condition as its render guard
              // below — so a checked box from an earlier repo/ephemeral
              // selection must not ride along into a clamped local_dir submit
              // and 400 against a control the caller can no longer even see.
              // (ValidateUserMount refuses a writable member mount outright
              // unless WARDYN_USER_WRITABLE_ROOTS is set.)
              writable: memberClamped ? undefined : writable || undefined,
            }
          : { type: "ephemeral", target, writable: writable || undefined };
    // "auto" stores nothing — the server/scan decides (workspaceImage()
    // already falls back to the scanned profile honestly); only an explicit
    // pin is worth a wire field.
    const base_image =
      imageChoice === "pinned" && pinnedRef.trim()
        ? ({ kind: "byo" as const, image: pinnedRef.trim() })
        : undefined;
    try {
      const created = await workspacesApi.createWorkspace({
        name: effectiveName,
        sources: [sourceInput],
        ...(base_image ? { base_image } : {}),
      });
      onClose();
      // The server's advisory sentences, verbatim — surfacing them matters for
      // the legacy-scm_hosts grace path (F1), which otherwise admits the host
      // and says nothing. There is no persistent advisory slot in this dialog
      // and it closes on success, so the warning toast is where it can still
      // be read. One per host.
      for (const warning of created.warnings ?? []) toast.warning(warning);
      onCreated(created);
    } catch (e) {
      toast.error("Failed to add workspace", { description: getErrorMessage(e) });
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Add workspace</DialogTitle>
          <DialogDescription>
            {/* F5-F2: this copy must not claim "you can change everything
                later" — a workspace is create-only in this console (no Edit
                path; updateWorkspace has zero production callers). */}
            A workspace is a repo or directory a run can attach.
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-4">
          {/* A k8s control plane runs sandboxes as pods, where a host-directory
              mount is structurally impossible (internal/runner/substrate) — so
              an administrator is not offered Local directory at all rather than
              accepting it and then failing at launch; a member still is, for a
              folder on their own runner. */}
          <RadioCardGroup
            name="aw-source-kind"
            aria-label="Source"
            value={kind}
            onValueChange={(v) => setKind(v as SourceKind)}
            className={cn("gap-2", localDirOffered ? "grid-cols-3" : "grid-cols-2")}
          >
            <RadioOption value="repo" title="Repository" />
            {localDirOffered && (
              <RadioOption
                value="local_dir"
                title={localDirUnavailable ? MEMBER_WORKSPACE.LOCAL_DIR_UNAVAILABLE_OPTION : "Local directory"}
                // Stays selectable (it explains itself below), but reads as unavailable (#2889).
                className={localDirUnavailable ? "border-dashed text-muted-foreground" : undefined}
              />
            )}
            <RadioOption value="ephemeral" title="Empty" />
          </RadioCardGroup>

          {kind === "repo" && (
            <Field
              label="Repository URL"
              htmlFor="aw-source"
              hint={PROVIDERS.ADD_WORKSPACE_REPO_HINT}
            >
              <Input
                id="aw-source"
                value={sourceValue}
                onChange={(e) => setSourceValue(e.target.value)}
                placeholder="acme/payments-service"
              />
            </Field>
          )}
          {/* M3: a member with no configured root sees WHY instead of a path
              field — an admin-configuration gap, not a control that silently
              vanishes. No Input renders here, so canSubmit refuses this kind
              outright; the server's own root-empty fail-closed
              (ValidateUserMountSource) is what stops a stale client from
              racing past this hint. */}
          {kind === "local_dir" && localDirUnavailable && (
            <p className="text-meta leading-snug text-muted-foreground">
              {MEMBER_WORKSPACE.LOCAL_DIR_UNAVAILABLE_BODY}
            </p>
          )}
          {askWhere && (
            <div className="space-y-2">
              <Label id="aw-where-label">{FOLDER_RUNNER.WHERE}</Label>
              <RadioGroup value={pickedRunner?.id ?? SERVER} onValueChange={(v) => setRunnerId(v === SERVER ? "" : v)} className="gap-2" aria-labelledby="aw-where-label" aria-describedby={pickedRunner || noRunnerLine ? "aw-where-note" : undefined}>
                {serverFolders && (
                  <label className="flex items-center gap-2 text-sm">
                    <RadioGroupItem value={SERVER} id="aw-where-server" />
                    {FOLDER_RUNNER.ON_SERVER}
                  </label>
                )}
                {folderRunners.map((r) => (
                  <label key={r.id} className="flex items-center gap-2 text-sm">
                    <RadioGroupItem value={r.id} id={`aw-where-${r.id}`} />
                    {FOLDER_RUNNER.ON_RUNNER(r.name)}
                  </label>
                ))}
              </RadioGroup>
              {pickedRunner && (
                <p id="aw-where-note" className="text-meta leading-snug text-muted-foreground">
                  {FOLDER_RUNNER.HELPER}
                </p>
              )}
              {noRunnerLine && (
                <p id="aw-where-note" className="rounded-lg border border-border bg-surface-2/60 px-3 py-2 text-meta leading-snug text-muted-foreground">
                  {noRunnerLine}
                </p>
              )}
            </div>
          )}
          {localDirShown && (serverFolders || pickedRunner) && (
            <Field
              label={pickedRunner ? FOLDER_RUNNER.PATH_LABEL(pickedRunner.name) : FOLDER_RUNNER.PATH_LABEL_SERVER}
              htmlFor="aw-source"
              hint={
                pickedRunner
                  ? memberClamped && memberLocalDirRoot
                    ? FOLDER_RUNNER.HINT_ROOT(pickedRunner.name, memberLocalDirRoot)
                    : FOLDER_RUNNER.HINT(pickedRunner.name)
                  : memberClamped && memberLocalDirRoot
                    ? MEMBER_WORKSPACE.ROOT_HINT(memberLocalDirRoot)
                    : "Mounted from this machine into the sandbox."
              }
            >
              <Input
                id="aw-source"
                value={sourceValue}
                onChange={(e) => setSourceValue(e.target.value)}
                placeholder="/home/me/projects/payments"
                className="font-mono"
              />
            </Field>
          )}
          {kind === "ephemeral" && (
            <p className="text-meta leading-snug text-muted-foreground">
              An empty scratch directory at <span className="font-mono">{mountPathOrDefault}</span>, discarded when the
              run ends. Use this when the container is the point.
            </p>
          )}

          {/* F5-F5: Branch's value is only ever read on the repo submit arm,
              so offering it for every kind would silently drop what was
              typed for local_dir/ephemeral. Repo-only, and the row wraps to
              one column (Name full-width) when it's gone. */}
          <div className={cn("grid gap-3", kind === "repo" ? "grid-cols-2" : "grid-cols-1")}>
            <Field label="Name" htmlFor="aw-name">
              <Input
                id="aw-name"
                value={name}
                onChange={(e) => {
                  setNameTouched(true);
                  setName(e.target.value);
                }}
                placeholder="workspace-1"
              />
            </Field>
            {kind === "repo" && (
              <Field label="Branch" htmlFor="aw-branch">
                <Input
                  id="aw-branch"
                  value={branch}
                  onChange={(e) => setBranch(e.target.value)}
                  placeholder="default branch"
                />
              </Field>
            )}
          </div>

          <Disclosure summary={`${summaryImage}, ${mountPathOrDefault}`}>
            <div className="space-y-2">
              <RadioCardGroup
                name="aw-image-choice"
                aria-label="Container image"
                value={imageChoice}
                onValueChange={(v) => setImageChoice(v as ImageChoice)}
                className="block space-y-2"
              >
                <RadioOption
                  value="auto"
                  title={WORKSPACE_COPY_EXTRA.ADD_WORKSPACE_IMAGE_AUTO_TITLE}
                  hint={WORKSPACE_COPY_EXTRA.ADD_WORKSPACE_IMAGE_AUTO_HINT}
                />
                <RadioOption
                  value="pinned"
                  title="Pinned image ref"
                  hint="An exact image Wardyn pulls as given — no build."
                />
              </RadioCardGroup>
              {imageChoice === "pinned" && (
                <Input
                  aria-label="Image ref"
                  value={pinnedRef}
                  onChange={(e) => setPinnedRef(e.target.value)}
                  placeholder="ghcr.io/acme/dev@sha256:ab12…"
                  className="font-mono text-xs"
                />
              )}
            </div>

            <Field label="Mount path" htmlFor="aw-mount">
              <Input
                id="aw-mount"
                value={mountPath}
                onChange={(e) => setMountPath(e.target.value)}
                className="font-mono text-xs"
              />
            </Field>

            {/* M3: no wire field exposes a per-member writable-roots grant yet
                (§DECISIONS O3 default is no writable member mounts at all),
                so a member-clamped local_dir mount stays read-only in this
                dialog — the conservative branch until that field exists. */}
            {!(memberClamped && kind === "local_dir") && (
              <label htmlFor="aw-writable" className="flex items-center gap-2 text-xs text-foreground">
                <Checkbox
                  id="aw-writable"
                  checked={writable}
                  onCheckedChange={(v) => setWritable(v === true)}
                />
                Allow writes to this directory
              </label>
            )}
          </Disclosure>
        </div>

        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose}>
            Cancel
          </Button>
          <Button type="button" disabled={!canSubmit || submitting} onClick={() => void submit()}>
            Add workspace
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
