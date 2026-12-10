/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { nonNegativeInt } from "../../../lib/format";
import * as React from "react";
import { RUN_LIMIT_UNITS, RUN_LIMITS as RL, runLimitUnit } from "../../../lib/governance-copy";
import { DurationField } from "../../wardyn/duration-field";
import { Input } from "../../ui/input";
import { Field, fieldHintId, Switch } from "../../wardyn/form-primitives";

// A number field renders blank at 0/undefined — 0 IS "unlimited" for all three
// rows below, not a value worth spelling out in the input (storage-tab.tsx's
// numberField precedent).
export const numberField = (v: number | undefined): number | "" => (v ? v : "");

// One limit: the switch, its label, and the sentence saying why a ceiling
// cannot reach that launch mode.
//
// The switch itself lives in wardyn/form-primitives.tsx, shared across
// screens. This row is still local: it is the LIMITS layout (switch beside a
// label and a sentence), not a form field, and nothing else renders that shape.
export function LimitRow({
  label,
  hint,
  checked,
  disabled,
  onChange,
}: {
  label: string;
  hint?: React.ReactNode;
  checked: boolean;
  disabled: boolean;
  onChange: (next: boolean) => void;
}) {
  const hintId = React.useId();
  return (
    <div className="mt-3 flex items-start gap-3 border-t border-border pt-3 first-of-type:border-t-0">
      <Switch checked={checked} onChange={onChange} disabled={disabled} label={label} className="mt-0.5" describedBy={hint ? hintId : undefined} />
      <div className="min-w-0">
        <p className="text-body font-medium text-foreground">{label}</p>
        {hint && <p id={hintId} className="mt-0.5 max-w-[62ch] text-xs text-muted-foreground">{hint}</p>}
      </div>
    </div>
  );
}

// One integer limit (0 = unlimited): a Switch has no number to carry, so
// MaxConcurrentRuns/MaxEphemeralDiskMiB/MaxDriveSizeMiB share this row instead
// of LimitRow's above. `warning` renders only for the ephemeral row, under its
// own input — the Docker uncapped sentence is PROVIDERS.DOCKER_UNCAPPED_WARN,
// never retyped here.
export function LimitNumberRow({
  id,
  label,
  hint,
  value,
  disabled,
  onChange,
  warning,
}: {
  id: string;
  label: string;
  hint: React.ReactNode;
  value: number | undefined;
  disabled: boolean;
  onChange: (next: number) => void;
  warning?: React.ReactNode;
}) {
  return (
    <div className="mt-3 border-t border-border pt-3 first-of-type:border-t-0" data-testid={id}>
      <Field label={label} htmlFor={id} hint={hint} className="max-w-[28rem]">
        <Input
          id={id}
          type="number"
          min={0}
          className="max-w-[12rem] font-mono"
          disabled={disabled}
          value={numberField(value)}
          onChange={(e) => onChange(nonNegativeInt(e.target.value))}
        />
      </Field>
      {warning && <p className="mt-1.5 max-w-[62ch] text-meta leading-snug text-warning">{warning}</p>}
    </div>
  );
}

// RL-14: one run-limit duration (0 = unlimited, the same rule LimitNumberRow's
// three rows follow). The wire is seconds; the input takes a whole number of
// the unit picked beside it. The picker opens on the row's own unit (the
// packet's example for that field) unless the stored value is not a whole
// number of it — then on the largest unit it is (runLimitUnit, the chip's
// rule), so the input never shows a rounded or blank value for a stored one.
// Seconds are offered only when a stored value needs them. A hint is optional
// — two of the seven rows (Default end, Default wait) are paired with a row
// just above that already explains the pair.
export function LimitDurationRow({
  id,
  label,
  hint,
  valueSec,
  unitSec,
  disabled,
  onChange,
}: {
  id: string;
  label: string;
  hint?: React.ReactNode;
  valueSec: number | undefined;
  unitSec: number;
  disabled: boolean;
  onChange: (nextSec: number) => void;
}) {
  const [unit, setUnit] = React.useState(() =>
    valueSec && valueSec % unitSec !== 0 ? runLimitUnit(valueSec).sec : unitSec,
  );
  const [offerSeconds] = React.useState(unit === 1);
  const count = valueSec ? valueSec / unit : undefined;
  return (
    <div className="mt-3 border-t border-border pt-3 first-of-type:border-t-0" data-testid={id}>
      <Field label={label} htmlFor={id} hint={hint} className="max-w-[28rem]">
        <DurationField
          id={id}
          count={String(numberField(count))}
          unit={String(unit)}
          units={RUN_LIMIT_UNITS.filter((u) => u.sec > 1 || offerSeconds).map((u) => ({ value: String(u.sec), label: u.many }))}
          onCount={(raw) => onChange(nonNegativeInt(raw) * unit)}
          onUnit={(v) => {
            setUnit(Number(v));
            if (count) onChange(count * Number(v));
          }}
          unitLabel={RL.UNIT_PICKER_LABEL(label)}
          disabled={disabled}
          describedBy={hint ? fieldHintId(id) : undefined}
          inputClassName="max-w-[8rem] font-mono"
          selectClassName="w-[8rem]"
        />
      </Field>
    </div>
  );
}
