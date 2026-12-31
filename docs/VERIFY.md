# Verifying what you pulled

- Every Wardyn **release** image is signed, carries an SBOM you can read, and records how it was built.
- This page is how you check that yourself, without trusting this page.

> [!IMPORTANT]
> Wardyn also publishes a *continuous* lane, on different terms — see ["The continuous lane"](#the-continuous-lane) before you verify a `:sha-…` tag with anything on this page.

- Nothing here needs an account, a token, or a GitHub login, except the two `gh` commands: the build-provenance check in [step 3](#3-verify-the-build-provenance) and the asset download in [step 5](#5-verify-the-release-assets).

## What is published

| image | contains |
|---|---|
| `ghcr.io/cjohnstoniv/wardynd` | the control plane (distroless) |
| `ghcr.io/cjohnstoniv/wardynd-fips` | the control plane built against a pinned Go cryptographic module snapshot (distroless); see [Secrets and keys](operations/secrets-and-keys.md) |
| `ghcr.io/cjohnstoniv/wardyn-proxy` | the egress proxy (distroless) |
| `ghcr.io/cjohnstoniv/wardyn-runnerd` | the Kubernetes runner daemon (`deploy/helm/wardyn-runnerd`) |
| `ghcr.io/cjohnstoniv/agent-base` | the agent runner contract, **no coding agent** |
| `ghcr.io/cjohnstoniv/agent-codex-cli` | agent-base + OpenAI Codex CLI (Apache-2.0) |
| `ghcr.io/cjohnstoniv/agent-aws-sso` | agent-base + AWS CLI v2, for the SSO login flow |
| `ghcr.io/cjohnstoniv/agent-vscode` | agent-base + code-server, for the UI-sandbox relay |
| `ghcr.io/cjohnstoniv/agent-novnc` | agent-base + a minimal X/noVNC desktop, for the UI-sandbox relay |
| `ghcr.io/cjohnstoniv/agent-novnc-signin` | agent-novnc plus desktop sign-ins (`WARDYN_DESKTOP_SIGNINS=on`) |
| `ghcr.io/cjohnstoniv/charts/wardyn` | the Helm chart, as an OCI artifact |
| `ghcr.io/cjohnstoniv/charts/wardyn-runnerd` | the Kubernetes runner chart, as an OCI artifact, signed the same way |

- The `-fips` image's limits for post-quantum signatures, and the fact that only `wardynd` has a FIPS build, are in [POST-QUANTUM.md](POST-QUANTUM.md#fips-builds).

> [!NOTE]
> There is deliberately **no published image containing Anthropic's Claude Code CLI** — it is not open source, and its terms are not even readable from inside an image that bundles it.
> Build that one locally with `make agent-images`; you then install the vendor CLI under your own agreement with Anthropic.
> See [`deploy/images/THIRD-PARTY-TERMS.md`](../deploy/images/THIRD-PARTY-TERMS.md).

## 0. Pick the version you are verifying

- Every command below is parameterised on `$WARDYN_VERSION`.
- Set it once, in the shell you are about to paste into.
- A stale literal in a doc is how `cosign verify` ends up answering `MANIFEST_UNKNOWN` for a tag that was never published — which reads like a verification failure and is not one:

```sh
# The newest release not marked pre-release (a pre-release is not picked; set WARDYN_VERSION by hand to verify one).
# If there is none the lookup fails and the guard below refuses to install unpinned.
WARDYN_VERSION=$(curl -fsSL "https://api.github.com/repos/cjohnstoniv/wardyn/releases/latest" \
                 | sed -n 's/.*"tag_name": *"v\([^"]*\)".*/\1/p' | head -1)
: "${WARDYN_VERSION:?could not resolve a version — set it by hand to the version you are checking}"
```

- Or set it by hand to the release you actually pulled — `wardyn --version` prints it, and it is the `version` field of `GET /healthz`.
- The image tag and the release tag are the same number; only the git tag carries the `v`.
- What is published is listed at <https://github.com/cjohnstoniv/wardyn/pkgs/container/wardynd>, and a tag that is not there has no signature to verify.

## 1. Verify the signature

- Signing is keyless (Sigstore): there is no public key to distribute, and no private key for anyone to steal.
- What you verify instead is *which workflow, in which repository, at which tag* produced the image.

```sh
cosign verify \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/cjohnstoniv/wardynd:${WARDYN_VERSION}"
```

- Read the identity before you copy it.
- It is the whole check: it says the image was signed by *this repo's release workflow, run for exactly the tag you are verifying* (`v${WARDYN_VERSION}`).
- It is an exact match, not a pattern, so a signature made for any other release tag does not verify, and neither does one verified against some other identity.
- A release promoted from an earlier build carries a signature for its own tag, because a promotion is dispatched on the release tag.
- If a command here fails for a tag you trust, do not loosen the identity to a pattern, report it.
- wardynd can enforce the same identity for you at run create: signer `wardyn-release` in [image signature checks](operations/image-signature-checks.md).

## 2. Read the SBOM

- The image's own component inventory, attested to its digest:

```sh
cosign verify-attestation --type cyclonedx \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/cjohnstoniv/wardynd:${WARDYN_VERSION}" \
  | jq -r '.payload' | base64 -d | jq '.predicate.components[] | {name, version, licenses}'
```

- A signature proves *who built* an image.
- It says nothing about what is inside one.
- The attestation is what makes it say something — verify both, or the second question is still open.

## 3. Verify the build provenance

- How it was built, in the format GitHub's own tooling reads:
- `gh attestation verify` is a GitHub CLI command, so it needs the CLI signed in (`gh auth login`) or `GH_TOKEN` set; by default it fetches the attestation from the GitHub API.

```sh
gh attestation verify "oci://ghcr.io/cjohnstoniv/wardynd:${WARDYN_VERSION}" --repo cjohnstoniv/wardyn
```

## 4. Verify the Helm chart

- The chart is an OCI artifact signed by the same workflow:

```sh
cosign verify \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/cjohnstoniv/charts/wardyn:${WARDYN_VERSION}"
```

- The runner chart is signed by the same workflow, so verify it by digest the same way:

```sh
digest="$(docker buildx imagetools inspect "ghcr.io/cjohnstoniv/charts/wardyn-runnerd:${WARDYN_VERSION}" --format '{{json .Manifest.Digest}}' | tr -d '"')"
cosign verify \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "ghcr.io/cjohnstoniv/charts/wardyn-runnerd@${digest}"
```

- Then install it directly — `oci://` is native Helm, no `helm repo add`:

```sh
kubectl create namespace wardyn
kubectl -n wardyn create secret generic wardyn-auth \
  --from-literal=admin-token="$(openssl rand -hex 20)"
kubectl -n wardyn create secret generic wardyn-postgres-dsn \
  --from-literal=dsn="<your Postgres DSN>" \
  --from-literal=age-key="$(docker run --rm ghcr.io/cjohnstoniv/wardynd:${WARDYN_VERSION} -gen-age-key)"

helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version "${WARDYN_VERSION}" \
  --namespace wardyn \
  --set auth.adminToken.secretRef.name=wardyn-auth \
  --set postgres.dsn.secretRef.name=wardyn-postgres-dsn \
  --set secrets.ageKeyFromSecret=true
```

## 5. Verify the release assets

- Each release carries the per-image SBOMs, `THIRD-PARTY-NOTICES.md`, `LICENSE`, `NOTICE`, `install.sh`, the six `wardyn-<os>-<arch>` CLI binaries, the four `wardyn-runnerd-<os>-<arch>` runner binaries, `wardyn-runner-units.tar.gz`, and a signed `SHA256SUMS` — `release.yml`'s `release-assets` job fails the release unless every one of them landed.
- `install-cli.sh`, `install-cli.ps1`, the macOS runner package `wardyn-runnerd.pkg` (from 0.10.0 with the `wardyn` CLI) and `wardyn-licenses.tar.gz` (the licence texts for the binaries) and, from 0.12.3, `docker-compose.yaml` (the file `install.sh` runs) are release assets too, all under the same `SHA256SUMS`.
- `gh release download` is a GitHub CLI command too, so it needs the same sign-in; the assets are also plain downloads at `https://github.com/cjohnstoniv/wardyn/releases/download/v${WARDYN_VERSION}/<asset>`.

```sh
set -eu   # in a script: a failed step ends it non-zero
gh release download "v${WARDYN_VERSION}" --repo cjohnstoniv/wardyn
cosign verify-blob \
  --certificate SHA256SUMS.pem --signature SHA256SUMS.sig \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
sha256sum -c SHA256SUMS   # macOS: shasum -a 256 -c SHA256SUMS
```

Run these lines as a script, not pasted into your own shell. `set -eu` stops at the first failed step, so a manifest that fails its signature check, or a file that fails its checksum, ends the script with a non-zero exit.

From 0.10.0, `SHA256SUMS.sigstore.json` carries the same signature as a Sigstore bundle:

```sh
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v${WARDYN_VERSION}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

## 6. What the one-line installer checks — and what it leaves to you

> [!IMPORTANT]
> `install.sh` is not a shorter way to run the steps above.
> It checks two files, the CLI and the compose file, and both checks are **same-origin**:

- **The CLI binary** it puts on your PATH is hashed (`sha256_hex`) against a `SHA256SUMS` fetched from the *same* `releases/download/<tag>/` base as the binary itself, and `install_cli` dies on a mismatch rather than installing it unverified.
  - That catches a truncated download or the wrong asset.
  - It cannot catch a tampered release, which would serve a matching `SHA256SUMS` — and the installer never fetches `SHA256SUMS.sig` or `SHA256SUMS.pem`.
  - The `cosign verify-blob` in step 5 is **yours** to run; nothing in the installer runs cosign.
- **The images it does pull** — `wardynd`, and the third-party `postgres` and `registry`, which are the only three services in the compose file's default profile — arrive by *tag* (`docker compose pull`).
  - See the next bullet for the four that do not arrive at all.
  - They are cosign-verifi**able** — that is step 1 — and the installer verifies none of them.
  - On a fresh install the first foreign code to execute on your machine is in fact the `wardynd` image's `-gen-age-key` entrypoint, which the installer runs to mint your secret-store key *before* `docker compose up`.
- **Four of the images do not arrive at install time at all.**
  - `docker compose pull` resolves only the three default-profile services (`wardynd`, `postgres`, `registry`).
  - The proxy sidecar (`WARDYN_PROXY_IMAGE`) and the three agent images the installer registers in `WARDYN_AGENT_IMAGES` (`agent-base`, `agent-codex-cli`, `agent-aws-sso`) are pulled by **wardynd itself, at your first run**, long after the install transcript scrolled past.
  - They carry the same release tag and verify exactly the same way, so run step 1 against each of them too.
  - The installer's "Pulling images" line covers neither the pull nor the verification of these four.
- **From a clone, `make setup` also runs published code on the host itself.**
  - Its pull-first path fetches the same five release images and then copies the host-native `wardyn` CLI out of the `wardynd` image to `bin/wardyn` and **executes it outside any container** to detect your host's proxy settings (`seed_host_proxy`, [`scripts/up.sh`](../scripts/up.sh)).
  - No confinement applies to that process.
  - Since 0.7 that path runs `cosign verify` + `cosign verify-attestation` itself when `cosign` is on your PATH, refuses an image that fails, and says plainly that nothing was checked when it is not.
  - `WARDYN_BUILD_LOCAL=1` skips the pull entirely and builds from your own tree.
- **The compose file** — [`deploy/compose/docker-compose.yaml`](../deploy/compose/docker-compose.yaml), which decides which images run, which ports publish on which interface, whether `WARDYN_LOCAL_MODE` is on, and what is bind-mounted.
  - From 0.12.3 it is a release asset. The installer hashes it against the release's `SHA256SUMS`, and stops with nothing replaced when they differ or the list does not name it.
  - So a moved release tag cannot change it. A tampered release still can, as for the CLI.
  - It stays at `~/.wardyn/docker-compose.yaml`, unchanged, for you to read and to compare with a `SHA256SUMS` you verified in step 5.
  - A release before 0.12.3 has no such asset. The installer then takes the file from the release tag over TLS, with no check, and says so.
- **The Claude Code image, only if you say yes to the installer's offer to build it.**
  - The installer fetches the release tag's source archive from `github.com/<repo>/archive/refs/tags/<tag>.tar.gz` over TLS with **no digest check**, because that archive is not among the signed release assets.
  - `docker build` then runs that archive's Dockerfile on your machine.
  - The resulting `wardyn/agent-claude-code:local` is built locally, so it is unsigned and has no SBOM for steps 1-5 to check.
  - The installer deletes the archive once the build ends.

> [!NOTE]
> None of that is hidden: it is published as an accepted risk ([`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md) §5, residual 32) rather than quietly verified.
> `curl … | sh` is a decision to trust this project's release origin for one command.
> Steps 1-5 are how you check afterwards that it deserved it, and every artifact the installer fetched is still on disk to check *against* — except that source archive, which is deleted after the build.

## 7. If your scanner flags GO-2026-5932

- It will, and it is a false positive that we have written down rather than suppressed.
- `golang.org/x/crypto/openpgp` is unmaintained with no fix available, and the `golang.org/x/crypto` *module* is in our build — but the `openpgp` *subpackage* is not imported by Wardyn or by anything Wardyn calls.
- `govulncheck`'s call-graph analysis reports zero affected symbols on every push.
- Rather than ask you to take that on trust, it ships as a machine-readable [OpenVEX statement](../security/vex/wardyn.openvex.json) (`not_affected` / `vulnerable_code_not_present`) that most scanners can consume directly.
- The full reasoning is in [`threatmodel/THREAT-MODEL.md`](../threatmodel/THREAT-MODEL.md).

## What install-cli checks

`install-cli.sh` and `install-cli.ps1` install the `wardyn` CLI only ([the ranked install paths](runner-registration.md#install-the-cli)). They check two things, and they say which ran:

| Check | When | What it proves |
|---|---|---|
| SHA-256 of the binary against `SHA256SUMS` from the same base, matched on the exact file name | always; a mismatch refuses and installs nothing | The download is not broken. It does not catch a tampered release, because whoever controls that origin also serves a matching `SHA256SUMS` |
| `cosign verify-blob` of `SHA256SUMS` with `SHA256SUMS.sig` and `SHA256SUMS.pem`, against the identity `https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/v<version>` and issuer `https://token.actions.githubusercontent.com` | when `cosign` is on `PATH`; a failure refuses | The release workflow for that tag signed the checksums, wherever the bytes came from. The Sigstore trust root came with cosign, not from the origin |

- Without cosign the script prints `signature: not checked (cosign not found)`; `--require-signature` (`-RequireSignature`) turns that into a refusal.
- A script piped from the same origin also names the identity it checks, so for a piped run that identity line is what you check by hand.
- A mirror (`--artifact-base`, or the server's `WARDYN_CLI_ARTIFACT_BASE`) is trusted as the console is, because it serves the script. Its checksum file catches corruption only; cosign still checks the release signature.
- `--ca-file` goes to curl, and to cosign through `SSL_CERT_FILE` for that child alone. The script keeps no copy.
- The installed CLI does not check its own signature. `wardyn runner install` and `wardyn runner upgrade` verify the runner binary against `SHA256SUMS.sigstore.json` ([how](runner-registration.md#wardyn-runner-install-and-wardyn-runner-upgrade)).

## The continuous lane

- Everything above is about **release** images — the ten `vX.Y.Z`-tagged images `release.yml` publishes.
- A second lane publishes each push to `main` once CI passes on it: [`.github/workflows/publish-image.yml`](../.github/workflows/publish-image.yml) builds `wardynd` alone and pushes `ghcr.io/cjohnstoniv/wardynd:sha-<short-sha>`.
- Before the tag names a digest, that lane runs the version command of the two amd64 CLIs in the image, checks every copied-out binary for the revision text, and signs the digest.
- `wardynd:latest` is not in this lane. From 0.12.3 it names the newest final release.

Those tags are **signed but not attested**, and their signature is under a different identity:

- **Signed.** The workflow runs `cosign sign --yes` on the pushed digest, keyless, before any name moves to it.
- **No SBOM, no provenance.** It runs no `cosign attest` and no `attest-build-provenance` step, so §2 and §3 above have nothing to fetch for these tags — `cosign verify-attestation` finds no attestation, which is the expected answer, not a tampering signal.
- **A different certificate identity.** The identity every command on this page uses is pinned to `release.yml@refs/tags/v${WARDYN_VERSION}` and structurally cannot match a `main`-push signature. Verify a continuous tag with its own:

  ```sh
  cosign verify ghcr.io/cjohnstoniv/wardynd:sha-<short-sha> \
    --certificate-identity-regexp '^https://github\.com/cjohnstoniv/wardyn/\.github/workflows/publish-image\.yml@refs/heads/main$' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
  ```

- The desktop tier does not use this lane: [`deploy/desktop/install.sh`](../deploy/desktop/install.sh) and its launcher default to their own release's tag.
- If you need an SBOM and provenance for what you run, run a release tag.

## If verification fails

> [!WARNING]
> Do not run the image.
> Open a security advisory — [`SECURITY.md`](../SECURITY.md) has the process.
> A verification failure is either a real supply-chain problem or a bug in what this page tells you to run, and both are worth hearing about.
