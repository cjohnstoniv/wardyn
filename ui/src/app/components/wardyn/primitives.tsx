/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { cn } from "../ui/utils";
import { CC_META } from "./cc-meta";
import { AUTONOMY_META, AUTONOMY_NO_CAP_LABEL } from "./autonomy-meta";
import { APPROVAL, APPROVAL_KIND_LABEL, OPERATOR_ONLY_REASON, RUN_COCKPIT, WIRE_TO_COPY } from "./copy";
import {
  POSTURE_CHIP_SUFFIX_ACKNOWLEDGED,
  POSTURE_CHIP_SUFFIX_NOT_PROVEN,
  POSTURE_CHIP_SUFFIX_RUNNER_NOT_PROVEN,
  POSTURE_CHIP_SUFFIX_RUNNER_UNENFORCED,
  POSTURE_CHIP_SUFFIX_UNENFORCED,
} from "./confinement-posture-copy";
import { useConfinementPosture, useConfinementSource, type ConfinementPosture } from "./operator-context";
import { OIDC_SIGN_IN } from "./copy/oidc-signin";
import {
  Archive,
  AlertTriangle,
  Bot,
  Server,
  User,
  Check,
  Cpu,
  Fence,
  BrickWall,
  Gauge,
  Maximize2,
  ShieldX,
  Square,
  Vault,
  CircleCheck,
  CircleX,
  CircleAlert,
} from "lucide-react";
import type { AutonomyLevel } from "../../lib/api/governance";
import type {
  ActorType,
  Agent,
  ApprovalKind,
  ApprovalState,
  ConfinementClass,
  Outcome,
  RiskLevel,
  RunState,
} from "../../lib/types";

/* Generic semantic chip. */
type Tone = "neutral" | "success" | "warning" | "danger" | "info" | "cyan" | "primary";

// Text-only tint for the same tone ladder — used where a state is a WORD in a
// dense row rather than a pill (RunStateBadge's "label" variant).
const toneText: Record<Tone, string> = {
  neutral: "text-muted-foreground",
  success: "text-success",
  warning: "text-warning",
  danger: "text-danger",
  info: "text-info",
  cyan: "text-cyan",
  primary: "text-primary",
};

const toneClass: Record<Tone, string> = {
  neutral: "bg-muted text-muted-foreground border-border",
  success: "bg-success-subtle text-success border-success/25",
  warning: "bg-warning-subtle text-warning border-warning/25",
  danger: "bg-danger-subtle text-danger border-danger/25",
  info: "bg-info-subtle text-info border-info/25",
  cyan: "bg-cyan-subtle text-cyan border-cyan/25",
  primary: "bg-primary/12 text-primary border-primary/25",
};

export function Chip({
  tone = "neutral",
  className,
  children,
  dot,
  pulse,
  mono,
  title,
  srLabel,
}: {
  tone?: Tone;
  className?: string;
  children: React.ReactNode;
  dot?: boolean;
  pulse?: boolean;
  mono?: boolean;
  title?: string;
  // Accessible NAME for the chip (aria-label). Prefer this over an sr-only text
  // twin: it announces the reason to AT without adding a duplicate text node
  // (which double-matches getByText) and without leaking the value into the
  // DOM text content — so an internal-only string (a confinement wire code)
  // stays out of accessible content entirely (D4). Use only for AT-safe copy.
  // aria-label is not allowed on a role-less span, so setting it also gives the span role="img".
  srLabel?: string;
}) {
  return (
    <span
      title={title}
      role={srLabel ? "img" : undefined}
      aria-label={srLabel}
      className={cn(
        "inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-xs font-medium leading-5 whitespace-nowrap w-fit",
        toneClass[tone],
        mono && "font-mono",
        className,
      )}
    >
      {dot &&
        (pulse ? (
          <span className="relative flex size-1.5">
            <span className="absolute inline-flex size-full animate-ping rounded-full bg-current opacity-60" />
            <span className="relative inline-flex size-1.5 rounded-full bg-current" />
          </span>
        ) : (
          <span className="size-1.5 rounded-full bg-current opacity-80" />
        ))}
      {children}
    </span>
  );
}

/* Generic "done" chip. */
// A SectionCard header's completion signal (member Getting Started, 6c's "Your
// model key") — one shared glyph+label so every section's done state reads
// identically instead of five near-identical inline chips.
export function DoneChip() {
  return (
    <Chip tone="success" className="gap-1">
      <Check className="size-3" /> Done
    </Chip>
  );
}

/* Operator-only disabled reason. */
// Trailing note for a disabled operator-only control (a DropdownMenuItem, most
// often) — VISIBLE text baked into the control's own content, not a
// hover-only title, so the reason is there whether or not the control can
// take focus. See wardyn/operator-context.tsx for the role this reads.
export function OperatorOnlyHint() {
  return (
    <span className="ml-auto text-meta font-normal normal-case text-muted-foreground">
      {OPERATOR_ONLY_REASON}
    </span>
  );
}

/* Section eyebrow label. */
export function SectionLabel({
  children,
  className,
}: {
  children: React.ReactNode;
  className?: string;
}) {
  return <div className={cn("label-eyebrow", className)}>{children}</div>;
}

/* Fail-soft enum lookup.
 * Wire enums (run state, confinement class, actor type, outcome, approval
 * kind/state) are owned by the backend. If the backend adds or renames a value
 * the UI does not know about, an unguarded `meta[value]` returns undefined and
 * dereferencing it throws inside render — and with no error boundary that
 * blanks the whole screen. metaFor() degrades to a neutral fallback that shows
 * the raw wire value instead, so a new backend state can never crash the UI.
 */
// NoInfer pins T to the table's value type, so an inline fallback literal is
// contextually typed (e.g. tone: "neutral" stays Tone, not widened to string).
function metaFor<T>(table: Record<string, T>, key: string, fallback: NoInfer<T>): T {
  return (key != null && table[key]) || fallback;
}

/* Run state.
 * ONE run badge for the board, the table, and the detail header, so the same
 * state always reads the same way. Live states keep the dot + pulse chip;
 * terminal outcomes are differentiated by an ICON (C4) instead, and `solid`
 * (saturated red) is reserved EXCLUSIVELY for Killed — the enforcement outcome,
 * matching the Audit kill event.
 */
const runStateMeta: Record<
  string,
  { tone: Tone; label: string; pulse?: boolean; Icon?: React.ElementType; solid?: boolean }
> = {
  QUEUED: { tone: "neutral", label: "Queued" },
  PENDING: { tone: "neutral", label: "Pending" },
  STARTING: { tone: "info", label: "Starting", pulse: true },
  RUNNING: { tone: "success", label: "Running", pulse: true },
  WAITING_FOR_CONFIRMATION: { tone: "warning", label: "Awaiting confirmation", pulse: true },
  // The wire word for a RUNNING run whose agent is frozen, so a badge handed it reads as a word, not the raw token.
  PAUSED: { tone: "neutral", label: "Paused" },
  COMPLETED: { tone: "success", label: "Completed", Icon: Check },
  STOPPED: { tone: "neutral", label: "Stopped", Icon: Square },
  ARCHIVED: { tone: "neutral", label: "Archived", Icon: Archive },
  FAILED: { tone: "danger", label: "Failed", Icon: CircleX },
  KILLED: { tone: "danger", label: "Killed", Icon: ShieldX, solid: true },
};

/** The badge's tone for a run state: the one colour a state has, which the runs row's glyph follows. */
export const runStateTone = (s: string): Tone => metaFor(runStateMeta, s, { tone: "neutral", label: s }).tone;

/** The badge's label for a run state, for surfaces that name states in prose. */
export const runStateLabel = (s: string): string => metaFor(runStateMeta, s, { tone: "neutral", label: s }).label;

/**
 * `variant`:
 *   "chip"  (default) the pill — group headers, the table, the detail header.
 *   "label" the same word at the 11px rung with no pill, for the board card's
 *           row 2: the card already carries the state as a GLYPH on row 1, and
 *           a second chip there sat beside the barrier chip as two competing
 *           pills saying different things.
 * One state table either way — the label variant is a rendering of it, not a
 * second copy of it, so the word can never disagree with the chip.
 *
 * KILLED keeps its chip in both variants: solid saturated red is that outcome's
 * reserved treatment (CONSOLE-RULES §5), and it does not survive as bare text.
 */
export function RunStateBadge({
  state,
  variant = "chip",
  word,
  tone,
  pulse,
}: {
  state: RunState;
  variant?: "chip" | "label";
  /** Says the state in other words (a scheduled run's "Scheduled"); the tone and icon stay the state's. */
  word?: string;
  /** A live service's health: its tone and pulse in place of the state's, for the word it says. */
  tone?: Tone;
  pulse?: boolean;
}) {
  const found = metaFor(runStateMeta, state as string, { tone: "neutral", label: String(state) });
  const m = {
    ...found,
    ...(word ? { label: word } : {}),
    ...(tone ? { tone } : {}),
    ...(pulse !== undefined ? { pulse } : {}),
  };
  if (variant === "label" && !m.solid) {
    return <span className={cn("whitespace-nowrap text-meta", toneText[m.tone])}>{m.label}</span>;
  }
  return (
    <Chip
      tone={m.tone}
      dot={!m.Icon}
      pulse={m.pulse}
      className={cn(m.Icon && "gap-1", m.solid && "border-danger bg-danger text-danger-foreground")}
    >
      {m.Icon && <m.Icon className="size-3" />}
      {m.label}
    </Chip>
  );
}

/* Confinement class.
 * Tone/Icon are presentational and live here; the hint text is the honest,
 * substrate-only wording shared with New Run's Barrier control and the
 * Getting-started/Settings barrier matrix via cc-meta.ts — see that module
 * for why (credential brokering / egress filtering / HITL approvals are
 * policy-driven, not tied to the confinement class).
 */
// Fence / Wall / Vault — a single "how separated is the agent from your machine"
// ladder. Each tier gets its own METALS token (bronze/silver/gold, defined in
// theme.css) instead of a teal intensity ramp — teal is the action/agent
// accent, never a barrier tier, so tier color and action color never collide.
// The icon + the
// ordinal position carry the ladder; the wire code (CC1/2/3) + the honest
// substrate mechanism live in the tooltip, never on the chip face.
const ccMeta: Record<
  ConfinementClass,
  { Icon: React.ElementType; cls: string; fillClass: string; ordinal: 1 | 2 | 3 }
> = {
  CC1: { Icon: Fence, cls: "bg-fence-bg text-fence-fg border-fence-border", fillClass: "bg-fence-fg", ordinal: 1 },
  CC2: { Icon: BrickWall, cls: "bg-wall-bg text-wall-fg border-wall-border", fillClass: "bg-wall-fg", ordinal: 2 },
  CC3: { Icon: Vault, cls: "bg-vault-bg text-vault-fg border-vault-border", fillClass: "bg-vault-fg", ordinal: 3 },
};
const ccMetaFallback = {
  Icon: Fence,
  cls: "bg-muted text-muted-foreground border-border",
  fillClass: "bg-muted-foreground",
  ordinal: 1 as const,
};
// #162 — the ring color-mix percentages and the "glyph as well as the ring"
// rule (mock-approval ruling 1: color alone is never a signal, CONSOLE-RULES
// §2) are copied from the approved console-0.8 mock, surface 1. Only
// "unenforced" (and "refused", below) earns the glyph — the mock's own
// open-question answer named the unenforced chip specifically, and the ring alone already doubles as
// "acknowledged"'s (softer) signal without a second word crowding a chip that
// already carries an icon + a label.
//
// A failed re-check of the canary reads the same way: "refused" proved the
// cluster no longer blocks egress, so runs already going are as exposed as
// under "unenforced" and get its ring, glyph and suffix; "not_proven" could
// not tell, so it gets the softer ring and its own suffix.
const POSTURE_RING: Partial<Record<ConfinementPosture, string>> = {
  unenforced: "shadow-[0_0_0_2px_color-mix(in_oklab,var(--warning)_55%,transparent)]",
  refused: "shadow-[0_0_0_2px_color-mix(in_oklab,var(--warning)_55%,transparent)]",
  acknowledged: "shadow-[0_0_0_2px_color-mix(in_oklab,var(--warning)_28%,transparent)]",
  not_proven: "shadow-[0_0_0_2px_color-mix(in_oklab,var(--warning)_28%,transparent)]",
};
const POSTURE_SUFFIX: Partial<Record<ConfinementPosture, string>> = {
  unenforced: POSTURE_CHIP_SUFFIX_UNENFORCED,
  refused: POSTURE_CHIP_SUFFIX_UNENFORCED,
  acknowledged: POSTURE_CHIP_SUFFIX_ACKNOWLEDGED,
  not_proven: POSTURE_CHIP_SUFFIX_NOT_PROVEN,
};
// The suffixes for a connected Kubernetes runner's verdict (network_policy_source "runner").
const RUNNER_POSTURE_SUFFIX: Partial<Record<ConfinementPosture, string>> = {
  ...POSTURE_SUFFIX,
  unenforced: POSTURE_CHIP_SUFFIX_RUNNER_UNENFORCED,
  refused: POSTURE_CHIP_SUFFIX_RUNNER_UNENFORCED,
  not_proven: POSTURE_CHIP_SUFFIX_RUNNER_NOT_PROVEN,
};

export function ConfinementChip({ value }: { value: ConfinementClass }) {
  const meta = CC_META[value as ConfinementClass];
  const label = meta?.label ?? String(value);
  const mechanism = meta?.mechanism ?? String(value);
  const m = metaFor(ccMeta, value as string, ccMetaFallback);
  const posture = useConfinementPosture();
  const suffix = (useConfinementSource() === "runner" ? RUNNER_POSTURE_SUFFIX : POSTURE_SUFFIX)[posture] ?? "";
  const title = `${label} — ${mechanism} · internal class ${value}${suffix}`;
  return (
    <Chip
      tone="neutral"
      title={title}
      className={cn(m.cls, "gap-1 px-1.5", POSTURE_RING[posture])}
    >
      <m.Icon className="size-3" />
      {label}
      {/* No sr-only twin here: `title` carries the mechanism + internal wire
          class (CC1/2/3, gVisor/runc/Kata) for a sighted power-user's hover, but
          that string must NEVER reach accessible content — the confinement class
          is internal (D4). The visible barrier label ("Fence"/"Wall"/"Vault") is
          the accessible name; screen-reader users hear it, not the wire code. */}
      {/* aria-hidden: the ring already carries "unenforced" for a sighted
          reader and `title`'s suffix carries it for a hover; this glyph is the
          §2 "never colour alone" mark, not a second accessible name. */}
      {(posture === "unenforced" || posture === "refused") && (
        <AlertTriangle className="size-3 text-warning" aria-hidden="true" />
      )}
    </Chip>
  );
}

/* Autonomy level (0.8 #93).
 * A CAP IS NOT A RUN STATE, so this chip is always `neutral` — the semantic
 * tones (success/warning/danger) stay reserved for run/approval/health state
 * (CONSOLE-RULES §2, §5). Same shape as ConfinementChip: a friendly label on
 * the face, the internal wire code (L0-L3) in `title` only.
 */
export function AutonomyChip({ level }: { level: AutonomyLevel | null | undefined }) {
  if (!level) {
    return (
      <Chip tone="neutral" className="gap-1 px-1.5" title="No autonomy rubric applies to this run.">
        <Gauge className="size-3" />
        {AUTONOMY_NO_CAP_LABEL}
      </Chip>
    );
  }
  const meta = AUTONOMY_META[level];
  const label = meta?.label ?? String(level);
  const tagline = meta?.tagline ?? "";
  const title = `${label} — ${tagline} · internal level ${level}`;
  return (
    <Chip tone="neutral" className="gap-1 px-1.5" title={title}>
      <Gauge className="size-3" />
      {label}
      {/* No sr-only twin, same reasoning as ConfinementChip: `title` carries
          the internal level code for a sighted power-user's hover, and that
          code must never reach accessible content (D4). */}
    </Chip>
  );
}

// Shared tier->ordinal (+ fill color) lookup so BarrierStrengthStrip renders
// the exact same ladder position and metal tint as ConfinementChip, from one
// source instead of a second copy of the tier table.
export function confinementTierMeta(value: ConfinementClass): { ordinal: 1 | 2 | 3; fillClass: string } {
  const m = metaFor(ccMeta, value as string, ccMetaFallback);
  return { ordinal: m.ordinal, fillClass: m.fillClass };
}

/* Actor type (audit hero). */
const actorMeta: Record<ActorType, { tone: Tone; Icon: React.ElementType; label: string }> = {
  human: { tone: "info", Icon: User, label: "human" },
  agent: { tone: "primary", Icon: Bot, label: "agent" },
  system: { tone: "neutral", Icon: Cpu, label: "system" },
  service: { tone: "warning", Icon: Server, label: "service" },
};
export function ActorTypeChip({ type }: { type: ActorType }) {
  const m = metaFor(actorMeta, type as string, { tone: "neutral", Icon: Cpu, label: String(type) });
  return (
    <Chip tone={m.tone} className="font-semibold uppercase tracking-wide">
      <m.Icon className="size-3" />
      {m.label}
    </Chip>
  );
}

/* Outcome. */
const outcomeMeta: Record<Outcome, { Icon: React.ElementType; label: string; color: string }> = {
  success: { Icon: CircleCheck, label: "success", color: "text-success" },
  denied: { Icon: CircleAlert, label: "denied", color: "text-warning" },
  failure: { Icon: CircleX, label: "failure", color: "text-danger" },
};
export function OutcomeBadge({ outcome }: { outcome: Outcome }) {
  const m = metaFor(outcomeMeta, outcome as string, { Icon: CircleAlert, label: String(outcome), color: "text-muted-foreground" });
  return (
    <span className={cn("inline-flex items-center gap-1.5 text-xs font-medium", m.color)}>
      <m.Icon className="size-3.5" />
      {m.label}
    </span>
  );
}

/* Approval kind / state. */
// ui-approvals-2: the label reads APPROVAL_KIND_LABEL (via copy.ts's
// WIRE_TO_COPY, the SAME wire->copy map approvals.tsx's own kindLabel()
// uses for the adjacent title/banner) instead of a second, wire-shaped
// label table — so this chip and the human-language title next to it never
// disagree. Tone stays a local table (purely visual, no copy vocabulary).
const kindTone: Record<ApprovalKind, Tone> = {
  credential: "info",
  egress_domain: "cyan",
  tool_call: "neutral",
  // Warning, like the other rows that are WAITING on a person — a re-auth
  // request is a held run, not an informational note.
  credential_reauth: "warning",
  // Same reasoning: a held push parks the sandbox exactly like a re-auth
  // request does (isHeld treats both the same way — lib/types/approvals.ts).
  push_content: "warning",
  // The agent is waiting on a person, like the two above.
  human_takeover: "warning",
  // A person is waiting to download the file, like the rows above.
  file_download: "warning",
};
export function ApprovalKindChip({ kind, scope }: { kind: ApprovalKind; scope?: Record<string, unknown> }) {
  const tone = metaFor(kindTone, kind as string, "neutral" as Tone);
  // A held sign-in to an endpoint is not an AWS sign-in: its request names its own lane.
  if (kind === "credential_reauth" && scope?.lane === "custom_endpoint") return <Chip tone={tone}>{OIDC_SIGN_IN.APPROVAL_CHIP}</Chip>;
  const copyKind = WIRE_TO_COPY[kind];
  return <Chip tone={tone}>{copyKind ? APPROVAL_KIND_LABEL[copyKind] : String(kind)}</Chip>;
}

const apprStateMeta: Record<string, Tone> = {
  PENDING: "warning",
  APPROVED: "success",
  DENIED: "danger",
  EXPIRED: "neutral",
  // CANCELLED is neutral, not danger: the run ended, nobody refused anything.
  CANCELLED: "neutral",
};
// Every state's label is title-cased from the wire value; CANCELLED is the one
// with an owner-facing copy key (copy.ts APPROVAL.STATE_CANCELLED), so the
// wording lives in one place rather than being derived here.
const apprStateLabel: Record<string, string> = {
  CANCELLED: APPROVAL.STATE_CANCELLED,
};
export function ApprovalStateBadge({ state }: { state: ApprovalState }) {
  const s = String(state);
  return (
    <Chip tone={metaFor<Tone>(apprStateMeta, s, "neutral")} dot>
      {apprStateLabel[s] ?? (s ? s.charAt(0) + s.slice(1).toLowerCase() : "Unknown")}
    </Chip>
  );
}

/* Composer risk level. */
// Wardyn's DETERMINISTIC risk grade for a config choice (low/medium/high). The
// tone escalates with risk so high-risk items are visually unmistakable. Fail-
// soft: an unrecognized level degrades to a neutral chip showing the raw value.
const riskMeta: Record<string, { tone: Tone; label: string }> = {
  low: { tone: "success", label: "Low" },
  medium: { tone: "warning", label: "Medium" },
  high: { tone: "danger", label: "High" },
};
export function RiskBadge({ level }: { level: RiskLevel }) {
  const m = metaFor(riskMeta, level as string, { tone: "neutral", label: String(level) });
  return (
    <span data-risk={String(level)} className="inline-flex">
      <Chip tone={m.tone} dot>
        {m.label}
      </Chip>
    </span>
  );
}

/* Egress decision. */
export function EgressDecisionChip({ decision }: { decision: "allow" | "deny" | "pending" | "failed" }) {
  const tone: Tone = decision === "allow" ? "success" : decision === "deny" ? "danger" : "warning";
  return <Chip tone={tone} dot mono>{decision}</Chip>;
}

/* Agent monogram avatar. */
// Circular colored initials (CC / CX / CU) — one consistent agent representation
// used on run cards, tables, and detail/recording headers alike.
type AgentMeta = { label: string; initials: string; badge: string };
// F7-F3/F7-F8: plain white badge text was 3.12:1 on --agent-claude in BOTH
// themes and 2.54:1 on --success in dark only (light already passed at
// 5.48:1) — the *-foreground tokens are the AA-proven answer for each fill,
// not a raw palette guess. --info-foreground was already white in both
// themes, so cursor's swap is a no-op contrast-wise but keeps the convention
// uniform and clears the repo-wide white-badge-text grep gate.
const agentMeta: Record<string, AgentMeta> = {
  claude_code: { label: "Claude Code", initials: "CC", badge: "bg-agent-claude text-agent-claude-foreground" },
  codex: { label: "Codex", initials: "CX", badge: "bg-success text-success-foreground" },
  cursor: { label: "Cursor", initials: "CU", badge: "bg-info text-info-foreground" },
};

// Tolerate both dotted ("claude-code", "codex-cli") and underscore
// ("claude_code", "codex") agent ids coming off the wire.
function agentMetaFor(agent: string): AgentMeta {
  const key = agent.toLowerCase().replace(/-/g, "_");
  if (agentMeta[key]) return agentMeta[key];
  if (key.startsWith("claude")) return agentMeta.claude_code;
  if (key.startsWith("codex")) return agentMeta.codex;
  if (key.startsWith("cursor")) return agentMeta.cursor;
  // Unknown agent — the shared generic mark on a neutral chip, the same one New Run's Already included
  // gives a harness it has no designed mark for (catalogue-pending.ts HARNESS_MARK_OTHER).
  return { label: agent, initials: "AG", badge: "bg-muted text-muted-foreground" };
}

// An agent id's display name, or null for one this console doesn't know.
export function agentLabel(agent: string): string | null {
  return agentMeta[agent.toLowerCase().replace(/-/g, "_")]?.label ?? null;
}

export function AgentBadge({ agent, withLabel = true }: { agent: Agent; withLabel?: boolean }) {
  const m = agentMetaFor(agent);
  return (
    <span className="inline-flex items-center gap-2 text-sm">
      <span className={cn("inline-flex size-6 shrink-0 items-center justify-center rounded-full text-meta font-semibold", m.badge)}>
        {m.initials}
      </span>
      {withLabel && <span className="text-foreground">{m.label}</span>}
    </span>
  );
}

/* Section card shell. */
// Shared by run-detail.tsx (Identity/Egress/Grants/etc.) and the screens that
// just want a titled box — lives here, not in a screen file, so screens don't
// import from each other (that WAS a cycle: nothing gates import cycles in this
// build, so it silently worked, but it's not a dependency shape worth keeping
// around).
export function SectionCard({
  title,
  Icon,
  right,
  children,
}: {
  // Optional: a body whose page already carries the same <h2> (the setup
  // funnel's step heading) omits it rather than announcing one name twice.
  title?: string;
  Icon?: React.ElementType;
  right?: React.ReactNode;
  children: React.ReactNode;
}) {
  return (
    <section className="rounded-xl border border-border bg-card p-4">
      {(title || Icon || right) && (
        <div className="mb-3 flex items-center gap-2">
          {Icon && <Icon className="size-4 text-muted-foreground" />}
          {title && (
            <h2 className="label-eyebrow">{title}</h2>
          )}
          {right && <div className="ml-auto">{right}</div>}
        </div>
      )}
      {children}
    </section>
  );
}

/** Set by the run canvas around a widget it can expand, and by nothing else. A card inside it draws the Expand control
 *  in its header; a card outside it (the dock, the local models card) draws none. `mode` is where the widget is now:
 *  in its tile, in its tile while the layout is being edited (the control keeps its place, unseen and unreachable), or
 *  in the large view (the control keeps its place there too, and the header clears the dialog's own Close). */
export type WidgetExpandState = { mode: "tile" | "editing" | "expanded"; onExpand: () => void };
export const WidgetExpandContext = React.createContext<WidgetExpandState | null>(null);

/* Widget card shell (run cockpit). */
// The run-detail cockpit's widget shell. Deliberately a SIBLING of SectionCard
// rather than more props on it: SectionCard is a padded, self-sizing document
// card (every screen that just wants a titled box uses it). A widget is a different thing — it lives in a
// height-constrained pane, so its body must be `min-h-0` and own its own
// overflow, its header carries a drag handle and an overflow menu, and its
// padding belongs to the body, not the frame. Folding both into one component
// meant a boolean that changed the layout model, which is the shape of prop
// that always grows a second one.
//
// `grow` opts the card into filling the leftover column height (the last widget
// in a rail) instead of sizing to its content.
//
// It deliberately has NO drag-handle or overflow-menu props. It shipped with
// both, on the assumption the phase-2 canvas would want the handle inside each
// widget header — the canvas instead renders its own handle strip above the
// card. Two unreachable props on a shared primitive are
// a trap for the next person, so they are gone; re-add them the day something
// actually passes one.
export function WidgetCard({
  title,
  Icon,
  right,
  grow,
  bodyClassName,
  className,
  "data-testid": testId,
  children,
}: {
  title: string;
  Icon?: React.ElementType;
  right?: React.ReactNode;
  grow?: boolean;
  bodyClassName?: string;
  className?: string;
  "data-testid"?: string;
  children: React.ReactNode;
}) {
  const expand = React.useContext(WidgetExpandContext);
  const expanded = expand?.mode === "expanded";
  return (
    <section
      data-testid={testId}
      className={cn(
        "flex flex-col overflow-hidden rounded-lg border border-border bg-card",
        grow ? "min-h-0 flex-1" : "shrink-0",
        expanded && "rounded-none border-0",
        className,
      )}
    >
      {/* Wraps rather than clips: below the width where the title, the chip and the control all fit, the chip and the
          control drop together to a second line, still at the right edge. */}
      <div
        className={cn(
          "flex shrink-0 flex-wrap items-center gap-x-2 gap-y-1 border-b border-border",
          expanded ? "py-3.5 pl-4 pr-12" : "px-2.5 py-2",
        )}
      >
        {Icon && <Icon className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />}
        {/* h2, not a div: the cockpit's widgets are the page's section headings
            once the old SectionCard h2s are gone, and a rail of unlabelled
            regions is unnavigable by heading. label-eyebrow is the board's own
            class (theme.css). The title gives way first; the full name is on the tooltip. */}
        <h2 title={title} className={cn("label-eyebrow min-w-0 flex-1 truncate", right && "min-w-[4rem]")}>
          {title}
        </h2>
        {(right || expand) && (
          <div className="ml-auto flex min-w-0 max-w-full items-center gap-2">
            {right && <div className="flex min-w-0 items-center gap-1.5 overflow-hidden whitespace-nowrap">{right}</div>}
            {expand && (
              <button
                type="button"
                data-widget-expand
                aria-label={RUN_COCKPIT.expandWidget(title)}
                title={RUN_COCKPIT.expandWidget(title)}
                aria-haspopup="dialog"
                // Never reachable while it is not the thing to press: in edit layout the header keeps its shape, and in
                // the large view Close is the control. `invisible` also takes it out of the tab order.
                tabIndex={expand.mode === "tile" ? undefined : -1}
                onClick={expand.onExpand}
                className={cn(
                  "-my-1.5 shrink-0 rounded-md p-[5px] text-muted-foreground hover:bg-muted hover:text-foreground focus-visible:ring-ring focus-visible:ring-[3px] focus-visible:ring-inset focus-visible:outline-hidden",
                  expand.mode !== "tile" && "invisible",
                )}
              >
                <Maximize2 className="size-3.5" aria-hidden />
              </button>
            )}
          </div>
        )}
      </div>
      <div
        // The large view's focus lands here, so arrow and page keys scroll at once even in a widget with no button.
        tabIndex={expanded ? 0 : undefined}
        data-widget-body={expanded ? "" : undefined}
        className={cn("min-h-0", grow && "flex-1", expanded && "focus-visible:ring-ring focus-visible:ring-[3px] focus-visible:ring-inset focus-visible:outline-hidden", bodyClassName ?? "px-2.5 py-2")}
      >
        {children}
      </div>
    </section>
  );
}
