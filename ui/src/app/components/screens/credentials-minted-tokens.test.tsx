/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Admin > Credentials, the State column and the revoked-rows toggle on the admin-minted token list
// (#1508, mock M-SVC v2). The rest of the list is covered by credentials.test.tsx.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { AdminMintedToken } from "../../lib/api/credentials";
import { aheadByHours } from "../../lib/test-clock";
import { STATES } from "../wardyn/states";
import { MINTED, DISPOSITION } from "../wardyn/copy/credentials";

const listMintedMock = vi.fn();
vi.mock("../../lib/api/credentials", () => ({
  credentials: {
    listAdminMintedTokens: (...a: unknown[]) => listMintedMock(...a),
    revokeToken: vi.fn(),
  },
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

import { AdminMintedTokens } from "./credentials-minted-tokens";
import { HttpError } from "../../lib/api/core";
import { credentials } from "../../lib/api/credentials";

const token = (id: string, person: string, disposition: AdminMintedToken["disposition"], over: Partial<AdminMintedToken> = {}): AdminMintedToken => ({
  id,
  principal: `${person}-sub`,
  email: `${person}@example.com`,
  name: `job-${person}`,
  minted_by: "ops-admin@example.com",
  created_at: aheadByHours(-24 * 120),
  disposition,
  ...over,
});
const live = [
  token("m1", "alice", "needs_decision"),
  token("m2", "ben", "awaiting_owner"),
  token("m3", "cara", "linked_to_service_identity", { service_identity: "ci-nightly" }),
];
const revoked = [
  token("m4", "dana", "replaced_by_owner", { revoked_at: aheadByHours(-2 * 24) }),
  token("m5", "eli", "moved_to_service_identity", { revoked_at: aheadByHours(-9 * 24), service_identity: "etl-service" }),
  token("m6", "fay", "revoked", { revoked_at: aheadByHours(-30 * 24) }),
];

beforeEach(() => {
  listMintedMock.mockReset().mockImplementation(async (includeRevoked?: boolean) => (includeRevoked ? [...live, ...revoked] : live));
});
afterEach(() => vi.clearAllMocks());

const user = userEvent.setup({ pointerEventsCheck: 0 });
const rowOf = (email: string) => within(screen.getByText(email).closest("tr")!);

// #2893: the section heading is the same eyebrow the Key domains card above it carries (SectionCard), not a one-off semibold h2.
it("heads the section with the shared eyebrow style", async () => {
  render(<AdminMintedTokens />);
  const h = await screen.findByRole("heading", { name: MINTED.TITLE });
  expect(h).toHaveClass("label-eyebrow");
  expect(h).not.toHaveClass("font-semibold");
});

it("a read the server worded shows its sentence, not the default line", async () => {
  listMintedMock.mockRejectedValueOnce(new HttpError(500, "Your sentence from the server.", "load_failed"));
  render(<AdminMintedTokens />);
  expect(await screen.findByText("Your sentence from the server.")).toBeTruthy();
  expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
});

describe("the State column", () => {
  it("says where each live token stands, with what is true now and the identity it was linked to", async () => {
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    expect(screen.getByRole("columnheader", { name: MINTED.COL_STATE })).toBeInTheDocument();
    expect(screen.getByRole("columnheader", { name: "Actions" })).toBeInTheDocument();
    expect(rowOf("alice@example.com").getByText(DISPOSITION.needs_decision.label)).toBeInTheDocument();
    expect(rowOf("alice@example.com").getByText("Still works as the person. Invite them, or move it to a service identity.")).toBeInTheDocument();
    expect(rowOf("ben@example.com").getByText(DISPOSITION.awaiting_owner.label)).toBeInTheDocument();
    expect(rowOf("ben@example.com").getByText("An invitation to replace it is pending.")).toBeInTheDocument();
    const cara = rowOf("cara@example.com");
    expect(cara.getByText(DISPOSITION.linked_to_service_identity.label)).toBeInTheDocument();
    expect(cara.getByText("Still works. Revoke it once the job uses the new token.")).toBeInTheDocument();
    expect(cara.getByText(/Service identity:/)).toHaveTextContent("Service identity: ci-nightly");
    expect(screen.getAllByRole("button", { name: "Revoke" })).toHaveLength(3);
  });

  it("reads an expired, unrevoked token as Expired, not as awaiting a decision, and does not count it as working (FUG-L260)", async () => {
    listMintedMock.mockResolvedValue([...live, token("m7", "gus", "needs_decision", { expires_at: aheadByHours(-48) })]);
    render(<AdminMintedTokens />);
    await screen.findByText("gus@example.com");
    const gus = rowOf("gus@example.com");
    expect(gus.getByText("Expired")).toBeInTheDocument();
    expect(gus.getByText(MINTED.EXPIRED_SUB)).toBeInTheDocument();
    expect(gus.queryByText(DISPOSITION.needs_decision.label)).not.toBeInTheDocument();
    expect(screen.getByText(MINTED.CHIP(3))).toBeInTheDocument();
  });

  it("reads an unrevoked token the server marks as refused for its owner as not working, says so, and does not count it", async () => {
    listMintedMock.mockResolvedValue([
      ...live,
      token("m8", "hal", "needs_decision", { owner_refused: true }),
      token("m9", "ivy", "awaiting_owner", { owner_refused: true }),
    ]);
    render(<AdminMintedTokens />);
    await screen.findByText("hal@example.com");
    const hal = rowOf("hal@example.com");
    expect(hal.getByText(MINTED.OWNER_REFUSED)).toBeInTheDocument();
    expect(hal.getByText(MINTED.OWNER_REFUSED_SUB)).toBeInTheDocument();
    expect(hal.queryByText(DISPOSITION.needs_decision.label)).not.toBeInTheDocument();
    const ivy = rowOf("ivy@example.com");
    expect(ivy.getByText(MINTED.OWNER_REFUSED)).toBeInTheDocument();
    expect(ivy.getByText(MINTED.OWNER_REFUSED_SUB)).toBeInTheDocument();
    expect(ivy.queryByText(DISPOSITION.awaiting_owner.label)).not.toBeInTheDocument();
    // both keep their Revoke
    expect(hal.getByRole("button", { name: "Revoke" })).toBeInTheDocument();
    expect(ivy.getByRole("button", { name: "Revoke" })).toBeInTheDocument();
    expect(screen.getByText(MINTED.CHIP(3))).toBeInTheDocument();
    expect(screen.getByText(MINTED.COUNT(3))).toBeInTheDocument();
  });

  it("counts only the tokens that still work, and points to the CLI for what the console does not do", async () => {
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    expect(screen.getByText(MINTED.CHIP(3))).toBeInTheDocument();
    expect(screen.getByText(MINTED.COUNT(3))).toBeInTheDocument();
    expect(screen.getByText(/The console does neither\./)).toHaveTextContent(
      "Invite the owner with wardyn person invite, or move the token with wardyn token move. The console does neither.",
    );
  });

  it("hides revoked tokens until asked, then asks the server for them and says how many came with", async () => {
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    expect(screen.queryByText("dana@example.com")).not.toBeInTheDocument();
    expect(listMintedMock).toHaveBeenLastCalledWith(false);
    await user.click(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED }));
    expect(await screen.findByText("dana@example.com")).toBeInTheDocument();
    expect(listMintedMock).toHaveBeenLastCalledWith(true);
    expect(screen.getByRole("status")).toHaveTextContent("Showing 3 revoked or expired tokens as well.");
    expect(rowOf("dana@example.com").getByText(DISPOSITION.replaced_by_owner.label)).toBeInTheDocument();
    expect(rowOf("dana@example.com").getByText("Revoked 2 days ago, when they claimed their own.")).toBeInTheDocument();
    expect(rowOf("eli@example.com").getByText(DISPOSITION.moved_to_service_identity.label)).toBeInTheDocument();
    expect(rowOf("eli@example.com").getByText("Revoked 9 days ago, after the move.")).toBeInTheDocument();
    expect(rowOf("eli@example.com").getByText(/Service identity:/)).toHaveTextContent("Service identity: etl-service");
    expect(rowOf("fay@example.com").getByText("Revoked 30 days ago, with no replacement.")).toBeInTheDocument();
    // a revoked row has nothing to revoke, and the "still work" count stays the live ones
    expect(screen.getAllByRole("button", { name: "Revoke" })).toHaveLength(3);
    expect(screen.getByText(MINTED.CHIP(3))).toBeInTheDocument();
    // and the toggle keeps its place
    expect(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED })).toBeChecked();
    await user.click(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED }));
    await waitFor(() => expect(screen.queryByText("dana@example.com")).not.toBeInTheDocument());
  });

  it("a slow earlier read never overwrites the toggle's current choice (FUG-L356)", async () => {
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    const toggle = () => screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED });
    await user.click(toggle()); // on: answers at once
    expect(await screen.findByText("dana@example.com")).toBeInTheDocument();
    let release: (rows: AdminMintedToken[]) => void = () => {};
    listMintedMock.mockImplementationOnce(() => new Promise<AdminMintedToken[]>((r) => { release = r; }));
    await user.click(toggle()); // off: the slow read
    await user.click(toggle()); // on again: answers at once
    await waitFor(() => expect(listMintedMock).toHaveBeenLastCalledWith(true));
    expect(await screen.findByText("dana@example.com")).toBeInTheDocument();
    release(live); // the old read ends last, with no revoked rows
    await new Promise((r) => setTimeout(r, 20));
    expect(screen.getByText("dana@example.com")).toBeInTheDocument();
    expect(toggle()).toBeChecked();
  });

  it("with only revoked tokens, says none work and keeps the toggle", async () => {
    listMintedMock.mockImplementation(async (includeRevoked?: boolean) => (includeRevoked ? revoked : []));
    render(<AdminMintedTokens />);
    expect(await screen.findByText(MINTED.EMPTY)).toBeInTheDocument();
    await user.click(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED }));
    expect(await screen.findByText(MINTED.NONE_LIVE)).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Showing 3 revoked or expired tokens as well.");
    expect(screen.queryByText(MINTED.CHIP(0))).not.toBeInTheDocument();
  });

  it("counts expired tokens the toggle brings, with no revoked ones", async () => {
    const expired = [
      token("x1", "hal", "needs_decision", { expires_at: aheadByHours(-48) }),
      token("x2", "ivy", "needs_decision", { expires_at: aheadByHours(-2) }),
    ];
    listMintedMock.mockImplementation(async (includeRevoked?: boolean) => (includeRevoked ? [...live, ...expired] : live));
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    await user.click(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED }));
    expect(await screen.findByText("hal@example.com")).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("Showing 2 revoked or expired tokens as well.");
    expect(screen.getByText(MINTED.CHIP(3))).toBeInTheDocument();
  });

  it("shows a state this console does not know as written, in a neutral chip, and a row with none shows nothing", async () => {
    listMintedMock.mockResolvedValue([
      token("x1", "gus", "parked" as AdminMintedToken["disposition"]),
      token("x2", "hal", undefined),
    ]);
    render(<AdminMintedTokens />);
    await screen.findByText("gus@example.com");
    expect(rowOf("gus@example.com").getByText("parked")).toBeInTheDocument();
    expect(rowOf("hal@example.com").queryByText(/Needs|Waiting|Linked|Revoked|Moved|Replaced/)).not.toBeInTheDocument();
  });

  it("an empty list keeps the toggle beside the empty line", async () => {
    listMintedMock.mockResolvedValue([]);
    render(<AdminMintedTokens />);
    expect(await screen.findByText(MINTED.EMPTY)).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: MINTED.INCLUDE_REVOKED })).toBeInTheDocument();
  });
});

// A failed revoke used to close its dialog and drop the token it was for, leaving only a toast.
describe("a failed revoke", () => {
  it("stays in the dialog with the server's sentence, and Revoke token tries the same token again", async () => {
    vi.mocked(credentials.revokeToken)
      .mockRejectedValueOnce(new HttpError(503, "The token store did not answer.", "unavailable"))
      .mockResolvedValueOnce(undefined as never);
    render(<AdminMintedTokens />);
    await screen.findByText("alice@example.com");
    await user.click(rowOf("alice@example.com").getByRole("button", { name: MINTED.REVOKE }));
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: MINTED.REVOKE_CONFIRM }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("The token store did not answer.");
    expect(dialog).toHaveAccessibleName(MINTED.REVOKE_TITLE("job-alice", "alice@example.com"));

    await user.click(within(dialog).getByRole("button", { name: MINTED.REVOKE_CONFIRM }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(vi.mocked(credentials.revokeToken).mock.calls).toEqual([["m1"], ["m1"]]);
  });
});
