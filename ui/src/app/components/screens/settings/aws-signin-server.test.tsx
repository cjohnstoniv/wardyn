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
  awsUnreachableHost: (e: { host?: string }) => e?.host ?? "",
}));

import { HttpError } from "../../../lib/api/core";
import { modelProviderSignIn, type AwsServerSignIn } from "../../../lib/api/model-provider-signin";
import { StrictMode } from "react";
import { AwsSignInServer, AwsSignInStartRefused, localTime } from "./aws-signin-server";
import { AWS_SIGNIN } from "./login-pane-copy";
import { aheadByHours } from "../../../lib/test-clock";

const RENEWS = aheadByHours(10);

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
  awsCode: "",
  accountId: "",
  accountName: "",
  roleName: "",
  renewsUntil: "",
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

  it("keeps the link and code on screen when AWS misses a read, and returns to plain waiting on the next answer", async () => {
    poll
      .mockRejectedValueOnce(new HttpError(503, "kept", "aws_signin_unreachable"))
      .mockResolvedValue(reply({}));
    setup();
    await advance(5_100);
    expect(screen.getByTestId("aws-signin-missed")).toBeVisible();
    expect(screen.getByTestId("aws-signin-code")).toHaveTextContent("WDJB-MJHT");
    expect(screen.queryByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeNull();
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(2);
    expect(screen.queryByTestId("aws-signin-missed")).toBeNull();
  });

  it("ends on 4d, naming the host, after three misses in a row, and asks no more", async () => {
    const miss = Object.assign(new HttpError(503, "kept", "aws_signin_unreachable"), { host: "oidc.us-east-1.amazonaws.com" });
    poll.mockRejectedValue(miss);
    setup();
    await advance(5_100);
    await advance(5_100);
    expect(screen.queryByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeNull();
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
    expect(screen.getByText("oidc.us-east-1.amazonaws.com")).toBeVisible();
    await advance(20_000);
    expect(poll).toHaveBeenCalledTimes(3);
  });

  it("a miss after the code ran out is the final 4d at once", async () => {
    poll.mockRejectedValue(new HttpError(503, "kept", "aws_signin_unreachable"));
    render(
      <AwsSignInServer modelProvider="acme-bedrock" start={{ ...WAITING, expiresAt: new Date(Date.now() + 3_000).toISOString() }} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />,
    );
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
  });

  it("a 4xx ends the sign-in without asking again", async () => {
    poll.mockRejectedValue(new HttpError(403, "no", "forbidden"));
    setup();
    await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.FAILED_TITLE)).toBeVisible();
    await advance(30_000);
    expect(poll).toHaveBeenCalledTimes(1);
  });

  it("a 429 asks again at double the interval, and other 4xx are not retried", async () => {
    poll.mockRejectedValueOnce(new HttpError(429, "slow", "rate_limited")).mockResolvedValue(reply({ intervalSeconds: 0 }));
    setup();
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(1);
    await advance(9_000);
    expect(poll).toHaveBeenCalledTimes(1);
    await advance(1_200);
    expect(poll).toHaveBeenCalledTimes(2);
    expect(screen.getByTestId("aws-signin-code")).toBeVisible();
  });

  it("retries a 5xx and a dropped connection", async () => {
    poll.mockRejectedValueOnce(new HttpError(502, "bad gateway")).mockRejectedValueOnce(new TypeError("Failed to fetch")).mockResolvedValue(reply({}));
    setup();
    await advance(5_100);
    await advance(5_100);
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(3);
    expect(screen.getByTestId("aws-signin-code")).toBeVisible();
  });

  it("reads that keep failing past the server's expiry and a grace end as expired instead of asking again", async () => {
    poll.mockRejectedValue(new TypeError("Failed to fetch"));
    render(
      <AwsSignInServer modelProvider="acme-bedrock" start={{ ...WAITING, expiresAt: new Date(Date.now() + 3_000).toISOString() }} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />,
    );
    // Past expires_at but inside the grace: still asking.
    await advance(5_100);
    await advance(5_100);
    expect(screen.queryByText(AWS_SIGNIN.EXPIRED_TITLE)).not.toBeInTheDocument();
    for (let i = 0; i < 5; i++) await advance(5_100);
    expect(screen.getByText(AWS_SIGNIN.EXPIRED_TITLE)).toBeVisible();
    const reads = poll.mock.calls.length;
    await advance(30_000);
    expect(poll).toHaveBeenCalledTimes(reads);
  });

  it("one failed read never declares the code expired, even long past expires_at", async () => {
    poll.mockRejectedValueOnce(new TypeError("Failed to fetch")).mockResolvedValueOnce(reply({})).mockRejectedValueOnce(new TypeError("Failed to fetch")).mockResolvedValue(reply({}));
    render(
      <AwsSignInServer modelProvider="acme-bedrock" start={{ ...WAITING, expiresAt: new Date(Date.now() - 120_000).toISOString() }} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />,
    );
    for (let i = 0; i < 4; i++) await advance(5_100);
    expect(screen.queryByText(AWS_SIGNIN.EXPIRED_TITLE)).not.toBeInTheDocument();
    expect(poll).toHaveBeenCalledTimes(4);
  });

  it("unmounting stops the timer", async () => {
    poll.mockResolvedValue(reply({}));
    const { unmount } = render(<AwsSignInServer modelProvider="acme-bedrock" start={WAITING} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />);
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(1);
    unmount();
    await advance(30_000);
    expect(poll).toHaveBeenCalledTimes(1);
  });

  it("under StrictMode keeps one timer: one read per interval", async () => {
    poll.mockResolvedValue(reply({}));
    render(
      <StrictMode>
        <AwsSignInServer modelProvider="acme-bedrock" start={WAITING} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />
      </StrictMode>,
    );
    await advance(5_100);
    expect(poll).toHaveBeenCalledTimes(1);
    await advance(5_000);
    expect(poll).toHaveBeenCalledTimes(2);
  });

  it("names the provider, and does not repeat the dialog's title", () => {
    render(<AwsSignInServer modelProvider="bedrock-prod" providerName="Bedrock (prod)" start={WAITING} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />);
    expect(screen.getByText("Bedrock (prod)")).toBeVisible();
    expect(screen.queryByRole("heading")).toBeNull();
  });
});

describe("AwsSignInServer choose and done (states 2 and 3)", () => {
  const ACCOUNTS = [
    { accountId: "482109371156", accountName: "ml-platform-prod", roles: ["BedrockInvoke", "ReadOnly"] },
    { accountId: "330755120084", accountName: "ml-platform-dev", roles: ["BedrockInvoke"] },
  ];

  it("lists accounts and roles, posts the picked pair, then ends on Signed in", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    poll.mockResolvedValue(reply({ state: "done" }));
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

  it("a 200 failed reply to the choice ends as failed, never as Signed in", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockResolvedValue(reply({ state: "failed", reason: "provider_changed" }));
    setup();
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    expect(await screen.findByText(AWS_SIGNIN.FAILED_REASONS.provider_changed)).toBeVisible();
    expect(screen.queryByTestId("aws-signin-done")).toBeNull();
    expect(screen.queryByText(AWS_SIGNIN.CHIP_SIGNED_IN)).toBeNull();
  });

  it("a 200 none reply to the choice ends as a sign-in the server no longer holds", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockResolvedValue(reply({ state: "none", reason: "" }));
    setup();
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    expect(await screen.findByText(AWS_SIGNIN.NONE_TITLE)).toBeVisible();
    expect(screen.queryByTestId("aws-signin-done")).toBeNull();
    expect(screen.queryByText(AWS_SIGNIN.CHIP_SIGNED_IN)).toBeNull();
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

  it("never sends a choice the search has hidden", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    setup();
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    const use = screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON });
    setField(screen.getByRole("textbox", { name: AWS_SIGNIN.SEARCH_LABEL }), "zzz");
    expect(use).toBeDisabled();
    await user.click(use);
    expect(choose).not.toHaveBeenCalled();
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

  it("state 3 reads the stored account, role and renewal off the done reply", async () => {
    const renewsUntil = aheadByHours(10);
    poll.mockResolvedValueOnce(reply({ state: "done", accountId: "482109371156", accountName: "ml-platform-prod", roleName: "BedrockInvoke", renewsUntil }));
    setup();
    await advance(5_100);
    const done = screen.getByTestId("aws-signin-done");
    expect(done).toHaveTextContent("BedrockInvoke in ml-platform-prod");
    expect(done).toHaveTextContent("4821 0937 1156");
    expect(done).toHaveTextContent(`until ${localTime(renewsUntil)}`);
    expect(done).toHaveTextContent("AWS may end it sooner");
    expect(screen.queryByRole("radiogroup")).toBeNull();
  });

  it("state 3 names the account by id when the reply gives no name, and shows no rows when it gives nothing", async () => {
    poll.mockResolvedValueOnce(reply({ state: "done", accountId: "482109371156", roleName: "Invoke" }));
    setup();
    await advance(5_100);
    expect(screen.getByTestId("aws-signin-done")).toHaveTextContent("Invoke in 482109371156");
  });

  it("state 3 with an empty done reply keeps the note and the Done button", async () => {
    poll.mockResolvedValueOnce(reply({ state: "done" }));
    setup();
    await advance(5_100);
    expect(screen.getByTestId("aws-signin-done")).toHaveTextContent(/renews it/);
    expect(screen.queryByText(AWS_SIGNIN.DONE_ACCOUNT)).toBeNull();
  });

  it("after a choice, one read fills what was stored from the done reply", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockResolvedValue(undefined);
    poll.mockResolvedValue(reply({ state: "done", accountId: "482109371156", accountName: "ml-platform-prod", roleName: "ReadOnly", renewsUntil: RENEWS }));
    setup();
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    expect(await screen.findByText(new RegExp(`until ${localTime(RENEWS)}`))).toBeVisible();
  });

  it("under StrictMode, the read after a choice still fills what was stored", async () => {
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    choose.mockResolvedValue(undefined);
    poll.mockResolvedValue(reply({ state: "done", accountId: "482109371156", accountName: "ml-platform-prod", roleName: "ReadOnly", renewsUntil: RENEWS }));
    render(
      <StrictMode>
        <AwsSignInServer modelProvider="acme-bedrock" start={WAITING} onDone={vi.fn()} onCancel={vi.fn()} onRetry={vi.fn()} />
      </StrictMode>,
    );
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    expect(await screen.findByText(new RegExp(`until ${localTime(RENEWS)}`))).toBeVisible();
  });

  it("a read that lands in the same tick as the stored choice cannot undo it", async () => {
    let late!: (r: AwsServerSignIn) => void;
    let stored!: () => void;
    poll.mockResolvedValueOnce(reply({ state: "choose", accounts: ACCOUNTS }));
    poll.mockImplementationOnce(() => new Promise((r) => (late = r)));
    poll.mockResolvedValue(reply({ state: "done" }));
    choose.mockImplementation(() => new Promise<undefined>((r) => (stored = () => r(undefined))));
    setup();
    await advance(5_100);
    await advance(5_100);
    const user = userEvent.setup({ delay: null });
    await user.click(screen.getByRole("radio", { name: "ml-platform-prod, ReadOnly" }));
    await user.click(screen.getByRole("button", { name: AWS_SIGNIN.CHOOSE_BUTTON }));
    // The choice's answer and the earlier read's answer settle before React has drawn either.
    await act(async () => {
      stored();
      late(reply({ state: "choose", accounts: ACCOUNTS }));
    });
    expect(screen.getByTestId("aws-signin-done")).toBeVisible();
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

  it("4c: aws_refused names the refusal and what AWS said, with Copy details", async () => {
    await ended({ state: "failed", reason: "aws_refused", awsCode: "InvalidGrantException" });
    expect(screen.getByText(AWS_SIGNIN.REFUSED_TITLE)).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.AWS_SAID("InvalidGrantException"))).toBeVisible();
    expect(screen.getByRole("button", { name: AWS_SIGNIN.COPY_DETAILS })).toBeVisible();
  });

  it("4c without a code says nothing about what AWS said", async () => {
    await ended({ state: "failed", reason: "aws_refused" });
    expect(screen.queryByText(/AWS said/)).toBeNull();
  });

  it("a pin mismatch gets its own sentence, and an unknown reason the plain one", async () => {
    await ended({ state: "failed", reason: "account_role_pin_mismatch" });
    expect(screen.getByText(AWS_SIGNIN.FAILED_REASONS.account_role_pin_mismatch)).toBeVisible();
  });

  it("an unknown reason reads as not finished", async () => {
    await ended({ state: "failed", reason: "something_new" });
    expect(screen.getByText(AWS_SIGNIN.FAILED_TITLE)).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.FAILED_BODY)).toBeVisible();
  });

  it("a sign-in the server no longer holds says so without claiming nothing was stored", async () => {
    await ended({ state: "none", reason: "" });
    expect(screen.getByText(AWS_SIGNIN.NONE_TITLE)).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.NONE_BODY)).toBeVisible();
    expect(screen.queryByText(/Nothing was signed in/)).toBeNull();
  });
});

describe("AwsSignInStartRefused (4c, 4d at the POST)", () => {
  it("4d: an unreachable AWS, naming the host when the server does", () => {
    render(<AwsSignInStartRefused reason="aws_signin_unreachable" message="m" host="oidc.eu-west-1.amazonaws.com" onRetry={vi.fn()} onCancel={vi.fn()} />);
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
    expect(screen.getByText("oidc.eu-west-1.amazonaws.com")).toBeVisible();
    expect(screen.getByText(AWS_SIGNIN.UNREACHABLE_FOOT)).toBeVisible();
  });

  it("4c: AWS's code from the envelope shows as what AWS said", () => {
    render(<AwsSignInStartRefused reason="aws_refused" message="refused" awsCode="InvalidClientException" onRetry={vi.fn()} onCancel={vi.fn()} />);
    expect(screen.getByText(AWS_SIGNIN.AWS_SAID("InvalidClientException"))).toBeVisible();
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
