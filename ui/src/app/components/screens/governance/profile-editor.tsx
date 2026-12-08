/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The profile editor — the in-place form the Governance screen opens over its
// profiles list (docs/design/governance-mock/index.html, states 2 and 3).
//
// It authors ONE saved object: a name, a ceiling, and the Limits section (three
// launch-mode doors plus, since 0.7.2, three integer ceilings). The ceiling is
// the SHIPPED policy document and source editor (profile-ceiling-policy.tsx:
// the shared read view, and PolicyPanel instance="policies" with its own
// templates, field help and SafetyMeter) — this file does not redraw any of it
// (prompt §3, "no second spec editor"), and the limits are a SECTION of the
// same form rather than a second card, because a second card implies a second
// write (§O Q3).
//
// Every product string comes from the copy modules. This file adds none.
import { nonNegativeInt } from "../../../lib/format";
import * as React from "react";
import { setup as setupApi } from "../../../lib/api/setup";
import { HttpError, PendingChangeError } from "../../../lib/api/core";
import { governance as api, isGrantBoundError, type AutonomyRubric, type GovernanceEffective, type GovernanceLimits, type GovernanceUnit, type GovernanceUnitInput } from "../../../lib/api/governance";
import { getErrorMessage } from "../../../lib/format";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import { BACKGROUND_WATCH_DOOR, GOVERNANCE as GOV, LIMITS_CHIP, MEMBER_DRIVE_DOOR, RUN_LIMITS as RL, RUN_LIMIT_UNITS, runLimitUnit } from "../../../lib/governance-copy";
import { KEEP_POLICY } from "../../wardyn/copy/keep-machine";
import { ScheduledRunsDoorRow } from "./limits-schedule-autonomy";
import { PEOPLE } from "../../../lib/people-access-copy";
import type { GovernanceChange, PolicyContact, RunPolicySpec, SetupModelProvider } from "../../../lib/types";
import type { StorageEnforcement } from "../../../lib/api/drives";
import { isUncappedEnforcement } from "../drives/display";
import { PROVIDERS } from "../../../lib/workspace-providers-copy";
import { FormActions, SectionAnchors } from "../../wardyn/form-actions";
import { DurationField } from "../../wardyn/duration-field";
import { Input } from "../../ui/input";
import { makeMono, Mono } from "../../wardyn/code-block";
import { safeRequestHref } from "../../wardyn/policy-remedy";
import { Field, fieldHintId, Switch } from "../../wardyn/form-primitives";
import { specToSource, type PolicySourceFormat } from "../../wardyn/policy-document/policy-source";
import { minimalSpec, parseSpec } from "../../wardyn/policy-panel";
import { AllowedModelsRow, ALLOWED_MODELS_KEY } from "./allowed-models";
import { DenyListRow } from "./deny-list-strip";
import { Note, withMono } from "./display";
import {
  asOverlay,
  BASE_DEPLOYMENT,
  BASE_NONE,
  baseOptions,
  BasePicker,
  CEILING_FIELDS,
  composeRefusalTitle,
  EffectiveView,
  LIMIT_FIELDS,
  OverlayRows,
  seedOverlayLimits,
} from "./profile-overlay";
import { ProfileCeilingPolicy } from "./profile-ceiling-policy";
import { ProfileRubric } from "./profile-rubric";
import { UnitDeciders } from "./unit-deciders";
import { UnitEgressCandidate } from "./unit-egress-candidate";
import { DomainReasons, reasonsToSend, refusedEntries, sendsReasons } from "./domain-reasons";
import { DOMAIN_REASONS } from "../../wardyn/copy/domain-reasons";
import { LIST_SOURCE } from "../../wardyn/copy/list-sources";
import { bindingFor, ListBoundKnob, ListReasons } from "./list-bound-knob";
import { DECIDERS } from "../../wardyn/copy/deciders";
import type { GovernanceDeciders } from "../../../lib/api/deciders";

// A number field renders blank at 0/undefined — 0 IS "unlimited" for all three
// rows below, not a value worth spelling out in the input (storage-tab.tsx's
// numberField precedent).
const numberField = (v: number | undefined): number | "" => (v ? v : "");

// RL-14: the run-limit fields are seconds on the wire (types.RunLimits) but
// the packet's own examples are whole days/hours/minutes, so LimitDurationRow
// below converts between the two rather than asking an admin to type seconds.
// The knobs a list source can keep (egresslist.Knob).
const LIST_KNOBS = ["allowed_domains", "denied_domains"] as const;
const SEC_PER_MINUTE = 60;
const SEC_PER_HOUR = 3600;
const SEC_PER_DAY = 86400;

// The prefill for a NEW profile is the panel's own Minimal template — the same
// const policies.tsx's create editor starts from, so there is no second
// hand-maintained starter to drift.
const STARTER_SPEC: RunPolicySpec = minimalSpec();

// `https:` and `mailto:` are literals in the contact strings, so they render mono.
const withContactMono = makeMono(["https:", "mailto:"]);

// A ceiling opens as generated YAML; from there it is whatever the admin types.
const specText = (spec: RunPolicySpec): string => specToSource(spec);

export function ProfileEditor({
  profile,
  profiles = [],
  disabled: readOnly,
  onCancel,
  onSaved,
  onSubmitted,
  deciders, decidersSupported, unitNames, onDecidersChanged,
  deploymentCeiling,
  parentWalls,
}: {
  /** The profile being edited, or null for a new one. */
  profile: GovernanceUnit | null;
  /** Every profile, for the base picker and an overlay's inherited values. */
  profiles?: GovernanceUnit[];
  /** The Default unit's effective ceiling: what a profile built on the deployment ceiling inherits. */
  deploymentCeiling?: RunPolicySpec;
  /** The parent's effective ceiling and limits when the parent is outside `profiles` (a unit admin's subtree root). */
  parentWalls?: GovernanceEffective;
  disabled: boolean;
  onCancel: () => void;
  /** Hands the write's OMISSION warnings up: the screen renders them after the
   *  save, non-blocking, which is Q6's adopted variant. */
  onSaved: (warnings: string[]) => void;
  /** The write was held for a second person (202): nothing is saved yet. */
  /** The notes the held change carries, for the screen to show beside the submitted note. */
  onSubmitted: (notes: string[], change: GovernanceChange) => void;
  deciders?: GovernanceDeciders[];
  decidersSupported?: boolean;
  unitNames?: Record<string, string>;
  onDecidersChanged?: () => void | Promise<unknown>;
}) {
  const [name, setName] = React.useState(profile?.name ?? "");
  // A composed profile stores `{}` as its ceiling; going standalone starts from the starter.
  // A knob a list source keeps is not in the ceiling the admin edits: the list owns it, and Save sends the stored value.
  const keptKnobs = LIST_KNOBS.filter((k) => bindingFor(profile?.list_bindings, k));
  const keptFields = Object.fromEntries(keptKnobs.map((k) => [k, bindingFor(profile?.list_bindings, k)!.source]));
  const keptCeiling = profile?.overlay ? profile.effective?.ceiling : profile?.ceiling;
  const editableText = (c: RunPolicySpec): string => {
    const rest = { ...c };
    for (const k of keptKnobs) delete rest[k];
    return specText(rest);
  };
  const withKept = (c: RunPolicySpec): RunPolicySpec => {
    const out = { ...c };
    for (const k of keptKnobs) {
      const stored = keptCeiling?.[k];
      if (stored != null) out[k] = stored;
      else delete out[k];
    }
    return out;
  };
  const [spec, setSpec] = React.useState(() => editableText(profile && !profile.overlay ? profile.ceiling : STARTER_SPEC));
  const [format, setFormat] = React.useState<PolicySourceFormat>("yaml");
  // Composition: the base picker's value, and the two overlays as key-present-or-absent bags.
  const [base, setBase] = React.useState<string>(
    profile?.overlay ? (profile.parent_id ?? BASE_DEPLOYMENT) : BASE_NONE,
  );
  const [overlay, setOverlay] = React.useState<Record<string, unknown>>(() => ({ ...(profile?.overlay ?? {}) }));
  const [overlayLimits, setOverlayLimits] = React.useState<Record<string, unknown>>(() => ({
    ...(profile?.overlay_limits ?? {}),
  }));
  const composed = base !== BASE_NONE;
  // A standalone profile saves what its source parses to NOW; one that does not parse cannot be saved.
  const ceiling = React.useMemo(() => {
    if (composed) return null;
    const r = parseSpec(spec, format);
    return r.ok ? { ...r, spec: withKept(r.spec) } : r;
    // withKept reads only the profile's kept knobs, which do not change while the editor is open
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [composed, spec, format]);
  const baseProfile = profiles.find((p) => p.id === base);
  // A profile built on the deployment ceiling is saved under the Default unit, so it inherits Default's
  // effective ceiling. GET /policies/default answers the signed-in person's own ceiling, which their own
  // profile may narrow, so it is not what such a profile inherits. A base the viewer cannot list (a unit
  // admin's subtree root under a unit outside their scope) inherits the parent walls the snapshot carries.
  const outside = base === profile?.parent_id ? parentWalls : undefined;
  const deployment = base === BASE_DEPLOYMENT ? deploymentCeiling : outside?.ceiling;
  const inheritedCeiling = (baseProfile?.effective?.ceiling ?? deployment ?? {}) as unknown as Record<string, unknown>;
  // Default holds no limits, so only a listed base or the walls of a parent outside the list carry any.
  const inheritedLimits = (baseProfile?.effective?.limits ?? outside?.limits ?? {}) as Record<string, unknown>;
  const [limits, setLimits] = React.useState<GovernanceLimits>(profile?.limits ?? {});
  const [limitsMoved, setLimitsMoved] = React.useState(false);
  const [limitsFolded, setLimitsFolded] = React.useState(false);
  const [saving, setSaving] = React.useState(false);
  // Read-only while the save is in flight as well: its answer closes the editor, so an edit made meanwhile would vanish.
  const disabled = readOnly || saving;
  // The four access-request fields (M3 S5), kept as typed; save trims them.
  const [contact, setContact] = React.useState<Required<PolicyContact>>({
    owner: profile?.contact?.owner ?? "",
    email: profile?.contact?.email ?? "",
    request_url: profile?.contact?.request_url ?? "",
    request_text: profile?.contact?.request_text ?? "",
  });
  const [urlRefused, setUrlRefused] = React.useState(false);
  // `title` is set only for the grant-bound refusal: the console contributes a
  // heading over the SERVER's message there (§7.4). Every other failure renders
  // the message alone — a frozen sentence would be less specific than what the
  // server already said.
  const [error, setError] = React.useState<{ title?: string; message: string } | null>(null);
  // The written reasons for broad allowlist entries, and the entries the last refusal said need one.
  const [reasons, setReasons] = React.useState<Record<string, string>>(() => ({ ...(profile?.domain_reasons ?? {}) }));
  const [refused, setRefused] = React.useState<string[]>([]);
  // The allowlist the reasons are keyed by: the overlay's for a composed profile, the ceiling's otherwise.
  const allowlist: string[] = composed
    ? Array.isArray(overlay.allowed_domains) ? (overlay.allowed_domains as string[]) : []
    : ceiling?.ok ? (ceiling.spec.allowed_domains ?? []) : [];
  const storedAllowlist: string[] = !profile ? [] : profile.overlay ? (profile.overlay.allowed_domains ?? []) : (profile.ceiling?.allowed_domains ?? []);
  // The AUTHORING daemon's disk-cap driver (§6.2) — read once, the same call
  // the /providers Storage tab makes, never a laptop's. Absent (older daemon,
  // no runner detected) reads as "can enforce": no warning, and so does every
  // word but `none` — see isUncappedEnforcement, which both surfaces share.
  const [modelProviders, setModelProviders] = React.useState<SetupModelProvider[] | undefined>(undefined);
  const [enforcement, setEnforcement] = React.useState<StorageEnforcement | undefined>(undefined);
  React.useEffect(() => {
    let alive = true;
    void setupApi.getSetupStatus().then((s) => {
      if (!alive) return;
      setEnforcement(s.runner.ephemeral_disk_enforcement);
      const providers = s.unreachable ? undefined : s.model_providers;
      setModelProviders(providers);
      // A new, untouched profile re-opens on the starter that follows the providers.
      if (!profile) {
        const seeded = specText(minimalSpec(providers));
        setSpec((prev) => (prev === specText(STARTER_SPEC) ? seeded : prev));
        if (opened.current.spec === specText(STARTER_SPEC)) opened.current.spec = seeded;
      }
    });
    return () => {
      alive = false;
    };
    // read once on mount; `profile` only picks whether the starter is re-seeded
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  const dockerUncapped = isUncappedEnforcement(enforcement);

  // What the form opened with, per section, so the action bar can count what changed. The new-profile
  // starter follows the model providers once they load; that re-seed is not an edit.
  const opened = React.useRef({
    name: profile?.name ?? "",
    spec: spec,
    composition: JSON.stringify([base, overlay, overlayLimits]),
    limits: JSON.stringify(limits),
    contact: JSON.stringify(contact),
  });
  const changeCount = [
    name !== opened.current.name,
    !composed && spec !== opened.current.spec,
    JSON.stringify([base, overlay, overlayLimits]) !== opened.current.composition,
    JSON.stringify(limits) !== opened.current.limits,
    JSON.stringify(contact) !== opened.current.contact,
  ].filter(Boolean).length;
  // Leaving with edits that were not saved asks first; a save or a held change closes this editor. The fetched
  // data above is not an edit, and neither is the starter re-seeding itself once the providers are known.
  const reseeded = !profile && modelProviders !== undefined && spec === specText(minimalSpec(modelProviders));
  const edited = JSON.stringify({ name, spec: reseeded ? specText(STARTER_SPEC) : spec, base, overlay, overlayLimits, limits, contact }, null, 2);
  const initial = React.useRef(edited).current;
  useUnsavedGuard("profile-editor", edited !== initial, () => edited);

  // Narrow is on for the models and the box is empty: there is nothing to save for it.
  const narrowedModels = overlayLimits[ALLOWED_MODELS_KEY];
  const narrowsToNothing = composed && Array.isArray(narrowedModels) && narrowedModels.length === 0;
  // The Deciders section saves on its own, and this editor closes on its own save: Save waits until those rules are
  // saved or discarded, and the section is read-only while this save is out.
  const [decidersDirty, setDecidersDirty] = React.useState(false);

  const save = async () => {
    const parsed = ceiling;
    if (parsed && !parsed.ok) {
      setError({ message: parsed.message });
      return;
    }
    // The server refuses a bad request_url too, but a javascript: value should
    // never leave the browser, so the scheme is re-checked here first.
    const trimmed = Object.fromEntries(
      Object.entries(contact).map(([k, v]) => [k, v.trim()]),
    ) as Required<PolicyContact>;
    if (trimmed.request_url && !safeRequestHref(trimmed.request_url)) {
      setUrlRefused(true);
      return;
    }
    setSaving(true);
    setError(null);
    try {
      const anyContact = Object.values(trimmed).some(Boolean);
      // Omit the contact when there is none and none to clear, so a save never rewrites it.
      const contactField = anyContact
        ? { contact: Object.fromEntries(Object.entries(trimmed).filter(([, v]) => v)) as PolicyContact }
        : profile?.contact
          ? { contact: null }
          : {};
      // A composed profile states its policy ONLY in the overlays and stores an empty ceiling and
      // limits. An empty limits overlay is sent as null: absent would keep a stored one. Leaving a
      // base sends null for the overlay, which clears the base and limits with it. A standalone
      // profile that was never composed sends none of the three, as before.
      // An empty models list narrows nothing, so it is never sent (Narrow on with an empty box cannot be saved).
      const { [ALLOWED_MODELS_KEY]: emptyModels, ...rest } = overlayLimits;
      const sendable = Array.isArray(emptyModels) && emptyModels.length === 0 ? rest : overlayLimits;
      const input: GovernanceUnitInput = composed
        ? {
            name: name.trim(),
            ceiling: {} as RunPolicySpec,
            limits: {},
            parent_id: baseProfile?.id ?? null,
            overlay: asOverlay(overlay),
            overlay_limits: Object.keys(sendable).length > 0 ? sendable : null,
            ...contactField,
          }
        : {
            name: name.trim(),
            ceiling: parsed?.ok ? parsed.spec : STARTER_SPEC,
            limits,
            ...(profile?.overlay ? { parent_id: null, overlay: null, overlay_limits: null } : {}),
            ...contactField,
          };
      // The reasons are sent whole when there are any to keep or to clear; absent keeps the stored ones.
      const toSend = reasonsToSend(allowlist, reasons);
      if (sendsReasons(toSend, profile?.domain_reasons)) input.domain_reasons = toSend;
      const res = profile ? await api.updateProfile(profile.id, input) : await api.createProfile(input);
      onSaved(res.warnings);
    } catch (e) {
      if (e instanceof PendingChangeError) {
        onSubmitted(e.change.diff?.notes ?? [], e.change);
        return;
      }
      setRefused(refusedEntries(e));
      // A refusal the SERVER composed is rendered verbatim — it names the
      // failing leg, the grant, the host and the two TTLs, all of which a
      // frozen sentence would have had to drop (§7.4). SAVE_ERROR is for the
      // other failure: no answer at all (the mock's state 3).
      setError(
        isGrantBoundError(e)
          ? { title: GOV.GRANT_BOUND_TITLE, message: getErrorMessage(e) }
          : e instanceof HttpError && composeRefusalTitle(e.reason, e.message)
            ? { title: composeRefusalTitle(e.reason, e.message), message: e.message }
          : e instanceof HttpError
            ? { message: e.message }
            : { message: GOV.SAVE_ERROR },
      );
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="border-t border-border px-6 py-5" data-testid="governance-profile-editor">
      <h3 className="text-sm font-medium text-foreground">
        {profile ? GOV.EDITOR_TITLE_EDIT(profile.name) : GOV.EDITOR_TITLE_NEW}
      </h3>

      <SectionAnchors
        items={[
          { id: "governance-section-ceiling", label: GOV.CEILING_TITLE },
          { id: "governance-section-limits", label: GOV.LIMITS_TITLE },
          { id: "governance-section-deciders", label: DECIDERS.TITLE },
          { id: "governance-section-contact", label: GOV.CONTACT_TITLE },
        ]}
      />

      <div className="mt-4">
        <Field label={GOV.FIELD_NAME} htmlFor="governance-profile-name" hint={GOV.NAME_HINT} required>
          <Input
            id="governance-profile-name"
            value={name}
            onChange={(e) => setName(e.target.value)}
            disabled={disabled}
            autoComplete="off"
            required
          />
        </Field>
      </div>

      <div className="mt-4">
        <Field label={GOV.FIELD_BASE} htmlFor="governance-profile-base" hint={GOV.BASE_HINT}>
          <BasePicker
            value={base}
            options={baseOptions(profile, profiles)}
            disabled={disabled}
            onChange={(next) => {
              // Composing a standalone profile moves its limits into the overlay (the save sends
              // an empty `limits`), so nothing is lost silently. A new profile moves whatever
              // its standalone section already holds; an untouched one holds nothing.
              if (
                base === BASE_NONE &&
                next !== BASE_NONE &&
                Object.keys(overlayLimits).length === 0 &&
                (profile || Object.keys(limits).length > 0)
              ) {
                const moved = seedOverlayLimits(limits);
                if (Object.keys(moved).length > 0) {
                  setOverlayLimits(moved);
                  setLimitsMoved(true);
                }
              }
              // Going standalone from a composed profile folds what binds today (base plus
              // narrowing) into the standalone policy and limits; otherwise the save would
              // send the starter ceiling and empty limits, widening the profile silently.
              if (base !== BASE_NONE && next === BASE_NONE && profile?.overlay && profile.effective) {
                setSpec(editableText(profile.effective.ceiling));
                setLimits({ ...profile.effective.limits });
                setLimitsFolded(true);
              }
              setBase(next);
            }}
          />
        </Field>
      </div>

      <section id="governance-section-ceiling" className="mt-6 scroll-mt-4">
        <h4 className="text-body font-medium text-foreground">{GOV.CEILING_TITLE}</h4>
        <p className="mt-0.5 max-w-[82ch] text-body text-muted-foreground">{GOV.CEILING_LEAD}</p>
        {composed ? (
          <>
            <p className="mt-0.5 max-w-[82ch] text-body text-muted-foreground">{GOV.OVERLAY_LEAD}</p>
            <OverlayRows
              idPrefix="governance-overlay"
              fields={CEILING_FIELDS}
              value={overlay}
              inherited={inheritedCeiling}
              disabled={disabled}
              onChange={setOverlay}
              bound={profile?.list_bindings}
            />
          </>
        ) : (
          <>
        {/* #1200 §3a's "Allowed barriers" control (the same min_confinement_class
            floor the source carries), then the ceiling itself: read first,
            edited on "Edit policy". */}
        {/* The policy's own editor takes no disabled flag: the fieldset keeps it read-only while the save is in flight. */}
        {LIST_KNOBS.map((knob) => {
          const kept = bindingFor(profile?.list_bindings, knob);
          const entries = knob === "allowed_domains" ? profile?.ceiling.allowed_domains : profile?.ceiling.denied_domains;
          if (!kept) {
            // Beside a kept knob, the other one says it is still edited here (the mock's State 24).
            return keptKnobs.length > 0 && (
              <div key={knob} className="mt-3 space-y-1" data-testid={`governance-ceiling-${knob}-not-kept`}>
                <p className="text-body font-medium text-foreground">{LIST_SOURCE.KNOB[knob]}</p>
                {entries && entries.length > 0 && (
                  <p className="font-mono text-body text-foreground [overflow-wrap:anywhere]" data-testid={`governance-ceiling-${knob}-entries`}>
                    {entries.join(", ")}
                  </p>
                )}
                <p className="text-meta text-muted-foreground">{LIST_SOURCE.NOT_KEPT}</p>
              </div>
            );
          }
          return <ListBoundKnob key={knob} label={LIST_SOURCE.KNOB[knob]} entries={entries ?? []} binding={kept} testId={`governance-ceiling-${knob}-kept`} />;
        })}
        <fieldset disabled={saving} className="m-0 min-w-0 border-0 p-0">
        <ProfileCeilingPolicy
          source={spec}
          format={format}
          onSourceChange={setSpec}
          onFormatChange={setFormat}
          disabled={disabled}
          modelProviders={modelProviders}
          keptFields={keptFields}
          asSaved={withKept}
        />
        </fieldset>
        <p className="mt-2 text-xs text-muted-foreground">{GOV.GRADE_NOTE}</p>
          </>
        )}
        {bindingFor(profile?.list_bindings, "allowed_domains") ? (
          <ListReasons entries={storedAllowlist} reasons={profile?.domain_reasons ?? {}} />
        ) : (
        <DomainReasons
          owner={name.trim() || (profile?.name ?? "")}
          placeholder={DOMAIN_REASONS.PLACEHOLDER_UNIT}
          entries={allowlist}
          stored={storedAllowlist}
          storedReasons={profile?.domain_reasons ?? {}}
          reasons={reasons}
          refused={refused}
          disabled={disabled}
          onChange={setReasons}
        />
        )}
      </section>

      <section id="governance-section-limits" className="mt-6 scroll-mt-4">
        <h4 className="text-body font-medium text-foreground">{GOV.LIMITS_TITLE}</h4>
        <p className="mt-0.5 max-w-[82ch] text-body text-muted-foreground">{GOV.LIMITS_LEAD}</p>
        {composed ? (
          <>
            {limitsMoved && (
              <p className="mt-2 max-w-[82ch] text-body text-muted-foreground" data-testid="governance-limits-moved">
                {GOV.OVERLAY_LIMITS_MOVED}
              </p>
            )}
            <OverlayRows
              idPrefix="governance-overlay-limit"
              fields={LIMIT_FIELDS}
              value={overlayLimits}
              inherited={inheritedLimits}
              disabled={disabled}
              onChange={setOverlayLimits}
            />
          </>
        ) : (
          <>
        {limitsFolded && (
          <p className="mt-2 max-w-[82ch] text-body text-muted-foreground" data-testid="governance-limits-folded">
            {GOV.PROFILE_FOLDED}
          </p>
        )}
        <LimitRow
          label={GOV.LIMIT_EXEC_LABEL}
          hint={withMono(GOV.LIMIT_EXEC_HINT)}
          checked={!!limits.deny_task_mode_exec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_task_mode_exec: v }))}
        />
        <LimitRow
          label={GOV.LIMIT_INTERACTIVE_LABEL}
          hint={`${GOV.LIMIT_INTERACTIVE_HINT} ${GOV.LIMIT_INTERACTIVE_INBOUND} ${GOV.LIMIT_INTERACTIVE_OPEN}`}
          checked={!!limits.deny_interactive}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_interactive: v }))}
        />
        <LimitRow
          label={LIMITS_CHIP.UI_APPS}
          hint={`${GOV.LIMIT_UI_APPS_HINT} ${GOV.LIMIT_UI_APPS_OPEN}`}
          checked={!!limits.deny_ui_apps}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_ui_apps: v }))}
        />
        <LimitRow
          label={BACKGROUND_WATCH_DOOR.LABEL}
          hint={BACKGROUND_WATCH_DOOR.HINT}
          checked={!!limits.deny_background_desktop_watch}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_background_desktop_watch: v }))}
        />
        <LimitRow
          label={KEEP_POLICY.LABEL}
          hint={KEEP_POLICY.HINT}
          checked={!!limits.deny_kept_machines}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_kept_machines: v }))}
        />
        <ScheduledRunsDoorRow limits={limits} disabled={disabled} onChange={setLimits} />
        {/* The user-drive door (0.7 user drives, §5 #5). Its two strings live
            in governance-prompt.md §7.2 and governance-copy.ts, never in the
            drives module: the security admin's authority over drives is this
            row and nothing else, /drives itself being SUPER. */}
        <LimitRow
          label={GOV.LIMIT_DRIVE_LABEL}
          hint={GOV.LIMIT_DRIVE_HINT}
          checked={!!limits.deny_user_drive}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_user_drive: v }))}
        />
        <LimitRow
          label={MEMBER_DRIVE_DOOR.LABEL}
          checked={!!limits.deny_member_drives}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, deny_member_drives: v }))}
        />
        {/* R4/F032: three integer limits, one row shape (a Switch has no
            number to carry). 0 = unlimited on every one, stated in each
            hint. The ephemeral row (and only it) carries the Docker uncapped
            warning the Storage tab already renders under its own two disk
            fields — same string, never a second copy. */}
        <LimitNumberRow
          id="governance-limit-concurrent"
          label={GOV.LIMIT_CONCURRENT_LABEL}
          hint={GOV.LIMIT_CONCURRENT_HINT}
          value={limits.max_concurrent_runs}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_concurrent_runs: v }))}
        />
        <LimitNumberRow
          id="governance-limit-ephemeral"
          label={GOV.LIMIT_EPHEMERAL_LABEL}
          hint={GOV.LIMIT_EPHEMERAL_HINT}
          value={limits.max_ephemeral_disk_mib}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_ephemeral_disk_mib: v }))}
          warning={dockerUncapped ? PROVIDERS.DOCKER_UNCAPPED_WARN : undefined}
        />
        <LimitNumberRow
          id="governance-limit-drive-size"
          label={GOV.LIMIT_DRIVE_SIZE_LABEL}
          hint={GOV.LIMIT_DRIVE_SIZE_HINT}
          value={limits.max_drive_size_mib}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_drive_size_mib: v }))}
        />
        <LimitNumberRow
          id="governance-limit-model-tokens"
          label={GOV.LIMIT_MODEL_TOKENS_LABEL}
          hint={GOV.LIMIT_MODEL_TOKENS_HINT}
          value={limits.max_run_model_tokens}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_run_model_tokens: v }))}
        />
        <LimitNumberRow
          id="governance-limit-model-rpm"
          label={GOV.LIMIT_MODEL_RPM_LABEL}
          hint={GOV.LIMIT_MODEL_RPM_HINT}
          value={limits.max_run_model_requests_per_minute}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_run_model_requests_per_minute: v }))}
        />
        {/* A blank box is no limit and there is no deny-all, so the key is left out rather than sent empty. */}
        <AllowedModelsRow
          value={limits.allowed_models ?? []}
          disabled={disabled}
          onChange={(models) =>
            setLimits(({ allowed_models: _drop, ...rest }) => (models.length > 0 ? { ...rest, allowed_models: models } : rest))
          }
        />
        <DenyListRow
          which="components"
          value={limits.deny_components ?? []}
          disabled={disabled}
          onChange={(ids) => setLimits(({ deny_components: _drop, ...rest }) => (ids.length > 0 ? { ...rest, deny_components: ids } : rest))}
        />
        <DenyListRow
          which="providers"
          value={limits.deny_model_providers ?? []}
          disabled={disabled}
          onChange={(ids) => setLimits(({ deny_model_providers: _drop, ...rest }) => (ids.length > 0 ? { ...rest, deny_model_providers: ids } : rest))}
        />
          </>
        )}
      </section>

      {/* RL-14 (0.8, #579): the lease and wait bounds (long-holds-design.md
          rev 4 §2.2). A separate section from Limits above — those are doors
          and quotas a run either may or may not open; these are TIME bounds,
          and share one gate (user_changes_limits) none of the doors do. */}
      {!composed && (
      <section className="mt-6">
        <h4 className="text-body font-medium text-foreground">{RL.SECTION_TITLE}</h4>
        <LimitDurationRow
          id="governance-limit-max-end"
          label={RL.MAX_END_LABEL}
          hint={RL.MAX_END_HINT}
          unitSec={SEC_PER_DAY}
          valueSec={limits.max_end_ahead_sec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_end_ahead_sec: v }))}
        />
        <LimitDurationRow
          id="governance-limit-default-end"
          label={RL.DEFAULT_END_LABEL}
          unitSec={SEC_PER_DAY}
          valueSec={limits.default_end_sec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, default_end_sec: v }))}
        />
        <LimitRow
          label={RL.ALLOW_NO_END_LABEL}
          hint={RL.ALLOW_NO_END_HINT}
          checked={!!limits.allow_no_end}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, allow_no_end: v }))}
        />
        <LimitDurationRow
          id="governance-limit-max-wait"
          label={RL.MAX_WAIT_LABEL}
          hint={RL.MAX_WAIT_HINT}
          unitSec={SEC_PER_HOUR}
          valueSec={limits.max_wait_sec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, max_wait_sec: v }))}
        />
        <LimitDurationRow
          id="governance-limit-default-wait"
          label={RL.DEFAULT_WAIT_LABEL}
          unitSec={SEC_PER_HOUR}
          valueSec={limits.default_wait_sec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, default_wait_sec: v }))}
        />
        <LimitRow
          label={RL.USER_CHANGES_LABEL}
          hint={RL.USER_CHANGES_HINT}
          checked={!!limits.user_changes_limits}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, user_changes_limits: v }))}
        />
        <LimitDurationRow
          id="governance-limit-pause-idle"
          label={RL.PAUSE_IDLE_LABEL}
          hint={RL.PAUSE_IDLE_HINT}
          unitSec={SEC_PER_MINUTE}
          valueSec={limits.pause_idle_after_sec}
          disabled={disabled}
          onChange={(v) => setLimits((l) => ({ ...l, pause_idle_after_sec: v }))}
        />
      </section>
      )}

      {composed ? (
        // A row left at "no cap" is an absent key, which is exactly an un-narrowed overlay field.
        <ProfileRubric
          value={(overlayLimits.autonomy_rubric ?? {}) as AutonomyRubric}
          disabled={disabled}
          onChange={(rubric) =>
            setOverlayLimits(({ autonomy_rubric: _drop, ...rest }) =>
              Object.values(rubric).some(Boolean) ? { ...rest, autonomy_rubric: rubric } : rest,
            )
          }
        />
      ) : (
        <ProfileRubric
          value={limits.autonomy_rubric ?? {}}
          disabled={disabled}
          onChange={(rubric) => setLimits((l) => ({ ...l, autonomy_rubric: rubric }))}
        />
      )}

      {/* Read-only, as of the last save: a composed profile's binding policy is its base, narrowed. */}
      {profile?.overlay && composed && <EffectiveView profile={profile} />}

      <UnitDeciders profile={profile} profiles={profiles} deciders={deciders} supported={decidersSupported} unitNames={unitNames} disabled={readOnly} onChanged={onDecidersChanged} profileSaving={saving} onDirtyChange={setDecidersDirty} />
      <UnitEgressCandidate profile={profile} profiles={profiles} disabled={readOnly} onChanged={onDecidersChanged} />
      <section id="governance-section-contact" className="mt-6 scroll-mt-4" data-testid="governance-profile-contact">
        <h4 className="text-body font-medium text-foreground">{GOV.CONTACT_TITLE}</h4>
        <p className="mt-0.5 max-w-[62ch] text-xs text-muted-foreground">{GOV.CONTACT_LEAD}</p>
        <div className="mt-3 grid gap-3 sm:grid-cols-2">
          <Field label={GOV.CONTACT_OWNER} htmlFor="governance-contact-owner" hint={GOV.CONTACT_OWNER_HINT}>
            <Input
              id="governance-contact-owner"
              value={contact.owner}
              onChange={(e) => setContact((c) => ({ ...c, owner: e.target.value }))}
              disabled={disabled}
              autoComplete="off"
            />
          </Field>
          <Field label={GOV.CONTACT_EMAIL} htmlFor="governance-contact-email" hint={GOV.CONTACT_EMAIL_HINT}>
            <Input
              id="governance-contact-email"
              type="email"
              value={contact.email}
              onChange={(e) => setContact((c) => ({ ...c, email: e.target.value }))}
              disabled={disabled}
              autoComplete="off"
            />
          </Field>
          <Field label={GOV.CONTACT_URL} htmlFor="governance-contact-url" hint={withContactMono(GOV.CONTACT_URL_HINT)}>
            <Input
              id="governance-contact-url"
              value={contact.request_url}
              onChange={(e) => {
                setUrlRefused(false);
                setContact((c) => ({ ...c, request_url: e.target.value }));
              }}
              disabled={disabled}
              autoComplete="off"
              aria-invalid={urlRefused || undefined}
              aria-describedby={fieldHintId("governance-contact-url")}
            />
            {urlRefused && (
              <p role="alert" className="text-xs text-danger">
                {withContactMono(GOV.CONTACT_URL_REFUSED)}
              </p>
            )}
          </Field>
          <Field label={GOV.CONTACT_TEXT} htmlFor="governance-contact-text" hint={GOV.CONTACT_TEXT_HINT}>
            <Input
              id="governance-contact-text"
              value={contact.request_text}
              onChange={(e) => setContact((c) => ({ ...c, request_text: e.target.value }))}
              disabled={disabled}
              autoComplete="off"
            />
          </Field>
        </div>
      </section>

      {error && (
        <Note tone="red" role="alert">
          {error.title && <b className="font-semibold">{error.title}</b>}
          {/* The server's own prose, verbatim — mono because it names wire
              values (grant kinds, secrets, hosts, TTLs). */}
          <Mono className="text-inherit">{error.message}</Mono>
        </Note>
      )}

      {/* The surface's ONE `default` button while the editor is open — the add-assignment form below
          collapses and takes its teal with it. */}
      <FormActions
        changeCount={changeCount}
        onCancel={onCancel}
        onSave={save}
        saving={saving}
        saveDisabled={disabled || decidersDirty || !name.trim() || ceiling?.ok === false || narrowsToNothing}
        saveNote={decidersDirty ? DECIDERS.PROFILE_SAVE_HELD : undefined}
        saveLabel={GOV.SAVE}
        cancelLabel={PEOPLE.CANCEL}
      />
    </div>
  );
}

// One limit: the switch, its label, and the sentence saying why a ceiling
// cannot reach that launch mode.
//
// The switch itself lives in wardyn/form-primitives.tsx, shared across
// screens. This row is still local: it is the LIMITS layout (switch beside a
// label and a sentence), not a form field, and nothing else renders that shape.
function LimitRow({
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
function LimitNumberRow({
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
function LimitDurationRow({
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
