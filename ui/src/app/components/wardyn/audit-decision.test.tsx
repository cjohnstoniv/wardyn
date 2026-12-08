/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A tool_rules `allow` or `deny` creates NO approval card, so audit is the ONLY
// place it is ever visible. These pin the mapping to the rule_source strings the
// proxy really emits (internal/egress/proxy/local_routes.go) — invent one and the
// row silently degrades back into an ordinary egress line, which is exactly the
// invisible widening the surface exists to prevent.
import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { AuditEvent } from "../../lib/types";
import { AuditDecision, isAttributedRefusal, ruleSourceLabel, RuleSourceChip, toolRuleDecision } from "./audit-decision";
import { aheadByHours } from "../../lib/test-clock";
import { PUSH } from "./copy/push";

function event(over: Partial<AuditEvent> = {}): AuditEvent {
  return {
    id: "evt_1",
    time: aheadByHours(-1),
    actor_type: "agent",
    actor: "run_abc",
    action: "egress.allow",
    outcome: "success",
    ...over,
  };
}

describe("toolRuleDecision", () => {
  it("recognises the proxy's two tool-rule sources", () => {
    expect(toolRuleDecision(event({ data: { rule_source: "policy:tool-allow" } }))).toEqual({
      effect: "allow",
      source: "policy:tool-allow",
    });
    expect(
      toolRuleDecision(event({ action: "egress.deny", data: { rule_source: "policy:tool-deny" } })),
    ).toEqual({ effect: "deny", source: "policy:tool-deny" });
  });

  it("leaves ordinary egress alone — allow is also every allowed connection", () => {
    expect(toolRuleDecision(event({ data: { rule_source: "policy" } }))).toBeNull();
    expect(toolRuleDecision(event({ data: { rule_source: "builtin:private-ip" } }))).toBeNull();
    expect(toolRuleDecision(event())).toBeNull();
  });

  it("is not fooled by a non-string rule_source", () => {
    expect(toolRuleDecision(event({ data: { rule_source: 7 } }))).toBeNull();
  });

  it("never claims a human approval was decided by rule", () => {
    const human = event({
      action: "approval.decide",
      actor_type: "human",
      data: { decision: "APPROVED", approval_id: "appr_4c8e21" },
    });
    expect(toolRuleDecision(human)).toBeNull();
  });
});

describe("AuditDecision", () => {
  it("says who decided and which rule, verbatim", () => {
    render(<AuditDecision event={event({ data: { rule_source: "policy:tool-deny" } })} />);
    expect(screen.getByText("Decided by rule")).toBeInTheDocument();
    expect(screen.getByText("policy:tool-deny")).toBeInTheDocument();
  });

  // The label hard-coded text-sm, so on the run page's text-xs Audit tab the row
  // carried two type rungs at once (§3). The mount owns the size now.
  it("takes its size from the mount, never a rung of its own", () => {
    render(
      <AuditDecision event={event({ data: { rule_source: "policy:tool-deny" } })} className="text-xs" />,
    );
    const label = screen.getByText("Decided by rule");
    expect(label.className).not.toMatch(/\btext-(xs|sm|base|body|meta)\b/);
    expect(label.parentElement).toHaveClass("text-xs");
  });

  it("renders nothing for a row no rule decided, so the caller keeps its own text", () => {
    const { container } = render(<AuditDecision event={event({ data: { rule_source: "policy" } })} />);
    expect(container).toBeEmptyDOMElement();
  });
});

// 6a: ruleSourceLabel/RuleSourceChip cover every NON-tool-rule rule_source —
// toolRuleDecision/AuditDecision above own "policy:tool-allow"/"policy:tool-deny"
// and every "policy:tool-*" value, untouched by this section.
describe("ruleSourceLabel", () => {
  it("labels every enumerated value", () => {
    expect(ruleSourceLabel("policy:allowed")).toEqual({ label: "Allowed by policy", tone: "neutral" });
    expect(ruleSourceLabel("approval:appr_4c8e21")).toEqual({
      label: "Released by approval",
      tone: "neutral",
    });
    // A held or refused request is never "released": only an approval id means it went through.
    expect(ruleSourceLabel("approval:pending")).toEqual({ label: "Held for approval", tone: "info" });
    expect(ruleSourceLabel("approval:denied")).toEqual({ label: "Denied by an approver", tone: "danger" });
    for (const reason of ["expired", "stale", "refused", "host-cap"]) {
      expect(ruleSourceLabel(`approval:${reason}`)?.tone).toBe("danger");
    }
    // The address-range floor names its own cause: a refused private endpoint
    // otherwise reads as a policy or an entitlement gap and sends the operator
    // to their IAM team over a permission that was never the problem.
    expect(ruleSourceLabel("builtin:private-ip")).toEqual({
      label: "Refused by a built-in address-range rule, not your policy",
      tone: "danger",
    });
    // A name that never resolved is not the address-range floor: labelled as
    // one (or as the generic guard) the operator widens an SSRF control over a
    // DNS outage, which is the deny the console must not mis-name.
    expect(ruleSourceLabel("builtin:resolve-failed")).toEqual({
      label: "Refused because the name did not resolve, not by policy or the address rule",
      tone: "danger",
    });
    expect(ruleSourceLabel("builtin:dial-failed")).toEqual({
      label: "Refused by the built-in guard",
      tone: "danger",
    });
    // A tunnel that died after it opened has its own label; the generic
    // fallback still catches an unnamed builtin:* source.
    expect(ruleSourceLabel("builtin:tunnel-failed")).toEqual({
      label: "Connection died after it opened",
      tone: "danger",
    });
    expect(ruleSourceLabel("builtin:gateway-vet-failed")).toEqual({
      label: "Refused by the built-in guard",
      tone: "danger",
    });
    expect(ruleSourceLabel("brokered:git")).toEqual({ label: "Brokered", tone: "neutral" });
    expect(ruleSourceLabel("brokered:git:branch-ns-off")).toEqual({ label: "Brokered", tone: "neutral" });
    // every brokered lane the proxy emits, not only git
    for (const s of ["brokered:mint", "brokered:approvals", "brokered:recording", "brokered:scan-result", "brokered:llm", "brokered:sso-token"]) {
      expect(ruleSourceLabel(s), s).toEqual({ label: "Brokered", tone: "neutral" });
    }
    // the proxy's other policy refusals and builtin guards are labelled as such
    for (const s of ["policy:denied", "policy:default-deny", "policy:method", "policy:evaluator-error"]) {
      expect(ruleSourceLabel(s), s).toEqual({ label: "Refused by policy", tone: "danger" });
    }
    // builtin:upstream-proxy is an ALLOW (recorded once per proxy as it
    // starts), not a refusal — the one builtin:* value the generic
    // "Refused by the built-in guard" bucket must not catch.
    expect(ruleSourceLabel("builtin:upstream-proxy")).toEqual({
      label: "Corp upstream proxy in path",
      tone: "info",
    });
    expect(ruleSourceLabel("site-config:internal-host")).toEqual({
      label: "Declared internal host",
      tone: "info",
    });
    expect(ruleSourceLabel("egress:dropped-decisions-3")).toEqual({
      label: "Decisions dropped",
      tone: "neutral",
    });
  });

  it("falls back to the raw value for an unrecognised source, never invented copy", () => {
    expect(ruleSourceLabel("something-new")).toEqual({ label: "something-new", tone: "neutral" });
  });

  it("defers policy:tool-* to toolRuleDecision — null here, even for a value toolRuleDecision itself would not recognise", () => {
    expect(ruleSourceLabel("policy:tool-allow")).toBeNull();
    expect(ruleSourceLabel("policy:tool-deny")).toBeNull();
    expect(ruleSourceLabel("policy:tool-future-kind")).toBeNull();
  });

  it("negative control: no rule_source at all is null", () => {
    expect(ruleSourceLabel("")).toBeNull();
  });

  // #181 — a push_rules refusal is never a held request (deny_paths refuses
  // synchronously, before any approval row exists), and is labelled
  // distinctly rather than falling into the generic "Brokered" bucket every
  // other brokered:* source gets.
  it("names each push_rules refusal distinctly, ahead of the generic 'Brokered' fallback — packet 7b", () => {
    expect(ruleSourceLabel("brokered:git:push-rules")).toEqual({
      label: "Push refused — a denied path",
      tone: "danger",
    });
    expect(ruleSourceLabel("brokered:git:push-held-unattended")).toEqual({
      label: "Push refused — needs a review nobody can give",
      tone: "danger",
    });
    expect(ruleSourceLabel("brokered:git:push-held")).toEqual({ label: "Push refused — not approved", tone: "danger" });
    expect(ruleSourceLabel("brokered:git:push-held-resend")).toEqual({ label: "Push refused — resend it", tone: "danger" });
    expect(ruleSourceLabel("brokered:git:push-too-large")).toEqual({
      label: "Push refused — too large to inspect",
      tone: "danger",
    });
    expect(ruleSourceLabel("brokered:git:push-uninspectable")).toEqual({
      label: "Push refused — couldn't be inspected",
      tone: "danger",
    });
  });

  it("labels a push the run's walls or wall preset refuse, and leaves the five labels as shipped", () => {
    expect(ruleSourceLabel("brokered:git:push-deny-all")).toEqual({ label: "Refused: every push", tone: "danger" });
    expect(ruleSourceLabel("brokered:git:push-rules")?.label).toBe("Push refused — a denied path");
  });
});

describe("RuleSourceChip", () => {
  function renderChip(over: Partial<AuditEvent> = {}) {
    return render(
      <MemoryRouter>
        <RuleSourceChip event={event(over)} />
      </MemoryRouter>,
    );
  }

  it("renders the label as a mono chip beside the row", () => {
    renderChip({ data: { rule_source: "site-config:internal-host" } });
    expect(screen.getByText("Declared internal host")).toBeInTheDocument();
  });

  it("links an approval source to the Approvals screen (no /approvals/<id> route exists)", () => {
    renderChip({ data: { rule_source: "approval:appr_4c8e21" } });
    const link = screen.getByRole("link");
    expect(link).toHaveAttribute("href", "/approvals?tab=decided");
    expect(link).toHaveTextContent("Released by approval");
    expect(link.getAttribute("href")).toContain("tab=decided");
    // the wire value survives as the chip's title — the id is one hover away
    expect(link.querySelector("[title]")?.getAttribute("title")).toMatch(/^approval:/);
  });

  it("renders bare (no link) for a non-approval source", () => {
    renderChip({ data: { rule_source: "policy:allowed" } });
    expect(screen.queryByRole("link")).toBeNull();
  });

  // 0.7.8: data.cause (already masked+redacted proxy-side) renders beside the
  // chip on a dial-shaped refusal, so "Refused by the built-in guard" is not
  // the whole story an operator gets — the field report this lane answers
  // cost an hour to a plain-text body naming neither the stage nor the error.
  it("renders the cause beside the chip when the row carries one", () => {
    renderChip({
      data: {
        rule_source: "builtin:dial-failed",
        cause: "tcp dial: dial tcp 10.0.0.1:443: connect: connection refused",
      },
    });
    expect(screen.getByText("Refused by the built-in guard")).toBeInTheDocument();
    expect(
      screen.getByText("tcp dial: dial tcp 10.0.0.1:443: connect: connection refused"),
    ).toBeInTheDocument();
  });

  it("renders no cause text when the row carries none — every ordinary decision", () => {
    renderChip({ data: { rule_source: "policy:allowed" } });
    expect(screen.queryByTitle(/dial tcp/)).toBeNull();
  });

  // Negative control: an event with no rule_source renders no chip at all.
  it("negative control: no rule_source renders nothing", () => {
    const { container } = renderChip();
    expect(container).toBeEmptyDOMElement();
  });

  // Negative control: a tool-rule row's rule_source never reaches a label here
  // (it stays AuditDecision's) — proving the two components partition cleanly.
  it("negative control: a tool-rule source renders nothing (it is AuditDecision's row)", () => {
    const { container } = renderChip({ data: { rule_source: "policy:tool-deny" } });
    expect(container).toBeEmptyDOMElement();
  });

  // #181 — a push_rules.deny_paths refusal carries NO cause text at all (the
  // paths ride the structured log and the refusal body, never the decision
  // log — push_rules.go's own doc), so the canned PUSH.DENIED_PATH_BODY
  // sentence substitutes for the causeSpan every other refusal above gets
  // from real data.
  it("a push_rules refusal renders the distinct chip plus the canned 'nobody was asked' sentence", () => {
    renderChip({ data: { rule_source: "brokered:git:push-rules" } });
    expect(screen.getByText("Push refused — a denied path")).toBeInTheDocument();
    expect(screen.getByText(PUSH.DENIED_PATH_BODY)).toBeInTheDocument();
  });
  // The allowed-models gate writes only refusals under its rule_source. Every refusal reads the same, whatever its cause says.
  it("names the allowed-models gate's refusals", () => {
    expect(ruleSourceLabel("brokered:allowed-models")).toEqual({ label: "Refused: model limit", tone: "danger" });
    renderChip({ action: "egress.deny", data: { rule_source: "brokered:allowed-models", cause: "batch requests cannot be checked against this run's allowed models" } });
    expect(screen.getByText("Refused: model limit")).toBeInTheDocument();
    expect(screen.getByText("batch requests cannot be checked against this run's allowed models")).toBeInTheDocument();
  });

  // The provider's list: its own label, and no policy remedy, since the run's policy did not set the list.
  it("names the provider model list's refusals, with no policy remedy", () => {
    expect(ruleSourceLabel("brokered:provider-models")).toEqual({ label: "Refused: not on the provider's model list", tone: "danger" });
    expect(isAttributedRefusal(event({ action: "egress.deny", data: { rule_source: "brokered:provider-models" } }))).toBe(false);
  });

  it("offers Request access beside a refusal of the gate, and not beside an allowed route", () => {
    expect(isAttributedRefusal(event({ action: "egress.deny", data: { rule_source: "brokered:allowed-models" } }))).toBe(true);
    expect(isAttributedRefusal(event({ action: "egress.allow", data: { rule_source: "brokered:allowed-models" } }))).toBe(false);
  });
});
