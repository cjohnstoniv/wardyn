# UI sandboxes

`wardynd` can relay **one declared loopback port** inside a running sandbox — a code editor, a dev server — to an operator's browser. It rides the same exec lane the SSH gateway's `-L` forward already uses (`socat` over `Runner.ExecStream`): there is no pod-IP or container-IP dial, no `NetworkPolicy` change, and **no new network path out of the sandbox**. The bytes travel control plane → substrate exec → container.

- The gateway is off by default. It exists only when `WARDYN_UI_SANDBOX_LISTEN` is set — see [docs/ENV.md](ENV.md) for all three variables (`WARDYN_UI_SANDBOX_LISTEN`, `WARDYN_UI_SANDBOX_ADVERTISE`, `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE`). With it unset there is no listener and no new surface: the relay's cookie key is not even generated.
- It listens on a **second address**, and boot refuses one equal to `-listen` (or to `-ssh-listen`). That is a security control, not a deployment convenience: everything the relay serves is the sandbox's **own** HTML and JavaScript.
- The only thing keeping that code away from the console's session storage and admin actions is that it arrives on a different browser origin. See [Bounds](#bounds) for what that separation does and does not buy.
- **Not available on the desktop tier.** See [Deployment](#4-deployment). The [glossary](GLOSSARY.md) tells the UI sandbox gateway apart from the other gateways, proxies and brokers in and around Wardyn.

## The noVNC image, and what relaying a DESKTOP costs

- The desktop of a VM run, a window on your Mac and desktop sign-ins in a VM are in [macOS virtual machines](operations/macos-vms.md) and [Linux VM sandboxes](operations/linux-vm-sandboxes.md).
- `deploy/images/novnc/` ships a graphical desktop as a relayed app: `make agent-image-novnc`, declared as `"name": "novnc"`. It is built `FROM agent-base`, is about 565 MB larger on disk (`agent-vscode` adds about 228 MiB), and listens about 1 second into the 20 s `uiEnsureWaitSecs` budget.
- Both images are published with every release. Neither is wired into `WARDYN_AGENT_IMAGES` on the desktop tier; see [Deployment](#4-deployment).
- Both images start under gVisor (`--runtime=runsc`, on a daemon with `runsc` registered):

| Image | Under `--runtime=runsc` |
|---|---|
| `agent-vscode` (code-server, Node) | listening in ~1s |
| `agent-novnc` (Xvfb + openbox + xterm + x11vnc + websockify) | listening in ~1s; X socket present, all five processes up, `x11vnc` serving `RFB 003.008`, noVNC serving its page |

- `make test-e2e-ui-sandbox` runs on Docker only; there is no Kubernetes counterpart. The transport is covered on both substrates (`ExecStreamLoopbackRelay`).

### Three ceilings a graphical desktop raises that an editor does not

- **Nothing inside a relayed app is recorded below the `screen_actions` level.** That is true of code-server too,
  but an unrecorded *graphical desktop* is categorically more: every window,
  every app the user launches, on a tier whose pitch includes "the session is
  still recorded". The terminal recording covers the SHELL, not the relayed app.
- **The relayed app's JavaScript runs in the operator's own browser**, which
  Wardyn does not confine at all — outside `wardyn-proxy` and outside any egress
  policy. A desktop is a larger surface for that than an editor.
- **The relay cookie lasts 8 hours by default** (`WARDYN_UI_SANDBOX_SESSION_TTL`).
  Ownership, revocation and portal grant are re-checked per new connection and every 30 s on an open one (upgraded streams: at start).
  The role is the sign-in snapshot, bounded by it.

- These are properties of the relay, documented in [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md). A desktop makes each of them larger.

### Signing in to websites inside the desktop (0.10, off by default)

- A run whose `data_out` is `review` or `blocked` opens only its desktop; other web apps are refused.
- With `WARDYN_DESKTOP_SIGNINS=on`, the creator of a run that declares `novnc`
  can sign in to a website in a browser of their own inside the desktop. The
  agent is stopped meanwhile, and the person can share one site's login with it.
- `POST /api/v1/runs/{id}/desktop-signin` stops the agent and starts the
  person's display; it opens through this gateway as the reserved app
  `_signin`, offered only to the person who holds the sign-in.
- `POST .../desktop-signin/shares` with `{"site": "example.com"}` copies that
  site's cookies into the agent's browser profile (`wardyn-signin browser`,
  or any browser that reads `~/.wardyn/logins/<site>.json`, which is
  Playwright `storageState`).
- `POST .../desktop-signin/end` closes the display and resumes the agent. A
  sign-in ends by itself after 30 minutes.
  An end asked for right after a sign-in began can be refused while the sign-in is still starting, for up to 6 minutes; ask for it again.
- An end that cannot stop the display still closes it within about 5 seconds, while the end is retried.
- `deny_interactive` and `deny_ui_apps` refuse the begin and the share, and a
  refused begin leaves the agent running. End stays open.
- A run that declares a desktop under a profile with `deny_interactive` is created with a warning, in Review too: its desktop does not open while the profile denies interactive sessions.
- A limit set during a sign-in stops new entry. An open display stays until the
  sign-in ends, and the agent comes back at End or within 30 minutes. If the end cannot
  finish, Wardyn ends the run after 3 failed retries.
- The person's browser is a different uid in the same sandbox, not a
  sandbox of its own: [THREAT-MODEL §5.1a](../threatmodel/THREAT-MODEL.md)
  states what that holds and what it does not. After a share the agent holds
  that site's login, within its egress, until the run ends.
- The image is `agent-novnc-signin` (`deploy/images/novnc-signin/`,
  `make agent-image-novnc-signin`): `agent-novnc` plus the person's browser
  and display. With the setting on, dispatch runs every desktop run on it,
  whether or not a sign-in happens (about 670 MB compressed, against
  `agent-novnc`'s 400 MB); with it off the sign-in image is never pulled.
- This deployment's own Docker runner only. A run on a self-hosted runner, a
  pool or Kubernetes starts on `agent-novnc` with no sign-in lane, and a
  sign-in on it answers `desktop_signin_runner_unsupported`. The console has no
  button for a container desktop's sign-in; a VM run's desktop has one ([Sign-ins in the desktop](operations/linux-vm-sandboxes.md#sign-ins-in-the-desktop)).
- `make test-image-novnc-signin` is the sign-in image's own gate.

## The desktop's clipboard

- The relay filters a desktop's clipboard by the run's [`desktop`](POLICIES.md#desktop--desktopcontrols) rules:
  paste in allowed and copy out blocked unless the policy says otherwise.
- The desktop is the app declared as `"name": "novnc"`, and any app declared with `"kind": "desktop"` whatever its
  name. Every WebSocket of such an app is RFB or it closes. The relay follows the RFB stream inside it and drops a
  blocked `ClientCutText` or `ServerCutText`.
- Only those apps and the sign-in display (`_signin`) are filtered. A desktop declared under another name without the
  kind relays unfiltered, so declare the kind on it, or on the ceiling's entry for it (a policy under that ceiling
  keeps the kind).
- The shipped `novnc` launcher binds the port the policy declares (`WARDYN_UI_PORT`) and no other TCP port.
  x11vnc is reached through a unix socket, so a second app on 6080 or 5900 finds nothing there, unless something in the
  sandbox listens there.
- The declared port needs this server, which passes it, and this image's launcher, which binds it. An older launcher
  (0.12.0-rc.1's or earlier, or a derived image carrying its own) keeps serving 6080 and TCP 5900. This image under
  an 0.12.0-rc.1 server, which passes no port, serves 6080 but no TCP 5900.
- An SSH port forward to the desktop's declared port is outside the relay (it needs the SSH grant). A ceiling that blocks copy out should list its `ui_apps`:
  a policy under a ceiling with no list may declare any app.
- The desktop page comes from the sandbox, so these rules stop ordinary copy and paste; they are not a boundary against
  a run built to get data out.
- The server speaks first in RFB. Browser frames that arrive before the server's first frame are held, up to
  64 KiB and 5 seconds, then read in order. A desktop whose first frame is not an RFB version is closed, and a
  `ui.clipboard.transfer` `failure` row records `reason: not_rfb`.
- It fails closed: a browser frame that breaks the WebSocket protocol, a text frame, a WebSocket extension, a security
  type that encrypts the stream, or a message or encoding it cannot frame closes the socket. The gateway logs which
  one. The protocol check ends at the browser's close frame and does not read that frame's reason.
- On a recorded run, a desktop that offers more than one security type or an RFB version below 3.8 is closed too. A
  recording keeps up to 32 MiB of screen data. Later frames are left out, the session goes on, and the audit row says
  `truncated`. One with no frame to keep by then stops as a failure.
- It offers the desktop no WebSocket extension and narrows the browser's encodings to Raw, CopyRect, ZRLE and the
  pseudo-encodings it frames, so Tight is off on this path.
- Every other app's sockets relay unfiltered, as before.
- It filters the clipboard, not the screen: a person can still read what the desktop shows, and a page the
  sandbox serves can still show text.

## The desktop watermark

- It shows the viewer's email, or their principal, and the run id over the picture only: in the live desktop, a background watch and the recording replay.
- An admin can require it with `desktop_watermark.required` in site config (Settings → Desktop watermark). Otherwise each viewer may turn it on for one view; the choice is not stored.
- While it is required, `wardyn window` is refused: its window does not draw it. An open one closes.
- It deters a casual screen capture. It does not stop one: anyone who can see the screen can still photograph it.

## The desktop of a Linux VM run

- A `linux_vm` run's desktop is QEMU's VNC display, reached through the run's runner. Nothing inside the guest serves it.
- The viewer is Wardyn's own page (`desktop.html` from the console bundle) on the reserved app segment `__desktop`,
  `/r/<run>/__desktop/`. No `ui_apps` name can take it: an app name starts with a letter or digit.
- The desktop cookie lasts at most 1 hour, whatever `WARDYN_UI_SANDBOX_SESSION_TTL` allows. The shorter bound applies.
- **Close** (`POST /r/<run>/__desktop/__close`) ends the session for every copy of the cookie: it clears the cookie,
  cuts the open stream, and the gateway answers 403 to that cookie after.
- Close cuts a stream on the same replica at once, and one on another replica within 15 s.
- A Close holds across restarts and replicas, and open desktops survive a restart.
- While the database is unreachable, open desktops end and new opens are refused until it is back.
- The relay filters cut text on this display by the run's `desktop` rules, with the same `ui.clipboard.transfer` rows
  as the `novnc` app. No clipboard flows today: QEMU's VNC passes cut text only to a guest clipboard agent
  (`qemu-vdagent`), and the VM has none. The rules take effect once one exists.
- The filter is not a boundary against a run built to get data out: the run controls what its screen shows.

## The sandbox browser lockdown

- With `WARDYN_BROWSER_LOCKDOWN=on`, every container and Linux VM run carries a Chromium policy the agent cannot change: no extension but those the organisation allows. It binds every Chromium build in the sandbox that reads `/etc/chromium/policies` and is started the normal way, whoever starts it. It does not bind Google Chrome, Chrome for Testing or Firefox.
- The agent drives its browser through `wardyn-signin cdp --agent [--session ID]`, a socket only its uid can open, never a port.
- `wardyn-signin browser` takes only `--headless` and start URLs, in every deployment, and starts Chromium with a fixed environment.
- A browser the agent starts itself can still open a debugging port on the sandbox's own loopback. Nothing outside the sandbox reaches it except Wardyn's ticketed forwarders. An agent that can run its own code can start a browser that ignores the policy file, so the run's network policy stays the wall.
- A Linux VM guest refuses the policy when a directory above it is not root-owned or is writable by others. A Linux VM guest that allows unprivileged user namespaces lets a process mount over the policy directory in a namespace of its own. Set `user.max_user_namespaces=0` in the guest image to close that.
- Who is refused on each substrate: [`WARDYN_BROWSER_LOCKDOWN`](ENV.md#wardyn_browser_lockdown) and [`WARDYN_BROWSER_POLICY_FILE`](ENV.md#wardyn_browser_policy_file).

## Diagnosing a blocked request

- A relayed editor is the place developers most often meet the egress policy, and
  "it just fails" is the worst possible way to meet it.
- Every refusal from
  `wardyn-proxy` carries its reason in response headers — visible with
  `curl -sD- https://…` from inside the sandbox:

| Header | Values |
|---|---|
| `X-Wardyn-Egress` | `denied` (permanently blocked) or `approval-pending` (not yet allowed; the reason says if a person decides) |
| `X-Wardyn-Host` | the host the decision applies to |
| `X-Wardyn-Provider` | on a refusal for a model provider's address in a run whose providers map deployments: `name="<percent-encoded name>"`, the provider's name in Settings → Model providers; absent otherwise |
| `X-Wardyn-Egress-Reason` | which rule decided it |
| `X-Wardyn-Policy` | on a refusal the run's policy decided: `profile; name="<percent-encoded name>"` for a run launched under a governance profile, or `deployment` for the deployment's default |
| `X-Wardyn-Policy-Request` | where to ask for a change: the profile's (or the site's) request link, else `mailto:<email>`; absent when none is set |
| `X-Wardyn-Reason` | the fixed reason of an egress deny or a brokered error (see [A refusal an SDK reads](#a-refusal-an-sdk-reads)) |

- The **reason** matters because `denied` alone is ambiguous, and the right next
  action differs completely:

| Reason | What it means | What to do |
|---|---|---|
| `policy:default-deny` | the host is simply not on the allowlist | ask the operator to add it |
| `policy:denied` | it is on the **deny** list | it was refused on purpose; deny always wins |
| `approval:pending` | an approval is open, undecided | retry once a person decides |
| `approval:host-cap` | the run's approval table is full; nobody was asked | ask the operator to allow the host |
| `approval:refused` | the control plane would not raise it; nobody was asked | ask the operator |
| `approval:denied` | a human reviewed this host and said no | stop retrying |
| `approval:expired` | the host's approval expired, or was cancelled, before anyone decided it | retry: the next request asks again, and a person still has to approve it |
| `approval:stale` | the host was approved, but the control plane did not answer its re-check, two minutes or more after the last answered one | retry: the next request asks again, and a person has to approve it again |
| `policy:method` | the host is allowed, the HTTP method is not | |
| `policy:port` | the host is allowed on ports 80 and 443 only (the port rule) | ask the operator for an allowlist entry that names the port, `host:port` |
| `builtin:private-ip` | the target resolved to a private address | the SSRF guard; not policy-tunable |
| `builtin:resolve-failed` | the target's name could not be resolved | the proxy could not look the host up (resolver outage, no such name, no address); not policy-tunable — check the sandbox's DNS, not the allowlist |
| `builtin:tunnel-limit` | the run holds 1,024 open tunnels; a `503`, not `denied` | retry once one closes |
| `policy:evaluator-error` | the policy could not be evaluated | fail-closed; an operator problem, not yours |

- Those are the same static strings the decision log records, so nothing is
  disclosed here that the audit trail does not already hold.
- The two policy headers, and the attribution ("This run is governed by the profile
  "Team A". To request a change: …"): the JSON `attribution` field on the forward
  lane, a trailing sentence in the provider-shaped message on the SDK lanes.
- These come only with `policy:denied`,
  `policy:default-deny`, `policy:method`, `policy:port` and `approval:denied`, and with the git,
  PAT and Azure DevOps broker refusals the policy decides (a repository or host not
  granted, the branch namespace, the push content rules).
- A fault (`builtin:*`,
  `policy:evaluator-error`, an uninspectable push) names no policy.
- The line says
  "governed by", not "forbidden by": the proxy knows the run's governing profile,
  not which layer refused.
- It does not name the profile's owner.

> [!IMPORTANT]
> **Upgrade note.** Move the proxy image pin in the same step as wardynd, image
> first. From 0.8.6, wardynd writes `attribution` into the proxy's config for every
> run launched under a governance profile (with or without a contact) and for every
> run when the site sets `policy_help`.
>
> A 0.8.5 proxy refuses that key at startup
> (its config decode is strict), so the run fails to launch. On any deployment that
> assigns a governance profile, the proxy image must be the 0.8.6 image before
> wardynd is upgraded; if you pin `WARDYN_PROXY_IMAGE` or `k8s.proxyImage` by
> digest, move the pin with wardynd.

### A refusal an SDK reads

- On a brokered LLM route, or in a tunnel the proxy terminates (an LLM host,
  Bedrock, the AWS SSO portal), a refusal is the provider's own JSON error.
- Its message: `wardyn: <reason>: <destination> (<rule_source>) — <fix>`, then the
  masked cause. The destination is `host:port`, `model provider "<name>"` where the run's providers map deployments, or `the configured model gateway`; an address is never shown; `rule_source` matches the audit row. An audit refusal
  (`audit_record_too_large`, `audit_spool_unavailable`) reads
  `wardyn: <reason>: <sentence>`.
- On a run this server started, `audit_spool_unavailable` also answers a `503` with `Retry-After: 1` when Wardyn did not keep a request's record. This holds for an added credential, a method other than GET, HEAD or OPTIONS, an approval release, or a tunnel the proxy cannot read. Other rows stay best-effort.
- `X-Wardyn-Reason` carries the reason; so does the OpenAI `error.code`.
- Any other plain host whose upstream certificate the proxy does not trust stays a plain-text `502`, with `X-Wardyn-Reason: tls_untrusted`; other failed upstream legs carry no such header.
- A brokered route answers in its own vendor's shape; an AWS host in the AWS one.
  A tunnel to a gateway both vendors share answers in plain text.
  A POST, PUT or PATCH sent straight to that gateway (plain or through a tunnel)
  is `uninspected_channel` (channel `shared-gateway`), refused under fail-closed.

| Reason | Anthropic, OpenAI | AWS |
|---|---|---|
| `egress_denied` | 403 `permission_error` | 403 `AccessDeniedException` |
| `tls_untrusted` | 403 `permission_error` | 403 `AccessDeniedException` |
| `upstream_unreachable` | 502 `api_error` | 500 `InternalServerException` |
| `credential_unavailable` | 502 `api_error`; 404 with no credential | 401 `UnauthorizedException`; 404 `ResourceNotFoundException` with no credential |
| `upstream_error` | 502 `api_error` | 500 `InternalServerException` |
| `unsupported_path` | 400 `invalid_request_error` | 400 `ValidationException` |
| `llm_content_blocked` | 403 `permission_error` | 403 `AccessDeniedException` |
| `request_not_inspected` | 400 (unreadable body) or 502 (scan busy) | 400 or 502 |
| `upstream_protocol_mismatch` | 400 `invalid_request_error` | 400 `UpstreamProtocolMismatchException` |
| `audit_record_too_large` | 414 `invalid_request_error` | 414 `ValidationException` |
| `audit_spool_unavailable` | 503 `api_error` | 503 `ServiceUnavailableException` |
| `gateway_access_cut` | 403 `permission_error` | 403 `AccessDeniedException` |
| `gateway_component_cut` | 403 `permission_error` | 403 `AccessDeniedException` |
| `budget_exhausted` | 403 `permission_error` | 403 `AccessDeniedException` |
| `budget_rate_limited` | 429 `rate_limit_error`, with `Retry-After` | 429 `ThrottlingException` |

- `gateway_access_cut`: the portal that started the run was revoked with `cut_in_flight=true`, so the run's gateway calls stop for good. The cut lands within half the token lifetime while the control plane is reachable, and up to the token's expiry if it is not. Requests already forwarded and open streams run to completion. Start a new run.
- `gateway_component_cut`: a component the run carries was withdrawn from its owner, deleted, or pinned to a unit the run is not in, so the run's MCP servers get no gateway token. It holds until that changes; the proxy asks again on its own.
- `budget_exhausted`: the run has spent the model tokens its governance profile allows, or an earlier answer could not be counted (for example a stream cut before its usage arrived). Calls already sent finish; every later model call is refused. Start a new run.
- `budget_rate_limited`: the run is over the model calls per minute its governance profile allows. SDKs wait for `Retry-After` and retry.

## Extensions are not installable by default

- An in-editor extension install reaches Microsoft's marketplace CDNs, which are
  **not allowlisted by any shipped policy** — so it fails, with
  `X-Wardyn-Egress-Reason: policy:default-deny`.
- That is deliberate, and the fix is not to paste a CDN list into your policy:
  - the hostnames rotate, so an allowlist copied today silently stops matching, and you
    would be granting a broad content-delivery surface to reach a handful of
    packages.
- **Bake the extensions you need into the image instead** — it is
  auditable, reproducible, and survives a CDN change.
- `deploy/images/vscode/` is
  the reference.
- If you must allow it anyway, treat any host list as an **example rather than a
  supported set**, and expect to maintain it.

## 1. Declare the app

- A run's policy names the apps the gateway may relay —
  [`ui_apps`](POLICIES.md#ui_apps--uiapp), operator-authored, capped at 8:

```json
{
  "ui_apps": [
    { "name": "vscode", "port": 8080, "path": "/" }
  ]
}
```

- An app is a **name, a loopback port and a path — never a command string**, so a
  policy can never choose what runs inside the sandbox.
- The relay serves **only**
  a declared port; anything else is refused, and
  [`ssh -L`](SSH.md#4--l-port-forwarding) stays the escape hatch for an
  undeclared one. A macOS VM app can't use 5900-5909.
- Declaring an app grants nothing on its own: the gateway still
  has to be enabled, and every session still needs a ticket.

## 2. Ship a launcher in the image

- Wardyn starts a declared app by exec'ing a **convention path** inside the
  sandbox — `/usr/local/bin/wardyn-ui-<name>` — on demand, with no arguments and
  no tty.
- `deploy/images/vscode/` is the worked example: `code-server` on
  `127.0.0.1:8080` (`--auth none`, safe *because* nothing else can reach that
  port), built by `make agent-image-vscode` and registered like any other image:

```sh
export WARDYN_AGENT_IMAGES='{"vscode":"wardyn/agent-vscode:local"}'
```

- Your own image serves an app the same way — see
  [Image contract](#image-contract-byoi).

### Or start the app with the run (an application server)

- Instead of a launcher, an interactive run's startup command can serve the
  declared port, sent with `shape: application` (0.10, [run documents](sdk.md#run-documents)):

```json
{
  "shape": "application",
  "experience": "interactive",
  "startup": { "kind": "command", "command": "npm run dev -- --port 3000" },
  "policy_overlay": { "ui_apps": [{ "name": "web", "port": 3000 }] }
}
```

- It is an ordinary interactive run: the gates above, `deny_interactive` and `deny_ui_apps` all apply.
- Under `deny_ui_apps` the run is refused at create (`422 run_application_ui_apps_denied`), as preflight says too.
- The command starts once, after the workspace is prepared, in the run's terminal session (attach shows its output); it stops with the run and is not restarted if it exits. A revive starts it again.
- With no launcher, the gateway waits up to 20s for the port of a run whose startup is a command, before the 502 below. The wait counts from when the app is opened, so an open during a long workspace preparation can still show the error.
- A harness prompt seed gets the 502 at once.
- With `WARDYN_START_AFTER_READBACK=on`, the startup command waits in the sandbox until the run's proxy confirms its policy, then starts. This needs a Wardyn agent image from 0.11.0 or later; with an older image the run fails with a hint to rebuild it. On a VM the form is still failed before the machine is created.

## 3. Open an app

- A background task's UI apps cannot be opened (`409 run_background_only`), except an [inbound](#inbound-let-named-callers-reach-a-port) app. One more door opens: the built-in desktop of a background macOS VM run opens as a view-only watch for the person who started the run ([Watching a background run's desktop](operations/macos-vms.md#watching-a-background-runs-desktop)). A declared noVNC app, a terminal and the desktop's files stay refused.
- A script that asks `POST /runs/{id}/attach/ticket?purpose=ui` for a background run gets `409 run_background_only`. For the desktop of a background macOS VM run, call `POST /runs/{id}/desktop/watch-ticket` instead; the steps below are for a run that is not a background task.
- A screen can show what a background run keeps out of its logs, such as a secret in a GUI app or a document. The site switch `macos_vm.allow_background_watch` and the profile limit `deny_background_desktop_watch` turn watching off.
- Three calls:
  1. Mint a single-use attach ticket (the **same** ticket the browser terminal uses — there is no second ticket type); `?purpose=ui` skips the terminal session cap at the mint, since a UI session holds no terminal slot,
  2. **bind** it to the browser that will use it,
  3. then hand it to the enter endpoint on the UI origin —
     - as a `POST` form field (preferred: the ticket never lands in a URL, browser history, or a reverse-proxy access log) or, for compatibility, as a `GET` query string.

```sh
TICKET=$(curl -sf -X POST "$WARDYN_URL/api/v1/runs/$RUN_ID/attach/ticket?purpose=ui" \
  -H "Authorization: Bearer $WARDYN_ADMIN_TOKEN" | jq -r .ticket)

# Bind: what the console's own fetch sends. The binding cookie lands in the jar.
curl -sf -c jar -X POST "$UI_ORIGIN/__wardyn/bind" \
  -H "Sec-Fetch-Site: same-site" -H "Origin: $WARDYN_URL" --data-urlencode "ticket=$TICKET"

# Preferred: POST, form body — the ticket never appears in a URL.
curl -sf -b jar -X POST "$UI_ORIGIN/__wardyn/enter" \
  --data-urlencode "run=$RUN_ID" --data-urlencode app=vscode --data-urlencode "ticket=$TICKET"

# Compatibility: GET, query string (still needs the binding cookie).
curl -sf -b jar "$UI_ORIGIN/__wardyn/enter?run=$RUN_ID&app=vscode&ticket=$TICKET"
```

- `/healthz` publishes both forms: `ui_sandbox.enter_post_url` is the endpoint
  with **no query string at all** (`run`/`app`/`ticket` go in the
  `application/x-www-form-urlencoded` body instead), and
  `ui_sandbox.enter_url_template` is the `GET` form, with `{run}`, `{app}` and
  `{ticket}` placeholders; `ui_sandbox.bind_url` is the bind step.
- Read the
  origin from one of these rather than
  composing it — it is deliberately not the console's.
- A ticket in the query
  string on a `POST` is refused outright (no mixed mode): exactly one of the two
  forms is honored per request.
- Both forms run the **same** consume-then-re-check path: the ticket is consumed, then everything it cannot prove on its own is re-checked against freshly-loaded state —
  - the run's owner (or a super admin, on a run with no personal owner),
  - the governance profile the run was created under not carrying `deny_ui_apps` (a super admin is exempt; a later limit ends an open session at its next re-check),
  - the run still `RUNNING` with a sandbox,
  - and the app actually declared in the run's **effective** policy.
- Only then does it set the relay cookie — `wardyn_ui_sess`, `HttpOnly`,
  `SameSite=Lax`, `Path=/r/<run-id>/<app>/`, `WARDYN_UI_SANDBOX_SESSION_TTL`
  (default 8h) — and redirects to `/r/<run-id>/<app><path>` (`303` for `POST`,
  `302` for `GET`, so a `POST` redirect is never silently replayed as a `GET`).
- Every later request rides that cookie, and nothing else on this listener
  authenticates anything.
- **CSRF.** The ticket stops a page that does not hold a freshly-minted,
  still-valid ticket for THIS run from forging a session for someone ELSE's run:
  - it is single-use, ~30s-TTL, and bound to one run and one principal, mintable
    only through an already-authenticated call to
    `POST /runs/{id}/attach/ticket`.
- The ticket alone would not stop **login CSRF**:
  - a user minting a ticket for
    their OWN run and pushing a victim's browser through the enter hand-off, by a
    link or an auto-submitted form, onto a session for the attacker's app.
- The
  **browser binding** stops that.
- Before the enter, the console `POST`s the ticket
  to `/__wardyn/bind` on the UI origin with one credentialed fetch.
- The gateway answers with an `HttpOnly`, `SameSite=Strict`,
  `Path=/__wardyn/enter` cookie, `wardyn_ui_bind_<id>`, valid for 30 seconds,
  whose value is an HMAC of the ticket under the gateway's session key.
- Enter
  refuses a ticket that arrives without its binding cookie with the same `403`
  as a bad ticket and a `ui.authorize` / `denied` audit row
  (`reason: "ticket not bound to this browser"`), before the ticket is spent,
  and clears the binding it uses.
- The bind itself answers only the console:
  the browser must label the fetch `Sec-Fetch-Site: same-site` (an attacker's
  page is `cross-site`, a relayed app is `same-origin`).
- When
  `WARDYN_OIDC_REDIRECT_URL` is set (compose always sets it) its `Origin` must be
  the console's own origin (scheme and host) from that URL.
- A console URL on
  loopback also matches the other loopback names at the same scheme and port.
- So a compose console opened at `http://127.0.0.1:8080` binds against the default
  `http://localhost:8080/auth/callback`; another port is another process and is
  refused.
- A refused bind is audited as `ui.authorize` /
  `denied` with `reason` `bind_not_same_site` or `bind_origin_not_console` plus
  the `sec_fetch_site` and `origin` the browser sent, since the console itself can
  only report that the gateway did not accept it.
- The binding needs the console and the UI origin to be **the same site** (one
  registrable domain, one scheme), e.g. `wardyn.example.com` and
  `run-<id>.ui.example.com`, or `localhost:8080` and `localhost:8081`.
- A
  cross-site console cannot set a first-party cookie on the gateway at all, and
  **Open** then fails with the console's own error.
- `localhost` and `127.0.0.1`
  are different sites.
- **One session per app, per run.** The app is in the path and the cookie is
  scoped to it, so a run that declares several `ui_apps` can have them all open at
  once:
  - each tab holds its own session, and the gateway refuses one app's session
    on another app's path.
- The session also names the app in `ui.open`/`ui.close`,
  so the log says which app a human actually opened.

### From the console

- The run detail page's **UI apps** lane is the affordance for this flow: one row
  per declared app.
- An **Open** button mints the ticket, binds it
  (`ui_sandbox.bind_url`), then submits a hidden auto-submitted `POST` form
  (built from `ui_sandbox.enter_post_url`) that opens the app in a new tab; the
  ticket never touches this page's URL either.
- The console's CSP names the bind
  URL itself in `connect-src`, not the UI origin, so no other request to the
  gateway is allowed from the console page.
- Its states and strings are frozen in
  [design/ui-sandboxes-prompt.md](design/ui-sandboxes-prompt.md).
- The app is
  never embedded in the console page — an `<iframe>` on the console origin is
  precisely what the second listener exists to prevent.

## Inbound: let named callers reach a port

- A `ui_apps` entry marked `inbound` is a **service port**: the run's owner and the callers it names can reach it through this gateway on any run, a background run with no terminal included.
- People open it in a browser with a ticket. Machines call it with an inbound token.
- Everything else on this page still holds: the exec lane, only declared ports, the second origin, header hygiene, and the 8 relay connections per run.
- The protocol is HTTP/1.1 and WebSocket. There is no raw TCP.

### Declare it

```json
{
  "ui_apps": [
    { "name": "api", "port": 8080, "path": "/", "inbound": true,
      "callers": ["group:payments", "service:billing", "user:ana@example.com"] }
  ]
}
```

- `callers` is allowed only with `inbound`, holds at most 32 entries, and names each caller once.
- An entry is `user:<sub or email>`, `group:<name>` or `service:<name>`, already lower-case with no surrounding spaces.
  - A spelling that is not in that form is refused `400`, not folded.
  - `all` is not a caller: an inbound app is never open to every signed-in person.
  - Names are checked for shape only. A name nobody holds admits nobody.
- The owner is always a caller. A service identity's run is also open to its current sponsor.
- Callers are fixed when the run is created. To change them, start a new run.
- Path and port rules are unchanged, and there is no `protocol` field.

### Who can call it

| Caller | Credential | Admitted when |
|---|---|---|
| The run's owner, a person or a service identity | A browser session, or an inbound token | The owner rule, as for any UI app |
| A named person | A browser session from the app's ticket (below), or their own inbound token | `user:` matches their subject, or their email where sign-in vouches for emails; or `group:` matches a group of their sign-in |
| A named service identity | Its inbound token | `service:<name>` is the token's principal |
| Anyone else | None | Refused. No role, a super admin's included, reaches an inbound app |

- A group is matched against the groups stamped on the credential: a sign-in's, or the token's at its mint.
  - A member removed from the group keeps a browser session already open until `WARDYN_UI_SANDBOX_SESSION_TTL` ends it.

### Turn it on

- The gateway must be on (`WARDYN_UI_SANDBOX_LISTEN`). With it off there is no inbound.
- Declaring an inbound app needs the restricted `feature` value `inbound`: nobody may until an administrator allows it, and a `*` allow grants nobody. See [Capabilities](operations/capabilities.md#inbound).
  - The grant decides who may declare a port, not whom they may name. A granted person may name any person, group or service as a caller.
  - An administrator limits callers only in a ceiling, which drops a caller its app entry does not name.
- A profile's `deny_ui_apps` removes inbound apps with the rest, and refuses a live call to one.
- A profile's `deny_interactive` removes inbound apps at create, with a warning, and refuses a live call.
  - A port can serve a shell, so allowing it under a no-shell profile would make the wall advisory.
  - A run of shape `application` is refused `422` `run_application_ui_apps_denied` instead of stripped.
- A ceiling's `ui_apps` list narrows a request.
  - It keeps `inbound` only where its own entry is inbound, and cuts `callers` to the ones it names, with a warning.
  - An overlay keeps `inbound` only where both sides have it, and the callers both name.
  - Adding a caller, or making an app inbound, is widening: the governance check cannot treat it as narrowing.

### Open it in a browser

1. A named person, or the owner, mints a ticket: `POST /api/v1/runs/{id}/apps/{app}/ticket`, answering `{ticket, expires_in_seconds}`.
2. The ticket goes through the same bind and enter hand-off as [Open an app](#3-open-an-app).

- The ticket opens that one app and never a terminal.
- Anyone who is neither the owner nor a named caller, and a missing run or an app that is not inbound, all get the foreign-run `404 run_not_found`.
- A named caller who is not the owner needs host mode. Under one shared host the answer is `403` `inbound_needs_host_mode`, audited as `inbound.deny`, because another run's app could script the caller's own apps.
- The owner works in both modes. A run that is not `RUNNING` answers `409`.

### Call it with a token

- Mint an **inbound token** in the console: yourself with `POST /api/v1/me/tokens`, or for a service identity you sponsor with `POST /api/v1/me/service-identities/{name}/tokens`, sending `{"kind":"inbound"}`. See [API tokens](operations/api-tokens.md#inbound-tokens).
- A machine with a token from its own organization's identity provider can swap it for a service identity's inbound token instead: see [Inbound federation](operations/inbound-federation.md).
- A person mints their own inbound token in the console under Settings → Your API tokens: choose **Calling inbound ports** for Use. It is shown once.
- Send it as the one bearer this listener takes. `inbound_url_template` in `/healthz` under `ui_sandbox` gives the address, with `{run}` and `{app}` to fill in; `$UI` below is the part before `/r/`.

```sh
curl -H "Authorization: Bearer $INBOUND_TOKEN" "$UI/r/$RUN_ID/api/health"
```

| Answer | When |
|---|---|
| `401` `inbound_credential_invalid`, with `WWW-Authenticate: Bearer` | The bearer is not a live inbound token. An API, CLI, admin or portal token is refused the same way |
| `404` `inbound_not_found` | No such run, no such app, an app that is not inbound, or a holder who is neither the owner nor a caller |
| `429` `inbound_rate_limited`, `Retry-After: 1` | Past 50 requests a second, burst 100, either to the run's inbound apps together or from one caller over all runs; the `inbound.deny` row's `limit` says which. The owner's browser spends only the run's |
| `409` `ui_gateway_not_running` | The run is not running, is kept or has no sandbox |
| `503` `run_unreadable` | The run or its policy is unreadable |
| `403` `data_out_blocked` | The run's `data_out` is `review` or `blocked` and the app is not the desktop. Audited as `inbound.deny` `data_out` and `run.data_out.deny`, each under `auth.fail`'s bound |
| `503` `data_out_unreadable` | The run's `data_out` rule is unreadable. No row |
| `503` `runner_offline` | The runner holding the run is offline. Retry when it reconnects |
| `403` `ui_gateway_cross_site` | A cookie session request from another site, in host mode (see "What Wardyn checks" below) |

- The token never reaches the sandbox: `Authorization` is stripped like every other credential.
- Every request to any app has client-sent `X-Wardyn-*` headers removed.
- On an inbound app the relay adds `X-Wardyn-Caller`, the caller's principal, and `X-Wardyn-Caller-Email` when the credential carries one.
- Each call keeps the run alive and thaws a paused run, as any relayed request does.

### What Wardyn checks on every call

- **The token** is looked up, then checked for expiry and revocation, and for an owner who is a service identity, its live record and sponsor. The result is reused for 30 seconds per token, run and app.
- **A revoked, expired or suspended token** stops calling within that window. A WebSocket or other upgraded connection an inbound token opened is re-checked every 15 seconds (rc.8). It closes within 30 seconds of the last admitting check once the token no longer holds or the profile denies UI apps or interactive sessions.
- **A browser session** is re-checked as in [Bounds](#bounds), minus the owner rule for a named caller, and also refused when the run's profile now denies UI apps or interactive sessions.
- **Host mode** adds a cross-site check to every cookie session, inbound or not. A request must be same-origin, carry no fetch metadata, or be a top-level `GET` or `HEAD` navigation, and an `Origin` header must be the request's own.
- **Capacity** is shared: at most 8 relay connections per run, each a `socat` exec that is slower to open on Kubernetes or a remote runner. Inbound suits internal APIs and tools, not high-traffic services.
  - The 8 are shared by all the run's apps and all its callers. Callers holding them can make the owner's other apps on that run wait, or answer `503`.

### What is recorded

- `inbound.allow` for each request the gateway admits and `inbound.deny` for a refusal, with the caller, app, method, path (never the query), `via` (`session` or `token`) and the matched entry. See [`inbound.allow`](AUDIT-ACTIONS.md#sessions-ssh--ui-relay).
- Denials share the `auth.fail` rate bound, so a flood of refusals writes fewer rows than requests. A refused re-check of a session is its usual `ui.authorize` denial.
- A busy run writes up to 50 `inbound.allow` rows a second, in bursts of up to 100, so filter them when reading the run's trail.
  - One caller writes at most the same over all the runs they call.

### Preview URLs

A preview opens a port a run is already listening on, in its own browser tab, without a `ui_apps` entry. The gateway presents it as the app `__preview-<port>`.

- Previews are off until `features.preview_urls.enabled` is true in site config. They need the UI gateway (`WARDYN_UI_SANDBOX_LISTEN`); turning them on without it is refused `400` `site_config_invalid`.
- In the console, an administrator sets this under Settings, in Connections, on the Preview URLs card.
- `features.preview_urls.max_visibility` is the widest a preview can be: `private` (the default) or `org`. `org` needs host mode (`WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE`).
- Revoking a preview, lowering the ceiling or switching previews off ends its open connections within a minute. Lowering the ceiling or switching off also revokes every preview above it, each recorded as `preview.revoke`.

#### Create, open and revoke

- A console person the run's entry rule admits creates one with `PUT /api/v1/runs/{id}/previews/{port}`: the run's creator, or a super admin on a run no person owns. The body is `{"visibility": "private"|"org", "ttl_seconds": N}`.
  - An absent `visibility` is `private`. `ttl_seconds` runs from 3600 to 604800 and defaults to 86400.
  - The same call with the same visibility extends the preview. Another visibility revokes it and stores a new one.
- `GET /api/v1/runs/{id}/previews` lists the live previews and `DELETE /api/v1/runs/{id}/previews/{port}` revokes one. The run's creator and a security admin may call both, with previews on or off.
- `POST /api/v1/runs/{id}/previews/{port}/ticket` mints the single-use ticket that opens one, answering `{ticket, expires_in_seconds}`. It goes through the same bind and enter hand-off as [Open an app](#3-open-an-app), with the app `__preview-<port>`.
- In the console, the run page has a Preview URLs tile for the run's creator and for a security admin, once previews are on and while the run has not ended. Nobody else sees it, a service identity's sponsor included.
  - The creator lists, creates, opens and revokes. A security admin who is not the creator lists and revokes, and opens Organisation rows only.
  - A background run's tile says it has no web application gateway.
- An Organisation preview's Copy link is the console route `/previews/<run-id>/<port>`. It mints that ticket and enters in the same tab.

#### Who can open one

- A private preview admits whoever the run's entry rule admits at the ticket route: its creator. A role alone never admits anyone, a super admin included.
- An Organisation preview also admits any other person signed in to the console, a security admin included. The ticket records `caller` as `owner` or `preview:org` in `preview.open`.
- A person a preview does not admit, a preview that has ended and a missing run all get the foreign-run `404` `run_not_found` from the ticket route.
- A preview on the gateway's own address refuses a visitor it does not admit with `403` `not_authorized`, and one that has ended or been revoked with `403` `revoked`.

#### What a preview needs

- The port is from 1024 to 65535, other than 3128, which the run's proxy uses. A declared web app's port is opened as that app, not as a preview.
- The run is running and not kept, and is not a background task. Its profile does not set `deny_ui_apps` or `deny_interactive`. Setting either later ends its open streams within about a minute and refuses new requests; the URL may stay listed.
- The run's `data_out` rule allows content out. A rule that keeps content in refuses with `403` `preview_data_out`.
- The relay probes the port and never starts anything. A port with no listener answers `502` `preview_not_listening`, and a paused run answers `409` `preview_run_paused`.
- A support session's door never opens a preview. A helper who is a console person can still open an Organisation row as themselves.

#### Activity and recording

- Viewing a preview does not keep its run awake and does not wake a paused run. Work the run does to answer a request counts as the run's own activity.
- Content inside a preview is not recorded. Wardyn records that a preview was created, opened, denied and revoked (see [`preview.open`](AUDIT-ACTIONS.md)), never what was sent or shown.

#### Where the UI origin sits

- The console's own cookies carry no `Domain` attribute, so a preview's origin never receives them.
- A page on a sibling subdomain can still set a cookie for the parent domain, as for any relayed app. Keep nothing whose non-HttpOnly cookies matter on the registrable domain the UI origin shares, as described under [Bounds](#bounds).

## 4. Deployment

> [!NOTE]
> **Not available on the desktop tier.** The relay is built and tested, and `agent-vscode`/`agent-novnc` publish with every release (#141), but neither is wired into `WARDYN_AGENT_IMAGES` by default.
>
> They are opt-in — and a managed laptop has no repo and no build path anyway — `wardyn-desktop.sh` runs `--no-build` on purpose.
>
> So `deploy/desktop/wardyn.env*.example` ship `WARDYN_UI_SANDBOX_LISTEN` commented out rather than publishing a port with nothing pinned to serve it. This lane works on a **developer checkout** (`make agent-images`, then `make test-e2e-ui-sandbox`); see [docs/DESKTOP.md](DESKTOP.md) "Named gap: the browser lane" for the desktop-tier detail.
>
> The **one-line installer** ([`install.sh`](../install.sh)) is the same: it writes `WARDYN_UI_SANDBOX_PORT` but leaves the listener off, for the same reason.

| Set | To |
|---|---|
| `WARDYN_UI_SANDBOX_LISTEN` | the gateway's own address, e.g. `:8081` — never `WARDYN_LISTEN`'s |
| `WARDYN_UI_SANDBOX_ADVERTISE` | the externally-reachable base URL, e.g. `https://wardyn-ui.example.com` (advisory copy; unset falls back to the raw bind address and warns) |
| `WARDYN_UI_SANDBOX_SESSION_TTL` | how long a relay session stays usable, default `8h` — the relay's sibling of `WARDYN_SSH_ROLE_TTL`. Shortening it binds the cookies already in browsers |
| `WARDYN_UI_SANDBOX_STRIP_COOKIES` | optional inbound cookie policy: `allow:<names>` forwards only those cookies to the app, `deny:<names>` strips them (comma-separated, `prefix*` for a prefix). Unset forwards every cookie except `wardyn_*`. |
| | Set it when the relay's parent domain is shared with other applications — see "Header hygiene" below |
| `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` | per-run origin, e.g. `https://run-{run}.ui.example.com` — needs wildcard DNS and a wildcard certificate. |
| | **The documented default for a production deployment, and the recommendation for any install with more than one user**; leave unset only for a single-tenant/demo install willing to accept the shared-origin residual below. |
| | With SSO configured, boot is refused while it is unset unless `WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN=true` accepts the shared origin (chart: `uiSandbox.originTemplate` or `uiSandbox.acceptSharedOrigin`). Without SSO the chart warns instead, and `uiSandbox.ingress` renders its Ingress |
| | Put `{run}` in the first host label: the console's CSP turns that label into a wildcard |

- **One certificate.** The gateway serves TLS with the *same* `-tls-cert`/
  `-tls-key` as the console, so a distinct hostname needs a certificate that
  covers it too (host mode needs a wildcard).
- **Shared origin vs per-run origin.** Without the origin template every run's
  apps are served from one origin, separated only by the path-scoped cookie.
- Boot says so in a warning, `/healthz` publishes it as `ui_sandbox.host_mode`,
  and it is a published residual
  ([THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5).
- With the template set,
  each run gets its own browser origin and an enter served on any other host is
  refused.
- Kubernetes: `uiSandbox.enabled` in the Helm chart
  ([deploy/helm/wardyn/README.md](../deploy/helm/wardyn/README.md#ui-sandbox-gateway)).
- Compose: the loopback mapping (`WARDYN_UI_SANDBOX_PORT`, default `8081`) is
  always published, and the gateway stays off until `WARDYN_UI_SANDBOX_LISTEN` is
  also set — a mapped port with no listener behind it is inert.
- **Getting the vscode image onto a cluster is yours to do.** The release workflow
  publishes `ghcr.io/cjohnstoniv/agent-vscode`, but nothing wires it into
  `WARDYN_AGENT_IMAGES`; `make agent-image-vscode` builds it locally as
  `wardyn/agent-vscode:local`, and it is deliberately not part of `agent-images`
  (~+228 MiB over the base).
- On compose the local tag is enough. A cluster's nodes cannot see your
  daemon, so name the published ref, push your build to a registry the nodes
  can pull from, or run `kind load docker-image wardyn/agent-vscode:local`.
- Either way the ref reaches wardynd through `WARDYN_AGENT_IMAGES` — the
  agent-name → image-ref JSON map, e.g.
  `{"vscode":"registry.example.com/agent-vscode:0.6.0"}`.
- The chart carries it as an ordinary entry under `env` (`env.WARDYN_AGENT_IMAGES`;
  values render inline in the pod spec, which is fine for an image ref).
- There is no dedicated
  chart value for it, and none of this is `vscode`-specific:
  - it is the same path
    any Bring-Your-Own-Image agent takes, which is why the launcher contract below
    is the whole story about serving an app.

## Image contract (BYOI)

- The gateway runs three things **inside the sandbox**, by convention, never by
  reimplementing anything:

| Purpose | Binary | Invocation |
|---|---|---|
| Start the app | `/usr/local/bin/wardyn-ui-<name>` | no arguments, no tty, stdout/stderr discarded; must bind `127.0.0.1:<declared port>` within 20s |
| Probe + relay | `socat` | `socat -u /dev/null TCP:127.0.0.1:<port>` (probe), `socat - TCP:127.0.0.1:<port>` (relay) |
| Probe script | `sh` | one exec runs the whole probe-launch-poll cycle |

- Wardyn's own build images (`deploy/images/`) carry `sh` and `socat`; only the
  `vscode` and `novnc` variants ship a launcher. No generic one exists, because the
  app name and port are policy-authored per run, not fixed at wrap time.
- A **Bring-Your-Own-Image** run that declares an app its image cannot start gets a
  **clean 502 naming the path**, never a hang:

```
no UI launcher in this image: /usr/local/bin/wardyn-ui-vscode not found
```

- A launcher that runs but never opens the port gets its own 502 naming the port
  and the timeout.
- The full launcher contract (lifetime, `--help`, size delta) is
  in [deploy/images/README.md](../deploy/images/README.md#launcher-contract-byoi).

### Apps that write root-absolute URLs

- The gateway serves every app under `/r/<run-id>/<app>/`, in path mode and in host mode, and takes that prefix off before the request reaches the app.
- A page whose URLs are relative (`static/app.js`, `./socket.io/`) works unchanged.
- A root-absolute URL (`/static/app.js`, `/socket.io/`) leaves the prefix. That request reaches no app, and the session cookie, scoped to the prefix, is not sent. The page loads blank or unstyled.
- Host mode does not change this: a run's own origin still serves its apps under `/r/<run-id>/<app>/`.
- Every relayed request carries `X-Forwarded-Prefix`: the path the browser used up to the app's root, such as `/r/<run-id>/web`. In path mode it starts with `WARDYN_BASE_PATH` when that is set.
  - The gateway sets it. A value the browser or a front proxy sends is removed first, including one spelled with other punctuation (`X_Forwarded_Prefix`).
- A root-absolute app needs a prefix-aware base path. Either have the app read `X-Forwarded-Prefix` (many web frameworks do when told to trust their proxy), or start it with its base path set to `/r/$WARDYN_RUN_ID/<app>`.
  - That start-time form does not know `WARDYN_BASE_PATH`, so in path mode under a base path put that in front too.
- `Host` stays `localhost:<port>`, so build root-relative URLs from the prefix, not absolute URLs from the host.

## Recording

- **Nothing you do inside a relayed app is recorded, except a desktop's screen.** No keystrokes,
  no page content, no request or response bodies.
- At recording level `screen_actions`, the screen of a desktop app (`novnc`, or one of kind `desktop`) is recorded while someone watches it, unmasked.
- For any other app, the relay is an HTTP proxy over
  an exec, and none of the recording pipeline is on this path — no tmux session,
  no PTY recorder, no `internal/secretmask` masking, no asciicast upload.
- What is
  recorded is that a session *happened*, in the append-only audit log:

| Action | When | Data |
|---|---|---|
| `ui.authorize` | every enter — success and every denial | app, port; or the denial reason |
| `ui.start` | the launcher was run and the app came up | app, port, launcher path |
| `ui.open` | a relay connection opened | app, port |
| `ui.close` | that connection closed | app, port, `duration_sec` |
| `ui.clipboard.transfer` | a desktop clipboard transfer, relayed or dropped; or a desktop closed for not speaking RFB | app, direction, bytes (never the text, nor a digest of it); or app, reason |
| `ui.input.drop` | a view-only desktop's relay dropped the first key and the first pointer move on a desktop socket (once for each socket a viewer opens) | app, input (never the input itself) |

- These are deliberately **not** `session.attach`: there is no PTY and no holder,
  and a relay session must never appear in the run detail page's Recording tab as
  though a replay of it existed.
- If you need the content of a working session
  recorded, use the terminal — browser attach or `ssh`, both of which are
  recorded ([SSH.md](SSH.md#recording)).
- There is no "record my editor" mode, and
  the gap is published as a residual rather than implied away
  ([THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5).

## Bounds

- **Auth.** One mechanism on this listener: the ticket handoff, then the
  signed relay cookie. The one exception is an inbound token on an [inbound](#inbound-let-named-callers-reach-a-port) app.
  - It never falls through to the console's session cookie or
    the admin bearer token, because the caller on this origin may be
    sandbox-authored JavaScript.
  - Every cookie failure — absent, malformed, forged,
    expired — answers the same 403, so there is no oracle to probe.
- **Ticket.** Single-use, 30s TTL, run owner at mint
  (`POST /runs/{id}/attach/ticket`); a super admin gets one only for a run with
  no personal owner (an operator-owned service or local run), and is otherwise
  refused `403` `run_owner_only`.
  - The ticket carries the time it was admitted and the person's verified email.
  - So redemption is refused (`403`, the bad-ticket
    body, no cookie, a `ui.authorize` denial naming the person) when their sessions
    were revoked since, and a ticket written before 0.8.5 is refused outright.
  - A
    stale or already-redeemed ticket is a 403 with a `ui.authorize` denial in the
    log.
- **Only declared ports.** The port is captured from the effective policy when
  the ticket is redeemed and lives in the signed cookie, so no later request can
  name a different one.
  - The dial target is re-verified against the session on
    every connection.
  - The session is scoped to the ONE app whose ticket minted it —
    a second app on the same run is a second session at its own path, never a
    replacement for the first.
- **Bounded staleness, not a frozen bearer.** The cookie carries its own
  issued-at, so `WARDYN_UI_SANDBOX_SESSION_TTL` applies to sessions already in
  browsers — shortening it takes effect at once.
  - On top of that, the relay re-asserts the owner rule against the freshly-loaded run and consults the revoke cutoff `POST /sessions/revoke` stamps:
    - against the time the ticket was **admitted** (not redeemed), by `sub` or by email;
    - **on every new connection, and at least every 30 seconds on a reused one**.
  - Relay connections are pooled, so a busy tab can ride one warm connection for a long time and the request-path check is what bounds it.
  - An off-boarded or revoked human therefore stops being
    able to use the app within 30 seconds.
  - `WARDYN_UI_SANDBOX_SESSION_TTL` is the
    hard ceiling behind both.
- A session opened through a [portal](operations/api-tokens.md#delegated-run-management-portals)
  is bound to that portal's grant as well: redemption and every re-check ask
  whether the portal is still registered and the grant unexpired.
- The cookie's
  lifetime is capped at the grant's, so such a session lasts at most about ten
  minutes.
- Revoking the portal ends it within 30 seconds on a reused connection,
  at once on a new one, and an unreadable grant store fails closed (`503`).
- One thing that check does **not** catch, by design:
  - a **role demotion**. `role` is the cookie's login-time snapshot and is never
    re-derived, exactly as the console session's own role is not; the TTL is the
    bound on it, the same way `WARDYN_SSH_ROLE_TTL` bounds the SSH admin stamp.
- And a connection already established (a relayed WebSocket) keeps working until
  it closes, including after a portal revoke: killing the run is what ends an
  in-flight session, the same bound attach and [SSH](SSH.md#bounds) publish.
  - A WebSocket or other upgraded connection an inbound token opened is the exception (rc.8); see [its re-check](#what-wardyn-checks-on-every-call).
  - So is a support helper's: each new request is re-checked before it is relayed, and one already open, a WebSocket or a long response, is re-checked every 30 seconds and closed once the grant stops.
- **A support helper.** A super admin whose [support request](ENV.md#wardyn_support_sessions) the run's owner accepted with the web apps or desktop door ticked opens the run's apps, governed.
  - Web apps opens a declared app that is not a desktop. Desktop opens the `novnc` app and a Linux VM's desktop. A door the owner left unticked is `403` `support_door_not_granted` when the ticket is asked for. A ticket used after its grant ended, ran out or lost that door is `403` `ui_gateway_ticket_run_mismatch` at the enter.
  - An app of kind desktop under another name needs both doors.
  - It needs per-run hosts. On one shared host the ticket mint answers `403` `inbound_needs_host_mode`.
  - The profile's `deny_ui_apps` and `deny_interactive` and the run's `data_out` apply. The helper never has a super admin's exemption.
  - The cookie ends with the grant, and each re-check asks the grant again: a revoke or an expiry ends the session, and a grant that cannot be read fails closed (`503`).
  - The session's rows carry `support_grant` and `entry` `support`.
- Every refusal writes a
  `ui.authorize` / `denied` row naming the reason.
- **Header hygiene, both directions.** Cookies are not port-scoped, so a shared
  hostname would otherwise hand console cookies to sandbox code:
  - every forwarded
    request has **all `wardyn_*` cookies** (their `__Host-` and `__Secure-`
    spellings included), `Authorization`, `Proxy-Authorization`
    and any `?ticket` stripped, and every response has `Set-Cookie: wardyn_*`
    dropped (cookie tossing), on a `1xx` as well as the final response.
  - Every
    other cookie is forwarded by default.
  - If the relay host sits under a parent
    domain other applications share, the browser also sends their `Domain=`
    cookies here, and the `Cookie` header does not say which host set a cookie:
    - set `WARDYN_UI_SANDBOX_STRIP_COOKIES` to `allow:<the app's cookie names>` so
      only those reach the app, or to `deny:<names>` to strip known ones.
  - `allow:__Host-*` is the one choice the browser itself guarantees host-only: it
    refuses to store a `__Host-` cookie that carries `Domain=`, so no sibling can
    set one here.
  - The other direction needs no setting: a `Set-Cookie` from the app
    that carries a `Domain` attribute is always dropped, so the app's server cannot
    plant a cookie on sibling hosts.
  - One with no name is also dropped (a browser would
    send its value back verbatim, e.g. as a forged `wardyn_ui_sess`).
- **Service workers stay inside their app.** A relayed app may register a
  service worker, but never one that controls more than its own app.
  - The
    browser caps a worker's scope at its script's directory, which through the
    relay is always inside `/r/<run-id>/<app>/`, unless the script's response
    carries `Service-Worker-Allowed`.
  - The relay removes that header from every
    response, and on the worker-script fetch itself (the browser sends
    `Service-Worker: script`) sets it to the app's own prefix.
  - So an editor that
    registers its worker at its own root keeps working, while no app can register
    one at `/`, over the enter path, or over another run's or app's prefix.
  - A
    worker there would see every later request to the shared origin in path mode.
- **Both controls act on HTTP headers only.** The relayed page is the sandbox's
  own JavaScript on the relay origin: `document.cookie` can still set a
  `Domain=<parent>` cookie and read every non-HttpOnly cookie a sibling host set
  for the parent domain.
  - So the policy keeps only **HttpOnly** sibling cookies
    away from the app.
  - The real bound is the relay host's registrable domain, and
    because the enter binding needs the console and the relay on one site, that
    domain is the console's too.
  - Keep nothing else whose non-HttpOnly cookies matter
    on it.
  - The console's own cookies (`wardyn_session`, `wardyn_oidc_state`, `wardyn_oidc_nonce`, `wardyn_oidc_pkce`) carry the `__Host-` prefix when secure cookies are on, so a relayed page cannot plant a `Domain=` cookie of the same name.
    - Over plain HTTP a browser refuses every `__Host-` cookie, so the plain names are used and a relayed page can plant them: the login-CSRF gap (#1258) stays open there only.
  - Host mode keeps each run on a host
    of its own under that site.
  - Every `X-Forwarded-*` header, `Forwarded`, `X-Real-IP` and the caller-address and
    sign-in headers common ingresses add are removed (`uiStripIngressHeaders`): the sandbox has no business learning the operator's IP.
    - Names are compared ignoring punctuation and case, so `X_Forwarded_For` and `X.Forwarded.For` are removed too.
    - None is re-added except `X-Forwarded-Prefix`, which the relay sets to the app's own prefix ([Apps that write root-absolute URLs](#apps-that-write-root-absolute-urls)).
  - A front proxy that names the caller under any other header passes it to the app,
    so do not send such a header to the relay.
  - Every gateway response carries `Referrer-Policy: no-referrer` so the enter URL's
    ticket cannot leak to whatever the app links to.
- **Liveness.** Every new connection reloads the run: a stopped or killed run
  stops serving with a 409 naming its state, not a hang.
- **Resource bounds.** At most 8 concurrent relay connections per run — each one
  is a live `socat` exec in the sandbox, so this is the sibling of the SSH
  gateway's per-run channel cap.
  - And idle pooled connections are closed after
    90s, so a closed browser tab does not keep opening new ones.
- Closing a relay connection is not the same as ending the exec behind it, and
  the difference is a stated residual, not a bug we hid:
  - neither substrate offers
    "kill this exec", so all Wardyn can do is close the exec's streams.
- `socat`
  exits when it sees both halves end, and a `socat` whose app-side half is still
  held open by the relayed app can therefore outlive its relay connection and be
  reaped only when the sandbox stops.
- The connection cap bounds how many the
  relay can be *using* at once.
- It does not bound how many linger, so a very long
  editing session on an app with a generous keep-alive can leave a handful of
  idle `socat` processes in its own sandbox.
- [`scripts/run-e2e-ui-sandbox.sh`](../scripts/run-e2e-ui-sandbox.sh)
  asserts the bound this actually promises (20 relayed requests must not become
  20 execs), and prints what remains rather than claiming zero.
- **Idle auto-stop.** Relayed requests reset the run's idle clock (`TouchRun`,
  debounced 30s), exactly like an attach keepalive:
  - a human reading code in an editor is not idle and the reaper must not stop the run under them.
- **Shared origin.** In path mode (no origin template) every run's apps share one
  origin, separated by the path-scoped cookie.
  - That is a real residual, published
    in [THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5: one of a human's
    relayed apps can script another of that same human's apps.
  - The browser
    binding and the service-worker cap keep another user's app out of that origin
    in your browser, but host mode is the boundary the browser itself enforces.
  - Set `WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE` for any install with more than one
    user, wherever wildcard DNS is available. With SSO configured, wardynd refuses to start without it
    unless `WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN=true` accepts the shared origin.
  - An app's own `Origin` check is not a per-run barrier in path mode.
    - Every run's page carries the same `Origin` there.
    - So the app cannot tell one run's page from another's.

## Native clients (exploratory)

- This relay puts a sandbox's UI in a **browser**.
- Two questions follow it
  around: what about a native IDE, and what about a native desktop client?
- The IDE has a native answer today, and so does a Linux VM run's desktop. A
  desktop also runs in the browser (the last row below), and this section exists
  so no other native desktop client is mistaken for something that ships.
- **One native client in the table below is built: a Linux VM run's window**
  (`wardyn window <run>`, the "Built in 0.11" row). No other is built,
  scheduled, or tested, and [ROADMAP.md](../ROADMAP.md) lists no other native
  IDE or remote-desktop path.
- **What exists today: VS Code Remote-SSH**, over the SSH gateway, with one
  client setting ([SSH.md §5](SSH.md#5-vs-code-remote-ssh)).
- That is the whole
  native IDE story.
- It needs no relay, no `ui_apps` entry and no second listener —
  it is the SSH gateway doing what SSH does.
- **What a further native lane would have to solve.** Each candidate is listed
  with the work it implies, not with a plan:

| Candidate | What it would take | Where it stands |
|---|---|---|
| JetBrains Gateway | Gateway's normal flow has the **remote** host download a multi-gigabyte IDE backend; the sandbox's only egress is wardyn-proxy under the run's allowlist, so that download has nothing to reach | No Wardyn image carries an IDE backend, and no one has run the Gateway client against a sandbox to find out where it stops. The backend half of the gateway path is tested nightly (`ssh-editors-live`; see [SSH.md](SSH.md)) |
|  | the same problem `remote.SSH.localServerDownload` solves for VS Code, but with a much larger artifact and no equally simple client switch |  |
|  | A backend baked into an image, or pushed over the existing SSH transport, is the shape it would take |  |
| RDP (xrdp) | An X session plus `xrdp` inside the image, and a TCP path for the native client | Nothing built. No image runs `xrdp`, and the native client's audit/recording story is unwritten |
|  | That path may already exist: [`ssh -L`](SSH.md#4--l-port-forwarding) carries arbitrary **loopback** TCP into the sandbox, so this is plausibly an image question, not a server one |  |
|  | X11 forwarding is refused outright by the SSH gateway, so `-X` is not the route |  |
| Xpra | Same image problem, smaller: a rootless X server and per-app windows instead of a whole desktop, reached the same way (`-L`, or xpra's own ssh transport) | Nothing built |
| Linux VM window (RFB) | A viewer in the `wardyn` CLI that draws a Linux VM run's display on the computer its runner is on, over the runner's local socket. No new listener, and the browser desktop only watches while it is open | **Built in 0.11**: `wardyn window <run>`, off until `features.local_window.enabled` is on. Linux computers only, no clipboard, and not recorded, so a run recorded at Screen and actions refuses it ([more](operations/linux-vm-sandboxes.md#a-window-on-your-own-computer)) |
| Browser desktop (VNC/noVNC) | Not a native lane at all — noVNC on a declared loopback port is an **image variant on this relay**, with no server change. It was the cheapest of the four for that reason | **Built in 0.7**: `deploy/images/novnc/`, `make agent-image-novnc`, declared as `"name": "novnc"`. FROM `agent-base`, the same default the vscode image now uses — an X stack does not need a language runtime |
|  |  | Published with every release as `ghcr.io/cjohnstoniv/agent-novnc` ([Verify a release](VERIFY.md)). Measured: ~565 MB over the base, listening ~1s into the 20s budget |

- **Decision criteria.** Before any of these becomes work, all of the following
  have to hold — they are the same properties that made the browser relay
  shippable:

1. **The two lanes that exist cannot serve the demand.** Remote-SSH covers a
   remote-capable editor; the relay covers anything that speaks HTTP on
   loopback. A third lane needs a use those two genuinely fail.
2. **No new network path and no new listener.** It rides the exec lane or the
   SSH gateway's existing forward, exactly as everything here does — no
   pod-IP/container-IP dial, no `NetworkPolicy` delta, L0 intact.
3. **The recording sentence stays literally true.** Content inside a relayed
   or forwarded app is not recorded, except a desktop's screen ([Recording](#recording)).
   A new lane must
   get its own distinct audit actions and its own honest bound, never a quiet
   reuse of `session.attach` that would imply a replay exists.
4. **Image cost is opt-in and pinned.** Its own `make` target, out of the
   default image, with the size delta published the way
   [`deploy/images/README.md`](../deploy/images/README.md) publishes
   `vscode`'s.
5. **Client setup fits in one documented block.** One setting, like
   `remote.SSH.localServerDownload`. A lane that needs per-user hand-holding
   is a support burden, not a feature.
6. **BYOI fails closed and says why.** A missing binary produces a clean error
   naming the path, like `sftp-server`/`socat` do today
   ([Image contract](#image-contract-byoi)) — never a hang.

- Criterion 1 is the one that has not been met, which is why this is a section
  and not a milestone.

## Internals

- The gateway is [`internal/api/uigateway.go`](../internal/api/uigateway.go) plus [`execconn.go`](../internal/api/execconn.go) — one
  `httputil.ReverseProxy` whose `DialContext` returns an `execConn`, a `net.Conn`
  over a `runner.ExecSession`, so the standard library handles the WebSocket
  `101` upgrade code-server needs without a second protocol implementation.
- Policy validation is `validateUIApps` ([`internal/api/policy.go`](../internal/api/policy.go)), applied
  wherever a policy enters — stored, inline, or `WARDYN_DEFAULT_POLICY`.
- A run's
  declared apps are resolved from the `run.policy.resolve` audit envelope, not
  from `policy_id`:
  - an inline or default policy has no row to fetch, and
    resolving through the id would hand an inline-policy run the default policy's
    apps.
