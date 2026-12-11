/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// 0.8.6 ppl-p2: the admin People page (mock M12). The strings are written out, not read from the copy
// module, so a drift in people.ts fails this suite.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import type { PersonSummary } from "../../../lib/types";

const listMock = vi.fn();
const createMock = vi.fn();
const tokensMock = vi.fn();
const signOutMock = vi.fn();
const removeKeysMock = vi.fn();
const eraseMock = vi.fn();
const getAccessMock = vi.fn();
const getMock = vi.fn();
vi.mock("../../../lib/api/people", () => ({
  people: {
    list: (...a: unknown[]) => listMock(...a),
    get: (...a: unknown[]) => getMock(...a),
    create: (...a: unknown[]) => createMock(...a),
    tokens: (...a: unknown[]) => tokensMock(...a),
    signOutEverywhere: (...a: unknown[]) => signOutMock(...a),
    removeSSHKeys: (...a: unknown[]) => removeKeysMock(...a),
  },
}));
// The sign-out confirm reads the service identities the person sponsors; these tests sponsor none.
vi.mock("../../../lib/api/service-identities", () => ({
  serviceIdentities: { listSponsoredBy: () => Promise.resolve([]) },
}));
vi.mock("../../../lib/api/credentials", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../../../lib/api/credentials")>()),
  credentials: { erase: (...a: unknown[]) => eraseMock(...a) },
}));
vi.mock("../../../lib/api/access", () => ({
  access: { getAccess: (...a: unknown[]) => getAccessMock(...a) },
  AccessCollisionError: class extends Error {},
  AccessPostureFlipRequiredError: class extends Error {},
}));
vi.mock("../../../lib/api/scim", () => ({
  scim: { getStatus: () => Promise.resolve({ configured: false, last_token_slot: "", purge_after_seconds: 0, keep_workspaces: false, deactivated: [], pending: [], drives: [] }) },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(() => "toast-ok"), error: vi.fn(() => "toast-err"), dismiss: vi.fn() } }));

import { toast } from "sonner";
import { clearAccountToasts } from "../../../lib/account-toasts";
import { HttpError } from "../../../lib/api/core";
import { OperatorProvider } from "../../wardyn/operator-context";
import { PeopleScreen } from "./people-screen";
import { PEOPLE_PAGE as P } from "../../wardyn/copy/people";
import { setField } from "../../../../test/set-field";
import { STATES } from "../../wardyn/states";

const ago = (ms: number) => new Date(Date.now() - ms).toISOString();
const HOUR = 3_600_000;
const DAY = 24 * HOUR;

function person(over: Partial<PersonSummary> = {}): PersonSummary {
  return {
    principal: "sub-ana",
    email: "ana@example.com",
    issuer_kind: "oidc",
    pre_created: false,
    last_signed_in_at: ago(2 * HOUR),
    role: "user",
    active_sessions: 1,
    api_tokens: 2,
    ssh_keys: 1,
    credentials: 0,
    active_runs: 0,
    ...over,
  };
}

const ROWS = [
  person(),
  person({ principal: "sub-new", email: "new@example.com", last_signed_in_at: undefined, pre_created: true, active_sessions: 0, api_tokens: 0, ssh_keys: 0 }),
  person({ principal: "sub-left", email: "left@example.com", last_signed_in_at: ago(12 * DAY), deactivated_at: ago(DAY), active_sessions: 0, api_tokens: 0, ssh_keys: 0, credentials: 3 }),
];

function renderScreen(opts: { operator?: boolean } = {}) {
  const { operator = true } = opts;
  return render(
    <MemoryRouter>
      <OperatorProvider operator={operator} securityOperator operatorResolved principal="admin@corp.example">
        <PeopleScreen />
      </OperatorProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  for (const m of [listMock, createMock, tokensMock, signOutMock, removeKeysMock, eraseMock, getAccessMock, getMock]) m.mockReset();
  listMock.mockResolvedValue({ people: ROWS });
  getMock.mockImplementation((principal: string) => Promise.resolve(ROWS.find((r) => r.principal === principal)));
  tokensMock.mockResolvedValue([{ id: "t1", name: "ci-bot", created_at: ago(DAY) }]);
  signOutMock.mockResolvedValue(undefined);
  removeKeysMock.mockResolvedValue(1);
  eraseMock.mockResolvedValue({ count: 3 });
  getAccessMock.mockRejectedValue(new HttpError(503, "sso off"));
});

describe("the people table", () => {
  it("a read the server worded shows its sentence, not the default line", async () => {
    listMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
    renderScreen();
    expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("shows the heading, lead and each person's state and holdings", async () => {
    renderScreen();
    expect(await screen.findByRole("heading", { name: "People", level: 1 })).toBeInTheDocument();
    expect(screen.getByText("Everyone who can reach this deployment, and what each person holds.")).toBeInTheDocument();
    const ana = (await screen.findByText("ana@example.com")).closest("tr")!;
    expect(within(ana).getByText("User")).toBeInTheDocument();
    expect(within(ana).getByText("Active")).toBeInTheDocument();
    expect(within(ana).getByText("1 session · 2 tokens · 1 SSH key")).toBeInTheDocument();
    const fresh = screen.getByText("new@example.com").closest("tr")!;
    expect(within(fresh).getByText(P.STATE_NEVER)).toBeInTheDocument();
    expect(within(fresh).getAllByText("—")).toHaveLength(4);
    const left = screen.getByText("left@example.com").closest("tr")!;
    expect(within(left).getByText("Deactivated")).toBeInTheDocument();
    expect(within(left).getByText("3 credentials")).toBeInTheDocument();
  });

  it("bounds a long identity with a tooltip and lets the Holds sentence wrap, so the table stays in its column", async () => {
    const long = "firstname.lastname.contractor@subsidiary.contoso.com";
    listMock.mockResolvedValue({ people: [person({ principal: "sub-long", email: long })] });
    renderScreen();
    const button = await screen.findByRole("button", { name: long });
    expect(button).toHaveAttribute("title", long);
    expect(button.className).toContain("truncate");
    const holds = within(button.closest("tr")!).getByText(/session|token|key|credential/);
    expect(holds.closest("td")!.className).toContain("whitespace-normal");
  });

  it("labels a role the server could not derive from truncated groups as Unknown", async () => {
    listMock.mockResolvedValue({ people: [person({ role: "unknown" })] });
    renderScreen();
    const ana = (await screen.findByText("ana@example.com")).closest("tr")!;
    expect(within(ana).getByText("Unknown")).toBeInTheDocument();
  });

  it("mounts the SCIM card under the table", async () => {
    renderScreen({ operator: false });
    expect(await screen.findByRole("button", { name: /^SCIM provisioning/ })).toBeInTheDocument();
  });

  it("says what is empty and where people come from", async () => {
    listMock.mockResolvedValue({ people: [] });
    renderScreen();
    expect(await screen.findByText("Nobody has signed in yet. People appear here after their first sign-in, or when you add them.")).toBeInTheDocument();
    // #3059: the screen's two empty states (the list and the role mappings) are the compact in-card look, never two stacked heroes.
    expect(document.querySelectorAll('[data-size="page"]')).toHaveLength(0);
    expect(document.querySelectorAll('[data-size="compact"]')).toHaveLength(2);
  });

  // #2902: the title never repeats the PEOPLE section label, and a filter that
  // matches nothing says so instead of showing a bare icon and "People".
  it("names the empty state, and says nothing matched when a filter returns no one", async () => {
    const user = userEvent.setup();
    listMock.mockResolvedValue({ people: [] });
    renderScreen();
    expect(await screen.findByText("No people yet")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Deactivated" }));
    expect(await screen.findByText("No one matches")).toBeInTheDocument();
    expect(screen.getByText("Nothing matches this search or filter.")).toBeInTheDocument();
  });

  // #3062: a list filter is the shared Segmented (pressed buttons in one group), not tabs.
  it("the state filter is a Segmented in its labelled group: All is pressed, Deactivated takes over", async () => {
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    const group = screen.getByRole("group", { name: "State" });
    expect(screen.queryByRole("tablist")).toBeNull();
    expect(within(group).getByRole("button", { name: "All" })).toHaveAttribute("aria-pressed", "true");
    await user.click(within(group).getByRole("button", { name: "Deactivated" }));
    expect(within(group).getByRole("button", { name: "Deactivated" })).toHaveAttribute("aria-pressed", "true");
    expect(within(group).getByRole("button", { name: "All" })).toHaveAttribute("aria-pressed", "false");
  });

  it("searches (debounced) and filters by state through the server", async () => {
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    setField(screen.getByRole("textbox", { name: "Search people" }), "ana");
    await waitFor(() => expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "ana" })));
    await user.click(screen.getByRole("button", { name: "Deactivated" }));
    await waitFor(() => expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "ana", state: "deactivated" })));
  });

  it("keeps the same rows mounted while a re-read is in flight, so the opener a drawer returns focus to survives", async () => {
    const user = userEvent.setup();
    listMock.mockResolvedValueOnce({ people: ROWS, next_cursor: "c1" });
    renderScreen({ operator: false });
    const opener = await screen.findByRole("button", { name: "ana@example.com" });
    let answer!: (page: { people: PersonSummary[] }) => void;
    listMock.mockReturnValueOnce(new Promise((done) => { answer = done; }));
    await user.click(opener);
    const drawer = await screen.findByRole("dialog");
    await user.click(within(drawer).getByRole("button", { name: "Remove all" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Remove all" }));
    await waitFor(() => expect(listMock).toHaveBeenCalledTimes(2));
    expect(opener.isConnected).toBe(true);
    // The old cursor went with the re-read: Load more would otherwise supersede it and append to the stale page.
    expect(screen.queryByRole("button", { name: "Load more", hidden: true })).toBeNull();
    // The open drawer hides the table from the accessibility tree; the row is still the one that opened it.
    expect(screen.getByRole("button", { name: "ana@example.com", hidden: true })).toBe(opener);
    answer({ people: [ROWS[0]] });
    await waitFor(() => expect(screen.queryByText("new@example.com")).not.toBeInTheDocument());
    expect(screen.getByRole("button", { name: "ana@example.com", hidden: true })).toBe(opener);
  });

  it("pages: Load more appends the next page by cursor", async () => {
    listMock.mockResolvedValueOnce({ people: [ROWS[0]], next_cursor: "c1" }).mockResolvedValueOnce({ people: [ROWS[1]] });
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByText("new@example.com")).toBeInTheDocument();
    expect(screen.getByText("ana@example.com")).toBeInTheDocument();
    expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ cursor: "c1" }));
  });

  it("a failed Load more keeps the pages already read and retries from the same cursor", async () => {
    listMock
      .mockResolvedValueOnce({ people: [ROWS[0]], next_cursor: "c1" })
      .mockRejectedValueOnce(new Error("HTTP 500"))
      .mockResolvedValueOnce({ people: [ROWS[1]] });
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByText(P.MORE_FAILED)).toBeInTheDocument();
    expect(screen.getByText("ana@example.com")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: P.MORE_RETRY }));
    expect(await screen.findByText("new@example.com")).toBeInTheDocument();
    expect(screen.getByText("ana@example.com")).toBeInTheDocument();
    expect(screen.queryByText(P.MORE_FAILED)).not.toBeInTheDocument();
    expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ cursor: "c1" }));
  });

  it("disables Load more while the next page is on its way", async () => {
    let finish: (v: unknown) => void = () => {};
    listMock.mockResolvedValueOnce({ people: [ROWS[0]], next_cursor: "c1" }).mockReturnValueOnce(new Promise((r) => (finish = r)));
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(await screen.findByRole("button", { name: P.LOADING_MORE })).toBeDisabled();
    finish({ people: [ROWS[1]] });
    expect(await screen.findByText("new@example.com")).toBeInTheDocument();
  });

  it("a state filter drops the old rows and cursor, and offers no Load more until its own first page lands", async () => {
    let answer: ((page: { people: PersonSummary[]; next_cursor?: string }) => void) | undefined;
    listMock
      .mockResolvedValueOnce({ people: [ROWS[0], ROWS[1]], next_cursor: "c1" })
      .mockReturnValueOnce(new Promise((done) => (answer = done)));
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    expect(screen.getByRole("button", { name: "Load more" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Deactivated" }));
    await waitFor(() => expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ state: "deactivated", cursor: undefined })));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(screen.queryByText("ana@example.com")).toBeNull();
    await act(async () => answer?.({ people: [ROWS[2]], next_cursor: "d1" }));
    expect(screen.getByText("left@example.com")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Load more" }));
    expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ state: "deactivated", cursor: "d1" }));
  });

  it("a new search drops the old rows and cursor, and offers no Load more until its own first page lands", async () => {
    let answer: ((page: { people: PersonSummary[] }) => void) | undefined;
    listMock.mockResolvedValueOnce({ people: [ROWS[0], ROWS[1]], next_cursor: "c1" }).mockReturnValueOnce(new Promise((done) => (answer = done)));
    renderScreen();
    await screen.findByRole("button", { name: "Load more" });
    setField(screen.getByRole("textbox", { name: "Search people" }), "ana");
    await waitFor(() => expect(listMock).toHaveBeenLastCalledWith(expect.objectContaining({ q: "ana", cursor: undefined })));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(screen.queryByText("new@example.com")).toBeNull();
    await act(async () => answer?.({ people: [ROWS[0]] }));
    expect(screen.getByText("ana@example.com")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });
});

describe("who can sign in", () => {
  it("the super admin gets the access panel, fetched once", async () => {
    renderScreen();
    expect(await screen.findByRole("heading", { name: P.ACCESS_TITLE })).toBeInTheDocument();
    await waitFor(() => expect(getAccessMock).toHaveBeenCalledTimes(1));
  });

  it("a security admin sees the super-admin-only line and never calls GET /access", async () => {
    renderScreen({ operator: false });
    expect(await screen.findByText("Only people with the Admin role can see and change who can sign in.")).toBeInTheDocument();
    await screen.findByText("ana@example.com");
    expect(getAccessMock).not.toHaveBeenCalled();
  });
});

describe("the person drawer", () => {
  async function openAna() {
    const user = userEvent.setup();
    renderScreen({ operator: false });
    await user.click(await screen.findByRole("button", { name: "ana@example.com" }));
    return { user, drawer: await screen.findByRole("dialog") };
  }

  it("shows the sections with their counts, the token list and the runs link", async () => {
    const { drawer } = await openAna();
    expect(within(drawer).getByText("ana@example.com · User")).toBeInTheDocument();
    expect(within(drawer).getByText("1 active")).toBeInTheDocument();
    expect(within(drawer).getByText("API tokens")).toBeInTheDocument();
    expect(await within(drawer).findByText("ci-bot")).toBeInTheDocument();
    // #1477 refuses every admin-for-other mint, so the drawer offers none.
    expect(within(drawer).queryByRole("button", { name: /mint/i })).toBeNull();
    expect(within(drawer).getByText("0 running")).toBeInTheDocument();
    const runsLink = within(drawer).getByRole("link", { name: new RegExp(P.RUNS_LINK) });
    expect(runsLink).toHaveAttribute("href", "/admin/runs?q=sub-ana");
    expect(runsLink).toHaveAttribute("title", P.RUNS_LINK_HINT);
    expect(within(drawer).getByText(P.RUNS_LINK_HINT)).toBeInTheDocument();
    expect(within(drawer).getByRole("button", { name: "Erase" })).toBeDisabled();
  });

  it.each([
    ["Sign out everywhere", "Sign ana@example.com out of every browser and CLI session? Their personal API tokens and SSH keys keep working; revoke those from Tokens or Remove all. They can sign in again unless their access is removed.", () => signOutMock],
    ["Remove all", "Remove every SSH key ana@example.com has added? Their open SSH sessions end.", () => removeKeysMock],
  ])("%s asks first, naming the person, and only then acts", async (button, sentence, mock) => {
    const { user, drawer } = await openAna();
    await user.click(within(drawer).getByRole("button", { name: button }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByText(sentence)).toBeInTheDocument();
    expect(mock()).not.toHaveBeenCalled();
    await user.click(within(confirm).getByRole("button", { name: button }));
    await waitFor(() => expect(mock()).toHaveBeenCalledWith("sub-ana"));
  });

  it.each([
    ["idp|123", "wardyn person invite -- 'idp|123'"],
    ["a$b", "wardyn person invite -- 'a$b'"],
    ["o'neil", "wardyn person invite -- 'o'\\''neil'"],
    ["-x", "wardyn person invite -- '-x'"],
  ])("the invite command keeps the subject %s one shell word", (subject, command) => {
    expect(P.INVITE_CMD(subject)).toBe(command);
  });

  it("the sign-out copy names browser and CLI sessions and does not say CLI tokens keep working", () => {
    expect(P.SIGN_OUT_CONFIRM("ana")).toMatch(/^Sign ana out of every browser and CLI session\? Their personal API tokens and SSH keys keep working;/);
    expect(P.SIGN_OUT_CONFIRM("ana")).not.toContain("CLI's");
    expect(P.SIGN_OUT_DONE("ana")).toBe("Signed ana out of every browser and CLI session.");
  });

  it.each([
    ["Sign out everywhere", "Sign out everywhere?", "Signed ana@example.com out of every browser and CLI session."],
    ["Remove all", "Remove all SSH keys?", "Removed 1 SSH key for ana@example.com."],
  ])("%s confirm is titled for its object and its toast says what happened", async (button, title, toastText) => {
    const { user, drawer } = await openAna();
    await user.click(within(drawer).getByRole("button", { name: button }));
    const confirm = await screen.findByRole("alertdialog");
    expect(within(confirm).getByRole("heading", { name: title })).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: button }));
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith(toastText));
  });

  it("tells the admin how to let the person create a token", async () => {
    const { drawer } = await openAna();
    expect(within(drawer).getByText("wardyn person invite -- 'sub-ana'")).toBeInTheDocument();
  });

  // The count beside the list is the server's active count (unrevoked, unexpired), so the list is too.
  it("lists only active tokens: revoked and expired ones are left out, null and future expiry stay", async () => {
    tokensMock.mockResolvedValue([
      { id: "a", name: "no-expiry", created_at: ago(DAY) },
      { id: "b", name: "future-expiry", created_at: ago(DAY), expires_at: new Date(Date.now() + DAY).toISOString() },
      { id: "c", name: "already-expired", created_at: ago(DAY), expires_at: ago(HOUR) },
      { id: "d", name: "already-revoked", created_at: ago(DAY), revoked_at: ago(HOUR) },
    ]);
    const { drawer } = await openAna();
    await within(drawer).findByText("no-expiry");
    expect(within(drawer).getByText("future-expiry")).toBeInTheDocument();
    expect(within(drawer).queryByText("already-expired")).toBeNull();
    expect(within(drawer).queryByText("already-revoked")).toBeNull();
  });

  // #1815: the token read used to swallow its rejection, so the section showed the count with no
  // names under it — indistinguishable from a person who holds none, with no way back.
  it.each([
    ["a timeout", new HttpError(0, "Could not reach the control plane."), "Wardyn isn't answering. Try again."],
    ["a 403 with no sentence", Object.assign(new HttpError(403, "Forbidden"), { said: "" }), "Wardyn couldn't load this person's tokens."],
  ])("a token read that fails with %s says so", async (_name, error, text) => {
    tokensMock.mockRejectedValueOnce(error);
    const { drawer } = await openAna();
    expect(await within(drawer).findByText(text)).toBeInTheDocument();
  });

  it("says the token read failed instead of showing an empty list, and Retry refetches", async () => {
    tokensMock.mockRejectedValueOnce(Object.assign(new HttpError(503, "Service Unavailable"), { said: "" }));
    const { user, drawer } = await openAna();
    expect(await within(drawer).findByRole("button", { name: /retry/i })).toBeInTheDocument();
    expect(within(drawer).getByText("Wardyn couldn't load this person's tokens. Try again.")).toBeInTheDocument();
    expect(within(drawer).queryByText("ci-bot")).toBeNull();
    await user.click(within(drawer).getByRole("button", { name: /retry/i }));
    expect(await within(drawer).findByText("ci-bot")).toBeInTheDocument();
    expect(within(drawer).queryByRole("button", { name: /retry/i })).toBeNull();
    await waitFor(() => expect(tokensMock).toHaveBeenCalledTimes(2));
  });

  // The drawer's counts and its disabled buttons come from the person it was handed, so a completed
  // action must hand it the person as the server now has them, on the first page or after Load more.
  it.each([false, true])("refreshes the selected person's key count after Remove all (opened after Load more=%s)", async (secondPage) => {
    let removed = false;
    const target = person({ principal: "z-person", email: "target@example.com", ssh_keys: 1 });
    const first = Array.from({ length: 50 }, (_, n) => person({ principal: `a-${String(n).padStart(2, "0")}`, email: `person-${n}@example.com` }));
    listMock.mockImplementation((opts: { cursor?: string }) =>
      Promise.resolve(!secondPage || opts.cursor ? { people: [{ ...target, ssh_keys: removed ? 0 : 1 }] } : { people: first, next_cursor: "page-two" }),
    );
    getMock.mockImplementation(() => Promise.resolve({ ...target, ssh_keys: removed ? 0 : 1 }));
    removeKeysMock.mockImplementation(async () => {
      removed = true;
      return 1;
    });
    const user = userEvent.setup();
    renderScreen({ operator: false });
    if (secondPage) await user.click(await screen.findByRole("button", { name: "Load more" }));
    await user.click(await screen.findByRole("button", { name: "target@example.com" }));
    const drawer = await screen.findByRole("dialog");
    await user.click(within(drawer).getByRole("button", { name: "Remove all" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Remove all" }));
    await waitFor(() => expect(removeKeysMock).toHaveBeenCalledWith("z-person"));
    await waitFor(() => expect(within(drawer).getByRole("button", { name: "Remove all" })).toBeDisabled());
  });

  it("Cancel on the confirm acts on nothing", async () => {
    const { user, drawer } = await openAna();
    await user.click(within(drawer).getByRole("button", { name: "Remove all" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    expect(removeKeysMock).not.toHaveBeenCalled();
  });

  it("Erase opens the one erase dialog with the person fixed and Credentials only, and erases after the typed name", async () => {
    eraseMock.mockResolvedValue({ count: 2 });
    const user = userEvent.setup();
    renderScreen({ operator: false });
    await user.click(await screen.findByRole("button", { name: "left@example.com" }));
    const drawer = await screen.findByRole("dialog");
    await user.click(within(drawer).getByRole("button", { name: "Erase" }));
    const dialog = await screen.findByRole("dialog", { name: "Erase someone's data" });
    expect(within(dialog).getByText("Erase every credential left@example.com has stored? This can't be undone.")).toBeInTheDocument();
    expect(within(dialog).getByRole("checkbox", { name: /^Credentials/ })).toBeChecked();
    const erase = within(dialog).getByRole("button", { name: "Erase data" });
    expect(erase).toBeDisabled();
    setField(within(dialog).getByLabelText("Type left@example.com to confirm"), "left@example.com");
    await user.click(erase);
    await waitFor(() => expect(eraseMock).toHaveBeenCalledWith("sub-left"));
    expect(await within(dialog).findByText("Erased 2 credentials for left@example.com.")).toBeInTheDocument();
  });
});

describe("Add a person", () => {
  it("creates the person and re-reads the list", async () => {
    createMock.mockResolvedValue(true);
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Add a person" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Add someone before their first sign-in, so you can give them a user type or key domain ahead of time. They create their own API tokens after they sign in.")).toBeInTheDocument();
    // #2904: the required field says so and says what a subject is; the other says it is optional.
    expect(within(dialog).getByLabelText("Sign-in subject")).toBeRequired();
    expect(within(dialog).getByText("The subject (sub) your identity provider sends for this person, exactly as it sends it.")).toBeInTheDocument();
    expect(within(dialog).getByText("*")).toBeInTheDocument();
    setField(within(dialog).getByLabelText("Sign-in subject"), "sub-zed");
    setField(within(dialog).getByLabelText("Email (optional)"), "zed@example.com");
    const before = listMock.mock.calls.length;
    await user.click(within(dialog).getByRole("button", { name: "Add a person" }));
    await waitFor(() => expect(createMock).toHaveBeenCalledWith("sub-zed", "zed@example.com"));
    await waitFor(() => expect(listMock.mock.calls.length).toBeGreaterThan(before));
    expect(toast.success).toHaveBeenCalledWith("Added zed@example.com.");
  });

  it("shows the server's refusal in the dialog", async () => {
    createMock.mockRejectedValue(new HttpError(409, "email: another subject is already known by this email"));
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Add a person" }));
    const dialog = await screen.findByRole("dialog");
    setField(within(dialog).getByLabelText("Sign-in subject"), "sub-zed");
    await user.click(within(dialog).getByRole("button", { name: "Add a person" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(/already known by this email/);
  });
});

// A notification that names a person belongs to the sign-in that posted it (lib/account-toasts.ts). These pin that
// both People call sites post through that helper, not through sonner directly: a direct call would still show a
// toast here, so the only difference a test can see is what sign-out does to it.
describe("notifications that name a person belong to the sign-in that posted them", () => {
  beforeEach(() => {
    for (const m of [toast.success, toast.error, toast.dismiss]) vi.mocked(m).mockClear();
  });
  async function openAna() {
    const user = userEvent.setup();
    renderScreen({ operator: false });
    await user.click(await screen.findByRole("button", { name: "ana@example.com" }));
    return { user, drawer: await screen.findByRole("dialog") };
  }
  async function confirmSignOut() {
    const { user, drawer } = await openAna();
    await user.click(within(drawer).getByRole("button", { name: "Sign out everywhere" }));
    await user.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Sign out everywhere" }));
  }

  it("the drawer's toast is dismissed when the sign-in ends", async () => {
    await confirmSignOut();
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    clearAccountToasts();
    expect(toast.dismiss).toHaveBeenCalledWith("toast-ok");
  });

  it("a drawer action that finishes after sign-out posts nothing", async () => {
    let finish: () => void = () => {};
    signOutMock.mockReturnValue(new Promise<void>((resolve) => (finish = resolve)));
    await confirmSignOut();
    await waitFor(() => expect(signOutMock).toHaveBeenCalled());
    clearAccountToasts();
    finish();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(toast.success).not.toHaveBeenCalled();
    expect(toast.error).not.toHaveBeenCalled();
  });

  it("an add that finishes after sign-out posts nothing", async () => {
    let finish: (created: boolean) => void = () => {};
    createMock.mockReturnValue(new Promise<boolean>((resolve) => (finish = resolve)));
    const user = userEvent.setup();
    renderScreen();
    await screen.findByText("ana@example.com");
    await user.click(screen.getByRole("button", { name: "Add a person" }));
    const dialog = await screen.findByRole("dialog");
    setField(within(dialog).getByLabelText("Sign-in subject"), "sub-zed");
    setField(within(dialog).getByLabelText("Email (optional)"), "zed@example.com");
    await user.click(within(dialog).getByRole("button", { name: "Add a person" }));
    await waitFor(() => expect(createMock).toHaveBeenCalled());
    clearAccountToasts();
    const before = listMock.mock.calls.length;
    finish(true);
    await waitFor(() => expect(listMock.mock.calls.length).toBeGreaterThan(before));
    expect(toast.success).not.toHaveBeenCalled();
  });
});
