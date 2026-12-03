/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The admin editor's draft and its conversion to the wire. The server refuses a
// delivery that carries another mode's fields, so requestOf writes only the
// fields the chosen mode uses, and `shared` only on a header delivery.
import type { Component, ComponentDeliveryMode, ComponentMCP, ComponentMCPSandboxPolicy, ComponentRequest, ComponentSecret, HostRule } from "../../../lib/types";

export interface SecretDraft {
  // Stable React key; never sent.
  key: number;
  secret_name: string;
  shared: boolean;
  mode: ComponentDeliveryMode;
  host: string;
  header: string;
  format: string;
  plain_http: boolean;
  var: string;
  file: string;
}

export interface SettingDraft {
  key: number;
  name: string;
  value: string;
}

export interface ComponentDraft {
  name: string;
  // The admin editor's one line for the card; the New Run custom-component form has none.
  description?: string;
  // One host per line.
  hosts: string;
  // The image a run must use to attach the component (#1972); empty for none.
  image?: string;
  secrets: SecretDraft[];
  settings: SettingDraft[];
  // The definition's request rules, sent as they stand: the form's rules always win over the stored ones.
  requestRules?: HostRule[];
}

let nextKey = 1;

export const blankSecret = (): SecretDraft => ({
  key: nextKey++,
  secret_name: "",
  shared: false,
  mode: "header",
  host: "",
  header: "",
  format: "",
  plain_http: false,
  var: "",
  file: "",
});

export const blankSetting = (): SettingDraft => ({ key: nextKey++, name: "", value: "" });

export function draftOf(c: Component | null): ComponentDraft {
  if (!c) return { name: "", description: "", hosts: "", image: "", secrets: [], settings: [] };
  return {
    name: c.name,
    description: c.definition.description ?? "",
    hosts: c.definition.hosts.join("\n"),
    image: c.definition.image ?? "",
    secrets: (c.definition.secrets ?? []).map((s) => ({
      ...blankSecret(),
      secret_name: s.secret_name,
      shared: !!s.shared,
      mode: s.delivery.mode,
      host: s.delivery.host ?? "",
      header: s.delivery.header ?? "",
      format: s.delivery.format ?? "",
      plain_http: !!s.delivery.plain_http,
      var: s.delivery.var ?? "",
      file: s.delivery.file ?? "",
    })),
    settings: Object.entries(c.definition.config ?? {}).map(([name, value]) => ({ ...blankSetting(), name, value })),
    requestRules: c.definition.request_rules ?? [],
  };
}

// Whether an image reference names a tag or a digest: the repository alone meets any tag or digest of it.
export const imageNamesTagOrDigest = (ref: string): boolean => ref.includes("@") || ref.slice(ref.lastIndexOf("/") + 1).includes(":");
/** The most rules one component may carry (types.MaxHostRulesPerSet). */
export const MAX_REQUEST_RULES = 64;

/** Which rule, and which of its parts, a server sentence names; neither for a sentence about the rules as a whole. */
export interface RuleRefusal {
  /** 0-based, as the server counts request_rules[i]. */
  index?: number;
  part?: "host" | "methods" | "paths" | "effect";
}

// The sentences of the off and unread refusals (internal/api/components_request_rules.go) start alike.
const RULES_SWITCH_SENTENCE = /^This component carries request rules, and /;
const RULE_PATH = /^request_rules(?:\[(\d+)\](?:\.(host|methods|paths|effect))?)?(?!\w)/;

/** The rules a server refusal is about, or null when it is about something else (a conflict, the hosts, a secret). */
export function requestRulesRefusal(message: string): RuleRefusal | null {
  if (RULES_SWITCH_SENTENCE.test(message)) return {};
  const m = RULE_PATH.exec(message.replace(/^invalid component:\s*/, "").replace(/^definition\./, ""));
  if (!m) return null;
  return { ...(m[1] !== undefined && { index: Number(m[1]) }), ...(m[2] && { part: m[2] as RuleRefusal["part"] }) };
}

export const hostLines = (text: string): string[] =>
  text
    .split("\n")
    .map((h) => h.trim())
    .filter(Boolean);

// The hosts a header delivery may name: bare, or on :443 (types.validHeaderHost),
// and never a wildcard. Offered without the port.
export function headerHostChoices(hosts: string[]): string[] {
  const out: string[] = [];
  for (const h of hosts) {
    const bare = h.endsWith(":443") ? h.slice(0, -4) : h;
    if (!bare || bare.includes(":") || bare.startsWith("*") || out.includes(bare)) continue;
    out.push(bare);
  }
  return out;
}

function secretOf(s: SecretDraft, choices: string[]): ComponentSecret {
  const secret: ComponentSecret = { secret_name: s.secret_name.trim(), delivery: { mode: s.mode } };
  if (s.mode === "env") {
    secret.delivery.var = s.var.trim();
  } else if (s.mode === "file") {
    secret.delivery.file = s.file.trim();
  } else {
    secret.delivery.host = s.host || (choices.length === 1 ? choices[0] : "");
    if (s.header.trim()) secret.delivery.header = s.header.trim();
    if (s.format.trim()) secret.delivery.format = s.format.trim();
    if (s.plain_http) secret.delivery.plain_http = true;
    if (s.shared) secret.shared = true;
  }
  return secret;
}

export function requestOf(d: ComponentDraft): ComponentRequest {
  const hosts = hostLines(d.hosts);
  const choices = headerHostChoices(hosts);
  const config = Object.fromEntries(d.settings.filter((s) => s.name.trim()).map((s) => [s.name.trim(), s.value]));
  const description = d.description?.trim() ?? "";
  const image = d.image?.trim() ?? "";
  const requestRules = d.requestRules ?? [];
  return {
    name: d.name.trim(),
    definition: {
      ...(description ? { description } : {}),
      hosts,
      ...(image ? { image } : {}),
      ...(d.secrets.length > 0 && { secrets: d.secrets.map((s) => secretOf(s, choices)) }),
      ...(Object.keys(config).length > 0 && { config }),
      ...(requestRules.length > 0 && { request_rules: requestRules }),
    },
  };
}

// The token audience (mcp.gateway_audience) is for an organisation's remote MCP server alone: the server
// refuses it on a person's server and on one that runs in the sandbox (types.validateGatewayAudience).
export const audienceEditable = (c: Component | null): boolean => !!c && !c.owner && c.definition.mcp?.transport === "http";

// The sandbox policy of an MCP server that starts from a command is the org editor's alone to edit.
export const sandboxEditable = (c: Component | null): boolean => !!c && !c.owner && c.definition.mcp?.transport === "stdio";

// Neither editor (the org one, and a person's form) edits a CLI card or an MCP field but the org editor's
// audience and a stdio server's sandbox policy, and a save replaces the whole definition, so the stored CLI
// card and MCP server go back as they were, the server with the audience and policy as edited: an empty
// audience sends none.
export function withStored(req: ComponentRequest, c: Component | null, audience: string, policy?: ComponentMCPSandboxPolicy): ComponentRequest {
  const { cli, mcp: stored } = c?.definition ?? {};
  const definition = { ...req.definition, ...(cli && { cli }) };
  if (stored) {
    const { gateway_audience: _a, ...mcp }: ComponentMCP = stored;
    const a = audience.trim();
    definition.mcp = audienceEditable(c) && a ? { ...mcp, gateway_audience: a } : mcp;
    if (sandboxEditable(c) && policy) definition.mcp = { ...definition.mcp, sandbox: { policy } };
  }
  return { ...req, definition };
}

// crypto.randomUUID exists only in secure contexts (HTTPS or localhost), and the console
// may be reached without either; getRandomValues does not have that limit.
export function newUuid(): string {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const b = crypto.getRandomValues(new Uint8Array(16));
  b[6] = (b[6] & 0x0f) | 0x40;
  b[8] = (b[8] & 0x3f) | 0x80;
  const h = Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}
