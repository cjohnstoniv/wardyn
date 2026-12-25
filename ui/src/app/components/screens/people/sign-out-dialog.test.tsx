/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #3790: the sign-out confirm lists the service identities the person sponsors beside an unticked box. The strings
// are written out, not read from the copy module, so a drift in people.ts fails this suite.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ServiceIdentity } from "../../../lib/types/service-identities";

const signOutMock = vi.fn();
const listMock = vi.fn();
const getMock = vi.fn();
const suspendMock = vi.fn();
vi.mock("../../../lib/api/people", () => ({ people: { signOutEverywhere: (...a: unknown[]) => signOutMock(...a) } }));
vi.mock("../../../lib/api/service-identities", () => ({
  serviceIdentities: {
    listSponsoredBy: (...a: unknown[]) => listMock(...a),
    get: (...a: unknown[]) => getMock(...a),
    suspend: (...a: unknown[]) => suspendMock(...a),
  },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(() => "toast-ok"), error: vi.fn(() => "toast-err"), dismiss: vi.fn() } }));

import { toast } from "sonner";
import { HttpError } from "../../../lib/api/core";
import { endSignOut } from "../../../lib/account-toasts";
import { aheadByHours } from "../../../lib/test-clock";
import { PEOPLE_PAGE as P } from "../../wardyn/copy/people";
import { OperatorProvider } from "../../wardyn/operator-context";
import { SignOutDialog } from "./sign-out-dialog";

const si = (name: string, state: ServiceIdentity["state"] = "active", description = `${name} job`): ServiceIdentity => ({
  name,
  description,
  sponsor: "sub-dana",
  sponsor_since: aheadByHours(-48),
  user_type: "standard",
  sponsor_cap: false,
  created_by: "root",
  created_at: aheadByHours(-48),
  state,
});

const noWords = () => Object.assign(new HttpError(500, "suspend service identity", "internal_error"), { said: "" });

function open() {
  const onClose = vi.fn();
  const onChanged = vi.fn();
  const user = userEvent.setup();
  render(<SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={onClose} onChanged={onChanged} />);
  return { user, onClose, onChanged };
}

const dialog = () => screen.findByRole("alertdialog");
const box = () => screen.queryByRole("checkbox", { name: "Also suspend these services" });

beforeEach(() => {
  for (const m of [signOutMock, listMock, getMock, suspendMock, toast.success, toast.error]) vi.mocked(m).mockReset();
  vi.mocked(toast.success).mockReturnValue("toast-ok");
  vi.mocked(toast.error).mockReturnValue("toast-err");
  signOutMock.mockResolvedValue(undefined);
  suspendMock.mockImplementation((name: string) => Promise.resolve(si(name, "suspended")));
});

describe("the sponsored services in the sign-out confirm", () => {
  it("hides the box and says so when the person sponsors none", async () => {
    listMock.mockResolvedValue([]);
    open();
    const d = await dialog();
    expect(await within(d).findByText("dana@corp.example sponsors no service identities.")).toBeInTheDocument();
    expect(box()).toBeNull();
    expect(within(d).getByRole("button", { name: "Sign out everywhere" })).toBeEnabled();
    expect(listMock).toHaveBeenCalledWith("sub-dana");
  });

  it("leaves out a retired identity, which cannot be suspended", async () => {
    listMock.mockResolvedValue([si("gone", "retired")]);
    open();
    expect(await screen.findByText("dana@corp.example sponsors no service identities.")).toBeInTheDocument();
    expect(screen.queryByText("gone")).toBeNull();
  });

  it("says it is loading while the list is read, with sign-out already enabled", async () => {
    listMock.mockReturnValue(new Promise(() => {}));
    open();
    const d = await dialog();
    expect(within(d).getByText("Loading the service identities this person sponsors…")).toBeInTheDocument();
    expect(box()).toBeNull();
    expect(within(d).getByRole("button", { name: "Sign out everywhere" })).toBeEnabled();
  });

  it("lists them with their state, the box unticked and no hint until it is ticked", async () => {
    listMock.mockResolvedValue([si("nightly-build", "active", "Builds main every night"), si("release-bot", "sponsor_inactive", "Tags releases")]);
    const { user } = open();
    const d = await dialog();
    expect(await within(d).findByRole("heading", { name: "Service identities dana@corp.example sponsors (2)" })).toBeInTheDocument();
    expect(within(d).getByText("On its own, signing out does not stop them: their tokens, namespace bindings and workload launches keep working.")).toBeInTheDocument();
    expect(within(d).getByText("nightly-build")).toBeInTheDocument();
    expect(within(d).getByText("Builds main every night")).toBeInTheDocument();
    expect(within(d).getByText("Active")).toBeInTheDocument();
    expect(within(d).getByText("Sponsor inactive")).toBeInTheDocument();
    const tick = box()!;
    expect(tick).not.toBeChecked();
    expect(within(d).queryByText(/^Each will be suspended/)).toBeNull();
    expect(within(d).getByRole("button", { name: "Sign out everywhere" })).toBeInTheDocument();
    await user.click(tick);
    expect(tick).toBeChecked();
    const hint = within(d).getByText(
      "Each will be suspended: its tokens are refused, its runs end, running or waiting, and its namespace bindings and workload launches start nothing. An admin can resume it later; runs that ended stay ended.",
    );
    expect(tick).toHaveAccessibleDescription(hint.textContent ?? "");
    expect(within(d).getByRole("button", { name: "Sign out and suspend 2" })).toBeInTheDocument();
  });

  it("lists an identity named constructor with its state", async () => {
    listMock.mockResolvedValue([si("constructor")]);
    open();
    const d = await dialog();
    expect(await within(d).findByText("constructor")).toBeInTheDocument();
    expect(within(d).getByText("Active")).toBeInTheDocument();
  });

  it("opens unticked every time, whatever the last open left", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    const user = userEvent.setup();
    const props = { principal: "sub-dana", label: "dana@corp.example", onClose: vi.fn(), onChanged: vi.fn() };
    const { rerender } = render(<SignOutDialog open {...props} />);
    await within(await dialog()).findByText("nightly-build");
    await user.click(box()!);
    expect(box()).toBeChecked();
    rerender(<SignOutDialog open={false} {...props} />);
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    rerender(<SignOutDialog open {...props} />);
    await within(await dialog()).findByText("nightly-build");
    expect(box()).not.toBeChecked();
  });

  it("scrolls a long list inside the box and keeps the counts outside it", async () => {
    listMock.mockResolvedValue(Array.from({ length: 214 }, (_, n) => si(`svc-${String(n).padStart(3, "0")}`, n < 3 ? "suspended" : "active")));
    const { user } = open();
    const d = await dialog();
    expect(await within(d).findByRole("heading", { name: "Service identities dana@corp.example sponsors (214)" })).toBeInTheDocument();
    const list = within(d).getByRole("list");
    expect(list).toHaveAttribute("tabindex", "0");
    expect(list.className).toContain("max-h-[214px]");
    expect(within(d).getAllByText("Already suspended; left as it is")).toHaveLength(3);
    await user.click(box()!);
    expect(within(d).getByRole("button", { name: "Sign out and suspend 211" })).toBeInTheDocument();
  });

  it("a load that fails says so, leaves sign-out enabled and signs out without the box", async () => {
    listMock.mockRejectedValueOnce(new Error("down"));
    const { user, onClose, onChanged } = open();
    const d = await dialog();
    expect(
      await within(d).findByText("Wardyn couldn't load the service identities this person sponsors, so none can be suspended from here. Signing out still works."),
    ).toBeInTheDocument();
    expect(box()).toBeNull();
    await user.click(within(d).getByRole("button", { name: "Sign out everywhere" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(signOutMock).toHaveBeenCalledWith("sub-dana");
    expect(onChanged).toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith("Signed dana@corp.example out of every browser and CLI session.");
  });

  it("Retry after a failed load reads the list again", async () => {
    listMock.mockRejectedValueOnce(new Error("down")).mockResolvedValueOnce([si("nightly-build")]);
    const { user } = open();
    const d = await dialog();
    await user.click(await within(d).findByRole("button", { name: "Retry" }));
    expect(await within(d).findByText("nightly-build")).toBeInTheDocument();
    expect(listMock).toHaveBeenCalledTimes(2);
  });
});

describe("signing out", () => {
  it("unticked signs out and suspends nothing, with today's toast", async () => {
    listMock.mockResolvedValue([si("nightly-build"), si("release-bot")]);
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(within(d).getByRole("button", { name: "Sign out everywhere" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(signOutMock).toHaveBeenCalledWith("sub-dana");
    expect(suspendMock).not.toHaveBeenCalled();
    expect(toast.success).toHaveBeenCalledWith("Signed dana@corp.example out of every browser and CLI session.");
  });

  it("ticked signs out first, then suspends each listed service once and skips one already suspended", async () => {
    const order: string[] = [];
    signOutMock.mockImplementation(async () => void order.push("sign-out"));
    suspendMock.mockImplementation(async (name: string) => void order.push(`suspend ${name}`));
    listMock.mockResolvedValue([si("nightly-build"), si("docs-sync", "suspended"), si("release-bot")]);
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    expect(within(d).getByRole("heading", { name: "Service identities dana@corp.example sponsors (3)" })).toBeInTheDocument();
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 2" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(order).toEqual(["sign-out", "suspend nightly-build", "suspend release-bot"]);
    expect(toast.success).toHaveBeenCalledWith(
      "Signed dana@corp.example out of every browser and CLI session and suspended 2 service identities: nightly-build, release-bot. Resume one with wardyn service-identity update <name> --resume.",
    );
  });

  it("a failed sign-out suspends nothing, keeps the dialog open and the box as it was", async () => {
    signOutMock.mockRejectedValue(new HttpError(500, "revoke sessions", "internal_error"));
    listMock.mockResolvedValue([si("nightly-build")]);
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("revoke sessions"));
    expect(suspendMock).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
    expect(box()).toBeChecked();
    expect(within(d).getByRole("button", { name: "Sign out and suspend 1" })).toBeEnabled();
  });

  it("cannot be closed while it suspends, and says how far it has got", async () => {
    const release: Array<() => void> = [];
    suspendMock.mockImplementation((name: string) => new Promise((resolve) => release.push(() => resolve(si(name, "suspended")))));
    listMock.mockResolvedValue([si("nightly-build"), si("release-bot")]);
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 2" }));
    const working = await within(d).findByRole("button", { name: "Suspending 1 of 2…" });
    expect(working).toBeDisabled();
    expect(within(d).getByRole("button", { name: "Cancel" })).toBeDisabled();
    expect(box()).toBeDisabled();
    await user.keyboard("{Escape}");
    expect(onClose).not.toHaveBeenCalled();
    release[0]();
    await within(d).findByRole("button", { name: "Suspending 2 of 2…" });
    release[1]();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
  });
});

describe("when a suspend fails", () => {
  it("tells the two failures apart, keeps the sign-out, counts a suspended service with runs left, and Retry sends only those", async () => {
    listMock.mockResolvedValue([si("backup"), si("ci-runner-c"), si("release-bot")]);
    suspendMock.mockImplementation((name: string) => (name === "backup" ? Promise.resolve(si(name, "suspended")) : Promise.reject(noWords())));
    getMock.mockImplementation((name: string) => Promise.resolve(si(name, name === "release-bot" ? "suspended" : "active")));
    const { user, onClose, onChanged } = open();
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 3" }));

    expect(await within(d).findByRole("heading", { name: "Signed out, 2 services need another try" })).toBeInTheDocument();
    expect(within(d).getByText("Signed out of every browser and CLI session. 2 of 3 suspended.")).toBeInTheDocument();
    const items = within(d).getAllByRole("listitem");
    expect(items).toHaveLength(2);
    expect(items[0]).toHaveTextContent("ci-runner-c");
    expect(items[0]).toHaveTextContent("Not suspended");
    expect(items[0]).toHaveTextContent("Wardyn couldn't suspend it. Try again.");
    expect(items[1]).toHaveTextContent("release-bot");
    expect(items[1]).toHaveTextContent("Suspended, runs left");
    expect(items[1]).toHaveTextContent("Suspended, but Wardyn couldn't end all of its runs. Retry ends the rest.");
    expect(within(d).queryByText("internal_error")).toBeNull();
    expect(toast.success).not.toHaveBeenCalled();
    expect(onClose).not.toHaveBeenCalled();
    expect(onChanged).toHaveBeenCalledTimes(1);
    expect(signOutMock).toHaveBeenCalledTimes(1);

    suspendMock.mockClear();
    suspendMock.mockImplementation((name: string) => Promise.resolve(si(name, "suspended")));
    await user.click(within(d).getByRole("button", { name: "Retry (2)" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock.mock.calls.map((c) => c[0])).toEqual(["ci-runner-c", "release-bot"]);
    expect(signOutMock).toHaveBeenCalledTimes(1);
    expect(toast.success).toHaveBeenCalledWith(
      "Signed dana@corp.example out of every browser and CLI session and suspended 3 service identities: backup, ci-runner-c, release-bot. Resume one with wardyn service-identity update <name> --resume.",
    );
  });

  it("shows a worded reason in place of the default, and one failure reads as one", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    suspendMock.mockRejectedValue(Object.assign(new HttpError(403, "forbidden", "forbidden"), { said: "Only an admin may suspend it." }));
    getMock.mockResolvedValue(si("nightly-build"));
    const { user } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    expect(await within(d).findByRole("heading", { name: "Signed out, 1 service needs another try" })).toBeInTheDocument();
    expect(within(d).getByText("Only an admin may suspend it.")).toBeInTheDocument();
    expect(within(d).queryByText("Wardyn couldn't suspend it. Try again.")).toBeNull();
    expect(within(d).getByText("Signed out of every browser and CLI session. 0 of 1 suspended.")).toBeInTheDocument();
  });

  it("says a suspend that failed and could not be read back is unconfirmed, not that it is not suspended", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    suspendMock.mockRejectedValue(noWords());
    getMock.mockRejectedValue(new Error("down"));
    const { user } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    expect(await within(d).findByText("Suspension unconfirmed")).toBeInTheDocument();
    expect(within(d).getByText("Wardyn couldn't confirm whether it was suspended. Check its state, then retry.")).toBeInTheDocument();
    expect(within(d).getByText("Signed out of every browser and CLI session. 0 of 1 suspended. 1 could not be confirmed either way.")).toBeInTheDocument();
    expect(within(d).queryByText("Not suspended")).toBeNull();
    expect(within(d).getByRole("button", { name: "Retry (1)" })).toBeEnabled();
  });

  it("closes from the failure dialog with Close", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    suspendMock.mockRejectedValue(noWords());
    getMock.mockResolvedValue(si("nightly-build"));
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    await user.click(await within(d).findByRole("button", { name: "Close" }));
    expect(onClose).toHaveBeenCalled();
  });
});

describe("a retry", () => {
  it("stays on the result with a busy button, then shows the result again", async () => {
    listMock.mockResolvedValue([si("backup"), si("ci-runner-c")]);
    suspendMock.mockRejectedValue(noWords());
    getMock.mockImplementation((name: string) => Promise.resolve(si(name, "active")));
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 2" }));
    await within(d).findByRole("heading", { name: "Signed out, 2 services need another try" });

    const release: Array<(ok: boolean) => void> = [];
    suspendMock.mockReset();
    suspendMock.mockImplementation(
      (name: string) => new Promise((resolve, reject) => release.push((ok) => (ok ? resolve(si(name, "suspended")) : reject(noWords())))),
    );
    await user.click(within(d).getByRole("button", { name: "Retry (2)" }));
    const busyButton = await within(d).findByRole("button", { name: "Suspending 1 of 2…" });
    expect(busyButton).toBeDisabled();
    expect(within(d).getByRole("button", { name: "Close" })).toBeDisabled();
    // Still the result, not the confirm: no box, no Sign out button.
    expect(within(d).getByRole("heading", { name: "Signed out, 2 services need another try" })).toBeInTheDocument();
    expect(box()).toBeNull();
    expect(within(d).queryByRole("button", { name: /^Sign out/ })).toBeNull();
    await user.keyboard("{Escape}");
    expect(onClose).not.toHaveBeenCalled();

    release[0](true);
    await within(d).findByRole("button", { name: "Suspending 2 of 2…" });
    release[1](false);
    expect(await within(d).findByRole("heading", { name: "Signed out, 1 service needs another try" })).toBeInTheDocument();
    expect(within(d).getByText("Signed out of every browser and CLI session. 1 of 2 suspended.")).toBeInTheDocument();
    expect(within(d).getByRole("button", { name: "Retry (1)" })).toBeEnabled();
    expect(onClose).not.toHaveBeenCalled();
  });

  it("shows each row's new state as the suspends answer, and keeps its own description", async () => {
    const release: Array<() => void> = [];
    suspendMock.mockImplementation((name: string) => new Promise((resolve) => release.push(() => resolve(si(name, "suspended")))));
    listMock.mockResolvedValue([si("nightly-build", "active", "Builds main"), si("release-bot", "active", "Tags releases")]);
    const { user } = open();
    const d = await dialog();
    await within(d).findByText("nightly-build");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 2" }));
    await within(d).findByRole("button", { name: "Suspending 1 of 2…" });
    release[0]();
    await within(d).findByRole("button", { name: "Suspending 2 of 2…" });
    const first = within(d).getByText("nightly-build").closest("li")!;
    const second = within(d).getByText("release-bot").closest("li")!;
    expect(within(first).getByText("Suspended")).toBeInTheDocument();
    expect(within(first).getByText("Builds main")).toBeInTheDocument();
    expect(within(second).getByText("Active")).toBeInTheDocument();
    release[1]();
  });
});

describe("a batch whose sign-in changes", () => {
  const start = async (user: ReturnType<typeof userEvent.setup>) => {
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 3" }));
  };

  it("sends no further suspend and posts nothing once its sign-in has ended", async () => {
    listMock.mockResolvedValue([si("backup"), si("ci-runner-c"), si("release-bot")]);
    suspendMock.mockImplementation((name: string) => {
      endSignOut();
      return Promise.resolve(si(name, "suspended"));
    });
    const { user, onClose } = open();
    await start(user);
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock.mock.calls.map((c) => c[0])).toEqual(["backup"]);
    expect(toast.success).not.toHaveBeenCalled();
  });

  it.each([
    ["success", false],
    ["partial", true],
  ])("shows no %s result when the account changes during the last item's await", async (_kind, fails) => {
    listMock.mockResolvedValue([si("backup")]);
    getMock.mockResolvedValue(si("backup"));
    suspendMock.mockImplementation((name: string) => {
      endSignOut();
      return fails ? Promise.reject(noWords()) : Promise.resolve(si(name, "suspended"));
    });
    const { user, onClose } = open();
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(toast.success).not.toHaveBeenCalled();
    expect(screen.queryByText(/another try/)).toBeNull();
  });

  it("posts no success toast when another person is signed in during the last item's await", async () => {
    listMock.mockResolvedValue([si("backup")]);
    let release!: () => void;
    suspendMock.mockImplementation((name: string) => new Promise((r) => (release = () => r(si(name, "suspended")))));
    const onClose = vi.fn();
    const user = userEvent.setup();
    const ui = (who: string) => (
      <OperatorProvider operator principal={who}>
        <SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={onClose} onChanged={vi.fn()} />
      </OperatorProvider>
    );
    const { rerender } = render(ui("admin-a"));
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    await waitFor(() => expect(suspendMock).toHaveBeenCalledTimes(1));
    rerender(ui("admin-b"));
    release();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(toast.success).not.toHaveBeenCalled();
  });

  it("sends no further suspend once another person is signed in", async () => {
    listMock.mockResolvedValue([si("backup"), si("ci-runner-c"), si("release-bot")]);
    let release!: () => void;
    suspendMock.mockImplementation((name: string) =>
      name === "backup" ? new Promise((r) => (release = () => r(si(name, "suspended")))) : Promise.resolve(si(name, "suspended")),
    );
    const onClose = vi.fn();
    const user = userEvent.setup();
    const ui = (who: string) => (
      <OperatorProvider operator principal={who}>
        <SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={onClose} onChanged={vi.fn()} />
      </OperatorProvider>
    );
    const { rerender } = render(ui("admin-a"));
    await start(user);
    await waitFor(() => expect(suspendMock).toHaveBeenCalledTimes(1));
    rerender(ui("admin-b"));
    release();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock.mock.calls.map((c) => c[0])).toEqual(["backup"]);
    expect(toast.success).not.toHaveBeenCalled();
  });
});

describe("a Retry after the batch's sign-in changes", () => {
  // One service whose suspend fails, so the result shows with Retry; returns what is needed to change the sign-in first.
  const failedBatch = async () => {
    listMock.mockResolvedValue([si("backup")]);
    getMock.mockResolvedValue(si("backup"));
    suspendMock.mockRejectedValue(noWords());
    const onClose = vi.fn();
    const user = userEvent.setup();
    const ui = (who: string) => (
      <OperatorProvider operator principal={who}>
        <SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={onClose} onChanged={vi.fn()} />
      </OperatorProvider>
    );
    const view = render(ui("admin-a"));
    const d = await dialog();
    await within(d).findByText("backup");
    await user.click(box()!);
    await user.click(within(d).getByRole("button", { name: "Sign out and suspend 1" }));
    const retry = await within(d).findByRole("button", { name: "Retry (1)" });
    expect(suspendMock).toHaveBeenCalledTimes(1);
    suspendMock.mockClear();
    return { user, retry, onClose, ui, view };
  };

  it("re-sends the failed item while the sign-in is the same", async () => {
    const { user, retry, onClose } = await failedBatch();
    suspendMock.mockImplementation((name: string) => Promise.resolve(si(name, "suspended")));
    await user.click(retry);
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock.mock.calls.map((c) => c[0])).toEqual(["backup"]);
  });

  it("sends nothing and closes once the sign-in generation has changed", async () => {
    const { user, retry, onClose } = await failedBatch();
    endSignOut();
    await user.click(retry);
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock).not.toHaveBeenCalled();
  });

  it("sends nothing and closes once another person is signed in", async () => {
    const { user, onClose, ui, view } = await failedBatch();
    view.rerender(ui("admin-b"));
    await user.click(await screen.findByRole("button", { name: "Retry (1)" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock).not.toHaveBeenCalled();
  });
});

describe("signing out your own person", () => {
  it("offers no box, says why, and signs out without suspending", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    const onClose = vi.fn();
    const user = userEvent.setup();
    render(
      <OperatorProvider operator principal="sub-dana">
        <SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={onClose} onChanged={vi.fn()} />
      </OperatorProvider>,
    );
    const d = await dialog();
    await within(d).findByText("nightly-build");
    expect(box()).toBeNull();
    expect(
      within(d).getByText("This is your own account. Signing out ends your sign-in, so these services can't be suspended from here; suspend them first."),
    ).toBeInTheDocument();
    await user.click(within(d).getByRole("button", { name: "Sign out everywhere" }));
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(suspendMock).not.toHaveBeenCalled();
  });

  it("keeps the box for another person", async () => {
    listMock.mockResolvedValue([si("nightly-build")]);
    render(
      <OperatorProvider operator principal="admin@corp.example">
        <SignOutDialog open principal="sub-dana" label="dana@corp.example" onClose={vi.fn()} onChanged={vi.fn()} />
      </OperatorProvider>,
    );
    await within(await dialog()).findByText("nightly-build");
    expect(box()).toBeInTheDocument();
  });
});

describe("the success toast", () => {
  it.each([
    [1, "suspended 1 service identity: svc-0."],
    [3, "suspended 3 service identities: svc-0, svc-1, svc-2."],
    [4, "suspended 4 service identities: svc-0, svc-1, svc-2 and 1 more."],
    [211, "suspended 211 service identities: svc-0, svc-1, svc-2 and 208 more."],
  ])("names at most three of %i and counts the rest", (n, tail) => {
    const names = Array.from({ length: n }, (_, i) => `svc-${i}`);
    expect(P.SIGN_OUT_SUSPENDED_DONE("ops-lead@corp.example", n, names)).toBe(
      `Signed ops-lead@corp.example out of every browser and CLI session and ${tail} Resume one with wardyn service-identity update <name> --resume.`,
    );
  });
});
