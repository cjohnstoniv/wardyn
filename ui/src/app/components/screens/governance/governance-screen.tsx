/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Governance screen (0.7) — the security admin's acting surface for named,
// assignable ceilings. Its sidebar entry sits between Policies and Permissions
// so the three read as one narrowing sequence: the ceiling for everyone, the
// ceilings assigned over it, then the grants layered inside one (§O Q1).
//
// EVERY user-visible string here comes from a copy module — governance-copy.ts
// (docs/design/governance-prompt.md §7, frozen), plus the subject/preview
// vocabulary already frozen in permissions-copy.ts and people-access-copy.ts
// (§7.1, referenced and never re-frozen). This file adds no copy of its own, so
// the shipped wording cannot drift from the reviewed mock
// (docs/design/governance-mock/index.html).
//
// Three structural rules, not styling:
//
//  1. ONE `default` button on the screen at any moment (CONSOLE-RULES §6).
//     Assign at rest; Save profile while the editor is open (the add form
//     collapses and takes its teal with it); New profile when there are no
//     profiles at all and the empty state carries the action that fills it.
//  2. DELETE IS TWO DIFFERENT REFUSALS. The list already knows the assignment
//     count, so at count > 0 the dialog opens PRE-FILLED with the restriction
//     and its confirm disabled — no attempt to make. The server's 409 stays
//     authoritative for the race that count cannot see, and that path is
//     COUNT-FREE: the client believed the count was zero, and the shipped 409
//     carries no n.
//  3. THE SERVER COMPOSES ITS OWN PROSE. The omission warnings and the
//     grant-bound refusal render verbatim, in response order, under the
//     console's frozen heading — never re-worded, never joined into a sentence.
import * as React from "react";
import { AlertTriangle, Loader2, ShieldCheck } from "lucide-react";
import { Link, useSearchParams } from "react-router-dom";
import { HttpError, PendingChangeError } from "../../../lib/api/core";
import { governance as api, type GovernanceChangeList, type GovernanceUnit, type GovernanceSnapshot } from "../../../lib/api/governance";
import type { GovernanceChange, RunPolicySpec } from "../../../lib/types";
import { DEFAULT_GOVERNANCE_UNIT_ID } from "../../../lib/types/governance";
import { absoluteTime, getErrorMessage, relativeTime } from "../../../lib/format";
import { APPROVALS_NEEDED } from "../../../lib/approvals-needed-copy";
import { BASELINE, CHANGES, DELIVERY, GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { ACCESS_STATE, PEOPLE } from "../../../lib/people-access-copy";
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
import { composerHref, useAssistantDoor } from "../../../lib/composer-url";
import { Button } from "../../ui/button";
import { AssistantAvailability } from "../../wardyn/assistant-availability";
import { ASSISTANT as ASSISTANT_COPY } from "../../wardyn/copy/assistant";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../ui/table";
import { PageTabs, pageTabPanelProps } from "../../wardyn/page-tabs";
import { Mono } from "../../wardyn/code-block";
import { useSecurityOperator, useUnitAdminOf } from "../../wardyn/operator-context";
import { PageHeader } from "../../wardyn/page-header";
import { PageContainer } from "../../wardyn/page-container";
import { HowItWorks } from "../../wardyn/how-it-works";
import { SafetyMeter } from "../../wardyn/safety-meter";
import { EmptyState, TableSkeleton, loadFailStatus, type ScreenStatus } from "../../wardyn/states";
import { SECURITY_ONLY_REASON } from "../../wardyn/copy";
import { ApprovalsNeededTab } from "./approvals-needed";
import { AssignmentsBlock } from "./assignments";
import { ChangesTab } from "./changes";
import { EgressBaselineTab } from "./egress-baseline";
import { EnvelopeCard, EnvelopeChip } from "./envelope-card";
import { Note, question, withMono } from "./display";
import { profileLimitsContent } from "./limit-chips";
import { BaseChip, childrenOf } from "./profile-overlay";
import { ProfileEditor } from "./profile-editor";
import { RunnerCredentials } from "./runner-credentials";
import { SubmittedNote } from "./submitted-note";
import { Notice } from "../../wardyn/notice";

const EMPTY: GovernanceSnapshot = { profiles: [], assignments: [] };

export function GovernanceScreen() {
  // The SECURITY tier, not the super-admin one: authoring profiles is what the
  // securityOps route group gates server-side, and this mirrors that predicate
  // exactly. UX only — the middleware is what refuses a write.
  const securityOperator = useSecurityOperator();
  // A unit admin opens a profile to read it; the editor stays disabled for them (securityOperator below).
  const unitAdmin = useUnitAdminOf().length > 0;
  const [snap, setSnap] = React.useState<GovernanceSnapshot>(EMPTY);
  // The Default unit's effective ceiling, kept before the list hides Default: the editor's deployment base.
  const [deploymentCeiling, setDeploymentCeiling] = React.useState<RunPolicySpec | undefined>(undefined);
  // X3-F5: FORBIDDEN is its own arm — /governance is a securityOps route hidden
  // from a member's nav, so the 403 that answers a URL-typed visit is a verdict
  // on their tier, not a control plane to retry.
  const [status, setStatus] = React.useState<ScreenStatus>("loading");
  // null = closed; {profile: null} = a new profile; {profile: p} = editing p.
  const [editing, setEditing] = React.useState<{ profile: GovernanceUnit | null } | null>(null);
  const [toDelete, setToDelete] = React.useState<GovernanceUnit | null>(null);
  const [deleteError, setDeleteError] = React.useState<{ title?: string; message: string } | null>(null);
  const [omission, setOmission] = React.useState<string[]>([]);
  const [busy, setBusy] = React.useState(false);
  // The pending changes behind the Changes tab. Read with the snapshot so the tab can say how many wait,
  // and kept apart from it: a list that cannot be read never hides the profiles.
  const [changes, setChanges] = React.useState<GovernanceChangeList>([]);
  const [changesError, setChangesError] = React.useState<string | null>(null);
  // A profile write the server held for a second person (202): the note stands until the next write.
  const [submitted, setSubmitted] = React.useState<GovernanceChange | null>(null);
  const [searchParams, setSearchParams] = useSearchParams();
  // The Draft with AI door: a link only when the assistant is ready and the organisation does not keep profiles from it.
  const door = useAssistantDoor("compose");
  // Runner credentials, Baseline hosts and Approvals needed are the security operators' tabs: anyone else is on
  // Profiles, whatever the URL says.
  const asked = searchParams.get("tab");
  const tab: "profiles" | "runner-credentials" | "egress-baseline" | "approvals-needed" | "changes" =
    asked === "changes"
      ? "changes"
      : (asked === "runner-credentials" || asked === "egress-baseline" || asked === "approvals-needed") && securityOperator
        ? asked
        : "profiles";
  // Mounted on first visit and then kept, hidden, so an edit in progress survives a look at another tab.
  const [deliveryVisited, setDeliveryVisited] = React.useState(false);
  if (tab === "runner-credentials" && !deliveryVisited) setDeliveryVisited(true);
  const [baselineVisited, setBaselineVisited] = React.useState(false);
  if (tab === "egress-baseline" && !baselineVisited) setBaselineVisited(true);
  const [approvalsVisited, setApprovalsVisited] = React.useState(false);
  if (tab === "approvals-needed" && !approvalsVisited) setApprovalsVisited(true);

  // ponytail: no setStatus("loading") here. `load` is also the post-write
  // refresh, and flipping back to loading would unmount the add form under
  // whoever just typed in it — the skeleton belongs to the FIRST read, which is
  // what the initial state already says.
  // Resolves once the snapshot read has landed or failed, for a caller that waits on it.
  const read = React.useCallback(() => {
    const snapshot = api
      .getGovernance()
      .then((s) => {
        // The console hides the Default unit until the tree screen lands: it is the deployment root, not a
        // profile. A unit based on it reads as based on the deployment (no parent), as before the tree; the
        // names keep Default for a membership that points at it.
        // A unit admin's read leaves Default out and carries its walls as the parent of a subtree hung from it.
        setDeploymentCeiling(
          (s.profiles.find((p) => p.id === DEFAULT_GOVERNANCE_UNIT_ID)?.effective ??
            s.parent_walls?.find((w) => w.parent_id === DEFAULT_GOVERNANCE_UNIT_ID)?.effective)?.ceiling,
        );
        setSnap({
          ...s,
          profiles: s.profiles
            .filter((p) => p.id !== DEFAULT_GOVERNANCE_UNIT_ID)
            .map((p) => (p.parent_id === DEFAULT_GOVERNANCE_UNIT_ID ? { ...p, parent_id: undefined } : p)),
          unit_names: { ...s.unit_names, ...Object.fromEntries(s.profiles.map((p) => [p.id, p.name])) },
        });
        setStatus("ready");
      })
      .catch((e) => setStatus(loadFailStatus(e)));
    api
      .listChanges()
      .then((c) => {
        setChanges(c);
        setChangesError(null);
      })
      .catch((e) => setChangesError(getErrorMessage(e)));
    return snapshot;
  }, []);
  const load = React.useCallback(() => void read(), [read]);
  React.useEffect(load, [load]);
  // A link to one profile (the run page's allowed-models card) opens its editor once the profiles are read.
  const askedProfile = searchParams.get("profile");
  React.useEffect(() => {
    if (status !== "ready" || !askedProfile) return;
    const profile = snap.profiles.find((p) => p.id === askedProfile);
    if (profile) {
      setOmission([]);
      setSubmitted(null);
      setEditing({ profile });
    }
    setSearchParams(
      (sp) => {
        sp.delete("profile");
        return sp;
      },
      { replace: true },
    );
  }, [status, askedProfile, snap.profiles, setSearchParams]);

  const assignedCount = React.useCallback(
    (p: GovernanceUnit) => snap.assignments.filter((a) => a.unit_id === p.id).length,
    [snap.assignments],
  );

  const openEditor = (profile: GovernanceUnit | null) => {
    setOmission([]);
    setSubmitted(null);
    setEditing({ profile });
  };

  const openDelete = (p: GovernanceUnit) => {
    setDeleteError(null);
    setSubmitted(null);
    setToDelete(p);
  };

  const del = async (p: GovernanceUnit) => {
    setBusy(true);
    try {
      await api.deleteProfile(p.id);
      setToDelete(null);
      load();
    } catch (e) {
      if (e instanceof PendingChangeError) {
        // Held for a second person: the profile is still there.
        setToDelete(null);
        setSubmitted(e.change);
        load();
        return;
      }
      // The 409 is the ON DELETE RESTRICT refusal, and it is the authority on
      // the race: another admin assigned this profile since the list was read.
      setDeleteError(
        e instanceof HttpError && e.status === 409
          ? {
              title: childrenOf(p.id, snap.profiles).length > 0 ? GOV.REFUSED_HAS_CHILDREN : GOV.DELETE_RESTRICT_TITLE,
              message: e.message,
            }
          : { message: getErrorMessage(e) },
      );
      // The 409 says the list this row was read from is stale (Not assigned, the count): re-read it, as the
      // drives delete does, or every later Delete re-opens the same doomed confirm.
      if (e instanceof HttpError && e.status === 409) load();
    } finally {
      setBusy(false);
    }
  };

  const editorOpen = editing !== null;
  const noProfiles = status === "ready" && snap.profiles.length === 0;
  // The screen's single `default` button, derived in one place so two can never
  // co-occur (CONSOLE-RULES §6, prompt §4).
  const teal: "save" | "new" | "assign" = editorOpen ? "save" : noProfiles ? "new" : "assign";

  // The unit being viewed is the profile in the editor. With none open there is no door: a new profile is made in today's
  // editor, since the assistant's checks need a unit to judge the draft against.
  const unitKind = "governance_unit";
  const keptAway = door?.state === "ready" && !!door.never_sent_kinds?.includes(unitKind);
  const doorOpen = door?.state === "ready" && !keptAway;
  const draftWithAi = doorOpen ? (
    editing?.profile ? (
      <Button asChild variant="outline">
        <Link to={composerHref({ kind: "unit", id: editing.profile.id })}>{ASSISTANT_COPY.DRAFT_WITH_AI}</Link>
      </Button>
    ) : null
  ) : (
    <Button type="button" variant="outline" disabled>
      {ASSISTANT_COPY.DRAFT_WITH_AI}
    </Button>
  );
  const doorLine = keptAway ? (
    <AssistantAvailability state="kind_never_sent" kindLabel={CHANGES.KIND[unitKind]} />
  ) : door && door.state !== "ready" ? (
    <AssistantAvailability state={door.state} providerId={door.provider_id} providerName={door.provider_name} />
  ) : null;

  const deleteCount = toDelete ? assignedCount(toDelete) : 0;
  // Profiles composed on the one being deleted: the server refuses the delete (it would widen them
  // back to the deployment ceiling), so the dialog opens pre-filled and the confirm is disabled.
  const deleteChildren = toDelete ? childrenOf(toDelete.id, snap.profiles) : [];
  const [deleteHead, deleteBody] = question(toDelete ? GOV.DELETE_CONFIRM(toDelete.name) : "");

  return (
    <PageContainer width="list">
      <PageHeader title={GOV.TITLE} description={GOV.LEAD} />
      <HowItWorks id="governance" title={GOV.HOW_TITLE} className="-mt-2 mb-4">
        <p>{GOV.HOW_BODY}</p>
      </HowItWorks>

      {status !== "forbidden" && status !== "error" && (
        <PageTabs
          className="mt-6"
          idPrefix="governance"
          value={tab}
          onValueChange={(v) => setSearchParams(v === "profiles" ? {} : { tab: v }, { replace: true })}
          tabs={[
            { value: "profiles", label: GOV.PROFILES_TITLE },
            ...(securityOperator
              ? [
                  { value: "runner-credentials", label: DELIVERY.TAB },
                  { value: "egress-baseline", label: BASELINE.TAB },
                  { value: "approvals-needed", label: APPROVALS_NEEDED.TITLE },
                ]
              : []),
            { value: "changes", label: changes.length === 0 ? CHANGES.TAB : changes.truncated ? CHANGES.TAB_COUNT_CUT(changes.length) : CHANGES.TAB_COUNT(changes.length) },
          ]}
        />
      )}

      {/* One panel for whichever tab is selected; the sections below stay as they were, so the editors keep their state. */}
      <div {...(status !== "forbidden" && status !== "error" ? pageTabPanelProps("governance", tab) : {})}>
      {status !== "forbidden" && status !== "error" && deliveryVisited && securityOperator && (
        <div hidden={tab !== "runner-credentials"}>
          <RunnerCredentials onSubmitted={load} />
        </div>
      )}

      {status !== "forbidden" && status !== "error" && baselineVisited && securityOperator && (
        <div hidden={tab !== "egress-baseline"}>
          <EgressBaselineTab onSubmitted={load} />
        </div>
      )}

      {status !== "forbidden" && status !== "error" && approvalsVisited && securityOperator && (
        <div hidden={tab !== "approvals-needed"}>
          <ApprovalsNeededTab onSubmitted={load} />
        </div>
      )}

      {status !== "forbidden" && status !== "error" && tab === "changes" && (
        <ChangesTab changes={changes} loadError={changesError} onChanged={load} />
      )}

      {status === "forbidden" ? (
        <p className="mt-6 text-sm text-muted-foreground">{SECURITY_ONLY_REASON}</p>
      ) : status === "error" ? (
        <section className="mt-6 overflow-hidden rounded-xl border border-border bg-card">
          {/* Distinct from empty, and it says so: the profiles already assigned
              keep binding every run — this list just cannot show them. */}
          <EmptyState
            icon={AlertTriangle}
            title={GOV.FETCH_FAILED_TITLE}
            description={GOV.FETCH_FAILED_BODY}
            action={
              <Button variant="outline" size="sm" onClick={load}>
                {ACCESS_STATE.FETCH_FAILED_RETRY}
              </Button>
            }
          />
        </section>
      ) : (
        // Hidden, never unmounted, on the Changes tab: an open editor keeps what was typed in it.
        <div hidden={tab !== "profiles"}>
          <section className="mt-6 overflow-clip rounded-xl border border-border bg-card">
            <div className="flex flex-wrap items-start justify-between gap-3 px-6 pt-5">
              <div>
                <h2 className="text-sm font-medium text-foreground">{GOV.PROFILES_TITLE}</h2>
                <p className="mt-1 max-w-[82ch] text-body text-muted-foreground">{GOV.PROFILES_LEAD}</p>
              </div>
              {/* With no profiles the empty state carries this action instead,
                  so the screen never offers two New profile buttons — and this
                  one is never the teal, because a list with rows in it always
                  has an Assign or a Save profile that is. */}
              <div className="flex flex-col items-end gap-1.5">
                <div className="flex flex-wrap items-center justify-end gap-2">
                  {draftWithAi}
                  {!noProfiles && (
                    <Button
                      variant="outline"
                      disabled={!securityOperator || editorOpen}
                      onClick={() => openEditor(null)}
                    >
                      {GOV.NEW_CTA}
                    </Button>
                  )}
                </div>
                {doorLine}
              </div>
            </div>

            {/* Q6's adopted variant: the server's omission list, rendered after
                a save or a held write, verbatim and in response order — never
                blocking, because narrowing by omission IS what a profile is
                for. Each warning is its own item; they are never joined. */}
            {omission.length > 0 && (
              <div className="px-6">
                <Note tone="amber">
                  <b className="font-semibold">{GOV.OMISSION_TITLE}</b>
                  {omission.map((w) => (
                    <Mono key={w} className="text-inherit">
                      {w}
                    </Mono>
                  ))}
                </Note>
              </div>
            )}

            {submitted && (
              <div className="px-6">
                <SubmittedNote change={submitted} />
              </div>
            )}

            {/* #3052: with no profiles, the empty state shows only while the editor is closed; an open
                New profile editor takes its place right under the card's title and lead. Cancel brings it back. */}
            {!(noProfiles && editorOpen) && (
            <div className="mt-4">
              {status === "loading" ? (
                <TableSkeleton rows={3} cols={6} />
              ) : noProfiles ? (
                <EmptyState
                  size="compact"
                  icon={ShieldCheck}
                  title={GOV.EMPTY_TITLE}
                  // withMono, like every other governance surface that renders
                  // a frozen literal: WARDYN_DEFAULT_POLICY is an env var, and
                  // §7's backtick-mono rule says it looks like one EVERYWHERE
                  // it appears, not only where the container happened to
                  // accept a node.
                  description={withMono(GOV.EMPTY_BODY)}
                  action={
                    <Button
                      variant={teal === "new" ? "default" : "outline"}
                      disabled={!securityOperator || editorOpen}
                      onClick={() => openEditor(null)}
                    >
                      {GOV.NEW_CTA}
                    </Button>
                  }
                />
              ) : (
                <Table>
                  <TableHeader>
                    <TableRow className="hover:bg-transparent">
                      <TableHead>{GOV.COL_NAME}</TableHead>
                      <TableHead>{GOV.COL_ASSIGNED}</TableHead>
                      <TableHead>{GOV.COL_LIMITS}</TableHead>
                      <TableHead>{GOV.COL_GRADE}</TableHead>
                      <TableHead>{GOV.COL_UPDATED}</TableHead>
                      <TableHead className="w-[140px]">
                        <span className="sr-only">Actions</span>
                      </TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {snap.profiles.map((p) => {
                      const n = assignedCount(p);
                      return (
                        <TableRow key={p.id}>
                          {/* A profile name is a human-chosen label, never mono. */}
                          <TableCell className="font-medium">
                            {p.name}
                            <div className="flex flex-wrap gap-x-1.5">
                              <BaseChip profile={p} profiles={snap.profiles} />
                              <EnvelopeChip
                                profile={p}
                                profiles={snap.profiles}
                                envelopes={snap.envelopes ?? []}
                                unitNames={snap.unit_names}
                              />
                            </div>
                          </TableCell>
                          <TableCell>{n === 0 ? GOV.ASSIGNED_NONE : GOV.ASSIGNED_COUNT(n)}</TableCell>
                          <TableCell>
                            <span className="flex flex-wrap items-center gap-1.5">
                              {/* "None" is limitsBoundNothing's call on the effective limits: every limit, not one list. */}
                              {profileLimitsContent(p)}
                            </span>
                          </TableCell>
                          <TableCell>
                            {/* The shipped meter and its own vocabulary — the
                                grade is semantic, not metal, and nothing here
                                recolours it.
                                ponytail: one debounced POST /policies/grade per
                                row. Profile lists are short; batch it if a
                                deployment ever makes that false. */}
                            <SafetyMeter spec={p.effective?.ceiling ?? p.ceiling} />
                          </TableCell>
                          <TableCell className="whitespace-nowrap text-muted-foreground" title={absoluteTime(p.updated_at)}>
                            {relativeTime(p.updated_at)}
                          </TableCell>
                          <TableCell>
                            <div className="flex justify-end gap-1">
                              <Button
                                variant="outline"
                                size="sm"
                                disabled={(!securityOperator && !unitAdmin) || editorOpen}
                                onClick={() => openEditor(p)}
                                aria-label={`${GOV.EDIT} ${p.name}`}
                              >
                                {GOV.EDIT}
                              </Button>
                              <Button
                                variant="ghost"
                                size="sm"
                                disabled={!securityOperator || editorOpen}
                                onClick={() => openDelete(p)}
                                aria-label={`${GOV.DELETE} ${p.name}`}
                              >
                                {GOV.DELETE}
                              </Button>
                            </div>
                          </TableCell>
                        </TableRow>
                      );
                    })}
                  </TableBody>
                </Table>
              )}
            </div>
            )}

            {/* Opens IN PLACE, under the list it edits — not a dialog. The add
                form below collapses for exactly this span. */}
            {editing && (
              <ProfileEditor
                key={editing.profile?.id ?? ""}
                profile={editing.profile}
                profiles={snap.profiles}
                deploymentCeiling={deploymentCeiling}
                parentWalls={snap.parent_walls?.find((w) => w.unit_id === editing.profile?.id)?.effective}
                disabled={!securityOperator}
                deciders={snap.deciders}
                decidersSupported={snap.envelopes !== undefined}
                unitNames={snap.unit_names}
                onDecidersChanged={read}
                onCancel={() => setEditing(null)}
                onSaved={(warnings) => {
                  setEditing(null);
                  setOmission(warnings);
                  setSubmitted(null);
                  load();
                }}
                onSubmitted={(notes, change) => {
                  setEditing(null);
                  setOmission(notes);
                  setSubmitted(change);
                  load();
                }}
              />
            )}
          </section>

          {/* Only once the read has landed: "No assignments yet" over an
              unloaded snapshot is a confident empty state that is a false
              claim (CONSOLE-RULES §10). The profiles card above holds the
              skeleton for both. */}
          {status === "ready" && snap.envelopes !== undefined && (
            <EnvelopeCard snapshot={snap} securityOperator={securityOperator} onChanged={load} />
          )}
          {status === "ready" && (
            <AssignmentsBlock
              snapshot={snap}
              disabled={!securityOperator}
              collapsed={editorOpen}
              onChanged={load}
            />
          )}
        </div>
      )}

      <AlertDialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{deleteHead}</AlertDialogTitle>
            {/* ONE Description per dialog — it is what Radix points
                aria-describedby at, so the note styling travels to it rather
                than wrapping it in a div a <p> may not contain. */}
            {deleteCount > 0 ? (
              // PRE-FILLED from the count the list already shows: there is
              // nothing to attempt, so the confirm below is disabled rather
              // than left to fail. This is the ONE path that names a count —
              // the count is knowable only here.
              <AlertDialogDescription asChild>
                <Notice tone="danger" compact className="mt-2 max-w-[82ch]">
                  <div className="flex flex-col gap-1">
                    <b className="font-semibold">{GOV.DELETE_RESTRICT_TITLE}</b>
                    <span>{GOV.DELETE_RESTRICT_BODY(toDelete?.name ?? "", deleteCount)}</span>
                  </div>
                </Notice>
              </AlertDialogDescription>
            ) : (
              <AlertDialogDescription>{deleteBody}</AlertDialogDescription>
            )}
          </AlertDialogHeader>
          {deleteChildren.length > 0 && (
            <Note tone="red">
              <b className="font-semibold">{GOV.REFUSED_HAS_CHILDREN}</b>
              <span>{deleteChildren.map((c) => c.name).join(", ")}</span>
            </Note>
          )}
          {/* The race, post-attempt: count-free, the server's own message. */}
          {deleteError && (
            <Note tone="red" role="alert">
              {deleteError.title && <b className="font-semibold">{deleteError.title}</b>}
              <Mono className="text-inherit">{deleteError.message}</Mono>
            </Note>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel>{PEOPLE.CANCEL}</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              disabled={deleteCount > 0 || deleteChildren.length > 0 || busy}
              onClick={(e) => {
                e.preventDefault();
                if (toDelete) void del(toDelete);
              }}
            >
              {busy ? <Loader2 className="size-4 animate-spin" /> : null}
              {GOV.DELETE}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      </div>
    </PageContainer>
  );
}
