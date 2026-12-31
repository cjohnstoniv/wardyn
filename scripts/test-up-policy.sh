#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# No-docker, no-network regression coverage for the pure host-side decisions
# scripts/up.sh's cmd_up delegates to: resolve_default_policy (the
# WARDYN_DEFAULT_POLICY auto-pick / re-pick / WARDYN_DEFAULT_POLICY_AUTO
# marker logic) and wardyn_cli_prefix (the CLI hand-off prefix). Lives in its
# own file rather than an embedded `up.sh self-test` because scripts/up.sh is
# on check-file-size.sh's frozen allowlist — see CONTRIBUTING.md "Large files".
#
# EXTRACTS the functions under test straight from scripts/up.sh (sed between
# `funcname() {` and the matching top-level `}`) rather than sourcing the
# whole file, which would execute its dispatch tail. This is a live test
# against the real source, not a copy: a change to either function's behavior
# in up.sh is picked up here with no edit needed.
#
# Usage: scripts/test-up-policy.sh
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
UP_SH="${REPO_ROOT}/scripts/up.sh"

# shellcheck source=lib/common.sh
. "${REPO_ROOT}/scripts/lib/common.sh"  # env_get / env_set / log / warn / die

extract_func() {  # $1=function name -> its body, verbatim
  sed -n "/^$1() {/,/^}/p" "${UP_SH}"
}
for fn in pick_policy host_llm_key_present llm_ready_from_status llm_ready_from_probe resolve_default_policy wardyn_cli_prefix ensure_age_key_or_die refuse_local_mode_with_oidc ensure_env_file; do
  body="$(extract_func "$fn")"
  [ -n "$body" ] || { echo "test-up-policy: '$fn' not found in ${UP_SH} (renamed/removed?)" >&2; exit 1; }
  eval "$body"
done

fail() { echo "test-up-policy: FAIL: $*" >&2; exit 1; }

dir="$(mktemp -d)"; trap 'rm -rf "$dir"' EXIT
env_file="${dir}/.env"
: > "${env_file}"

# 1) First run, no model signal: demo.json, marked auto.
# (#2221: the old assert pinned the marker's FORMAT, a bare 1, which is exactly what could not tell a hand edit from our pick; the behaviour it stood for is kept: the pick is marked, and cases 2-5b still pin re-pick and not clobbering.)
got="$(resolve_default_policy "${env_file}" "" '{}' "")"
[ "$got" = "/examples/policies/demo.json" ] || fail "first pick got '$got', want demo.json"
[ "$(env_get "${env_file}" WARDYN_DEFAULT_POLICY_AUTO)" = "/examples/policies/demo.json" ] || fail "first pick did not record its path in WARDYN_DEFAULT_POLICY_AUTO"

# 2) Re-run, still no model signal: idempotent, stays marked auto.
got="$(resolve_default_policy "${env_file}" "" '{}' "")"
[ "$got" = "/examples/policies/demo.json" ] || fail "idempotent re-pick got '$got'"

# 3) THE regression: a model path shows up later (managed subscription
# connected, or an API key exported) — with NO explicit WARDYN_DEFAULT_POLICY
# override, .env's auto-picked value must upgrade to claude-llm.json. Before
# this fix, "only decide when .env has nothing" left this wedged on demo.json.
got="$(resolve_default_policy "${env_file}" "" '{}' "1")"
[ "$got" = "/examples/policies/claude-llm.json" ] || fail "re-pick after a model signal got '$got', want claude-llm.json"
[ "$(env_get "${env_file}" WARDYN_DEFAULT_POLICY)" = "/examples/policies/claude-llm.json" ] || fail "claude-llm.json pick did not persist to .env"

# 3b) W1-S1-3 regression: llm_ready_from_status is the signal cmd_up uses when
# host_llm_key_present sees NOTHING in this process's env — a subscription
# connected in a PRIOR `up` (no token re-supplied this run) or a key added
# through the UI. Neither ever exports *_API_KEY, so host_llm_key_present alone
# must still say "no signal" here...
[ -z "$(host_llm_key_present "${env_file}")" ] || fail "host_llm_key_present found a signal from an empty env — test setup is wrong"
# ...while llm_ready_from_status reads it straight off a canned /setup/status
# body (compact encoding/json.Marshal shape, no space after the colon).
got="$(llm_ready_from_status '{"ready":true,"llm_ready":true,"providers":[]}')"
[ "$got" = "1" ] || fail "llm_ready_from_status missed a true body, got '$got'"
got="$(llm_ready_from_status '{"ready":true,"llm_ready":false,"providers":[]}')"
[ -z "$got" ] || fail "llm_ready_from_status false-positived on llm_ready:false, got '$got'"
got="$(llm_ready_from_status '')"
[ -z "$got" ] || fail "llm_ready_from_status false-positived on an empty/unreachable-daemon body, got '$got'"
# ...and feeding THAT into resolve_default_policy — exactly what cmd_up does
# with the daemon's live answer once wardynd is confirmed healthy — is what
# actually upgrades the ceiling on a plain re-run with no token in this
# process's env at all.
got="$(resolve_default_policy "${env_file}2" "" '{}' "$(llm_ready_from_status '{"llm_ready":true}')")"
[ "$got" = "/examples/policies/claude-llm.json" ] || fail "resolve_default_policy fed by llm_ready_from_status got '$got', want claude-llm.json"

# 3c) THE regression this closes: cmd_up's post-boot probe used to hand
# llm_ready_from_status the curl body alone, with no status-code check at
# all — so an SSO 401 body (or any other non-200) was read exactly like an
# unreachable daemon: "no signal", silently. llm_ready_from_probe folds the
# status check IN, on curl's "\n%{http_code}"-suffixed STATUS_RAW encoding
# (the -w '\n%{http_code}' cmd_up's probe now uses), so a 200 body still
# drives the re-pick...
got="$(llm_ready_from_probe '{"ready":true,"llm_ready":true,"providers":[]}
200')"
[ "$got" = "1" ] || fail "llm_ready_from_probe missed a true body behind a 200, got '$got'"
# ...but a non-200 (the SSO 401 case: humanOrAdminAuth rejects the
# unauthenticated in-network curl with a JSON error body that could
# coincidentally still be well-formed) must NOT be read as "not ready" —
# it must be read as "couldn't ask", same treatment either way, but the
# call site now WARNS on this branch instead of staying silent.
got="$(llm_ready_from_probe '{"error":"unauthorized"}
401')"
[ -z "$got" ] || fail "llm_ready_from_probe false-positived (or negatived past a warn) on a 401, got '$got'"
# A 000 (curl couldn't even reach the daemon — the pre-existing failure mode)
# stays "no signal", same as before this fix.
got="$(llm_ready_from_probe '
000')"
[ -z "$got" ] || fail "llm_ready_from_probe false-positived on an unreachable-daemon 000, got '$got'"

# 3d) MODE regression (adversarial-1:C1): deploy/compose/.env holds
# WARDYN_AGE_KEY (the secret-store master key) and WARDYN_ADMIN_TOKEN, and
# up.sh chmods it 600 — but its post-boot policy re-pick runs env_set AFTER the
# last chmod, and env_set's awk-to-tmp-then-mv used to create the tmp under the
# caller's umask. The mv then published the file 0644 inside a 0755 deploy/
# compose/ tree. Exercise the PRODUCT's own path (resolve_default_policy, which
# is what the re-pick calls) rather than env_set directly, so a future re-pick
# that writes the file some other way is still covered.
mode_env="${dir}/.env-mode"
printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1TESTONLY\nWARDYN_ADMIN_TOKEN=deadbeef\nWARDYN_DEFAULT_POLICY=/examples/policies/demo.json\nWARDYN_DEFAULT_POLICY_AUTO=1\n' > "${mode_env}"
chmod 600 "${mode_env}"
resolve_default_policy "${mode_env}" "" '{}' "1" >/dev/null
got="$(stat -c '%a' "${mode_env}")"
[ "$got" = "600" ] || fail "the post-boot policy re-pick left ${mode_env} mode ${got}, want 600 — env_set dropped the file mode and published WARDYN_AGE_KEY + WARDYN_ADMIN_TOKEN world-readable"
# ...and the append path (a key not yet in the file) must not regress either.
resolve_default_policy "${mode_env}" "/my/other.json" '{}' "" >/dev/null
got="$(stat -c '%a' "${mode_env}")"
[ "$got" = "600" ] || fail "env_set's append path left ${mode_env} mode ${got}, want 600"
grep -q '^WARDYN_AGE_KEY=AGE-SECRET-KEY-1TESTONLY$' "${mode_env}" || fail "env_set lost unrelated lines while preserving the mode"

# A last line with no newline (here the store key) is not glued to the setting appended after it.
printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1TESTONLY' > "${dir}/.env-noeol"
env_set "${dir}/.env-noeol" WARDYN_UP_PORT 8097
[ "$(env_get "${dir}/.env-noeol" WARDYN_AGE_KEY)" = AGE-SECRET-KEY-1TESTONLY ] && [ "$(env_get "${dir}/.env-noeol" WARDYN_UP_PORT)" = 8097 ] \
  || fail "env_set glued a new setting onto a last line with no newline: $(cat "${dir}/.env-noeol")"

# env_set hands awk the value in the environment: a command's arguments are shown to every local user by `ps`.
( awk() { printf '%s\n' "$@" > "${dir}/awk-args"; command awk "$@"; }
  env_set "${mode_env}" WARDYN_ADMIN_TOKEN 'new-secret\n&' )
[ "$(env_get "${mode_env}" WARDYN_ADMIN_TOKEN)" = 'new-secret\n&' ] || fail "env_set wrote '$(env_get "${mode_env}" WARDYN_ADMIN_TOKEN)'"
[ -s "${dir}/awk-args" ] || fail "env_set no longer rewrites with awk; this check sees nothing"
! grep -q new-secret "${dir}/awk-args" || fail "env_set passes the value to awk as an argument"

# 3d2) env_set's rewrite temp is new, never a leftover or planted FILE.tmp. With
# the fixed name, `cp -p` and `>` followed a symlink there (writing the store
# key to its target) and the mv then made the link the .env itself.
for plant in file symlink; do
  sym_env="${dir}/.env-${plant}"; elsewhere="${dir}/elsewhere-${plant}"
  printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1TESTONLY\nWARDYN_DEFAULT_POLICY=/a.json\n' > "${sym_env}"
  chmod 600 "${sym_env}"; : > "${elsewhere}"
  if [ "${plant}" = symlink ]; then ln -s "${elsewhere}" "${sym_env}.tmp"
  else : > "${sym_env}.tmp"; chmod 644 "${sym_env}.tmp"; fi
  env_set "${sym_env}" WARDYN_DEFAULT_POLICY /b.json
  { [ ! -L "${sym_env}" ] && [ "$(stat -c '%a' "${sym_env}")" = 600 ]; } \
    || fail "env_set over a ${plant} ${sym_env}.tmp left $(ls -l "${sym_env}")"
  { [ ! -s "${elsewhere}" ] && [ ! -s "${sym_env}.tmp" ]; } \
    || fail "env_set wrote WARDYN_AGE_KEY through a planted ${plant} ${sym_env}.tmp"
  [ "$(env_get "${sym_env}" WARDYN_DEFAULT_POLICY)" = /b.json ] || fail "env_set did not replace the value over a ${plant} .tmp"
  [ -z "$(find "${dir}" -maxdepth 1 -name ".env-${plant}.?*" ! -name ".env-${plant}.tmp")" ] \
    || fail "env_set left a rewrite temp beside ${sym_env}"
done

# 3e) B12b-F2 — .env must be born 0600, not chmod'd 600 after the fact. Between
# the old `cp .env.example .env` (born at the caller's umask, 0644 by default)
# and cmd_up's first `chmod 600`, ensure_age_key_or_die ran and wrote
# WARDYN_AGE_KEY (the secret-store master key) into that world-readable file —
# the same shape T4 in test-install-sh-trust.sh pins for install.sh's own
# .env. ensure_env_file now uses `install -m 600`, which sets the mode
# ATOMICALLY at creation, so there is no window a chmod has to close.
# Run under `umask 022` (a plain default) with no chmod in play at all: nothing
# but the install call itself can produce 0600.
example_env="${dir}/.env.example-fixture"
printf '# example\nWARDYN_ADMIN_TOKEN=demo-admin-token\n' > "${example_env}"

fresh_env="${dir}/.env-fresh"
( umask 022; ensure_env_file "${example_env}" "${fresh_env}" )
got="$(stat -c '%a' "${fresh_env}")"
[ "${got}" = "600" ] || fail "ensure_env_file bore ${fresh_env} at mode ${got} under umask 022, want 600"
grep -q '^WARDYN_ADMIN_TOKEN=demo-admin-token$' "${fresh_env}" || fail "ensure_env_file did not copy the example's content"

# neg: an existing .env (the upgrade path) keeps its content and its mode —
# never re-copied over. Already 600, so an idempotent repair chmod (R-04, see
# the next case) is a no-op here.
upgrade_env="${dir}/.env-upgrade"
printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1PREEXISTING\n' > "${upgrade_env}"
chmod 600 "${upgrade_env}"
( umask 022; ensure_env_file "${example_env}" "${upgrade_env}" )
got="$(stat -c '%a' "${upgrade_env}")"
[ "${got}" = "600" ] || fail "ensure_env_file changed an existing .env's mode to ${got} on the upgrade path, want unchanged 600"
grep -q '^WARDYN_AGE_KEY=AGE-SECRET-KEY-1PREEXISTING$' "${upgrade_env}" \
  || fail "ensure_env_file overwrote an existing .env's content on the upgrade path"

# R-04: a PRE-EXISTING .env that is world-readable for some reason OTHER than
# this script's own writes — hand-created, restored from a backup, written by
# a tool that does not preserve mode, or left behind by a run that died mid-
# creation before this fix existed — must still be REPAIRED to 600, not left
# alone. The four `chmod 600` calls B12b-F2 removed from cmd_up ran
# unconditionally on every `up` for exactly this reason; ensure_env_file's
# `else` branch is what replaces them. ensure_age_key_or_die runs right after
# this in cmd_up and writes WARDYN_AGE_KEY into the file, so a strict no-op on
# the existing-file branch would leave that write landing in a 644 file.
repair_env="${dir}/.env-repair"
printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1WORLDREADABLE\n' > "${repair_env}"
chmod 644 "${repair_env}"
( umask 022; ensure_env_file "${example_env}" "${repair_env}" )
got="$(stat -c '%a' "${repair_env}")"
[ "${got}" = "600" ] || fail "ensure_env_file left a pre-existing 644 .env at mode ${got}, want repaired to 600 (R-04 — the removed chmods were also a repair, not only a creation-time step)"
grep -q '^WARDYN_AGE_KEY=AGE-SECRET-KEY-1WORLDREADABLE$' "${repair_env}" \
  || fail "ensure_env_file's mode repair changed the existing .env's content"

# 4) An explicit operator override wins outright and clears the auto marker.
got="$(resolve_default_policy "${env_file}" "/my/custom.json" '{}' "1")"
[ "$got" = "/my/custom.json" ] || fail "explicit override not honored, got '$got'"
[ "$(env_get "${env_file}" WARDYN_DEFAULT_POLICY_AUTO)" = "0" ] || fail "explicit override did not clear the auto marker"

# 5) A later plain run (no override) must leave the operator's value alone,
# even with a model signal present — the marker says it's no longer ours.
got="$(resolve_default_policy "${env_file}" "" '{}' "1")"
[ "$got" = "/my/custom.json" ] || fail "auto-pick clobbered an operator override, got '$got'"

# 5b) #2221: a value the operator edits after a pick is kept (the marker records the
# path WE picked, and an edited value no longer equals it), and clears the marker.
: > "${dir}/.env-edit"
resolve_default_policy "${dir}/.env-edit" "" '{}' "" >/dev/null
env_set "${dir}/.env-edit" WARDYN_DEFAULT_POLICY /my/stricter.json
got="$(resolve_default_policy "${dir}/.env-edit" "" '{}' "1")"
[ "$got" = "/my/stricter.json" ] || fail "a hand-edited WARDYN_DEFAULT_POLICY was overwritten by the next up, got '$got' (#2221)"
[ "$(env_get "${dir}/.env-edit" WARDYN_DEFAULT_POLICY_AUTO)" = "0" ] || fail "a kept hand edit did not clear the auto marker (#2221)"
# ...a legacy bare marker "1" on a value pick_policy can never return is a hand edit too,
printf 'WARDYN_DEFAULT_POLICY=/my/stricter.json\nWARDYN_DEFAULT_POLICY_AUTO=1\n' > "${dir}/.env-legacy"
got="$(resolve_default_policy "${dir}/.env-legacy" "" '{}' "1")"
[ "$got" = "/my/stricter.json" ] || fail "a hand edit under a legacy marker=1 was overwritten, got '$got' (#2221)"
# ...while the legacy marker on a picked value still re-picks (the model path showed up).
printf 'WARDYN_DEFAULT_POLICY=/examples/policies/demo.json\nWARDYN_DEFAULT_POLICY_AUTO=1\n' > "${dir}/.env-legacy2"
got="$(resolve_default_policy "${dir}/.env-legacy2" "" '{}' "1")"
[ "$got" = "/examples/policies/claude-llm.json" ] || fail "a legacy marker=1 on a picked value no longer re-picks, got '$got'"

# 5a) F150 — a FAILED age-key mint refuses the stack instead of shrugging.
# cmd_up used to warn twice ("this wardynd build may predate the flag";
# "Continuing with an ephemeral key — fine for now, but secrets won't survive a
# container restart") and boot anyway. On this compose topology — persistent
# postgres volume, restart: unless-stopped — an ephemeral key does not lose
# secrets on restart, it makes wardynd UNBOOTABLE on its second start
# (loadOrCreateSecret fails closed rather than overwrite), with the rows written
# under the first boot's identity unrecoverable. install.sh dies on this and the
# Helm chart fails the render on it; up.sh was the front door that did not.
#
# The `docker` shell function below is the whole fixture: no daemon is reachable
# from this test and none is needed. A function beats PATH lookup, so the
# extracted ensure_age_key_or_die calls THIS.
MINT_MODE=ok
MINT_CALLS=0
docker() {  # only `run … -gen-age-key` is ever reached from this function
  MINT_CALLS=$((MINT_CALLS + 1))
  case "${MINT_MODE}" in
    ok)     echo "AGE-SECRET-KEY-1TESTONLYQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L" ;;
    silent) : ;;                                            # exit 0, prints nothing
    boom)   echo "Unable to find image 'wardyn/wardynd:local' locally" >&2
            echo "docker: Error response from daemon: pull access denied." >&2
            return 125 ;;
  esac
}

age_env="${dir}/.env-age"

# Already persisted: no mint at all, and the existing key is left alone.
printf 'WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE\n' > "${age_env}"
MINT_CALLS=0
ensure_age_key_or_die "${age_env}" >/dev/null 2>&1 \
  || fail "ensure_age_key_or_die refused an .env that already carries a persisted key"
[ "${MINT_CALLS}" = 0 ] || fail "ensure_age_key_or_die re-minted over an existing WARDYN_AGE_KEY (${MINT_CALLS} calls)"
grep -q '^WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE$' "${age_env}" || fail "ensure_age_key_or_die overwrote an existing key"

# Every spelling compose reads is that key too: no mint, and the file stays byte for byte.
MINT_CALLS=0
for line in 'WARDYN_AGE_KEY="AGE-SECRET-KEY-1ALREADYHERE"' "WARDYN_AGE_KEY='AGE-SECRET-KEY-1ALREADYHERE'  # keep" \
            'export WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE' '  WARDYN_AGE_KEY = AGE-SECRET-KEY-1ALREADYHERE # keep' \
            'WARDYN_AGE_KEY: AGE-SECRET-KEY-1ALREADYHERE' $'WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE\r' \
            $'WARDYN_AGE_KEY=AGE-SECRET-KEY-1OLDER\nWARDYN_AGE_KEY="AGE-SECRET-KEY-1ALREADYHERE"'; do
  printf '%s\n' "${line}" > "${age_env}"; cp "${age_env}" "${age_env}.before"
  [ "$(env_age_key "${age_env}")" = AGE-SECRET-KEY-1ALREADYHERE ] || fail "env_age_key read '$(env_age_key "${age_env}")' from: ${line}"
  ( ensure_age_key_or_die "${age_env}" ) >/dev/null 2>&1 || fail "ensure_age_key_or_die refused a key compose accepts: ${line}"
  cmp -s "${age_env}" "${age_env}.before" || fail "ensure_age_key_or_die changed an .env that holds a key: ${line}"
done
# A value that cannot be read stops the run: it may be the only copy of the key.
for line in 'WARDYN_AGE_KEY=${MY_KEY}' 'WARDYN_AGE_KEY="AGE-SECRET-KEY-1ALREADYHERE' "WARDYN_AGE_KEY=age-key-from-the-vault" \
            $'\xef\xbb\xbfWARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE' 'set WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE' \
            $'WARDYN_AGE_KEY=AGE-SECRET-KEY-1ALREADYHERE\nWARDYN_AGE_KEY=' $'WARDYN_AGE_KEY="\nAGE-SECRET-KEY-1ALREADYHERE"'; do
  printf '%s\n' "${line}" > "${age_env}"; cp "${age_env}" "${age_env}.before"
  out="$( ( ensure_age_key_or_die "${age_env}" ) 2>&1 )" && fail "ensure_age_key_or_die went on over a key it cannot read: ${line}"
  case "${out}" in *"cannot read"*) ;; *) fail "the refusal does not say the key cannot be read: ${out}" ;; esac
  case "${out}" in *1ALREADYHERE*) fail "the refusal prints the key" ;; esac
  cmp -s "${age_env}" "${age_env}.before" || fail "ensure_age_key_or_die replaced a key it could not read: ${line}"
done
if [ "$(id -u)" != 0 ]; then
  chmod 000 "${age_env}"
  ( ensure_age_key_or_die "${age_env}" ) >/dev/null 2>&1 && fail "ensure_age_key_or_die went on over an .env it cannot open"
  chmod 600 "${age_env}"
fi
# Nothing set, or only another variable or a comment naming it, is no key.
for line in 'WARDYN_AGE_KEY=' 'WARDYN_AGE_KEY="" # empty' 'WARDYN_AGE_KEY= # none yet' '# WARDYN_AGE_KEY=AGE-SECRET-KEY-...' \
            'OLD_WARDYN_AGE_KEY=AGE-SECRET-KEY-1OLD' 'WARDYN_AGE_KEY_FILE=/x'; do
  printf '%s\n' "${line}" > "${age_env}"
  key="$(env_age_key "${age_env}")" || fail "env_age_key refused an .env that sets no key: ${line}"
  [ -z "${key}" ] || fail "env_age_key read '${key}' from: ${line}"
done
[ "${MINT_CALLS}" = 0 ] || fail "a key was minted beside one already there (${MINT_CALLS} calls)"

# A working mint persists the key it got.
: > "${age_env}"
MINT_MODE=ok
ensure_age_key_or_die "${age_env}" >/dev/null 2>&1 \
  || fail "ensure_age_key_or_die refused a successful mint"
[ "$(env_get "${age_env}" WARDYN_AGE_KEY)" = "AGE-SECRET-KEY-1TESTONLYQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L" ] \
  || fail "a successful mint was not persisted to .env"

# THE regression: a mint that yields no key must stop the stack, not warn it on.
for mode in silent boom; do
  : > "${age_env}"
  MINT_MODE="${mode}"
  out="$( ( ensure_age_key_or_die "${age_env}" ) 2>&1 )" && st=0 || st=$?
  [ "${st}" != 0 ] || fail "a failed age-key mint (${mode}) returned SUCCESS — up.sh would boot the stack with an ephemeral key: ${out}"
  case "${out}" in
    *"fine for now"*) fail "the failed-mint message (${mode}) still reassures with 'fine for now': ${out}" ;;
  esac
  case "${out}" in
    *"crash-loops on its SECOND start"*) ;;
    *) fail "the failed-mint message (${mode}) does not state the real consequence (an unbootable daemon, not lost secrets): ${out}" ;;
  esac
  case "${out}" in
    *"WARDYN_AGE_KEY=AGE-SECRET-KEY-"*) ;;
    *) fail "the failed-mint message (${mode}) names no way out: ${out}" ;;
  esac
  [ -z "$(env_get "${age_env}" WARDYN_AGE_KEY)" ] || fail "a failed mint wrote a WARDYN_AGE_KEY anyway (${mode})"
done
# ...and the daemon's own error text survives into the refusal, so "no such
# image" is distinguishable from "the daemon went away". 2>/dev/null used to
# discard it and the warning asserted ONE cause ("may predate the flag").
MINT_MODE=boom
: > "${age_env}"
out="$( ( ensure_age_key_or_die "${age_env}" ) 2>&1 )" || true
case "${out}" in
  *"pull access denied"*) ;;
  *) fail "the refusal swallowed the mint's own error, so the operator cannot tell WHY it failed: ${out}" ;;
esac
unset -f docker

# 5b) F012 — WARDYN_LOCAL_MODE=true alongside a configured WARDYN_OIDC_ISSUER is
# the one pair resolveLocalMode (cmd/wardynd/boot_flags.go) REFUSES to boot on.
# up.sh used to warn that local mode "bypasses SSO entirely (no login required)"
# — the opposite of what happens — and then spend a full build+boot cycle to die
# on a generic "wardynd did not become healthy".
lm_env="${dir}/.env-lm"

printf 'WARDYN_LOCAL_MODE=true\nWARDYN_OIDC_ISSUER=https://idp.example.com\n' > "${lm_env}"
out="$( ( refuse_local_mode_with_oidc "${lm_env}" ) 2>&1 )" && st=0 || st=$?
[ "${st}" != 0 ] || fail "up.sh proceeds on WARDYN_LOCAL_MODE=true + WARDYN_OIDC_ISSUER — wardynd refuses to boot on exactly that pair"
case "${out}" in
  *"bypasses SSO entirely"*) fail "the refusal still repeats the stale 'bypasses SSO entirely' model: ${out}" ;;
esac
case "${out}" in
  *WARDYN_LOCAL_MODE=false*) ;;
  *) fail "the refusal does not name the keep-SSO remedy: ${out}" ;;
esac
case "${out}" in
  *WARDYN_OIDC_ISSUER*) ;;
  *) fail "the refusal does not name the keep-no-auth remedy: ${out}" ;;
esac
# deploy/compose/docker-compose.yaml's wardynd service does not forward
# WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC, so offering it here as a settable remedy
# would send the operator to a variable this path ignores. If the compose file
# ever forwards it, THIS is the assertion to change.
grep -q 'WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC' "${REPO_ROOT}/deploy/compose/docker-compose.yaml" \
  && fail "docker-compose.yaml now forwards WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC — up.sh's refusal says it does not, and should now offer it as a real override"
case "${out}" in
  *"does not"*"forward it"*) ;;
  *) fail "the refusal names no override caveat — an operator will try WARDYN_ALLOW_LOCAL_MODE_WITH_OIDC in .env and get no effect: ${out}" ;;
esac

# Neither half alone is the refused pair: a local-mode box with no issuer, and
# an SSO box with local mode off, must both pass straight through.
printf 'WARDYN_LOCAL_MODE=true\nWARDYN_OIDC_ISSUER=\n' > "${lm_env}"
refuse_local_mode_with_oidc "${lm_env}" >/dev/null 2>&1 \
  || fail "refused a plain local-mode .env with no OIDC issuer — that is the default compose posture"
printf 'WARDYN_LOCAL_MODE=false\nWARDYN_OIDC_ISSUER=https://idp.example.com\n' > "${lm_env}"
refuse_local_mode_with_oidc "${lm_env}" >/dev/null 2>&1 \
  || fail "refused a correctly-configured SSO .env (local mode off)"


# 6) wardyn_cli_prefix: no bin/wardyn extracted -> bare "wardyn" fallback.
got="$(wardyn_cli_prefix "${dir}")"
[ "$got" = "wardyn" ] || fail "cli prefix without bin/wardyn got '$got'"

# 7) bin/wardyn present (what seed_host_proxy leaves behind) -> ./bin/wardyn.
mkdir -p "${dir}/bin"
: > "${dir}/bin/wardyn"; chmod +x "${dir}/bin/wardyn"
got="$(wardyn_cli_prefix "${dir}")"
[ "$got" = "./bin/wardyn" ] || fail "cli prefix with bin/wardyn got '$got'"

echo "test-up-policy: self-test PASS"
