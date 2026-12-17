#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Guards 30 and 32 of scripts/test-repo-guards.sh. They sit in their own file to keep test-repo-guards.sh under the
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
