/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// New Run canon strings for step 5, Tools and access, byte for byte from docs/design/new-run-canon.md.
// Lazy-only: imported by the New Run flow and never re-exported through copy.ts, whose barrel is in the eager
// entry chunk. new-run-copy.test.ts keeps this file and the doc equal in both directions.

export const NR_TOOLS = {
  TITLE: "What else does it need?",
  LEDE:
    "Everything your earlier choices bring is listed with the access it adds. Add the CLIs, MCP servers, APIs and secrets the run needs, then finish any setup. Wardyn adds each tool's hosts and credentials for you, and your organisation's policy still applies at review.",
  INCLUDED_TITLE: "Already included",
  INCLUDED_BODY:
    "Added by your harness, repositories and drives. Open one to see the hosts and credentials it brings.",
  HARNESS_SETUP_TITLE: "Harness setup",
  HARNESS_SETUP_BODY:
    "Choose each harness's model and how its tool calls are handled. MCP servers you add below can be turned on per harness.",
  ADD_TITLE: "Add tools and access",
  ADD_BODY:
    "Give the run tools that aren't covered by a harness, repository or drive. Each one brings its own hosts and credentials.",
  CUSTOM_COMPONENT: "Custom component",
  CATEGORY_ARIA: "Category",
  CATEGORY_ALL: "All",
  CATEGORY_CLI: "CLIs",
  CATEGORY_MCP: "MCP servers",
  CATEGORY_API: "APIs",
  CATEGORY_SECRET: "Secrets and hosts",
  ADDED_HEADING: "Added to this run",
  FROM_ORG: "From your organisation",
  CARD_ADD: "Add",
  CARD_REMOVE: "Remove",
  ROW_REMOVE: "Remove",
  FROM_HARNESS: "Harness",
  FROM_REPOSITORY: "Repository",
  FROM_DRIVE: "Drive",
  FROM_COMMAND: "Command",
  FROM_CLI: "CLI",
  FROM_MCP: "MCP server",
  FROM_API: "API",
  FROM_SECRET: "Secret",
  FROM_HOST: "Host",
  FROM_CUSTOM: "Custom",
  SUB_STARTS: "Starts with the run",
  SUB_AVAILABLE: "Available inside the sandbox",
  SUB_COMMAND: "Runs on its own; no harness",
  SUB_NO_CREDENTIAL: "No credential",
  SUB_SAVED: "Saved to your components",
  SUB_RUN_ONLY: "This run only",
  NOTE_COMMAND: "Package registry access comes from your organisation's default policy.",
  NOTE_NONE_NEEDED: "No network access or credentials needed.",
  /** pending W-35: the recommended text until the owner answers. */
  REPO_SUB: "Via Wardyn's git broker · this run's repositories only",
  STATUS_NEEDS_SETUP: "Needs setup",
  STATUS_READY: "Ready",
  STATUS_HELD: "Held for approval",
  DETAILS_FOR: (name: string | number) => `Details for ${name}`,
  DETAIL_NETWORK: "Network",
  DETAIL_CREDENTIAL: "Credential",
  DETAIL_APPROVAL: "Approval",
  DETAIL_MCP: "MCP",
  DETAIL_IMAGE: "Image",
  DETAIL_NOTE: "Note",
  DETAIL_NONE: "None",
  DETAIL_MCP_BODY: "Turn it on for a harness under Harness setup.",
  BRINGS_FOR: (name: string | number) => `What ${name} brings`,
  DETAIL_FILES: "Files and drives",
  DETAIL_OTHER: "Other",
  DETAIL_WHERE: "Where it runs",
  MORE: (n: string | number) => `+${n} more`,
  MCP_REMOTE: "Remote (HTTPS)",
  GITHUB_APP: "Wardyn GitHub App",
  GITHUB_REPOS: (repos: string | number) => `This run's repositories: ${repos}`,
  GITHUB_REPOS_LABEL: "This run's repositories:",
  KUBE_CREDENTIAL: (cluster: string | number) => `${cluster} service account`,
  KUBE_CREDENTIAL_NOTE:
    "Acts as the service account your organisation set for this cluster, not as you. The cluster's audit log names that account.",
  KUBE_NAMESPACES: (namespaces: string | number) => `Namespaces: ${namespaces}`,
  KUBE_READ_ONLY: "Read only",
  KUBE_READ_WRITE: "Read and write",
  KUBE_NO_EXEC: "No exec",
  KUBE_CLUSTER: "Cluster",
  KUBE_NAMESPACES_LABEL: "Namespaces",
  KUBE_ACCESS: "Access",
  KUBE_EXEC: "Exec",
  KUBE_READ_DETAIL: "Read only: get, list and watch.",
  KUBE_WRITE_DETAIL: "Read and write: also create, update, patch and delete.",
  KUBE_EXEC_DETAIL: "Exec, attach and port-forward aren't allowed.",
  /** pending W-34: the recommended text until the owner answers. */
  IMAGE_NO: "Not in this sandbox's image. The access still works if the tool is installed another way.",
  /** pending W-34: the recommended text until the owner answers. */
  IMAGE_UNKNOWN: "Wardyn can't tell whether this sandbox's image has it.",
  NO_HARNESSES:
    "No harnesses in this run. Add one on the Harnesses step if the sandbox should include an agent tool.",
  PROVIDER_LABEL: "Model provider",
  PROVIDER_CHOOSE: "Choose a model provider",
  PROVIDER_REQUIRED: "Required before launch.",
  PROVIDER_PROXY: "The proxy adds the provider's credential; the sandbox never holds it.",
  PROVIDER_SET: (name: string | number) => `Model provider set for ${name}.`,
  DEFAULT_LABEL: "When a tool has no rule",
  EFFECT_ALLOW: "Run it",
  EFFECT_HOLD: "Ask first",
  EFFECT_APPROVE_EACH: "Approve each call",
  EFFECT_DENY: "Block it",
  /** pending W-30: the recommended text until the owner answers. */
  DEFAULT_HELP_GATED: "Ask first holds the call until an admin approves it.",
  /** pending W-30: the recommended text until the owner answers. */
  DEFAULT_HELP_OPERATOR: "Ask first holds the call until you or another admin approves it.",
  /** pending W-30: the recommended text until the owner answers. */
  DEFAULT_HELP_ATTENDED: "Ask first: Claude Code asks you in the terminal before it runs the tool.",
  /** pending W-30: the recommended text until the owner answers. */
  PROFILE_REQUIRES: (profile: string | number) =>
    `${profile} requires Ask first or stricter for tools with no rule.`,
  /** pending W-32: the recommended text until the owner answers. */
  CODEX_NOTE:
    "Rules for Codex CLI's MCP tools are enforced by the proxy.",
  RULES_LABEL: "Tool rules",
  /** Lead wording 2026-10-17 (FUG-L771): read out on a policy's locked rule row, which shows a lock icon only. */
  ROW_LOCKED: "Set by your organisation's policy",
  ADD_RULE: "Add a tool rule",
  MCP_FOR_HARNESS: "MCP servers for this harness",
  MCP_FOLLOWS: "Calls to an MCP server follow this harness's tool rules, as mcp__<server>__<tool>.",
  MCP_NONE: "None added. Add an MCP server below and it appears here.",
  /** One MCP tool's rule that holds each call at the proxy for a person. */
  MCP_APPROVE_EACH: "Wardyn asks a person to approve each exact call before sending it.",
  /** pending W-44: the recommended text until the owner answers. */
  MCP_ASKS: "The harness asks before an MCP tool runs; Wardyn does not hold the call.",
  RULE_TITLE: (name: string | number) => `Add a tool rule for ${name}`,
  /** pending W-31: the recommended text until the owner answers. */
  RULE_INTRO:
    "Name one tool exactly, for example WebFetch or mcp__jira__create_issue. Rules for parts of a command are coming soon.",
  RULE_TOOL: "Tool",
  /** pending W-31: the recommended text until the owner answers. */
  RULE_PLACEHOLDER: "WebFetch",
  RULE_EFFECT: "What happens",
  RULE_CONFIRM: "Add rule",
  RULE_ADDED: "Rule added.",
  RULE_ERR_TOOL: "Enter a tool name.",
  RULE_ERR_DUPLICATE: "That tool already has a rule.",
  SECRET_CARD_TITLE: "Add a secret",
  SECRET_CARD_BODY:
    "Give the run one of your saved secrets as an environment variable, a file, or a header the proxy adds.",
  SECRET_CARD_BUTTON: "Add secret",
  HOST_CARD_TITLE: "Allow a host",
  HOST_CARD_BODY:
    "Let the run reach one more host with no credential. Your organisation's ceiling still applies.",
  HOST_CARD_BUTTON: "Allow host",
  MCP_CARD_TITLE: "Add an MCP server",
  MCP_CARD_BODY: "Connect a remote MCP server by URL. Its token stays with the proxy.",
  MCP_CARD_BUTTON: "Add MCP server",
  CLI_GITHUB_BODY: "Actions and the REST API with gh; issue and pull request lists aren't supported yet.",
  CARD_ADDED: (name: string | number) => `${name} added. Its hosts and credential are included.`,
  COMPONENT_ADDED: "Added to this run.",
  COMPONENT_ADDED_NAMED: (name: string | number) => `${name} added to this run.`,
  COMPONENT_REMOVED: "Removed.",
  ADD_TO_RUN: "Add to run",
  /** pending W-39: the recommended text until the owner answers. */
  SECRET_INTRO:
    "Choose one of your saved secrets and how the run receives it. Prefer a request header: no copy is placed in the sandbox.",
  SECRET_LABEL: "Secret",
  SECRET_HELP: "Values are stored encrypted and never shown again. Add new secrets in Settings.",
  /** Owner-approved 2026-10-17 (FR-0110): shown with the empty secret picker. */
  SECRET_NONE: "You have no saved secrets yet.",
  DELIVERY_LABEL: "Delivery",
  /** pending W-39: the recommended text until the owner answers. */
  DELIVERY_HEADER_OPTION: "Request header",
  /** pending W-39: the recommended text until the owner answers. */
  DELIVERY_ENV_OPTION: "Environment variable",
  /** pending W-39: the recommended text until the owner answers. */
  DELIVERY_FILE_OPTION: "File",
  /** pending W-39: the recommended text until the owner answers. */
  SECRET_HOST_LABEL: "Host",
  /** pending W-39: the recommended text until the owner answers. */
  SECRET_VARIABLE_LABEL: "Variable name",
  /** pending W-39: the recommended text until the owner answers. */
  SECRET_FILE_LABEL: "File name",
  /** pending W-39: the recommended text until the owner answers. */
  SECRET_FILE_PATH: (name: string | number) => `/run/wardyn/secrets/${name}`,
  SECRET_ERR_HOST: "Enter the host the proxy adds it for.",
  SECRET_ERR_VARIABLE: "Enter the variable name.",
  SECRET_ERR_FILE: "Enter the file name.",
  HOST_INTRO:
    "The run can reach this host with no credential. If your organisation's ceiling doesn't allow it, review shows why.",
  HOST_LABEL: "Host",
  HOST_PLACEHOLDER: "e.g. pypi.org or *.example.com",
  HOST_ERR: "Enter a host.",
  /** pending W-41: the recommended text until the owner answers. */
  MCP_INTRO:
    "A remote MCP server reached over HTTPS. If it needs a token, Wardyn adds it to each request; no copy is placed in the sandbox. Servers that need you to sign in are coming soon.",
  MCP_NAME: "Name",
  MCP_NAME_PLACEHOLDER: "e.g. Linear",
  MCP_URL: "Server URL",
  /** pending W-41: the recommended text until the owner answers. */
  MCP_URL_PLACEHOLDER: "https://mcp.example.com/mcp",
  MCP_TOKEN: "Token",
  MCP_NO_TOKEN: "No token",
  MCP_LOCAL_SOON: "Servers that start from a command are Coming soon.",
  /** Under the remote form while the deployment has the feature but the organisation's Local MCP servers setting is Off. */
  MCP_LOCAL_OFF: "Your organisation has turned off MCP servers that start from a command.",
  MCP_ERR_URL: "Enter the server URL.",
  /** Both switches on (features.local_mcp_servers). */
  MCP_CARD_BODY_LOCAL: "Connect a remote MCP server by URL, or start one in its own sandbox. A remote server's token stays with the proxy.",
  MCP_TAB_LOCAL: "Runs in a sandbox",
  MCP_WHERE_OWN: "Its own sandbox",
  MCP_WHERE_OWN_HINT: "Runs the server in a sandbox of its own, apart from the agent, with its own access.",
  MCP_LOCAL_NAME_PLACEHOLDER: "e.g. docs-search",
  MCP_COMMAND_HELP: "The command and its arguments, started in its own sandbox and spoken to over stdio. Pin the package version, for example @1.4.2.",
  MCP_ERR_COMMAND: "Enter the command.",
  MCP_ERR_PIN: "Pin the package version, for example @example/mcp-server@1.4.2.",
  /** The next two are the server's own sentences (internal/types validateLocal), minus the field path the error already sits on. */
  MCP_ERR_PROGRAM: (command: string) => `${JSON.stringify(command)} must be npx or the absolute path of a program in the image.`,
  MCP_ERR_NPX_FLAG: "npx takes only -y before the package here; name the package as its first argument.",
  MCP_HOSTS_PLACEHOLDER: "e.g. api.example.com",
  MCP_HOSTS_HELP: "The hosts the server reaches. Your organisation's ceiling still applies.",
  MCP_DELIVERY_NOTE: "A request header is added by this server's own proxy. An environment variable or a file is placed in this server's sandbox, never in the agent's.",
  MCP_PROXY_CHECKS: "Wardyn's proxy checks every call to this server's tools against your rules.",
  /** The chips of an MCP server that starts from a command, and of a remote one, beside its name. */
  MCP_OWN_CHIP: "Own sandbox",
  MCP_REMOTE_CHIP: "Remote",
  /** The policy picker of a server's own sandbox (Add an MCP server, the organisation's component editor). */
  MCP_POLICY_LEGEND: "Its sandbox's access",
  MCP_POLICY_SAME: "Same as the run",
  MCP_POLICY_SAME_HINT: "Reaches what the run reaches, plus the hosts you list for it. Those hosts are not added to the agent's access.",
  MCP_POLICY_NARROWER: "Narrower than the run",
  MCP_POLICY_NARROWER_HINT: "Reaches only the part of the run's access you pick.",
  MCP_POLICY_OWN: "Its own policy",
  MCP_POLICY_OWN_HINT: "Its own hosts and size, within your organisation's limits. It can reach a host the agent can't.",
  MCP_NARROW_HOSTS: "Hosts it can reach",
  MCP_NARROW_ANY: "Any host",
  MCP_NARROW_ANY_HINT: "Off: only the hosts checked above.",
  MCP_NARROW_WIDENS: "This would reach more than the run. Narrower can only remove access.",
  MCP_METHODS: "Methods",
  MCP_SIZE: "Size",
  MCP_CLAMP_HOST: (host: string) => `${host} is outside your organisation's limits and is removed.`,
  MCP_CLAMP_CPU: (cpu: string) => `Lowered to ${cpu} CPU, your limit.`,
  MCP_CLAMP_MEMORY: (mib: number) => `Lowered to ${mib} MiB, your limit.`,
  /** Review: a server's row in the Access group. */
  MCP_SUMMARY: (parts: readonly string[]) => parts.join(" \u00b7 "),
  // PROPOSED (the three declared-host strings below): the approved copy said "N more hosts" and "can reach", which the review cannot prove
  // (a capability refusal and a port-qualified deny are not in its data), so these say what the server declares. Pinned in mcp-own-sandbox-canon.md.
  MCP_SUMMARY_DECLARED: (n: number) => `${n} host${n === 1 ? "" : "s"} declared`,
  MCP_SUMMARY_RESOURCES: (cpu: string, mib: number) => `${cpu} CPU, ${mib} MiB`,
  MCP_DECLARES_HOSTS: (server: string, hosts: readonly string[]) =>
    `${server} declares ${hosts.join(", ")}, beyond this run's hosts.`,
  MCP_DECLARES_NONE: (server: string) => `${server} declares no host beyond this run's hosts.`,
  MCP_HOLDS_REFUSED: (server: string) => `Requests this run holds for a person to decide are refused in ${server}'s sandbox.`,
  MCP_NPX_REGISTRY: (server: string) =>
    `${server} starts with npx, and its own host list doesn't include the package registry.`,
  // PROPOSED: the registry is declared, and the run's policy refuses it.
  MCP_REGISTRY_REFUSED: (server: string) => `${server} declares the package registry, and this run's policy refuses it.`,
  MCP_CRED_HEADING: (server: string) => `For ${server}, held by its proxy`,
  /** The fix beside a refusal of a server's own sandbox (the served sentence stays the server's). */
  MCP_FIX_REMOVE: (server: string) => `Remove ${server}`,
  MCP_FIX_EDIT: (server: string) => `Edit ${server}`,
  MCP_FIX_RUNNER: "Choose another runner",
  MCP_FIX_MACHINE: "Choose another machine",
  MCP_FIX_REVIEW: "Review MCP servers",
  CODEX_NOTE_REMOTE:
    "Rules for Codex CLI's remote MCP tools are enforced by the proxy.",
  CC_INTRO:
    "Bundle the hosts and secrets one tool needs, so you can reuse it. Saved components appear under Add tools and access next time.",
  CC_NAME: "Name",
  CC_NAME_PLACEHOLDER: "e.g. Billing service API",
  CC_HOSTS: "Hosts",
  CC_HOSTS_PLACEHOLDER: "billing.acme.internal, api.stripe.com",
  CC_SECRET: "Secret",
  CC_SECRET_NONE: "None",
  CC_SECRET_HELP: "Delivered by the proxy as a header unless you choose otherwise when editing it.",
  CC_SAVE: "Save to my components",
  CC_ERR: "Enter a name and at least one host.",
  /** pending W-40: the recommended text until the owner answers. */
  CC_HEADER_HOST: "Header host",
  /** pending W-40: the recommended text until the owner answers. */
  CC_MORE_OPTIONS: "More options",
  TOTALS_ARIA: "What this run can reach",
  NETWORK_TITLE: "Network",
  CREDENTIALS_TITLE: "Credentials",
  NO_HOSTS: "No hosts.",
  NO_CREDENTIALS: "No credentials.",
  FROM_ROW: (name: string | number) => `from ${name}`,
  FOR_ROW: (name: string | number) => `for ${name}`,
  /** #2541: follows the provider name on the resident SSO access token, so it is not mistaken for the role credentials. */
  SSO_TOKEN: "sign-in token",
  /** #2541: a credential that outlives the run's end on its provider's clock, with no lifetime of our own to show. */
  EXPIRES_OWN: "Expires on its own schedule, not when the run ends.",
  NET_ALLOWED: "Allowed",
  NET_NEEDS_APPROVAL: "Needs approval",
  /** pending W-35: the recommended text until the owner answers. */
  NET_REQUESTED: "Requested",
  /** pending W-35: the recommended text until the owner answers. */
  NET_NOT_ALLOWED: "Not allowed",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_DENY_REVIEW_YOU:
    "Another host is refused the first time the run asks for it and raises a request, unless it is always blocked. Once you approve it, the run can try again.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_DENY_REVIEW_ADMIN:
    "Another host is refused the first time the run asks for it and raises a request, unless it is always blocked. Once an admin approves it, the run can try again.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_ALWAYS_DENY: "Anything else is refused and logged.",
  NET_POLICY_HELD_YOU: "Another host is held for your review the first time the run asks for it, unless it is always blocked.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_HELD_ADMIN: "Another host is held for an admin's review the first time the run asks for it, unless it is always blocked.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_TIMEOUT: (n: string | number) => `If nobody decides within ${n} seconds, it's refused.`,
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_ALLOW_ALL: "Any other public host is allowed, except ones your organisation blocks.",
  NET_POLICY_CEILING: "Your organisation's ceiling still narrows this list at review.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_CHECKED: "Checked against your organisation's limits just now.",
  /** pending W-36: the recommended text until the owner answers. */
  NET_POLICY_PROFILE: (profile: string | number) => `${profile}'s ceiling still narrows this list at review.`,
  /** pending W-36: the recommended text until the owner answers. */
  NET_DECIDER: "An admin decides each new host.",
  /** pending W-33: the recommended text until the owner answers. */
  CREDENTIALS_POLICY:
    "Short-lived credentials are issued when the run first needs them and renewed while it runs. 'Proxy only' means no copy is placed in the sandbox.",
  DELIVERY_PROXY: "Proxy only",
  DELIVERY_ENV: "In the sandbox as an environment variable",
  DELIVERY_FILE: "In the sandbox as a file",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_SHORT_LIVED: "In the sandbox, short-lived",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_GIT_BROKER: "Via Wardyn's git broker",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_GIT_HELPER: "Given to git when it asks",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_AZURE: "Proxy only · renewed every hour or so",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_GITHUB:
    "Proxy only · acts as your organisation's Wardyn GitHub App, limited to this run's repositories",
  /** pending W-33: the recommended text until the owner answers. */
  DELIVERY_AWS: (session: string | number) =>
    `Your AWS role credentials are issued into the sandbox for up to ${session} at a time. Wardyn renews them while the run lives and stops when it ends; ones already issued stay valid at AWS until they expire.`,
  SETUP_TITLE: "Setup still needed",
  SETUP_BODY: "Finish these here, or review now and they appear as blockers before launch.",
  SETUP_ALL_SET: "Nothing else to set up.",
  SETUP_DONE: "Done",
  SETUP_SIGN_IN: "Sign in",
  SETUP_CHOOSE: "Choose",
  SETUP_ADD: "Add",
  SETUP_CHOOSE_PROVIDER: (name: string | number) => `Choose a model provider for ${name}`,
  /** pending W-38: the recommended text until the owner answers. */
  SETUP_SIGN_IN_TO: (provider: string | number) => `Sign in to ${provider}`,
  /** pending W-54: a stored sign-in's door, the recommended text until the owner answers. */
  SETUP_SIGN_IN_AGAIN: "Sign in again",
  SIGN_IN_INTRO:
    "You'll sign in with your own account in a new window. Wardyn keeps a refresh grant and issues the run a short-lived credential when it starts. The sandbox never sees your sign-in.",
  SIGN_IN_CONFIRM: "Continue to sign in",
  SIGNED_IN: "Signed in. The credential is issued when the run starts.",
  TOKEN_INTRO:
    "Paste the token once. It's stored encrypted as one of your secrets, and the proxy adds it to requests, so the sandbox never holds it.",
  TOKEN_LABEL: "Token",
  TOKEN_CONFIRM: "Save token",
  TOKEN_SAVED: "Token saved.",
  NOT_CHECKED: "Not checked yet — too many checks this minute. Check again in a moment.",
  STICKY_ONE: "1 item still needs setup",
  STICKY_MANY: (n: string | number) => `${n} items still need setup`,
  STICKY_DONE: "Everything is set up",
  // What a screen reader hears for the footer count: the step's question, then the count.
  STICKY_SPOKEN: (words: string) => `What else does it need? ${words}`,
  REVIEW_RUN: "Review run",
} as const;
