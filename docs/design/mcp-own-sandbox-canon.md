# MCP servers in their own sandbox: copy canon

Every new or changed string of the console surfaces for an MCP server that starts from a command and runs in a sandbox of its own. The mock round froze the text; `ui/src/app/lib/mcp-own-sandbox-copy.test.ts` renders each key below from its copy module and compares it byte for byte. The refusal sentences (the server's own) are not here: they stay in `internal/api/reasons_mcp_sandbox.go`, and `review/mcp-refusal-canon.test.ts` pins them.

## Frozen strings

| Key | String |
|---|---|
| `COMPONENTS_ADMIN.LOCAL_MCP_LABEL` | Local MCP servers |
| `COMPONENTS_ADMIN.LOCAL_MCP_HINT` | Applies to MCP servers that start from a command. Remote (HTTPS) servers are not affected. |
| `COMPONENTS_ADMIN.LOCAL_MCP_OFF` | Off |
| `COMPONENTS_ADMIN.LOCAL_MCP_OFF_HINT` | People can't add an MCP server that starts from a command. |
| `COMPONENTS_ADMIN.LOCAL_MCP_ON` | On (default) |
| `COMPONENTS_ADMIN.LOCAL_MCP_ON_HINT` | Each one runs in a sandbox of its own, apart from the agent. |
| `NR_TOOLS.MCP_LOCAL_SOON` | Servers that start from a command are Coming soon. |
| `NR_TOOLS.MCP_LOCAL_OFF` | Your organisation has turned off MCP servers that start from a command. |
| `NR_TOOLS.MCP_CARD_BODY_LOCAL` | Connect a remote MCP server by URL, or start one in its own sandbox. A remote server's token stays with the proxy. |
| `NR_TOOLS.MCP_COMMAND_HELP` | The command and its arguments, started in its own sandbox and spoken to over stdio. Pin the package version, for example @1.4.2. |
| `NR_TOOLS.MCP_DELIVERY_NOTE` | A request header is added by this server's own proxy. An environment variable or a file is placed in this server's sandbox, never in the agent's. |
| `NR_TOOLS.MCP_PROXY_CHECKS` | Wardyn's proxy checks every call to this server's tools against your rules. |
| `NR_TOOLS.MCP_OWN_CHIP` | Own sandbox |
| `NR_TOOLS.MCP_REMOTE_CHIP` | Remote |
| `NR_TOOLS.MCP_POLICY_LEGEND` | Its sandbox's access |
| `NR_TOOLS.MCP_POLICY_SAME` | Same as the run |
| `NR_TOOLS.MCP_POLICY_SAME_HINT` | Reaches what the run reaches, plus the hosts you list for it. Those hosts are not added to the agent's access. |
| `NR_TOOLS.MCP_POLICY_NARROWER` | Narrower than the run |
| `NR_TOOLS.MCP_POLICY_NARROWER_HINT` | Reaches only the part of the run's access you pick. |
| `NR_TOOLS.MCP_POLICY_OWN` | Its own policy |
| `NR_TOOLS.MCP_POLICY_OWN_HINT` | Its own hosts and size, within your organisation's limits. It can reach a host the agent can't. |
| `NR_TOOLS.MCP_NARROW_HOSTS` | Hosts it can reach |
| `NR_TOOLS.MCP_NARROW_ANY` | Any host |
| `NR_TOOLS.MCP_NARROW_ANY_HINT` | Off: only the hosts checked above. |
| `NR_TOOLS.MCP_NARROW_WIDENS` | This would reach more than the run. Narrower can only remove access. |
| `NR_TOOLS.MCP_METHODS` | Methods |
| `NR_TOOLS.MCP_SIZE` | Size |
| `NR_TOOLS.MCP_CLAMP_HOST("api.other.example.com")` | api.other.example.com is outside your organisation's limits and is removed. |
| `NR_TOOLS.MCP_CLAMP_CPU("0.25")` | Lowered to 0.25 CPU, your limit. |
| `NR_TOOLS.MCP_CLAMP_MEMORY(256)` | Lowered to 256 MiB, your limit. |
| `NR_TOOLS.MCP_SUMMARY(own sandbox, narrower, 0.5 CPU 512 MiB)` | Own sandbox · Narrower than the run · 0.5 CPU, 512 MiB |
| `NR_TOOLS.MCP_HOLDS_REFUSED("docs-search")` | Requests this run holds for a person to decide are refused in docs-search's sandbox. |
| `NR_TOOLS.MCP_CRED_HEADING("docs-search")` | For docs-search, held by its proxy |
| `NR_TOOLS.MCP_FIX_REMOVE("docs-search")` | Remove docs-search |
| `NR_TOOLS.MCP_FIX_EDIT("docs-search")` | Edit docs-search |
| `NR_TOOLS.MCP_FIX_RUNNER` | Choose another runner |
| `NR_TOOLS.MCP_FIX_MACHINE` | Choose another machine |
| `NR_TOOLS.MCP_FIX_REVIEW` | Review MCP servers |
| `MCP_SERVERS.EYEBROW` | MCP servers |
| `MCP_SERVERS.COL_NAME` | Name |
| `MCP_SERVERS.COL_WHERE` | Where it runs |
| `MCP_SERVERS.COL_STATE` | State |
| `MCP_SERVERS.COL_ACCESS` | Access |
| `MCP_SERVERS.COL_HOSTS` | Hosts |
| `MCP_SERVERS.COL_CALLS` | Calls |
| `MCP_SERVERS.WHERE_OWN_SANDBOX` | Own sandbox |
| `MCP_SERVERS.WHERE_BESIDE_VM` | Own sandbox, beside the VM |
| `MCP_SERVERS.ACCESS_SAME` | Same as the run |
| `MCP_SERVERS.ACCESS_NARROWER` | Narrower than the run |
| `MCP_SERVERS.ACCESS_OWN` | Its own policy |
| `MCP_SERVERS.calls(12, 1, 0)` | 12 allowed · 1 refused · 0 waiting |
| `MCP_SERVERS.STOP` | Stop |
| `MCP_SERVERS.STATE_RESTARTING` | Restarting |
| `MCP_SERVERS.LINE_RESTART_LIMIT` | Stopped after 3 restarts in 10 minutes. |
| `MCP_SERVERS.LINE_FAILED` | This MCP server's sandbox is not running. |
| `MCP_SERVERS.restartLabel("docs-search")` | Restart docs-search |
| `MCP_SERVERS.stopLabel("docs-search")` | Stop docs-search |
| `MCP_CONFIRM.restartTitle("docs-search")` | Restart docs-search? |
| `MCP_CONFIRM.RESTART_DESCRIPTION` | Its sandbox starts again from the same settings. The server's session is lost. Tool calls to it fail until the agent's harness opens a new session. |
| `MCP_CONFIRM.stopTitle("docs-search")` | Stop docs-search? |
| `MCP_CONFIRM.stopDescription("docs-search")` | The agent's calls to docs-search are refused until it is restarted. |
| `MCP_POLICY.heading("docs-search")` | docs-search's sandbox |
| `MCP_POLICY.access("Same as the run")` | Access: Same as the run |
| `MCP_POLICY.hostsValue(2, ["github.com", "docs.example.com"])` | 2 hosts · github.com, docs.example.com |
| `MCP_POLICY.SIZE` | Size |
| `MCP_POLICY.NARROWED_HEADING` | What the final check narrowed |
| `MCP_POLICY.removedByOrg("api.example.com")` | Removed api.example.com: your organisation denies it. |
| `MCP_ROW.chip("docs-search")` | MCP: docs-search |
| `MCP_ROW.refusedDown("docs-search")` | Refused: docs-search's sandbox is not running. |
| `MCP_ROW.source("docs-search")` | from docs-search's sandbox |
| `MCP_CONTAINMENT.waitingToStop("docs-search")` | Waiting for docs-search's sandbox to stop. |
| `NR_TOOLS.MCP_NPX_REGISTRY("docs-search")` | docs-search starts with npx, and its own host list doesn't include the package registry. |

## Proposed strings

Not in the approved copy, or approved wording that changed meaning and waits for a new vote. Each is pinned here so it cannot change unseen; an owner decision on the wording replaces it.

| Key | String |
|---|---|
| `NR_TOOLS.MCP_SUMMARY(own sandbox, same, 2 hosts declared, 0.5 CPU 512 MiB)` | Own sandbox · Same as the run · 2 hosts declared · 0.5 CPU, 512 MiB |
| `NR_TOOLS.MCP_SUMMARY_DECLARED(1)` | 1 host declared |
| `NR_TOOLS.MCP_DECLARES_HOSTS("docs-search", ["docs.example.com"])` | docs-search declares docs.example.com, beyond this run's hosts. |
| `NR_TOOLS.MCP_DECLARES_NONE("docs-search")` | docs-search declares no host beyond this run's hosts. |
| `NR_TOOLS.MCP_REGISTRY_REFUSED("docs-search")` | docs-search declares the package registry, and this run's policy refuses it. |
