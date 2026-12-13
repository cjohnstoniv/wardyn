/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The sign-in pane's strings that something OUTSIDE the browser bundle has to
// read: the live kind walk (ui/e2e/walk/*) asserts through them, and the Go
// parity test (cmd/wardyn-aws-sso) pins SELFRUN_MARKER against the image's
// banner. They live in a module with NO imports on purpose. harness-login-pane
// reaches AttachTerminal, which imports xterm's stylesheet, and Playwright's
// Node loader cannot load a .css file — importing a constant from the pane made
// the whole live walk fail with "No tests found" while typecheck stayed green.
// harness-login-pane.tsx re-exports both, so the console and vitest are unmoved.

// The wait ending because Wardyn can no longer READ
// the run (a daemon restart mid-pull, a pruned run, a 403 after a roster edit).
// Distinct from the "stopped before it was ready" sentence on purpose: that one
// asserts the sandbox stopped, which the pane has not established — all it
// knows is that it stopped being able to ask.
export const LOGIN_SANDBOX_UNREADABLE =
  "Wardyn stopped being able to read the sign-in sandbox, so it can't say whether it came up. Try again.";

// The first line the aws-sso image's sign-in pane
// prints (deploy/images/aws-sso/login-hint.sh's banner starts with it). The
// console types the login command only if this never appears; see the pane's
// grace-timer comment for why.
export const SELFRUN_MARKER = "wardyn: sign-in running";

// Canon (#628, the approved sign-in progress packet) — the door's own progress,
// ready and opened states. The click that opens the dialog opens no tab any
// more: the provider tab opens only from the "Open … sign-in" button, once its
// page exists. `provider` is the flow's short name ("AWS", "Claude"). Here, not
// in the pane, because the live walk asserts through them.
export const SIGNIN_PROGRESS = {
  STEP_START: "Starting the sign-in sandbox",
  STEP_DOWNLOAD: "Downloading the sign-in image",
  STEP_DOWNLOAD_ACTIVE: "Downloading the sign-in image — first time only",
  STEP_DOWNLOAD_FAILED: "Downloading the sign-in image — failed",
  STEP_WAIT: (provider: string) => `Waiting for ${provider}`,
  // No runner reports pull progress today (the docker driver drains the pull
  // stream, the kubelet reports none), so this sentence is the whole of state 2.
  DOWNLOAD_HINT: "Can take a few minutes the first time.",
  WAIT_HINT: (provider: string) => `Waiting on ${provider} to hand back a verification link.`,
  OPEN: (provider: string) => `Open ${provider} sign-in`,
  COPY_LEAD: "If nothing opens:",
  COPY_LINK: "copy the link",
  TAB_OPEN: (provider: string) => `The ${provider} sign-in tab is open. Waiting for your approval there.`,
  REOPEN: "Reopen tab",
  RETRY: "Retry",
  CANCEL: "Cancel",
} as const;

// The AWS sign-in wardynd runs itself (WARDYN_AWS_SIGNIN=server): the approved
// mock's states 1 to 4d. No sandbox and no terminal. `RENEWS` says what Wardyn
// keeps; the one-account-and-role limit is Wardyn's own, never AWS's.
export const AWS_SIGNIN = {
  TITLE: "Sign in to AWS",
  LAUNCHING: "Asking AWS for a sign-in code…",
  LEAD: "Open AWS sign-in, check that the code matches, and approve.",
  OPEN: "Open AWS sign-in",
  COPY_LINK: "Copy link",
  COPY_CODE: "Copy code",
  CODE_LABEL: "Your code",
  WAITING: "Waiting for you to approve in your browser…",
  EXPIRES_IN: (mmss: string) => `Code expires in ${mmss}`,
  CHECK_NOTE: "Check that the code in your browser matches this one. Only approve a sign-in you started.",
  CANCEL: "Cancel",
  CHIP_WAITING: "Waiting",
  CHIP_APPROVED: "Approved",
  CHIP_SIGNED_IN: "Signed in",
  CHIP_EXPIRED: "Expired",
  CHIP_DENIED: "Denied",
  CHIP_REFUSED: "Refused",
  CHIP_FAILED: "Failed",
  CHIP_UNREACHABLE: "Unreachable",
  CHOOSE_TITLE: "Choose an account and role",
  CHOOSE_LEAD: "This provider doesn't name an account or role. Wardyn will use the one you choose for runs.",
  SEARCH_LABEL: "Search accounts",
  SEARCH_PLACEHOLDER: (n: number) => `Search ${n} account${n === 1 ? "" : "s"}`,
  NO_MATCH: "No account or role matches that search.",
  CHOOSE_GROUP: "Account and role",
  CHOOSE_BUTTON: "Use this account and role",
  CHOOSING: "Saving…",
  DONE_TITLE: "Signed in to AWS",
  DONE_ACCOUNT: "Account",
  DONE_ROLE: "Role",
  DONE_AS: "Signed in as",
  DONE_AS_VALUE: (role: string, account: string) => `${role} in ${account}`,
  DONE_RENEWS: "Renews",
  DONE_RENEWS_VALUE: (time: string) => `Wardyn renews it on its own until ${time}. AWS may end it sooner; sign in again after that.`,
  DONE_NOTE:
    "Wardyn keeps your AWS session (access token, refresh token and client registration) in your own secret space and renews it. " +
    "At AWS the session can reach every account and role assigned to you; the limit to one account and role is Wardyn's own.",
  DONE_BUTTON: "Done",
  TRY_AGAIN: "Try again",
  CLOSE: "Close",
  COPY_DETAILS: "Copy details",
  EXPIRED_TITLE: "The code expired before it was approved.",
  EXPIRED_BODY: "Codes last about 10 minutes. Nothing was signed in.",
  EXPIRED_CHOOSING_TITLE: "The sign-in expired before an account and role was chosen.",
  EXPIRED_CHOOSING_BODY: "Nothing was signed in. Start again and choose within 10 minutes of approving.",
  DENIED_TITLE: "The sign-in was denied in the browser.",
  DENIED_BODY: "Nothing was signed in. If you didn't deny it, start again and check the code matches.",
  REFUSED_TITLE: "AWS refused the sign-in.",
  REFUSED_FOOT:
    "Nothing was signed in. If this keeps happening, your AWS administrator can check the IAM Identity Center settings.",
  FAILED_TITLE: "The sign-in did not finish.",
  UNREACHABLE_TITLE: "Wardyn couldn't reach AWS sign-in.",
  UNREACHABLE_BODY: "The Wardyn server could not connect to AWS. Nothing was signed in.",
  UNREACHABLE_LEAD_HOST: "The Wardyn server could not connect to",
  UNREACHABLE_TAIL: ". Nothing was signed in.",
  MISSED_READ: "Wardyn couldn't reach AWS just now. The sign-in is kept, and Wardyn is asking again.",
  AWS_SAID: (code: string) => `AWS said: ${code}`,
  CHIP_ENDED: "Ended",
  NONE_TITLE: "This sign-in is no longer open.",
  NONE_BODY: "Check the provider's status, or start again.",
  UNREACHABLE_FOOT: "An operator can check Setup › AWS sign-in reachability.",
  CHOICE_REFUSED: "AWS did not list that account and role for this sign-in. Choose one from the list.",
  // The server's `reason` for a sign-in that ended `failed`, as a sentence. Anything else gets FAILED_BODY.
  FAILED_BODY: "Nothing was signed in. Start the sign-in again.",
  FAILED_REASONS: {
    account_role_pin_mismatch:
      "Your AWS sign-in does not include the account and role this provider names. Nothing was signed in. Ask your admin to check the provider's account and role.",
    blob_shape: "AWS listed no account or role for you. Nothing was signed in. Ask your AWS administrator to assign you one.",
    provider_changed: "The provider changed while you were signing in. Nothing was signed in. Start the sign-in again.",
    cli_sign_in_capture_changed: "The AWS CLI setup changed while you were signing in. Nothing was signed in. Start the sign-in again.",
  } as Record<string, string>,
} as const;

// Setup's AWS sign-in reachability table (the approved Setup mock): the server itself must reach AWS's two hosts.
export const AWS_REACH = {
  TITLE: "AWS sign-in reachability",
  LEAD: "AWS sign-in runs on the Wardyn server, so the server itself must reach these two AWS hosts. Checked when this page opens; never blocks a run.",
  COL_CHECK: "Check",
  COL_STATUS: "Status",
  COL_DETAIL: "Detail",
  NAME_OIDC: "AWS sign-in",
  NAME_PORTAL: "AWS portal",
  VIA_PROXY: "via daemon proxy",
  REACHABLE: "Reachable",
  UNREACHABLE: "Unreachable",
  NOT_CHECKED: "Not checked",
  NOT_IN_USE: "No provider uses this region yet.",
  CONNECTED: (viaProxy: boolean, ms: number) => `Connected${viaProxy ? " through the daemon's proxy" : ""} in ${ms} ms.`,
  CHECK_AGAIN: "Check again",
  CHECKING: "Checking…",
  FOOT: "One row pair per region a provider uses. The tag shows when the server reaches AWS through the proxy set by the operator.",
} as const;
