> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Toolchain, build images and recommended builds

How a run's toolchain env vars get set, how "Recommended" devcontainer builds
work on compose, and how to build the Claude sign-in image this install
needs for `anthropic_subscription`.

## Toolchain-fidelity environment

- Dispatch sets the Go group (`GOTMPDIR`/`GOCACHE`) and the Maven/Gradle JVM proxy sysprops (`MAVEN_OPTS`/`GRADLE_OPTS`) only for the toolchains a run needs.

| Case | What the run gets |
| --- | --- |
| A workspace with attached sources | Exactly the groups its scans detected — the Go group only if a scan found Go, the JVM group only if it found Maven/Gradle. The union applies across every attached source (`buildBaseSandboxEnv`, [`internal/api/runs_dispatch.go`](../../internal/api/runs_dispatch.go)) |
| No workspace attached (ad-hoc, `--image` override, scan, or login runs) | The full set. Nothing was scanned and nothing declared, so "unknown" must not silently break those lanes |
| A workspace whose own base image is registry/custom/BYO | Not this lane: the workspace stays attached (`req.Image` is set from it without leaving `wsRefs`, [`internal/api/runs_create.go`](../../internal/api/runs_create.go)), so `runToolchainNeeds` still narrows to what that workspace's scan found |

- Only a workspace with no attachment at all, or one lacking a decodable scan profile, falls back to the full set.
- `GOTMPDIR` needs the directory to exist, and unlike `GOCACHE` the go tool
  refuses to create it: `go test` compiles and EXECs its test binaries
  there, and the sandbox mounts `/tmp` noexec.
- On Docker, only Go's temporary folder moves off `/tmp`. Another tool that runs programs from its temporary folder (a native build step, a test runner, an installer) fails there with "permission denied".
- For such a tool, set `TMPDIR` in a component's plain config to a folder outside `/tmp` that the image already has, such as `/home/agent/.cache` in the full image. Its files then count toward the run's disk, not the `/tmp` memory limit of 256 MiB.
- The first Go command in an image that never pre-baked the directory used
  to fail with `stat ...: no such file or directory`.
- Nothing toolchain-specific is baked into any image for this. Two runtime
  guards create the directory from the env var alone instead:

1. `agent-run`'s session prep (`make_toolchain_dirs`,
   [`deploy/images/common/agent-run-lib.sh`](../../deploy/images/common/agent-run-lib.sh)) — a no-op when `GOTMPDIR` is
   unset.
2. The attach shell's exec wrapper ([`internal/runner/docker/session.go`](../../internal/runner/docker/session.go)),
   which runs the same `mkdir -p "$GOTMPDIR"` guard before the prompt
   renders. Session prep was measured taking 18s to reach its own mkdir,
   while an attach shell opens instantly — a fast first command would
   otherwise lose the race.

## Recommended builds on compose

"Recommended — built for this workspace" (a devcontainer build via
`internal/envbuild`; mechanism in [ENVBUILD.md](../ENVBUILD.md)) works out of
the box on the compose stack. Four things ship pre-wired:

- A loopback OCI registry sidecar. `WARDYN_ENVBUILD_PUSHED_REF` defaults to
  `127.0.0.1:5010/wardyn/devcontainers`, the host-side pull ref — Docker
  exempts `127.0.0.1` registries from TLS, and it isn't reachable off-host.
  wardynd pushes via the in-network `WARDYN_ENVBUILD_CACHE_REPO`,
  `registry:5000/wardyn/devcontainers`.
- Builds default ON. `WARDYN_ENVBUILD` defaults to `true` on compose; the
  bare-binary/host-mode default is still off.
- The build context is delivered as a tar streamed into the build container,
  not a bind mount by path. A path staged in the control plane's own
  filesystem is invisible to the host Docker daemon, and built an empty
  workspace.
- The build container's capability drop grants exactly the file-ownership
  set an image builder needs, instead of dropping everything — which
  otherwise breaks rootfs extraction for any featureful build.

### Every generated image carries claude-code; nothing bakes codex-cli

- Every Wardyn-GENERATED recommended image bakes `claude-code` as a real
  layer, unconditionally — the way it carries git or curl — regardless of
  which integrations the workspace names.
- **Mechanically:** a `.devcontainer/Dockerfile` the emitted
  `devcontainer.json` points `build.dockerfile` at carries a
  checksum-verified native install (architecture-detected, sha256-checked
  against the release manifest). It runs as root, before every devcontainer
  feature, inside the hardened build container (`genStandardTools` folded
  into `GenerateDevcontainer`, [`internal/workspacescan/gen.go`](../../internal/workspacescan/gen.go)). A gated
  integration test runs the built image and checks `claude --version`.
- **codex-cli is not in the standard set.** There's no Wardyn-verified
  native-download contract, and its npm lane would need a Node runtime the
  bake stage doesn't carry. The image is built without it, never with a
  guessed URL.
- **The recipe is deterministic; what it installs is pinned where it can be.**
  - The base image and each `:1` feature are recorded by digest, and claude-code by version and checksum. A rebuild after the image is pruned reuses them.
  - An input that cannot be resolved is recorded unpinned and floats; the build is labelled not reproducible ([The build record](../ENVBUILD.md#the-build-record)).
  - The installer checks the binary against that release's own manifest, from the same origin as the binary: integrity, not a pin.
- **What the cache key identifies.** `CacheKey = SHA256(ProfileHash|v2)`
  identifies the recipe, not the resolved tools.
  - Reuse needs all three conditions, checked just before a generated image is
    built ([`internal/api/workspace_run_image.go`](../../internal/api/workspace_run_image.go)): a stored image ref, a matching
    `BuiltProfileHash`, and `cachedImageStillPresent`. That presence check fails
    open: a runner that cannot answer counts the image as present.
  - A rebuild happens on a profile change, a `cacheKeySalt` bump or a missing
    image. A first build or a rescan resolves newer versions. A rebuild of a missing
    image reuses the recorded pins instead.
  - A kept image gets no upstream security fixes until it is rebuilt. Rebuild on
    purpose with `wardyn workspace build <workspace-id> --refresh`
    ([Refresh](../ENVBUILD.md#refresh)).
- A devcontainer's own `onCreateCommand`/`postCreateCommand` can't be used
  either way — envbuilder runs lifecycle commands AFTER the image is
  pushed, so they never reach the delivered image.
- **This only applies to Wardyn's OWN generated devcontainer.** When the
  workspace's primary source is a repo carrying its own devcontainer file,
  and it's HTTPS-cloneable, [`internal/api/workspace_run_image.go#Server.resolveWorkspaceImage`](../../internal/api/workspace_run_image.go) builds that devcontainer AS-IS via
  `ImageBuilder.BuildDevcontainer` — cloned and built verbatim, never
  injected into. (An SSH source falls through to the generated path
  instead, since the image builder has no SSH-clone wiring.)
- An agent CLI is present there only if the repo's own devcontainer
  installs it. A run on an image without one fails at the CLI, visibly,
  rather than being silently patched.

## Claude sign-in image

- The `anthropic_subscription` model-provider kind (each person's own Claude subscription, captured by a container sign-in) needs a login sandbox that carries the real `claude` CLI.
- Wardyn does not publish that image: `agent-claude-code` bundles a vendor CLI that is not open-source, and its terms aren't readable from the image ([`deploy/images/THIRD-PARTY-TERMS.md`](../../deploy/images/THIRD-PARTY-TERMS.md)).
- Every install that wants to offer the kind builds it locally.

1. Build the image and tell the daemon where it is:
   ```
   make agent-images-core   # builds wardyn/agent-claude-code:local (+ the other core images)
   ```
2. `make setup` (both containerized and host mode) already runs this and
   pins the result: the compose stack's `WARDYN_AGENT_IMAGES` default and
   [`scripts/run-host.sh`](../../scripts/run-host.sh)'s own default both name
   `wardyn/agent-claude-code:local` for `claude-code`, so a stock
   `make setup` needs nothing further.
3. To point at a different image (a registry mirror, a corp-built tag), set
   `WARDYN_AGENT_IMAGES='{"claude-code":"<ref>"}'` (compose: in
   `deploy/compose/.env`; host mode: exported before `run-host.sh`).

**On a one-line install** the installer offers to build it when it finishes (`WARDYN_BUILD_CLAUDE_IMAGE=yes` or `no` answers for it). The one-line install leaves no source checkout and no `Makefile` on the host. By hand, Git fetches the source of the installed version's tag, so Git must be installed. Build at the installed version, repoint the entry, and restart:

```sh
v=v$(sed -n '1s/^# Generated by install\.sh for Wardyn v\{0,1\}\([^ ]*[0-9a-z]\)\..*/\1/p' ~/.wardyn/.env)
git clone --depth 1 --branch "$v" https://github.com/cjohnstoniv/wardyn.git wardyn-src
docker build -f wardyn-src/deploy/images/claude-code/Dockerfile -t wardyn/agent-claude-code:local wardyn-src
sed -i 's|"claude-code":"[^"]*"|"claude-code":"wardyn/agent-claude-code:local"|' ~/.wardyn/.env
cd ~/.wardyn && docker compose up -d
```

- If the clone says `Remote branch v not found`, the first line of `.env` isn't the installer's: set `v` yourself.
- On macOS, edit that entry by hand or use `sed -i ''`.
- An upgrade keeps a local tag or an image on another registry. It overwrites a `claude-code` pin on the installer's own `ghcr.io` owner with `agent-base` at the new version.
- A local build stays at the version you built, so rebuild after an upgrade; the installer offers to.

**"Resolves" is two checks, and Wardyn's own base image never passes:**

- A pin alone is not proof the image exists — this repo's own defaults pin
  it unconditionally, build or no build.
- Wardyn also asks the wired Runner to confirm the pinned ref is actually
  present: the docker substrate's local image store. On Kubernetes, which
  pulls fresh per launch, the pin is trusted and a missing image surfaces
  at the login run itself, naming it.

- Wardyn's own agent base image never resolves, present or not, because it ships no `claude` CLI: `agent-base` under `ghcr.io/cjohnstoniv/`, under `wardyn/`, or with no registry, at any tag.
- A one-line install pins `claude-code` to it, so Setup warns and the refusal below holds until the entry names an image built as above.

- Until both checks hold, `PUT /model-providers` and `PUT /site-config` refuse a write that turns an `anthropic_subscription` provider on.
- The refusal reads: *"Claude subscriptions need the Claude Code sign-in image, which this install hasn't built yet."*
- Turning a stored subscription back on counts as adding it.

| State | Refused? |
| --- | --- |
| Adding or re-enabling `anthropic_subscription` without the image | Yes |
| A provider that is off | No |
| A provider already stored on, even if the image goes missing later (a prune, a daemon swap) | No — turning it off, editing other providers and re-applying the site config all keep working |

- `GET /api/v1/setup/status` carries this as its own row, `claude_signin_image` — `info` once it resolves, `warn` with the fix above when it doesn't.
- It's never `blocking`: the kind is optional, so an install offering only API-key or Bedrock providers is never funneled back into setup over it.

## Images for both laptop architectures

Wardyn's published images are `linux/amd64` + `linux/arm64` indexes. A fleet with Apple-silicon (arm64) and x86 laptops needs every ref in `WARDYN_AGENT_IMAGES` to be one too. A single-architecture image on the other architecture runs under emulation, which is slow, or is refused when the engine cannot emulate it.

### Building the claude-code harness image for both architectures

- Wardyn publishes no claude-code image (it bundles a vendor CLI), so this is the image an arm64 laptop most often gets wrong: `make agent-images-core` builds only the architecture of the engine that ran it.
- One command builds and pushes both platforms. A multi-platform build needs the containerd image store or a `docker buildx create --use` builder, and with the classic store it must be pushed, so name a registry repository:

  ```sh
  make agent-image-claude-code-multiarch CLAUDE_CODE_IMAGE=<your-registry>/agent-claude-code:<tag>
  docker buildx imagetools inspect <your-registry>/agent-claude-code:<tag>   # must list linux/amd64 and linux/arm64
  ```

- The target runs `docker buildx build --platform linux/amd64,linux/arm64 -f deploy/images/claude-code/Dockerfile --push`.
- The Go helper binaries cross-compile and the vendor CLI is fetched per target architecture, so only the `apt`/`npm` steps need emulation (QEMU: `docker run --privileged --rm tonistiigi/binfmt --install all`).
- A host-staged `claude-bin` is one architecture's binary, so the target refuses to run while one is staged.
- A staged AWS CLI zip (`AWS_CLI_INSTALL=staged`) is one architecture's too, so the target refuses it: leave it unset, or build each architecture separately with `make agent-images-core`.
- The corporate-build variables (`NPM_REGISTRY`, `HTTPS_PROXY`, `CLAUDE_INSTALL`, ...) pass through as for `agent-images-core`.
- Name the result in `WARDYN_AGENT_IMAGES='{"claude-code":"<your-registry>/agent-claude-code:<tag>"}'` and restart wardynd.

### Mirroring published images

- Copy every platform, not the platform of the machine doing the copy. A plain `docker pull` and `docker push` copies one:

  ```sh
  crane copy ghcr.io/cjohnstoniv/agent-base:<version> <mirror>/agent-base:<version>
  skopeo copy --all docker://ghcr.io/cjohnstoniv/agent-base:<version> docker://<mirror>/agent-base:<version>
  regctl image copy ghcr.io/cjohnstoniv/agent-base:<version> <mirror>/agent-base:<version>
  ```

- `crane copy` and `regctl image copy` copy the whole index; `skopeo copy` needs `--all`.
- Check the copy lists both platforms: `docker buildx imagetools inspect <mirror>/agent-base:<version>`.
- Pin the **index digest** (`<mirror>/agent-base@sha256:...`, from that command's `Digest:` line), never a child-manifest digest.
- Mirror `wardyn-proxy` the same way. A plain `WARDYN_PROXY_IMAGE` serves every runner architecture that has no `WARDYN_PROXY_IMAGE_AMD64` / `WARDYN_PROXY_IMAGE_ARM64`.

For Azure DevOps runs to get their `az` sign-in on a mirrored proxy image:

- Pin `WARDYN_PROXY_IMAGE` to the digest of the mirror's copy and restart wardynd.
- A copy that kept the release's digest, as `crane`, `regctl` and `skopeo --all` make, is proven at once and logs nothing.
- A copy that was pulled and pushed again has a new digest. wardynd reads its manifests at boot, never a layer, with `WARDYN_REGISTRY_AUTH_FILE` if the mirror needs a login.
- An Azure Container Registry mirror needs no login file when the pod has a workload identity: Key Vault's, or the Helm value `imageAdmission.azureWorkloadIdentity` ([chart README](../../deploy/helm/wardyn/README.md)). The identity then reads the proxy image, with `AcrPull` (Container Registry Repository Reader in ABAC mode). For a private mirror that requires authentication outside `<name>.azurecr.io`, including a custom domain, configure a static registry credential.
- Every platform entry of an index must hold one of the release's image configs, or the image stays unproven.
- For a re-pushed copy the sign-in starts once the log says `the proxy image is proven to be this release's`.
- Otherwise it says `is not proven` with a `cause` (see [A proxy image mirror](../runner-registration.md#a-proxy-image-mirror)), or `not yet proven` while the mirror cannot be read.

### One image per architecture

If your mirror cannot hold an index, name each architecture. A run on an arm64 runner uses the `@arm64` entry, and every other run uses the plain one:

```json
{"claude-code": "<mirror>/agent-claude-code:<tag>",
 "claude-code@arm64": "<mirror>/agent-claude-code:<tag>-arm64"}
```

The emulation warning and the `runner_arch_images` row of `GET /api/v1/setup/status` name the image, its digest and platform from the local image store, and whether the digest is an index (or that the store cannot tell). Both give the fix. See also [Multi-arch images](../adoption/corp-image-authoring.md#multi-arch-images) for authoring images from our bases.

## The image a run's harnesses start from

- A New Run request's image comes from its harnesses: the agent base image for none, and a harness's own image for one. Otherwise it is the smallest image declared for the set, under a `WARDYN_AGENT_IMAGES` key that joins sorted harness ids with `+`.
- A harness no image here carries is refused (`harness_not_installed`). On a published install Claude Code maps to the agent base image, so it is not installed.
- Migration `0164_run_harnesses` records each run's harnesses. A split-role install grants the app role `SELECT, INSERT` on `run_harnesses`, and `UPDATE` too once `WARDYN_MULTI_AGENT_TASKS` is on (migration `0203`: person erasure blanks an agent's own task).

### Offering two harnesses in one run

- A published install declares no image for two harnesses, so New Run refuses Claude Code with Codex there (`harness_set_no_image`) until an operator builds and declares one.
- Build it with `make agent-image-harnesses`: Claude Code with Codex, a local build only ([deploy/images/README.md](../../deploy/images/README.md#harness-set-image-harnesses)).
- Declare it under the `+` key and restart wardynd: `WARDYN_AGENT_IMAGES='{"claude-code+codex-cli":"wardyn/agent-harnesses:local"}'`. On Kubernetes, push it to a registry the cluster pulls from and declare that reference.
- `GET /api/v1/setup/status` lists each declared set in `harness_sets`. Dispatch names the run's set for the image's launcher in `WARDYN_HARNESSES` and `WARDYN_START_HARNESS` ([ENV.md](../ENV.md)).
- An AWS sign-in provider (`bedrock_sso`) serves only a run's primary harness, the one it starts or else lists first; on any other harness the run is refused.
