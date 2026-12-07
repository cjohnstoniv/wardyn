/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The requests the server refused to this viewer with capability_egress_host. The list cannot tell who holds the
// host, so the first refusal is what turns that request's buttons off; the live strip does the same inline.
// A personal_walls_host refusal is kept apart (wallsRefused): the run owner's own walls deny the host, so the row
// reads as walls-blocked rather than as a withheld grant. A wall_preset_host refusal is the same block set by the
// run's wall preset, kept in presetRefused so a row can say which, and a runner_walls_host refusal is the block of
// the walls of the run's runner (runnerRefused). The boundary, a restriction and an agent's rules refuse with reasons
// of their own. withWallsRefusal marks a refused row with the layer its refusal named.
// A not_a_decider refusal (a unit's deciders rule leaves the viewer out) is kept in decidersRefused, as the live strip
// keeps it: the row's controls go off and its card says so. It is lifted when a read that began after the refusal
// stamps the row decidable (liftRefusals). refusedNow answers from a ref written at the refusal, so a send that runs
// before the next render still sees it.
import * as React from "react";
import { HttpError } from "../api/core";
import { WALL_PRESET_REASON } from "../api/wall-presets";
import type { ApprovalRequest, WallsBlockLayer } from "../types";
import { toast } from "../account-toasts";
import { APPROVAL_POLICY } from "../../components/wardyn/copy/approvals";
import { DECIDERS_INBOX } from "../../components/wardyn/copy/deciders-inbox";

// Each walls refusal's reason and the layer it names, paired as Go's types.WallsBlock* consts pair them. The live strip
// reads it too: any of these turns a row's Approve off.
export const WALLS_REFUSAL_LAYER: ReadonlyMap<string, WallsBlockLayer> = new Map<string, WallsBlockLayer>([
  ["boundary_host", "boundary"],
  ["restriction_host", "unit"],
  [WALL_PRESET_REASON.HOST, "preset"],
  ["agent_rules_host", "agent_rules"],
  ["runner_walls_host", "runner"],
  ["personal_walls_host", "own"],
]);

export function useRefusedApprovals(): {
  refused: ReadonlySet<string>;
  wallsRefused: ReadonlySet<string>;
  presetRefused: ReadonlySet<string>;
  runnerRefused: ReadonlySet<string>;
  wallsHeld: ReadonlySet<string>;
  decidersRefused: ReadonlySet<string>;
  /** `readNo` is the number of the newest read started at the refusal (only a later read may lift a not_a_decider refusal). */
  noteRefusal: (id: string, e: unknown, readNo?: number) => void;
  /** True for a row refused with capability_egress_host or not_a_decider, read from a ref, not the last render. */
  refusedNow: (id: string) => boolean;
  /** Lifts the not_a_decider refusals of rows that a read numbered `readNo` shows decidable. */
  liftRefusals: (rows: readonly ApprovalRequest[], readNo: number) => void;
  withWallsRefusal: (a: ApprovalRequest) => ApprovalRequest;
  /** The deciders refusals each get their own toast; true when err was one, false for any other failure (the caller's generic one). */
  refusalToast: (err: unknown) => boolean;
} {
  const [refused, setRefused] = React.useState<ReadonlySet<string>>(new Set());
  const [wallsRefused, setWallsRefused] = React.useState<ReadonlySet<string>>(new Set());
  const [presetRefused, setPresetRefused] = React.useState<ReadonlySet<string>>(new Set());
  const [runnerRefused, setRunnerRefused] = React.useState<ReadonlySet<string>>(new Set());
  const [layerRefused, setLayerRefused] = React.useState<ReadonlyMap<string, WallsBlockLayer>>(new Map());
  const [decidersRefused, setDecidersRefused] = React.useState<ReadonlySet<string>>(new Set());
  const decidersAt = React.useRef(new Map<string, number>());
  const refusedIds = React.useRef(new Set<string>());
  const refusedNow = React.useCallback((id: string) => refusedIds.current.has(id) || decidersAt.current.has(id), []);
  const noteRefusal = React.useCallback((id: string, e: unknown, readNo = 0) => {
    if (!(e instanceof HttpError) || e.status !== 403) return;
    if (e.reason === "not_a_decider") {
      decidersAt.current.set(id, readNo);
      setDecidersRefused(new Set(decidersAt.current.keys()));
    } else if (e.reason === "capability_egress_host") {
      refusedIds.current.add(id);
      setRefused((cur) => new Set(cur).add(id));
    } else if (e.reason === "personal_walls_host") setWallsRefused((cur) => new Set(cur).add(id));
    else if (e.reason === WALL_PRESET_REASON.HOST) setPresetRefused((cur) => new Set(cur).add(id));
    else if (e.reason === "runner_walls_host") setRunnerRefused((cur) => new Set(cur).add(id));
    else {
      const layer = WALLS_REFUSAL_LAYER.get(e.reason);
      if (layer) setLayerRefused((cur) => new Map(cur).set(id, layer));
    }
  }, []);
  const liftRefusals = React.useCallback((rows: readonly ApprovalRequest[], readNo: number) => {
    let lifted = false;
    for (const r of rows) {
      const at = decidersAt.current.get(r.id);
      if (r.decidable === true && at !== undefined && at < readNo) {
        decidersAt.current.delete(r.id);
        lifted = true;
      }
    }
    if (lifted) setDecidersRefused(new Set(decidersAt.current.keys()));
  }, []);
  // A row the server already marked keeps the server's layer: the list read is fresher than a remembered refusal.
  // A runner refusal carries no runner, so the card names one only when the list row did.
  const withWallsRefusal = React.useCallback(
    (a: ApprovalRequest): ApprovalRequest => {
      const layer = runnerRefused.has(a.id) ? "runner" : presetRefused.has(a.id) ? "preset" : wallsRefused.has(a.id) ? "own" : layerRefused.get(a.id);
      return layer && !a.walls_block_layer ? { ...a, walls_block: true, walls_block_layer: layer } : a;
    },
    [wallsRefused, presetRefused, runnerRefused, layerRefused],
  );
  // Every row a walls refusal named, whatever the layer. The run page hands it to its live strip, which the Overview
  // tab unmounts on a tab switch, so the strip's own memory alone would not last.
  const wallsHeld = React.useMemo<ReadonlySet<string>>(
    () => new Set([...wallsRefused, ...presetRefused, ...runnerRefused, ...layerRefused.keys()]),
    [wallsRefused, presetRefused, runnerRefused, layerRefused],
  );
  return { refused, wallsRefused, presetRefused, runnerRefused, wallsHeld, decidersRefused, noteRefusal, refusedNow, liftRefusals, refusalToast, withWallsRefusal };
}

// The deciders refusals each get their own toast; any other failure keeps the generic one.
function refusalToast(err: unknown): boolean {
  if (!(err instanceof HttpError)) return false;
  if (err.reason === "not_a_decider") toast.error(DECIDERS_INBOX.TOAST_NOT_A_DECIDER, { description: err.message });
  else if (err.reason === "decision_scope_above_rule") toast.error(DECIDERS_INBOX.TOAST_SCOPE_ABOVE_RULE, { description: err.message });
  else if (err.reason === "deciders_unreadable") toast.error(DECIDERS_INBOX.TOAST_UNREADABLE, { description: DECIDERS_INBOX.TOAST_UNREADABLE_BODY });
  else if (err.reason === "approval_policy_changed") toast.error(APPROVAL_POLICY.TOAST_CHANGED);
  else return false;
  return true;
}
