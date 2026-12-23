<!-- Copyright 2025 The Wardyn Authors -->
<!-- SPDX-License-Identifier: Apache-2.0 -->

# Corporate-network adoption: findings, local fixes, and open gaps (post-0.4.1)

**Date:** 2026-07-20
**Assessed against:** `v0.4.1`
**Context:** bringing up the containerized stack on a locked-down corporate laptop — a
TLS-intercepting forward proxy, an artifact mirror that does not serve every public package, cloud
model access via SSO (not static keys), a self-hosted SCM over SSH, and a container runtime running
inside a Linux VM (Rancher Desktop / Lima on macOS).

Everything below is **environment-agnostic**: no company names, hostnames, IPs, org identifiers, or
repository names. Substitute your own for the placeholders (`CORP_PROXY_HOST:PORT`,
`ARTIFACT_MIRROR_URL`, `MODEL_ENDPOINT`, `SCM_HOST`).

> **Maintainer note.** Several claims below were re-tested against the code and on a native Linux
> host with all four confinement runtimes installed. Where the test disagreed with the report, the
> **verified** result is recorded — see the sandbox egress and the VM-backed `local_dir` mounts items in particular. That is not a criticism of the
> report; it is how the report got turned into correct fixes.

---

## Local changes (now upstreamed)

### The `make setup` UI-build retry must not reinstall — reuse `node_modules`

**Problem.** On a mirror that proxies public npm metadata but does not host every tarball, the
0.4.1 pnpm-404 fallback still failed. The retry ran the full `make ui`
(`pnpm install --frozen-lockfile && pnpm build`), and the *reinstall* re-triggers package
*postinstall* scripts. Those fetch platform-specific dependencies (this lockfile fans out
`@tailwindcss/oxide-*` and `@esbuild/*` per platform) that the mirror also does not carry — so the
fallback died even though `node_modules` was already fully populated and `pnpm build` alone succeeds.

**Fixed in `scripts/up.sh`.** The retry now rebuilds `ui/dist` from an existing `node_modules` when
one is present and matches the lockfile, and only falls back to a full `make ui` when it is absent or
stale. The guard compares `ui/pnpm-lock.yaml` against pnpm's own copy of the lockfile it installed
from (`ui/node_modules/.pnpm/lock.yaml`), so a drifted tree still reinstalls, and
`vite`'s `emptyOutDir` means the rebuild can never ship a stale bundle.

**Honest ceiling:** a *fresh clone* has no `node_modules`, so this does nothing for a true cold
start — it fixes the second and later `make setup`. The failure message now names the
platform-postinstall case and asks for the exact package + URL, because the underlying question
(does a warm `--frozen-lockfile` re-hit the mirror at all?) could not be reproduced off-site.

### Sandbox egress via a loopback-only host forward proxy

**Problem (the biggest one).** Some corporate connectivity clients expose their forward proxy on a
**loopback address only** (`127.0.0.1:PORT`). That is reachable from host processes but
**structurally unreachable from inside the container-runtime VM or any container** — their
`127.0.0.1` is their own. Verified consequences:

- Direct outbound TCP from any container fails (default bridge and per-run nets).
- The corp proxy's own routable IP is *also* unreachable from the VM.
- So `wardyn-proxy` has no usable upstream: an **approved** sandbox egress returned
  `200 Connection Established` and then **hung**. This blocked model calls, SCM, and the approve-path
  onboarding demos — on-corp and off, since the client forces all egress through its loopback proxy
  regardless of location.

**This part WAS a Wardyn bug.** The report generously called it "not a Wardyn bug." It was one:
`dialThroughUpstream` wrote the upstream `CONNECT` and then called `http.ReadResponse` **with no read
deadline**. An upstream that accepts TCP and never answers blocked forever, and because the MITM path
answers the agent's `200 Connection Established` *before* that dial, the operator saw an approved
request hang with nothing to act on. Fixed: the CONNECT handshake is now bounded, and the failure
surfaces as a normal dial error → the existing deny + 502. A regression test asserts a silent
upstream fails fast instead of hanging (it hangs, and fails, without the deadline).

**Also shipped:**
- **Detection.** Getting Started → Host proxy now **warns** when a detected proxy is bound to
  loopback, naming the symptom and the fix, instead of leaving it to be discovered at first launch.
  Visible in `wardyn setup status` too.
- **A relay.** `wardyn setup proxy-relay <listen-port> <proxy-port>` forwards a reachable port to the
  loopback-bound proxy, so the sandbox gets an address it can reach. Foreground, in Go (no Python
  dependency), and deliberately **not** auto-started or supervised — Wardyn owns no host daemons.
  It fails fast if nothing is listening on the target port.

```sh
wardyn setup proxy-relay --listen-addr <host-gateway> 18080 CORP_PROXY_PORT     # host, foreground
wardyn secret set upstream-proxy-url               # paste http://<host-gateway>:18080
wardyn site-config set corp-baseline.json        # reference the secret
```

`<host-gateway>` is the address your sandbox reaches the host on (e.g. the VM's gateway on
Rancher/Lima). The relay is unauthenticated and listens on `0.0.0.0` unless `--listen-addr` narrows it. Egress policy is still enforced by `wardyn-proxy` before anything reaches the relay.

### Persisting the corp wiring across `make reset` / `make reset-all`

Both reset paths delete the Postgres volume, and the upstream-proxy secret **and** the site-config
live only there — so a plain `reset && setup` returned with broken egress and no step in between
where the operator could notice.

- `wardyn site-config get|set` now exists, so the baseline is a file you can keep. It carries
  secret **names**, never values, so it is safe to store beside the repo.
- `make reset`'s and `make reset-all`'s manifests now say explicitly that the corporate baseline dies with the volume,
  and prints the capture command *before* asking for confirmation.
- Restore secrets with `wardyn secret set` (reads the value on stdin; never argv, never `.env`).

### Native agent-CLI install works offline from a host-staged binary — no change needed

Confirmed the `CLAUDE_INSTALL=native` path is the right escape hatch when public npm is blocked and
the mirror hasn't onboarded the agent package. On a fully air-gapped build, staging the checksummed
native binary on disk and building with the native flag avoids npm entirely. **This shipped feature
is correct**; recorded here only as a confirmation that it solves the corp case.

### wardynd's own outbound calls had no supported way to follow a corporate proxy

Distinct from the sandbox egress item above, which is the **sandbox's** egress hop. This is wardynd's own: OIDC discovery at
boot, the audit webhook sink, GitHub App token minting, AWS SSO token renewal, Entra sync. Two files in
the repo gave opposite instructions — one said the AWS SSO renewal call "honours the PROCESS proxy
environment... a deployment behind a corporate proxy needs this hop to follow it," and `docs/ENV.md`
said "**Never set** [`HTTP_PROXY`] as wardynd runtime env," for the correct reason that the standard
names are process-wide and would also silently reroute the Kubernetes client's own API access. Setting
them anyway is what this deployment did, and a wrong `NO_PROXY` there took the control plane down for
nine minutes.

**Fixed:** `WARDYN_DAEMON_PROXY_URL` / `WARDYN_DAEMON_NO_PROXY` — a knob scoped to exactly wardynd's own
outbound calls, applied to `http.DefaultTransport` only, with three hosts auto-bypassed
(`KUBERNETES_SERVICE_HOST`, the AWS SSO test-endpoint override host, and the OIDC internal-issuer host),
and boot refused on a malformed value. See `docs/OPERATIONS.md` "wardynd behind a corporate proxy" and
`docs/ENV.md`.

### "One dropped packet" was two attempts, and the grading was worse than the symptom

The field report's framing: a captured AWS SSO session's refresh token was retired by AWS
(`invalid_grant`) after what looked like a single dropped packet at 01:09, and the console kept
reporting that session `live` until the underlying OIDC client registration lapsed days later — while
every dispatch in between was silently refusing the person's Bedrock runs with no visible reason.

**Two separate things were wrong, and only one was about retries.** `createAWSSSOTokenWithRetry`
already retries once on any transient failure before giving up — the 01:09 incident was two attempts,
not one, and the failure audit only ever recorded the last error, which is what made it read as a
single dropped packet. The retry needed no changing; it needed to be LEGIBLE: the failure audit row now
carries `attempts` (1 or 2) and, on two failures, both errors joined together, so a reader can tell "one
network hiccup, retried and still failed" from "AWS said no twice."

**The grading bug was the real gap.** `awsSSOCredentialState` graded a session solely off
`blob.renewable(now)` — a refresh token being PRESENT, plus the client registration not having lapsed —
never off whether that specific refresh token had already been marked dead by an earlier renewal
attempt. A spent refresh token with a registration that does not expire for another 89 days read `live`
for those 89 days, while every dispatch that tried to use it hit `invalid_grant` immediately. Fixed:
grading now consults the same in-memory spent-marks map the refresher already maintains
(`ssoRefreshSpent`); a spent credential grades `expiring` (with a sign-in action) WHILE the access
token is still OUTSIDE its own renewal skew window (`needsRefresh(now) == false`), and `dead` the
moment it enters that window — inside the skew, dispatch itself would already refuse the run, so
grading anything but `dead` there would promise a launch that does not work. Never `live` on the
strength of a registration timestamp a spent token can no longer redeem. See `docs/AUDIT-ACTIONS.md`'s
`harness.credential.refresh` row and `CHANGELOG.md`.

### "A credential that lapses mid-run kills the run" — RESOLVED in 0.7.6, behind a switch

On the captured-AWS-SSO Bedrock lane the proxy now injects the session on the wire instead of writing
it into the sandbox, and a session that lapses mid-run HOLDS the sandbox's next credential exchange
while its owner signs in again, bounded by `WARDYN_CREDENTIAL_REAUTH_TIMEOUT`. The person is told in
the run's own cockpit, and the sign-in they were going to do anyway is what resumes the call.

**What the report asked for and 0.7.6 does not claim:** the agent is not *paused* — its tool call is
slow, and a client that gives up first still loses the turn. **What it does not do at all:** the other
Bedrock lane (the bearer token) has nothing Wardyn can hold on,
and create-time refusals are still refusals — Finding 3 gives those a door instead. See
`docs/OPERATIONS.md` "A run is holding for a sign-in" and `threatmodel/THREAT-MODEL.md` residual #46.

### Per-user AWS SSO behind a corporate proxy: the Phase B MITM path was undocumented, not unproxied

A private-endpoint Kubernetes estate reported every per-user Bedrock run hanging on its first model
call on 0.7.6/0.7.7 (`portal.sso.<region>` allowed by policy, then `builtin:dial-failed`, in a tight
loop) and read the pattern as the Phase B MITM lane refusing to honour `SiteConfig.upstream_proxy_url`
— the lane worked on 0.7.5, before Phase B replaced a blind CONNECT tunnel with terminate-and-re-originate.

**Investigated: it isn't.** `serveMITMRequest` resolves its dial target through the same
`egressTarget` / shared-transport path every other forward dial uses, so the re-origination already
traverses the configured upstream proxy — nothing operator-facing said so, which is what let this
join `WARDYN_DAEMON_PROXY_URL` and `upstream_proxy_no_proxy`'s own origin story as the third
report of one class of bug: a new outbound path that does not visibly inherit the operator's proxy
configuration. **Fixed:** `docs/OPERATIONS.md` now names the lane and states the sandbox/wardynd
proxy-scope invariant once; the corp-CA asymmetry the report's likely root cause traces to (sandbox
images bake `corp-ca.pem`, the proxy image does not unless staged at its own build) is recorded there
and in `docs/ENV.md`. See `docs/adoption/aws-sso-mitm-upstream-proxy.md` for the full report and the
maintainer's analysis of the remaining candidates — the proxy-pod logs that would confirm which one
were never in the operator's hands (Ask 2 of that report).

---

## Structural gaps

### Writable `local_dir` mounts under a VM-backed host *(re-scoped by testing)*

**Reported:** a `local_dir` workspace onboarded `writable: true` mounts `rw` at the Docker layer and
the agent *reads* it fine, but under CC2 (gVisor) writes were denied even on a `0777` host dir, with
the bind presented as owned by `nobody` (`dfltuid=4294967294`). CC1 (runc) worked.

**Verified on a native Linux host with all four runtimes** (identical `0777` host dir, agent uid
1000, `rw` bind):

| Confinement | Runtime | In-sandbox uid | Writable host mount? |
|---|---|---|---|
| CC1 (Fence) | runc | 1000 | **yes** |
| CC2 (Wall) | gVisor / runsc | 1000 | **yes** — did *not* reproduce |
| CC3 (Vault) | krun / libkrun | **0 (root)** | **yes** |
| CC3 (Vault) | Kata | 1000 | **yes** |

So **gVisor does not deny bind-mount writes as such**, and the repo's own live e2e already mounts
read-write at the strongest installed tier and passes. `4294967294` is the classic 9p/NFS **squash**
value, which points at the **macOS→VM file-sharing layer** (virtiofs / reverse-sshfs, as used by
Rancher Desktop and Lima) sitting *underneath* the runtime — not at gVisor itself.

**Shipped:** the Workspaces writable banner now names the VM-backed-host caveat, scoped to that case
rather than claiming "the Wall tier cannot write" — which would have been a *new* false statement of
exactly the kind the rest of this report is about. The agent entrypoint now also registers the
workspace as a git `safe.directory`, so a uid mismatch surfaces as itself rather than as git's
"detected dubious ownership".

**Still open:** the exact failing layer on a VM-backed macOS host. If you hit this, the useful
datapoint is `stat -c '%u %g' <workspace>` inside the sandbox under CC1 vs CC2 on the *same* mount.

### New Run wizard showed a false "no model access" warning — fixed

The Access step correctly disables the cloud-model radio (that transport is operator-configured and
applied automatically at dispatch, overriding the per-run api-key selection). But it still defaulted
to the api-key option and rendered a warning that the run "will 404" — telling an operator whose
model access demonstrably works, in red, that they had none, and pointing them at a secret list
holding no model key.

**Fixed:** the preflight now asks the *same* resolver dispatch uses, so an operator-configured cloud
transport reports model access as provisioned; and the Review banner defers to that verdict instead
of guessing locally. When the preflight is absent or still loading, the local guess still applies, so
a genuine gap is never hidden.

### Env-var secrets and git_pat approval shipped in v0.6; the SSH key grant is open

Each is confirmed real. The first two are now shipped (each widened what a credential or an approval
authorizes, so each landed with the bound that widening needs stated in the code and the threat
model, not just the feature). The third still needs a maintainer design call.

- **No grant delivers a secret as a sandbox environment variable.** The grant kinds are
  `github_token`, `cloud_sts`, `api_key`, `git_pat`, `ssh_key`. `git_pat` wires git's credential
  helper; `api_key` is proxy-injected; none places a secret in the sandbox env. So a PAT-authenticated
  CLI or REST tool (anything reading a `*_TOKEN` env var, or `curl` against a REST API) **cannot be
  brokered at all**. Workaround today: log in inside the sandbox terminal on an *interactive* run and
  paste the token on stdin — fine interactively, useless for autonomous runs.
  *Ask:* an `env_secret` grant kind (secret name → sandbox env var; resident, masked, run-scoped).
  **SHIPPED (v0.6).** `types.GrantEnvSecret`, scope `{"name":"MY_TOKEN","secret_name":"…"}`, resolved
  store→sandbox env at dispatch by `api.resolveEnvSecretGrants` — the note below was right, the
  precedent used is `resolveLLMInspectionSecrets` (same dispatch-time seam: no broker mint, no proxy
  route, no agent-image change), and masking is wired explicitly at that call site because it is not
  automatic. It is the weakest-bounded kind Wardyn has and says so everywhere it appears: resident for
  the whole run, no mint/TTL/JTI (the broker refuses the kind), nothing for the kill-switch to revoke.
  Bounded by: a `[A-Z_][A-Z0-9_]*`, non-`WARDYN_` variable name; reserved secret names refused at write
  and at the sink; no overwriting a platform-authored variable; `requires_approval` refused rather than
  silently ignored; and **admin-only unless `WARDYN_ALLOW_USER_ENV_SECRET`**. See
  `docs/POLICIES.md` and `threatmodel/THREAT-MODEL.md` §5.1a.

- **`git_pat` approval is single-use, so there is no "approve once per sandbox".** `git_pat`
  installs a *standing* credential helper that git invokes on *every* operation, but approval is
  single-use: with `requires_approval: true` a `pull` then a `push` in one sandbox raise **two**
  approvals (the second mint returns `ErrAlreadyMinted`); with `requires_approval: false` the helper
  auto-mints silently for the whole session. No middle ground, so any iterative git workflow forces
  the operator to choose between click-per-op and standing auto-issue of a real personal credential.
  *Ask:* a per-run credential **lease** — approve once, cache for the run's lifetime (or a TTL),
  reuse across git ops in that run, revoke at run end. A lease widens what one approval authorizes,
  so the audit event must say so explicitly.
  **SHIPPED (v0.6), opt-in per decision.** Approve with `decision_scope=run`
  (`wardyn approval approve <id> --scope run`) and `broker.leaseCoversRemint` lets that one decision re-mint
  the grant for the rest of the run; every other scope, and every legacy decision, stays single-use.
  "Revoke at run end" is real rather than aspirational: a leased re-mint still runs the whole mint
  transaction, so `runRevoked` kills it the moment the kill-switch cascade commits. The audit event
  does say so explicitly — `credential.mint` carries `lease: true` plus the raw `decision_scope`.
  **The comparison is RAW, never `ApprovalScope.Normalize()`d**, and that is the load-bearing detail:
  `Normalize()` maps the empty string to `run`, and every credential approval ever decided carries an
  empty `decision_scope`, so a normalized comparison would have converted every legacy approval in
  every deployment into a standing lease on upgrade.

- **The `ssh_key` grant is clone-only and doesn't fit a bind-mounted workspace.** *(As assessed against 0.4.1. In 0.10.0 the run's proxy holds the key and signs SSH sign-in requests; see the CHANGELOG entry on the `ssh_key` grant.)* The key is
  minted at *clone* time, used, then wiped (git has no SSH credential-helper seam, so it must be
  resident briefly). A `local_dir` workspace has no clone step, so the key is provisioned at startup
  and wiped before the agent runs interactive git — leaving SSH `pull`/`push` unauthenticated.
  Combined with the single-use `git_pat` approval: for a mounted checkout whose remote is SSH, **neither grant fits an interactive
  pull-then-push**; the operator must rewrite the remote to HTTPS or accept clone-only SSH.
  *Ask:* a session-scoped SSH agent (or a run-lifetime key file with the same wipe-on-run-end
  guarantee) so SSH remotes work for interactive git on a mounted workspace.

---

## Feature proposals — a Wardyn-owned confinement runtime

These came out of the `local_dir` mounts item above: on a laptop the achievable confinement tier is dictated by whatever container
runtime the user already has, and the common ones each fall short somewhere. The unifying idea is to
let Wardyn own (and optionally provision) its own confinement runtime, so the tier is a Wardyn
guarantee rather than a property of the host's pre-existing daemon.

### A working CC3 (microVM) path on macOS / Apple Silicon

**More of this is already shipped than the report assumed**, and the central unknown is now answered:

- `krun`/libkrun is **already a first-class CC3 runtime** in the runner, and the per-class runtime
  override (`{CC3: "..."}`) already exists and is documented. **No runner change is needed.**
- **The write path is proven** (table in the `local_dir` mounts item): a libkrun microVM writes to a bind mount, and its guest
  runs as **root**, confirming the driver's own note. That was the spike the report said must be
  proven rather than assumed — it is now proven, on Linux, where libkrun is the same runtime.

**Two blockers the report did not find**, both worth knowing before anyone invests in this:

1. **One driver = one Docker endpoint.** The orchestrator *can* hold multiple substrates, but boot
   constructs exactly one. So "CC1/CC2 on your existing runtime, CC3 on a separate krunkit daemon"
   does **not** work today — pointing CC3 at another daemon moves *every* run there.
2. **The compose deployment cannot do CC3 at all.** The runner hands `/dev/kvm` into each agent
   container and looks up the `kvm` group on **wardynd's own** filesystem; the compose service is
   granted no device and no supplementary group, so the microVM never boots. CC3 is host-mode-only
   on compose today.

**Remaining unknown (macOS-only):** whether `podman machine` on Apple Silicon exposes `/dev/kvm`
inside its guest. `scripts/test-podman.sh` already probes exactly what gates this (the `Runtimes`
map) — reuse it rather than writing a new probe.

### `make setup` provisioning Wardyn's own tier-2/3 runtime

**The premise needs correcting first.** The report describes `wardyn setup wall|vault` as printing
commands and "deliberately never installing anything." It already installs: under `--run` it
installs gVisor and Kata, and it already starts a VM on macOS. The promise that actually holds is
the narrower one written in the code — **wardynd (the daemon) is only ever *pointed at* the result**;
the CLI, under explicit operator consent, already provisions.

That makes the proposal a difference of degree rather than a new boundary crossing. **Recommendation:
adopt it, scoped to where the boundary already sits** — the CLI, under an explicit `--run` +
confirmation, running as the operator, never headless, with a documented uninstall. macOS currently
has no route to CC3 at all, which is the strongest argument for doing it.

---

## What was verified working end to end

- `make reset-all && make setup` → healthy stack, no manual `WARDYN_UI_STAGE`.
- Model access over cloud SSO via the read-only credential mount (SSO auto-refresh).
- Sandbox internet egress through a host relay — model endpoint and SCM host reachable from
  inside a run with a real HTTP round-trip, where it previously hung.
- A `local_dir` workspace mounts and the agent reads the full tree; a stored policy attaches via
  `policy_id` and injects the mount + grant.
- Confinement, approvals, and the deny-path onboarding demos.

The environment is demanding but not unusual for a large enterprise: intercepting proxy, partial
mirror, SSO-only cloud creds, SSH SCM, VM-backed runtime. Each gap above is something the next such
deployment will hit.
