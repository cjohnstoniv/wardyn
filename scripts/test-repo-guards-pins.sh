#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Guards 30, 32 and 36 of scripts/test-repo-guards.sh. They sit in their own file to keep test-repo-guards.sh under the
# file-size limit. Not run on its own: test-repo-guards.sh sources it after guard 25, so these guards share its bad
# and ok.

# ── 30. every workflow job names its runner image ───────────────────────────
# `ubuntu-latest` is a moving label: it went from ubuntu-24.04 to ubuntu-26.04 between two runs
# and the new systemd failed test-desktop-profile.sh on every PR. A job names the image instead.
floating="$(grep -nE '^[[:space:]]*runs-on:.*ubuntu-latest' .github/workflows/*.yml || true)"
if [ -n "$floating" ]; then
    bad "workflow jobs on the moving ubuntu-latest label (name the image, e.g. ubuntu-26.04):
${floating}"
else
    ok "every workflow job names its runner image (no ubuntu-latest)"
fi

# ── 32. the trust-store godebug line stays in go.mod ─────────────────────────
# A go 1.27 go line makes macOS and Windows builds load roots from SSL_CERT_FILE or SSL_CERT_DIR instead of
# the system store; the doctor's fix text and wardyn-runnerd's own wording describe the go 1.26 behaviour.
# Nothing else fails when the line goes: the build stays green and only `go version -m` shows the change.
if [ "$(grep -cE '^[[:space:]]*(godebug[[:space:]]+)?x509sslcertoverrideplatform=' go.mod)" = 1 ] && grep -qE '^[[:space:]]*(godebug[[:space:]]+)?x509sslcertoverrideplatform=0[[:space:]]*(//.*)?$' go.mod && ! git grep -qE '^[[:space:]]*//go:debug[[:space:]]+x509sslcertoverrideplatform=' -- '*.go'; then
    ok "go.mod sets godebug x509sslcertoverrideplatform=0 once and no //go:debug line sets it"
else
    bad "go.mod must set godebug x509sslcertoverrideplatform=0 exactly once, and no //go:debug line may set it: otherwise macOS and Windows builds stop using the system trust store when SSL_CERT_FILE or SSL_CERT_DIR is set"
fi

# ── 36. main-red needs every ci.yml job that can run on a push to main ──────
# A job missing from main-red's needs can be the only red job of a push run on main and notify nobody (failure() sees
# only the jobs in needs). The jobs left out are the pull-request-only ones, the informational macos-xcode-27, and the two
# whose result a needed job carries (test-pg-shard by test-pg, gates-staticcheck by staticcheck).
CI_YML=".github/workflows/ci.yml"
if ! command -v yq >/dev/null 2>&1; then
    bad "guard 36 needs yq (main-red's needs list); install it"
else
    mr_exempt="main-red macos-xcode-27 test-pg-shard gates-staticcheck ci-ran train-suites mixed-version train-gate stop-early-go-lint stop-early-compose stop-early-gates stop-early-notices stop-early-diagrams stop-early-dco"
    mr_missing="$(comm -23 <(yq -r '.jobs | keys | .[]' "$CI_YML" | sort) \
        <({ yq -r '.jobs["main-red"].needs[]' "$CI_YML"; printf '%s\n' $mr_exempt; } | sort -u))"
    if [ -n "$mr_missing" ]; then
        bad "$CI_YML: main-red does not need $(echo $mr_missing) — a push run on main red only there would notify nobody (list it in main-red's needs, or here if it never runs on a push)"
    else
        ok "main-red needs every ci.yml job that can run on a push to main"
    fi
fi
