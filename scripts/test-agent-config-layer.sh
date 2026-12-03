#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# layer_agent_config (deploy/images/common/agent-run-lib.sh) under agent-run's own `set -euo pipefail`: it does
# nothing when no drive asks, says so and goes on when the image has no wardyn-agent-config, and never fails the
# start whatever the helper does. Then through the real launchers: agent-run-set --tasks takes the drives once
# for all its agents, and agent-base's agent-run-stub takes them for an exec task that names no repository or
# starting folder. What the helper itself takes is internal/agentconfig's tests.
set -euo pipefail
cd "$(dirname "$0")/.."
LIB="${LIB:-$PWD/deploy/images/common/agent-run-lib.sh}"
SET="$PWD/deploy/images/common/agent-run-set"
STUB="$PWD/deploy/images/common/agent-run-stub"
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

# The real launchers, with the paths an image installs them at pointed into $tmp. The helper records each call.
cat >"$tmp/bin/wardyn-agent-config" <<STUB
#!/bin/sh
echo "start=\$1" >>"$tmp/calls"
STUB
cat >"$tmp/lib.sh" <<LIBSH
. "$LIB"
# The image's network and trust prep, which needs a sandbox; not what this checks.
wait_for_proxy() { :; }
install_mitm_ca() { :; }
configure_git_broker_insteadof() { :; }
configure_git_pat_broker_insteadof() { :; }
LIBSH
launch_env=(env -i PATH="$tmp/bin:/usr/bin:/bin" HOME="$tmp/home" WARDYN_TASK_MODE=exec WARDYN_SERVICE=0)

# --tasks: each agent's launcher does its prep, layer_agent_config included, before marking it done
# (maybe_exec_task_mode), as the harness images' agent-run do.
for h in a b; do
    mkdir -p "$tmp/harness/$h"
    printf '#!/usr/bin/env bash\nset -euo pipefail\n. "%s"\nworkdir="$HOME/work"\nlayer_agent_config\nmaybe_exec_task_mode "$1"\n' \
        "$tmp/lib.sh" >"$tmp/harness/$h/agent-run"
    chmod +x "$tmp/harness/$h/agent-run"
done
sed "s|^harness_dir=/usr/local/lib/wardyn/harness\$|harness_dir=$tmp/harness|" "$SET" >"$tmp/agent-run-set"
rm -f "$tmp/calls"
rc=0
"${launch_env[@]}" WARDYN_HARNESSES="a b" WARDYN_START_HARNESS="" WARDYN_AGENT_CONFIG_DIRS=/home/agent/drive \
    bash "$tmp/agent-run-set" --tasks a "echo task-a" b "echo task-b" >"$tmp/tasks.out" 2>&1 || rc=$?
[[ $rc == 0 ]] && grep -q 'task-a' "$tmp/tasks.out" && grep -q 'task-b' "$tmp/tasks.out" \
    && [[ "$(cat "$tmp/calls" 2>/dev/null)" == "start=$tmp/home/work" ]] \
    && grep -q '^\[b\] agent-run: agent config: an earlier agent of this run took' "$tmp/tasks.out" \
    && ok "--tasks: the drives are taken once, by the first agent" \
    || { bad "--tasks: the drives were not taken exactly once (rc=$rc)"; cat "$tmp/tasks.out" "$tmp/calls" 2>/dev/null; }

# --tasks: the first agent's launcher writes its result, then exits before its prep mark. The next agent must
# not install again: the start's state file keeps the first pass's counts, not a second pass's zero.
cat >"$tmp/bin/wardyn-agent-config" <<STUB
#!/bin/sh
echo "start=\$1" >>"$tmp/calls"
mkdir -p "\$HOME/.wardyn"
if [ -e "\$HOME/.wardyn/agent-config.json" ]; then n=0; else n=2; fi
echo "{\"installed\":\$n}" >"\$HOME/.wardyn/agent-config.json"
STUB
printf '#!/usr/bin/env bash\nset -euo pipefail\n. "%s"\nworkdir="$HOME/work"\nlayer_agent_config\nexit 0\n' \
    "$tmp/lib.sh" >"$tmp/harness/a/agent-run"
rm -f "$tmp/calls" "$tmp/home/.wardyn/agent-config.json"
rc=0
"${launch_env[@]}" WARDYN_HARNESSES="a b" WARDYN_START_HARNESS="" WARDYN_AGENT_CONFIG_DIRS=/home/agent/drive \
    bash "$tmp/agent-run-set" --tasks a "echo task-a" b "echo task-b" >"$tmp/early.out" 2>&1 || rc=$?
[[ $rc == 0 ]] && grep -q 'task-b' "$tmp/early.out" \
    && [[ "$(cat "$tmp/calls" 2>/dev/null)" == "start=$tmp/home/work" ]] \
    && [[ "$(cat "$tmp/home/.wardyn/agent-config.json" 2>/dev/null)" == '{"installed":2}' ]] \
    && ok "--tasks: a first agent that exits before its prep mark still keeps the next from installing again" \
    || { bad "--tasks: after the first agent exited early the drives were taken again (rc=$rc)"; cat "$tmp/early.out" "$tmp/calls" "$tmp/home/.wardyn/agent-config.json" 2>/dev/null; }
cat >"$tmp/bin/wardyn-agent-config" <<STUB
#!/bin/sh
echo "start=\$1" >>"$tmp/calls"
STUB

# agent-base's launcher: an exec task with a drive flagged and no repository or starting folder.
sed "s|^source /usr/local/bin/agent-run-lib.sh\$|source $tmp/lib.sh|" "$STUB" >"$tmp/agent-run-stub"
grep -q "^source $tmp/lib.sh\$" "$tmp/agent-run-stub" || bad "agent-run-stub no longer sources the lib from /usr/local/bin"
stub() {
    rm -f "$tmp/calls"
    (cd "$tmp" && "${launch_env[@]}" "$@" bash "$tmp/agent-run-stub" 'echo "task in $PWD"') >"$tmp/stub.out" 2>&1
}
rc=0; stub WARDYN_AGENT_CONFIG_DIRS=/home/agent/drive || rc=$?
[[ $rc == 0 ]] && [[ "$(cat "$tmp/calls" 2>/dev/null)" == "start=$tmp/home/work" ]] && grep -qx "task in $tmp" "$tmp/stub.out" \
    && ok "agent-base exec task, a drive flagged, no repo or start folder: the drives are taken and the task runs where it was put" \
    || { bad "agent-base exec task with a drive flagged: the drives were not taken (rc=$rc)"; cat "$tmp/stub.out"; }
rc=0; stub || rc=$?
[[ $rc == 0 && ! -e "$tmp/calls" ]] && grep -qx "task in $tmp" "$tmp/stub.out" \
    && ok "agent-base exec task, no drive flagged: the helper is not run" \
    || { bad "agent-base exec task with no drive flagged: the helper ran, or the task failed (rc=$rc)"; cat "$tmp/stub.out"; }

exit "$fail"
