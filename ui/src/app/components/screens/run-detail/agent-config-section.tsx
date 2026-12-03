/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run page's agent config, one drive per row: what the sandbox reported it installed, as it reported it
// (RunDetail.agent_config_load, approved frame 4 option A). Only the drives that asked for agent config are listed:
// the run's whole attachment list, with names and access, is not on the run yet, so a drive is named by its path.
// Counts are the sandbox's own report. A move or a restart installs again and is not shown.

import { Layers } from "lucide-react";
import { AGENT_CONFIG, AGENT_CONFIG_REFUSED_REASON } from "../../wardyn/copy/agent-config";
import type { RunAgentConfigLoad } from "../../../lib/types/run-agent-config-load";

type Tone = "neutral" | "success" | "warning" | "danger";

const CHIP_CLASS: Record<Tone, string> = {
  neutral: "border-border bg-muted text-muted-foreground",
  success: "border-success/25 bg-success-subtle text-success",
  warning: "border-warning/25 bg-warning-subtle text-warning",
  danger: "border-danger/25 bg-danger-subtle text-danger",
};

/** The chip and the sentence for one drive's state; the sentence says only what the report has. */
export function agentConfigWords(e: RunAgentConfigLoad): { chip: string; tone: Tone; line: string } {
  const already = e.skipped + e.kept;
  switch (e.state) {
    case "loaded": return { chip: AGENT_CONFIG.RUN_LOADED_CHIP, tone: "success", line: AGENT_CONFIG.RUN_LOADED(e.installed, already) };
    case "partial": return { chip: AGENT_CONFIG.RUN_PARTIAL_CHIP, tone: "warning", line: AGENT_CONFIG.RUN_PARTIAL(e.installed, already, e.failed) };
    case "refused": return { chip: AGENT_CONFIG.RUN_REFUSED_CHIP, tone: "danger", line: AGENT_CONFIG.RUN_REFUSED(e.reason ? AGENT_CONFIG_REFUSED_REASON[e.reason] : undefined) };
    case "none": return { chip: AGENT_CONFIG.RUN_NONE_CHIP, tone: "neutral", line: AGENT_CONFIG.RUN_NONE };
    case "not_reported": return { chip: AGENT_CONFIG.RUN_NOT_REPORTED_CHIP, tone: "neutral", line: AGENT_CONFIG.RUN_NOT_REPORTED };
    case "pending": return { chip: AGENT_CONFIG.RUN_WAITING_CHIP, tone: "neutral", line: AGENT_CONFIG.RUN_WAITING };
    // A state this page does not know (a newer server) is not pending: it says so and claims nothing.
    default: return { chip: AGENT_CONFIG.RUN_UNKNOWN_CHIP, tone: "neutral", line: AGENT_CONFIG.RUN_UNKNOWN };
  }
}

const nameOf = (path: string): string => path.replace(/\/+$/, "").split("/").pop() || path;

/** Nothing when the run asked for no agent config. */
export function AgentConfigSection({ load }: { load: readonly RunAgentConfigLoad[] | undefined }) {
  if (!load || load.length === 0) return null;
  return (
    <section data-testid="run-agent-config" aria-labelledby="run-agent-config-title" className="flex flex-col gap-2.5 border-t border-border p-2.5">
      <div className="flex items-center gap-2">
        <Layers aria-hidden="true" className="size-3.5 shrink-0 text-muted-foreground" />
        <h3 id="run-agent-config-title" className="label-eyebrow min-w-0 flex-1 truncate">{AGENT_CONFIG.RUN_TITLE}</h3>
        <span className="rounded-md border border-border bg-muted px-[7px] text-meta font-medium leading-[18px] text-muted-foreground">{AGENT_CONFIG.RUN_COUNT(load.length)}</span>
      </div>
      <ul className="m-0 flex list-none flex-col gap-3 p-0">
        {load.map((e) => {
          const w = agentConfigWords(e);
          return (
            <li key={e.path} data-testid="run-agent-config-drive" data-state={e.state} className="flex flex-col gap-0.5 text-xs leading-normal">
              <strong className="text-body font-semibold">{nameOf(e.path)}</strong>
              <span className="break-all font-mono text-meta text-muted-foreground">{e.path}</span>
              <span className="mt-0.5 flex items-start gap-1.5 border-t border-dashed border-border pt-1.5">
                <span className={`inline-flex shrink-0 items-center rounded-md border px-[7px] text-meta font-medium leading-[18px] ${CHIP_CLASS[w.tone]}`}>{w.chip}</span>
                <span>{w.line}</span>
              </span>
            </li>
          );
        })}
      </ul>
      <p className="m-0 border-t border-border pt-2 text-meta text-muted-foreground">{AGENT_CONFIG.RUN_NOTE}</p>
    </section>
  );
}
