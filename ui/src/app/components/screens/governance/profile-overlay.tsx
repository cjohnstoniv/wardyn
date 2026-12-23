/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The composition half of the profile editor (0.8.6, mock packet M3 S5): the
// base picker, the per-field overlay rows and the read-only effective view.
//
// An overlay field is OPT-IN. A row's Narrow switch adds its key to the overlay
// object and turning it off deletes the key, so an untouched field is ABSENT on
// the wire, never an empty list (an empty list narrows to nothing, and for
// methods the server refuses it). Keys the console has no row for are left in
// the overlay exactly as they were loaded.
//
// Every product string comes from governance-copy.ts. The only literals here
// are the field names themselves (wire keys, rendered mono) and On/Off.
import * as React from "react";
import type { CeilingOverlay, GovernanceLimits, GovernanceUnit, ListBinding } from "../../../lib/api/governance";
import { ALLOWED_MODELS, BACKGROUND_WATCH_DOOR, GOVERNANCE as GOV, LIMITS_CHIP, MEMBER_DRIVE_DOOR } from "../../../lib/governance-copy";
import type { ConfinementClass } from "../../../lib/types";
import { CC_ORDER } from "../../../lib/types";
import { Input } from "../../ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../../ui/select";
import { CC_META } from "../../wardyn/cc-meta";
import { MAC_BASES } from "../../wardyn/copy/mac-bases";
import { KEEP_POLICY } from "../../wardyn/copy/keep-machine";
import { SCHEDULE_DOOR } from "../../wardyn/copy/schedule-door";
import { DATA_OUT, type DataOutLevel } from "../../wardyn/copy/data-out";
import { DENY_LISTS } from "../../wardyn/copy/deny-lists";
import { Chip } from "../../wardyn/primitives";
import { Switch } from "../../wardyn/form-primitives";
import { Segmented } from "../../wardyn/segmented";
import { DENY_KEYS, DenyListStrip } from "./deny-list-strip";
import { ALLOWED_MODELS_KEY, ModelHintText, ModelReadsNote, NarrowEmptyError, ProviderModelStrip } from "./allowed-models";
import { limitChips, limitsBoundNothing } from "./limit-chips";
import { bindingFor, ListBoundKnob } from "./list-bound-knob";

// ---- the base graph -------------------------------------------------------

export const MAX_DEPTH = 3;
export const BASE_NONE = "none";
export const BASE_DEPLOYMENT = "deployment";

const byId = (profiles: GovernanceUnit[]) => new Map(profiles.map((p) => [p.id, p]));

// Profiles on the path from p to the deployment, p included. A visited guard
// keeps a corrupt cycle from looping the render.
function depthOf(p: GovernanceUnit, all: Map<string, GovernanceUnit>): number {
  const seen = new Set<string>();
  let n = 0;
  for (let cur: GovernanceUnit | undefined = p; cur && !seen.has(cur.id); cur = cur.parent_id ? all.get(cur.parent_id) : undefined) {
    seen.add(cur.id);
    n++;
  }
  return n;
}

// Profiles on the longest path from `id` down through its children, itself included.
function heightOf(id: string, profiles: GovernanceUnit[], seen = new Set<string>()): number {
  if (seen.has(id)) return 0;
  seen.add(id);
  const kids = profiles.filter((p) => p.parent_id === id);
  return 1 + Math.max(0, ...kids.map((k) => heightOf(k.id, profiles, seen)));
}

export type BaseOption = { profile: GovernanceUnit; hint?: string };

// Every profile but self as a candidate base. One that is based on self (a
// descendant) or would push the chain past MAX_DEPTH is listed but carries its
// hint and is disabled.
export function baseOptions(self: GovernanceUnit | null, profiles: GovernanceUnit[]): BaseOption[] {
  const all = byId(profiles);
  const selfHeight = self ? heightOf(self.id, profiles) : 1;
  return profiles
    .filter((p) => p.id !== self?.id)
    .map((profile) => {
      const seen = new Set<string>();
      let descendant = false;
      for (let cur: GovernanceUnit | undefined = profile; cur && !seen.has(cur.id); cur = cur.parent_id ? all.get(cur.parent_id) : undefined) {
        seen.add(cur.id);
        if (self && cur.id === self.id) descendant = true;
      }
      if (descendant) return { profile, hint: GOV.BASE_DESCENDANT };
      if (depthOf(profile, all) + selfHeight > MAX_DEPTH) return { profile, hint: GOV.BASE_TOO_DEEP };
      return { profile };
    });
}

export function childrenOf(id: string, profiles: GovernanceUnit[]): GovernanceUnit[] {
  return profiles.filter((p) => p.parent_id === id);
}

// What the list's chip names: the base profile, or the deployment ceiling.
export function baseName(p: GovernanceUnit, profiles: GovernanceUnit[]): string | null {
  if (!p.overlay) return null;
  if (!p.parent_id) return GOV.BASE_DEPLOYMENT;
  return profiles.find((x) => x.id === p.parent_id)?.name ?? GOV.BASE_DEPLOYMENT;
}

export function BaseChip({ profile, profiles }: { profile: GovernanceUnit; profiles: GovernanceUnit[] }) {
  const name = baseName(profile, profiles);
  if (name === null) return null;
  return (
    <div className="mt-1">
      <Chip tone="neutral">{GOV.BASE_CHIP(name)}</Chip>
    </div>
  );
}

export function BasePicker({
  value,
  options,
  disabled,
  onChange,
}: {
  value: string;
  options: BaseOption[];
  disabled: boolean;
  onChange: (next: string) => void;
}) {
  return (
    <Select value={value} disabled={disabled} onValueChange={onChange}>
      <SelectTrigger id="governance-profile-base" className="max-w-[28rem]">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        <SelectItem value={BASE_NONE}>{GOV.BASE_NONE}</SelectItem>
        <SelectItem value={BASE_DEPLOYMENT}>{GOV.BASE_DEPLOYMENT}</SelectItem>
        {options.map(({ profile, hint }) => (
          <SelectItem key={profile.id} value={profile.id} disabled={!!hint} title={hint}>
            {profile.name}
            {hint && <span className="block text-meta text-muted-foreground">{hint}</span>}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

// ---- overlay rows ---------------------------------------------------------

type Kind = "list" | "number" | "false" | "true" | "barrier" | "level";
type Field = { key: string; kind: Kind; label: string; mono: boolean; hint?: string };

const ceilingField = (key: string, kind: Kind): Field => ({ key, kind, label: key, mono: true });

// The ceiling fields a composed profile can narrow from the console, in the
// order the Ceiling section lists them. A key outside this list is carried
// through untouched.
export const CEILING_FIELDS: Field[] = [
  ceilingField("allowed_domains", "list"),
  ceilingField("denied_domains", "list"),
  ceilingField("allowed_methods", "list"),
  ceilingField("min_confinement_class", "barrier"),
  ceilingField("allow_all_egress", "false"),
  ceilingField("git_push_any_branch", "false"),
  { ...ceilingField("data_out", "level"), hint: DATA_OUT.CEILING_HINT },
  ceilingField("auto_stop_after_sec", "number"),
];

export const LIMIT_FIELDS: Field[] = [
  { key: "deny_task_mode_exec", kind: "true", label: GOV.LIMIT_EXEC_LABEL, mono: false },
  { key: "deny_interactive", kind: "true", label: GOV.LIMIT_INTERACTIVE_LABEL, mono: false },
  { key: "deny_user_drive", kind: "true", label: GOV.LIMIT_DRIVE_LABEL, mono: false },
  { key: "deny_member_drives", kind: "true", label: MEMBER_DRIVE_DOOR.LABEL, mono: false },
  { key: "max_concurrent_runs", kind: "number", label: GOV.LIMIT_CONCURRENT_LABEL, mono: false },
  { key: "max_ephemeral_disk_mib", kind: "number", label: GOV.LIMIT_EPHEMERAL_LABEL, mono: false },
  { key: "max_drive_size_mib", kind: "number", label: GOV.LIMIT_DRIVE_SIZE_LABEL, mono: false },
  // The rest of the server's LimitsOverlay. They carry no friendly label (the
  // durations are seconds on the wire), so the wire key names the row, mono,
  // as the ceiling rows do. The autonomy rubric has its own section.
  { key: "deny_ui_apps", kind: "true", label: LIMITS_CHIP.UI_APPS, mono: false },
  { key: "deny_background_desktop_watch", kind: "true", label: BACKGROUND_WATCH_DOOR.LABEL, mono: false, hint: BACKGROUND_WATCH_DOOR.HINT },
  { key: "deny_kept_machines", kind: "true", label: KEEP_POLICY.LABEL, mono: false, hint: KEEP_POLICY.HINT },
  { key: "deny_scheduled_runs", kind: "true", label: SCHEDULE_DOOR.LABEL, mono: false, hint: SCHEDULE_DOOR.HINT },
  ceilingField("deny_placements", "list"),
  { key: "deny_components", kind: "list", label: DENY_LISTS.COMPONENTS_LABEL, mono: false, hint: DENY_LISTS.COMPONENTS_HINT_COMPOSED },
  { key: "deny_model_providers", kind: "list", label: DENY_LISTS.PROVIDERS_LABEL, mono: false, hint: DENY_LISTS.PROVIDERS_HINT_COMPOSED },
  { key: "allowed_macos_bases", kind: "list", label: MAC_BASES.B14, mono: false, hint: MAC_BASES.B15 },
  // The hint under this row is chosen by what the base lists (modelsHint), so it carries none here.
  { key: ALLOWED_MODELS_KEY, kind: "list", label: ALLOWED_MODELS.LABEL, mono: false },
  ceilingField("required_image_signers", "list"),
  ceilingField("local_self_defined_components", "false"),
  ceilingField("max_cpu_millis", "number"),
  ceilingField("max_memory_mib", "number"),
  ceilingField("max_run_model_tokens", "number"),
  ceilingField("max_run_model_requests_per_minute", "number"),
  ceilingField("allow_child_runs", "false"),
  ceilingField("max_end_ahead_sec", "number"),
  ceilingField("default_end_sec", "number"),
  ceilingField("allow_no_end", "false"),
  ceilingField("max_wait_sec", "number"),
  ceilingField("default_wait_sec", "number"),
  ceilingField("user_changes_limits", "false"),
  ceilingField("pause_idle_after_sec", "number"),
];

type Bag = Record<string, unknown>;

// What a standalone profile's stored limits become when it is first composed: every limit that
// binds anything, in the overlay's narrowing form. An off deny door, a 0 (unlimited) and an empty
// rubric narrow nothing and are left out, as is an empty list. The permissive-when-true flags (kind "false") bind
// when they are off, and an off flag is omitted on the wire, so an absent or false value seeds
// false; a true value narrows nothing and is left out.
export function seedOverlayLimits(limits: GovernanceLimits): Bag {
  const out: Bag = {};
  const stored = limits as Bag;
  const rubric = Object.fromEntries(Object.entries((stored.autonomy_rubric ?? {}) as Bag).filter(([, lvl]) => lvl));
  if (Object.keys(rubric).length > 0) out.autonomy_rubric = rubric;
  // The confinement floors have no row of their own: they move whole, so composing never drops a stored floor.
  const floors = Object.fromEntries(Object.entries((stored.confinement_floors ?? {}) as Bag).filter(([, cc]) => cc));
  if (Object.keys(floors).length > 0) out.confinement_floors = floors;
  for (const { key, kind } of LIMIT_FIELDS) {
    const v = stored[key];
    if (kind === "list" ? Array.isArray(v) && v.length > 0 : kind === "true" ? v === true : kind === "false" ? v !== true : typeof v === "number" && v > 0) {
      out[key] = kind === "false" ? false : v;
    }
  }
  return out;
}

// The models row's sentence: edit down from a list the base holds, or choose a list where it limits none.
const modelsHint = (inherited: unknown): string =>
  Array.isArray(inherited) && inherited.length > 0 ? ALLOWED_MODELS.NARROW_HINT : ALLOWED_MODELS.NARROW_HINT_OPEN;

const onOff = (v: unknown) => (v ? "On" : "Off");

// The inherited value as the row prints it after "Inherited:".
function shown(kind: Kind, v: unknown): string {
  if (kind === "list") return Array.isArray(v) && v.length > 0 ? v.join(", ") : GOV.LIMITS_NONE;
  if (kind === "number") return typeof v === "number" && v > 0 ? String(v) : GOV.LIMITS_NONE;
  if (kind === "level") return DATA_OUT.label(typeof v === "string" ? v : undefined);
  if (kind === "barrier") return typeof v === "string" && v in CC_META ? CC_META[v as ConfinementClass].label : GOV.LIMITS_NONE;
  return onOff(v);
}

// What a row holds the moment Narrow is switched on: the inherited value for a
// list, number or barrier (so the admin edits down from it), and the narrowing
// direction for a boolean. A deny list opens empty: composition unions it with the base's, so the box holds only
// what this profile adds. Methods fall back to GET, since an empty list is refused. A models list
// opens empty where the base lists none; the editor never sends that empty list (see profile-editor.tsx).
function seed(f: Field, inherited: unknown): unknown {
  if (DENY_KEYS.includes(f.key)) return [];
  switch (f.kind) {
    case "false":
      return false;
    case "true":
      return true;
    case "number":
      return typeof inherited === "number" && inherited > 0 ? inherited : 1;
    case "barrier":
      return typeof inherited === "string" ? inherited : "CC1";
    case "level":
      return typeof inherited === "string" ? inherited : "allowed";
    default:
      return Array.isArray(inherited) && inherited.length > 0 ? inherited : f.key === "allowed_methods" ? ["GET"] : [];
  }
}

export function OverlayRows({
  fields,
  value,
  inherited,
  disabled,
  onChange,
  idPrefix,
  bound,
}: {
  fields: Field[];
  value: Bag;
  inherited: Bag;
  disabled: boolean;
  onChange: (next: Bag) => void;
  idPrefix: string;
  /** The knobs a list source keeps: each renders read-only, and its value is sent back as stored. */
  bound?: readonly ListBinding[];
}) {
  const set = (key: string, v: unknown) => onChange({ ...value, [key]: v });
  const clear = (key: string) => {
    const { [key]: _drop, ...rest } = value;
    onChange(rest);
  };
  return (
    <div>
      {fields.map((f) => {
        const on = f.key in value;
        const id = `${idPrefix}-${f.key}`;
        const kept = bindingFor(bound, f.key);
        if (kept) {
          const v = value[f.key];
          return (
            <div key={f.key} className="mt-3 border-t border-border pt-3 first-of-type:border-t-0" data-testid={id}>
              <ListBoundKnob label={f.label} entries={Array.isArray(v) ? (v as string[]) : []} binding={kept} testId={`${id}-kept`} />
            </div>
          );
        }
        return (
          <div key={f.key} className="mt-3 border-t border-border pt-3 first-of-type:border-t-0" data-testid={id}>
            <div className="flex items-start gap-3">
              <Switch
                checked={on}
                disabled={disabled}
                label={`${f.label} ${GOV.OVERLAY_NARROW}`}
                className="mt-0.5"
                onChange={(next) => (next ? set(f.key, seed(f, inherited[f.key])) : clear(f.key))}
              />
              <div className="min-w-0 flex-1">
                <p className={f.mono ? "font-mono text-body font-medium text-foreground" : "text-body font-medium text-foreground"}>{f.label}</p>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  {GOV.OVERLAY_INHERITED(shown(f.kind, inherited[f.key]))}
                </p>
                {on && <OverlayValue field={f} id={id} value={value[f.key]} disabled={disabled} onChange={(v) => set(f.key, v)} />}
                {f.key === ALLOWED_MODELS_KEY ? (
                  <>
                    <p className="mt-1 text-xs text-muted-foreground">
                      <ModelHintText first={modelsHint(inherited[f.key])} />
                    </p>
                    {on && Array.isArray(value[f.key]) && (value[f.key] as unknown[]).length > 0 && <ModelReadsNote />}
                  </>
                ) : (
                  f.hint && <p className="mt-1 text-xs text-muted-foreground">{f.hint}</p>
                )}
              </div>
            </div>
          </div>
        );
      })}
    </div>
  );
}

function OverlayValue({
  field,
  id,
  value,
  disabled,
  onChange,
}: {
  field: Field;
  id: string;
  value: unknown;
  disabled: boolean;
  onChange: (v: unknown) => void;
}) {
  if (field.kind === "false" || field.kind === "true") return null;
  if (field.kind === "number") {
    return (
      <Input
        id={`${id}-value`}
        aria-label={field.label}
        type="number"
        min={0}
        className="mt-2 max-w-[12rem] font-mono"
        disabled={disabled}
        value={typeof value === "number" ? value : ""}
        onChange={(e) => onChange(Math.max(0, Math.trunc(Number(e.target.value)) || 0))}
      />
    );
  }
  if (field.kind === "level") {
    return (
      <div className="mt-2">
        <Segmented
          value={(typeof value === "string" ? value : "allowed") as DataOutLevel}
          disabled={disabled}
          onChange={onChange}
          options={DATA_OUT.LEVELS.map((o) => ({ value: o.value, label: o.label }))}
        />
      </div>
    );
  }
  if (field.kind === "barrier") {
    return (
      <div className="mt-2">
        <Segmented
          value={(typeof value === "string" ? value : "CC1") as ConfinementClass}
          disabled={disabled}
          onChange={onChange}
          options={CC_ORDER.map((cc) => ({ value: cc, label: CC_META[cc].label }))}
        />
      </div>
    );
  }
  const list = Array.isArray(value) ? (value as string[]) : [];
  // Narrow on with nothing listed narrows nothing, and the editor cannot save it.
  const models = field.key === ALLOWED_MODELS_KEY;
  const emptyId = `${id}-empty`;
  const deny = DENY_KEYS.includes(field.key);
  return (
    <>
      <ListValue
        id={id}
        label={field.label}
        value={list}
        disabled={disabled}
        onChange={onChange}
        placeholder={models ? ALLOWED_MODELS.PLACEHOLDER : deny ? DENY_LISTS.PLACEHOLDER : undefined}
        invalid={models && list.length === 0}
        describedBy={models && list.length === 0 ? emptyId : undefined}
      />
      {models && list.length === 0 && <NarrowEmptyError id={emptyId} />}
      {deny && (
        <DenyListStrip list={field.key === "deny_components" ? "components" : "providers"} listed={list} disabled={disabled} onAdd={(i) => onChange([...list, i])} />
      )}
      {models && <ProviderModelStrip listed={list} disabled={disabled} onAdd={(m) => onChange([...list, m])} />}
    </>
  );
}

// One entry per line. The text is kept locally so a blank line being typed is
// not eaten; the overlay gets the trimmed, non-empty lines.
function ListValue({
  id,
  label,
  value,
  disabled,
  onChange,
  placeholder,
  invalid,
  describedBy,
}: {
  id: string;
  label: string;
  value: string[];
  disabled: boolean;
  onChange: (v: string[]) => void;
  placeholder?: string;
  invalid?: boolean;
  describedBy?: string;
}) {
  const [text, setText] = React.useState(value.join("\n"));
  // A name added from outside the box (the models row's helper strip) arrives as a new value; what was typed
  // already parses to the value it sent, so only an outside change rewrites the text.
  const lines = (t: string) =>
    t
      .split("\n")
      .map((l) => l.trim())
      .filter(Boolean);
  if (lines(text).join("\n") !== value.join("\n")) setText(value.join("\n"));
  return (
    <textarea
      id={`${id}-value`}
      aria-label={label}
      rows={Math.min(6, Math.max(2, text.split("\n").length))}
      className={`mt-2 w-full max-w-[28rem] rounded-md border bg-input-background px-3 py-2 font-mono text-xs ${invalid ? "border-danger" : "border-border"}`}
      placeholder={placeholder}
      aria-invalid={invalid || undefined}
      aria-describedby={describedBy}
      disabled={disabled}
      value={text}
      onChange={(e) => {
        setText(e.target.value);
        onChange(lines(e.target.value));
      }}
    />
  );
}

// ---- the effective view ---------------------------------------------------

// Read-only: the API's `effective`, as of the last save. Where the profile is
// composed, what binds is the base narrowed here.
export function EffectiveView({ profile }: { profile: GovernanceUnit }) {
  const eff = profile.effective;
  if (!eff) return null;
  const ceiling = eff.ceiling as unknown as Bag;
  const limits = eff.limits as GovernanceLimits;
  const chips = limitChips(limits);
  return (
    <section className="mt-6" data-testid="governance-profile-effective">
      <h4 className="text-body font-medium text-foreground">{GOV.EFFECTIVE_TITLE}</h4>
      <p className="mt-0.5 max-w-[82ch] text-body text-muted-foreground">{GOV.EFFECTIVE_LEAD}</p>
      {eff.error ? (
        <p className="mt-3 font-mono text-xs text-danger">{eff.error}</p>
      ) : (
        <>
          <dl className="mt-3 grid max-w-[82ch] grid-cols-[minmax(0,14rem)_1fr] gap-x-4 gap-y-1.5 text-xs">
            {CEILING_FIELDS.map((f) => (
              <React.Fragment key={f.key}>
                <dt className="font-mono text-muted-foreground">{f.label}</dt>
                <dd className="font-mono text-foreground" data-testid={`governance-effective-${f.key}`}>
                  {shown(f.kind, ceiling[f.key])}
                </dd>
              </React.Fragment>
            ))}
          </dl>
          <div className="mt-3 flex flex-wrap items-center gap-1.5" data-testid="governance-effective-limits">
            {chips.length > 0 ? chips : limitsBoundNothing(limits) && GOV.LIMITS_NONE}
          </div>
          {(eff.warnings ?? []).map((w) => (
            <p key={w} className="mt-2 font-mono text-xs text-warning">
              {w}
            </p>
          ))}
        </>
      )}
    </section>
  );
}

// ---- wire -----------------------------------------------------------------

export const asOverlay = (b: Bag): CeilingOverlay => b as CeilingOverlay;

// The refusal heading for a server reason, or undefined when the console has
// none for it. The server's own sentence renders under it, verbatim.
// A refused deny list has its own heading: the server's sentence names the list (the composed write's
// governance_overlay_invalid, or the standalone write's governance_unit_request_invalid).
export function composeRefusalTitle(reason: string, message = ""): string | undefined {
  if ((reason === "governance_overlay_invalid" || reason === "governance_unit_request_invalid") && /\bdeny_(components|model_providers):/.test(message)) {
    return DENY_LISTS.REFUSED_LIST;
  }
  switch (reason) {
    case "governance_overlay_invalid":
      return GOV.REFUSED_OVERLAY_INVALID;
    case "governance_unit_cycle":
      return GOV.REFUSED_CYCLE;
    case "governance_unit_depth":
      return GOV.REFUSED_DEPTH;
    case "governance_overlay_unsatisfiable":
      return GOV.REFUSED_UNSATISFIABLE;
    default:
      return undefined;
  }
}
