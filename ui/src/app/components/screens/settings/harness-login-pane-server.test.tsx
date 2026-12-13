/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The pane branches on the POST's answer: an AWS sign-in wardynd runs itself
// (the default since 0.12.0) answers `flow: "server"` with the link and code, so
// the door shows them and creates no run, no sandbox and no terminal.
import * as React from "react";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

vi.mock("../../attach-terminal", () => ({
  AttachTerminal: React.forwardRef(function FakeTerminal() {
    return <div data-testid="fake-terminal" />;
  }),
}));
vi.mock("../../../lib/api/model-provider-signin", () => ({
  modelProviderSignIn: { startSignIn: vi.fn(), pollSignIn: vi.fn(), chooseSignIn: vi.fn(), captureSignIn: vi.fn() },
  awsUnreachableHost: (e: { host?: string }) => e?.host ?? "",
}));
vi.mock("../../../lib/api/runs", () => ({ runs: { killRun: vi.fn(), getRun: vi.fn() } }));
vi.mock("../../../lib/api/audit", () => ({ audit: { listAudit: vi.fn().mockResolvedValue([]) } }));

import { HarnessLoginPane } from "./harness-login-pane";
import { HttpError } from "../../../lib/api/core";
import { modelProviderSignIn } from "../../../lib/api/model-provider-signin";
import { runs as runsApi } from "../../../lib/api/runs";
import { AWS_SIGNIN } from "./login-pane-copy";
import { MODEL_ACCESS_BANNER } from "../../wardyn/model-access-copy";

const start = vi.mocked(modelProviderSignIn.startSignIn);

const SERVER_ANSWER = {
  flow: "server" as const,
  signInId: "si-1",
  state: "waiting" as const,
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

function pane(onCancel = vi.fn(), onFlow = vi.fn()) {
  render(<HarnessLoginPane provider="aws" modelProvider="acme-bedrock" modelProviderName="Acme Bedrock" onDone={vi.fn()} onCancel={onCancel} onFlow={onFlow} />);
  return onCancel;
}

describe("a bedrock_sso door whose POST answers flow: server", () => {
  beforeEach(() => {
    start.mockReset();
    vi.mocked(modelProviderSignIn.pollSignIn).mockReset().mockResolvedValue(SERVER_ANSWER);
    vi.mocked(runsApi.killRun).mockReset().mockResolvedValue(undefined);
    vi.mocked(runsApi.getRun).mockReset();
  });

  it("shows the link and code, and creates no run and no terminal", async () => {
    start.mockResolvedValue(SERVER_ANSWER);
    pane();
    expect(await screen.findByTestId("aws-signin-code")).toHaveTextContent("WDJB-MJHT");
    expect(screen.getByTestId("aws-signin-link")).toHaveTextContent(SERVER_ANSWER.verificationUrl);
    expect(start).toHaveBeenCalledTimes(1);
    expect(start).toHaveBeenCalledWith("acme-bedrock");
    expect(runsApi.getRun).not.toHaveBeenCalled();
    expect(runsApi.killRun).not.toHaveBeenCalled();
    expect(screen.queryByTestId("fake-terminal")).toBeNull();
    expect(screen.queryByTestId("login-sandbox-starting")).toBeNull();
  });

  it("asks AWS for a code, not a sandbox, while the POST is in flight", () => {
    start.mockReturnValue(new Promise(() => {}));
    pane();
    expect(screen.getByText(AWS_SIGNIN.LAUNCHING)).toBeVisible();
    expect(screen.queryByTestId("login-sandbox-starting")).toBeNull();
  });

  it("Cancel closes the door and kills nothing", async () => {
    start.mockResolvedValue(SERVER_ANSWER);
    const onCancel = pane();
    await screen.findByTestId("aws-signin-code");
    await userEvent.setup().click(screen.getByRole("button", { name: AWS_SIGNIN.CANCEL }));
    expect(onCancel).toHaveBeenCalledTimes(1);
    expect(runsApi.killRun).not.toHaveBeenCalled();
  });

  it("a POST AWS refused shows 4c, and Try again asks again", async () => {
    start.mockRejectedValueOnce(new HttpError(422, "AWS IAM Identity Center refused the sign-in", "aws_refused")).mockResolvedValueOnce(SERVER_ANSWER);
    pane();
    expect(await screen.findByText(AWS_SIGNIN.REFUSED_TITLE)).toBeVisible();
    await userEvent.setup().click(screen.getByRole("button", { name: AWS_SIGNIN.TRY_AGAIN }));
    expect(await screen.findByTestId("aws-signin-code")).toHaveTextContent("WDJB-MJHT");
    expect(start).toHaveBeenCalledTimes(2);
  });

  it("a POST that cannot reach AWS shows 4d", async () => {
    start.mockRejectedValue(new HttpError(503, "could not reach AWS", "aws_signin_unreachable"));
    pane();
    expect(await screen.findByText(AWS_SIGNIN.UNREACHABLE_TITLE)).toBeVisible();
  });

  it("an answer that carries a run keeps today's sandbox pane, with the sandbox note", async () => {
    start.mockResolvedValue({ runId: "run-1", state: "PENDING" });
    vi.mocked(runsApi.getRun).mockResolvedValue({ id: "run-1", state: "PENDING" } as never);
    const onFlow = vi.fn();
    pane(vi.fn(), onFlow);
    expect(await screen.findByTestId("harness-login-pane")).toBeVisible();
    expect(screen.queryByTestId("aws-signin-server")).toBeNull();
    expect(screen.getByText(MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE)).toBeVisible();
    expect(onFlow).toHaveBeenCalledWith("sandbox");
  });

  it("a server answer says so, names the provider and draws no sandbox note", async () => {
    start.mockResolvedValue(SERVER_ANSWER);
    const onFlow = vi.fn();
    pane(vi.fn(), onFlow);
    expect(await screen.findByTestId("aws-signin-code")).toBeVisible();
    expect(screen.getByText("Acme Bedrock")).toBeVisible();
    expect(screen.queryByText(MODEL_ACCESS_BANNER.DIALOG_CLEANUP_NOTE)).toBeNull();
    expect(onFlow).toHaveBeenCalledWith("server");
  });

  it("a POST AWS refused shows the code AWS answered", async () => {
    start.mockRejectedValueOnce(Object.assign(new HttpError(422, "refused", "aws_refused"), { detail: "InvalidClientException" }));
    pane();
    expect(await screen.findByText(AWS_SIGNIN.AWS_SAID("InvalidClientException"))).toBeVisible();
  });
});
