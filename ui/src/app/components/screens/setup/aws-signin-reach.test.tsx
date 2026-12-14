/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { beforeEach, describe, expect, it, vi } from "vitest";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

vi.mock("../../../lib/api/setup", () => ({ setup: { getSetupStatus: vi.fn() } }));

import { setup } from "../../../lib/api/setup";
import type { SetupCheck } from "../../../lib/types";
import { AWS_REACH } from "../settings/login-pane-copy";
import { AwsSignInReach } from "./aws-signin-reach";

const get = vi.mocked(setup.getSetupStatus);

const row = (id: string, over: Partial<SetupCheck>): SetupCheck => ({
  id,
  label: `AWS sign-in reach: ${id.includes("portal") ? "portal.sso" : "oidc"}.${id.split(":")[2]}.amazonaws.com`,
  status: "ok",
  ...over,
});

const ROWS: SetupCheck[] = [
  row("aws_signin_reach:oidc:us-east-1", { via_proxy: true, latency_ms: 210 }),
  row("aws_signin_reach:portal:us-east-1", {
    status: "warn",
    via_proxy: true,
    detail: "wardynd could not reach portal.sso.us-east-1.amazonaws.com: the connection failed.",
    fix: "Let wardynd reach it on 443.",
  }),
  row("aws_signin_reach:oidc:eu-west-1", { status: "info", in_use: false }),
];

beforeEach(() => get.mockReset());

describe("AwsSignInReach", () => {
  it("draws Check, Status and Detail for each row, the proxy tag, latency and an unused region", () => {
    render(<AwsSignInReach rows={ROWS} />);
    const table = screen.getByRole("table", { name: AWS_REACH.TITLE });
    expect(within(table).getAllByRole("columnheader").map((h) => h.textContent)).toEqual([AWS_REACH.COL_CHECK, AWS_REACH.COL_STATUS, AWS_REACH.COL_DETAIL]);
    const [oidc, portal, unused] = within(table).getAllByRole("row").slice(1);
    expect(oidc).toHaveTextContent(`${AWS_REACH.NAME_OIDC} oidc.us-east-1.amazonaws.com`);
    expect(oidc).toHaveTextContent(AWS_REACH.VIA_PROXY);
    expect(oidc).toHaveTextContent(AWS_REACH.REACHABLE);
    expect(oidc).toHaveTextContent(AWS_REACH.CONNECTED(true, 210));
    expect(portal).toHaveTextContent(AWS_REACH.NAME_PORTAL);
    expect(portal).toHaveTextContent(AWS_REACH.UNREACHABLE);
    expect(portal).toHaveTextContent("Let wardynd reach it on 443.");
    expect(unused).toHaveTextContent(AWS_REACH.NOT_CHECKED);
    expect(unused).toHaveTextContent(AWS_REACH.NOT_IN_USE);
    expect(unused).not.toHaveTextContent(AWS_REACH.VIA_PROXY);
  });

  it("reads a row with none of the optional fields from its status and detail", () => {
    render(
      <AwsSignInReach
        rows={[row("aws_signin_reach:oidc:us-east-1", { detail: "wardynd reaches oidc.us-east-1.amazonaws.com." }), row("aws_signin_reach:portal:us-east-1", { status: "info", detail: "has not reached it yet" })]}
      />,
    );
    expect(screen.getByText(AWS_REACH.REACHABLE)).toBeInTheDocument();
    expect(screen.getByText("wardynd reaches oidc.us-east-1.amazonaws.com.")).toBeInTheDocument();
    expect(screen.getByText(AWS_REACH.NOT_CHECKED)).toBeInTheDocument();
    expect(screen.queryByText(AWS_REACH.VIA_PROXY)).not.toBeInTheDocument();
  });

  it("Check again re-probes only the AWS rows and shows the new answer", async () => {
    get.mockResolvedValue({ checks: [row("aws_signin_reach:oidc:us-east-1", { latency_ms: 90 })] } as never);
    const { rerender } = render(<AwsSignInReach rows={ROWS} />);
    await userEvent.click(screen.getByRole("button", { name: AWS_REACH.CHECK_AGAIN }));
    expect(get).toHaveBeenCalledWith({ recheck: "aws_signin" });
    expect(await screen.findByText(AWS_REACH.CONNECTED(false, 90))).toBeInTheDocument();
    expect(screen.getAllByRole("row")).toHaveLength(2);
    // The same rows again keep the answer; a later page read with new rows replaces it.
    rerender(<AwsSignInReach rows={[...ROWS]} />);
    expect(screen.getByText(AWS_REACH.CONNECTED(false, 90))).toBeInTheDocument();
    rerender(<AwsSignInReach rows={[row("aws_signin_reach:oidc:us-east-1", { latency_ms: 40 })]} />);
    expect(await screen.findByText(AWS_REACH.CONNECTED(false, 40))).toBeInTheDocument();
    expect(screen.queryByText(AWS_REACH.CONNECTED(false, 90))).not.toBeInTheDocument();
  });

  it("draws nothing without rows", () => {
    const { container } = render(<AwsSignInReach rows={[]} />);
    expect(container).toBeEmptyDOMElement();
  });
});
