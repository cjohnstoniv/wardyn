# Wardyn agent images

- This directory contains the OCI image definitions for coding-agent sandboxes governed by Wardyn.
- Each subdirectory is one agent image, except `common/` (a shared shell library COPY'd into them).

## Image contract

- Every image that runs a real agent task MUST satisfy the invariants below.
- What actually enforces them:
  - [`internal/envbuild/builder.go`](../../internal/envbuild/builder.go)'s `requiredTools` plus a fail-closed per-run `agent-run --selftest` for wrapped/BYOI images ([`internal/api/runs_dispatch.go`](../../internal/api/runs_dispatch.go), `make test-e2e-byoi`)
  - and the live e2e suite for the images its task corpus actually launches — `claude-code` and `oracle` ([`test/e2e/live/live_test.go`](../../test/e2e/live/live_test.go));
  - `codex-cli`, `full`, and `aws-sso` rely on their own `--selftest` (full's is inherited from the claude-code base) plus manual runs, not a nightly launch.

- `oracle/` is the ONE deliberate exception: it is the e2e stand-in, never brokers git, and satisfies neither §4 nor §6 (its `--selftest` checks only `sh`, `curl`, `python3`).
- Its own Dockerfile header states the reduced contract it does keep.

### 1. No ENTRYPOINT

- The image must declare **no ENTRYPOINT**.
- The Wardyn drivers (docker and k8s) set only the container/pod *Cmd* at create time so the sandbox stays alive while the driver calls `Exec` to launch the agent process
  - for a NON-interactive run that Cmd is `sh -c "$AgentIdleScript"` (the MITM-CA install idle script, [`internal/runner/sandbox.go`](../../internal/runner/sandbox.go))
  - and for an INTERACTIVE run it is `agent-run --idle` (mode 3 below).
- Neither is literally `sleep infinity`; both share the same contract this section states.
- An ENTRYPOINT would wrap the driver-supplied Cmd (making it an argument to the entrypoint), and if that entrypoint exits it tears the sandbox down immediately.

### 2. `/usr/local/bin/agent-run "<task>"`

- Every image ships an executable shell script at this path.
- The driver (or an operator) calls it to run one task, in one of three modes:

```
agent-run "<task text>"   # mode 1: run one task; exit with the CLI's code
agent-run --selftest      # mode 2: verify binaries + env wiring; no API key needed
agent-run --idle          # mode 3: interactive runs only — see step 3
```

- `--selftest` is used by e2e validation to confirm the image contract before a live task is scheduled.

- **Mode 3, `--idle`, is REQUIRED, not optional.**
  - Both drivers ([`internal/ runner/docker/driver.go`](../../internal/runner/docker/driver.go), [`internal/runner/k8s/sandbox.go`](../../internal/runner/k8s/sandbox.go)) launch `agent-run --idle` as the ENTIRE main container/pod process for every INTERACTIVE run — never Exec'ing a task into it, unlike the non-interactive path in step 1.
  - It must therefore hold the process open (prepare the workspace, then idle/exec into a long-running process) rather than exit.
  - An image whose `agent-run` lacks this branch treats `--idle` as an unrecognized/missing task, exits immediately, and the run strands RUNNING with a dead main process and no attach target.
  - [`deploy/images/oracle/agent-run`](oracle/agent-run) is the minimal reference implementation of this branch (idle only — it skips the workspace prep the real harness images perform, since oracle brokers neither git nor a model).
  - agent-base's own `agent-run` ([`common/agent-run-stub`](common/agent-run-stub)) implements this branch with the full workspace prep and no agent, so images layered on agent-base without their own `agent-run` (agent-vscode, agent-novnc) inherit a working `--idle`.

- **Revive after a reboot (Docker).**
  - When a run lost to a reboot is revived, the control plane starts its kept container again, which re-runs `agent-run --idle` over the files the run left.
  - An image that calls `booted_before` ([`common/agent-run-lib.sh`](common/agent-run-lib.sh)) at the top of `--idle` takes a `--revive` branch instead: the same prep, and the run's seed is never started again.
  - In an agent-start run, Claude Code resumes a stopped pause's conversation (`claude --resume <id>`), else continues (`claude --continue`); codex-cli resumes (`codex resume <id>`) or starts fresh.
  - An image without it re-runs `--idle` as on the first boot, so a seeded run starts its seed over.

- An image's `agent-run` calls `layer_agent_config` ([`common/agent-run-lib.sh`](common/agent-run-lib.sh)) after `resolve_workdir`. It runs `wardyn-agent-config`, which installs the agent config of the drives named in `WARDYN_AGENT_CONFIG_DIRS` under what the image and the repository provide. An image without the binary says so and runs without it.

- The `aws-sso` and `oracle` images run no coding agent, so their `agent-run` never calls `layer_agent_config`.

- When the control plane sets `WARDYN_TASK_MODE=exec` (BYOA/CI lane — see [`docs/CI.md`](../../docs/CI.md)), `agent-run` runs the task as a plain shell command (`/bin/sh -c "<task>"`) instead of the agent harness: same MITM-CA/clone/ brokered-credential wiring, no model call. A login shell would reset `PATH`, so it is never used.
- The selftest relaxes accordingly (the harness binary becomes optional; `git` gates only when repo wiring is present).

### 3. `/usr/local/bin/wardyn-rec`

- The session recorder binary, built from `cmd/wardyn-rec`.
- It wraps the agent process and records the PTY session via `asciinema` (GPL subprocess, never linked) or falls back to a plain `.log` file when asciinema is absent.
- The docker driver calls `wardyn-rec` (via `Exec`) instead of calling `agent-run` directly when recording is enabled (`Config.Record`, opt-in on that substrate).

> [!IMPORTANT]
> **On the Kubernetes runner substrate (`internal/runner/k8s`, `-tags k8s`) this binary is NOT optional.**
> - That substrate always advertises `SessionRecording:true` with no opt-out, so `Exec` unconditionally wraps every launch with `wardyn-rec` (`exec.go`'s `recordCmd`) — an image without it fails every `Exec` closed (the ephemeral container can't start: `wardyn-rec` does not resolve).
> - This is deliberate fail-closed behavior, not a bug: a driver that claims `SessionRecording:true` must actually deliver it, never silently downgrade to unrecorded.
> - On that substrate the exec's stdout is the container's log, not a terminal. The driver sets `WARDYN_REC_STDOUT=1`, and `wardyn-rec` writes `wardyn-rec: terminal output follows` and then the recorded terminal output there: that is the run's command output. An image whose `wardyn-rec` predates this keeps no command output on a recorded run.
> - The k8s conformance suite's own agent image ([`deploy/kind/Dockerfile.conformance-agent`](../kind/Dockerfile.conformance-agent)) exists specifically to carry a real `wardyn-rec` so this path is exercised for real.

### 4. `/usr/local/bin/wardyn-git-helper`

- The Git credential helper binary, built from `cmd/wardyn-git-helper`.
- It speaks the [Git credential protocol][cred-proto] and obtains tokens by calling `POST /wardyn/v1/credentials/mint` on the proxy (see credential flow below).
- The system `gitconfig` wires it GLOBALLY (all hosts, not just GitHub) — see §6.

### 5. USER agent (uid 1000), owning `work` and `drive`

- The image creates user `agent` with uid 1000, home `/home/agent`, workspace `/home/agent/work`, and `/home/agent/drive`.
- All agent activity runs as this user, and **both directories must exist in the image, owned by `agent`** — the same `RUN` that creates them chowns them.

- `/home/agent/drive` is the reserved mount point for a **user drive** (`runner.DriveTarget`), and it must exist even though most runs mount nothing there.
- Docker's copy-up gives a fresh named volume the uid/gid of the image directory it is mounted over.
- With no directory in the image the daemon creates a **root-owned** one at mount time, so a `docker_volume` drive an admin allocated *writable* is EACCES for uid 1000 the first time it is used.
- wardynd cannot repair that at run time — fixing it would mean chowning volume state, which the control plane must never do.
- `cmd/wardynd`'s `TestAgentImagesPreCreateDriveDir` holds every image here to this, tracing `FROM wardyn/agent-…` chains so a derived image inherits rather than repeats it.

**Managed files depend on this user and on `/etc`, on Docker.**

- A run can carry a managed file: an operator-authored file the agent must not modify, placed in `/etc/claude-code` (where Claude Code reads its managed settings).
- On the Docker substrate the workload runs as the image's `USER` over the image's own `/etc`, and an agent that is root, or that can write `/etc`, can rename `/etc/claude-code` aside and put its own file there.
- So Docker refuses such a run unless:
  - the image's `USER` resolves to a **non-root uid**: a number, or a name the image's own `/etc/passwd` maps to one (no `USER` at all means root); and
  - `/etc` is a **directory owned by root and not writable by group or others**.
- Kubernetes has neither requirement: it runs the agent as uid 1000 whatever the image says, and mounts `/etc/claude-code` read-only.
- The two substrates also differ on an image that already ships `/etc/claude-code`: Kubernetes mounts over it, and Docker refuses the run rather than deliver into a directory it did not create.

### 6. System gitconfig

Set during the image build, verbatim:

```dockerfile
RUN git config --system credential.helper \
        '/usr/local/bin/wardyn-git-helper --secret-file /home/agent/.wardyn/git-helper.secret'
```

Two details are load-bearing, and copying a shortened form silently drops them:

- **No host scoping.**
  - The helper is wired for ALL hosts, not just `https://github.com`, because grants may name any host (`WARDYN_GIT_PAT_GRANTS`).
  - A host with no matching grant is safe: the helper emits nothing and git falls through to its normal behavior.
- **`--secret-file`.**
  - The per-run caller-auth gate.
  - `agent-run` provisions a 0400 secret at task time and the helper mints only when the caller presents it, raising the bar from "any in-sandbox process" to "code running as the agent uid".
  - Interactive (`--idle`) runs provision it too, so an attach shell (not a descendant of `agent-run`) gets no credential.
  - Only a run that bypasses `agent-run` falls back to run-token-only auth — a bound the helper's own doc states.
  - The config lives in the ROOT-owned system gitconfig precisely so the agent cannot rewrite the path.

- `--system` (not `--global`) also means every `git` invocation in the sandbox is covered with no per-user configuration.
- `agent-run --selftest` reports what it finds (`agent-run-lib.sh`'s `selftest_report_repo_and_git`)
  - and fails the selftest closed when a git grant is present but no credential helper is wired,
  - so a BYOI-wrapped base that never ran this `RUN git config --system …` line
  - (the wrap COPYs the `wardyn-git-helper` binary onto PATH but does not itself wire the system gitconfig — the prebuilt `base`, `claude-code`, `codex-cli` and `aws-sso` images bake this `RUN` line in, and `full` inherits it from `claude-code`)
  - surfaces as an honest selftest FAIL instead of a silent no-op the first time the agent tries to clone a private repo.

### SSH relay binaries (`claude-code`, `codex-cli`)

- Not (yet) part of the numbered contract above
- `oracle` and `aws-sso` do not carry them; `full`, built from `claude-code`, inherits them
- but both user-facing agent images ship two binaries the SSH gateway ([docs/SSH.md](../../docs/SSH.md)'s "Image contract (BYOI)") execs **inside the sandbox**, by convention, never by reimplementing their protocols:

| Feature | Binary | Path | Invocation | apt package |
|---|---|---|---|---|
| sftp subsystem | sftp-server | `/usr/lib/openssh/sftp-server` | `sftp-server -e` | `openssh-sftp-server` |
| `-L` port forwarding | socat | `/usr/bin/socat` | `socat - TCP:127.0.0.1:<port>` | `socat` |

- A BYOI run on an image missing either gets a clean channel error naming the missing binary the moment that specific feature (sftp/`-L`) is used — never a hang — per [docs/SSH.md](../../docs/SSH.md).
- The interactive shell is unaffected either way.

- `claude-code` already ships `tmux` + `openssh-client` (the interactive attach shell and the SSH-clone lane, §5/§6 above) — only the two binaries above are new there.
- `codex-cli` had neither `tmux` nor an SSH client before
  - it now gains `tmux` (the same attach-shell fallback chain as every other image) and the same two SSH-gateway binaries,
  - but deliberately **not** `openssh-client`/`corkscrew`/baked host keys
  - its SSH-clone story is unchanged.

### An image that runs Claude Code (`claude-code`, `full`, BYOI `FROM ghcr.io/cjohnstoniv/agent-base:<release>`)

- Also not part of the numbered contract
  - no other agent's CLI reads any of it
  - but an image whose agent is **Claude Code** must carry two things,
  - or its first interactive run parks first-use approvals on hosts the operator never chose and opens on a product tour instead of the agent:

1. **These three `ENV` lines, in the Dockerfile.** `agent-base` already sets them, so `FROM ghcr.io/cjohnstoniv/agent-base:<release>` (the release you run) inherits them and a BYOI author needs to do nothing; an image built from some other base must set them itself.

   ```dockerfile
   ENV DISABLE_AUTOUPDATER=1 \
       CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
       CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL=1
   ```

   - `…MARKETPLACE_AUTOINSTALL` is the one that matters most: on first REPL start the CLI auto-installs the official plugin marketplace from `downloads.claude.ai`, git-falling-back to `github.com` — third-party code entering the sandbox outside the artifact you pinned and scanned.
   - `DISABLE_AUTOUPDATER` stops a version-pinned image upgrading itself mid-run (a human's `claude update` still works), and `…DISABLE_NONESSENTIAL_TRAFFIC` removes the changelog fetch and the telemetry/error intake.
   - All three were measured host-by-host through a real proxy.
   - **`ENV`, not an export in your `agent-run`.**
     - `agent-run-lib.sh` exports the same three with `:-` defaults, and that covers task mode and a seeded run's boot pane only.
     - On the DEFAULT interactive run there is no seed, so `claude` is started by `attach-bashrc.sh` in a fresh attach exec that is not a descendant of `agent-run` — nothing `agent-run` exports can reach it.

2. **A `seed_claude_onboarding` call in `agent-run`**, before the agent starts (`claude-code`'s calls it in both `--idle` and task mode).
   - It writes `{"hasCompletedOnboarding":true}` into `~/.claude.json` and `$CLAUDE_CONFIG_DIR/.claude.json`, fill-missing only.
   - Without it a first-run `claude` walks the theme picker and the "Security notes" page before it can reach the model.
   - It deliberately does **not** seed `hasTrustDialogAccepted` or `bypassPermissionsModeAccepted`: the workspace-trust screen is a security prompt, and it stays.

---

## Download verification

- Every `curl` download in a Dockerfile needs a literal sha256 check of the file it writes. [`scripts/check-image-pins.sh`](../../scripts/check-image-pins.sh) enforces it, including for local-only recipes.
- The shell forms it accepts are defined in [`scripts/lib/image_downloads.py`](../../scripts/lib/image_downloads.py) and exercised by [`scripts/test-image-pins.sh`](../../scripts/test-image-pins.sh). Unsupported syntax fails with a file and line.
- A checksum variable must be assigned a literal 64-hex value or validated before the download with `printf '%s' "$sum" | grep -zExq '[0123456789abcdefABCDEF]{64}'`. The affected recipes also run `sha256sum --strict -c -`.

- Claude's native download pins the manifest before reading the binary's hash.
- The default version has a baked manifest pin; alternate exact versions require `CLAUDE_MANIFEST_SHA256`.
- npm packages (npm, pnpm, Codex, Claude Code) are downloaded with `npm pack`, checked by sha256, then installed offline without install scripts. Bump the version and its hashes together. Another `CLAUDE_CODE_VERSION` installs by version, unchecked, and the build log says so.
- Native downloads refuse `stable`/`latest`; npm and host-staged binaries retain their version/channel behavior.
- See [native installs](../../docs/adoption/corp-image-authoring.md#native-binary-agent-installs-opt-in-when-public-npm-is-blocked).

- AWS CLI downloads check both the installer zip and detached signature against per-architecture SHA256 pins, then verify the signature with the baked AWS key before extraction.
- An alternate `AWS_CLI_VERSION` requires both `AWS_CLI_SHA256` and `AWS_CLI_SIG_SHA256`, obtained and reviewed for the target architecture.
- The Makefile forwards these build arguments.
- Staged AWS installers still trust the staging host; they do not use the download pins or signature path.

### code-server's embedded shell-quote tracking

- [#1904](https://github.com/cjohnstoniv/wardyn/issues/1904) remains open.
- Inspection of both official code-server 4.141.1 Linux release archives on 2026-10-27 found the same `@devcontainers/cli` 0.88.0 bundle as 4.139.1 and 4.141.0, and the same shrinkwrap as 4.141.0:

| Artifact | SHA256 |
| --- | --- |
| [amd64 archive](https://github.com/coder/code-server/releases/download/v4.141.1/code-server-4.141.1-linux-amd64.tar.gz) | `45fd3cfbff9fd0c36fe37105859b0f4f7a0544341ca4e322657f5b3caeca1cbe` |
| [arm64 archive](https://github.com/coder/code-server/releases/download/v4.141.1/code-server-4.141.1-linux-arm64.tar.gz) | `898903adc4d28dc23b9147073afe36fcafdb49e6ada8e1007bfc62a330ff9315` |
| `lib/vscode/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js` (both) | `f49753e8ead0a8dc2c8d257169eab6fe338b1c162c778353f0b085ad343bf833` |
| `lib/vscode/npm-shrinkwrap.json` (both) | `55f1f064bdf406c9d46e0e80c586771772c429a97a115366a24f82f98b8c04d7` |

- The bundle inlines the old `quote()` implementation: its comment-token branch checks the comment itself but does not reject a line terminator in a following string.
- Isolating that bundled function reproduces the [upstream advisory](https://github.com/ljharb/shell-quote/security/advisories/GHSA-pqg4-j6r4-53mv) output without executing it as shell.
- The bundle exports this through `Gb` and imports it as `yp`; the inspected consumer references call `yp.parse`, not `yp.quote`.
- That limited static inspection found no affected call path; it is not a general reachability proof.
- The shrinkwrap and the bundled module both still record `shell-quote` 1.10.0.

- The Dockerfile's replacement of the separate module with 1.11.0 changes neither the inlined function nor the shrinkwrap.
- Keep the tracking issue open and the replacement in place until a candidate [code-server release](https://github.com/coder/code-server/releases) has been inspected for both the embedded code and metadata; a clean scanner result alone does not establish this.

## Credential and recording flow

```
┌──────────────────────────────────────────────────────────┐
│  agent sandbox (no default route — L0 structural egress) │
│                                                          │
│  agent-run / claude / codex / git                        │
│    │  ANTHROPIC_BASE_URL=http://wardyn-proxy:3128/wardyn/llm/anthropic
│    │  HTTP_PROXY=http://wardyn-proxy:3128                │
│    │                                                     │
│    ▼                                                     │
│  wardyn-proxy:3128  (only egress path)                  │
│    ├─ /wardyn/v1/credentials/mint  ──► wardynd /api/v1/internal/credentials/mint
│    │     proxy injects run token; response (minted token) passed through
│    ├─ /wardyn/v1/approvals/{id}    ──► wardynd /api/v1/internal/approvals/{id}
│    │     proxy injects run token; response passed through
│    ├─ /wardyn/llm/anthropic/<rest> ──► https://api.anthropic.com/<rest>
│    │     (or the model provider's configured base URL)
│    │     proxy applies brokered api_key InjectionRule (host=api.anthropic.com)
│    │     if no rule is configured: 404 (no LLM credential brokered)
│    └─ all other outbound requests: enforced against the run's egress policy
│                                                          │
│  wardyn-rec (PTY recorder)                              │
│    wraps agent process; delivers cast to shared volume   │
│    or via PUT /api/v1/internal/recordings/{run_id}       │
└──────────────────────────────────────────────────────────┘
```

### Git credential flow

1. `git clone https://github.com/...` on a brokered run is rewritten to the proxy's `/wardyn/gh/<org>/<repo>` route.
2. The proxy terminates that request, asks `wardynd` to mint a short-lived GitHub installation token through the GitHub App, and sets it on the outbound request.
3. The token never reaches `git`, the environment, args or disk.
4. On a brokered run the system credential helper `wardyn-git-helper` refuses GitHub hosts, so it never emits a GitHub token.
5. The helper path applies only to a `git_pat` with `WARDYN_GIT_PAT_BROKER=off`: it reads the grant ids from the sandbox env, calls `POST /wardyn/v1/credentials/mint` via the proxy and emits the PAT to git's stdout in the credential protocol format.

- The run token itself NEVER appears in the sandbox environment.
- The proxy holds it and injects it only when forwarding internal API calls.

### Recording flow

1. The docker driver calls `wardyn-rec -run <uuid> -cast-dir /var/log/wardyn
   [-out-dir /wardyn/recordings] -- <agent argv>`.
2. `wardyn-rec` execs `asciinema rec` (asciinema is GPL; wardyn-rec is Apache-
   2.0; they are never linked — this is the boundary).
3. When `asciinema` is absent (stripped image), `wardyn-rec` tees combined
   stdout/stderr to a `.log` file (degraded but non-blocking).
4. After the agent process exits, `wardyn-rec` copies the finished cast to the
   shared `wardyn-recordings` volume (`-out-dir`), from where `wardynd`'s
   recording store serves it.

---

## Available images

| Directory       | Image tag                    | CLI        |
|-----------------|------------------------------|------------|
| `claude-code/`  | `wardyn/agent-claude-code:local` | `claude` (`@anthropic-ai/claude-code`) |
| `codex-cli/`    | `wardyn/agent-codex-cli:local`   | `codex`   (`@openai/codex`) |
| `oracle/`       | `wardyn/agent-oracle:local`      | none (e2e stand-in; §4/§6 exempt — no git broker) |
| `full/`         | `wardyn/agent-full:local`    | `claude` (inherited) |
| `vscode/`       | `wardyn/agent-vscode:local`  | none by default (agent-base); adds `code-server` behind the UI-sandbox relay |
| `harnesses/`    | `wardyn/agent-harnesses:local` | `claude` and `codex` in one image (local build only) |
| `aws-sso/`      | `wardyn/agent-aws-sso:local` | `aws` (AWS CLI v2, no LLM harness) |
| `base/`         | `wardyn/agent-base:local`    | none (`make agent-image-base`; the base the others build on) |
| `novnc/`        | `wardyn/agent-novnc:local`   | none by default (agent-base); a noVNC desktop behind the UI-sandbox relay (`make agent-image-novnc`) |
| `novnc-signin/` | `wardyn/agent-novnc-signin:local` | the noVNC image plus the person's browser, for desktop sign-ins (`make agent-image-novnc-signin`) |
| `vm-linux/`     | none (no `make` target)      | the reference guest image of a Linux VM sandbox, no desktop; see [Linux VM sandboxes](../../docs/operations/linux-vm-sandboxes.md) |

- `claude-code/` and `codex-cli/` are the two user-facing agent harnesses; `make agent-images-core` builds them plus `base/`, which carries the setup connectivity probe.
- `base/`, `claude-code/` and `codex-cli/` (so `full/` too) also carry AWS CLI v2 for the AWS CLI component, installed exactly as `aws-sso/` installs it; [scripts/test-image-recipes.py](../../scripts/test-image-recipes.py) fails when the copies drift.
- `full/` and `harnesses/` alone carry the Azure CLI (`az`) for the Azure CLI component, for size: from Microsoft's apt repository, its signing key checked by fingerprint and named by `signed-by`, the version pinned by `AZURE_CLI_VERSION`. The same test fails when the two copies drift, or when another image gains it.
- `make agent-images` additionally builds `oracle/`
  - NOT a real coding agent: it runs a task's scripted, known-good solution so the e2e suite can prove each task in `test/e2e/tasks/` is solvable and its grader scores correctly
  - and `aws-sso/`, also not a coding agent:
  - its only job is to host an interactive `aws sso login --sso-session wardyn --no-browser --use-device-code` session (device-code flow).
- The image RUNS that login itself:
  - `agent-run --idle` starts it in a `wardyn` tmux session before its own prep,
  - and every attach path — the console's sign-in pane, the Runs list, `wardyn attach`, ssh — joins that one session rather than landing on a bare prompt with nothing typed.
- It also ships `claude`/`codex` shims that say what the box is and exit non-zero.
- The `[sso-session wardyn]` block that command reads (`sso_start_url` from the setup UI + `sso_region` from the daemon's config — no credential) is seeded by the control plane via `WARDYN_AWS_SSO_CONFIG_B64`.
- It carries AWS CLI **v2**
  - there is no apt package for v2, so the Dockerfile downloads the official per-version zip installer and GPG-verifies it against AWS's published public key
  - (baked into the image, same convention as the baked GitHub/Azure DevOps SSH host keys in `claude-code/`);
  - `AWS_CLI_INSTALL=staged` swaps in a host-staged installer zip for offline/strict-allowlist builds, mirroring `claude-code`'s `CLAUDE_INSTALL=native` pattern.
- `full/` is a separate, fat opt-in image (`make agent-image-full`) built `FROM wardyn/agent-claude-code:local` plus real Go/Python/Rust/JDK+Maven/pnpm toolchains, for workspaces whose import Record/Verify setup commands need an actual toolchain rather than the toolchain-less core image (which dies "command not found").

- `harnesses/` is a separate, opt-in image (`make agent-image-harnesses`) built `FROM wardyn/agent-claude-code:local` plus Codex at the same pin as `codex-cli/`, for a run that carries more than one harness. See "[Harness-set image (`harnesses/`)](#harness-set-image-harnesses)" below.

- `vscode/` is likewise a separate, opt-in image (`make agent-image-vscode`) built `FROM wardyn/agent-base:local`
  - (its `BASE_IMAGE` build arg default — the launcher only execs `code-server`, never a coding-agent CLI)
  - plus a pinned, sha256-verified `code-server`
  - see "[UI-sandbox image (`vscode/`)](#ui-sandbox-image-vscode)" below for the launcher contract and BYOI table.
- A developer checkout that wants `claude` reachable from the vscode terminal overrides the default: `make agent-image-vscode BASE_IMAGE=wardyn/agent-claude-code:local` (build the vendor base first with `make agent-images-core`).

---

## Harness-set image (`harnesses/`)

One image carrying Claude Code and Codex, for a run that carries both.

- LOCAL BUILD ONLY: it layers on the claude-code image, so it is in no release or nightly matrix ([`scripts/test-image-recipes.py`](../../scripts/test-image-recipes.py) fails if it appears in one; `LICENSING.md` says why).
- Build: `make agent-image-harnesses`. `BASE_IMAGE=wardyn/agent-full:local` layers it on the toolchain image.
- Declare it with a `+` key (ids sorted), then restart wardynd: `WARDYN_AGENT_IMAGES='{"claude-code+codex-cli":"wardyn/agent-harnesses:local"}'`. On k8s, push it to a registry the cluster pulls from and declare that ref.
- `/usr/local/bin/agent-run` is `common/agent-run-set`; each harness's own launcher is at `/usr/local/lib/wardyn/harness/<id>/agent-run`.
- With `WARDYN_HARNESSES` and `WARDYN_START_HARNESS` from dispatch, `--idle` runs `--prepare-only` (CLI configuration only) for every other harness, then the start harness's `--idle`. The attach shell's auto-start launches the start harness's CLI.
- `--tasks <id> <task> ...` (`WARDYN_MULTI_AGENT_TASKS`) runs each agent's launcher on its own task, side by side, after the one before it finished the shared prep. Lines are prefixed `[<id>] `; a `wardyn-agents:` line gives every agent's state after each exit. It exits after the last agent, `0` only if all exited `0`.

## UI-sandbox image (`vscode/`)

- `vscode/` exists for the UI-sandbox relay ([`docs/UI-SANDBOXES.md`](../../docs/UI-SANDBOXES.md), [`internal/api/uigateway.go`](../../internal/api/uigateway.go)):
  - a run whose policy declares a `ui_apps` entry named `"vscode"` (`RunPolicySpec.ui_apps`, see [`docs/POLICIES.md`](../../docs/POLICIES.md)) gets that entry relayed to a browser over the existing exec lane
  - a governed, ticket-gated HTTP proxy to a declared sandbox loopback port, never a new network path out of the sandbox.
- `code-server --auth none --bind-addr 127.0.0.1:8080` is safe specifically *because* nothing else can reach that port and every relay hop is gated by its own ticket/cookie/origin controls.
- `--auth none` would be unsafe on any port with a route in from outside the relay.

### Launcher contract (BYOI)

- The relay never runs a command string from policy — it execs a *convention* path, `/usr/local/bin/wardyn-ui-<app-name>`, with **no arguments and no tty**, backgrounded by the caller once it starts listening ([`internal/api/uigateway.go`](../../internal/api/uigateway.go)'s `uiLauncherScript`).
- Any image — including a BYOI one — can serve a declared app by shipping a launcher at that path:

| Requirement | What `vscode/`'s launcher (`deploy/images/vscode/wardyn-ui-vscode`) does |
|---|---|
| Path | `/usr/local/bin/wardyn-ui-vscode` (app name `vscode`, matching the policy's `ui_apps[].name`) |
| Invocation | No args, no tty; reads nothing from stdin, discards stdout/stderr |
| Must bind | `127.0.0.1:<declared port>` (`8080` here) within the gateway's polling window — it polls up to 20s before giving up |
| Lifetime | Foreground process; the caller backgrounds it (`&`) and it is reparented to the sandbox's PID 1 — it must not `setsid`/daemonize itself, or it outlives the poll with nothing tracking it |
| `--help` | Exits 0 (not part of the runtime contract — kept only so the image is sanity-checkable standalone: `docker run --rm --entrypoint /usr/local/bin/wardyn-ui-vscode <image> --help`) |
| Missing binary | Not this image's concern — the gateway's own probe exits 3 and the console shows a frozen "no UI launcher in this image" error naming the path ([`docs/design/ui-sandboxes-prompt.md`](../../docs/design/ui-sandboxes-prompt.md) §7) |

- The gateway starts every launcher with the declared port in `WARDYN_UI_PORT`. The `novnc` launcher binds it (6080 when unset); the `vscode` launcher ignores it.
- A BYOI image registers under its own agent name in `WARDYN_AGENT_IMAGES` (Raw path, see "[Bring your own image](#bring-your-own-image-byoi)" below)
  - and ships its own `/usr/local/bin/wardyn-ui-<name>` for whatever app it declares
  - the wrapped BYOI path does NOT add one for you, since the app name and port are policy authored per run, not fixed at wrap time.

### Size delta

Measured locally (`docker image inspect --format '{{.Size}}'`), your numbers
will vary with the pinned `code-server` version and base-layer drift:

| Image | Size |
|---|---|
| `wardyn/agent-base:local` (base) | 159.2 MiB |
| `wardyn/agent-vscode:local` | 387.5 MiB |
| **Delta (code-server + launcher)** | **+228.3 MiB (≈239 MB)** |

---

## Bring your own image (BYOI)

You do not have to satisfy the full contract by hand. Two paths exist:

- **Wrapped (per-run, recommended).**
  - Pass a `image` on `POST /api/v1/runs` (the New Run wizard's *Custom sandbox image (advanced)* field) — any OCI base.
  - Wardyn WRAPS it with the trusted finalize stage (`FROM <your image>` + `COPY` the runner tools onto PATH + `ENTRYPOINT []`), so the recorder, git-brokering, verify, and the no-ENTRYPOINT rule are satisfied for you.
  - A per-run `agent-run --selftest` runs before the task and fails the run closed if the image can't meet the contract, so a broken image surfaces honestly instead of hanging.
  - A warn-only interactive run with no task on a person's own runner does not run the selftest, so a broken image gives no warning there. Its `run.selftest` audit row says so: `ran` is `false` and `detail` is `not run: interactive`.
  - Requires wardynd built with `-tags docker` and `WARDYN_ENVBUILD_TOOLS_DIR` set (the `-envbuild` path).

What the wrap does NOT add — your base must still provide:

- **A shell.** `agent-run` is `bash`; `wardyn attach` falls back through
  `tmux → bash → /bin/sh`. A fully distroless/shell-less base fails the selftest.
- **The harness CLI**, for a *task* (autonomous) run — e.g. `claude` for a
  `claude-code` task. Interactive/BYOI login boxes don't need it. Wardyn installs
  nothing at runtime.
- Non-root is recommended (Claude Code refuses `--dangerously-skip-permissions`
  as root), and **required** on Docker for a run that carries managed files —
  see §5. The wrap does not remap USER/HOME.
- **`/home/agent/drive`, owned by your agent uid**, if the deployment allocates
  user drives. The wrap creates no directories, so a base without it gets a
  root-owned mount root from the daemon and a writable drive is unwritable for
  the agent — see §5.

- **Private registries:** pre-pull on the host (`docker pull …`) — the driver short-circuits the pull when the image is already present, so no registry-auth wiring is needed.
- Pin a `@sha256:` digest to avoid mutable-tag drift between runs (digest refs are presence-checked by inspect, not the tag filter).

- **TLS-MITM trust per runtime.**
  - The per-run proxy CA is delivered at `/tmp/wardyn/mitm-ca.pem` (bare CA) and `/tmp/wardyn/ca-bundle.pem` (system roots + CA).
  - "Install the CA" is one action PER TOOLCHAIN; dispatch sets all six (`runner.InstallSandboxTrustedCA`, [`internal/runner/trusted_ca.go`](../../internal/runner/trusted_ca.go)).
  - A **replaces** row must always name the COMBINED bundle — the bare CA there costs that runtime every public root.

| Runtime | Variable | Dispatch sets | Adds to / replaces the trust store |
| --- | --- | --- | --- |
| Node | `NODE_EXTRA_CA_CERTS` | `mitm-ca.pem` (bare CA) | **adds** — Node keeps its bundled roots |
| Python / OpenSSL | `SSL_CERT_FILE` | `ca-bundle.pem` | **replaces** |
| Python `requests` | `REQUESTS_CA_BUNDLE` | `ca-bundle.pem` | **replaces** |
| curl | `CURL_CA_BUNDLE` | `ca-bundle.pem` | **replaces** |
| AWS CLI v2 | `AWS_CA_BUNDLE` | `ca-bundle.pem` | **replaces** — own Python + own CA store, reads none of the four above |
| git (libcurl-gnutls) | `GIT_SSL_CAINFO` | `ca-bundle.pem` | **replaces** — reads none of the variables above |
| Java / JVM | `JAVA_TOOL_OPTIONS` | `-Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12`, a store the sandbox builds with the image's own `keytool` (the JDK's roots plus the CA) | **replaces** — the store holds both |

> [!NOTE]
> **Java gets a store, not a variable**: the JVM trusts a keystore no environment variable reaches, so the sandbox builds one with the image's own `keytool` and names it in `JAVA_TOOL_OPTIONS`.
> An image with no `keytool`, or a JDK whose keytool cannot write it, gets none and a one-line notice.
> `WARDYN_SANDBOX_JAVA_TRUST=false` on the server turns it off; [docs/ENV.md](../../docs/ENV.md) has the details.
> Deno (`DENO_CERT`) is not covered.

- A library that resets `SSL_CERT_FILE` or `REQUESTS_CA_BUNDLE` itself trusts only the bundle it sets, so point it at `/tmp/wardyn/ca-bundle.pem`.

- When the operator sets `WARDYN_TRUSTED_CA_FILE` ([docs/OPERATIONS.md](../../docs/OPERATIONS.md#corporate-tls-inspection-root) § "Corporate TLS-inspection root"), its PEM rides the same `ca-bundle.pem`
  - appended even on a run with no per-run MITM CA of its own
  - so a BYOI base missing every system CA-bundle path loses public trust in every **replaces** row once that knob is set.

- **Containment holds regardless of image; two defense-in-depth caveats.**
  - The wrap clears the base's ENTRYPOINT and overwrites its runner tools from the trusted host copies,
  - and egress allow-listing, confinement, mounts, and capability drops are applied by the runner at container-create
  - none of it depends on image contents, so a hostile base cannot escape the sandbox.
  - Managed files are the exception: on Docker, whether the agent can replace one depends on the image's `USER` and `/etc`,
  - so the driver checks both and refuses a run whose image fails (§5) rather than deliver a file the agent could replace.
  - Two image-controlled surfaces remain, both bounded by the egress allowlist and neither an escape:
    - (1) a base with `USER root` runs the workload as root-in-container — primary confinement (cap-drop, no-new-privileges, seccomp, apparmor, userns-remap) still holds,
    - but the non-root defense-in-depth the convention images provide is waived, and a run carrying managed files is refused on Docker;
    - prefer a non-root base.
  - (2) The combined CA bundle concatenates the base's own system trust store, so an interactive `wardyn attach` shell trusts whatever CAs the base ships.
  - Only relevant if you attach a shell to an untrusted image on a non-MITM'd allowed host.

- **Raw (deploy-time).** If you build an image that already satisfies the contract below, register it under an agent name in `WARDYN_AGENT_IMAGES` (a JSON `{"<agent>":"<ref>"}` map) and launch that agent — no per-run wrap.
- **Pre-wrapped (Kubernetes, no image builder).** Build it `FROM` agent-base yourself and add it under Images; see [Pre-wrapped image](#pre-wrapped-image).

### Pre-wrapped image

A pre-wrapped image already carries Wardyn's runner tools, so it runs as is: no image builder, no per-run wrap.
It is for a Kubernetes control plane, which has no image builder.

1. **Build it `FROM` agent-base 0.10.0 or later**, and add your toolchain on top.
   - Leave `/usr/local/bin` as agent-base ships it, and add no `ENTRYPOINT`.
   - Build each architecture your nodes run (`docker buildx build --platform linux/amd64,linux/arm64`).
2. **Push it and pin it by digest**: `<registry>/<repository>[:tag]@sha256:<digest>`.
   - Images refuses a tag without a digest, because a tag can be moved to another image after the check.
3. **Add it under Images** with *How it runs* → *Pre-wrapped: runs as is*, or `POST /api/v1/base-images` with `{"kind":"prewrapped","image":"<ref>"}`.
   - A super admin finds Images under Settings → Providers; a security admin's own Images page adds, checks and removes pre-wrapped images only.
   - The cluster pulls it with the deployment's existing pull secret (`k8s.imagePullSecret`); the control plane reads no registry.

**What the check does.**

- It runs one short pod from the pinned image per node architecture (amd64, arm64), with no network and no service account token, for at most 10 minutes.
- The pod looks for `agent-run`, `agent-run-lib.sh`, `wardyn-rec` and `wardyn-git-helper` in `/usr/local/bin`, and runs `wardyn-rec -contract`.
- Only a ready image is offered to a workspace or a run, and its runs go only to the architectures that passed.
- When a run is created, its own image or a workspace's base image may name it with another tag or none. The tag is ignored; another repository or digest is another image.
- Where several rows match, the exact spelling wins even when it is not ready and another spelling is, then a ready row, then the oldest.
- A selected row that is not ready fails the run, even with an image builder, whether the image came from the request, an attached workspace or the run's policy.
- A workspace's image build and its recording runs are unchanged by this.
- A workspace keeps the spelling it was saved with, and image grants are checked against that spelling. A workspace whose base image is pre-wrapped must name the registered spelling.
- With no image builder, a workspace the run's policy selects still needs the exact registered spelling.
- An architecture with no build or no node is left out; anything else refuses the image, and *Check again* runs a new check.
- It needs the boot canary to have shown NetworkPolicy enforced, since the pod runs the image's own shell.

**What it does not prove.** It proves the tools are there and `wardyn-rec` runs. It does not test your agent or your toolchain, and it does not scan the image.


## Adding a new agent image

1. Create `deploy/images/<name>/Dockerfile` (multi-stage: Go builder + runtime).
2. Copy both binaries from the builder stage:
   ```dockerfile
   COPY --from=builder /out/wardyn-rec        /usr/local/bin/wardyn-rec
   COPY --from=builder /out/wardyn-git-helper /usr/local/bin/wardyn-git-helper
   ```
3. Add `deploy/images/<name>/agent-run` implementing the `--selftest` and task
   modes. Source `/usr/local/bin/agent-run-lib.sh` and use its helpers rather
   than hand-copying a sibling image's script. In particular
   `selftest_check_bins <your-cli> || ok=0` for the required-binary block, which
   is what carries the `WARDYN_TASK_MODE=exec` relaxation described in §2 (the
   hand-copied version drifted and one image shipped without it).
4. Set the system gitconfig credential helper — copy the exact `RUN git config
   --system ...` line from §6, `--secret-file` included (required for git
   brokering).
5. Create user `agent` uid 1000, home `/home/agent`, work `/home/agent/work`,
   and drive `/home/agent/drive` — both directories `mkdir -p`'d and chowned to
   `agent` in the SAME `RUN` (§5: a missing drive directory makes every managed
   user drive root-owned and unwritable).
6. Do NOT add an ENTRYPOINT.
7. Add a `profiles: [build-only]` stanza to [`deploy/compose/docker-compose.yaml`](../compose/docker-compose.yaml)
   mirroring the `proxy-image` and `agent-claude-code` stanzas.
8. Add the image to the `agent-images` Makefile target.
9. If the image runs `go mod download`, `npm install`, or `pnpm install`, wire the
   **corporate-build convention** below into its build stages.

## Corporate-build convention (TLS-MITM proxy / internal mirror)

Adding or editing a Dockerfile here on a corporate network — corp CA staging,
`GOTOOLCHAIN=local`, npm/pnpm proxy ARGs, native agent-binary installs — see
[docs/adoption/corp-image-authoring.md](../../docs/adoption/corp-image-authoring.md).

[cred-proto]: https://git-scm.com/docs/gitcredentials#_custom_helpers
