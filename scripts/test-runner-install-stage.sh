#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-runner-install-stage.sh — deploy/runner/install.sh runs `wardyn-runnerd setup` from a private staged copy,
# and setup installs the macOS VM helpers it finds beside its own binary. The helpers must be staged beside it,
# or a runner installed this way offers no macOS VM.
#
# Daemon-free: a fake wardyn-runnerd records what sits beside it when `setup` runs.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "FAIL: $*" >&2; exit 1; }
[ "$(id -u)" != 0 ] || { echo "skip: test-runner-install-stage.sh runs as a non-root user (install.sh refuses root)"; exit 0; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

fake() { # DIR: a fake wardyn-runnerd in DIR that lists its own directory when setup runs
  mkdir -p "$1"
  printf '#!/bin/sh\n[ "$1" = setup ] && ls "$(dirname "$0")" >"$OUT"\nexit 0\n' >"$1/wardyn-runnerd"
  chmod 0644 "$1/wardyn-runnerd"
}
install_with() { # DIR -> stderr of install.sh in $WORK/err, the staged listing in $WORK/out
  : >"$WORK/out"
  OUT="$WORK/out" HOME="$WORK/home" "$ROOT/deploy/runner/install.sh" --binary "$1/wardyn-runnerd" --org https://example.invalid >/dev/null 2>"$WORK/err" \
    || fail "install.sh failed: $(cat "$WORK/err")"
}
mkdir -p "$WORK/home"

# With the helpers beside it, all three are staged beside the binary setup runs.
fake "$WORK/with"
printf 'macvm\n' >"$WORK/with/wardyn-macvm"; printf 'guest\n' >"$WORK/with/wardyn-guest-agent"
install_with "$WORK/with"
for f in wardyn-runnerd wardyn-macvm wardyn-guest-agent; do
  grep -qx "$f" "$WORK/out" || fail "with the helpers beside it, setup did not find $f beside the staged binary: $(tr '\n' ' ' <"$WORK/out")"
done

# Without them, only the runner is staged, and on Linux nothing says a macOS VM is missing.
fake "$WORK/without"
install_with "$WORK/without"
[ "$(tr '\n' ' ' <"$WORK/out")" = "wardyn-runnerd " ] || fail "without the helpers, the staged directory holds: $(tr '\n' ' ' <"$WORK/out")"
if [ "$(uname -s)" != Darwin ] && grep -q 'will offer no macOS VM' "$WORK/err"; then
  fail "a Linux install warned about a macOS VM: $(cat "$WORK/err")"
fi

echo "PASS: scripts/test-runner-install-stage.sh"
