# wardyn/agent-oracle: deterministic "oracle" agent image for the e2e task corpus.
#
# This is NOT a real coding agent. It runs a task's scripted, known-good SOLUTION
# (solution.sh) as the agent process so the e2e harness can prove each task in
# test/e2e/tasks/ is actually solvable and that its grader scores the intended
# final workspace state as PASS. It is also the agent for tasks that ARE a script
# (e.g. egress-boundary), where the "solution" is the probe itself.
#
# IMAGE CONTRACT — the REDUCED set this image keeps. It is the documented §4/§6
# exception in deploy/images/README.md (no wardyn-git-helper, no git brokering):
#   - NO ENTRYPOINT: the Wardyn drivers set only the Cmd (an idle script) at
#     create and launch the agent later via Exec. An ENTRYPOINT would wrap that
#     Cmd as arguments, so an entrypoint that exits would tear the sandbox down
#     immediately.
#   - /usr/local/bin/agent-run "<task>": runs one task; agent-run --selftest
#     verifies tools and exits 0 (used by e2e to confirm the image contract).
#   - /usr/local/bin/wardyn-rec: the docker driver WRAPS every agent argv with the
#     session recorder (recorder.go), so the binary MUST be present even though the
#     oracle never calls a model — without it the wrapped exec fails 127. It also
#     gives oracle runs a real recording, which the recording-replay e2e consumes.
#   - USER agent (uid 1000), home /home/agent, workspace /home/agent/work.
#
# The oracle needs NO LLM wiring and NO git credential broker (it never calls a
# model). Because it ships wardyn-rec, the build context is the REPO ROOT (Go
# source), so build with:
#   docker build -f deploy/images/oracle/Dockerfile -t wardyn/agent-oracle:local .

# ── Stage 1: Go builder (wardyn-rec) ──────────────────────────────────────────
# Module-download seed: empty unless a build passes `--build-context gomodcache=<dir>`
# (scripts/lib/image-build.sh passes the job's <module cache>/cache/download when
# WARDYN_BUILD_GOMODCACHE names one), so a CI job's already-filled module cache feeds
# `go mod download` below instead of the network. An ordinary and a release build
# leave it empty and download as before.
FROM scratch AS gomodcache

FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS builder
WORKDIR /build

# Corporate build support (no-ops on an OSS build): GOTOOLCHAIN=local skips the
# pinned-toolchain self-upgrade fetch (blocked behind a TLS-MITM proxy); the
# optional corp CA (host-staged deploy/images/corp-ca.pem, gitignored) is added to
# the system trust so `go mod download` can verify the module proxy through
# corporate MITM. The README.md companion makes the COPY succeed when the
# corp-ca.pem* glob matches nothing (mirrors deploy/images/claude-code/Dockerfile).
ENV GOTOOLCHAIN=local
# Corporate Go module mirror (Athens/Artifactory/Nexus). Empty is identical to
# unset: the go command falls back to $GOROOT/go.env (https://proxy.golang.org,direct).
# GOSUMDB is deliberately not exposed — every mainstream mirror proxies /sumdb/;
# add the same two lines if one ever does not.
ARG GOPROXY=
ENV GOPROXY=${GOPROXY}
COPY deploy/images/README.md deploy/images/corp-ca.pem* /corp-ca/
RUN if [ -f /corp-ca/corp-ca.pem ]; then \
        mkdir -p /usr/local/share/ca-certificates && \
        cp /corp-ca/corp-ca.pem /usr/local/share/ca-certificates/corp-ca.crt && \
        update-ca-certificates; \
    fi

COPY go.mod go.sum ./
# The seed (a module cache's cache/download tree) is copied in first; `go mod download`
# then fetches only what it lacks. go.sum is checked against each module's recorded
# hash, as with any module cache, and `go mod verify` re-checks the cache when a seed
# was used.
# Bounded retry of the module FETCH only (a proxy stream error is transient); go.sum still
# verifies every module, and no build or test step is ever retried.
RUN --mount=type=bind,from=gomodcache,target=/gomodcache-seed \
    seed=; \
    if [ -n "$(ls -A /gomodcache-seed)" ]; then \
        seed=1 && \
        mkdir -p "$(go env GOMODCACHE)/cache/download" && \
        cp -a /gomodcache-seed/. "$(go env GOMODCACHE)/cache/download/"; \
    fi && \
    for i in 1 2 3; do go mod download && break; [ "$i" -lt 3 ] || exit 1; sleep $((i*5)); done && \
    if [ -n "$seed" ]; then go mod verify; fi
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/wardyn-rec ./cmd/wardyn-rec

# ── Stage 2: oracle runtime ───────────────────────────────────────────────────
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

# Apache-2.0 s4(a) requires a copy of the Licence to accompany the distribution and
# s4(d) requires the NOTICE contents to be carried. Publishing an image IS
# distribution, so they ship inside it. THIRD-PARTY-NOTICES.md carries the
# MIT/BSD/ISC/OFL notices every bundled dependency requires.
COPY LICENSE NOTICE THIRD-PARTY-NOTICES.md LICENSING.md /usr/share/doc/wardyn/
# The VERBATIM texts, not just the index. MIT, BSD, ISC and OFL-1.1 each require
# their copyright and permission notice to accompany the copy; a table of licence
# names and URLs is not that notice. licenses/texts/ is ~1.8M and is the only
# thing here that actually discharges the condition.
COPY licenses/texts/ /usr/share/doc/wardyn/licenses/

# org.opencontainers.image.licenses states what is ACTUALLY in this image, not what
# Wardyn's own code is licensed under -- enterprise registries and scanners key off
# it, and a bare "Apache-2.0" here would be a false declaration.
LABEL org.opencontainers.image.title="agent-oracle" \
      org.opencontainers.image.description="Wardyn agent image: conformance oracle" \
      org.opencontainers.image.licenses="Apache-2.0 AND GPL-2.0-or-later AND GPL-3.0-or-later" \
      org.opencontainers.image.source="https://github.com/cjohnstoniv/wardyn" \
      org.opencontainers.image.documentation="https://github.com/cjohnstoniv/wardyn/blob/main/THIRD-PARTY-NOTICES.md"


# curl + ca-certificates: the egress-boundary oracle probes the proxy.
# python3: several task solutions rewrite files via a python heredoc.
# git: parity with the real images (some solutions may init/inspect a repo).
# bash: agent-run installs the run's CA bundle with the shared bash library.
RUN apk add --no-cache bash curl ca-certificates python3 git

# Create user `agent` (uid 1000, /home/agent, work /home/agent/work) to satisfy
# the sandbox contract. alpine's adduser/addgroup (no useradd) create it cleanly.
# /home/agent/drive is the reserved user-drive mount point, created owned by agent
# for the copy-up reason the base image's Dockerfile states in full.
RUN addgroup -g 1000 agent \
 && adduser -D -u 1000 -G agent -h /home/agent agent \
 && mkdir -p /home/agent/work /home/agent/drive \
 && chown -R agent:agent /home/agent

# The session recorder the driver wraps the agent argv with. No asciinema in this
# image, so wardyn-rec falls back to a plain .log capture (see cmd/wardyn-rec).
COPY --from=builder /out/wardyn-rec /usr/local/bin/wardyn-rec

# agent-run launcher (repo-root context now, so COPY the full path).
COPY deploy/images/common/agent-run-lib.sh /usr/local/bin/agent-run-lib.sh
COPY deploy/images/oracle/agent-run /usr/local/bin/agent-run
RUN chmod +x /usr/local/bin/agent-run /usr/local/bin/wardyn-rec

WORKDIR /home/agent/work
USER agent

# No ENTRYPOINT on purpose (see contract above). The default CMD is a harmless
# self-documenting message for a standalone `docker run`; the Wardyn driver
# replaces it with `sleep infinity`.
CMD ["/bin/sh", "-c", "echo 'wardyn oracle agent: run via agent-run <solution-path-relative-to-workspace>' && sleep infinity"]
