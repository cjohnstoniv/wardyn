/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Loader2 } from "lucide-react";
import { HttpError, PendingChangeError } from "../../lib/api/core";
import { permissions as api } from "../../lib/api/permissions";
import { getErrorMessage } from "../../lib/format";
import {
  CAPABILITY_KINDS,
  KIND,
  PERM,
  PERM_EXTRA,
  type CapabilityKind,
} from "../../lib/permissions-copy";
import type { CapabilityEffect, GovernanceChange } from "../../lib/types";
import { Button } from "../ui/button";
import { INLINE_ACTIONS } from "../wardyn/form-actions";
import { Input } from "../ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../ui/select";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../ui/alert-dialog";
import { Field } from "../wardyn/form-primitives";
import { SubmittedNote } from "./governance/submitted-note";
import { Chip } from "../wardyn/primitives";
import { Segmented } from "../wardyn/segmented";
import { PICKABLE_KINDS, useGrantItems } from "../../lib/use-grant-items";
import {
  SUBJECTS,
  UserTypeSubjectSelect,
  Note,
  type PickableSubjectType,
} from "./permissions-subjects";

// UT-7a (G-7): what the user types grid's per-family Add button fixes —
// Who (this type) and Capability (the family), both read-only in the form.
export interface FixedGrantSubject {
  subjectType: PickableSubjectType;
  subject: string;
  /** The chip's trailing text (the type's name, not its id). */
  subjectLabel: string;
  kind: CapabilityKind;
}

// The add form. Wildcards are typed into Value, not a separate control — the
// value field's label and hint are what change per kind. Exported for the user
// types grid (G-7): `fixed` locks Who and Capability to the row that opened
// it — Add writes the SAME grant row Permissions would, with the SAME
// strings, including the type-deny wall warning below. `hideTitle` drops the
// section's own heading and card chrome for a caller that supplies its own
// (the grid's dialog title).
export function AddGrantForm({
  disabled,
  onAdded,
  onSubmitted,
  fixed,
  hideTitle,
  presetKind,
  presetValue,
}: {
  disabled: boolean;
  onAdded: () => void;
  /** The write was held for a second person (202): nothing was added. The form says so itself. */
  onSubmitted?: () => void;
  fixed?: FixedGrantSubject;
  hideTitle?: boolean;
  /** A capability's own Add grant button chooses its kind here (ignored once `fixed`). */
  presetKind?: CapabilityKind;
  /** A feature row's Add grant button fills the value as well (ignored once `fixed`). An object, so a second click on the same button fills it again. */
  presetValue?: { value: string };
}) {
  const [subjectType, setSubjectType] = React.useState<PickableSubjectType>(fixed?.subjectType ?? "user");
  const [subject, setSubject] = React.useState(fixed?.subject ?? "");
  const [kind, setKind] = React.useState<CapabilityKind>(fixed?.kind ?? "egress_host");
  const [value, setValue] = React.useState("");
  const [effect, setEffect] = React.useState<CapabilityEffect>("allow");
  const [saving, setSaving] = React.useState(false);
  const [duplicate, setDuplicate] = React.useState(false);
  const [confirmWall, setConfirmWall] = React.useState(false);
  // G-7's "Refused" state: the server's own sentence, in the form, verbatim —
  // never a toast, so the caller never has to look away from the dialog they
  // are still looking at (the dialog itself never closes on a refusal).
  const [error, setError] = React.useState<string | null>(null);
  // The 202 branch: held for a second person, so not added, and said in the form the caller is looking at.
  const [submitted, setSubmitted] = React.useState<GovernanceChange | null>(null);

  React.useEffect(() => {
    if (presetKind && !fixed) setKind(presetKind);
  }, [presetKind, fixed]);
  React.useEffect(() => {
    if (presetValue && !fixed) setValue(presetValue.value);
  }, [presetValue, fixed]);

  const copy = KIND[kind];
  // A picker only where the kind's list loaded; otherwise the free text stays.
  const pickItems = useGrantItems([kind])[kind] ?? null;
  // "Enter an ID" turns the picker into the free-text field: a list holds only its first page. Typing in the
  // field sets it too, so a list that finishes loading later does not swap the field away from typed text.
  const [enterId, setEnterId] = React.useState(false);
  React.useEffect(() => setEnterId(false), [kind]);
  const picking = PICKABLE_KINDS.includes(kind) && pickItems !== null && !enterId;
  const valueHint = picking && kind !== "component" ? PERM_EXTRA.PICKER_HINT : copy.valueHint;
  const whoHint = SUBJECTS.find((s) => s.value === subjectType)?.hint ?? "";
  const valueChosen = picking ? value === "*" || !!pickItems?.some((i) => i.value === value) : !!value.trim();
  const ready = valueChosen && (subjectType === "all" || !!subject.trim());

  const submit = async () => {
    setSaving(true);
    setDuplicate(false);
    setError(null);
    setSubmitted(null);
    try {
      const res = await api.upsertGrant({
        subject_type: subjectType,
        subject: subjectType === "all" ? "" : subject.trim(),
        capability: kind,
        value: value.trim(),
        effect,
      });
      // No success toast, ever: a grant is not an achievement. The row landing
      // in the table above is the whole confirmation.
      setDuplicate(res.updated);
      setValue((v) => (v === value ? "" : v));
      onAdded();
    } catch (e) {
      if (e instanceof PendingChangeError) {
        setValue((v) => (v === value ? "" : v));
        setSubmitted(e.change);
        onSubmitted?.();
        return;
      }
      setError(e instanceof HttpError ? e.message : getErrorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  const body = (
    <>
      <div className="mt-4 grid gap-4 md:grid-cols-2 xl:grid-cols-[auto_1fr_1fr_auto]">
        <Field label={PERM.FIELD_WHO} hint={fixed ? undefined : whoHint}>
          {fixed ? (
            <div className="flex h-9 items-center gap-2 rounded-md border border-input bg-input-background px-3 text-body">
              <Chip tone="neutral">{SUBJECTS.find((s) => s.value === fixed.subjectType)?.label}</Chip>
              <span>{fixed.subjectLabel}</span>
            </div>
          ) : (
            <div className="space-y-2">
              <Segmented
                value={subjectType}
                onChange={(v) => {
                  // Typed text is no type id, and a type id is no typed text:
                  // carried across, it would post a subject nobody can see.
                  if ((v === "user_type") !== (subjectType === "user_type")) setSubject("");
                  setSubjectType(v);
                }}
                disabled={disabled || saving}
                options={SUBJECTS.map((s) => ({ value: s.value, label: s.label }))}
              />
              {subjectType === "user_type" ? (
                <UserTypeSubjectSelect value={subject} onChange={setSubject} disabled={disabled || saving} />
              ) : (
                subjectType !== "all" && (
                  <Input
                    aria-label={PERM.FIELD_WHO}
                    value={subject}
                    onChange={(e) => setSubject(e.target.value)}
                    disabled={disabled || saving}
                    className="font-mono"
                    autoComplete="off"
                  />
                )
              )}
            </div>
          )}
        </Field>

        <Field label={PERM.FIELD_CAPABILITY} htmlFor="grant-capability">
          {fixed ? (
            <div className="flex h-9 items-center rounded-md border border-input bg-input-background px-3 text-body">
              {KIND[fixed.kind].label}
            </div>
          ) : (
            <Select value={kind} onValueChange={(v) => setKind(v as CapabilityKind)} disabled={disabled || saving}>
              <SelectTrigger id="grant-capability">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {CAPABILITY_KINDS.map((k) => (
                  <SelectItem key={k} value={k}>
                    {KIND[k].label}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
        </Field>

        <Field label={copy.valueLabel} htmlFor="grant-value" hint={valueHint} required>
          {picking ? (
            <Select
              value={valueChosen ? value : ""}
              onValueChange={(v) => {
                if (v === ENTER_ID) {
                  setValue("");
                  setEnterId(true);
                } else setValue(v);
              }}
              disabled={disabled || saving}
            >
              <SelectTrigger id="grant-value">
                <SelectValue placeholder={PERM_EXTRA.PICKER_PLACEHOLDER} />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="*">{PERM_EXTRA.PICKER_EVERY}</SelectItem>
                {pickItems?.map((i) => (
                  <SelectItem key={i.value} value={i.value}>
                    {i.label}
                  </SelectItem>
                ))}
                <SelectItem value={ENTER_ID}>{PERM_EXTRA.PICKER_ENTER_ID}</SelectItem>
              </SelectContent>
            </Select>
          ) : (
            <Input
              id="grant-value"
              value={value}
              onChange={(e) => {
                setValue(e.target.value);
                // Typed text stays a typed id even if the list arrives afterwards.
                setEnterId(true);
              }}
              disabled={disabled || saving}
              className="font-mono"
              autoComplete="off"
              spellCheck={false}
              required
            />
          )}
          {enterId && pickItems !== null && (
            <Button type="button" variant="ghost" size="sm" onClick={() => { setValue(""); setEnterId(false); }}>
              {PERM_EXTRA.PICKER_BACK_TO_LIST}
            </Button>
          )}
        </Field>

        <Field label={PERM.FIELD_EFFECT}>
          <Segmented
            value={effect}
            onChange={(v) => setEffect(v)}
            disabled={disabled || saving}
            options={[
              { value: "allow", label: PERM.EFFECT_ALLOW },
              { value: "deny", label: PERM.EFFECT_DENY },
            ]}
          />
        </Field>
      </div>
      <div className={`mt-4 ${INLINE_ACTIONS}`}>
        {duplicate && <Chip tone="info">{PERM.DUPLICATE}</Chip>}
        <Button
          // A deny on a user type is a wall no person or group allow lifts —
          // design §7 asks before writing one.
          onClick={() => (effect === "deny" && subjectType === "user_type" ? setConfirmWall(true) : submit())}
          disabled={disabled || saving || !ready}
        >
          {saving ? <Loader2 className="size-4 animate-spin" /> : null}
          {PERM.ADD_CTA}
        </Button>
      </div>
      {/* G-7's "Refused" state (packet §2): the server's own sentence, in the
          form the caller is still looking at. The dialog never closes on it. */}
      {error && (
        <Note tone="red" role="alert">
          {error}
        </Note>
      )}
      {submitted && <SubmittedNote change={submitted} />}
      <AlertDialog open={confirmWall} onOpenChange={setConfirmWall}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{PERM.TYPE_DENY_TITLE}</AlertDialogTitle>
            <AlertDialogDescription>{PERM.TYPE_DENY_BODY}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              onClick={() => {
                setConfirmWall(false);
                void submit();
              }}
            >
              {PERM.ADD_CTA}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );

  if (hideTitle) return body;
  return (
    <section id="permissions-add-grant" className="mt-6 rounded-xl border border-border bg-card px-6 py-5">
      <h2 className="text-sm font-medium text-foreground">{PERM.ADD_TITLE}</h2>
      {body}
    </section>
  );
}

// The picker's last choice; no id, name or "*" can equal it.
const ENTER_ID = "__enter_id__";
