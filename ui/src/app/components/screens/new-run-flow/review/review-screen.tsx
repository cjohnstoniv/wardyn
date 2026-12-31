/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Review: the whole run with where each value came from, the true notices, one
// ordered blocker list, and Launch only on a current, fresh, clean check.

import { useKeptMachines } from "../steps/run/kept-machines-provider";
import { runInBlocker } from "../steps/run/run-in-model";
import { useRunIn } from "../steps/run/use-run-in";
import { ElevationRequestDialog } from "../../elevation/elevation-request-dialog";
import * as React from "react";
import { Check, CircleAlert, MoreHorizontal } from "lucide-react";
import { Button } from "../../../ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "../../../ui/dropdown-menu";
import { StepSection } from "../../../wardyn/step-section";
import { Segmented } from "../../../wardyn/segmented";
import { NR_FILES } from "../../../wardyn/copy/new-run/files";
import { NR_REVIEW } from "../../../wardyn/copy/new-run/review";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";
import { NR_SHAPE } from "../../../wardyn/copy/new-run/shape";
import { NR_TEMPLATES } from "../../../wardyn/copy/new-run/templates";
import { useUIGateway } from "../../../../lib/hooks/use-ui-gateway";
import { scheduledRuns } from "../../../../lib/schedule";
import { useShellSetupStatus } from "../../../wardyn/model-access-context";
import type { ElevationOffer } from "../../../../lib/types/governance-requests";
import type { PreflightResult, SetupItem } from "../../../../lib/types/preflight";
import { cn } from "../../../ui/utils";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import type { Template, TemplateKind, TemplatePublish } from "../../../../lib/types/templates";
import { harnessIds } from "../lenses/lens-keys";
import { intentToWire } from "../draft/intent-to-wire";
import { launchGateOpen } from "../draft/launch-gate";
import { launchStart, startHeld, startProblemText } from "../draft/launch-start";
import { RUN_SCHEDULE } from "../../../wardyn/copy/run-schedules";
import type { NewRunLocation } from "../draft/new-run-url";
import { useDraftIdentity, useIntentChecks } from "../draft/use-intent-checks";
import { isServer } from "../lenses/apps-lens";
import { useLocalIssues, useNewRunDispatch, useNewRunDraft, type NewRunScreenProps } from "../new-run-route";
import { combinationReason, loadRoster } from "../steps/harnesses/roster";
import { macOSMinimumSentence, useMacOSOffer } from "../steps/run/macos-offer";
import { useClearRefusedWindow } from "../steps/run/window-choice";
import { useDriveCatalogue } from "../steps/files/file-sources";
import { templateSource } from "../steps/shape/shape-sources";
import { useLoaded } from "../steps/shape/use-loaded";
import { StepShell, useAnnounce } from "../steps/step-shell";
import { BLOCKERS_ID, BlockerList } from "./blocker-list";
import { mcpRefusalFixes } from "./mcp-refusal-fix";
import { agentConfigRefusal, markedDrives } from "./agent-config";
import { AgentConfigLine } from "./agent-config-line";
import type { MeDriveCatalogue } from "../../../../lib/api/me-drives";
import { buildBlockers, groupsBlockedBy, missingSetup } from "./blockers";
import { WallsApplyLine } from "../steps/tools/totals";
import { chosenPreset, presetUnavailable } from "../steps/tools/wall-preset-picker";
import { rememberedPreset, useWallPresets } from "../steps/tools/use-wall-presets";
import { WALL_PRESETS } from "../../../wardyn/copy/wall-presets";
import { audienceOf } from "../../../../lib/wall-preset-words";
import { WallPresetLine } from "./wall-preset-line";
import { AddTokenDialog, DISABLED_FILL } from "../steps/tools/setup-needed";
import { EffectivePolicyCard } from "./effective-policy-card";
import { useWallsSpec } from "./use-walls-spec";
import { AccessGroup } from "./groups/access-group";
import { LimitsGroup } from "./groups/limits-group";
import { RunGroup } from "./groups/run-group";
import { ToolsGroup } from "./groups/tools-group";
import { WhereGroup } from "./groups/where-group";
import { WorkGroup } from "./groups/work-group";
import { Notices } from "./notices";
import { changedFromOrigin } from "./provenance";
import { RawView } from "./raw-view";
import { BlockedGroups } from "./review-group";
import { docOnlyRows } from "./review-model";
import type { ReviewPreflight } from "./review-seams";
import { SaveAsDialog } from "./save-as-dialog";
import { useTemplateNeeds } from "./use-template-needs";

const VIEWS = [
  { value: "pretty", label: NR_REVIEW.VIEW_PRETTY },
  { value: "yaml", label: NR_REVIEW.VIEW_YAML },
  { value: "json", label: NR_REVIEW.VIEW_JSON },
] as const;
const AUTO_CHECK = { local: true, backendArm: false, modelArm: false };
const ONLY_ME: TemplatePublish = { org: false, groups: [], groups_unverified: false };

export interface ReviewScreenProps extends NewRunScreenProps {
  /** Seam: the Name dialog (E9) opens from here. Without it Launch has nothing to open. */
  onLaunch?: () => void;
  /** Seam: DS3-S2 `GET /me/drives`. The saver's own drives, left out of a shared template. */
  ownDriveIds?: ReadonlySet<string>;
  /** The person's drive catalogue, for the names and the team drives of the drives that load agent config. */
  driveCatalogue?: MeDriveCatalogue | null;
}

function setupTitle(intent: ReturnType<typeof useNewRunDraft>["intent"]): string | undefined {
  if (isServer(intent)) return NR_REVIEW.SETUP_APPLICATION_SERVER;
  if (intent.shape === "application") return NR_REVIEW.SETUP_APPLICATION;
  if (intent.shape === "environment") return NR_REVIEW.SETUP_ENVIRONMENT;
  if (intent.shape !== "agent_task") return undefined;
  return intent.experience === "background" ? NR_REVIEW.SETUP_AGENT_AUTONOMOUS : NR_REVIEW.SETUP_AGENT_INTERACTIVE;
}

const MARK_TONE = {
  danger: "border-danger/25 bg-danger-subtle text-danger",
  warning: "border-warning/30 bg-warning-subtle text-warning",
  success: "border-success/35 bg-success-subtle text-success",
} as const;

/** The status mark the group rows draw, with its word beside it: a mark, never a pill (the StepSection marker rule). */
function SetupMark({ tone }: { tone: keyof typeof MARK_TONE }) {
  const Icon = tone === "success" ? Check : CircleAlert;
  return (
    <span data-testid="review-status-mark" data-tone={tone} className="inline-flex items-center gap-1.5">
      <span aria-hidden="true" className={`grid size-[22px] place-items-center rounded-full border ${MARK_TONE[tone]}`}>
        <Icon className="size-3" />
      </span>
      {tone === "danger" ? NR_REVIEW.BADGE_ATTENTION : tone === "warning" ? NR_REVIEW.BADGE_CHECK : NR_REVIEW.BADGE_COMPLETE}
    </span>
  );
}

export function ReviewScreen({ location, go, onLaunch, ownDriveIds, driveCatalogue }: ReviewScreenProps) {
  const draft = useNewRunDraft();
  const dispatch = useNewRunDispatch();
  const announce = useAnnounce();
  const issues = useLocalIssues();
  const view = location.screen === "review" ? location.view : "pretty";

  const wire = React.useMemo(() => intentToWire(draft.intent), [draft.intent]);
  const checks = useIntentChecks({
    body: issues.length ? null : wire.body,
    selectionKey: "",
    identity: useDraftIdentity(),
    externalRevision: "",
    sourceRefreshPending: false,
    autoCheck: AUTO_CHECK,
    doorOpen: false,
    adoDoorOpen: false,
    recheckOnExpiry: true,
  });
  const pre = checks.preflightResult as PreflightResult | null as ReviewPreflight | null;
  // A refused window on the Mac is cleared here too (a level raised on Access refuses it), and the draft is checked again.
  useClearRefusedWindow({ field: checks.preflightField, text: checks.preflightError });
  const template = useTemplateNeeds(draft.origin, draft.intent);
  const gateway = useUIGateway();
  const shell = useShellSetupStatus();
  // One read of the person's walls for the Access group and the policy card, so their host counts always agree.
  const walls = useWallsSpec();
  // The wall preset chosen on the Tools step; Open says nothing. One no longer available stays chosen, as an error.
  const presets = useWallPresets();
  const presetId = draft.intent.wall_preset;
  const chosen = chosenPreset(presets, presetId);
  const memory = rememberedPreset(presetId ?? "");
  const gone = draft.guided.wallPresetGone;
  const presetGone = presetUnavailable(presets, presetId, gone);
  const presetName = chosen?.name ?? (gone && gone.id === presetId ? gone.name : memory?.name) ?? "";
  const presetAudience = chosen && presets ? audienceOf(chosen, presets.publish.group_labels) : (memory?.audience ?? "");
  // Harnesses no declared image carries together: the Harnesses step refuses them, and a draft that got here another way is held too.
  const roster = useLoaded(loadRoster);
  const ids = harnessIds(draft.intent);
  const macOSOffer = useMacOSOffer();
  const keptRead = useKeptMachines();
  const combination = roster.status === "ready" ? combinationReason(roster.value, ids, ids[0]) : undefined;

  const gate = (blockers: number) =>
    launchGateOpen({ blockers, preflight: checks.preflightRead, generation: checks.generation, now: Date.now() });
  // The tick is on the draft: the catalogue says whether the person is at their drive limit.
  const keepAsked = draft.intent.keep_work_folder === true;
  const keepDrives = useDriveCatalogue(pre?.runner_pool?.id ?? draft.intent.runner_pool_id, keepAsked);
  const create = keepDrives.catalogue?.create;
  // The unit the run is picked to run in, read again at each check: an offer, a waiting request or an approval changes the blocker.
  const runIn = useRunIn();
  // An open Limits field holding text the draft did not take: the draft still has the earlier figure.
  const [limitsInvalid, setLimitsInvalid] = React.useState(false);
  // A credential refusal is not a blocker: Launch's own refusal opens the provider's sign-in door.
  const refused = checks.preflightError === null || checks.preflightRefusal ? null : { text: checks.preflightError, reason: checks.preflightReason, field: checks.preflightField };
  // The drives that load agent config, and the organisation's switch for it: when it is off Review says which drives and offers to unmark them.
  const marked = markedDrives(draft, { attachments: pre?.attachments, catalogue: driveCatalogue });
  const offered = agentConfigRefusal(refused, marked);
  const refusal = refused && offered.text ? { ...refused, text: offered.text } : refused;
  const start = launchStart(draft, scheduledRuns(shell.status), Date.now());
  const inputs = {
    issues,
    limitsInvalid,
    startProblem: start?.problem ? startProblemText(start.problem, start.choice.repeat) : undefined,
    runIn: runInBlocker(draft.intent.run_in, runIn.choices, runIn.list),
    keepLimit: keepAsked && create?.reason === "limit_reached" ? { text: NR_FILES.KEEP_LIMIT(create.count, create.limit), hint: NR_FILES.KEEP_LIMIT_HINT } : undefined,
    unsupported: wire.unsupported,
    combination,
    macOSMinimum: macOSMinimumSentence(draft.intent, macOSOffer),
    keptReadFailed: !!draft.intent.machine && keptRead.status === "failed",
    templateNeeds: template.needs,
    templateUnread: template.unread,
    refusal,
    gatewayOff: isServer(draft.intent) && gateway.on === false,
    setupItems: missingSetup(pre ?? (checks.preflightRefusal && { setup_items: checks.preflightRefusal.setupItems }), checks.preview.result),
    refusalFixes: [...mcpRefusalFixes(refusal, pre?.access ?? checks.preview.result?.access, draft.intent), ...offered.fixes],
    wallPreset: presetId && presetId !== "open" ? { name: presetName, unavailable: presetGone } : undefined,
  };
  // An answer the server gave for this draft that is now over a minute old, as against no answer yet.
  const expired = checks.preflightRead !== null && checks.preflightRead.generation === checks.generation && !gate(0);
  const blockers = buildBlockers({ ...inputs, stale: !gate(0), expired });
  const hard = blockers.filter((b) => b.kind !== "stale");
  const open = gate(hard.length);
  // A held start marks its row as needing attention (RunGroup), so the section says so too, never Complete.
  const held = startHeld(draft, scheduledRuns(shell.status)) !== null;
  // A repeating start makes a schedule, so the button says so.
  const repeating = !!start?.choice.repeat;
  // Only age holds Launch: pressing it asks the server again instead of doing nothing.
  const recheckOnLaunch = !open && !hard.length && !issues.length && expired && !checks.preflighting;

  const asked = React.useRef(false);
  const wasOpen = React.useRef(false);
  React.useEffect(() => {
    if (open && !wasOpen.current && asked.current) announce(NR_REVIEW.CHECKED_ANNOUNCE);
    wasOpen.current = open;
  }, [open, announce]);
  const checkAgain = () => {
    asked.current = true;
    if (template.unread) template.retry();
    void checks.preflight();
    void checks.preview.retry();
    gateway.recheck();
    keepDrives.reload();
    runIn.reload();
  };

  const [addingSecret, setAddingSecret] = React.useState<SetupItem | null>(null);
  const [asking, setAsking] = React.useState<{ unitId: string; offer: ElevationOffer }>();
  const [saveKind, setSaveKind] = React.useState<TemplateKind | null>(null);
  const [publish, setPublish] = React.useState<TemplatePublish | null>(null);
  // Which host lists of the walls the Access group draws a leave-out line for; the warning of any other list stays a notice.
  const [wallsLeftOut, setWallsLeftOut] = React.useState<readonly string[]>([]);
  const openSave = (kind: TemplateKind) => {
    setSaveKind(kind);
    templateSource.list().then((l) => setPublish(l.publish), () => setPublish(ONLY_ME));
  };
  const closeSave = () => {
    setSaveKind(null);
    setPublish(null);
  };
  const saved = (t: Template) => announce(NR_SAVE.SAVED(t.kind === "policy" ? NR_TEMPLATES.POLICY_BADGE : NR_SHAPE.TEMPLATE_LABEL));

  const group = { draft, pre, preview: checks.preview.result, go, dispatch };
  const docRows = docOnlyRows(draft.intent);
  const pool = pre?.runner_pool?.name;

  return (
    <StepShell
      eyebrow={NR_REVIEW.EYEBROW}
      title={NR_REVIEW.TITLE}
      lede={NR_REVIEW.LEDE}
      primary={{ label: repeating ? RUN_SCHEDULE.CREATE : NR_REVIEW.LAUNCH_RUN, onActivate: () => (open ? onLaunch?.() : checkAgain()), disabled: !open && !recheckOnLaunch, describedBy: BLOCKERS_ID, arrow: false, className: cn(DISABLED_FILL, "max-sm:order-3 max-sm:col-span-2 max-sm:h-11") }}
      phoneBar
      headingAside={
        <div role="group" aria-label={NR_REVIEW.VIEW_ARIA}>
          <Segmented<"pretty" | "yaml" | "json"> size="compact" value={view} options={[...VIEWS]} onChange={(v) => go({ screen: "review", view: v }, { replace: true })} />
        </div>
      }
      footerExtras={{
        start: (
          <>
            <Button type="button" variant="outline" onClick={() => openSave("template")}>{NR_REVIEW.SAVE_TEMPLATE}</Button>
            <Button type="button" variant="outline" onClick={() => openSave("policy")}>{NR_REVIEW.SAVE_POLICY}</Button>
          </>
        ),
        end: (
          <>
            {!open && !issues.length && <Button type="button" variant="outline" className="max-sm:order-1 max-sm:col-start-1" onClick={checkAgain}>{NR_REVIEW.CHECK_AGAIN}</Button>}
            {/* Below sm the two Save actions live here; from sm up they are the footer's own buttons. */}
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button type="button" variant="outline" aria-label={NR_REVIEW.MORE_ARIA} className="order-2 col-start-2 sm:hidden">
                  <MoreHorizontal className="size-4" aria-hidden /> {NR_REVIEW.MORE}
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onClick={() => openSave("template")}>{NR_REVIEW.SAVE_TEMPLATE}</DropdownMenuItem>
                <DropdownMenuItem onClick={() => openSave("policy")}>{NR_REVIEW.SAVE_POLICY}</DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </>
        ),
      }}
    >
      <Notices poolName={pool} slots={pre?.runner_pool_slots} applied={pre?.resources_applied} askedByYou={changedFromOrigin(draft, ["resources"])} warnings={pre?.warnings} warningContext={pre?.warning_context} diskCut={!!pre?.main_drive?.clamped_by && pre.main_drive.clamped_by !== "policy"} wallsLeftOut={wallsLeftOut} ungoverned={checks.preview.result?.ungoverned} />
      <BlockerList blockers={blockers} go={(loc: NewRunLocation) => go(loc)} onCheckAgain={issues.length ? undefined : checkAgain} onAdd={setAddingSecret} onRequestElevation={setAsking} onEdit={(apply) => dispatch({ type: "edit", apply })} checking={checks.preflighting} />
      <ElevationRequestDialog open={!!asking} onOpenChange={(o) => !o && setAsking(undefined)} unitId={asking?.unitId} offers={asking ? [asking.offer] : undefined} onSent={() => runIn.reload()} />
      {addingSecret && (
        <AddTokenDialog
          item={addingSecret}
          onClose={() => setAddingSecret(null)}
          // As Tools does after a door: say it, then ask the server again. The blocker goes when the server reports the secret stored.
          onSaved={() => { announce(NR_TOOLS.TOKEN_SAVED); setAddingSecret(null); checkAgain(); }}
        />
      )}
      {view === "pretty" && presetId && presetId !== "open" && (presetGone || chosen) && <WallPresetLine name={presetName} audience={presetAudience} unavailable={presetGone} go={go} />}
      {view === "pretty" && <WallsApplyLine walls={walls} />}
      {view === "pretty" && (
        <AgentConfigLine
          drives={marked}
          onChange={() => {
            // Files opens the first marked drive's Edit.
            dispatch({ type: "guided", patch: { openEditDrive: marked[0].id } });
            go({ screen: "step", step: "files" });
          }}
        />
      )}
      {view === "pretty" ? (
        <div className="grid items-start gap-3.5 lg:grid-cols-[minmax(0,1.7fr)_minmax(280px,0.8fr)]">
          {/* #3044: Review's groups are flat rows in the one section card the guided steps use. A blocker that names a
              group is red; a stale result alone blames none, so it is amber (#3043). */}
          <StepSection
            title={NR_REVIEW.SETUP_TITLE}
            description={setupTitle(draft.intent)}
            marker={<SetupMark tone={hard.length || held ? "danger" : blockers.length ? "warning" : "success"} />}
            className="overflow-hidden"
            bodyClassName="p-0"
          >
            <BlockedGroups.Provider value={groupsBlockedBy(hard)}>
              <RunGroup {...group} docRows={docRows.run} />
              <WhereGroup {...group} docRows={docRows.where} runIn={runIn} />
              <WorkGroup {...group} docRows={docRows.work} />
              <ToolsGroup {...group} docRows={docRows.tools} />
              <AccessGroup {...group} docRows={docRows.access} onLeftOut={setWallsLeftOut} walls={walls} />
              <LimitsGroup {...group} docRows={docRows.limits} onInvalid={setLimitsInvalid} />
            </BlockedGroups.Provider>
          </StepSection>
          {presetGone ? (
            <p className="rounded-xl border border-dashed border-border p-3 text-sm text-muted-foreground">{WALL_PRESETS.PREVIEW_PENDING}</p>
          ) : (
            <EffectivePolicyCard draft={draft} pre={pre} preview={checks.preview.result} walls={walls} />
          )}
        </div>
      ) : (
        <RawView intent={draft.intent} format={view} go={go} />
      )}
      {saveKind && publish && (
        <SaveAsDialog
          open
          onOpenChange={(o) => !o && closeSave()}
          kind={saveKind}
          intent={draft.intent}
          // A start time is no part of a saved template.
          hasBlockers={hard.some((b) => b.id !== "local:start")}
          publish={publish}
          ownDriveIds={ownDriveIds}
          markedFor={(intent) => markedDrives({ ...draft, intent }, { attachments: pre?.attachments, catalogue: driveCatalogue })}
          startLeftOut={draft.guided.startLeftOut}
          onSaved={saved}
        />
      )}
    </StepShell>
  );
}
