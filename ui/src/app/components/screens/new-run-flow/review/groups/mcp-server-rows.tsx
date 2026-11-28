/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Review's Access group names each MCP server that starts from a command: its chip and summary, then its access lines.

import type { AccessFacts } from "../../../../../lib/types/new-run-access";
import { Chip } from "../../../../wardyn/primitives";
import { Notice } from "../../../../wardyn/notice";
import type { RunIntent } from "../../draft/run-intent";
import { mcpServerLines } from "../mcp-access-lines";

export function McpServerRows({ access, intent, warnings }: { access: AccessFacts | undefined; intent: RunIntent; warnings?: readonly string[] }) {
  const servers = mcpServerLines(access, intent, warnings);
  if (servers.length === 0) return null;
  return (
    <ul className="flex flex-col gap-2.5">
      {servers.map((s) => (
        <li key={s.id} data-testid="mcp-server-row" className="flex flex-col gap-1">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-medium text-foreground">{s.name}</span>
            <Chip>{s.chip}</Chip>
          </div>
          <p className="text-sm text-muted-foreground">{s.summary}</p>
          {s.lines.map((line) => (
            <p key={line} className="text-sm text-foreground">{line}</p>
          ))}
          {s.npxWarning && <Notice tone="warning">{s.npxWarning}</Notice>}
        </li>
      ))}
    </ul>
  );
}
