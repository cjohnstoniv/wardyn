#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# layer_agent_config (deploy/images/common/agent-run-lib.sh) under agent-run's own `set -euo pipefail`: it does
# nothing when no drive asks, says so and goes on when the image has no wardyn-agent-config, and never fails the
# start whatever the helper does. What the helper itself takes is internal/agentconfig's tests.
set -euo pipefail
cd "$(dirname "$0")/.."
LIB="${LIB:-$PWD/deploy/images/common/agent-run-lib.sh}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

mkdir -p "$tmp/bin" "$tmp/home/work/repo"
cat >"$tmp/bin/wardyn-agent-config" <<'STUB'
#!/bin/sh
echo "stub start=$1 dirs=$WARDYN_AGENT_CONFIG_DIRS" >&2
exit 3
STUB
chmod +x "$tmp/bin/wardyn-agent-config"

# layer <name> <PATH> <dirs>: run layer_agent_config the way agent-run does, its stderr in $tmp/<name>.log.
layer() {
    PATH="$2" HOME="$tmp/home" WARDYN_AGENT_CONFIG_DIRS="$3" workdir="$tmp/home/work/repo" \
        bash -c 'set -euo pipefail; . "$1"; layer_agent_config; echo "rc=$?"' _ "$LIB" >"$tmp/$1.out" 2>"$tmp/$1.log"
}

layer unset "$tmp/bin:/usr/bin:/bin" ""
grep -qx 'rc=0' "$tmp/unset.out" && ! grep -q 'stub' "$tmp/unset.log" && ok "no drive asks: the helper is not run" || bad "the helper ran with no drive asking"

layer nohelper "/usr/bin:/bin" "/home/agent/drive"
grep -qx 'rc=0' "$tmp/nohelper.out" && grep -q 'has no wardyn-agent-config' "$tmp/nohelper.log" && ok "an image without the helper says so and starts" || bad "no helper: not said, or the start failed"

layer fails "$tmp/bin:/usr/bin:/bin" "/home/agent/drive,/home/agent/drives/team"
grep -qx 'rc=0' "$tmp/fails.out" && ok "a failing helper never fails the start" || bad "a failing helper failed the start"
grep -qF "stub start=$tmp/home/work/repo dirs=/home/agent/drive,/home/agent/drives/team" "$tmp/fails.log" && ok "the helper gets the start folder and the drives" || bad "the helper's start folder or drives are wrong"

exit "$fail"
