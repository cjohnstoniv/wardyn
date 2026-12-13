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
}));
vi.mock("../../../lib/api/runs", () => ({ runs: { killRun: vi.fn(), getRun: vi.fn() } }));
vi.mock("../../../lib/api/audit", () => ({ audit: { listAudit: vi.fn().mockResolvedValue([]) } }));

import { HarnessLoginPane } from "./harness-login-pane";
import { HttpError } from "../../../lib/api/core";
import { modelProviderSignIn } from "../../../lib/api/model-provider-signin";
import { runs as runsApi } from "../../../lib/api/runs";
import { AWS_SIGNIN } from "./login-pane-copy";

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
};

function pane(onCancel = vi.fn()) {
  render(<HarnessLoginPane provider="aws" modelProvider="acme-bedrock" onDone={vi.fn()} onCancel={onCancel} />);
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

  it("an answer that carries a run keeps today's sandbox pane", async () => {
    start.mockResolvedValue({ runId: "run-1", state: "PENDING" });
    vi.mocked(runsApi.getRun).mockResolvedValue({ id: "run-1", state: "PENDING" } as never);
    pane();
    expect(await screen.findByTestId("harness-login-pane")).toBeVisible();
    expect(screen.queryByTestId("aws-signin-server")).toBeNull();
  });
});
