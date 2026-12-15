/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { INBOUND_ACCESS, KIND, PERM, type CapabilityKind } from "../../lib/permissions-copy";
import type { CapabilitySubjectType } from "../../lib/types";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../ui/select";
import { Mono } from "../wardyn/code-block";
import { INBOUND_VALUE } from "./inbound-access-row";
import { useUserTypes } from "../../lib/use-user-types";
import { Notice } from "../wardyn/notice";

// The subject-type segments, in the order the add form offers them, paired with
// the hint each one puts under the Who field.
//
// Exported, with SUBJECT_LABEL and subjectText below, because the governance
// assignments block and the drive allocations block author a subject with this
// exact vocabulary (through wardyn/segmented.tsx), and three copies of it is
// how a capability grant, a profile assignment and an allocation start
// disagreeing about what "Everyone signed in" means. ONE home, beside the
// control that renders it.
//
// UT-7a: the add forms now offer a user type too — the picker below renders a
// closed <Select> of the org's types rather than free text (a type is a
// bounded, admin-authored set, never something to spell out or search a
// directory for). "all" stays excluded from PickableSubjectType-as-a-typed-in
// value on purpose: it carries no subject text at all (SUBJECTS below still
// lists it), so the type alone is `CapabilitySubjectType`.
export type PickableSubjectType = CapabilitySubjectType;
export const SUBJECTS: { value: PickableSubjectType; label: string; hint: string }[] = [
  { value: "user", label: PERM.SUBJECT_USER, hint: PERM.HINT_USER },
  { value: "group", label: PERM.SUBJECT_GROUP, hint: PERM.HINT_GROUP },
  { value: "user_type", label: PERM.SUBJECT_USER_TYPE, hint: PERM.HINT_USER_TYPE },
  { value: "all", label: PERM.SUBJECT_ALL, hint: PERM.HINT_ALL },
];

// The "Who" input for a user_type subject — a closed <Select> of the org's
// types, never free text: a type is a bounded, admin-authored set (unlike a
// user or a group, which the directory search assists but never enumerates).
// Exported for the SAME reason SUBJECTS is: the governance
// assignments block and the drive allocations block need this exact control
// too, and a third hand-rolled copy is how the three forms disagree about
// what picking "a user type" looks like.
export function UserTypeSubjectSelect({
  value,
  onChange,
  disabled,
}: {
  value: string;
  onChange: (id: string) => void;
  disabled?: boolean;
}) {
  const { userTypes } = useUserTypes();
  return (
    <Select value={value} onValueChange={onChange} disabled={disabled || userTypes.length === 0}>
      <SelectTrigger aria-label={PERM.FIELD_WHO}>
        <SelectValue placeholder={PERM.SUBJECT_USER_TYPE} />
      </SelectTrigger>
      <SelectContent>
        {userTypes.map((t) => (
          <SelectItem key={t.id} value={t.id}>
            {t.name}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

export const SUBJECT_LABEL: Record<CapabilitySubjectType, string> = {
  user: PERM.SUBJECT_USER,
  group: PERM.SUBJECT_GROUP,
  user_type: PERM.SUBJECT_USER_TYPE,
  all: PERM.SUBJECT_ALL,
};

// A stored grant may name a kind this build doesn't know (the schema puts no
// CHECK on `capability` on purpose — see migration 0042). Render it verbatim
// rather than blank: an unknown row is inert, not invisible.
export function kindLabel(capability: string, value = ""): string {
  // The feature kind is titled for its first values (SSH keys and API tokens); an inbound grant is the Inbound access row's.
  if (capability === "feature" && value === INBOUND_VALUE) return INBOUND_ACCESS.LABEL;
  return KIND[capability as CapabilityKind]?.label ?? capability;
}

// Who a row names, for the remove/unassign confirmations. Structural on
// purpose: a capability grant, a governance assignment and a drive allocation
// are three different rows that all carry this one pair. A user type reads by
// its name (useUserTypeName), the name its picker offers, never its id.
type SubjectRow = { subject_type: CapabilitySubjectType; subject: string };
export function subjectText(g: SubjectRow, typeName: (id: string) => string = (id) => id): string {
  if (g.subject_type === "all") return PERM.SUBJECT_ALL;
  return g.subject_type === "user_type" ? typeName(g.subject) : g.subject;
}

// The same, in a row beside its SUBJECT_LABEL chip: a person or a group as
// written (mono), a type by its human-chosen name (never mono).
export function SubjectName({ g, typeName }: { g: SubjectRow; typeName: (id: string) => string }) {
  if (g.subject_type === "all") return null;
  return g.subject_type === "user_type" ? <span>{typeName(g.subject)}</span> : <Mono>{g.subject}</Mono>;
}

// A quiet standing fact in the header — not an alert. The doctrine and the
// exemption are the two most-misread facts about this feature, so they are on
// the screen rather than in a doc.
export function Fact({ icon: Icon, children }: { icon: React.ElementType; children: React.ReactNode }) {
  return (
    <p className="flex max-w-[82ch] items-start gap-2 text-body text-muted-foreground">
      <Icon className="mt-0.5 size-3.5 shrink-0" />
      <span>{children}</span>
    </p>
  );
}

// A consequence note under a kind. `tone` carries the meaning: plain for the
// advisory/posture facts, red for the two that bite (a deny with the switch
// off, and enforcing with nothing granted) — and, with `role="alert"`, G-7's
// refused-add sentence in the Add form.
export function Note({
  tone = "plain",
  role,
  children,
}: {
  tone?: "plain" | "red";
  role?: "alert" | "status" | "note";
  children: React.ReactNode;
}) {
  // Plain stays hand-built: Notice has no neutral tone.
  if (tone === "red") {
    return (
      <Notice tone="danger" compact role={role} className="mt-2 max-w-[78ch]">
        {children}
      </Notice>
    );
  }
  return (
    <p role={role} className="mt-2 max-w-[78ch] rounded-lg bg-muted px-3 py-2 text-xs leading-relaxed text-muted-foreground">
      {children}
    </p>
  );
}
