# wardyn/agent-vscode: agent-base plus a pinned, sha256-verified code-server,
# so a run's policy can declare a "vscode" UI app (RunPolicySpec.ui_apps) and
# relay a real browser IDE over the governed UI gateway (Workstream D,
# internal/api/uigateway.go) — no new substrate code, no new network path out
# of the sandbox. The launcher below only execs code-server; it never calls a
# coding-agent CLI.
#
# `ARG BASE_IMAGE=wardyn/agent-base:local` (built by deploy/images/base/
# Dockerfile, NOT digest-pinned — a locally-built image tag): agent-base is
# the image contract with no vendor CLI, and it is what this project actually
# publishes. `FROM wardyn/agent-claude-code:local` would bundle Anthropic's
# proprietary Claude Code CLI, whose licence file ships in neither the image
# nor this repository — LICENSING.md's claim that no published image bundles
# one depends on this default staying agent-base. A developer checkout that
# wants `claude` available in the vscode terminal restores it explicitly:
#   make agent-image-vscode BASE_IMAGE=wardyn/agent-claude-code:local
# (build the vendor base first with `make agent-images-core`).
#
# IMAGE CONTRACT (all agent images must satisfy these — see
# deploy/images/README.md): inherited from the base image. This stage adds
# nothing that changes it — no ENTRYPOINT, same USER agent (uid 1000).
ARG BASE_IMAGE=wardyn/agent-base:local
FROM ${BASE_IMAGE}

# Published (release.yml's images-ui-sandbox job, #141). agent-base already
# carries these two COPYs, but scripts/check-image-pins.sh's licence-file gate
# reads each PUBLISHED Dockerfile's own text, not what an inherited layer
# happens to contain, so a published stage restates them. The licences label
# extends the inherited base expression with what THIS stage adds: code-server
# (MIT).
COPY LICENSE NOTICE THIRD-PARTY-NOTICES.md LICENSING.md /usr/share/doc/wardyn/
COPY licenses/texts/ /usr/share/doc/wardyn/licenses/
LABEL org.opencontainers.image.title="agent-vscode" \
      org.opencontainers.image.description="Wardyn agent image: agent-base plus code-server" \
      org.opencontainers.image.licenses="Apache-2.0 AND GPL-3.0-or-later AND MIT" \
      org.opencontainers.image.source="https://github.com/cjohnstoniv/wardyn"

USER root

# code-server release tarball, sha256-verified against a checksum computed
# from the official GitHub release asset at build-pin time (coder/code-server
# publishes no separate checksums file for this asset, unlike claude-code's
# manifest.json or aws-sso's GPG signature — pinning our own known-good sum is
# the equivalent bar: a version bump means re-downloading the new tarball,
# recomputing its sha256, and updating both entries below; a mismatch fails
# the build closed, never silently).
ARG CODE_SERVER_VERSION=4.141.1
ARG TARGETARCH
# shell-quote inside code-server, replaced with the fixed
# release. code-server 4.141.1 (checked 2026-10-27 on both arches) still
# bundles shell-quote 1.10.0 in
# lib/vscode/node_modules (CVE-2026-102422, CRITICAL; fixed in 1.11.0), so a
# code-server bump cannot clear it. The module is plain JavaScript with no
# dependencies and no install script, so the registry tarball unpacked in
# place of the bundled copy is the whole install: no npm at build time. Its
# sha256 is computed from the registry tarball at build-pin time, like
# the sums above (that tarball's sha512 matched the integrity the registry
# publishes). It happens in the same RUN as the code-server install, so no
# image layer carries 1.10.0. The lines refuse any bundled version other
# than 1.10.0: a changed bundle requires re-inspecting both the module
# and the embedded-code tracking below before removing the replacement.
# The bundled @devcontainers/cli also inlines its own copy; #1904 and the
# parent README track it separately. Replacing this module does not fix it.
ARG SHELL_QUOTE_VERSION=1.11.0
ARG SHELL_QUOTE_SHA256=028be526afacb2bf5c6c008a95d5435b5d205135f68bb48afd0bb947610393f1
# cross-spawn inside code-server, replaced the same way. code-server 4.141.1
# bundles cross-spawn 7.0.6 in node_modules (CVE-2026-137199, CRITICAL, a
# command injection on Windows when spawning batch files; fixed in 7.1.0, and
# GHSA-w3gc-668g-rf8f, fixed in 7.1.1). 7.1.1 is plain JavaScript with no
# install script and the same dependency ranges as 7.0.6 (which, path-key,
# shebang-command), which code-server's own node_modules already holds, so the
# registry tarball unpacked in place of the bundled copy is the whole install.
# Its sha256 was computed from the registry tarball on 2026-12-07 (its sha512
# matched the registry's integrity). The
# lines refuse any bundled version other than 7.0.6, and a bundled copy with
# its own node_modules, so a changed bundle is re-inspected first.
ARG CROSS_SPAWN_VERSION=7.1.1
ARG CROSS_SPAWN_SHA256=362828f7bf26b4140738209c146c9ba65aa9e1ffa9005a289ac9e24b26fc7c05
RUN set -eu; \
	case "${TARGETARCH:-$(dpkg --print-architecture)}" in \
		amd64) plat=amd64; sum=45fd3cfbff9fd0c36fe37105859b0f4f7a0544341ca4e322657f5b3caeca1cbe;; \
		arm64) plat=arm64; sum=898903adc4d28dc23b9147073afe36fcafdb49e6ada8e1007bfc62a330ff9315;; \
		*) echo "unsupported arch '${TARGETARCH:-unknown}' for code-server" >&2; exit 1;; \
	esac; \
	printf '%s' "$sum" | grep -zExq '[0123456789abcdefABCDEF]{64}'; \
	url="https://github.com/coder/code-server/releases/download/v${CODE_SERVER_VERSION}/code-server-${CODE_SERVER_VERSION}-linux-${plat}.tar.gz"; \
	curl -fsSL --retry 20 --retry-all-errors --retry-max-time 300 --retry-delay 10 --connect-timeout 20 "$url" -o /tmp/code-server.tar.gz; \
	echo "$sum  /tmp/code-server.tar.gz" | sha256sum --strict -c -; \
	mkdir -p /usr/local/lib/code-server; \
	tar -xzf /tmp/code-server.tar.gz -C /usr/local/lib/code-server --strip-components=1; \
	rm -f /tmp/code-server.tar.gz; \
	echo "installed code-server ${CODE_SERVER_VERSION} (${plat}), checksum-verified"; \
	sq=/usr/local/lib/code-server/lib/vscode/node_modules/shell-quote; \
	grep -q '"version": "1.10.0"' "$sq/package.json" || { \
		echo "code-server ${CODE_SERVER_VERSION} does not bundle shell-quote 1.10.0 at $sq: review the shell-quote replacement and #1904" >&2; exit 1; }; \
	printf '%s' "$SHELL_QUOTE_SHA256" | grep -zExq '[0123456789abcdefABCDEF]{64}'; \
	curl -fsSL "https://registry.npmjs.org/shell-quote/-/shell-quote-${SHELL_QUOTE_VERSION}.tgz" -o /tmp/shell-quote.tgz; \
	echo "${SHELL_QUOTE_SHA256}  /tmp/shell-quote.tgz" | sha256sum --strict -c -; \
	rm -rf "$sq"; \
	mkdir -m 0755 "$sq"; \
	tar -xzf /tmp/shell-quote.tgz -C "$sq" --strip-components=1 --no-same-owner; \
	rm -f /tmp/shell-quote.tgz; \
	grep -q "\"version\": \"${SHELL_QUOTE_VERSION}\"" "$sq/package.json"; \
	echo "replaced shell-quote 1.10.0 with ${SHELL_QUOTE_VERSION} in code-server, checksum-verified"; \
	cs=/usr/local/lib/code-server/node_modules/cross-spawn; \
	grep -q '"version": "7.0.6"' "$cs/package.json" || { \
		echo "code-server ${CODE_SERVER_VERSION} does not bundle cross-spawn 7.0.6 at $cs: review the cross-spawn replacement" >&2; exit 1; }; \
	[ ! -e "$cs/node_modules" ] || { echo "the bundled cross-spawn carries its own node_modules: review the cross-spawn replacement" >&2; exit 1; }; \
	printf '%s' "$CROSS_SPAWN_SHA256" | grep -zExq '[0123456789abcdefABCDEF]{64}'; \
	curl -fsSL "https://registry.npmjs.org/cross-spawn/-/cross-spawn-${CROSS_SPAWN_VERSION}.tgz" -o /tmp/cross-spawn.tgz; \
	echo "${CROSS_SPAWN_SHA256}  /tmp/cross-spawn.tgz" | sha256sum --strict -c -; \
	rm -rf "$cs"; \
	mkdir -m 0755 "$cs"; \
	tar -xzf /tmp/cross-spawn.tgz -C "$cs" --strip-components=1 --no-same-owner; \
	rm -f /tmp/cross-spawn.tgz; \
	grep -q "\"version\": \"${CROSS_SPAWN_VERSION}\"" "$cs/package.json"; \
	echo "replaced cross-spawn 7.0.6 with ${CROSS_SPAWN_VERSION} in code-server, checksum-verified"

# The launcher convention (deploy/images/README.md, docs/POLICIES.md
# `ui_apps[].name`): an app declared `"name": "vscode"` is started by exec'ing
# /usr/local/bin/wardyn-ui-vscode, on demand, no arguments, no tty — see the
# script's own header for the exact contract.
COPY deploy/images/vscode/wardyn-ui-vscode /usr/local/bin/wardyn-ui-vscode
RUN chmod +x /usr/local/bin/wardyn-ui-vscode

USER agent

# No ENTRYPOINT/CMD override: inherited `ENTRYPOINT [] CMD []` from the base
# image already satisfies the no-ENTRYPOINT contract.
