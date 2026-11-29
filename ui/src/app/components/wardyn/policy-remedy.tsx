/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The "Why can't I?" card (board M2, Option A) beside a refusal: which wall set
// the limit, who owns it and how to ask for a change. The server validates the
// contact on write and again on read; this file re-checks the scheme before it
// builds an href, because a console that trusts the wire for what becomes a
// link is one bad row from a javascript: URL.
//
// The refusal sentence itself is never touched here. A limit with no owner or
// way to ask still gets a card, naming the admin to ask instead of nothing.
import * as React from "react";
import { cn } from "../ui/utils";
import type { PolicyRef } from "../../lib/api/health";
import { POLICY_REMEDY } from "../../lib/governance-copy";
import { WHY_CARD } from "../../lib/why-card-copy";
import { WALL_PRESETS } from "./copy/wall-presets";
import { useOwnerName } from "../../lib/use-owner-name";
import { usePrincipal } from "./operator-context";

const MAX_HREF = 2048;

// safeRequestHref returns v when it is an https: address (real host, no sign-in
// details) or one mailto: address with no query and no fragment, else "". It is
// the same rule the profile editor applies before saving, and the one every link
// below passes through.
export function safeRequestHref(v: string | undefined): string {
  if (!v || v.length > MAX_HREF || !/^[\x21-\x7e]+$/.test(v)) return "";
  if (/^mailto:/i.test(v)) {
    const addr = v.slice("mailto:".length);
    return /^[^@\s,;?#%<>()"']+@[^@\s,;?#%<>()"']+$/.test(addr) ? v : "";
  }
  if (!/^https:\/\//i.test(v)) return "";
  try {
    const u = new URL(v);
    return u.protocol === "https:" && u.hostname !== "" && !u.username && !u.password ? v : "";
  } catch {
    return "";
  }
}

const COPIED_MS = 2000;
const LINK = "underline underline-offset-2 hover:text-foreground";
const REQUEST_BUTTON =
  "inline-flex items-center gap-1 rounded-md border border-border px-2 py-0.5 text-foreground hover:bg-muted";

// A person's own walls (layer "personal") are theirs to change: the card says so to the owner, and names
// whose they are to anyone else. A reader whose identity is unknown is not the owner: it reads them as the owner's.
export const personalOwn = (policy: PolicyRef, principal: string): boolean => !policy.owner || policy.owner === principal;

// setByLabel names the wall that set the limit, from a refusal's own layer. A run's policy reference carries no
// layer and a proxy refusal cannot know it, so without one the Set by row is not drawn at all: naming a wall
// there would be a guess.
function setByLabel(policy: PolicyRef, principal: string, ownerName: string): string | null {
  if (!policy.layer) return null;
  if (policy.layer === "personal") return personalOwn(policy, principal) ? WHY_CARD.PERSONAL : WHY_CARD.PERSONAL_OTHER(ownerName);
  // A wall preset's name is absent for a personal preset its reader does not own.
  if (policy.layer === "wall_preset") return policy.name ? WALL_PRESETS.WHY_SET_BY(policy.name) : WALL_PRESETS.WHY_SET_BY_PERSONAL;
  if (policy.layer === "runner_walls") return WHY_CARD.RUNNER_WALLS;
  if (policy.layer === "agent_rules") return WHY_CARD.AGENT_RULES(policy.name ?? "");
  if (policy.overridden) return WHY_CARD.RUN_POLICY;
  if (policy.layer === "deployment") return WHY_CARD.BOUNDARY;
  return policy.name ? WHY_CARD.TEAM(policy.name) : WHY_CARD.TEAM_FALLBACK;
}

export interface PolicyRemedyProps {
  policy?: PolicyRef | null;
  className?: string;
  /** Where the check ran, when the surface knows (the Enforced row). */
  enforced?: string;
  /** Show the Can change row. */
  canChange?: string;
  /** Show the Copy details button. */
  copyable?: boolean;
  /** The one-line owner-and-ask form, for a refusal that is not a governance limit. */
  line?: boolean;
  /** Replaces the ask line: the approval card's boundary line names no contact. */
  ask?: string;
}

export function PolicyRemedy({ policy, className, enforced, canChange, copyable, line, ask }: PolicyRemedyProps) {
  const principal = usePrincipal();
  const ownerLayer = policy?.layer === "personal" || policy?.layer === "wall_preset" || policy?.layer === "runner_walls";
  const ownerName = useOwnerName(policy?.owner, ownerLayer && !!policy && !personalOwn(policy, principal));
  const [copied, setCopied] = React.useState(false);
  const resetTimer = React.useRef<number>(undefined);
  React.useEffect(() => () => window.clearTimeout(resetTimer.current), []);
  if (!policy) return null;
  // Nobody to ask for a limit the person set themselves: the Can change row says where to change it.
  const preset = policy.layer === "wall_preset";
  const personal = policy.layer === "personal";
  const href = safeRequestHref(policy.request_url);
  const mail = policy.email ? safeRequestHref(`mailto:${policy.email}`) : "";
  // A runner's walls name no contact: anyone but the runner's owner is pointed at the owner by name. An organisation's
  // runner has no owner, and an organisation's rules for an agent name none.
  const runnerWalls = policy.layer === "runner_walls";
  const agentRules = policy.layer === "agent_rules";
  const runnerOther = runnerWalls && !personalOwn(policy, principal);
  let action: React.ReactNode = null;
  if (ask) {
    action = ask;
  } else if (runnerOther) {
    action = WHY_CARD.NO_WAY_TO_ASK(ownerName);
  } else if (personal || preset || runnerWalls || agentRules) {
    action = null;
  } else if (href) {
    action = (
      <a href={href} target="_blank" rel="noopener noreferrer" className={line ? LINK : REQUEST_BUTTON}>
        {POLICY_REMEDY.LINK} <span aria-hidden="true">↗</span>
      </a>
    );
  } else if (policy.email) {
    action = mail ? (
      <a href={mail} rel="noopener noreferrer" className={LINK}>
        {POLICY_REMEDY.EMAIL(policy.email)}
      </a>
    ) : (
      POLICY_REMEDY.EMAIL(policy.email)
    );
  } else if (policy.request_text) {
    action = policy.request_text;
  } else if (line) {
    action = null;
  } else if (policy.owner) {
    action = WHY_CARD.NO_WAY_TO_ASK(policy.owner);
  } else {
    action = WHY_CARD.NO_OWNER;
  }
  if (line) {
    if (!policy.owner && !action) return null;
    return (
      <span data-testid="policy-remedy" className={cn("block text-xs text-muted-foreground", className)}>
        {policy.owner && POLICY_REMEDY.OWNER(policy.owner)}
        {policy.owner && action && POLICY_REMEDY.SEP}
        {action}
      </span>
    );
  }
  const setBy = setByLabel(policy, principal, ownerName);
  const changeBy = preset
    ? (personalOwn(policy, principal) ? WALL_PRESETS.WHY_CAN_CHANGE_OWN : WALL_PRESETS.WHY_CAN_CHANGE_OTHER)
    : personal ? (personalOwn(policy, principal) ? WHY_CARD.CAN_CHANGE_PERSONAL : WHY_CARD.CAN_CHANGE_NOT_HERE)
    : runnerWalls ? (runnerOther ? WHY_CARD.CAN_CHANGE_RUNNER_OTHER : undefined)
    : agentRules ? WHY_CARD.CAN_CHANGE_AGENT_RULES
    : canChange;
  // A wall preset's owner row is whoever chose it at launch: the run's owner, not the preset's author.
  const rows: Array<[string, React.ReactNode]> = [[preset ? WALL_PRESETS.WHY_CHOSEN_BY : WHY_CARD.OWNER, (ownerLayer ? ownerName : policy.owner) || WHY_CARD.NOT_LISTED]];
  if (setBy) rows.unshift([WHY_CARD.SET_BY, setBy]);
  if (enforced) rows.push([WHY_CARD.ENFORCED, enforced]);
  if (changeBy) rows.push([WHY_CARD.CAN_CHANGE, changeBy]);
  const copy = () => {
    const text = rows.map(([k, v]) => `${k}: ${typeof v === "string" ? v : ""}`.trimEnd()).join("\n");
    // A refused or missing clipboard changes nothing on screen; "Copied" only follows a write that landed.
    navigator.clipboard?.writeText(text).then(
      () => {
        setCopied(true);
        window.clearTimeout(resetTimer.current);
        resetTimer.current = window.setTimeout(() => setCopied(false), COPIED_MS);
      },
      () => {},
    );
  };
  return (
    <div
      data-testid="policy-remedy"
      className={cn("flex flex-col gap-1 rounded-md border border-border bg-muted/30 px-3 py-2 text-xs text-muted-foreground", className)}
    >
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5">
        {rows.map(([k, v]) => (
          <React.Fragment key={k}>
            <dt>{k}</dt>
            <dd className="text-foreground">{v}</dd>
          </React.Fragment>
        ))}
      </dl>
      <div className="flex flex-wrap items-center gap-2" data-testid="policy-remedy-ask">
        {action}
        {copyable && (
          <button type="button" onClick={copy} className={cn(REQUEST_BUTTON, "text-muted-foreground")}>
            {copied ? WHY_CARD.COPIED : WHY_CARD.COPY_DETAILS}
          </button>
        )}
      </div>
    </div>
  );
}
