# Licensing

The one page to read if you are evaluating Wardyn for use inside an organisation.

## The short answer

Wardyn is licensed under the **Apache License, Version 2.0**. It is free for anyone
to use, for any purpose, including commercial purposes, at no charge.

That means, explicitly:

- **Free for individuals and free for enterprises**, at any scale. There are no
  seat limits, no node limits, no run limits, and no usage tiers.
- **No fee for the software.** There is no paid edition, no open-core
  split, no feature held back behind a licence key. Every
  control the project documents is in this repository and runs on your
  infrastructure, or it does not run.
- **No registration, no activation, no phone-home.** The product contains no
  licence-key, entitlement, seat-limit, or billing logic, and no analytics or
  telemetry SDK of any kind. Nothing in Wardyn reports your usage to anyone.
- **You may run it internally, modify it, embed it in your own product, and offer
  it as a service**, without asking us and without owing us anything. Apache-2.0
  §2 grants that directly.
- **You may redistribute it**, provided you carry the licence and notices with it —
  see [Obligations](#obligations-if-you-redistribute-wardyn) below.

## What can and cannot change later

This section is not legal advice; the [Apache-2.0 licence text](LICENSE) governs.
Three separate things are easy to run together:

- **Who owns a contribution.** Wardyn has no CLA. Contributions come in under the
  Developer Certificate of Origin, and each contributor keeps copyright in their own
  work. Nothing assigns copyright to the maintainer or to anyone else.
- **What stays granted.** Each contributor licenses their contribution under
  Apache-2.0, and that grant is irrevocable for the code it covers. Every version
  released to date stays available under Apache-2.0, and anyone may fork from it.
- **What a derivative may carry.** Apache-2.0 sections 2, 4 and 5 grant the right to
  sublicense and distribute, and section 4 lets a derivative work as a whole be
  distributed under other terms, provided the licence's conditions are met for the
  code taken from Wardyn. Any recipient of Wardyn has that right, as the maintainer
  does.

Today the maintainer holds the copyright in nearly all of the code (see
[`PROVENANCE.md`](PROVENANCE.md)), and so can also publish future versions of that
code under other terms. Releases already made keep the terms they were released
under.

## What you get, and what it contains

Wardyn is distributed through four channels:

| channel | what it is |
|---|---|
| **Source** | this git repository |
| **Container images** | `ghcr.io/cjohnstoniv/{wardynd,wardynd-fips,wardyn-proxy,wardyn-runnerd,agent-base,agent-codex-cli,agent-aws-sso,agent-vscode,agent-novnc,agent-novnc-signin}` |
| **CLI binaries** | `wardyn-{linux,darwin}-{amd64,arm64}` and `wardyn-windows-{amd64,arm64}.exe`, attached to each GitHub release with `wardyn-licenses.tar.gz`, the licence texts and notices for them and for the `wardyn-runnerd-*` binaries |
| **Helm chart** | pushed to `oci://ghcr.io/cjohnstoniv/charts` on release; also installable straight from this repo |

`agent-vscode` and `agent-novnc` — the UI-sandbox relay's two apps — publish
with every release; both build `FROM` `agent-base`, never
from the unpublished `agent-claude-code` below. Unlike the vendor CLI, Wardyn
**does** convey what these two contain — a pinned code-server and a minimal X
stack — under those components' own licences; see the next section.
`agent-novnc-signin` builds `FROM` `agent-novnc` and adds Chromium, cage, wayvnc and
fonts-liberation, also under their own licences.

Three more agent Dockerfiles (`claude-code`, `oracle`, `full`) stay **local
build recipes only**: `make agent-images` builds them on your own machine, no
registry publishes them, and a release gate keeps them out of the publish
matrix. What such a build then downloads from a vendor — Anthropic's Claude
Code, a JDK — arrives under **that vendor's** terms, direct from that vendor
to you. Wardyn neither relicenses it nor conveys it; the Dockerfile is a
recipe, not a distribution.

The `harnesses` image (Claude Code and Codex in one sandbox, `make
agent-image-harnesses`) is a local build only, for the same reason: it layers on
`claude-code`.

**Wardyn's own code and its dependencies are permissively licensed, with one
file-level copyleft exception.** Every Go module compiled into the shipped binaries
and every npm package bundled into the console is Apache-2.0, MIT, BSD, ISC, 0BSD
or OFL-1.1, except `@novnc/novnc` (the decoder behind the desktop replay screen).
That package is MPL-2.0, a file-level copyleft licence, and it also carries a few
files under their own notices (an AT&T, Widget Workshop and Poskanzer DES notice,
and the X.Org Open Group and DEC notices). Wardyn ships it unmodified, and the
check refuses a patched or vendored copy. There is no source-available licence and
no unlicensed dependency anywhere in the product. This is enforced on every build, not merely asserted: `make licenses` and
`make npm-license` check every dependency against a single allowlist at
`licenses/ALLOWED-LICENSES.txt` and fail the build on anything else, including a
dependency that declares no licence at all. The MPL-2.0 and notice ids are allowed
for `@novnc/novnc` alone, never for another package.

**The container images additionally contain third-party software that Wardyn does
not license to you**, because an image is an operating system, not just our
binary:

- Every image carries base-image packages under GPL and LGPL (Debian's `bash`,
  `coreutils`, `dpkg`, `apt`; Alpine's `busybox` and `apk-tools`). This is
  ordinary aggregation. The corresponding source offer is in
  [`deploy/images/THIRD-PARTY-GPL.md`](deploy/images/THIRD-PARTY-GPL.md).
- The agent images apt-install `asciinema` (GPL-3.0), executed as a subprocess and
  never linked. Covered by the same source offer.
- `agent-vscode` conveys a pinned, sha256-verified **code-server** (MIT), plus
  its bundled npm dependencies, including `jschardet` (LGPL-2.1+). `agent-novnc`
  conveys a minimal X desktop stack: `x11vnc` (GPL-2.0), `openbox`
  (GPL-2.0-or-later), `websockify` and `noVNC` (LGPL-3.0 / MPL-2.0), and
  `Xvfb`/`xterm` (MIT/X11). Neither is modified, and the same source offer
  covers both, including the one component (`websockify`) syft cannot see
  because it installs from a source tarball rather than a package manager.
- **No published image bundles a proprietary AI coding CLI.** The retired
  `agent-claude-code` image did; it left the release matrix in 0.6.2 and its
  GHCR package was removed on 2026-08-30. Its Dockerfile remains a local build
  recipe, and [`deploy/images/THIRD-PARTY-TERMS.md`](deploy/images/THIRD-PARTY-TERMS.md)
  states the vendor terms that bind anyone who builds and runs it themselves.
  The product images (`wardynd`, `wardynd-fips`, `wardyn-proxy`, `wardyn-runnerd`) contain no such component.

You do not have to take any of this on trust: every release image is
cosign-signed and carries an attested CycloneDX SBOM and build provenance.
The continuous `wardynd:latest` and `:sha-` tags are signed only.
[`docs/VERIFY.md`](docs/VERIFY.md) is the copy-pasteable procedure.

One thing to know before your scanner reads that SBOM. A Vite bundle strips
every `package.json`, so scanning the `wardynd` image finds no npm packages at
all; the release job therefore merges in a scan of `ui/pnpm-lock.yaml`, and a
lockfile records **build-time** dependencies as well as shipped ones. So the
`wardynd` SBOM lists many npm components that are not bundled into the
console, and among the extras are build tools under MPL-2.0
(`lightningcss`), EPL-2.0 (`elkjs`), CC-BY-4.0 (`caniuse-lite`) and one
(`khroma`) that declares no licence in `package.json` (its tarball carries an
MIT text). None of them are in the console bundle, none are executed at
runtime, and none of their terms reach the artifact you receive: a compiler is
not a component. `pnpm licenses list --prod` — which is what `make npm-license`
gates on — is the list of what actually ships. It is MIT, Apache-2.0,
OFL-1.1, ISC and 0BSD, plus `@novnc/novnc` under the MPL-2.0 terms above.

The complete component inventory is in
[`THIRD-PARTY-NOTICES.md`](THIRD-PARTY-NOTICES.md), with verbatim licence texts in
`licenses/texts/`. Both are generated and CI-verified against drift. The images
carry the notices at `/usr/share/doc/wardyn/` and the texts at
`/usr/share/doc/wardyn/licenses/`. The macOS runner package installs them under
`/usr/local/wardyn/share/doc/` (texts in `licenses/` below it), and the CLI
release assets carry the texts in `wardyn-licenses.tar.gz`.

If you redistribute the `wardynd` image, its console contains the `@novnc/novnc`
files as bundled executable JavaScript, so MPL-2.0 applies to you for those files.
Read the licence text for the exact terms. In short, for those files:

- Tell the recipients where the corresponding source is, or how to get it.
- Keep that source obtainable.
- Keep their notices and the licence text.
- Include your own changes to the covered files, if you make any.

Wardyn ships the files unmodified from the `@novnc/novnc` release pinned at 1.7.0
(`ui/package.json`), so for an unmodified distribution the source is that upstream
release.

## Components invoked as separate processes

Some features run third-party tools as separate processes or containers rather
than linking them into Wardyn's binaries. Each is obtained unmodified under its
own licence and is not part of the Wardyn distribution:

- **envbuilder** (`ghcr.io/coder/envbuilder`, Apache-2.0) — workspace image
  builds run the unmodified upstream image as its own container, pinned by tag
  and digest in `internal/envbuild/builder.go` and overridable for air-gapped
  or newer-pin deployments. Wardyn drives it through its documented environment
  interface and links none of its code.
- **asciinema** (GPL-3.0) — terminal recording inside the agent images,
  executed as a subprocess and never linked; its corresponding-source offer is
  in [`deploy/images/THIRD-PARTY-GPL.md`](deploy/images/THIRD-PARTY-GPL.md).

## Obligations if you redistribute Wardyn

Running Wardyn internally imposes nothing on you. If you redistribute it — ship it
to customers, publish a fork, or mirror the images into a registry others pull
from — Apache-2.0 §4 asks four things:

1. Give recipients a copy of the licence.
2. Mark files you changed as changed.
3. Keep the copyright, patent, trademark and attribution notices from the source.
4. Carry the `NOTICE` file's contents.

Copying `LICENSE`, `NOTICE` and `THIRD-PARTY-NOTICES.md` alongside whatever you
ship satisfies all four. If you redistribute the *images*, you also inherit the
GPL source-offer obligation for their base packages and the vendor terms for any
bundled CLI; both files linked above tell you exactly what those cover.

## Patents

Apache-2.0 §3 grants you a patent licence from every contributor, covering their
contributions, for as long as you do not initiate patent litigation over the
software. Permissive licences without a patent grant — MIT, BSD — give you no such
protection. The inbound side is Apache-2.0 §5: a contribution submitted for
inclusion is under the same terms, which is what conveys the patent grant in a
DCO-only project with no CLA.

## Trademarks

Apache-2.0 §6 grants **no** trademark rights. What you may and may not call things
is a separate question, answered in [`TRADEMARKS.md`](TRADEMARKS.md). The short
version: you may say what your software is built on, unmodified redistribution may
keep the name, and modified builds must be renamed.

## Warranty, indemnity, support

Apache-2.0 §§7–8 disclaim warranty and liability, and this project makes no
exception to them. There is no commercial entity behind Wardyn, so there is no
warranty, no indemnity, no support contract and no SLA available to purchase.
Security reports are handled per [`SECURITY.md`](SECURITY.md).

## Export control

Wardyn implements no cryptographic primitive of its own but does use standard
published algorithms via third-party libraries. It also implements VNC (RFC 6143)
and Apple desktop sign-in in tree, using library primitives. See [`docs/EXPORT.md`](docs/EXPORT.md) for
the self-classification and the crypto inventory.

## Data protection

Wardyn collects nothing and transmits nothing to the project or its maintainers.
It has no backend service, no update check, and no usage reporting. There is
consequently no data-processing agreement to sign, because there is no processing
to agree about.

## Disclosed risks

Stated plainly rather than buried, because an evaluator will find them anyway:

- **Status is pre-alpha.** Interfaces are not stable and `README.md` says not to
  run production workloads. That is an honest maturity signal, not a licensing
  restriction — the licence grant above is unconditional regardless.
- **The name is provisional.** Trademark clearance for "Wardyn" is pending, so the
  name and the `github.com/cjohnstoniv/wardyn` module path may change before 1.0.
  If it does, a Go import path change would affect consumers; see `TRADEMARKS.md`.
- **Single maintainer.** Bus factor is one. `GOVERNANCE.md` is candid about it.
- **History was squashed before public release**, so per-file provenance predating
  the initial commit cannot be reconstructed from git. See
  [`PROVENANCE.md`](PROVENANCE.md).

## Questions

Anything not answered here: open a discussion on the repository. For matters your
counsel needs in writing, say so in the issue and it will be addressed in this
file, so the answer is public and durable rather than living in someone's inbox.
