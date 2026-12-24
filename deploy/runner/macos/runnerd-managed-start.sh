#!/bin/sh
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# runnerd-managed-start — what the pkg's LaunchAgent (com.wardyn.runnerd.managed) runs at login.
# It starts `wardyn-runnerd serve` only when this person is registered and has not run `setup`
# (which installs its own agent for the same runner). Otherwise it says why and exits 0, which the
# agent's KeepAlive does not restart. After `wardyn-runnerd register`, start it with:
#   launchctl kickstart gui/$(id -u)/com.wardyn.runnerd.managed
# The organisation and every other setting come from the com.wardyn.runnerd managed preferences.
# WARDYN_RUNNERD_BIN and _HOME are for tests.
set -eu
bin="${WARDYN_RUNNERD_BIN:-/usr/local/wardyn/bin/wardyn-runnerd}"
home="${WARDYN_RUNNERD_HOME:-$HOME}"
log="$home/Library/Logs/wardyn/runnerd.log"
mkdir -p "$(dirname "$log")"
exec >>"$log" 2>&1
if [ -f "$home/Library/LaunchAgents/com.wardyn.runnerd.plist" ]; then
  echo "wardyn-runnerd: a setup-installed agent runs this runner; the managed agent stays idle"
  exit 0
fi
if [ ! -f "$home/Library/Application Support/wardyn/runner/runner.json" ]; then
  echo "wardyn-runnerd: this computer is not registered; run 'wardyn-runnerd register --org <url> --token-file <file>', then launchctl kickstart gui/$(id -u)/com.wardyn.runnerd.managed"
  exit 0
fi
# Without an OrgURL in the profile, or with a profile it cannot read, serve would fail and restart every
# 10 seconds. The runner reads the profile itself, so both agree on what it says.
if ! org=$("$bin" managed-org); then
  echo "wardyn-runnerd: the com.wardyn.runnerd profile cannot be read (above); the managed agent stays idle. Once it is repaired: launchctl kickstart gui/$(id -u)/com.wardyn.runnerd.managed"
  exit 0
fi
if [ -z "$org" ]; then
  echo "wardyn-runnerd: the com.wardyn.runnerd profile sets no OrgURL; the managed agent stays idle"
  exit 0
fi
# serve rotates its own log (--log-file). What it prints outside that log (a panic, or a failure before
# it opens it) goes to a separate crash log: a rotated log would carry it off to a renamed file.
exec >>"${log%.log}.crash.log" 2>&1
exec "$bin" serve --log-file "$log"
