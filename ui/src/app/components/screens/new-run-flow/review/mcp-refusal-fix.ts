/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The fix beside the server's refusal of an MCP server that starts from a command. The refusal's sentence is always
// the server's own (it names the server and what to do); this picks the buttons that do what it says. Review's blocker
// and the Name dialog's refusal both ask this one function.

import type { AccessFacts } from "../../../../lib/types/new-run-access";
import { isVMKind } from "../../../../lib/types/machine-kind";
import { NR_TOOLS } from "../../../wardyn/copy/new-run/tools";
import type { NewRunLocation } from "../draft/new-run-url";
import type { RunIntent } from "../draft/run-intent";
import { detachComponent } from "../steps/tools/catalogue-edits";
import { isLocalMcp } from "../steps/tools/local-mcp";

/** One button beside a refusal: a place to go, or an edit of the draft (a server removed). */
export interface RefusalFix {
  label: string;
  to?: NewRunLocation;
  remove?: (intent: RunIntent) => RunIntent;
}

/** The server's reasons for a refusal of such a server (internal/api/reasons_mcp_sandbox.go, reasons.go). */
const OFF = "mcp_own_sandbox_off";
const UNSUPPORTED = "mcp_own_sandbox_unsupported";
const LIMIT = "mcp_sandbox_limit";
const INVALID = "component_definition_invalid";

/** The prefix of a validator refusal about a server's sandbox policy (the field path comes first). */
const POLICY_FIELD = "mcp.sandbox.";

/** A refusal sentence that tells the person to pick another runner or machine: "Choose a runner that can", "Choose another machine". */
const CHOOSE = /\bChoose (?:a|another) /;

const RUN_STEP: NewRunLocation = { screen: "step", step: "run" };
const TOOLS_STEP: NewRunLocation = { screen: "step", step: "tools" };

/** A server the draft has that starts from a command: the name the server's sentences give it, and how to take it out. */
export interface LocalServer {
  key: string;
  remove: (intent: RunIntent) => RunIntent;
}

/**
 * A name lower-cased one code point at a time, as Go's strings.ToLower does (simple mapping). JS's own mapping
 * expands U+0130 to "i" and a combining dot, which the slug turns into a hyphen; Go's gives plain "i". Keeping
 * each code point's first lower-cased one is the same mapping (U+0130 is the only lower-case expansion).
 */
const lowerLikeGo = (name: string): string => Array.from(name, (ch) => Array.from(ch.toLowerCase())[0]).join("");

/** A component name's slug (mcpSlug in internal/api/run_mcp.go, without its length cap). */
const slug = (name: string): string => lowerLikeGo(name).replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "") || "mcp";

/** The server's key for a person's own server, as every server in a draft is (mcpOwnKey, without the collision suffix). */
const ownKey = (name: string): string => `own-${slug(name).slice(0, 24).replace(/-+$/, "")}`;

const isStdio = (c: NonNullable<RunIntent["components"]>[number] | undefined): boolean => c?.inline?.mcp?.transport === "stdio";

/**
 * The draft's servers that start from a command. The access rows name them as the server does (the key in its
 * sentences); a draft the server has not answered yet gives its own inline ones, named by their key. An inline one
 * is removed by finding it in the draft as it is now, never by a position from an older answer.
 */
export function localServers(access: AccessFacts | undefined, intent: RunIntent): LocalServer[] {
  const rows = (access?.rows ?? []).filter(isLocalMcp);
  if (rows.length === 0) {
    return (intent.components ?? []).flatMap((c) => (isStdio(c) ? [{ key: ownKey(c.name ?? ""), remove: (i: RunIntent) => removeEntry(i, (x) => x === c) }] : []));
  }
  return rows.map((row) => {
    const key = row.mcp?.server_key || row.name;
    const at = /^inline:(\d+)$/.exec(row.source.id ?? "");
    const stored = !at && row.source.id ? row.source.id : undefined;
    return {
      key,
      remove: (i: RunIntent) => {
        if (stored) return detachComponent(i, stored);
        const list = i.components ?? [];
        const named = list.findIndex((c) => isStdio(c) && (c.name === row.name || ownKey(c.name ?? "") === key));
        const index = named >= 0 ? named : at && isStdio(list[Number(at[1])]) ? Number(at[1]) : -1;
        return index < 0 ? i : detachComponent(i, `inline:${index}`, list);
      },
    };
  });
}

function removeEntry(intent: RunIntent, is: (c: NonNullable<RunIntent["components"]>[number]) => boolean): RunIntent {
  const list = intent.components ?? [];
  const index = list.findIndex(is);
  return index < 0 ? intent : detachComponent(intent, `inline:${index}`, list);
}

const escape = (s: string): string => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

/** The server the sentence names (the longest key that stands alone in it), else the first one the draft has. */
export function namedServer(text: string, servers: readonly LocalServer[]): LocalServer | undefined {
  const byLength = [...servers].sort((a, b) => b.key.length - a.key.length);
  return byLength.find((s) => new RegExp(`(?<![A-Za-z0-9-])${escape(s.key)}(?![A-Za-z0-9-])`).test(text)) ?? servers[0];
}

/**
 * The buttons for the server's refusal, in the order the frames draw them; none for a refusal that is not about such a
 * server. `access` is the last answer's rows when there is one.
 */
export function mcpRefusalFixes(refusal: { reason: string; text: string } | null | undefined, access: AccessFacts | undefined, intent: RunIntent): RefusalFix[] {
  if (!refusal) return [];
  const server = namedServer(refusal.text, localServers(access, intent));
  const remove: RefusalFix[] = server ? [{ label: NR_TOOLS.MCP_FIX_REMOVE(server.key), remove: server.remove }] : [];
  switch (refusal.reason) {
    case OFF:
      return remove;
    case UNSUPPORTED: {
      // A sentence that does not tell the person to choose (the site sends its traffic through a proxy) only offers the removal.
      if (!CHOOSE.test(refusal.text)) return remove;
      const choose = isVMKind(intent.machine_kind) ? NR_TOOLS.MCP_FIX_MACHINE : NR_TOOLS.MCP_FIX_RUNNER;
      return [{ label: choose, to: RUN_STEP }, ...remove];
    }
    case LIMIT:
      return [{ label: NR_TOOLS.MCP_FIX_REVIEW, to: TOOLS_STEP }];
    case INVALID:
      return server && refusal.text.startsWith(POLICY_FIELD) ? [{ label: NR_TOOLS.MCP_FIX_EDIT(server.key), to: TOOLS_STEP }] : [];
    default:
      return [];
  }
}
