/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../test/set-field";

vi.mock("../../../lib/api/model-provider-signin", () => ({
  modelProviderSignIn: { pollSignIn: vi.fn(), chooseSignIn: vi.fn() },
}));

import { HttpError } from "../../../lib/api/core";
import { modelProviderSignIn, type AwsServerSignIn } from "../../../lib/api/model-provider-signin";
import { AwsSignInServer, AwsSignInStartRefused } from "./aws-signin-server";
import { AWS_SIGNIN } from "./login-pane-copy";

const poll = vi.mocked(modelProviderSignIn.pollSignIn);
const choose = vi.mocked(modelProviderSignIn.chooseSignIn);

const WAITING: AwsServerSignIn = {
  flow: "server",
  signInId: "si-1",
  state: "waiting",
  verificationUrl: "https://d-9067a1b2c3.awsapps.com/start/#/device?user_code=WDJB-MJHT",
  userCode: "WDJB-MJHT",
  expiresAt: new Date(Date.now() + 600_000).toISOString(),
  intervalSeconds: 5,
  accounts: [],
  reason: "",
};
const reply = (over: Partial<AwsServerSignIn>): AwsServerSignIn => ({ ...WAITING, ...over });

function setup(over: { onDone?: () => void; onCancel?: () => void; onRetry?: () => void } = {}) {
  const props = { onDone: vi.fn(), onCancel: vi.fn(), onRetry: vi.fn(), ...over };
  render(<AwsSignInServer modelProvider="acme-bedrock" start={WAITING} {...props} />);
  return props;
}

/** Let the one read the timers just fired settle. */
const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  poll.mockReset();
  choose.mockReset();
});
afterEach(() => vi.useRealTimers());

describe("AwsSignInServer waiting (state 1)", () => {
  it("shows the link and code from the answer, with no terminal", () => {
    setup();
    expect(screen.getByTestId("aws-signin-code")).toHaveTextContent("WDJB-MJHT");
    expect(screen.getByTestId("aws-signin-link")).toHaveTextContent(WAITING.verificationUrl);
    expect(screen.getByRole("button", { name: new RegExp(AWS_SIGNIN.OPEN) })).toBeVisible();
    expect(screen.getByRole("button", { name: AWS_SIGNIN.COPY_LINK })).toBeVisible();
    expect(screen.getByRole("button", { name: AWS_SIGNIN.COPY_CODE })).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.CHECK_NOTE)).toBeVisible();
    expect(screen.queryByTestId("fake-terminal")).toBeNull();
  });

  it("asks no sooner than interval_seconds, and follows the interval the server grows", async () => {
    poll.mockResolvedValueOnce(reply({ intervalSeconds: 10 })).mockResolvedValue(reply({ intervalSeconds: 10 }));
    setup();
    await advance(4_900);
    expect(poll).not.toHaveBeenCalled();
    await advance(200);
    expect(poll).toHaveBeenCalledTimes(1);
    expect(poll).toHaveBeenCalledWith("acme-bedrock", "si-1");
    await advance(9_000);
    expect(poll).toHaveBeenCalledTimes(1);
    await advance(1_100);
    expect(poll).toHaveBeenCalledTimes(2);
  });

  it("Cancel hands back to the door", async () => {
    poll.mockResolvedValue(reply({}));
    const { onCancel } = setup();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: AWS_SIGNIN.CANCEL }));
    expect(onCancel).toHaveBeenCalledTimes(1);
  });

  it("keeps the sign-in when AWS cannot be reached: shows 4d, and returns to waiting on the next answer", async () => {
    poll
      .mockRejectedValueOnce(new HttpError(503, "kept", "aws_signin_unreachable"))
      .mockResolvedValue(reply({}));
    setup();
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(2);
    expect(screen.queryByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeNull();
    expect(screen.getByTestId("aws-signin-code")).toHaveTextContent("WDJB-MJHT");
  });
});

describe("AwsSignInServer choose and done (states 2 and 3)", () => {
  const ACCOUNTS = [
    { accountId: "482109371156", accountName: "ml-platform-prod", roles: ["BedrockInvoke", "ReadOnly"] },
    { accountId: "330755120084", accountName: "ml-platform-dev", roles: ["BedrockInvoke"] },
  ];

  it("lists accounts and roles, posts the picked pair, then ends on Signed in", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockResolvedValue(undefined);
    const { onDone } = setup();
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.CHOOSE_LEAD)).toBeVisible();
    const use = screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON });
    expect(use).toBeDisabled();
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    expect(use).toBeEnabled();
    await user.click(use);
    expect(choose).toHaveBeenCalledWith("acme-bedrock", "si-1", "482109371156", "ReadOnly");
    expect(await screen.findByTestId("aws-signin-done")).toHaveTextContent("ReadOnly");
    expect(screen.getByTestId("aws-signin-done")).toHaveTextContent("4821 0937 1156");
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.DONE_BUTTON }));
    expect(onDone).toHaveBeenCalledTimes(1);
  });

  it("searches by account name or role, and says when nothing matches", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    setup();
    await advance(5_100);
    const search = screen.getByRole("textbox", { name: AWS_SIGNIN.SEARCH_LABEL });
    setField(search, "dev");
    expect(screen.getByText("ml-platform-dev")).toBeVisible();
    expect(screen.queryByText("ml-platform-prod")).toBeNull();
    setField(search, "zzz");
    expect(screen.getByText(AWS_SIGNIN.NO_MATCH)).toBeVisible();
  });

  it("says AWS did not list the pair when the server refuses the choice", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockRejectedValue(new HttpError(422, "x", "signin_choice_not_listed"));
    setup();
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, BedrockInvoke" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    expect(await screen.findByRole("alert")).toHaveTextContent(AWS_SIGNIN.CHOICE_REFUSED);
  });

  it("ends on Signed in without a picker when the poll answers done", async () => {
    poll.mockResolvedValueOnce(reply({ state: "done" }));
    setup();
    await advance(5_100);
    expect(screen.getByTestId("aws-signin-done")).toHaveTextContent(/renews it/);
    expect(screen.queryByRole("radiogroup")).toBeNull();
  });
});

describe("AwsSignInServer ended states (4a to 4c)", () => {
  async function ended(r: Partial<AwsServerSignIn>, onRetry = vi.fn()) {
    poll.mockResolvedValueOnce(reply(r));
    const props = setup({ onRetry });
    await advance(5_100);
    return props;
  }

  it("4a: an expired code says so and offers Try again", async () => {
    const { onRetry } = await ended({ state: "expired", reason: "device_code_expired" });
    expect(screen.getByText(AWS_SIGNIN.EXPIRED_TITLE)).toBeVisible();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: AWS_SIGNIN.TRY_AGAIN }));
    expect(onRetry).toHaveBeenCalledTimes(1);
    expect(poll).toHaveBeenCalledTimes(1);
  });

  it("4a: an expiry after the account list was shown says the choice was not made in time", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: [{ accountId: "1", accountName: "a", roles: ["r"] }] }));
    poll.mockResolvedValueOnce(reply({ state: "expired", reason: "device_code_expired" }));
    setup();
    await advance(5_100);
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.EXPIRED_CHOOSING_TITLE)).toBeVisible();
  });

  it("4b: a denied code says nothing was signed in", async () => {
    await ended({ state: "denied", reason: "device_denied" });
    expect(screen.getByText(AWS_SIGNIN.DENIED_TITLE)).toBeVisible();
    expect(screen.getByRole("button", { name: AWS_SIGNIN.CLOSE })).toBeVisible();
  });

  it("4c: aws_refused names the refusal, with Copy details", async () => {
    await ended({ state: "failed", reason: "aws_refused" });
    expect(screen.getByText(AWS_SIGNIN.REFUSED_TITLE)).toBeVisible();
    expect(screen.getByRole("button", { name: AWS_SIGNIN.COPY_DETAILS })).toBeVisible();
  });

  it("a pin mismatch gets its own sentence, and an unknown reason the plain one", async () => {
    await ended({ state: "failed", reason: "account_role_pin_mismatch" });
    expect(screen.getByText(AWS_SIGNIN.FAILED_REASONS.account_role_pin_mismatch)).toBeVisible();
  });

  it("an unknown reason and a lost sign-in read as not finished", async () => {
    await ended({ state: "none", reason: "" });
    expect(screen.getByText(AWS_SIGNIN.FAILED_TITLE)).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.FAILED_BODY)).toBeVisible();
  });
});

describe("AwsSignInStartRefused (4c, 4d at the POST)", () => {
  it("4d: an unreachable AWS", () => {
    render(<AwsSignInStartRefused reason="aws_signin_unreachable" message="m" onRetry={vi.fn()} onCancel={vi.fn()} />);
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_FOOT)).toBeVisible();
  });

  it("4c: AWS refusing the sign-in shows the server's sentence and retries", async () => {
    const onRetry = vi.fn();
    render(<AwsSignInStartRefused reason="aws_refused" message="AWS IAM Identity Center refused the sign-in" onRetry={onRetry} onCancel={vi.fn()} />);
    expect(screen.getByText(AWS_SIGNIN.REFUSED_TITLE)).toBeVisible();
    expect(screen.getByText("AWS IAM Identity Center refused the sign-in")).toBeVisible();
    await userEvent.setup({ delay: null }).click(screen.getByRole("button", { name: AWS_SIGNIN.TRY_AGAIN }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });
});
