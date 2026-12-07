/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { STATES } from "../../wardyn/states";
import { HttpError, TIMEOUT_STATUS } from "../../../lib/api/core";
import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ApprovalNotifyStatus } from "../../../lib/api/approval-notify";
import { APPROVAL_NOTIFY as COPY } from "../../wardyn/copy/approval-notify";
import { expandCard } from "../../../lib/test-dom";

// notify-e4 (packet M6 S3): the read-only Approval notifications card.

const getStatusMock = vi.fn();
const sendTestMock = vi.fn();
vi.mock("../../../lib/api/approval-notify", () => ({
  approvalNotify: {
    getStatus: (...a: unknown[]) => getStatusMock(...a),
    sendTest: (...a: unknown[]) => sendTestMock(...a),
  },
}));

import { ApprovalNotifyCard } from "./approval-notify-card";

const ago = (ms: number) => new Date(Date.now() - ms).toISOString();

const status: ApprovalNotifyStatus = {
  channels: [
    { id: "sec-oncall", type: "slack", destination_host: "hooks.slack.com", last_success_at: ago(4 * 60_000), failed_last_hour: 0 },
    {
      id: "platform", type: "webhook", destination_host: "hooks.example.com",
      last_error: "http_status:503", last_error_at: ago(6 * 60_000), failed_last_hour: 4,
    },
  ],
};

beforeEach(() => {
  getStatusMock.mockReset();
  sendTestMock.mockReset();
});

describe("ApprovalNotifyCard", () => {
  it("summarises failures and renders each channel row with the M6 strings", async () => {
    getStatusMock.mockResolvedValue(status);
    render(<ApprovalNotifyCard />);
    await screen.findByText(COPY.SUMMARY_FAILED(2, 1));
    await expandCard(COPY.TITLE);

    expect(screen.getByText(`${COPY.LEDE[0]}`, { exact: false })).toBeInTheDocument();
    expect(screen.getByText(COPY.ENV_NAME)).toBeInTheDocument();
    for (const col of Object.values(COPY.COLS)) expect(screen.getByRole("columnheader", { name: col })).toBeInTheDocument();

    const good = within(screen.getByText("sec-oncall").closest("tr")!);
    expect(good.getByText("Slack")).toBeInTheDocument();
    expect(good.getByText("hooks.slack.com")).toBeInTheDocument();
    expect(good.getByText("4m ago")).toBeInTheDocument();
    expect(good.getByText(COPY.NONE)).toBeInTheDocument();

    const bad = within(screen.getByText("platform").closest("tr")!);
    expect(bad.getByText("Webhook")).toBeInTheDocument();
    expect(bad.getByText(COPY.NEVER)).toBeInTheDocument();
    expect(bad.getByText("http_status:503")).toBeInTheDocument();
    expect(bad.getByText("6m ago")).toBeInTheDocument();
    expect(bad.getByText("4")).toBeInTheDocument();

    expect(screen.getByText(COPY.AUDIT_ACTION)).toBeInTheDocument();
    // The destinations stay read-only: no save, add or edit button, and one Send test per channel.
    expect(screen.queryByRole("button", { name: /save|add|edit/i })).not.toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: /^Send test to / })).toHaveLength(status.channels.length);
    expect(screen.getByText(COPY.TEST.NOTE)).toBeInTheDocument();
  });

  async function openCard() {
    getStatusMock.mockResolvedValue(status);
    render(<ApprovalNotifyCard />);
    await screen.findByText(COPY.SUMMARY_FAILED(2, 1));
    await expandCard(COPY.TITLE);
  }

  it("names the channel in each Send test button and keeps a live region on each row", async () => {
    await openCard();
    for (const c of status.channels) {
      const button = screen.getByRole("button", { name: COPY.TEST.BUTTON_LABEL(c.id) });
      expect(button).toHaveTextContent(COPY.TEST.BUTTON);
      const live = within(button.closest("tr")!).getByRole("status");
      expect(live).toHaveAttribute("aria-live", "polite");
      expect(live).toBeEmptyDOMElement();
    }
  });

  it("a click POSTs that channel's id and shows Test accepted on that row, leaving the health columns alone", async () => {
    await openCard();
    sendTestMock.mockResolvedValue({ channel: "platform", accepted: true, at: new Date().toISOString() });
    const row = within(screen.getByText("platform").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("platform") }));
    expect(sendTestMock).toHaveBeenCalledExactlyOnceWith("platform");
    await waitFor(() => expect(row.getByRole("status")).toHaveTextContent(`${COPY.TEST.ACCEPTED}just now`));
    expect(within(screen.getByText("sec-oncall").closest("tr")!).getByRole("status")).toBeEmptyDOMElement();
    // Last delivered and Failed (1h) are the status read's, so a test moves neither.
    expect(row.getByText(COPY.NEVER)).toBeInTheDocument();
    expect(row.getByText("4")).toBeInTheDocument();
    expect(getStatusMock).toHaveBeenCalledTimes(1);
  });

  it("disables only its own row's button while the send is out", async () => {
    await openCard();
    let finish: (v: unknown) => void = () => {};
    sendTestMock.mockReturnValue(new Promise((r) => (finish = r)));
    await userEvent.click(screen.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("platform") }));
    const busy = screen.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("platform") });
    expect(busy).toBeDisabled();
    expect(busy).toHaveTextContent(COPY.TEST.BUSY);
    expect(screen.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") })).toBeEnabled();
    finish({ channel: "platform", accepted: true, at: new Date().toISOString() });
    await waitFor(() => expect(screen.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("platform") })).toBeEnabled());
  });

  it("shows Test failed with the class in mono when the endpoint refused it", async () => {
    await openCard();
    sendTestMock.mockResolvedValue({ channel: "platform", accepted: false, error: "http_status:503", at: new Date().toISOString() });
    const row = within(screen.getByText("platform").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("platform") }));
    const line = await waitFor(() => {
      const el = row.getByRole("status");
      expect(el).toHaveTextContent(`${COPY.TEST.FAILED[0]}http_status:503${COPY.TEST.FAILED[1]}just now`);
      return el;
    });
    expect(within(line).getByText("http_status:503")).toHaveClass("font-mono");
  });

  it("shows the server's own sentence for a 429, with no Test failed prefix", async () => {
    await openCard();
    sendTestMock.mockRejectedValue(
      new HttpError(429, "This channel was tested a moment ago. Try again in a few minutes.", "approval_notify_test_rate_limited"),
    );
    const row = within(screen.getByText("sec-oncall").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") }));
    await waitFor(() =>
      expect(row.getByRole("status")).toHaveTextContent("This channel was tested a moment ago. Try again in a few minutes."),
    );
    expect(row.getByRole("status")).not.toHaveTextContent("Test failed");
  });

  it("says Wardyn did not return a result when nothing answered, and never retries", async () => {
    await openCard();
    sendTestMock.mockRejectedValue(new Error("Failed to fetch"));
    const row = within(screen.getByText("sec-oncall").closest("tr")!);
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") }));
      await waitFor(() => expect(row.getByRole("status")).toHaveTextContent(COPY.TEST.NO_RESULT));
      await vi.advanceTimersByTimeAsync(30_000);
    } finally {
      vi.useRealTimers();
    }
    expect(row.getByRole("status")).not.toHaveTextContent(STATES.ERROR_DEFAULT);
    expect(sendTestMock).toHaveBeenCalledTimes(1);
  });

  it.each([
    ["a 502 with no reason", new HttpError(502, "Bad gateway")],
    ["a 500 internal_error", new HttpError(500, "Something broke", "internal_error")],
    ["a 500 with a reason", new HttpError(500, "Your sentence from the server.", "approval_notify_failed")],
    ["a 401 with no reason", new HttpError(401, "Unauthorized")],
    ["a timeout", new HttpError(TIMEOUT_STATUS, "Timed out")],
  ])("says Wardyn did not return a result for %s, since the server may have sent", async (_name, err) => {
    await openCard();
    sendTestMock.mockRejectedValue(err);
    const row = within(screen.getByText("sec-oncall").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") }));
    await waitFor(() => expect(row.getByRole("status")).toHaveTextContent(COPY.TEST.NO_RESULT));
    expect(row.getByRole("status")).not.toHaveTextContent("Your sentence from the server.");
  });

  it("keeps the server's sentence for a refused id", async () => {
    await openCard();
    sendTestMock.mockRejectedValue(new HttpError(404, "No approval notification channel has that id.", "approval_notify_channel_not_found"));
    const row = within(screen.getByText("sec-oncall").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") }));
    await waitFor(() => expect(row.getByRole("status")).toHaveTextContent("No approval notification channel has that id."));
  });

  it.each(["constructor", "__proto__"])("a channel named %s starts empty and then shows its own result", async (id) => {
    getStatusMock.mockResolvedValue({ channels: [{ id, type: "webhook", destination_host: "hooks.example.com", failed_last_hour: 0 }] });
    render(<ApprovalNotifyCard />);
    await screen.findByText(COPY.SUMMARY_OK(1));
    await expandCard(COPY.TITLE);
    const row = within(screen.getByText(id).closest("tr")!);
    expect(row.getByRole("status")).toBeEmptyDOMElement();
    sendTestMock.mockResolvedValue({ channel: id, accepted: true, at: new Date().toISOString() });
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL(id) }));
    await waitFor(() => expect(row.getByRole("status")).toHaveTextContent(`${COPY.TEST.ACCEPTED}just now`));
  });

  it("says the same when the answer could not be read", async () => {
    await openCard();
    sendTestMock.mockRejectedValue(new SyntaxError("Unexpected end of JSON input"));
    const row = within(screen.getByText("sec-oncall").closest("tr")!);
    await userEvent.click(row.getByRole("button", { name: COPY.TEST.BUTTON_LABEL("sec-oncall") }));
    await waitFor(() => expect(row.getByRole("status")).toHaveTextContent(COPY.TEST.NO_RESULT));
  });

  it("says no delivery is marked failed, not that all are delivering, when nothing failed", async () => {
    getStatusMock.mockResolvedValue({ channels: [status.channels[0]] } satisfies ApprovalNotifyStatus);
    render(<ApprovalNotifyCard />);
    expect(await screen.findByText(COPY.SUMMARY_OK(1))).toHaveTextContent("1 channels · No deliveries marked failed in the past hour");
  });

  it("makes no delivery claim for a channel with no delivery history", async () => {
    getStatusMock.mockResolvedValue({
      channels: [{ id: "new", type: "slack", destination_host: "hooks.slack.com", failed_last_hour: 0 }],
    } satisfies ApprovalNotifyStatus);
    render(<ApprovalNotifyCard />);
    const summary = await screen.findByTestId("approval-notify-card-summary");
    expect(summary).toHaveTextContent("No deliveries marked failed in the past hour");
    expect(summary).not.toHaveTextContent(/delivering/i);
  });

  it("makes no delivery claim for a channel whose failed delivery awaits a retry", async () => {
    getStatusMock.mockResolvedValue({
      channels: [
        {
          id: "retrying", type: "webhook", destination_host: "hooks.example.com",
          last_error: "http_status:503", last_error_at: ago(60_000), failed_last_hour: 0,
        },
      ],
    } satisfies ApprovalNotifyStatus);
    render(<ApprovalNotifyCard />);
    const summary = await screen.findByTestId("approval-notify-card-summary");
    expect(summary).toHaveTextContent("No deliveries marked failed in the past hour");
    expect(summary).not.toHaveTextContent(/delivering/i);
  });

  it("shows the not-set-up summary and body when no channel is configured", async () => {
    getStatusMock.mockResolvedValue({ channels: [] } satisfies ApprovalNotifyStatus);
    render(<ApprovalNotifyCard />);
    expect(await screen.findByTestId("approval-notify-card-summary")).toHaveTextContent(COPY.SUMMARY_OFF);
    await expandCard(COPY.TITLE);
    expect(screen.getByText(COPY.ENV_NAME)).toBeInTheDocument();
    expect(screen.getByText(COPY.OFF_BODY[1].trim(), { exact: false })).toBeInTheDocument();
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
  });

  it("a read the server worded shows its sentence, not the default line", async () => {
    getStatusMock.mockRejectedValue(new HttpError(500, "Your sentence from the server.", "approval_notify_failed"));
    render(<ApprovalNotifyCard />);
    await expandCard(COPY.TITLE);
    expect(await screen.findByText("Your sentence from the server.")).toBeInTheDocument();
    expect(screen.queryByText(STATES.ERROR_DEFAULT)).toBeNull();
  });

  it("a plain network error still shows the default line", async () => {
    getStatusMock.mockRejectedValue(new Error("Failed to fetch"));
    render(<ApprovalNotifyCard />);
    await expandCard(COPY.TITLE);
    expect(await screen.findByText(STATES.ERROR_DEFAULT)).toBeInTheDocument();
  });

  it("shows no summary and an error state when the read fails", async () => {
    getStatusMock.mockRejectedValue(new Error("boom"));
    render(<ApprovalNotifyCard />);
    await expandCard(COPY.TITLE);
    expect(await screen.findByText("Something went wrong")).toBeInTheDocument();
    expect(screen.queryByText(COPY.SUMMARY_OFF)).not.toBeInTheDocument();
  });
});
