/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Step 2, Run: how the agent runs, what an application runs, and where. The pool and its barrier come from
// the server's pool list for the run type; the draft keeps a pool or a barrier only once the person chose one.

import * as React from "react";
import { NR_RUN } from "../../../../wardyn/copy/new-run/run";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import { isVMKind } from "../../../../../lib/types/machine-kind";
import { useNewRunDispatch, useNewRunDraft, type NewRunScreenProps } from "../../new-run-route";
import type { RunIntent } from "../../draft/run-intent";
import { giveBackText, textLeft } from "../../lenses/harness-lens";
import { harnessIds } from "../../lenses/lens-keys";
import { stepIssues } from "../../lenses/local-issues";
import { keepRunning, mayKeepRunning, setHealth, setPort, setProbe, setRestart } from "../../lenses/service-lens";
import { addApp, appsOf, chooseAppKind, commandOf, editApp, isServer, removeApp, setCommand } from "../../lenses/apps-lens";
import type { MachineKind } from "../../../../../lib/types/machine-kind";
import { dropMinimum, minimumFill, refillMinimum, startAtMinimum, type MacOSMinimum } from "../../lenses/limits-lens";
import { deleteMachine, keepMachine, nameKeptMachine, resumeMachine, startFresh } from "../../lenses/machine-lens";
import { chooseBarrier, chooseMacOSBase, chooseMachineKind, chooseMode, choosePool } from "../../lenses/run-lens";
import { modeOf, type RunMode } from "../../lenses/shape-lens";
import { flowSteps, StepShell } from "../step-shell";
import { BarrierSection } from "./barrier-section";
import { CommandSection } from "./command-section";
import { MachineKindSection } from "./machine-kind-section";
import { KEEP_NEW_RUN } from "../../../../wardyn/copy/keep-machine";
import { keptChoiceOf, keptReadRetry, useDropProvenMachine } from "./kept-machine-choice";
import { useKeptMachines } from "./kept-machines-provider";
import { macOSOfferOf, useMacOSOffer } from "./macos-offer";
import { ModeSection } from "./mode-section";
import { ledeOf, runTypeOf, selectedPoolId, usablePools } from "./pool-model";
import { PoolSection } from "./pool-section";
import { ServiceSection } from "./service-section";
import { useRunPreview } from "./use-run-preview";
import { chooseWindowIn, useClearRefusedWindow } from "./window-choice";
import { QuestionBlock } from "./question-block";
import { RunInField } from "./run-in-field";
import { itemFor, reconcileRunIn, withoutRunIn } from "./run-in-model";
import { useRunIn, type LoadRunIn } from "./use-run-in";
import { loadPools, usePools, type LoadPools } from "./pool-source";
import { TimingSection } from "./timing-section";

const STEP_LABELS = {
  shape: NR_SHARED.STEP_SHAPE, run: NR_SHARED.STEP_RUN, harnesses: NR_SHARED.STEP_HARNESSES, files: NR_SHARED.STEP_FILES, tools: NR_SHARED.STEP_TOOLS,
};
const TITLES = { agent_task: NR_RUN.TITLE_AGENT, environment: NR_RUN.TITLE_ENV, application: NR_RUN.TITLE_APP } as const;
const titleOf = (intent: RunIntent) => (isServer(intent) ? NR_RUN.TITLE_APP_SERVER : intent.shape ? TITLES[intent.shape] : NR_RUN.TITLE_AGENT);

export function RunStep({ go, deps }: NewRunScreenProps & { deps?: { load: LoadPools; runIn?: LoadRunIn } }) {
  const draft = useNewRunDraft();
  const { intent } = draft;
  const dispatch = useNewRunDispatch();
  const edit = (apply: (i: RunIntent) => RunIntent) => dispatch({ type: "edit", apply });
  const agent = intent.shape === "agent_task";
  // The server never infers a mode, so an agent run that has not chosen one gets one and the draft says so. A task
  // already in the draft (the Runs composer's, or a template's in the older `task` field) is the Autonomous carrier, so
  // the draft is named Autonomous and keeps it. A draft that states `interactive: true` beside its task is not.
  const unnamed = agent && intent.experience === undefined;
  const fallback: RunMode = intent.workload?.kind === "agent_task" || (!intent.interactive && intent.task?.trim()) ? "autonomous" : "interactive";
  React.useEffect(() => {
    if (unnamed) dispatch({ type: "edit", apply: (i) => chooseMode(i, fallback) });
  }, [unnamed, fallback, dispatch]);
  const runType = runTypeOf(intent);
  const { pauses, inboundRefused, windowChecking, refusal, serviceRefusal } = useRunPreview(intent);
  useClearRefusedWindow(refusal);

  const pools = usePools(deps?.load ?? loadPools, runType);
  const list = pools.status === "ready" ? pools.list : undefined;
  const chosen = list && usablePools(list).find((p) => p.id === selectedPoolId(intent, list));
  // The unit the run runs in. A choice the units no longer offer (a template's or a rerun's) goes home with its notice,
  // and so does one the units could not be read to confirm.
  const runIn = useRunIn(deps?.runIn);
  const homeName = runIn.choices?.home?.name ?? list?.allowance?.unit_name;
  const lastPicked = draft.guided.runInPicked;
  React.useEffect(() => {
    if (!intent.run_in) return;
    if (runIn.status === "failed") return dispatch({ type: "edit", apply: withoutRunIn });
    if (runIn.status !== "ready" || !runIn.choices) return;
    const verdict = reconcileRunIn(intent.run_in, runIn.choices, runIn.list, homeName ?? "", lastPicked);
    if (verdict.keep) return;
    dispatch({ type: "edit", apply: withoutRunIn });
    dispatch({ type: "guided", patch: { runInCleared: verdict.notice } });
  }, [intent.run_in, runIn.status, runIn.choices, runIn.list, homeName, lastPicked, dispatch]);
  const picked = itemFor(runIn.choices, intent.run_in);
  const pickedName = lastPicked?.unitId === intent.run_in ? lastPicked?.name : undefined;
  // A pick kept while the person's requests could not be read (RunInField draws it the same way) sets the limits too.
  const unchecked = !!intent.run_in && !!runIn.choices && !runIn.choices.requestsRead && !picked;
  const runInName = unchecked ? (pickedName ?? intent.run_in) : picked && !(picked.group === "yours" && picked.home) ? picked.name : undefined;
  // A VM is its own barrier: the container barriers give way to the VM's fixed line.
  const vm = isVMKind(intent.machine_kind);
  // A macOS VM starts its CPU and memory ask at the base's minimum; leaving macOS takes that back.
  const offer = useMacOSOffer();
  const minimum = offer?.ok ? { cpuMillis: offer.minCPUs * 1000, memoryMib: offer.minMemoryMiB } : undefined;
  const fill = draft.guided.macosFill;
  const keptRead = useKeptMachines();
  const keptChoice = keptChoiceOf(keptRead, offer, intent);
  useDropProvenMachine(keptRead, offer, keptChoice, intent);
  // A choice of the person's own ends the notice of one the server's answer cleared.
  const choose = (apply: (i: RunIntent) => RunIntent) => {
    if (draft.guided.machineCleared) dispatch({ type: "guided", patch: { machineCleared: undefined } });
    edit(apply);
  };
  // `min` is the minimum of the pool the kind is chosen in: picking a pool and macOS together must read the picked
  // pool's offer, never the one the run was refused in.
  const applyKind = (kind: MachineKind, min: MacOSMinimum | undefined, poolId?: string) => {
    const onMac = intent.machine_kind === "macos_vm";
    if (kind === "macos_vm" && !onMac && min) dispatch({ type: "guided", patch: { macosFill: minimumFill(intent, min) } });
    // Already on macOS: the pool's minimum may raise the figures again, and leaving macOS must take those back too.
    else if (kind === "macos_vm" && onMac && min) {
      const next = refillMinimum(intent, fill, min);
      if (next !== fill) dispatch({ type: "guided", patch: { macosFill: next } });
    } else if (kind !== "macos_vm" && fill) dispatch({ type: "guided", patch: { macosFill: undefined } });
    // The window goes with macOS (chooseMachineKind), and its cleared notice with it.
    if (kind !== "macos_vm" && draft.guided.machineCleared) dispatch({ type: "guided", patch: { machineCleared: undefined } });
    if (kind !== "macos_vm" && draft.guided.windowCleared) dispatch({ type: "guided", patch: { windowCleared: undefined } });
    // A VM starts no harness (chooseMachineKind): the first message that start had is held, as on a switch to Interactive.
    const left = textLeft(intent, chooseMachineKind(intent, kind));
    if (left) dispatch({ type: "guided", patch: { heldText: { ...draft.guided.heldText, ...left } } });
    edit((i) => {
      const leaving = i.machine_kind === "macos_vm" && kind !== "macos_vm" ? dropMinimum(i, fill) : i;
      const next = chooseMachineKind(poolId ? choosePool(leaving, poolId) : leaving, kind);
      return kind === "macos_vm" && min ? startAtMinimum(next, min) : next;
    });
  };
  const chooseKind = (kind: MachineKind) => applyKind(kind, minimum);
  // The pools, other than the chosen one, that offer macOS now: the refusal's way out (A3.4). Pool-list order, as the select's.
  const macPools = list ? usablePools(list).filter((p) => p.availability === "available" && p.macos_vm?.offered && p.id !== chosen?.id).map((p) => ({ id: p.id, name: p.name })) : [];
  const pickMacPool = (poolId: string) => {
    const pool = list && usablePools(list).find((p) => p.id === poolId);
    const picked = macOSOfferOf(pool?.macos_vm, list?.allowance?.unit_name, pool?.scope);
    applyKind("macos_vm", picked?.ok ? { cpuMillis: picked.minCPUs * 1000, memoryMib: picked.minMemoryMiB } : undefined, poolId);
  };

  return (
    <StepShell
      eyebrow={NR_SHARED.EYEBROW(2)}
      title={titleOf(intent)}
      lede={ledeOf(list)}
      progress={{ label: NR_SHARED.PROGRESS_ARIA, steps: flowSteps(STEP_LABELS, "run") }}
      back={{ label: NR_SHARED.BACK, onBack: () => go({ screen: "step", step: "shape" }) }}
      primary={{ label: NR_SHARED.CONTINUE_TO(NR_SHARED.STEP_HARNESSES), onActivate: () => go({ screen: "step", step: "harnesses" }) }}
      issues={stepIssues("run", intent, { poolDefault: list ? !!list.default?.pool_id : undefined })}
    >
      {agent && <ModeSection mode={modeOf(intent) ?? fallback} onChange={(mode) => {
          // The machine goes with an interactive run: leaving it says so.
          if (intent.machine && mode !== "interactive") dispatch({ type: "guided", patch: { machineCleared: KEEP_NEW_RUN.INTERACTIVE_ONLY } });
          // Text Interactive has no place for is held beside the draft, never in it, and Autonomous gives it back.
          const held = draft.guided.heldText;
          if (mode === "interactive") dispatch({ type: "guided", patch: { heldText: textLeft(intent, chooseMode(intent, mode)) } });
          edit((i) => (mode === "interactive" ? chooseMode(i, mode) : giveBackText(chooseMode(i, mode), held)));
        }} />}
      {agent && modeOf(intent) === "autonomous" && <TimingSection schedule={draft.schedule} onSchedule={(schedule) => dispatch({ type: "schedule", schedule })} />}
      {intent.shape === "application" && (
        <CommandSection
          kind={isServer(intent) ? "server" : "automation"}
          command={commandOf(intent) ?? ""}
          apps={appsOf(intent)}
          keptRunning={!!intent.service}
          inboundRefused={inboundRefused}
          onKind={(kind) => edit((i) => chooseAppKind(i, kind))}
          onCommand={(command) => edit((i) => setCommand(i, command))}
          onApps={{ edit: (n, patch) => edit((i) => editApp(i, n, patch)), add: () => edit(addApp), remove: (n) => edit((i) => removeApp(i, n)) }}
        >
          {mayKeepRunning(intent) && (
            <ServiceSection
              service={intent.service}
              onKeepRunning={(on) => edit((i) => keepRunning(i, on))}
              onRestart={(restart) => edit((i) => setRestart(i, restart))}
              onPort={(port) => edit((i) => setPort(i, port))}
              onHealth={(patch) => edit((i) => setHealth(i, patch))}
              onProbe={(on) => edit((i) => setProbe(i, on))}
              refusal={serviceRefusal}
              pauses={pauses}
              typed={draft.guided.serviceText}
              onTyped={(field, text) => dispatch({ type: "guided", patch: { serviceText: { ...draft.guided.serviceText, [field]: text } } })}
            />
          )}
        </CommandSection>
      )}
      <RunInField run={runIn} runIn={intent.run_in} notice={draft.guided.runInCleared} homeFallbackName={list?.allowance?.unit_name} pickedName={pickedName} dispatch={dispatch} />
      <QuestionBlock label={NR_RUN.WHERE_LABEL}>
        <MachineKindSection
          kind={intent.machine_kind ?? "container"}
          agents={harnessIds(intent)}
          macosBase={intent.macos_base}
          windowChoice={{ chosen: !!intent.desktop_window, checking: windowChecking, cleared: draft.guided.windowCleared, onChoose: (on) => chooseWindowIn(dispatch, on) }}
          kept={{
            choice: keptChoice,
            retry: keptReadRetry(keptRead, offer, intent),
            cleared: draft.guided.machineCleared,
            machine: intent.machine,
            onDelete: () => choose(deleteMachine),
            onKeep: () => choose(keepMachine),
            onName: (name) => edit((i) => nameKeptMachine(i, name)),
            onResume: (id) => choose((i) => resumeMachine(i, id)),
            onFresh: (fresh) => edit((i) => startFresh(i, fresh)),
          }}
          macPools={macPools}
          onPickMacPool={pickMacPool}
          onChoose={chooseKind}
          onChooseBase={(base) => edit((i) => chooseMacOSBase(i, base))}
        />
        <PoolSection state={pools} runType={runType} intent={intent} runInName={runInName} onChoose={(id) => edit((i) => choosePool(i, id))} />
        {!vm && <BarrierSection pool={chosen} chosen={intent.confinement_class} onChoose={(cc) => edit((i) => chooseBarrier(i, cc))} />}
      </QuestionBlock>
    </StepShell>
  );
}
