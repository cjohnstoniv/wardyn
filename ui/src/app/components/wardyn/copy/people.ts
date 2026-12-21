/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The admin People page (0.8.6 ppl-p2, mock packet M12, approved 2026-10-03). Strings are the
// packet's, character for character; the drawer's two count lines (SESSIONS_ACTIVE, RUNNING_COUNT)
// are the mock's own "1 active" / "0 running". The nav label shares this file with the screen's
// heading, so the two cannot drift.

export const PEOPLE_PAGE = {
  NAV: "People",
  TITLE: "People",
  LEAD: "Everyone who can reach this deployment, and what each person holds.",
  ACCESS_TITLE: "Who can sign in",
  ACCESS_SUPER_ONLY: "Only people with the Admin role can see and change who can sign in.",
  TABLE_TITLE: "People",
  SEARCH: "Search people",
  FILTER_ALL: "All",
  FILTER_ACTIVE: "Active",
  FILTER_DEACTIVATED: "Deactivated",
  COL_PERSON: "Person",
  COL_ISSUER: "Issuer",
  COL_INTERNAL: "Internal address",
  PORTAL_PERSON: "Portal person",
  INTERNAL_UNSET: "None set; the issuer address is used",
  INTERNAL_FROM_ISSUER: "(fetched from the issuer)",
  COL_ROLE: "Role",
  COL_LAST: "Last sign-in",
  COL_STATE: "State",
  COL_HOLDS: "Holds",
  STATE_ACTIVE: "Active",
  STATE_DEACTIVATED: "Deactivated",
  STATE_NEVER: "Never signed in",
  // A portal person the server has permanently purged: shown from the portals read, since a summary cannot say it.
  STATE_PURGED: "Purged",
  // The row's "Holds" cell: only what the person holds, "—" for nothing.
  HOLDS: (p: { sessions: number; tokens: number; keys: number; credentials: number; running: number }) => {
    const parts = [
      p.sessions && `${p.sessions} session${p.sessions === 1 ? "" : "s"}`,
      p.tokens && `${p.tokens} token${p.tokens === 1 ? "" : "s"}`,
      p.keys && `${p.keys} SSH key${p.keys === 1 ? "" : "s"}`,
      p.credentials && `${p.credentials} credential${p.credentials === 1 ? "" : "s"}`,
      p.running && `${p.running} running`,
    ].filter(Boolean);
    return parts.length ? parts.join(" · ") : "—";
  },
  LOAD_MORE: "Load more",
  LOADING_MORE: "Loading…",
  MORE_FAILED: "Couldn't load more people. The ones above are still shown.",
  MORE_RETRY: "Try again",
  EMPTY_TITLE: "No people yet",
  EMPTY_FILTERED_TITLE: "No one matches",
  EMPTY_FILTERED: "Nothing matches this search or filter.",
  EMPTY: "Nobody has signed in yet. People appear here after their first sign-in, or when you add them.",
  ADD: "Add a person",
  ADD_SUBJECT: "Sign-in subject",
  ADD_SUBJECT_HINT: "The subject (sub) your identity provider sends for this person, exactly as it sends it.",
  ADD_EMAIL: "Email (optional)",
  ADD_HINT: "Add someone before their first sign-in, so you can give them a user type or key domain ahead of time. They create their own API tokens after they sign in.",
  // The exact lookup of a portal person, beside the ordinary search.
  FIND_TITLE: "Find a portal person",
  FIND_ISSUER: "Issuer",
  FIND_ISSUER_PLACEHOLDER: "Issuer, e.g. https://login.example.org",
  FIND_PERSON_ID: "Person ID",
  FIND_PERSON_ID_PLACEHOLDER: "Person ID, e.g. 00u1a2b3c4",
  FIND_BUTTON: "Find exact",
  FIND_BUSY: "Finding…",
  FIND_ISSUER_NOT_BOUND: "No portal is registered for that issuer. Check how the issuer is spelled: it must match exactly.",
  FIND_PERSON_NOT_FOUND: "That issuer is registered, but no portal has introduced a person with that ID.",
  FIND_NOT_LISTED: "That person exists but is not in the list yet. Try again in a moment.",
  FIND_FAILED: "Wardyn couldn't look up that person.",
  // The drawer of a portal person: each portal they used, with the unit it is assigned to.
  PORTALS: "Portals used",
  PORTALS_NONE: "No portal used yet",
  PORTALS_LOAD_FAILED: "Wardyn couldn't load the portals this person used.",
  PORTAL_UNIT: (id: string) => `Unit ${id}`,
  PORTAL_NO_UNIT: "No unit assigned",
  PORTAL_REVOKED: (when: string) => `Revoked ${when}`,
  SESSIONS: "Sessions",
  SESSIONS_ACTIVE: (n: number) => `${n} active`,
  SIGN_OUT: "Sign out everywhere",
  SIGN_OUT_TITLE: "Sign out everywhere?",
  SIGN_OUT_DONE: (p: string) => `Signed ${p} out of every browser and CLI session.`,
  SIGN_OUT_CONFIRM: (p: string) =>
    `Sign ${p} out of every browser and CLI session? Their personal API tokens and SSH keys keep working; revoke those from Tokens or Remove all. They can sign in again unless their access is removed.`,
  // The service identities the person sponsors, offered beside the sign-out with an unticked box (#3790).
  SIGN_OUT_SPONSORED: (p: string, n: number) => `Service identities ${p} sponsors (${n})`,
  SIGN_OUT_SPONSORED_KEEP: "On its own, signing out does not stop them: their tokens, namespace bindings and workload launches keep working.",
  SIGN_OUT_SUSPEND: "Also suspend these services",
  // The admin opened the sign-out of their own person: their sign-in ends first, so no suspend after it would be accepted.
  SIGN_OUT_SELF: "This is your own account. Signing out ends your sign-in, so these services can't be suspended from here; suspend them first.",
  SIGN_OUT_SUSPEND_HINT:
    "Each will be suspended: its tokens are refused, its runs end, running or waiting, and its namespace bindings and workload launches start nothing. An admin can resume it later; runs that ended stay ended.",
  SIGN_OUT_AND_SUSPEND: (n: number) => `Sign out and suspend ${n}`,
  SIGN_OUT_SUSPENDING: (i: number, n: number) => `Suspending ${i} of ${n}…`,
  SIGN_OUT_ALREADY_SUSPENDED: "Already suspended; left as it is",
  SIGN_OUT_SPONSORED_LOADING: "Loading the service identities this person sponsors…",
  SIGN_OUT_NONE_SPONSORED: (p: string) => `${p} sponsors no service identities.`,
  SIGN_OUT_SPONSORED_LOAD_FAILED:
    "Wardyn couldn't load the service identities this person sponsors, so none can be suspended from here. Signing out still works.",
  // A toast takes plain text: at most three names, then "and n more".
  SIGN_OUT_SUSPENDED_DONE: (p: string, n: number, names: readonly string[]) =>
    `Signed ${p} out of every browser and CLI session and suspended ${n} service ${n === 1 ? "identity" : "identities"}: ` +
    `${names.length > 3 ? `${names.slice(0, 3).join(", ")} and ${names.length - 3} more` : names.join(", ")}. ` +
    "Resume one with wardyn service-identity update <name> --resume.",
  // The mock's pattern is "{n} service{s} need another try"; one service reads "1 service needs another try".
  SIGN_OUT_SUSPEND_PARTIAL: (n: number) => `Signed out, ${n} ${n === 1 ? "service needs" : "services need"} another try`,
  SIGN_OUT_SUSPEND_SUMMARY: (k: number, n: number, unconfirmed = 0) =>
    `Signed out of every browser and CLI session. ${k} of ${n} suspended.${unconfirmed > 0 ? ` ${unconfirmed} could not be confirmed either way.` : ""}`,
  SIGN_OUT_SUSPEND_RUNS_LEFT: "Suspended, but Wardyn couldn't end all of its runs. Retry ends the rest.",
  SIGN_OUT_SUSPEND_NOT_DONE: "Wardyn couldn't suspend it. Try again.",
  SIGN_OUT_SUSPEND_UNCONFIRMED: "Wardyn couldn't confirm whether it was suspended. Check its state, then retry.",
  SIGN_OUT_SUSPEND_RETRY: (n: number) => `Retry (${n})`,
  SIGN_OUT_SUSPEND_RUNS_LEFT_LABEL: "Suspended, runs left",
  SIGN_OUT_SUSPEND_NOT_DONE_LABEL: "Not suspended",
  SIGN_OUT_SUSPEND_UNCONFIRMED_LABEL: "Suspension unconfirmed",
  TOKENS: "API tokens",
  TOKENS_LOAD_FAILED: "Wardyn couldn't load this person's tokens.",
  SSH: "SSH keys",
  SSH_REMOVE: "Remove all",
  SSH_REMOVE_TITLE: "Remove all SSH keys?",
  SSH_REMOVE_DONE: (n: number, p: string) => `Removed ${n} SSH key${n === 1 ? "" : "s"} for ${p}.`,
  ADDED: (p: string) => `Added ${p}.`,
  ALREADY_LISTED: (p: string) => `${p} was already listed.`,
  INVITE_LEAD: "To let them create a token, invite them with",
  // POSIX single quotes keep any subject (idp|123, a$b) one word; `--` (cobra stops flag parsing there) covers a leading dash.
  INVITE_CMD: (p: string) => `wardyn person invite -- '${p.replace(/'/g, `'\\''`)}'`,
  SSH_REMOVE_CONFIRM: (p: string) => `Remove every SSH key ${p} has added? Their open SSH sessions end.`,
  CREDS: "Stored credentials",
  CREDS_ERASE: "Erase",
  CREDS_ERASE_CONFIRM: (p: string) => `Erase every credential ${p} has stored? This can't be undone.`,
  RUNS: "Runs",
  RUNNING_COUNT: (n: number) => `${n} running`,
  // The link searches runs for the person's sign-in subject; the server's owner filter takes no principal.
  RUNS_LINK: "Search runs for this person",
  RUNS_LINK_HINT: "Finds runs whose title, task, repository or creator contains this person's sign-in subject, so it can list other people's runs too.",
  SETUP_LINK: "Manage people any time under People in the admin view.",
} as const;
