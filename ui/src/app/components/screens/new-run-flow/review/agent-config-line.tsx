/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Layers } from "lucide-react";
import { AGENT_CONFIG, nameList } from "../../../wardyn/copy/agent-config";
import type { MarkedDrive } from "./agent-config";

/** Drive names in bold, as a list: "A", "A and B", "A, B and C". */
export function BoldNames({ names }: { names: readonly string[] }) {
  return (
    <>
      {names.map((name, i) => (
        <React.Fragment key={`${name}:${i}`}>
          {i > 0 && (i === names.length - 1 ? " and " : ", ")}
          <b className="font-semibold">{name}</b>
        </React.Fragment>
      ))}
    </>
  );
}

/**
 * Review's line above the setup card: every drive that loads agent config, and where each mark came from, so a person
 * sees what a template, or a run they run again, will load before Launch. Nothing when no drive is marked.
 */
export function AgentConfigLine({ drives, onChange }: { drives: readonly MarkedDrive[]; onChange: () => void }) {
  if (drives.length === 0) return null;
  const writers = drives.filter((d) => d.othersWrite).map((d) => d.name);
  const joiner = drives.some((d) => d.source) ? ", and " : " and ";
  return (
    <p data-testid="agent-config-line" className="flex items-start gap-2 rounded-md border border-border bg-muted px-3 py-2 text-xs text-foreground">
      <Layers aria-hidden="true" className="mt-0.5 size-3.5 shrink-0 text-muted-foreground" />
      <span className="min-w-0 [overflow-wrap:anywhere]">
        {AGENT_CONFIG.REVIEW_LEAD(drives.length)}{" "}
        {drives.map((d, i) => (
          <React.Fragment key={`${d.id}:${d.name}`}>
            {i > 0 && (i === drives.length - 1 ? joiner : ", ")}
            <b className="font-semibold">{d.name}</b>
            {d.source && `, ${d.source}`}
          </React.Fragment>
        ))}
        {". "}
        {writers.length > 0 && (
          <>
            {AGENT_CONFIG.WRITERS_LEAD} {nameList(writers)} {AGENT_CONFIG.WRITERS_TAIL}{" "}
          </>
        )}
        <button type="button" className="font-semibold text-primary hover:underline" onClick={onChange}>{AGENT_CONFIG.REVIEW_CHANGE}</button>
      </span>
    </p>
  );
}
