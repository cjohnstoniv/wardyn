#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Guards 30, 32 and 39 of scripts/test-repo-guards.sh. They sit in their own file to keep test-repo-guards.sh under the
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

# ── 39. main-red needs every ci.yml job that can run on a push to main ──────
# A job missing from main-red's needs can be the only red job of a push run on main and notify nobody (failure() sees
# only the jobs in needs and their ancestors). The jobs left out are the pull-request-only ones, the informational
# macos-xcode-27, and test-pg-shard, whose result test-pg carries. Both lists are read into checked variables: a failed
# or empty read is an error, not "nothing missing".
CI_YML=".github/workflows/ci.yml"
mr_exempt="main-red macos-xcode-27 test-pg-shard ci-ran train-suites mixed-version stop-early-go-lint stop-early-compose stop-early-gates stop-early-notices stop-early-diagrams stop-early-dco"
main_red_missing() {  # FILE: the jobs main-red does not need and nothing exempts; status 2 when a list cannot be read or is empty
    local all needs
    all="$(yq -r '.jobs | keys | .[]' "$1" 2>/dev/null)" && [ -n "$all" ] || return 2
    needs="$(yq -r '.jobs["main-red"].needs[]' "$1" 2>/dev/null)" && [ -n "$needs" ] || return 2
    comm -23 <(sort <<<"$all") <({ printf '%s\n' "$needs"; printf '%s\n' $mr_exempt; } | sort -u)
}
if ! command -v yq >/dev/null 2>&1; then
    bad "guard 39 needs yq (main-red's needs list); install it"
else
    mr_plant="$(mktemp -d)"
    printf 'jobs:\n  a: {}\n  b: {}\n  main-red:\n    needs: [a]\n' >"$mr_plant/missing.yml"
    printf 'jobs:\n  a: {}\n  main-red:\n    needs: [a]\n' >"$mr_plant/whole.yml"
    printf 'jobs:\n  a: {}\n' >"$mr_plant/nomainred.yml"
    mr_rc=0; mr_out="$(main_red_missing "$mr_plant/missing.yml")" || mr_rc=$?
    mr_rc2=0; main_red_missing "$mr_plant/absent.yml" >/dev/null || mr_rc2=$?
    mr_rc3=0; main_red_missing "$mr_plant/nomainred.yml" >/dev/null || mr_rc3=$?
    mr_rc4=0; main_red_missing "$mr_plant/whole.yml" >/dev/null || mr_rc4=$?
    rm -rf "$mr_plant"
    if [ "$mr_rc" != 0 ] || [ "$mr_out" != b ] || [ "$mr_rc2" != 2 ] || [ "$mr_rc3" != 2 ] || [ "$mr_rc4" != 0 ]; then
        bad "guard 39's plants (a job main-red lacks, an unreadable file, a file with no main-red, a whole list) were not all told apart, so the guard checks nothing"
    else
        mr_rc=0; mr_missing="$(main_red_missing "$CI_YML")" || mr_rc=$?
        if [ "$mr_rc" != 0 ]; then
            bad "$CI_YML: the job list or main-red's needs could not be read (yq status $mr_rc)"
        elif [ -n "$mr_missing" ]; then
            bad "$CI_YML: main-red does not need $(echo $mr_missing) — a push run on main red only there would notify nobody (list it in main-red's needs, or in this guard's exemptions if it never runs on a push)"
        else
            ok "main-red needs every ci.yml job that can run on a push to main"
        fi
    fi
fi
