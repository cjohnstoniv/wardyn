/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// How a live-approvals row names its request: the label, the telemetry tag and the one-line clip.
import type { ApprovalRequest } from "../../lib/types";
import { REAUTH_ROW } from "./model-access-copy";

// rowLabel is the identity string behind a row: the host for an egress hold, the tool and its command for a tool
// hold. It names the telemetry tag and the Deny dialog; the row itself reads deriveTitle, as the Approvals card does.
// clip() keeps the strip one line tall.
export function rowLabel(a: ApprovalRequest): string {
  // A re-auth row has no host and no tool: its scope is an identity. The label
  // states the NEED, which is all the row proves.
  if (a.kind === "credential_reauth") return REAUTH_ROW.label;
  if (a.kind !== "tool_call") return String((a.requested_scope?.host as string) ?? "unknown host");
  const parts = [a.requested_scope?.tool, a.requested_scope?.cmd]
    .map((v) => (typeof v === "string" ? v.trim() : ""))
    .filter(Boolean);
  return parts.join(": ") || "a tool call";
}

// D7 — the agent CLI's own known telemetry endpoints (DATA-FLOW.md:27,
// DEMO-SCRIPT.md:701). Client-side recognition only — this is identification
// for the tag, not a policy; the row still decides through the normal
// Approve/Deny controls.
const KNOWN_TELEMETRY_HOSTS = ["http-intake.logs.us5.datadoghq.com"];

export function isKnownTelemetryHost(host: string): boolean {
  return KNOWN_TELEMETRY_HOSTS.some((known) =>
    known.startsWith("*.") ? host === known.slice(2) || host.endsWith(known.slice(1)) : host === known,
  );
}

const STRIP_LABEL_MAX = 72;

export function clip(s: string): string {
  return s.length > STRIP_LABEL_MAX ? s.slice(0, STRIP_LABEL_MAX - 1) + "…" : s;
}
