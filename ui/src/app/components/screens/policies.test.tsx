/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { act, cleanup, render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { RunPolicy } from "../../lib/types";
import { aheadByHours } from "../../lib/test-clock";

// go-live findings pinned here:
//  - ui-secretsPolicies-1: table row must keep its "row" a11y role (no
//    role="button" stripping table structure) while staying keyboard-operable.
//  - ui-secretsPolicies-3: required Name/Spec fields must be marked required.
//  - ui-secretsPolicies-5: the toolbar (search/count/refresh) must gate on
//    status==="ready" && non-empty, and the count must show "X of Y".

const listPoliciesMock = vi.fn();
const createPolicyMock = vi.fn();
const updatePolicyMock = vi.fn();
const getPolicyMock = vi.fn();
const getDefaultPolicyMock = vi.fn<() => Promise<unknown>>(() => Promise.reject(new Error("not mocked")));
vi.mock("../../lib/api/policies", () => ({
  policies: {
    listPolicies: () => listPoliciesMock(),
    createPolicy: (...a: unknown[]) => createPolicyMock(...a),
    updatePolicy: (...a: unknown[]) => updatePolicyMock(...a),
    getPolicy: (...a: unknown[]) => getPolicyMock(...a),
    deletePolicy: vi.fn(),
    getDefaultPolicy: () => getDefaultPolicyMock(),
  },
}));

// The create/edit editor's PolicyPanel renders the SafetyMeter, which debounces
// a POST /policies/grade; stub it so the editor tests never touch the network.
vi.mock("../../lib/api/runs", () => ({
  runs: { gradePolicy: () => Promise.resolve({ risk_assessment: [], overall_risk: "low" }) },
}));

// New policy asks the setup status which model providers the deployment has; a
// rejection (the default here) leaves the editor on the stock starter.
const getSetupStatusMock = vi.fn<() => Promise<unknown>>(() => Promise.reject(new Error("not mocked")));
vi.mock("../../lib/api/setup", () => ({
  setup: { getSetupStatus: () => getSetupStatusMock() },
}));

// The Agent rules section under the table reads its own list; an empty one keeps it out of these tests.
vi.mock("../../lib/api/agent-rules", async (orig) => ({
  ...(await orig<typeof import("../../lib/api/agent-rules")>()),
  agentRules: { list: () => Promise.resolve([]), put: vi.fn(), remove: vi.fn() },
}));

// The person's own Azure DevOps rows; [] (no row) unless a test sets one.
const getMineMock = vi.fn<() => Promise<unknown>>(() => Promise.resolve([]));
vi.mock("../../lib/api/scm-access", () => ({
  scmAccess: { getMine: () => getMineMock() },
}));

import { PoliciesScreen } from "./policies";
import { toYaml } from "../wardyn/yaml-block";
import { POLICIES_PAGE, POLICY_DIALOG } from "../wardyn/copy/policy-dialog";
import { MemoryRouter } from "react-router-dom";
import { LaggingRouter } from "../../../test/lagging-router";
import { OperatorProvider } from "../wardyn/operator-context";
import { BOUNDARY } from "../../lib/boundary-copy";
import { STATES } from "../wardyn/states";
import { HttpError } from "../../lib/api/core";
import { PROVIDERS, PROVIDERS_EXTRA } from "../../lib/workspace-providers-copy";

function policy(over: Partial<RunPolicy> = {}): RunPolicy {
  return {
    id: "pol-1",
    name: "payments-strict",
    created_at: aheadByHours(-1),
    updated_at: aheadByHours(-1),
    spec: {
      allowed_domains: ["api.anthropic.com"],
      first_use_approval: "deny_with_review",
      min_confinement_class: "CC2",
      eligible_grants: [],
    },
    ...over,
  };
}

describe("PoliciesScreen — table row semantics (ui-secretsPolicies-1)", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([policy()]);
  });

  it("keeps the row's implicit 'row' role instead of overriding it to 'button'", async () => {
    render(<PoliciesScreen />);
    const cell = await screen.findByText("payments-strict");
    const row = cell.closest("tr")!;

    // role="button" on a <tr> strips it from the accessibility tree's table
    // structure; a plain row must still expose role="row" via getByRole.
    expect(row).not.toHaveAttribute("role", "button");
    expect(screen.getByRole("row", { name: /payments-strict/i })).toBe(row);
  });

  it("names each row's actions menu after the policy", async () => {
    render(<PoliciesScreen />);
    expect(await screen.findByRole("button", { name: "Policy actions: payments-strict" })).toBeInTheDocument();
  });

  it("stays keyboard-operable (tabIndex + Enter opens the detail sheet)", async () => {
    render(<PoliciesScreen />);
    const cell = await screen.findByText("payments-strict");
    const row = cell.closest("tr")!;
    expect(row).toHaveAttribute("tabindex", "0");

    fireEvent.keyDown(row, { key: "Enter" });
    expect(await screen.findByRole("heading", { name: "payments-strict" })).toBeInTheDocument();
  });

  // jsdom measures no layout, so this pins the structure that keeps a 128-character unbroken name off the Close
  // button: the name is a flex item of its own that may shrink and break anywhere, and the icon never shrinks.
  it("puts the policy name in its own shrinkable, breakable span in the drawer title", async () => {
    render(<PoliciesScreen />);
    fireEvent.keyDown((await screen.findByText("payments-strict")).closest("tr")!, { key: "Enter" });
    const title = await screen.findByRole("heading", { name: "payments-strict" });
    const name = within(title).getByText("payments-strict");
    expect(name.tagName).toBe("SPAN");
    expect(name.className).toContain("min-w-0");
    expect(name.className).toContain("[overflow-wrap:anywhere]");
    expect(title.querySelector("svg")!.getAttribute("class")).toContain("shrink-0");
  });
});

describe("PoliciesScreen — toolbar gating + count (ui-secretsPolicies-5)", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
  });

  it("hides the search/count/refresh toolbar while loading", () => {
    listPoliciesMock.mockReturnValue(new Promise(() => {})); // never resolves
    render(<PoliciesScreen />);
    expect(screen.queryByPlaceholderText(/search policies/i)).not.toBeInTheDocument();
  });

  it("a read the server worded shows its sentence, not the default line", async () => {
    listPoliciesMock.mockRejectedValue(new HttpError(500, "Your sentence from the server.", "load_failed"));
    render(<PoliciesScreen />);
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("reads the search text from the URL, so Back from a policy lands on the same filtered list", async () => {
    listPoliciesMock.mockResolvedValue([policy({ id: "a", name: "one" }), policy({ id: "b", name: "two" })]);
    render(
      <MemoryRouter initialEntries={["/?q=two"]}>
        <PoliciesScreen />
      </MemoryRouter>,
    );
    expect(await screen.findByText("two")).toBeInTheDocument();
    expect(screen.getByPlaceholderText(/search policies/i)).toHaveValue("two");
    expect(screen.queryByText("one")).toBeNull();
  });

  it("typing several characters quickly keeps them all while the URL answers late", async () => {
    listPoliciesMock.mockResolvedValue([policy({ id: "a", name: "one" })]);
    render(
      <LaggingRouter>
        <PoliciesScreen />
      </LaggingRouter>,
    );
    await screen.findByText("one");
    const box = screen.getByPlaceholderText(/search policies/i);
    // Each keystroke lands before the URL has echoed the last one; the box must keep what was typed.
    for (const text of ["a", "ab", "abc"]) {
      fireEvent.change(box, { target: { value: text } });
      expect(box).toHaveValue(text);
    }
    await new Promise((r) => setTimeout(r, 80));
    expect(box).toHaveValue("abc");
  });

  it("hides the toolbar (and its duplicate Refresh) on error, leaving only ErrorState's retry", async () => {
    listPoliciesMock.mockRejectedValue(new Error("boom"));
    render(<PoliciesScreen />);
    await screen.findByRole("button", { name: /retry/i });
    expect(screen.queryByPlaceholderText(/search policies/i)).not.toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: /refresh|retry/i })).toHaveLength(1);
  });

  it("shows the toolbar with an 'X of Y policies' total once ready", async () => {
    listPoliciesMock.mockResolvedValue([policy({ id: "a", name: "one" }), policy({ id: "b", name: "two" })]);
    render(<PoliciesScreen />);
    await screen.findByText("one");
    expect(screen.getByText("2 of 2 policies")).toBeInTheDocument();

    await userEvent.type(screen.getByPlaceholderText(/search policies/i), "one");
    await waitFor(() => expect(screen.getByText("1 of 2 policies")).toBeInTheDocument());
  });

  it("names the search box, not only by its placeholder", async () => {
    listPoliciesMock.mockResolvedValue([policy({ id: "a", name: "one" })]);
    render(<PoliciesScreen />);
    await screen.findByText("one");
    expect(screen.getByRole("textbox", { name: "Search policies" })).toBeInTheDocument();
  });
});

describe("PoliciesScreen — required fields + error announcement (ui-secretsPolicies-2/3)", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([]);
    createPolicyMock.mockReset();
  });

  it("marks Name and Spec as required in the create dialog", async () => {
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));

    expect(screen.getByLabelText(/^name/i)).toBeRequired();
    expect(screen.getByLabelText(/^spec/i)).toBeRequired();
  });

  it("describes what a policy is for in the dialog, not how the server handles the spec", async () => {
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));

    expect(
      screen.getByText(POLICY_DIALOG.LEDE),
    ).toBeInTheDocument();
    expect(screen.queryByText(/admin-gated|validated server-side/i)).not.toBeInTheDocument();
  });

  it("announces a rejected save via role=alert and wires it to the Save button", async () => {
    createPolicyMock.mockRejectedValue(new Error("HTTP 400: invalid spec"));
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));

    await userEvent.type(screen.getByLabelText(/^name/i), "my-policy");
    const saveBtn = screen.getByRole("button", { name: /create policy/i });
    await userEvent.click(saveBtn);

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent(/invalid spec/i);
    expect(saveBtn).toHaveAttribute("aria-describedby", alert.id);
  });
});

// F5-F9: the editor discarded a hand-written spec on Escape/overlay click,
// no draft, no confirm — the in-repo precedent (commit a91b3529, "the wizard
// is now the one edit surface, and can't be dismissed by accident") blocks
// dismissal outright rather than confirming: onPointerDownOutside/
// onEscapeKeyDown preventDefault while dirty, scoped to this dialog only.
describe("PoliciesScreen — the policy editor can't be dismissed by accident once dirty", () => {
  // ticket: F5-F9
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([]);
    createPolicyMock.mockReset();
  });

  it("blocks Escape once the Name field has been edited", async () => {
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    await userEvent.type(screen.getByLabelText(/^name/i), "my-policy");

    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape", code: "Escape" });

    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(screen.getByLabelText(/^name/i)).toHaveValue("my-policy");
  });

  it("neg: an untouched editor still closes on Escape", async () => {
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));

    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape", code: "Escape" });

    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });
});

describe("PoliciesScreen: New policy follows the deployment's model providers", () => {
  const BEDROCK_HOST = "bedrock-runtime.us-east-1.amazonaws.com";

  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([]);
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockResolvedValue({
      model_providers: [{ id: "p1", kind: "bedrock_sso", host: BEDROCK_HOST, harnesses: ["claude-code"] }],
    });
  });

  afterEach(() => getSetupStatusMock.mockReset());

  it("re-seeds an untouched spec onto the Bedrock host and leaves the editor clean", async () => {
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    await screen.findByText(/Model hosts follow/);

    const spec = screen.getByRole("dialog").querySelector("textarea") as HTMLTextAreaElement;
    await waitFor(() => expect(spec.value).toContain(BEDROCK_HOST));
    expect(spec.value).not.toContain("api.anthropic.com");

    // Untouched means not dirty: Escape closes the dialog.
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape", code: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("a slow /setup/status that settles after New policy was closed never rewrites a later Edit", async () => {
    let settle!: (v: unknown) => void;
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockReturnValueOnce(new Promise((r) => (settle = r)));
    getSetupStatusMock.mockResolvedValue({ model_providers: [] });
    listPoliciesMock.mockResolvedValue([policy()]);
    render(<PoliciesScreen />);
    await screen.findByText("payments-strict");
    await userEvent.click(screen.getAllByRole("button", { name: /new policy/i })[0]);
    await screen.findByRole("dialog");
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape", code: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    await userEvent.click(screen.getByRole("button", { name: /policy actions/i }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^edit/i }));
    const spec = (await screen.findByRole("dialog")).querySelector("textarea") as HTMLTextAreaElement;
    expect(spec.value).toContain("deny_with_review");

    settle({ model_providers: [{ id: "p1", kind: "bedrock_sso", host: BEDROCK_HOST, harnesses: ["claude-code"] }] });
    await new Promise((r) => setTimeout(r, 20));
    expect(spec.value).toContain("deny_with_review");
    expect(spec.value).not.toContain(BEDROCK_HOST);
  });

  it("a slow /setup/status of a New policy that was closed never reseeds the New policy opened after it", async () => {
    let settleFirst!: (v: unknown) => void;
    getSetupStatusMock.mockReset();
    getSetupStatusMock.mockReturnValueOnce(new Promise((r) => (settleFirst = r)));
    getSetupStatusMock.mockResolvedValueOnce({ model_providers: [] });
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    await screen.findByRole("dialog");
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape", code: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    await userEvent.click(screen.getAllByRole("button", { name: /new policy/i })[0]);
    const spec = (await screen.findByRole("dialog")).querySelector("textarea") as HTMLTextAreaElement;
    await waitFor(() => expect(getSetupStatusMock).toHaveBeenCalledTimes(2));
    await act(async () => {});

    await act(async () => settleFirst({ model_providers: [{ id: "p1", kind: "bedrock_sso", host: BEDROCK_HOST, harnesses: ["claude-code"] }] }));
    expect(spec.value).not.toContain(BEDROCK_HOST);
  });
});

// #1921: one read-only policy document, and a source editor that opens in YAML.
describe("PoliciesScreen — reading a policy never writes it", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([policy()]);
    createPolicyMock.mockReset();
    updatePolicyMock.mockReset();
    getDefaultPolicyMock.mockReset();
    getDefaultPolicyMock.mockResolvedValue({ allowed_domains: ["mirror.example"], min_confinement_class: "CC2" });
  });

  it("the selected policy and the default open on Summary, switch views, and cause no policy write", async () => {
    const user = userEvent.setup();
    render(<PoliciesScreen />);
    fireEvent.click(await screen.findByText("payments-strict"));
    const sheet = await screen.findByRole("dialog");
    fireEvent.click(within(sheet).getByText("View raw JSON"));
    expect(within(sheet).getByRole("button", { name: "Summary" })).toHaveAttribute("aria-pressed", "true");
    expect(within(sheet).getByText("Allowed hosts").nextElementSibling).toHaveTextContent("api.anthropic.com");
    for (const name of ["YAML", "JSON", "Summary"]) await user.click(within(sheet).getByRole("button", { name }));
    fireEvent.keyDown(sheet, { key: "Escape", code: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    fireEvent.click(await screen.findByText(POLICIES_PAGE.CEILING_CAPTION));
    expect(await screen.findByText("mirror.example")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "YAML" }));

    expect(updatePolicyMock).not.toHaveBeenCalled();
    expect(createPolicyMock).not.toHaveBeenCalled();
  });
});

describe("PoliciesScreen — the editor opens in YAML and saves what it parses to", () => {
  // The updated_at the editor opened with, at the server's microsecond precision: the save sends it back verbatim.
  const OPENED_AT = "2026-11-13T03:00:00.123456Z";
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([policy({ updated_at: OPENED_AT })]);
    getPolicyMock.mockReset();
    createPolicyMock.mockReset();
    updatePolicyMock.mockReset();
    updatePolicyMock.mockResolvedValue(policy());
    getDefaultPolicyMock.mockReset();
    getDefaultPolicyMock.mockRejectedValue(new Error("not mocked"));
  });

  const openEdit = async () => {
    render(<PoliciesScreen />);
    await screen.findByText("payments-strict");
    await userEvent.click(screen.getByRole("button", { name: /policy actions/i }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^edit/i }));
    return (await screen.findByLabelText(/^Spec \(YAML\)/)) as HTMLTextAreaElement;
  };

  it("seeds the stored policy as YAML and sends the parsed object, not the text", async () => {
    const box = await openEdit();
    expect(box.value).toBe(`${toYaml(policy().spec)}\n`);
    fireEvent.change(box, { target: { value: "# tightened\nallowed_domains: []\nmin_confinement_class: CC3\n" } });
    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(updatePolicyMock).toHaveBeenCalledTimes(1));
    expect(updatePolicyMock).toHaveBeenCalledWith(
      "pol-1",
      "payments-strict",
      {
        allowed_domains: [],
        min_confinement_class: "CC3",
      },
      OPENED_AT,
    );
  });

  it("a save refused because the policy was saved since keeps the draft, and Discard reloads the stored policy", async () => {
    const box = await openEdit();
    const draft = "allowed_domains:\n  - api.anthropic.com\n  - removed.example.com\nmin_confinement_class: CC2\n";
    fireEvent.change(box, { target: { value: draft } });
    updatePolicyMock.mockRejectedValueOnce(
      new HttpError(409, "Someone saved this policy since you opened it. Reload it, then apply your edit again.", "policy_stale"),
    );
    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(await screen.findByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).toBeInTheDocument();
    expect(box.value).toBe(draft);
    expect(screen.queryByText(/Someone saved this policy since you opened it/)).not.toBeInTheDocument();

    const stored = policy({ updated_at: "2026-11-13T03:05:00.654321Z", spec: { ...policy().spec, allowed_domains: ["api.anthropic.com"] } });
    getPolicyMock.mockResolvedValueOnce(stored);
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(box.value).toBe(`${toYaml(stored.spec)}\n`));
    expect(getPolicyMock).toHaveBeenCalledWith("pol-1");
    expect(screen.queryByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(updatePolicyMock).toHaveBeenCalledTimes(2));
    expect(updatePolicyMock).toHaveBeenLastCalledWith(
      "pol-1",
      "payments-strict",
      expect.objectContaining({ allowed_domains: ["api.anthropic.com"] }),
      "2026-11-13T03:05:00.654321Z",
    );
  });

  // Saves the draft into a 409 policy_stale, which raises the saved-elsewhere banner and its Discard.
  const saveIntoStale = async () => {
    updatePolicyMock.mockRejectedValueOnce(new HttpError(409, "Someone saved this policy since you opened it.", "policy_stale"));
    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await screen.findByText(PROVIDERS.SAVED_ELSEWHERE_TITLE);
  };
  const openEditOf = async (name: string) => {
    await userEvent.click(await screen.findByRole("button", { name: `Policy actions: ${name}` }));
    await userEvent.click(await screen.findByRole("menuitem", { name: /^edit/i }));
    return (await screen.findByLabelText(/^Spec \(YAML\)/)) as HTMLTextAreaElement;
  };

  it("a reload that answers after the editor closed and opened another policy leaves that policy's draft and save alone", async () => {
    const other = policy({ id: "pol-2", name: "payments-open", updated_at: "2026-11-13T03:10:00.111111Z" });
    listPoliciesMock.mockResolvedValue([policy({ updated_at: OPENED_AT }), other]);
    render(<PoliciesScreen />);
    fireEvent.change(await openEditOf("payments-strict"), { target: { value: "allowed_domains: []\nmin_confinement_class: CC2\n" } });
    await saveIntoStale();
    let answerFirst!: (p: RunPolicy) => void;
    getPolicyMock.mockReturnValueOnce(new Promise<RunPolicy>((r) => (answerFirst = r)));
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    const box = await openEditOf("payments-open");
    const draft = "allowed_domains:\n  - b.example.com\nmin_confinement_class: CC2\n";
    fireEvent.change(box, { target: { value: draft } });
    await act(async () => answerFirst(policy({ updated_at: "2026-11-13T03:05:00.654321Z" })));
    expect(box.value).toBe(draft);
    expect(screen.getByLabelText(/^Name/)).toHaveValue("payments-open");

    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(updatePolicyMock).toHaveBeenCalledTimes(2));
    expect(updatePolicyMock).toHaveBeenLastCalledWith(
      "pol-2",
      "payments-open",
      { allowed_domains: ["b.example.com"], min_confinement_class: "CC2" },
      "2026-11-13T03:10:00.111111Z",
    );
  });

  it("while Discard's reload is pending the name, the spec and Save are frozen, and Save shows it is busy", async () => {
    const box = await openEdit();
    fireEvent.change(box, { target: { value: "allowed_domains: []\nmin_confinement_class: CC2\n" } });
    await saveIntoStale();
    let answer!: (p: RunPolicy) => void;
    getPolicyMock.mockReturnValueOnce(new Promise<RunPolicy>((r) => (answer = r)));
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    const save = screen.getByRole("button", { name: "Save changes" });
    expect(screen.getByRole("dialog")).toHaveFocus();
    expect(box.closest("fieldset[inert]")).not.toBeNull();
    expect(box).toBeDisabled();
    expect(screen.getByLabelText(/^Name/)).toBeDisabled();
    expect(save).toBeDisabled();
    expect(save.querySelector(".animate-spin")).not.toBeNull();

    const stored = policy({ updated_at: "2026-11-13T03:05:00.654321Z" });
    await act(async () => answer(stored));
    expect(box).toBeEnabled();
    expect(box.value).toBe(`${toYaml(stored.spec)}\n`);
  });

  it("a reload that fails leaves the draft as it was and the editor open for edits", async () => {
    const box = await openEdit();
    const draft = "allowed_domains: []\nmin_confinement_class: CC2\n";
    fireEvent.change(box, { target: { value: draft } });
    await saveIntoStale();
    getPolicyMock.mockRejectedValueOnce(new Error("The policy could not be read."));
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    expect(await screen.findByRole("alert")).toHaveTextContent("The policy could not be read.");
    expect(box.value).toBe(draft);
    expect(box).toBeEnabled();
    expect(screen.getByText(PROVIDERS.SAVED_ELSEWHERE_TITLE)).toBeInTheDocument();
  });

  it("a reload that fails after the editor closed and opened another policy says nothing in that policy's editor", async () => {
    listPoliciesMock.mockResolvedValue([policy({ updated_at: OPENED_AT }), policy({ id: "pol-2", name: "payments-open" })]);
    render(<PoliciesScreen />);
    fireEvent.change(await openEditOf("payments-strict"), { target: { value: "allowed_domains: []\nmin_confinement_class: CC2\n" } });
    await saveIntoStale();
    let failFirst!: (e: Error) => void;
    getPolicyMock.mockReturnValueOnce(new Promise<RunPolicy>((_, j) => (failFirst = j)));
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    await openEditOf("payments-open");
    await act(async () => failFirst(new Error("The policy could not be read.")));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("an answer that names another policy is not applied", async () => {
    const box = await openEdit();
    const draft = "allowed_domains: []\nmin_confinement_class: CC2\n";
    fireEvent.change(box, { target: { value: draft } });
    await saveIntoStale();
    getPolicyMock.mockResolvedValueOnce(policy({ id: "pol-2", name: "payments-open" }));
    await userEvent.click(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD }));
    await waitFor(() => expect(box).toBeEnabled());
    expect(box.value).toBe(draft);
    expect(screen.getByLabelText(/^Name/)).toHaveValue("payments-strict");
  });

  it("the editor cannot close while a save is in flight, so its answer never lands in another policy's editor", async () => {
    const box = await openEdit();
    fireEvent.change(box, { target: { value: "allowed_domains: []\nmin_confinement_class: CC2\n" } });
    let land!: (p: RunPolicy) => void;
    updatePolicyMock.mockReturnValueOnce(new Promise<RunPolicy>((r) => (land = r)));
    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(screen.getByRole("button", { name: "Cancel" })).toBeDisabled();
    await userEvent.click(screen.getByRole("button", { name: "Close" }));
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    await act(async () => land(policy()));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("Discard is held while a second save is in flight, so its refusal cannot land over the reloaded policy", async () => {
    const box = await openEdit();
    fireEvent.change(box, { target: { value: "allowed_domains: []\nmin_confinement_class: CC2\n" } });
    await saveIntoStale();
    updatePolicyMock.mockReturnValueOnce(new Promise<RunPolicy>(() => {}));
    await userEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(screen.getByRole("button", { name: PROVIDERS_EXTRA.DISCARD_AND_RELOAD })).toBeDisabled();
  });

  it("an invalid source cannot be saved: nothing is sent, least of all the last valid policy", async () => {
    const box = await openEdit();
    fireEvent.change(box, { target: { value: "a: [" } });
    expect(screen.getByText(/^Invalid YAML — /)).toBeInTheDocument();
    const save = screen.getByRole("button", { name: "Save changes" });
    expect(save).toBeDisabled();
    fireEvent.click(save);
    expect(updatePolicyMock).not.toHaveBeenCalled();
  });
});

// #2833 and #2834: the page speaks in console voice, not wire names, and has one filled "new" action.
describe("PoliciesScreen — plain copy and one primary action (#2833, #2834)", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    getDefaultPolicyMock.mockReset();
  });

  it("names no wire field in the lede, the ceiling row, the fallback line or the editor", async () => {
    listPoliciesMock.mockResolvedValue([policy()]);
    getDefaultPolicyMock.mockRejectedValue(new Error("none"));
    const { container, unmount } = render(<PoliciesScreen />);
    await screen.findByText("payments-strict");
    expect(container.textContent).not.toMatch(/policy_id|supplied inline|server-side/);
    expect(screen.getByText(/A run names a stored policy or carries its own\./)).toBeInTheDocument();
    expect(screen.getByText(/A run that names no policy falls back/)).toBeInTheDocument();
    unmount();

    getDefaultPolicyMock.mockResolvedValue({ allowed_domains: [] });
    render(<PoliciesScreen />);
    expect(await screen.findByText(POLICIES_PAGE.CEILING_CAPTION)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/Wardyn checks the spec when you save and shows any problem here\./)).toBeInTheDocument();
    expect(dialog.textContent).not.toMatch(/server-side|admin-gated/);
  });

  it("an empty list has the header's New policy filled and the card's Create your first policy outlined", async () => {
    listPoliciesMock.mockResolvedValue([]);
    getDefaultPolicyMock.mockRejectedValue(new Error("none"));
    render(<PoliciesScreen />);
    const first = await screen.findByRole("button", { name: /create your first policy/i });
    const header = screen.getByRole("button", { name: /^new policy$/i });
    expect(first.className).toMatch(/\bborder\b/);
    expect(first.className).not.toBe(header.className);
    expect(header.className).toMatch(/bg-primary/);
    expect(first.className).not.toMatch(/(^| )bg-primary( |$)/);
  });
});

describe("PoliciesScreen — the door to the Wardyn boundary", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([]);
  });

  const renderAs = (securityOperator: boolean) =>
    render(
      <MemoryRouter>
        <OperatorProvider operator securityOperator={securityOperator}>
          <PoliciesScreen />
        </OperatorProvider>
      </MemoryRouter>,
    );

  it("a security admin gets a Wardyn boundary link to its page", async () => {
    renderAs(true);
    expect(await screen.findByRole("link", { name: BOUNDARY.TITLE })).toHaveAttribute("href", "/admin/policies/boundary");
  });

  it("a security admin gets the Agent rules section; an admin who isn't one gets none", async () => {
    renderAs(true);
    expect(await screen.findByTestId("agent-rules-section")).toBeInTheDocument();
    cleanup();
    renderAs(false);
    await screen.findByRole("button", { name: /New policy/ });
    expect(screen.queryByTestId("agent-rules-section")).toBeNull();
  });

  it("an admin who isn't a security admin gets none", async () => {
    renderAs(false);
    await screen.findByRole("button", { name: /New policy/ });
    expect(screen.queryByRole("link", { name: BOUNDARY.TITLE })).toBeNull();
  });
});

// #2146: the Azure DevOps capability lock follows the person's own row, even with one organisation.
describe("PoliciesScreen: Azure DevOps capability lock follows the person's own row", () => {
  const WIDER = { scm_access: { capability_ceiling: ["code_read", "pr"] }, model_providers: [] };
  const OWN = [{ state: "live", org: "https://dev.azure.com/acme", capability_ceiling: ["code_read"] }];

  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([]);
    getSetupStatusMock.mockReset();
    getMineMock.mockReset();
  });
  afterEach(() => {
    getSetupStatusMock.mockReset();
    getMineMock.mockReset();
    getMineMock.mockResolvedValue([]);
  });

  it("locks against the person's row when /setup/status settles first", async () => {
    let settleMine!: (v: unknown) => void;
    getSetupStatusMock.mockResolvedValue(WIDER);
    getMineMock.mockReturnValue(new Promise((r) => (settleMine = r)));
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    await screen.findByRole("dialog");
    await waitFor(() => expect(screen.getByRole("checkbox", { name: /^Contribute to pull requests/ })).toBeEnabled());
    settleMine(OWN);
    await waitFor(() => expect(screen.getByRole("checkbox", { name: /^Contribute to pull requests/ })).toBeDisabled());
    expect(screen.getByRole("checkbox", { name: /^Read code/ })).toBeEnabled();
  });

  it("locks against the person's row when /me/scm-access settles first", async () => {
    let settleSetup!: (v: unknown) => void;
    getMineMock.mockResolvedValue(OWN);
    getSetupStatusMock.mockReturnValue(new Promise((r) => (settleSetup = r)));
    render(<PoliciesScreen />);
    await screen.findByText(/no policies yet/i);
    await userEvent.click(screen.getByRole("button", { name: /new policy/i }));
    await screen.findByRole("dialog");
    await waitFor(() => expect(screen.getByRole("checkbox", { name: /^Contribute to pull requests/ })).toBeDisabled());
    settleSetup(WIDER);
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByRole("checkbox", { name: /^Contribute to pull requests/ })).toBeDisabled();
    expect(screen.getByRole("checkbox", { name: /^Read code/ })).toBeEnabled();
  });
});

describe("PoliciesScreen — the UI apps row names a desktop app", () => {
  beforeEach(() => {
    listPoliciesMock.mockReset();
    listPoliciesMock.mockResolvedValue([
      policy({
        spec: {
          ...policy().spec,
          ui_apps: [
            { name: "desk", port: 6080, kind: "desktop" },
            { name: "editor", port: 8080 },
          ],
        },
      }),
    ]);
  });

  it("marks an app of kind desktop whatever its name, and leaves another app as it was", async () => {
    render(<PoliciesScreen />);
    fireEvent.click(await screen.findByText("payments-strict"));
    const sheet = await screen.findByRole("dialog");
    const row = within(sheet).getAllByText("UI apps").find((el) => el.className === "label-eyebrow");
    expect(row?.nextElementSibling).toHaveTextContent("desk (desktop) → localhost:6080/, editor → localhost:8080/");
  });
});
