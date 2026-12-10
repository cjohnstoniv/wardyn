/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ADO } from "../../../../../lib/ado-entra-copy";
import { ADO_PAT } from "../../../../../lib/ado-pat-copy";
import { HttpError } from "../../../../../lib/api/core";
import { health, type Me } from "../../../../../lib/api/health";
import { secrets } from "../../../../../lib/api/secrets";
import { HARNESS_NAMES, SCENARIO_ACCESS, SETUP_ITEMS } from "../../../../../lib/new-run-fixtures/scenarios/tools";
import type { SetupItem } from "../../../../../lib/types/preflight";
import { NR_SHARED } from "../../../../wardyn/copy/new-run/shared";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import { OperatorProvider } from "../../../../wardyn/operator-context";
import type { RunIntent } from "../../draft/run-intent";
import { needsSetup, providerControlId, setupDoor, setupRowId, signInProvider } from "../../lenses/tools-lens";
import { SetupNeeded, type SetupNeededProps } from "./setup-needed";
import { RAIL_PROVIDER } from "../../../../wardyn/copy/new-run-rail";

const openDoor = vi.fn();
vi.mock("../../../../wardyn/model-access-context", () => ({
  useModelAccessDoor: () => ({ openDoor, open: false }),
  useShellSetupStatus: () => ({ status: { model_providers: [{ id: "bedrock", name: "Bedrock" }] }, refresh: () => {} }),
}));

const adoConnect = vi.hoisted(() => ({ connect: vi.fn(), connectFallback: vi.fn(), cancel: vi.fn(), connecting: false, blockedUrl: null as string | null }));
vi.mock("../../../../../lib/hooks/use-ado-connect", () => ({ useAdoConnect: () => adoConnect }));

const BEDROCK_RUN: RunIntent = { tools: [{ id: "claude-code", kind: "harness", model_provider: "bedrock" }] };
const COMPONENT_SECRET: SetupItem = { ...SETUP_ITEMS.addSecret, id: "secret:billing-key", label: "billing-key", required_by: "Billing API", fix: { action: "add_secret", secret_name: "billing-key" } };
// A secret the run names through overrides.agent.add_secrets, as a template or Run again replays it.
const ADDED_SECRET: SetupItem = { ...SETUP_ITEMS.addSecret, id: "secret:sentry-token", label: "sentry-token", required_by: "claude-code", fix: { action: "add_secret", secret_name: "sentry-token" } };

const onDone = vi.fn();
function show(items: SetupItem[], over: Partial<SetupNeededProps> = {}) {
  render(<SetupNeeded items={items} pending={new Set()} done={new Set()} intent={BEDROCK_RUN} names={HARNESS_NAMES} onDone={onDone} {...over} />);
}

let setSecret: Mock<typeof secrets.setSecret>;
beforeEach(() => {
  setSecret = vi.spyOn(secrets, "setSecret").mockResolvedValue(undefined);
  vi.spyOn(health, "whoami").mockResolvedValue(null);
});
afterEach(() => {
  cleanup();
  adoConnect.connect.mockReset();
  adoConnect.connectFallback.mockReset();
  adoConnect.blockedUrl = null;
  vi.restoreAllMocks();
  openDoor.mockReset();
  onDone.mockReset();
});

describe("Setup still needed", () => {
  it("says there is nothing to set up when the server lists nothing", () => {
    show([]);
    expect(screen.getByRole("heading", { level: 2, name: NR_TOOLS.SETUP_TITLE })).toBeInTheDocument();
    expect(screen.getByText(NR_TOOLS.SETUP_BODY)).toBeInTheDocument();
    expect(screen.getByText(NR_TOOLS.SETUP_ALL_SET)).toBeInTheDocument();
  });

  it("Choose focuses the harness's model-provider control", async () => {
    render(<select id={providerControlId("codex-cli")} />);
    show(SCENARIO_ACCESS.interactive2.setup);
    expect(screen.getByText(NR_TOOLS.SETUP_CHOOSE_PROVIDER("Codex CLI"))).toBeInTheDocument();
    await userEvent.click(await screen.findByRole("button", { name: NR_TOOLS.SETUP_CHOOSE }));
    expect(document.getElementById(providerControlId("codex-cli"))).toHaveFocus();
  });

  it("Sign in opens the shared model-provider door for the provider chosen for that harness, and is Done once signed in", async () => {
    show([SETUP_ITEMS.signIn]);
    expect(screen.getByText(NR_TOOLS.SETUP_SIGN_IN_TO("Bedrock"))).toBeInTheDocument();
    const trigger = screen.getByRole("button", { name: NR_TOOLS.SETUP_SIGN_IN });
    await userEvent.click(trigger);
    expect(openDoor).toHaveBeenCalledWith(expect.objectContaining({ for: { provider: "bedrock" }, returnTo: trigger }));
    expect(onDone).not.toHaveBeenCalled();
    openDoor.mock.calls[0][0].onSignedIn();
    expect(onDone).toHaveBeenCalledWith(SETUP_ITEMS.signIn.id);
  });

  it("shows an item the server now reports satisfied as Done with no door, and leaves the rest", () => {
    show([SETUP_ITEMS.signIn, COMPONENT_SECRET], { done: new Set([SETUP_ITEMS.signIn.id]) });
    expect(screen.getAllByText(NR_TOOLS.SETUP_DONE)).toHaveLength(1);
    expect(screen.queryByRole("button", { name: NR_TOOLS.SETUP_SIGN_IN })).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD })).toBeInTheDocument();
  });

  it("shows an item finished here but not yet answered with neither Done nor a door", () => {
    show([SETUP_ITEMS.signIn], { pending: new Set([SETUP_ITEMS.signIn.id]) });
    expect(screen.queryByText(NR_TOOLS.SETUP_DONE)).not.toBeInTheDocument();
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });

  it("never shows a wire id as text when the name is unknown", () => {
    const item: SetupItem = { ...SETUP_ITEMS.chooseProvider, label: RAIL_PROVIDER.PLACEHOLDER };
    show([item, { ...SETUP_ITEMS.signIn, required_by: "claude-code" }], { names: undefined, intent: {} });
    expect(screen.queryByText(/codex-cli|claude-code/)).not.toBeInTheDocument();
  });

  it("gives an item with no door here no button, still listed", () => {
    const scan: SetupItem = { id: "workspace:web", kind: "workspace", label: "Scan the repository", required_by: "acme/web", status: "missing", fix: { action: "scan_workspace", workspace_id: "w1" } };
    const azure: SetupItem = { id: "llm_access:cli", kind: "llm_access", label: "Sign in to Azure", required_by: "Azure CLI", status: "missing", fix: { action: "sign_in", target: "azure_cli", id: "az" } };
    show([scan, azure]);
    expect(screen.getByText("Scan the repository")).toBeInTheDocument();
    expect(screen.getByText("Sign in to Azure")).toBeInTheDocument();
    expect(screen.queryByRole("button")).not.toBeInTheDocument();
  });
});

// The server's step-5 item for a person's own Azure DevOps lane that is not connected.
const ADO_SIGN_IN: SetupItem = { id: "repo_credential:azure_devops:acme", kind: "repo_credential", label: "Sign in to Azure DevOps", required_by: "acme", status: "missing", fix: { action: "sign_in", target: "azure_devops" } };

describe("the Azure DevOps connect door", () => {
  it("opens the existing connect popup, and is Done once the person reads connected", async () => {
    adoConnect.connect.mockResolvedValue(true);
    show([ADO_SIGN_IN], { intent: {} });
    expect(screen.getByText("Sign in to Azure DevOps")).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: ADO_PAT.MEMBER_CONNECT }));
    expect(adoConnect.connect).toHaveBeenCalledTimes(1);
    expect(openDoor).not.toHaveBeenCalled();
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(ADO_SIGN_IN.id));
  });

  it("is not Done when the person closes the popup, and offers the link when the browser blocked it", async () => {
    adoConnect.connect.mockResolvedValue(false);
    adoConnect.blockedUrl = "/api/v1/scm/azure-devops/signin";
    adoConnect.connectFallback.mockResolvedValue(true);
    show([ADO_SIGN_IN], { intent: {} });
    await userEvent.click(screen.getByRole("button", { name: ADO_PAT.MEMBER_CONNECT }));
    expect(onDone).not.toHaveBeenCalled();
    expect(screen.getByText(ADO.CONNECT_POPUP_BLOCKED, { exact: false })).toBeInTheDocument();
    const link = screen.getByRole("link", { name: ADO.CONNECT_POPUP_OPEN });
    expect(link).toHaveAttribute("href", "/api/v1/scm/azure-devops/signin");
    await userEvent.click(link);
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(ADO_SIGN_IN.id));
  });
});

describe("the add-token door", () => {
  // DR-0121: a secret that comes from an added secret has the same door as a component's.
  it.each([["a component's secret", COMPONENT_SECRET], ["an added secret (Run again, a template)", ADDED_SECRET]])(
    "%s opens a dialog on its first field and saves the token as the named secret",
    async (_name, item) => {
      show([item]);
      await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
      const dialog = screen.getByRole("dialog", { name: item.label });
      expect(within(dialog).getByText(NR_TOOLS.TOKEN_INTRO)).toBeInTheDocument();
      const field = within(dialog).getByLabelText(NR_TOOLS.TOKEN_LABEL);
      await waitFor(() => expect(field).toHaveFocus());
      expect(within(dialog).getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM })).toBeDisabled();
      await userEvent.type(field, "s3cret");
      await userEvent.click(within(dialog).getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
      await waitFor(() => expect(onDone).toHaveBeenCalledWith(item.id));
      expect(secrets.setSecret).toHaveBeenCalledWith(item.fix?.secret_name, "s3cret", { scope: "shared", createOnly: true });
      expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    },
  );

  it("keeps the dialog open and says the server's sentence when the save is refused", async () => {
    setSecret.mockRejectedValue(new Error("secret store is read-only"));
    show([COMPONENT_SECRET]);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    expect(await screen.findByRole("alert")).toHaveTextContent("secret store is read-only");
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(onDone).not.toHaveBeenCalled();
  });

  it("a token name the server already holds: the first save stores nothing and warns; Overwrite secret replaces it", async () => {
    vi.spyOn(health, "whoami").mockResolvedValue({ operator: true } as Me);
    setSecret.mockRejectedValueOnce(new HttpError(409, "A secret with this name already exists", "secret_exists")).mockResolvedValue(undefined);
    show([COMPONENT_SECRET]);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(onDone).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(COMPONENT_SECRET.id));
    expect(secrets.setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: "shared", createOnly: false });
  });

  it("after the overwrite warning, Enter in the field stores nothing: only Overwrite secret replaces the stored token", async () => {
    vi.spyOn(health, "whoami").mockResolvedValue({ operator: true } as Me);
    setSecret.mockRejectedValueOnce(new HttpError(409, "A secret with this name already exists", "secret_exists")).mockResolvedValue(undefined);
    show([COMPONENT_SECRET]);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok{Enter}");
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "{Enter}");
    expect(secrets.setSecret).toHaveBeenCalledTimes(1);
    expect(onDone).not.toHaveBeenCalled();
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(COMPONENT_SECRET.id));
    expect(secrets.setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: "shared", createOnly: false });
  });

  // The warning was for one namespace. A role change since the refusal moves the next save to the other one, which
  // is another destination: create-only again, with its own warning if it is occupied.
  it.each([
    ["a member's personal secret, then promoted", false, true, "personal", "shared"],
    ["an administrator's shared secret, then demoted", true, false, "shared", "personal"],
  ] as const)("a role change between the refusal and Overwrite secret (%s) overwrites nothing", async (_name, firstOperator, nowOperator, first, second) => {
    const exists = () => new HttpError(409, "A secret with this name already exists", "secret_exists");
    setSecret.mockRejectedValueOnce(exists()).mockRejectedValueOnce(exists()).mockResolvedValue(undefined);
    const whoami = vi.spyOn(health, "whoami").mockResolvedValue({ operator: firstOperator } as Me);
    render(
      <OperatorProvider operator={firstOperator}>
        <SetupNeeded items={[COMPONENT_SECRET]} pending={new Set()} done={new Set()} intent={BEDROCK_RUN} names={HARNESS_NAMES} onDone={onDone} />
      </OperatorProvider>,
    );
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    expect(setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: first, createOnly: true });
    whoami.mockResolvedValue({ operator: nowOperator } as Me);
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(setSecret).toHaveBeenCalledTimes(2));
    expect(setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: second, createOnly: true });
    expect(onDone).not.toHaveBeenCalled();
    // The other namespace holds the name too: its own warning, and only the button after it replaces.
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(onDone).toHaveBeenCalledWith(COMPONENT_SECRET.id));
    expect(setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: second, createOnly: false });
  });

  it("a /me read that fails after the refusal keeps the save create-only: the old warning authorises nothing", async () => {
    setSecret.mockRejectedValueOnce(new HttpError(409, "A secret with this name already exists", "secret_exists")).mockRejectedValue(new HttpError(409, "A secret with this name already exists", "secret_exists"));
    const whoami = vi.spyOn(health, "whoami").mockResolvedValue({ operator: true } as Me);
    show([COMPONENT_SECRET]);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    whoami.mockResolvedValue(null);
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(setSecret).toHaveBeenCalledTimes(2));
    expect(setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: "shared", createOnly: true });
    expect(onDone).not.toHaveBeenCalled();
  });

  it("a refusal before this tab knows the namespace is not a confirmation of any namespace", async () => {
    setSecret.mockRejectedValue(new HttpError(409, "A secret with this name already exists", "secret_exists"));
    render(
      <OperatorProvider operator={true} operatorResolved={false}>
        <SetupNeeded items={[COMPONENT_SECRET]} pending={new Set()} done={new Set()} intent={BEDROCK_RUN} names={HARNESS_NAMES} onDone={onDone} />
      </OperatorProvider>,
    );
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    expect(await screen.findByText(/already exists/i)).toBeInTheDocument();
    vi.spyOn(health, "whoami").mockResolvedValue({ operator: true } as Me);
    await userEvent.click(screen.getByRole("button", { name: "Overwrite secret" }));
    await waitFor(() => expect(setSecret).toHaveBeenCalledTimes(2));
    expect(setSecret).toHaveBeenLastCalledWith("billing-key", "tok", { scope: "shared", createOnly: true });
    expect(onDone).not.toHaveBeenCalled();
  });

  it.each([
    ["a member's own namespace", false, true, "personal"],
    ["an administrator's shared namespace", true, true, "shared"],
    ["the role-placed route before this tab knows who is signed in", true, false, undefined],
  ] as const)("saves to %s", async (_name, operator, operatorResolved, scope) => {
    render(
      <OperatorProvider operator={operator} operatorResolved={operatorResolved}>
        <SetupNeeded items={[COMPONENT_SECRET]} pending={new Set()} done={new Set()} intent={BEDROCK_RUN} names={HARNESS_NAMES} onDone={onDone} />
      </OperatorProvider>,
    );
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    await waitFor(() => expect(secrets.setSecret).toHaveBeenCalledWith("billing-key", "tok", { scope, createOnly: true }));
  });

  // The preflight reads the shared namespace for an administrator and the person's own (with the shared one) for
  // anyone else, by the role the server holds now: the save follows that role, not the one this tab read at load.
  it.each([
    ["promoted since this tab read /me: the shared namespace", false, true, "shared"],
    ["demoted since this tab read /me: their own namespace", true, false, "personal"],
  ] as const)("a person %s", async (_name, tabOperator, nowOperator, scope) => {
    vi.spyOn(health, "whoami").mockResolvedValue({ operator: nowOperator } as Me);
    render(
      <OperatorProvider operator={tabOperator}>
        <SetupNeeded items={[COMPONENT_SECRET]} pending={new Set()} done={new Set()} intent={BEDROCK_RUN} names={HARNESS_NAMES} onDone={onDone} />
      </OperatorProvider>,
    );
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.TOKEN_CONFIRM }));
    await waitFor(() => expect(secrets.setSecret).toHaveBeenCalledWith("billing-key", "tok", { scope, createOnly: true }));
  });

  it("Cancel saves nothing", async () => {
    show([COMPONENT_SECRET]);
    await userEvent.click(screen.getByRole("button", { name: NR_TOOLS.SETUP_ADD }));
    await userEvent.type(screen.getByLabelText(NR_TOOLS.TOKEN_LABEL), "tok");
    await userEvent.click(screen.getByRole("button", { name: NR_SHARED.CANCEL }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(secrets.setSecret).not.toHaveBeenCalled();
    expect(onDone).not.toHaveBeenCalled();
  });
});

describe("which items need setup", () => {
  it("only an item the server reports missing does", () => {
    expect(needsSetup(COMPONENT_SECRET)).toBe(true);
    expect(needsSetup({ ...COMPONENT_SECRET, status: "satisfied" })).toBe(false);
    expect(needsSetup({ ...COMPONENT_SECRET, status: "unverified" })).toBe(false);
  });

  it("each row carries the id a link from Review focuses", () => {
    show([COMPONENT_SECRET]);
    expect(document.getElementById(setupRowId(COMPONENT_SECRET))).toBeInTheDocument();
  });
});

describe("setup doors", () => {
  it("maps each fix action to its door, and an add-secret from any source to the add door", () => {
    expect(setupDoor(SETUP_ITEMS.chooseProvider)).toBe("choose");
    expect(setupDoor(SETUP_ITEMS.signIn)).toBe("sign_in");
    expect(setupDoor(ADO_SIGN_IN)).toBe("connect");
    expect(setupDoor({ ...ADO_SIGN_IN, fix: { action: "sign_in", target: "azure_cli" } })).toBeUndefined();
    expect(setupDoor(COMPONENT_SECRET)).toBe("add");
    expect(setupDoor(ADDED_SECRET)).toBe("add");
    expect(setupDoor({ ...COMPONENT_SECRET, fix: { action: "add_secret" } })).toBeUndefined();
    expect(setupDoor({ ...COMPONENT_SECRET, fix: undefined })).toBeUndefined();
  });

  it("signs in to the provider chosen for the harness the item names", () => {
    expect(signInProvider(BEDROCK_RUN, SETUP_ITEMS.signIn)).toBe("bedrock");
    expect(signInProvider({}, SETUP_ITEMS.signIn)).toBeUndefined();
  });
});
