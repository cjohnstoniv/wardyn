#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# R5 F020: ci-run.sh's per-job isolation, proven daemon-free with a PATH-stubbed
# docker. Two claims, both of which had already drifted from docs/CI.md's
# "one job's `down --volumes` never tears down another's":
#
#   1. The default project name is namespace-independent. `wardyn-ci-$$` is the
#      PID in THIS shell's PID namespace — two containerized CI jobs on one
#      shared host docker socket can both be PID 42, land on the same project
#      name, and the second job's unconditional `down --volumes` destroys the
#      first's live stack.
#   2. The script REFUSES when that project already has running containers,
#      instead of tearing them down. This is what makes a collision (from any
#      cause, including a hand-pinned WARDYN_CI_PROJECT) non-destructive.
#   3. (R5 F199) The admin bearer never reaches the host `docker` process argv.
#      The shim passed `-e WARDYN_ADMIN_TOKEN=<value>` on every CLI call, so a
#      real fleet token sat in /proc/<pid>/cmdline and in `ps` output for every
#      other user on the runner — redundantly, since the wardynd container the
#      same script started already carries it from the compose interpolation.
#   4. (#546) CI's identity: against WARDYN_URL every call is the CI principal's
#      own token, never the admin bearer, and a harness run launches only on a
#      model provider that identity's credential is usable for; nothing is
#      seeded into the operator namespace, and the throwaway stack runs no model.
#
# Usage: scripts/test-ci-run-isolation.sh   (exit 0 = PASS)
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

fail=0
bad() { echo "FAIL: $*" >&2; fail=1; }
ok()  { echo "ok: $*"; }

# ── 1. the default project name is not PID-derived ───────────────────────────
default_line="$(grep -n '^CI_PROJECT=' scripts/ci-run.sh || true)"
[ -n "$default_line" ] || bad "scripts/ci-run.sh: no CI_PROJECT= assignment found"
case "$default_line" in
    *'$$'*) bad "scripts/ci-run.sh: CI_PROJECT default is PID-derived ($default_line) — \$\$ repeats across PID namespaces, so two containerized jobs on one host share a project name and one job's 'down --volumes' destroys the other's stack. Draw the suffix from /dev/urandom." ;;
    *) ok "CI_PROJECT default is not PID-derived" ;;
esac

# ── 2. a live stack under this project name is refused, not torn down ────────
STUB="$(mktemp -d)"
trap 'rm -rf "$STUB"' EXIT
CALLS="$STUB/calls.log"

# docker stub: records every call; `docker ps` answers with whatever
# $STUB/running holds (a container id = the project is live, empty = free).
cat > "$STUB/docker" <<'STUBEOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CALLS"
env | grep -E '^WARDYN_(UP|PG|REGISTRY|SSH|UI_SANDBOX)_PORT=' >> "$STUB/ports.log" || true
env | grep -E '^WARDYN_ADMIN_TOKEN=' >> "$STUB/token.log" || true
case "$1" in
  ps) cat "$STUB/running" 2>/dev/null || true ;;
  context) exit 1 ;;
esac
exit 0
STUBEOF
chmod +x "$STUB/docker"

# run_ciphase PROJECT -> stdout+stderr of ci-run.sh, with docker stubbed.
run_ci() {
    env PATH="$STUB:$PATH" STUB="$STUB" CALLS="$CALLS" \
        WARDYN_CI_PROJECT="wardyn-ci-selftest" \
        WARDYN_CI_TASK="echo hi" WARDYN_CI_TASK_MODE=exec \
        WARDYN_CI_SKIP_BUILD=1 \
        DOCKER_HOST="unix:///nonexistent.sock" \
        ./scripts/ci-run.sh 2>&1
}

# 2a. project already live -> must refuse, naming the project.
: > "$CALLS"
echo "deadbeefcafe" > "$STUB/running"
out_live="$(run_ci)"; rc_live=$?
if [ "$rc_live" -eq 0 ]; then
    bad "ci-run.sh exited 0 with a live stack under its own project name"
fi
case "$out_live" in
    *"wardyn-ci-selftest"*already*) ok "refuses a project name that already has running containers" ;;
    *) bad "ci-run.sh did not refuse a live 'wardyn-ci-selftest' stack — it would 'down --volumes' another job's containers. Got: $(printf '%s' "$out_live" | tail -3 | tr '\n' ' ')" ;;
esac
# The refusal must come from an actual query, not a guess.
if ! grep -q 'com.docker.compose.project=wardyn-ci-selftest' "$CALLS"; then
    bad "ci-run.sh never asked docker whether project 'wardyn-ci-selftest' was in use"
else
    ok "queries docker for containers already in the project"
fi
# ...and it must refuse BEFORE any teardown of that stack.
if grep -q 'down --volumes' "$CALLS"; then
    bad "ci-run.sh ran 'down --volumes' against a project that was already live"
else
    ok "no teardown issued against the live project"
fi

# 2b. project free -> must NOT refuse (a guard that always refuses is no guard).
: > "$CALLS"
: > "$STUB/running"
out_free="$(run_ci)"
case "$out_free" in
    *"wardyn-ci-selftest"*already*) bad "ci-run.sh refused an UNUSED project name" ;;
    *) ok "an unused project name proceeds" ;;
esac

# 2c. (#2184) every host port the stack publishes is OS-assigned: wardynd also
# publishes SSH (2222) and the UI-sandbox relay (8081), so leaving either at its
# fixed default makes the second concurrent job's `up` fail on the bind.
for v in WARDYN_UP_PORT WARDYN_PG_PORT WARDYN_REGISTRY_PORT WARDYN_SSH_PORT WARDYN_UI_SANDBOX_PORT; do
    if grep -qx "${v}=0" "$STUB/ports.log" 2>/dev/null; then ok "ci-run.sh binds ${v} ephemerally"
    else bad "ci-run.sh leaves ${v} at its fixed default - two concurrent jobs on one Docker socket collide on that host port"; fi
done

# 2d. the throwaway stack's bootstrap bearer is random per job unless the caller sets one.
: > "$STUB/token.log"
run_ci >/dev/null; run_ci >/dev/null
env PATH="$STUB:$PATH" STUB="$STUB" CALLS="$CALLS" WARDYN_ADMIN_TOKEN=caller-chosen WARDYN_CI_PROJECT="wardyn-ci-selftest" \
    WARDYN_CI_TASK="echo hi" WARDYN_CI_TASK_MODE=exec WARDYN_CI_SKIP_BUILD=1 DOCKER_HOST="unix:///nonexistent.sock" ./scripts/ci-run.sh >/dev/null 2>&1
if grep -qx 'WARDYN_ADMIN_TOKEN=demo-admin-token' "$STUB/token.log"; then bad "ci-run.sh still defaults the bootstrap bearer to a published string"
elif [ "$(grep -cxE 'WARDYN_ADMIN_TOKEN=[0-9a-f]{40}' "$STUB/token.log")" -ge 2 ] \
    && [ "$(grep -xE 'WARDYN_ADMIN_TOKEN=[0-9a-f]{40}' "$STUB/token.log" | sort -u | wc -l)" -ge 2 ] \
    && grep -qx 'WARDYN_ADMIN_TOKEN=caller-chosen' "$STUB/token.log"; then ok "the bootstrap bearer is random per job, and a caller's own is kept"
else bad "the bootstrap bearer was not a fresh random value per job, or a caller's own was replaced: $(sort -u "$STUB/token.log" | tr '\n' ' ')"; fi

# ── 3. the admin bearer is not on the host docker argv (F199) ────────────────
# Behavioural: the REAL shim is extracted from the live script and called with a
# `docker` on PATH that dumps its own argv. `ps`/`/proc/<pid>/cmdline` is world-
# readable on a shared runner, and this fires on every single CLI call the job
# makes — while docker-compose.yaml already sets WARDYN_ADMIN_TOKEN inside
# wardynd from the same exported variable, so the container has it either way.
# The throwaway stack's shim is the multi-line one, inside its branch.
shim="$(sed -n '/^  wardyn() {$/,/^  }$/p' scripts/ci-run.sh)"
[ -n "$shim" ] || bad "scripts/ci-run.sh has no wardyn() shim to extract"
ARGV="$STUB/argv.log"
cat > "$STUB/argv-docker" <<'ARGVEOF'
#!/usr/bin/env bash
printf '%s\n' "$@" > "$ARGV"
exit 0
ARGVEOF
chmod +x "$STUB/argv-docker"
(
  set +u
  eval "$shim"
  COMPOSE=("$STUB/argv-docker" compose -p wardyn-ci-selftest -f /dev/null)
  WARDYN_ADMIN_TOKEN='s3cr3t-real-fleet-admin-token'
  ARGV="$ARGV" wardyn runs list
) >/dev/null 2>&1 || true
if grep -qF 's3cr3t-real-fleet-admin-token' "$ARGV" 2>/dev/null; then
    bad "scripts/ci-run.sh's wardyn() puts the admin bearer on the host docker argv — world-readable in ps/proc on a shared runner, on every CLI call: $(tr '\n' ' ' < "$ARGV")"
else
    ok "the admin bearer never reaches the host docker argv"
fi
# The counterweight: a shim that stopped invoking the CLI at all would also pass.
if grep -qxF '/usr/local/bin/wardyn' "$ARGV" 2>/dev/null && grep -qxF 'runs' "$ARGV" 2>/dev/null; then
    ok "the shim still execs the in-container CLI with its arguments"
else
    bad "the extracted wardyn() no longer invokes /usr/local/bin/wardyn with its arguments — the case above would pass vacuously. Got: $(tr '\n' ' ' < "$ARGV" 2>/dev/null)"
fi
# ...and the container must still be TOLD which URL to talk to.
if grep -qxF 'WARDYN_URL=http://localhost:8080' "$ARGV" 2>/dev/null; then
    ok "the shim still passes WARDYN_URL (not a credential)"
else
    bad "the shim no longer passes WARDYN_URL — dropping the credential must not drop the endpoint"
fi
# scripts/demo.sh carries the same shim at top level; the same bearer must stay
# off its host argv too, while it still execs the in-container CLI.
demo_shim="$(sed -n '/^wardyn() {$/,/^}$/p' scripts/demo.sh)"
[ -n "$demo_shim" ] || bad "scripts/demo.sh has no wardyn() shim to extract"
rm -f "$ARGV"
(
  set +u
  eval "$demo_shim"
  COMPOSE=("$STUB/argv-docker" compose -f /dev/null)
  ADMIN_TOKEN='s3cr3t-real-fleet-admin-token'
  ARGV="$ARGV" wardyn runs list
) >/dev/null 2>&1 || true
if grep -qF 's3cr3t-real-fleet-admin-token' "$ARGV" 2>/dev/null; then
    bad "scripts/demo.sh's wardyn() puts the admin bearer on the host docker argv: $(tr '\n' ' ' < "$ARGV")"
elif ! grep -qxF '/usr/local/bin/wardyn' "$ARGV" 2>/dev/null || ! grep -qxF 'WARDYN_URL=http://localhost:8080' "$ARGV" 2>/dev/null; then
    bad "scripts/demo.sh's wardyn() no longer execs the in-container CLI with WARDYN_URL — the case above would pass vacuously. Got: $(tr '\n' ' ' < "$ARGV" 2>/dev/null)"
else
    ok "demo.sh's shim keeps the admin bearer off the host docker argv"
fi

# ── 4. CI's identity (#546) ──────────────────────────────────────────────────
# Against an existing control plane (WARDYN_URL), every CLI call authenticates
# as WARDYN_CI_TOKEN — never the ambient WARDYN_ADMIN_TOKEN, which the CLI would
# try FIRST — and a harness run is launched only on a provider this identity's
# own credential is usable for. A `wardyn` on PATH records each call's argv and
# the two token vars it saw; the docker stub proves no stack is started.
WSTUB="$STUB/w"; mkdir -p "$WSTUB"
WCALLS="$WSTUB/calls.log"
RUN_UUID=11111111-2222-3333-4444-555555555555
cat > "$WSTUB/wardyn" <<'WEOF'
#!/usr/bin/env bash
printf 'ADMIN=%s TOKEN=%s ARGV=%s\n' "${WARDYN_ADMIN_TOKEN-<unset>}" "${WARDYN_TOKEN-<unset>}" "$*" >> "$WCALLS"
case "$1 ${2:-}" in
  "setup status") cat "$WSTUB/status" 2>/dev/null; exit "$(cat "$WSTUB/status_rc" 2>/dev/null || echo 0)" ;;
  "run get") printf '{"id":"%s"%s}\n' "$RUN_UUID" "$(cat "$WSTUB/run_state" 2>/dev/null || true)" ;;
  "run recording") exit 1 ;;
  "audit "*) echo '[]' ;;
  "run "*)
    case " $* " in *" --wait "*)
      mode="$(cat "$WSTUB/wait_mode" 2>/dev/null || true)"
      if [ -n "$mode" ]; then
        # The real CLI prints this on stderr before it blocks; --json prints only when the wait returns.
        # The real CLI writes the created run to stdout (--json) before the waiting line; cancelearly is a cancel in between.
        [ "$mode" != cancelearly ] || printf '{"id":"%s"}\n' "$RUN_UUID"
        [ "$mode" = cancelearly ] || echo "waiting for run $RUN_UUID (timeout 30m0s)" >&2
        if [ "$mode" = cancel ] || [ "$mode" = cancelearly ]; then
          # A job cancel: SIGTERM the OUTERMOST ci-run.sh ancestor (the pipeline's forked subshells
          # share its command line); it handles the signal once this CLI has exited.
          p=$PPID; top=""
          while [ "$p" -gt 1 ]; do
            if tr '\0' ' ' < "/proc/$p/cmdline" | grep -q 'scripts/ci-run.sh'; then top=$p; fi
            p="$(awk '/^PPid/{print $2}' "/proc/$p/status")"
          done
          [ -z "$top" ] || kill -TERM "$top"
          exit 0
        fi
        # agent124: the run FAILED with the agent's own exit code 124 (--wait passes it through).
        [ "$mode" != agent124 ] || printf '{"id":"%s","state":"FAILED"}\n' "$RUN_UUID"
        exit 124
      fi
      printf '{"id":"%s"}\n' "$RUN_UUID" ;;
    esac ;;
esac
exit 0
WEOF
chmod +x "$WSTUB/wardyn"

# run_remote [NAME=VALUE...] -> stdout+stderr of ci-run.sh in remote mode.
run_remote() {
    : > "$CALLS"; : > "$WCALLS"
    env PATH="$WSTUB:$STUB:$PATH" STUB="$STUB" CALLS="$CALLS" WSTUB="$WSTUB" WCALLS="$WCALLS" RUN_UUID="$RUN_UUID" \
        WARDYN_URL=https://wardyn.example.test \
        WARDYN_CI_TOKEN=wdn_ci-principal-token \
        WARDYN_ADMIN_TOKEN=s3cr3t-real-fleet-admin-token \
        WARDYN_CI_TASK="fix the failing test" \
        WARDYN_CI_MODEL_PROVIDER=corp-bedrock \
        WARDYN_CI_OUT="$WSTUB/out" \
        "$@" ./scripts/ci-run.sh 2>&1
}
status() { printf '%s' "$1" > "$WSTUB/status"; printf '%s' "${2:-0}" > "$WSTUB/status_rc"; }
launched() { grep -q -- '--wait' "$WCALLS"; }
# refused NAME RC OUT PATTERN: a non-zero exit, the reason in OUT, no launch.
refused() {
    local name="$1" rc="$2" out="$3" pat="$4"
    if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep -E -- "$pat" >/dev/null && ! launched; then
        ok "$name"
    else
        bad "$name — rc=$rc, launched=$(launched && echo yes || echo no), wanted /$pat/. Got: $(printf '%s' "$out" | tail -3 | tr '\n' ' ')"
    fi
}

# 4a. live: launches as the CI principal, on exactly the checked provider.
status '{"provider_access":[{"provider":"corp-bedrock","state":"live"}]}'
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 0 ] && launched; then ok "remote mode: a live provider launches"; else bad "remote mode with a live provider did not launch (rc=$rc): $(printf '%s' "$out" | tail -3 | tr '\n' ' ')"; fi
if [ -s "$WCALLS" ] && ! grep -qv '^ADMIN= TOKEN=wdn_ci-principal-token ' "$WCALLS"; then
    ok "every CLI call authenticates as WARDYN_CI_TOKEN, with WARDYN_ADMIN_TOKEN cleared"
else
    bad "a CLI call saw the wrong identity: $(grep -v '^ADMIN= TOKEN=wdn_ci-principal-token ' "$WCALLS" | head -2 | tr '\n' ' ')"
fi
if grep -q -- '--wait.*--model-provider corp-bedrock\|--model-provider corp-bedrock.*--wait' "$WCALLS"; then
    ok "the launch names the provider it checked"
else
    bad "the launch does not pass --model-provider corp-bedrock: $(grep -- '--wait' "$WCALLS")"
fi
if grep -o 'ARGV=.*' "$WCALLS" | grep -F 'wdn_ci-principal-token' >/dev/null; then bad "WARDYN_CI_TOKEN reached the CLI argv"; else ok "the CI token never reaches argv"; fi
if grep -q 'compose' "$CALLS"; then bad "remote mode touched docker compose: $(head -2 "$CALLS" | tr '\n' ' ')"; else ok "remote mode starts no stack"; fi

# 4a''. WARDYN_CI_IDEMPOTENCY_KEY reaches the launch (not the preflight) as --idempotency-key; unset sends none.
out="$(run_remote WARDYN_CI_IDEMPOTENCY_KEY=build-9-job-1)"; rc=$?
if [ "$rc" -eq 0 ] && grep -- '--wait' "$WCALLS" | grep -- '--idempotency-key build-9-job-1' >/dev/null && ! grep -- '--dry-run' "$WCALLS" | grep -- '--idempotency-key' >/dev/null; then
    ok "WARDYN_CI_IDEMPOTENCY_KEY is passed to the launch as --idempotency-key"
else bad "WARDYN_CI_IDEMPOTENCY_KEY did not reach the launch alone (rc=$rc): $(grep -- '--wait\|--dry-run' "$WCALLS" | tr '\n' ' ')"; fi
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 0 ] && ! grep -q -- '--idempotency-key' "$WCALLS"; then ok "no WARDYN_CI_IDEMPOTENCY_KEY sends no --idempotency-key"
else bad "--idempotency-key was sent with the variable unset (rc=$rc)"; fi

# 4a'. (#2185) a --wait that times out (124) does not stop the run: ci-run.sh must kill it, and still exit 124.
status '{"provider_access":[{"provider":"corp-bedrock","state":"live"}]}'
printf 'timeout' > "$WSTUB/wait_mode"; printf ',"state":"RUNNING"' > "$WSTUB/run_state"
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 124 ] && grep -q "ARGV=run kill $RUN_UUID\$" "$WCALLS"; then ok "remote mode: exit 124 kills the still-running run and keeps exit 124"
else bad "remote mode left the run alive after exit 124 (rc=$rc): $(grep -c 'run kill' "$WCALLS") kill call(s)"; fi
# ...but a run that already ended (the agent's own exit code was 124) has nothing to kill.
printf 'agent124' > "$WSTUB/wait_mode"; printf ',"state":"FAILED"' > "$WSTUB/run_state"
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 124 ] && ! grep -q 'run kill' "$WCALLS"; then ok "remote mode: a FAILED run whose agent exited 124 is not killed"
else bad "remote mode killed (or mis-exited) a run that had already failed with the agent's own 124 (rc=$rc)"; fi
printf ',"state":"RUNNING"' > "$WSTUB/run_state"
# ...and a job cancel (SIGTERM) kills it too, exiting 143.
printf 'cancel' > "$WSTUB/wait_mode"
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 143 ] && grep -q "ARGV=run kill $RUN_UUID\$" "$WCALLS"; then ok "remote mode: a cancelled job kills its run"
else bad "remote mode left the run alive after a job cancel (rc=$rc): $(grep -c 'run kill' "$WCALLS") kill call(s)"; fi
# ...also when the cancel lands after the run exists but before the waiting line prints (#3519).
printf 'cancelearly' > "$WSTUB/wait_mode"
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 143 ] && grep -q "ARGV=run kill $RUN_UUID\$" "$WCALLS"; then ok "remote mode: a cancel before the waiting line still kills the created run"
else bad "remote mode left the run alive after a cancel before the waiting line (rc=$rc): $(grep -c 'run kill' "$WCALLS") kill call(s)"; fi
# ...but a run that finished normally is never killed.
rm -f "$WSTUB/wait_mode" "$WSTUB/run_state"
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 0 ] && ! grep -q 'run kill' "$WCALLS"; then ok "remote mode: a finished run is not killed"
else bad "remote mode killed a run that completed (rc=$rc)"; fi

# 4b. expiring is usable (the server counts it), with a warning.
status '{"provider_access":[{"provider":"corp-bedrock","state":"expiring"}]}'
out="$(run_remote)"; rc=$?
if [ "$rc" -eq 0 ] && launched && printf '%s' "$out" | grep 'expiring' >/dev/null; then ok "an expiring credential launches with a warning"; else bad "an expiring credential was refused or unwarned (rc=$rc): $(printf '%s' "$out" | tail -2 | tr '\n' ' ')"; fi

# 4c-4g: every refusal names the provider or the real cause, and launches nothing.
status '{"provider_access":[{"provider":"corp-bedrock","state":"not_configured"}]}'
out="$(run_remote)"; refused "a missing credential is refused, naming the provider and the door" $? "$out" "corp-bedrock.*PUT /model-providers/corp-bedrock/credential"
# Any state that is not usable (here a lapsed sign-in) is the same refusal: it
# names the provider and the state, never falls through to a launch.
status '{"provider_access":[{"provider":"corp-bedrock","state":"expired_signin"}]}'
out="$(run_remote)"; refused "a credential that is not connected is refused, naming the provider and its state" $? "$out" "corp-bedrock.*not connected.*expired_signin"
status '{"provider_access":[{"provider":"other","state":"live"}]}'
out="$(run_remote)"; refused "a provider this identity may not use is refused, naming it" $? "$out" "corp-bedrock.*not one this CI identity may use"
status '{}'
out="$(run_remote)"; refused "a deployment with no model providers is refused, not skipped" $? "$out" "corp-bedrock.*not one this CI identity may use"
status '{"provider_access":[{"provider":"corp-bedrock","state":"not_applicable"}]}'
out="$(run_remote)"; refused "the admin token's not_applicable says a person's token is needed" $? "$out" "admin token"
status '' 2
out="$(run_remote)"; refused "a failed status call is reported as one, not as a missing grant" $? "$out" "setup status"
if printf '%s' "$out" | grep 'not one this CI identity may use' >/dev/null; then bad "a failed status call was misreported as a missing grant"; fi
status '' 0
out="$(run_remote)"; refused "an empty status answer is reported as one, not as a missing grant" $? "$out" "setup status"

# 4h-4j: remote mode's own preconditions.
status '{"provider_access":[{"provider":"corp-bedrock","state":"live"}]}'
out="$(run_remote WARDYN_CI_TOKEN=)"; refused "remote mode without WARDYN_CI_TOKEN is refused" $? "$out" "WARDYN_CI_TOKEN"
out="$(run_remote WARDYN_CI_MODEL_PROVIDER=)"; refused "a remote harness run without WARDYN_CI_MODEL_PROVIDER is refused" $? "$out" "WARDYN_CI_MODEL_PROVIDER"
# An exec run calls no model: no provider is needed, and a set one is neither
# checked nor sent (the server refuses model_provider on an exec run).
for extra in WARDYN_CI_MODEL_PROVIDER= WARDYN_CI_MODEL_PROVIDER=corp-bedrock; do
    out="$(run_remote "$extra" WARDYN_CI_TASK_MODE=exec)"; rc=$?
    if [ "$rc" -eq 0 ] && launched && ! grep -q 'setup status\|--model-provider' "$WCALLS"; then ok "a remote exec run ($extra) launches with no provider"; else bad "a remote exec run ($extra) was refused or carried a provider (rc=$rc): $(grep -- '--wait' "$WCALLS")"; fi
done

# 4k-4l: no operator-namespace seeding, and no model run on the throwaway stack.
out="$(run_remote WARDYN_CI_SECRETS=anthropic-api-key=sk-x)"; refused "WARDYN_CI_SECRETS is refused" $? "$out" "WARDYN_CI_SECRETS"
if grep -q 'secret set' "$WCALLS"; then bad "WARDYN_CI_SECRETS still reached 'wardyn secret set'"; fi
: > "$CALLS"
out="$(env PATH="$STUB:$PATH" STUB="$STUB" CALLS="$CALLS" WARDYN_CI_PROJECT=wardyn-ci-selftest WARDYN_CI_TASK="fix it" \
    WARDYN_CI_SKIP_BUILD=1 DOCKER_HOST="unix:///nonexistent.sock" ./scripts/ci-run.sh 2>&1)"; rc=$?
if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep 'WARDYN_URL' >/dev/null && ! grep -q 'compose' "$CALLS"; then
    ok "a harness run on the throwaway stack is refused before any stack starts"
else
    bad "a harness run on the throwaway stack was not refused up front (rc=$rc): $(printf '%s' "$out" | tail -2 | tr '\n' ' ')"
fi

# ── 5. the audit artifact is audit.json only when the trail was read to its end ──
# collect_audit is lifted from the live script. A page that cannot be fetched or is not a JSON array leaves what was
# read under audit.incomplete.json, never under the name a reader trusts. It runs the host's jq, so it runs only
# where CI=true (GitHub sets it) and jq is installed: a local run never executes the host's jq, and the proof is
# the train run's `make test-scripts`.
if [ "${CI:-}" = true ] && command -v jq >/dev/null 2>&1; then
    collect="$(sed -n '/^collect_audit() {$/,/^}$/p' scripts/ci-run.sh)"
    [ -n "$collect" ] || bad "scripts/ci-run.sh has no collect_audit() to extract"
    for mode in cut notarray; do
        A_OUT="$(mktemp -d)"
        (
            set +u
            eval "$collect"
            warn() { :; }
            OUT_DIR="$A_OUT"
            run_id=run-1
            wardyn() {
                case "$mode $*" in
                    *"--offset 0 "*)
                        if [ "$mode" = cut ]; then awk 'BEGIN { printf "["; for (i = 0; i < 1000; i++) printf "%s{\"i\":%d}", (i ? "," : ""), i; printf "]" }'
                        else printf '{"error":"x"}'; fi ;;
                    *) return 1 ;;
                esac
            }
            collect_audit
        ) >/dev/null 2>&1
        want=0; [ "$mode" = cut ] && want=1000
        got="$(jq 'length' "$A_OUT/audit.incomplete.json" 2>/dev/null || echo missing)"
        if [ ! -e "$A_OUT/audit.json" ] && [ "$got" = "$want" ]; then ok "a trail cut short ($mode) is audit.incomplete.json with $want events and no audit.json"
        else bad "a trail cut short ($mode): audit.json present=$([ -e "$A_OUT/audit.json" ] && echo yes || echo no), audit.incomplete.json holds $got events, want $want"; fi
        rm -rf "$A_OUT"
    done
else
    echo "skip: case 5 (collect_audit) runs only where CI=true and jq is installed; the train run proves it"
fi

[ "$fail" -eq 0 ] && echo "PASS: scripts/test-ci-run-isolation.sh" || echo "FAIL: scripts/test-ci-run-isolation.sh" >&2
exit "$fail"
