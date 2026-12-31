# envbuild — devcontainer builds (two stages)

- `internal/envbuild` converts a devcontainer.json repository into a runnable workspace image by driving the coder/envbuilder container as a Docker container (not a Go library import), which keeps the envbuilder dependency out of the main module's dependency tree.
- This page is the operator-facing detail; the package comment on [`internal/envbuild/builder.go`](../internal/envbuild/builder.go) carries the short version.

## How to trigger a build

The server must be started with an image builder wired (`-tags docker` +
`WARDYN_ENVBUILD`, see [ENV.md](ENV.md)). Then:

```sh
wardyn run --agent claude-code --task "…" \
  --devcontainer-repo https://github.com/org/env-repo
```

The equivalent API body (POST `/api/v1/runs`):

```json
{"agent":"claude-code","devcontainer_repo":"https://github.com/org/env-repo"}
```

- **Unlike `--repo`, `--devcontainer-repo` takes a full clone URL verbatim — it does NOT expand a bare `<org>/<repo>` slug.**
  - `req.DevcontainerRepo` reaches `BuildDevcontainer` unmodified ([`internal/api/runs_create.go`](../internal/api/runs_create.go)), and `validateBuildInput` ([`internal/envbuild/builder.go`](../internal/envbuild/builder.go)) then rejects anything that does not start with `https://` (see "[Build sandbox](#build-sandbox-untrusted-build-code)" below).
  - So a bare slug like `org/env-repo` fails at build time with "RepoURL scheme not allowed", not a silent fallback.
  - This is a real gap from `--repo`'s own slug-expansion (`repoCloneURL`); pass the full URL until it closes.
- `--devcontainer-repo` is mutually exclusive with `--image` (BYOI), which the server enforces with a 400.
- To build a workspace's image ahead of a run, use `wardyn workspace build <workspace-id>`; `--refresh` rebuilds it ([The build record](#the-build-record)).

> [!WARNING]
> **With NO builder wired the run does not fail: it falls back to the convention image, and the create answer carries a warning that the CLI prints.**
> Check the `image:` line the CLI prints on create: a real build is tagged `wardyn-devcontainer/<run-id>:latest`.

- **A third refusal, since 0.7.2: provider admission.**
  - `devcontainer_repo` runs through the same repository-provider admission gate as `repo`.
  - Every host must be on an enabled provider (or the legacy `scm_hosts` allowlist) before the launch reaches the image builder (`admitRepoSources`, [`internal/api/workspace_admission.go`](../internal/api/workspace_admission.go)).
  - An operator gets `422` (the request is well-formed and the policy refuses it); a member gets `403` (for them this is an authorization boundary, not a body to keep editing).
  - `wardyn run --dry-run` checks the same body without launching.

## Two-stage build

A build is two stages:

1. envbuilder (in an untrusted-code sandbox container) clones/reads the repo, builds the devcontainer image, and PUSHES it to the configured OCI registry (ENVBUILDER_CACHE_REPO + ENVBUILDER_PUSH_IMAGE).
   - kaniko-based envbuilder never talks to a Docker daemon; the registry push is the ONLY delivery mechanism.
   - After the push, ENVBUILDER_INIT_SCRIPT="exit 0" makes the container exit (otherwise envbuilder execs its default init, "sleep infinity", and runs forever — the wait-for-exit would hang until the build timeout).
2. FINALIZE (a host-daemon build: FROM the pushed image + COPY, no untrusted RUN) layers Wardyn's runner tools onto PATH and clears ENTRYPOINT, producing the local image tag the runner exec's/verifies/records into.
   - The finalize stage COPYs everything in the tools dir, so extra tools (e.g. wardyn-scan) may ride along.
   - Only these four are contractually required — agent-run, agent-run-lib.sh, wardyn-rec, wardyn-git-helper — and a tools dir missing any of them fails the build closed (validateToolsDir in [`internal/envbuild/builder.go`](../internal/envbuild/builder.go), listed in [`internal/types/workspace_contract.go`](../internal/types/workspace_contract.go)).
   - Without this the built image lacks Wardyn's binaries and the runner cannot drive it.
   - Build returns this local tag.

The same FINALIZE stage is exposed on its own as FinalizeBase — the
Bring-Your-Own-Image (BYOI) path, which wraps an operator-named base image with
no envbuilder stage at all.

**Concurrent builds get their own push ref.**

- CacheRepo is one field on a long-lived Builder, shared by every build the process runs.
- Stage 1 does not push to that bare repo (which resolves to the shared `:latest`).
- Each call to Build/BuildFromDevcontainerFiles mints a random per-build tag (`Builder.newPushRef`) and tells envbuilder to push there instead (`ENVBUILDER_CACHE_REPO=<CacheRepo>:<tag>`).
- Two workspaces building at once therefore never overwrite each other's push, and no serialization is needed.

**The image is pulled back by digest, not by tag.**

- Every build that can push to the registry can also move any tag in it, so a tag does not prove what a build pushed.
- Stage 2 reads the digest from the build container's own log (`Pushed <repository>@sha256:…`, `Builder.pushedDigest`) and pulls exactly that image.
- A log that names no digest fails the build. Keep the default envbuilder image and a Docker log driver that `docker logs` can read; the `none` driver does not work.

## Reusing a per-run build

A run that names an image (`--image`) has no workspace to keep its image on. It reuses the image an earlier run of the same creator built from the same inputs:

| Build | Keyed to | Reused when |
|---|---|---|
| Image wrap | the base image's ID (inspected every run), the wrap recipe and every file in the runner-tools directory | the same creator wraps a base with the same ID again |

- The image is tagged `wardyn-byoi/reuse:<key>` and labelled with its key. Wardyn reuses it only while the server that built it keeps running. After a restart the first run for each base wraps again, and an image found under a reuse tag that this server did not build is built over, not used.
- Wardyn refuses to pull `wardyn-byoi/`, `wardyn-devcontainer/` and `wardyn-workspace/`, its own local tags (`dockerutil.PullImage`). An image published under one of those names on Docker Hub is never used, so nobody has to hold them.
- Reuse is per creator, the run's `created_by`. Runs started with the admin token share one creator, and so do the runs of one service identity; another creator's run builds its own copy.
- A wrap still inspects its base and refuses an ONBUILD trigger on every run. When image admission is on, it still checks the base when the run is created.
- A devcontainer repository build (`--devcontainer-repo`) is not reused: it builds on every run, under the run's own tag.
- Wardyn removes a reuse image once it is more than a week old and no run has been started on it for a week. It checks when the server starts and every six hours, and each pass that removes one writes an `image.reuse.reclaim` audit row ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).
- It keeps the image while a run started on it has not ended or keeps its sandbox, while a workspace names it, and while a run launch is about to use it. Docker refuses to remove an image a container still uses.
- It removes only images that runs in this server's database recorded. An image another Wardyn server on the same Docker host built is left, and so is one whose run failed before recording it; remove those with `docker image rm`. A run whose tag is gone builds again.

## The build record

Each workspace image build records what it built from and the image it produced. Per-run builds (`--image`, `--devcontainer-repo`) write only the `run.build` audit row. A run started with `--image` reuses its build as [Reusing a per-run build](#reusing-a-per-run-build) says.

- A record is current only while the workspace row still names the same image and cache key, and the image's local ID still matches (`imageBuildView`).
- A pre-0.9 image, or one whose tag moved, reads as unrecorded. Nothing is back-filled.

| Lane | Pinned when it builds | Recorded | Reads "reproducible" when |
|---|---|---|---|
| Generated devcontainer | Base and each feature by digest. claude-code is fetched at build time and its version and checksum recorded; a rebuild pins them | Base, features with options, installers, the generator salt and the hash of each generated file | The base, every feature and every installer carry a digest, or a version and checksum (`imageBuildResolved`) |
| Registry or BYOI base | The wrap builds FROM the inspected image ID; it records the repository digest when the host has one | Base ref and digest | The digest is present |
| Repo's own devcontainer | Nothing; built verbatim from the repository's default branch, and a named ref is refused | Clone URL without credentials, and ref | Never |

- Every record also carries the lane, cache key, build ID, `reason` (`cache_miss`, `image_missing` or `refresh`), build time, Wardyn version, and the image's ref and ID.
- An input that cannot be resolved is recorded unpinned (empty digest) and the build still succeeds. A lookup that fails or takes longer than `10s` leaves that one input unpinned (`remoteDigestTimeout`).

### Where to read it

- `GET /api/v1/workspaces/{id}/build` returns `record`, `record_sha256` and `reproducible` on a `done` answer, only while the record is current (`withBuildRecord`).
- Below the full read tier, a BYOI record's base ref and digest are blanked (`projectImageBuild`). The image ref stays.
- `wardyn workspace build <id> --status` prints the state, the image and the record hash with "reproducible" or "not reproducible". Add `--json` for the full body.
- Every workspace-image build writes a `run.build` success row carrying the full record and its hash. A cache hit writes a row too, naming the image ID.
- Comparing a workspace's `record_sha256` with the `run.build` row detects a database edit. The comparison is manual, and a row with `cache_warn` has no match to find ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).

### What "reproducible" promises

> A pinned build's rebuild reproduces its recorded inputs or fails naming the input; a build that could not be pinned is recorded and labelled not reproducible.

- Reproducible means the same inputs, not the same bytes: feature scripts and package managers fetch at build time, so a rebuilt image has a new image ID. Toolchain versions are not pinned.
- Nothing signs the record. The first digest is whatever the daemon's registry path returned, and the installer fields are what the build reported about itself.
- Wardyn's envbuilder image and the runner tools are not pinned; the record keeps only `wardyn_version`.

### Rebuild from a record

A rebuild happens when a run launches and the cache key matches but the image is gone from the host (`image_missing`).

| Condition | Outcome |
|---|---|
| Generated lane, record current | Rebuilds from the record's pins and resolves nothing again (`buildGeneratedImage`) |
| A pinned base or feature no longer exists in its registry | No build. The `run.build` failure carries `difference`, and the run starts on the convention image |
| An input the record left unpinned | Floats on the rebuild; the new record stays not reproducible |
| BYOI or repo lane, or no current record | A fresh build. The BYOI wrap uses whichever base the host holds or pulls, and records its digest; it does not reuse the recorded one |

- Before rebuilding, each pinned base and feature is looked up as `<repository>@<digest>`. A registry that does not answer is not a difference; the build runs pinned and the build network decides (`pinnedInputsGone`).
- The failure Detail is the `run.build` error followed by one `: <input> (want <digest>, got not_found)` per difference, joined by `; `:

```text
A pinned input is no longer available; refresh the image to resolve it again: feature:ghcr.io/devcontainers/features/go:1 (want sha256:…, got not_found)
```

- A rebuild never retries with fresh resolution. The fix is a refresh.

### Refresh

A refresh rebuilds from fresh inputs on purpose and replaces the kept image.

```sh
wardyn workspace build <workspace-id> --refresh
```

- The API form is `POST /api/v1/workspaces/{id}/build` with `{"refresh": true}`; an empty body or `{}` is the plain build, and any other field is `400` (`readBuildRefresh`).
- Who: the workspace owner or an admin (`getWorkspaceForWrite`), with the same provider and credential checks as a plain build. Anyone else gets the answer a plain build gives.
- It answers `202` with `building`; read the outcome with `--status` or `GET …/build`. The SDK has `BuildWorkspace` and `GetWorkspaceBuild`.

| Lane | What a refresh does |
|---|---|
| Generated | Resolves the base and features again, and fetches claude-code's current release. No earlier layer is replayed |
| Registry or BYOI base | Pulls the base again (`FinalizeBase` with `forcePull`) and wraps the image it inspected. A pull failure fails the refresh and the kept image stays. The previous base stays on the host |
| Repo's own devcontainer | Rebuilds the repository's default branch |

- **Local-only base.** A base that exists only on this host has no registry copy to pull, so its refresh always fails; build without a refresh to wrap the local image.
- **Build, then swap.** The new image builds under its own tag. The workspace row moves to it only if it still names the image the requester saw (a compare-and-swap in `commitBuiltImage`).
- **Swap applied.** The old image is removed (`removeStaleImage`). One that a container uses, or that a run launch on this server selected and has not yet started from, is kept until removed by hand.
- **Swap lost.** Another build replaced the image first, or the workspace changed owner. The refresh removes its own tag and reports `failed`, with Detail `superseded: another build replaced this workspace's image, or it changed owner, while the refresh ran` (`supersededDetail`). A plain build from the build button that loses the swap does the same.
- **Swap lost at a run's launch.** The run uses the image its launch built, so that image keeps its tag; remove it by hand once the run has ended.
- **Build failure.** The kept image and its record stay, and `GET …/build` reports `failed`.
- **Swap write failed.** The refresh reports `failed` and the new image keeps its tag: the write may have landed, so the workspace may name it.
- Each finished refresh writes one `workspace.image.refresh` audit row naming the requester, the lane, both image IDs and record hashes, and `changed`, the inputs whose digest or version moved. A failed one carries `reason` `superseded` or `build_failed` ([AUDIT-ACTIONS.md](AUDIT-ACTIONS.md)).

### Offline and mirrors

| Condition | Fresh build or refresh | Rebuild from a record |
|---|---|---|
| The daemon cannot resolve a base or feature | That input builds unpinned and the record reads not reproducible; the build still runs | The pre-check is inconclusive; the build runs pinned |
| A pull-through cache answers the upstream names | Pins pass through unchanged | Same |
| Air-gapped, upstream unreachable, no mirror | Fails, as it did before 0.9 | Fails; the builder error names the pinned ref |
| The daemon resolves a digest the build network cannot fetch | Fails like any build | Fails |
| A BYOI base pre-pulled and local only | Wraps the image it inspected; no digest, so not reproducible | Same |
| No builder wired | No build and no record; `GET …/build` answers `none` | Not applicable |

- The daemon's `registry-mirrors` setting covers `docker.io` only. For `mcr.microsoft.com` and `ghcr.io` a private mirror works only by answering those names, as a pull-through cache or a network redirect.

## Wrap-only (why FINALIZE can run unsandboxed)

- FINALIZE runs on the host daemon, outside the untrusted-build sandbox and outside every confinement tier.
- That is only safe because it is wrap-ONLY: a FROM + COPY adds layers and executes nothing the base image controls.
- Docker's ONBUILD would break exactly that property — triggers baked into a base fire when it is used as a FROM, so an `ONBUILD RUN curl … | sh` in a hostile or compromised base is host-side, build-time RCE.
- The daemon offers no flag to suppress triggers and does not report them in the build stream, so Builder preflights the base with ImageInspect and REFUSES to wrap one that declares any (assertWrapSafeBase).
- Builder, not the daemon's PullParent, pulls the base, and a BYOI wrap builds FROM the inspected image ID: a tag moved in between cannot swap the image.

## Base-image trust (BYOI)

- Wrapping is not vetting.
- Beyond the ONBUILD refusal, the CONTENT of a BYOI base is trusted-by-the-operator: Wardyn does not scan it, and a base ref may be a mutable tag or a digest-pinned ref (repo@sha256:...).
- Pinning is honored end-to-end — a pre-pulled digest base matches without a registry round-trip — and is the recommended operator practice, but it is NOT enforced.
- A tag is resolved at wrap time, so what it points at is the operator's call.
- What the base's content cannot reach is the host: it only ever executes later, inside the run's confinement tier.
- A pre-wrapped image is the other way round: not wrapped, pinned by digest, and checked on the cluster
  before it runs. See [deploy/images/README.md](../deploy/images/README.md#pre-wrapped-image).
- See [threatmodel/THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5 (residual 13).

A generated recipe is deterministic, not a lock: the base tag, the `:1` feature tags and the claude-code `/stable` channel resolve at build time, and a kept image is not refreshed. What the cache key identifies, and when an image is reused or rebuilt, is in [build-images.md](operations/build-images.md#every-generated-image-carries-claude-code-nothing-bakes-codex-cli); see [threatmodel/THREAT-MODEL.md](../threatmodel/THREAT-MODEL.md) §5 (residual 13).

**A BYOI base and `WARDYN_TRUSTED_CA_FILE` interact.**

- When the operator sets that knob ([docs/OPERATIONS.md](OPERATIONS.md#corporate-tls-inspection-root) § "Corporate TLS-inspection root"), a run's sandbox env carries the corporate PEM regardless of whether Wardyn's own TLS-MITM is active for that run.
- `agent-run-lib.sh`'s `install_mitm_ca` already warns "proxy-CA-only" when no system CA-bundle path exists in the image.
- On that BYOI shape, OpenSSL-shaped clients (curl, Python, Ruby) lose public trust entirely once the knob is set, since there is no system bundle left to fall back to.
- The published images all carry one and are unaffected.
- Named ceiling, accepted and documented — not solved.

## Envbuilder environment variables used

| Variable | Meaning |
|---|---|
| ENVBUILDER_GIT_URL | repository URL to clone (git path only; omitted for the local-context path, which builds from a bind-mounted folder) |
| ENVBUILDER_GIT_REF | not supported by the pinned builder; a build that names a ref is refused |
| ENVBUILDER_DEVCONTAINER_PATH | not set: the pinned builder ignores it, so a build that names a devcontainer path is refused |
| ENVBUILDER_WORKSPACE_FOLDER | build-context folder (local-context path: the bind-mounted generated files) |
| ENVBUILDER_CACHE_REPO | OCI registry ref to push the built image to (required; delivery is via this push) |
|  | Set to Builder.CacheRepo PLUS a random per-build tag (`<CacheRepo>:<uuid>`), never the bare repo — see "Concurrent builds get their own push ref" above |
| ENVBUILDER_PUSH_IMAGE | "true"; make envbuilder push the built image to ENVBUILDER_CACHE_REPO |
| ENVBUILDER_INIT_SCRIPT | "exit 0"; make the post-build exec return so the build container exits after the push instead of idling forever |
| ENVBUILDER_INSECURE | "true" when WARDYN_ENVBUILD_REGISTRY_INSECURE opts in (see "[Build sandbox](#build-sandbox-untrusted-build-code)" below); skips TLS verification for EVERY registry envbuilder talks to (push, pull, cache probe alike — envbuilder exposes no narrower per-registry form) |
|  | Omitted (envbuilder's own default: verify) otherwise |

> [!NOTE]
> Note: there is NO ENVBUILDER_IMAGE_DEST — that variable does not exist in any envbuilder release and was silently ignored.
> Delivery is the registry push, not a local-daemon commit.

## Build sandbox (UNTRUSTED build code)

- Building an image from a devcontainer/Dockerfile executes attacker-controlled instructions — Dockerfile RUN steps, devcontainer "features" install scripts, and onCreate/updateContent commands — inside the build.
- For a tool whose whole premise is confinement, that build must be treated as untrusted-code execution and its blast radius minimised.

Builder applies, by default:

- Image delivery is the daemonless registry PUSH path (CacheRepo) and otherwise FAILS CLOSED. No Docker socket is ever mounted into the build container: kaniko-based envbuilder pushes to the registry and never talks to dockerd, so a socket mount would grant a trivial host-root escape for zero function.
- Build-time NETWORK defaults to "none" (Builder.BuildNetwork / WARDYN_ENVBUILD_BUILD_NETWORK).
  - The untrusted build code gets no network reachability — no exfiltration, no SSRF to host-local services, no fetching of second-stage payloads — unless an operator explicitly opts in.
  - **Never set this to "host"** on a deployment that also publishes anything loopback-only for its own convenience (the compose stack's control-plane Postgres and admin API, for instance).
  - "host" puts the untrusted build in the SAME network namespace as the operator, with the SAME reach to whatever is bound to 127.0.0.1 — including default demo credentials published in this repo.
  - The compose stack instead defaults this to a DEDICATED wardyn-envbuild bridge, deliberately NOT the wardyn-internal bridge that postgres/dex/wardynd's admin API sit on.
  - Since a bridge peer can dial another compose service by name/port even without loopback reach.
  - An earlier revision of this stack made that mistake, sharing wardyn-internal with the build container.
  - The build container reaches its own registry sidecar by compose service name (`registry:5000`), which is multi-homed onto both networks so it stays reachable without widening the build container's peers.
  - WARDYN_ENVBUILD_REGISTRY_INSECURE tells envbuilder that registry has no TLS to verify, since a non-loopback address gets no automatic exemption from that check.
  - A repo's OWN devcontainer build still runs on whatever network is configured — this bounds where the build container reaches, not what a devcontainer explicitly configured to reach it does with that reachability.
- Privileges are dropped: CapDrop ALL + no-new-privileges.
- Resource caps (memory, swap-disabled, CPU, PID limit) bound the DoS / blast-radius surface.
  - A build fails closed, before it starts, when the Docker daemon's create response says it discarded a requested limit (a warning containing "discard", as on a host without delegated cgroup controllers).
  - Builds do not honour `WARDYN_ALLOW_UNENFORCEABLE_CAPS`.
  - Residual: the check is a substring match, so a daemon that words a discard differently fails open; swap ("Memory limited without swap.") is not checked.
  - An optional StorageOpt "size" cap (WARDYN_ENVBUILD_MAX_CONTEXT_MB) bounds the build's writable layer where the storage driver supports per-container quotas.
- Input validation:
  - a git-URL scheme allowlist (only https://; git://, file://, ssh://, scp-like, and ext::/<helper>:: transports are rejected). `git://` is refused because it is neither encrypted nor authenticated: anyone on the network path could replace what the build runs.
  - length bounds on all inputs, and the refusal of any named ref or devcontainer path, which the pinned builder honours neither of.

## Residual (NOT fully closed)

In the envbuilder-as-container model the untrusted RUN/feature/onCreate steps
still execute inside the build container's namespaces. Three gaps remain:

- Network: envbuilder needs the network to clone, to pull base images, and to PUSH the built image to the cache registry.
  - So a *functional* build requires opting BuildNetwork into a network — at which point the RUN steps share that same network.
  - Isolating RUN-step egress from the clone/pull/push traffic requires a BuildKit-style builder that applies --network=none to RUN only (future).
- Registry: the compose registry has no authentication, so a build can read every image still in it, and can delete or overwrite another build's tag. An overwritten tag is not used; a deleted image fails that other build.
- The build context is the repo envbuilder clones itself, so it cannot be measured or symlink-resolved on the host before the build.
  - The size bound is enforced at runtime via StorageOpt rather than pre-clone.

- Fully isolating the build (untrusted RUN steps with no host/daemon trust) requires a rootless/microVM builder (e.g. BuildKit rootless, or a microVM such as Firecracker/Kata).
- That is intentionally out of scope here to avoid a hard dependency on a new external tool; the controls above minimise the blast radius of the residual.

## Limitations

- A CacheRepo (writable OCI registry repository) is REQUIRED. envbuilder pushes the built image there and the finalize stage layers Wardyn's runner tools on top; with no registry there is no delivery path and Build fails closed. There is no local-daemon-commit path.
- The FINAL image ref envbuilder pushes to is under Wardyn's control (a random per-build tag on CacheRepo).
  - See "Concurrent builds get their own push ref" above.
  - If a registry ever fails to expose the final push at the exact ref Wardyn told envbuilder to use, WARDYN_ENVBUILD_PUSHED_REF overrides the REPOSITORY ADDRESS the finalize stage pulls from
  - (e.g. a host-loopback path to a registry the build container reaches by service name — the compose stack's own use).
  - The pushed digest is still appended on top of that override.
  - See Builder.pushedBaseRef.
  - After each build wardynd deletes that per-build tag from the registry, at CacheRepo's address or the override's (best effort: a registry that needs credentials keeps it).
  - Deleting a tag frees no disk. Reclaim it with the registry's own collector, while no build runs: `docker compose exec registry registry garbage-collect --delete-untagged /etc/distribution/config.yml`.
  - A real-registry TestBuild_SmokeDockerd validates the exact ref.
- envbuilder's layer cache is not used. Each build pushes under its own tag (`<CacheRepo>:<build-uuid>`), which kaniko cannot use as a cache repository, so every build logs a non-fatal cache-upload error per layer and fetches every layer fresh.
  - A shared cache would let one build replace the layers every other build replays, and the build registry is unauthenticated, so Wardyn does not share one.
- Build logs are streamed to the io.Writer supplied in BuildSpec.LogSink. If LogSink is nil, the Builder's DefaultLogSink takes over; only when both are nil is build output discarded.
- The build container itself is always removed on completion or timeout, regardless of success or failure (fail closed on orphaned containers).
- Run one `wardynd` with envbuild per Docker host. A build drops its local reference to the pushed base when it ends.
  - Only builds in the same process are counted, so a second server can remove a base another's build still needs.
  - That build fails, and can be run again.
