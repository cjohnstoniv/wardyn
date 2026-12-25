/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Approval notifications Settings card (notify-e4, packet M6 S3, approved
// 2026-10-03). The destinations are read-only: the channels are set by
// WARDYN_APPROVAL_NOTIFY. Each row's "Send test" button (#4675) sends one marked
// test message to its channel. The sentences that name a wire literal are split
// around it, because wire values render mono and nothing else does.
export const APPROVAL_NOTIFY = {
  TITLE: "Approval notifications",
  SUMMARY_OK: (n: number) => `${n} channels · No deliveries marked failed in the past hour`,
  SUMMARY_FAILED: (n: number, f: number) => `${n} channels · ${f} failed in the last hour`,
  SUMMARY_OFF: "Not set up",
  ENV_NAME: "WARDYN_APPROVAL_NOTIFY",
  LEDE: ["Where pending approvals are announced. Read-only: set by ", "."],
  OFF_BODY: ["Set ", " to announce pending approvals to a webhook, Teams, Slack or email."],
  COLS: {
    CHANNEL: "Channel",
    TYPE: "Type",
    DESTINATION: "Destination",
    DELIVERED: "Last delivered",
    ERROR: "Last error",
    FAILED: "Failed (1h)",
    TEST: "Test",
  },
  TYPE: { webhook: "Webhook", teams: "Teams", slack: "Slack", smtp: "Email" } as Record<string, string>,
  NEVER: "None in 30 days",
  NONE: "None",
  AUDIT_ACTION: "approval.notify.failed",
  AUDIT_NOTE: ["Each failed delivery is in the audit trail as ", ". The approval still waits in the console."],
  TEST: {
    BUTTON: "Send test",
    BUSY: "Sending…",
    // The accessible name of a row's button: it names the channel, which the visible words do not.
    BUTTON_LABEL: (id: string) => `Send test to ${id}`,
    // The relative time follows, with the absolute time in its title.
    ACCEPTED: "Test accepted · ",
    // The failure class renders mono between the two halves, then " · {when}".
    FAILED: ["Test failed: ", ` · `],
    // No HTTP answer reached the browser, but Wardyn may still have sent: never read it as "not sent", never retry.
    NO_RESULT: "Wardyn did not return a result. Check the destination before sending another test.",
    NOTE: "This sends a marked test message. Last delivered and Failed (1h) stay the same. An accepted test means the destination accepted the request. Check the channel for the message.",
  },
} as const;
