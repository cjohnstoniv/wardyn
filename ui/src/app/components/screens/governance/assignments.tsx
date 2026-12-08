/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The assignments block — who runs under which profile, the form that binds
// one, and the resolved-profile preview (governance-mock states 1, 5, 10, 11).
//
// Three things here are load-bearing rather than styling:
//
//  1. The add form COLLAPSES to its disabled ADD_TITLE summary row while the
//     profile editor above is open (`collapsed`), taking its teal Assign with
//     it — one `default` button on the screen at any moment (CONSOLE-RULES §6)
//     without inventing a modal. A disabled state on a form already on the
//     page, which is §7's "a busy control is disabled, not removed".
//  2. EFFECT_NOTE and SIGNIN_NOTE render TOGETHER: they are two halves of one
//     fact with different subjects (an assignment binds at the next RUN; a
//     person's group membership is re-read at their next SIGN-IN), and without
//     the second, assigning to a group and watching nothing happen for an
//     already-signed-in member looks like a broken write.
//  3. The preview resolves CLAIMS, never a person — Wardyn keeps no
//     server-side session row, so no admin request can read a live member's
//     groups (§O Q2: forced, not chosen).
//
// Every product string comes from the copy modules. This file adds none.
import * as React from "react";
import { Loader2, Users } from "lucide-react";
import { toast } from "../../../lib/account-toasts";
import { PendingChangeError } from "../../../lib/api/core";
import {
  governance as api,
  previewClaims,
  type GovernanceMembership,
  type GovernancePreview,
  type GovernanceUnit,
  type GovernanceSnapshot,
} from "../../../lib/api/governance";
import { absoluteTime, getErrorMessage, relativeTime } from "../../../lib/format";
import { GOVERNANCE as GOV } from "../../../lib/governance-copy";
import { PEOPLE, PREVIEW } from "../../../lib/people-access-copy";
import { PERM } from "../../../lib/permissions-copy";
import type { CapabilitySubjectType, GovernanceChange } from "../../../lib/types";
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
import { Button, buttonVariants } from "../../ui/button";
import { INLINE_ACTIONS } from "../../wardyn/form-actions";
import { Input } from "../../ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../../ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../ui/table";
import { Textarea } from "../../ui/textarea";
import { useUserTypeName } from "../../../lib/use-user-types";
import { DirectoryCombobox } from "../../wardyn/directory-combobox";
import { Field } from "../../wardyn/form-primitives";
import { HowItWorks } from "../../wardyn/how-it-works";
import { PreviewUserTypeField, usePreviewUserTypes } from "../../wardyn/preview-user-type-field";
import { USER_TYPE_STANDARD } from "../../../lib/types/user-types";
import { Chip } from "../../wardyn/primitives";
import { EmptyState } from "../../wardyn/states";
import {
  SUBJECTS,
  SUBJECT_LABEL,
  UserTypeSubjectSelect,
  subjectText,
  SubjectName,
  type PickableSubjectType,
} from "../permissions";
import { Segmented } from "../../wardyn/segmented";
import { Note, question } from "./display";
import { SubmittedNote } from "./submitted-note";

// What PREVIEW_RESULT's {matched} says — the matching row named in the table's
// own vocabulary (§7.3).
const MATCHED_LABEL: Record<CapabilitySubjectType, string> = {
  user: GOV.MATCHED_USER,
  group: GOV.MATCHED_GROUP,
  user_type: GOV.MATCHED_USER_TYPE,
  all: GOV.MATCHED_ALL,
};

export function AssignmentsBlock({
  snapshot,
  disabled,
  collapsed,
  onChanged,
}: {
  snapshot: GovernanceSnapshot;
  disabled: boolean;
  /** The profile editor is open: the add form collapses for exactly that span. */
  collapsed: boolean;
  onChanged: () => void;
}) {
  const [toRemove, setToRemove] = React.useState<GovernanceMembership | null>(null);
  const [busy, setBusy] = React.useState(false);
  // A write the server held for a second person (202): nothing changed, and the note says so.
  const [submitted, setSubmitted] = React.useState<GovernanceChange | null>(null);
  const held = (change: GovernanceChange) => {
    setSubmitted(change);
    onChanged();
  };
  const profileName = (id: string) => snapshot.unit_names?.[id] ?? snapshot.profiles.find((p) => p.id === id)?.name ?? id;
  const typeName = useUserTypeName();

  const remove = async (a: GovernanceMembership) => {
    setBusy(true);
    try {
      await api.deleteAssignment(a.id);
      setToRemove(null);
      setSubmitted(null);
      onChanged();
    } catch (e) {
      if (e instanceof PendingChangeError) {
        setToRemove(null);
        held(e.change);
        return;
      }
      toast.error(PERM.REMOVE, { description: getErrorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const confirm = toRemove ? GOV.UNASSIGN_CONFIRM(subjectText(toRemove, typeName), profileName(toRemove.unit_id)) : "";
  const [confirmHead, confirmBody] = question(confirm);

  return (
    <>
      <section className="mt-6 overflow-hidden rounded-xl border border-border bg-card">
        <div className="px-6 pt-5">
          <h2 className="text-sm font-medium text-foreground">{GOV.ASSIGN_TITLE}</h2>
          {snapshot.assignments.length > 0 && <p className="mt-1 text-body text-muted-foreground">{GOV.ASSIGN_LEAD}</p>}
          {submitted && <SubmittedNote change={submitted} />}
        </div>
        <div className="mt-4">
          {snapshot.assignments.length === 0 ? (
            <EmptyState size="compact" icon={Users} title={GOV.EMPTY_ASSIGN_TITLE} description={GOV.EMPTY_ASSIGN_BODY} />
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>{PERM.COL_WHO}</TableHead>
                  <TableHead>{GOV.COL_PROFILE}</TableHead>
                  <TableHead>{GOV.COL_PRIORITY}</TableHead>
                  <TableHead>{PERM.COL_ADDED}</TableHead>
                  <TableHead className="w-[90px]">
                    <span className="sr-only">Actions</span>
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {snapshot.assignments.map((a) => (
                  <TableRow key={a.id}>
                    <TableCell>
                      <span className="flex flex-wrap items-center gap-2">
                        {/* Neutral, always: an assignment has no effect column,
                            so the /permissions amber-allow / red-deny law does
                            not reach it. */}
                        <Chip tone="neutral">{SUBJECT_LABEL[a.subject_type] ?? a.subject_type}</Chip>
                        <SubjectName g={a} typeName={typeName} />
                      </span>
                    </TableCell>
                    <TableCell>{profileName(a.unit_id)}</TableCell>
                    {/* Priority is meaningful only inside the group tier. */}
                    <TableCell>{a.subject_type === "group" ? a.priority : GOV.PRIORITY_NA}</TableCell>
                    <TableCell className="whitespace-nowrap text-muted-foreground" title={absoluteTime(a.created_at)}>
                      {relativeTime(a.created_at)}
                    </TableCell>
                    <TableCell>
                      {/* outline, never destructive: unassigning is reversible. */}
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={disabled}
                        onClick={() => setToRemove(a)}
                        aria-label={`${PERM.REMOVE} ${subjectText(a, typeName)}`}
                      >
                        {PERM.REMOVE}
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </div>

        {collapsed ? (
          <div
            data-testid="governance-add-assignment-collapsed"
            className="mt-4 flex items-center justify-between gap-3 border-t border-border bg-surface-2 px-6 py-4 opacity-60"
          >
            <h3 className="text-sm font-medium text-foreground">{GOV.ADD_TITLE}</h3>
            <Button variant="outline" disabled>
              {GOV.ADD_CTA}
            </Button>
          </div>
        ) : (
          <AddAssignmentForm
            profiles={snapshot.profiles}
            disabled={disabled}
            teal={snapshot.profiles.length > 0}
            onAdded={() => {
              setSubmitted(null);
              onChanged();
            }}
            onSubmitted={held}
          />
        )}

        <HowItWorks id="governance-assignments" title={GOV.COMBINE_TITLE} className="border-t border-border px-6 py-3">
          <p>{GOV.PRECEDENCE}</p>
          {/* Two halves of one fact — see this file's header. */}
          <p>{GOV.EFFECT_NOTE}</p>
          <p>{GOV.SIGNIN_NOTE}</p>
        </HowItWorks>
      </section>

      <ResolvedPreview snapshot={snapshot} />

      <AlertDialog open={!!toRemove} onOpenChange={(o) => !o && setToRemove(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{confirmHead}</AlertDialogTitle>
            <AlertDialogDescription>{confirmBody}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{PEOPLE.CANCEL}</AlertDialogCancel>
            <AlertDialogAction
              className={buttonVariants({ variant: "outline" })}
              disabled={busy}
              onClick={(e) => {
                e.preventDefault();
                if (toRemove) void remove(toRemove);
              }}
            >
              {busy ? <Loader2 className="size-4 animate-spin" /> : null}
              {PERM.REMOVE}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}

// The add form. Its Assign is the screen's `default` button at rest — unless
// there is no profile to assign yet, in which case the empty state's New
// profile carries the teal instead (`teal`).
function AddAssignmentForm({
  profiles,
  disabled,
  teal,
  onAdded,
  onSubmitted,
}: {
  profiles: GovernanceUnit[];
  disabled: boolean;
  teal: boolean;
  onAdded: () => void;
  onSubmitted: (change: GovernanceChange) => void;
}) {
  const [subjectType, setSubjectType] = React.useState<PickableSubjectType>("group");
  const [subject, setSubject] = React.useState("");
  const [profileID, setProfileID] = React.useState("");
  const [priority, setPriority] = React.useState("0");
  const [saving, setSaving] = React.useState(false);

  const whoHint = SUBJECTS.find((s) => s.value === subjectType)?.hint ?? "";
  const ready = !!profileID && (subjectType === "all" || !!subject.trim());

  const submit = async () => {
    setSaving(true);
    try {
      await api.upsertAssignment({
        subject_type: subjectType,
        subject: subjectType === "all" ? "" : subject.trim(),
        unit_id: profileID,
        priority: Number(priority) || 0,
      });
      setSubject("");
      onAdded();
    } catch (e) {
      if (e instanceof PendingChangeError) {
        setSubject("");
        onSubmitted(e.change);
        return;
      }
      toast.error(GOV.ADD_TITLE, { description: getErrorMessage(e) });
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="mt-4 border-t border-border px-6 py-5">
      <h3 className="text-sm font-medium text-foreground">{GOV.ADD_TITLE}</h3>

      <div className="mt-4 grid gap-4 md:grid-cols-2 xl:grid-cols-[auto_1fr_1fr]">
        <Field label={PERM.FIELD_WHO} hint={whoHint}>
          <div className="space-y-2">
            <Segmented
              value={subjectType}
              onChange={(v) => {
                // A typed subject is no type id, and the reverse — see
                // permissions.tsx's AddGrantForm.
                if ((v === "user_type") !== (subjectType === "user_type")) setSubject("");
                setSubjectType(v);
              }}
              disabled={disabled || saving}
              options={SUBJECTS.map((s) => ({ value: s.value, label: s.label }))}
            />
            {/* Free text with suggestions ON TOP, never instead of: the kind
                the segmented control already names is the kind the search asks
                for, and with no directory configured this is the same plain
                input it has always been (§I). A user type is the one kind
                this is NOT true for (permissions.tsx's UserTypeSubjectSelect
                doc comment) — it is a bounded, admin-authored set, so it gets
                a closed picker instead. */}
            {subjectType === "user_type" ? (
              <UserTypeSubjectSelect value={subject} onChange={setSubject} disabled={disabled || saving} />
            ) : (
              subjectType !== "all" && (
                <DirectoryCombobox
                  label={PERM.FIELD_WHO}
                  value={subject}
                  onChange={setSubject}
                  kind={subjectType}
                  disabled={disabled || saving}
                />
              )
            )}
          </div>
        </Field>

        <Field label={GOV.FIELD_PROFILE} htmlFor="governance-assignment-profile">
          <Select value={profileID} onValueChange={setProfileID} disabled={disabled || saving || profiles.length === 0}>
            <SelectTrigger id="governance-assignment-profile">
              <SelectValue placeholder={GOV.PROFILE_PLACEHOLDER} />
            </SelectTrigger>
            <SelectContent>
              {profiles.map((p) => (
                <SelectItem key={p.id} value={p.id}>
                  {p.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </Field>

        {/* A number the API takes and the audit row records — never a drag
            surface, which would silently rewrite priorities on rows nobody
            touched and cannot express a deliberate tie (§O Q4). */}
        <Field label={GOV.FIELD_PRIORITY} htmlFor="governance-assignment-priority" hint={GOV.PRIORITY_HINT}>
          <Input
            id="governance-assignment-priority"
            type="number"
            value={priority}
            onChange={(e) => setPriority(e.target.value)}
            disabled={disabled || saving}
            className="font-mono"
          />
        </Field>
      </div>

      <div className={`mt-4 ${INLINE_ACTIONS}`}>
        <Button variant={teal ? "default" : "outline"} onClick={submit} disabled={disabled || saving || !ready}>
          {saving ? <Loader2 className="size-4 animate-spin" /> : null}
          {GOV.ADD_CTA}
        </Button>
      </div>
    </div>
  );
}

// The resolved preview: a claims dry run, saving nothing.
//
// It asks the SERVER (POST /governance/check), which runs
// Store.ResolveGovernanceUnit — the same call every real run makes. So the
// answer is against the server's current rows rather than whatever this screen
// loaded minutes ago, AND it is produced by the one implementation of the
// precedence rule. A failed request is the one honest cause of
// PREVIEW_RESULT_UNKNOWN.
function ResolvedPreview({ snapshot }: { snapshot: GovernanceSnapshot }) {
  const [claims, setClaims] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [result, setResult] = React.useState<{ answer: GovernancePreview } | { error: true } | null>(null);
  const { userTypes, show: showUserType } = usePreviewUserTypes();
  const [userType, setUserType] = React.useState(USER_TYPE_STANDARD);
  // Bumped on every input edit: an answer whose request started under an older value is dropped, so it can
  // never sit under claims or a user type it was not asked about.
  const inputGen = React.useRef(0);

  const run = async () => {
    const asked = inputGen.current;
    setBusy(true);
    try {
      // The kind-less textarea onto the two wire lists — one implementation,
      // shared with the drives preview (lib/api/governance.ts's previewClaims).
      const answer = await api.previewGovernance(previewClaims(claims, userType));
      if (asked === inputGen.current) setResult({ answer });
    } catch {
      if (asked === inputGen.current) setResult({ error: true });
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="mt-6 rounded-xl border border-border bg-card px-6 py-5">
      <h2 className="text-sm font-medium text-foreground">{GOV.PREVIEW_TITLE}</h2>
      <p className="mt-1 max-w-[82ch] text-body text-muted-foreground">{showUserType ? GOV.PREVIEW_LEAD : GOV.PREVIEW_LEAD_NO_TYPES}</p>
      <div className="mt-4 grid gap-4 md:grid-cols-[1fr_auto]">
        {/* The People step's own field and hint, verbatim: two labels for one
            accepted shape is how they drift apart (§7.3). */}
        <div className="grid gap-4">
          <Field label={PREVIEW.FIELD_CLAIMS} htmlFor="governance-preview-claims" hint={PREVIEW.FIELD_CLAIMS_HINT}>
            <Textarea
              id="governance-preview-claims"
              value={claims}
              // F4-F10 (Appendix A V8): `result` survived a claims edit, so the
              // PREVIOUS group's resolved profile sat under new, unrun input as
              // if it answered it.
              onChange={(e) => {
                inputGen.current += 1;
                setClaims(e.target.value);
                setResult(null);
              }}
              className="font-mono"
              rows={3}
            />
          </Field>
          {showUserType && (
            <PreviewUserTypeField
              id="governance-preview-user-type"
              value={userType}
              userTypes={userTypes}
              onChange={(id) => {
                inputGen.current += 1;
                setUserType(id);
                setResult(null);
              }}
            />
          )}
        </div>
        <div className="flex items-start">
          <Button variant="outline" onClick={run} disabled={busy || !claims.trim() || snapshot.profiles.length === 0}>
            {busy ? <Loader2 className="size-4 animate-spin" /> : null}
            {GOV.PREVIEW_RUN_CTA}
          </Button>
        </div>
      </div>
      {/* An empty answer is "no assignment matched" — the deployment ceiling,
          the same absent-key doctrine the wire type documents. The name and
          the tier ship together, so one test covers both. */}
      {result &&
        ("error" in result ? (
          <Note tone="red">{GOV.PREVIEW_RESULT_UNKNOWN}</Note>
        ) : result.answer.unit_name && result.answer.matched_tier ? (
          <Note>{GOV.PREVIEW_RESULT(result.answer.unit_name, MATCHED_LABEL[result.answer.matched_tier])}</Note>
        ) : (
          <Note>{GOV.PREVIEW_RESULT_DEFAULT}</Note>
        ))}
      {result && !("error" in result) && result.answer.portal_pins_not_included && <Note>{GOV.PREVIEW_PORTAL_PINS}</Note>}
      <p className="mt-3 text-xs text-muted-foreground">{GOV.PREVIEW_NOT_SAVED}</p>
    </section>
  );
}
