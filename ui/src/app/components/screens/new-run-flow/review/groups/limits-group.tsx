/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Button } from "../../../../ui/button";
import { Input } from "../../../../ui/input";
import { Label } from "../../../../ui/label";
import { NR_REVIEW } from "../../../../wardyn/copy/new-run/review";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import type { EffectiveLimit } from "../../../../../lib/types/runner-pools";
import { disownFill, parseCpuMillis, parseMemoryMib, setCpu, setMemory } from "../../lenses/limits-lens";
import { draftSource } from "../provenance";
import { cpuNumber, memoryNumber, resolvedLifetime, resolvedLifetimeText } from "../format";
import { Chip } from "../../../../wardyn/primitives";
import { NR_MACHINE } from "../../../../wardyn/copy/new-run/machine";
import { atMinimum } from "../../lenses/limits-lens";
import { macOSMinimumOf, macOSMinimumSentence, useMacOSOffer } from "../../steps/run/macos-offer";
import { ReviewGroup } from "../review-group";
import type { NewRunDraft } from "../../draft/run-intent";
import type { GroupProps } from "./group-props";

function LimitField({ id, label, text, onText, hint, invalid }: {
  id: string; label: string; text: string; onText: (t: string) => void; hint?: string; invalid: boolean;
}) {
  return (
    <div className="flex flex-col gap-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Input id={id} inputMode="decimal" value={text} aria-invalid={invalid || undefined} onChange={(e) => onText(e.target.value)} />
      {hint && <small className="text-muted-foreground">{hint}</small>}
    </div>
  );
}

const capHint = (limit: EffectiveLimit | undefined, cap: string, by: string | undefined) =>
  limit && !limit.cap.unlimited && by ? NR_REVIEW.LIMIT_UP_TO(cap, by) : undefined;

/** Told while an open Limits field holds text the draft did not take, so Launch is held over it. */
type OnInvalid = (invalid: boolean) => void;

/** An empty field is wrong only when the draft still holds a figure it no longer shows. */
const unread = (text: string, held: number | undefined, parse: (t: string) => number | undefined): boolean =>
  (text.trim() === "" ? held !== undefined : parse(text) === undefined);

function LimitsEditor({ cpuMillis, memoryMib, fill, pre, dispatch, close, onInvalid }: Pick<GroupProps, "pre" | "dispatch"> & {
  cpuMillis?: number; memoryMib?: number; fill: NewRunDraft["guided"]["macosFill"]; close: () => void; onInvalid: OnInvalid;
}) {
  // The exact figure, not the row's two-decimal label: reopening must show what the draft holds.
  const [cpuText, setCpuText] = React.useState(cpuMillis === undefined ? "" : String(cpuMillis / 1000));
  const [memoryText, setMemoryText] = React.useState(memoryMib === undefined ? "" : String(memoryMib));
  const applied = pre?.resources_applied;
  const limits = pre?.limits;
  const cpuBad = unread(cpuText, cpuMillis, parseCpuMillis);
  const memoryBad = unread(memoryText, memoryMib, parseMemoryMib);
  const invalid = cpuBad || memoryBad;
  // Closing the editor discards the text, so the row's figure is what launches and the hold goes with it.
  React.useEffect(() => {
    onInvalid(invalid);
    return () => onInvalid(false);
  }, [invalid, onInvalid]);
  // Setting a figure makes it the person's, so leaving macOS no longer takes it back, even when set to the filled number.
  const own = (key: "cpu_millis" | "memory_mib") => fill?.[key] !== undefined && dispatch({ type: "guided", patch: { macosFill: disownFill(fill, key) } });
  const by = (limit: EffectiveLimit | undefined, name: string | undefined) => (limit?.cap_source === "pool" ? pre?.runner_pool?.name : name);
  return (
    <>
      <LimitField id="review-cpu" label={NR_REVIEW.CPU_LABEL} text={cpuText} invalid={cpuBad}
        hint={capHint(limits?.cpu_millis, cpuNumber(limits?.cpu_millis.cap.value ?? 0), by(limits?.cpu_millis, applied?.cpu_millis.source_name))}
        onText={(t) => {
          setCpuText(t);
          const millis = parseCpuMillis(t);
          if (millis === undefined) return;
          own("cpu_millis");
          dispatch({ type: "edit", apply: (i) => setCpu(i, millis) });
        }} />
      <LimitField id="review-memory" label={NR_REVIEW.MEMORY_LABEL} text={memoryText} invalid={memoryBad}
        hint={capHint(limits?.memory_mib, memoryNumber(limits?.memory_mib.cap.value ?? 0), by(limits?.memory_mib, applied?.memory_mib.source_name))}
        onText={(t) => {
          setMemoryText(t);
          const mib = parseMemoryMib(t);
          if (mib === undefined) return;
          own("memory_mib");
          dispatch({ type: "edit", apply: (i) => setMemory(i, mib) });
        }} />
      <Button type="button" variant="outline" className="w-fit" disabled={invalid} onClick={close}>{NR_REVIEW.DONE}</Button>
    </>
  );
}

export function LimitsGroup({ draft, pre, docRows, dispatch, onInvalid }: GroupProps & { onInvalid: OnInvalid }) {
  const applied = pre?.resources_applied;
  const requested = draft.intent.resources;
  const cpuMillis = applied?.cpu_millis.applied ?? requested?.cpu_millis;
  const memoryMib = applied?.memory_mib.applied ?? requested?.memory_mib;
  const lifetime = resolvedLifetimeText(resolvedLifetime(draft.intent, pre?.limits));
  const size = cpuMillis !== undefined && memoryMib !== undefined ? [cpuNumber(cpuMillis), memoryNumber(memoryMib)] : undefined;
  const value = size && (lifetime === undefined
    ? NR_SHARED.JOIN(NR_SHARED.CPU(size[0]), NR_SHARED.MIB(size[1]))
    : NR_REVIEW.LIMITS_VALUE(size[0], size[1], lifetime));
  // A macOS VM's pre-filled ask carries the macOS minimum mark until it is raised; an ask under it says so.
  const offer = useMacOSOffer();
  const min = macOSMinimumOf(draft.intent, offer);
  const below = macOSMinimumSentence(draft.intent, offer);
  const source = applied?.cpu_millis.source_name || applied?.memory_mib.source_name;
  return (
    <ReviewGroup
      id="limits"
      label={NR_REVIEW.GROUP_LIMITS}
      value={value}
      mark={min && atMinimum(draft.intent, min) ? <Chip>{NR_MACHINE.MACOS_MINIMUM_MARK}</Chip> : undefined}
      detail={NR_REVIEW.LIMITS_DETAIL}
      provenance={source || draftSource(draft, ["resources"], NR_REVIEW.PROV_SELECTED)}
      docRows={docRows}
      editor={(close) => <LimitsEditor cpuMillis={requested?.cpu_millis} memoryMib={requested?.memory_mib} fill={draft.guided.macosFill} pre={pre} dispatch={dispatch} close={close} onInvalid={onInvalid} />}
    >
      {below && <p className="text-sm text-danger">{below}</p>}
    </ReviewGroup>
  );
}
