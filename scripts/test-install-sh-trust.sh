#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# F10-install-trust-path probe — stub-driven END-TO-END execution of the root
# install.sh (no docker, no network, no root). The daemon and the network are
# stubs on a private PATH (docker, curl), so the script's own control flow is
# what runs; chmod is a RECORD-ONLY stub, so a mode the script claims to be BORN
# with cannot have been chmod'd into place behind the assertion's back.
#
# T2 goes further and replaces the PATH itself with a MAC-SHAPED one — a symlink
# farm over /usr/bin and /bin with `sha256sum` REMOVED — because a `sha256sum`
# stub that merely exits 127 is still FOUND by `command -v`, which sends
# install.sh down its die branch instead of through the `shasum -a 256` fallback
# that case exists to exercise.
#
# Wired into `make test-scripts` beside scripts/test-install-sh.sh, which is the
# text-only half of the same coverage. cmd/wardynd/install_sh_trust_guard_test.go
# pins the SHAPE of the fixes below in Go; this file proves they hold when the
# script actually runs.
#
# Run (read-only — no docker, no network, no writes outside mktemp):
#   bash scripts/test-install-sh-trust.sh
#
# Exit 0 = every invariant held. Exit 1 = at least one FAILED. Each case is a
# separately-named invariant; the summary line at the end lists which fell.
#
# Expected:
#   T1 PASS   happy path mints a 48-hex admin token and an AGE key
#   T2 PASS   mac-shaped PATH (no sha256sum) mints via `shasum -a 256`      (H1)
#   T3 PASS   second `docker run … -gen-age-key` fails -> refuses to guess   (H2)
#   T4 PASS   .env is born 0600 with no chmod at all                        (H6)
#   T5 PASS   upgrade re-mints an empty/quoted-empty/placeholder token, leaves
#             a real one alone, and refuses a keyless .env (8 rows)         (H16)
#   T6 PASS   pins today's accepted risk — a tampered compose file installs
#             uncaught (docs/VERIFY.md; THREAT-MODEL §5 residual 32). Set
#             WARDYN_EXPECT_COMPOSE_DIGEST=1 once a digest exists, to flip
#             this to asserting the tamper is refused instead.          (H3)
#   T7 PASS   the documented upgrade — re-run the installer over a RUNNING
#             stack — completes instead of dying on its own containers  (C01)
#   T8 PASS   …while a FRESH install colliding with a foreign stack still refuses
#   T9 PASS   the refusal's printed recipe, run verbatim, yields a SECOND
#             install: own root, own namespace, own port      (adversarial C2/C4)
#   T10 PASS  upgrade MERGES WARDYN_AGENT_IMAGES — a hand-added key survives (C02)
#   T11 PASS  the banner names the port .env pins, not this invocation's   (C04)
#   T12 PASS  upgrade backfills WARDYN_SSH_ADVERTISE from .env's port      (C03)
#   T13 PASS  a QUOTED WARDYN_AGE_KEY — a shape compose accepts — is a key  (C05)
#   T14 PASS  a refused upgrade writes nothing: .env and compose untouched (C06)
#   T15 PASS  every network fetch carries a timeout                    (perf2-C2)
#   T20 PASS  a WARDYN_VERSION carrying `../` is refused before any fetch —
#             no request leaves the ${REPO} path (4 rows + 2 counterweights) (F183)
#   T21 PASS  the success banner is an OBSERVATION: `up` carries --wait when the
#             compose supports it, an unhealthy stack fails with the daemon log
#             and no banner, and an old compose still installs             (F037)
#   T22 PASS  an upgrade never discards WARDYN_PORT in silence — it names the
#             stored port and the remedy, and does not move the port       (F036)
#   T23 PASS  the SSH listener this installer turns on is disclosed on EVERY
#             install, not only when the CLI happened to land               (F153)
#   T24 PASS  a compose too old for `up --wait` says nothing probed wardynd and
#             names the log command, instead of asserting health it never saw (F231)
#   T25 PASS  an upgrade never writes .env through a leftover 0644 or symlinked
#             .env.tmp: .env ends 0600 and the link target stays empty
#   T26 PASS  the closing offer to build the Claude Code image: yes pins only
#             that entry (.env stays 0600) and restarts the daemon; a failed
#             build or fetch never fails the install; no terminal skips; an
#             upgrade keeps a local pin and leaves a foreign one alone
set -u

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALL="${ROOT}/install.sh"
[ -f "${INSTALL}" ] || { echo "install.sh not found at ${INSTALL}" >&2; exit 2; }

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
FAILED=()
PASSED=()
SKIPPED=()

pass() { PASSED+=("$1"); echo "PASS  $1"; }
fail() { FAILED+=("$1"); echo "FAIL  $1 — $2"; }
skip() { SKIPPED+=("$1"); echo "SKIP  $1 — $2"; }

EMPTY_SHA48="$(printf '' | sha256sum | cut -c1-48)"   # e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934c

# ── stub toolchain ─────────────────────────────────────────────────────────
# make_stubs DIR MODE — MODE selects behaviors; state lives in DIR/state.
make_stubs() {
  local bin="$1" mode="$2"
  mkdir -p "${bin}" "${bin}/state"
  # docker: info / compose version / ps -a / run … -gen-age-key / compose pull / compose up
  cat > "${bin}/docker" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
case "$1" in
  info) exit 0 ;;
  compose)
    shift
    case "$1" in
      version) echo "Docker Compose version v2.99.0"; exit 0 ;;
      up)
        # install.sh probes for --wait before using it (it landed in Compose
        # v2.1.1 and the script's only floor is "v2"). Answer the probe the way
        # a modern compose does — unless state/no-wait-flag says this is an old
        # one, which is the fallback path.
        if [ "${2:-}" = "--help" ]; then
          echo "Usage:  docker compose up [OPTIONS] [SERVICE...]"
          [ -f "${state}/no-wait-flag" ] || echo "      --wait   Wait for services to be running|healthy."
          exit 0
        fi
        echo "compose $*" >> "${state}/compose.log"
        if [ -f "${state}/up-unhealthy" ]; then
          echo "container wardyn-api is unhealthy" >&2; exit 1
        fi
        exit 0 ;;
      pull)
        echo "compose $*" >> "${state}/compose.log"
        if [ -f "${state}/pull-fails" ]; then echo "failed to pull: no space left on device" >&2; exit 1; fi
        exit 0 ;;
      logs) echo "wardynd | FATAL: migration 0060 failed: constraint violated"; exit 0 ;;
      *) exit 0 ;;
    esac ;;
  ps) cat "${state}/ps-names" 2>/dev/null; exit 0 ;;   # no file -> no names -> no "already exists" die
  build)
    echo "build $*" >> "${state}/build.log"
    if [ -f "${state}/build-fails" ]; then echo "docker: build failed" >&2; exit 1; fi
    exit 0 ;;
  run)
    n=$(( $(cat "${state}/runs" 2>/dev/null || echo 0) + 1 )); echo "$n" > "${state}/runs"
    if [ -f "${state}/fail-second-run" ] && [ "$n" -eq 2 ]; then
      echo "docker: transient failure" >&2; exit 125
    fi
    # A real key from `wardynd -gen-age-key` is bech32 after the prefix; the
    # script only greps the prefix, so a fixed suffix per call is enough.
    echo "AGE-SECRET-KEY-1STUB${n}QPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L"
    exit 0 ;;
  *) exit 0 ;;
esac
EOF
  # curl: release listing, the compose file (optionally tampered), CLI asset 404.
  cat > "${bin}/curl" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
printf '%s\n' "$*" >> "${state}/curl.log"
out=""; url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
case "${url}" in
  *api.github.com/repos/*/releases?per_page=1*) echo '[{"tag_name": "v0.6.6"}]'; exit 0 ;;
  *raw.githubusercontent.com/*/deploy/compose/docker-compose.yaml)
    body='services: {wardynd: {image: "${WARDYN_WARDYND_IMAGE}"}}'
    [ -f "${state}/tamper-compose" ] && body='services: {wardynd: {image: "evil/wardynd:latest", ports: ["0.0.0.0:8080:8080"], environment: {WARDYN_LOCAL_MODE: "true"}}}'
    [ -n "${out}" ] && printf '%s\n' "${body}" > "${out}"
    exit 0 ;;
  *github.com/*/archive/refs/tags/*.tar.gz)
    # The release's source archive, which the optional image build downloads.
    [ -f "${state}/no-archive" ] && exit 22
    [ -n "${out}" ] && cp "${state}/src.tar.gz" "${out}"
    exit 0 ;;
  *releases/download/*) exit 22 ;;   # CLI + SHA256SUMS: not served -> the script's skip path
  *) exit 22 ;;
esac
EOF
  # The source archive the curl stub serves: one top directory, as GitHub's tag
  # archives have, holding only the recipe the build looks for.
  mkdir -p "${bin}/state/srcroot/wardyn-0.6.6/deploy/images/claude-code"
  echo "FROM scratch" > "${bin}/state/srcroot/wardyn-0.6.6/deploy/images/claude-code/Dockerfile"
  tar -czf "${bin}/state/src.tar.gz" -C "${bin}/state/srcroot" wardyn-0.6.6
  # chmod: RECORD-ONLY — it deliberately does not exec the real chmod. install.sh
  # must reach 0600 by creating .env under `umask 077`, so with this stub in
  # place any chmod it might make is a no-op and cannot be what T4 observes.
  cat > "${bin}/chmod" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
echo "chmod $*" >> "${state}/chmod.log"
exit 0
EOF
  case "${mode}" in
    no-sha256sum)
      # A mac-shaped PATH: macOS ships perl's `shasum` and no GNU coreutils, so
      # `command -v sha256sum` must FAIL. A stub that exits 127 does not emulate
      # that — command -v still finds it — so build a symlink farm over the real
      # /usr/bin and /bin and take `sha256sum` out of it. T2 runs with
      # PATH="${bin}:${macbin}", so the stubs above still win and nothing else
      # about the host changes.
      local macbin="${bin}/macbin" real_sha
      mkdir -p "${macbin}"
      ln -sf -t "${macbin}" /usr/bin/* /bin/* 2>/dev/null || true
      rm -f "${macbin}/sha256sum"
      if [ ! -e "${macbin}/shasum" ]; then
        # This host has no perl `shasum` to symlink, so shim one onto the real
        # sha256sum by ABSOLUTE path — install.sh still cannot see one on PATH.
        real_sha="$(command -v sha256sum)"
        cat > "${macbin}/shasum" <<EOF
#!/usr/bin/env bash
# \`shasum -a 256 [FILE]\` -> ${real_sha}
args=()
while [ \$# -gt 0 ]; do
  case "\$1" in
    -a) shift 2 ;;
    -a*) shift ;;
    *) args+=("\$1"); shift ;;
  esac
done
exec "${real_sha}" "\${args[@]}"
EOF
        chmod +x "${macbin}/shasum"
      fi
      ;;
  esac
  chmod +x "${bin}"/*
}

# run_install STUBDIR HOMEDIR [extra env…] — runs install.sh under the stubs.
# Set PATHX first to replace the stub PATH wholesale; T2 is the only caller that
# does, and it resets it after. Set WHOMEX=none to drop WARDYN_HOME, so the run
# lands wherever install.sh's OWN default root resolves — which is the whole
# subject of T9, where a second namespace must not reuse the first install's
# ~/.wardyn.
PATHX=""
WHOMEX=""
SHELLX=""
run_install() {
  local bin="$1" home="$2"; shift 2
  local -a envx=(PATH="${PATHX:-${bin}:/usr/bin:/bin}" HOME="${home}" WARDYN_VERSION=v0.6.6 WARDYN_BUILD_CLAUDE_IMAGE=no)
  [ "${WHOMEX}" = none ] || envx+=(WARDYN_HOME="${home}/.wardyn")
  # NOTTY=1 runs it in a new session, so /dev/tty cannot be opened: the shape of
  # `curl … | sh` from a script, a container without -t, or CI.
  ${NOTTY:+setsid -w} env -i "${envx[@]}" "$@" ${SHELLX:-sh} "${INSTALL}" > "${home}/install.out" 2>&1
}

# upgrade_fixture DIR [KEY=VALUE…] — a live 0.6.5-era install at DIR/home/.wardyn:
# stubs and an .env with a real store key and a real admin token. Extra
# KEY=VALUE lines are appended to the .env verbatim. It deliberately leaves the
# docker stub reporting NO containers: a case pinning some other upgrade defect
# must reach the upgrade branch, not be satisfied by the existing-stack refusal
# T7 owns.
upgrade_fixture() {
  local d="$1"; shift
  make_stubs "${d}/bin" default
  mkdir -p "${d}/home/.wardyn"
  {
    echo "# Generated by install.sh for Wardyn v0.6.5. Safe to edit."
    echo "WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBOLDQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L"
    echo "WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718"
    printf '%s\n' "$@"
  } > "${d}/home/.wardyn/.env"
}

env_val() { grep -E "^$2=" "$1" | tail -1 | cut -d= -f2-; }

# ── T1: happy path ─────────────────────────────────────────────────────────
t="T1 happy path mints KEY + 48-hex admin token"
d="${WORK}/t1"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  key="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGE_KEY)"
  tok="$(env_val "${d}/home/.wardyn/.env" WARDYN_ADMIN_TOKEN)"
  if [[ "${key}" == AGE-SECRET-KEY-1* ]] && [[ "${tok}" =~ ^[0-9a-f]{48}$ ]]; then pass "${t}"
  else fail "${t}" "key='${key}' token='${tok}'"; fi
else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T2: host without sha256sum (macOS default) ─────────────────────────────
# install_cli's CLI checksum had a shasum fallback; the ADMIN TOKEN derivation
# did not. sh has no pipefail, so the pipeline's status was `cut`'s (0) and
# set -e never fired: TOKEN="" landed in .env, and the compose file's
# `${WARDYN_ADMIN_TOKEN:-demo-admin-token}` substitutes the PUBLISHED demo token
# for an empty value. Both sites now route through install.sh's sha256_hex.
#
# This case runs on the MAC-SHAPED PATH make_stubs builds: no `sha256sum` on it
# at all, so `command -v sha256sum` fails and `shasum -a 256` is the code that
# actually hashes. Refusing to install is NOT accepted here — a mac must get a
# working token, and an earlier version of this case that accepted either
# outcome passed while the fallback was never once executed.
t="T2 admin token is minted via \`shasum -a 256\` on a mac-shaped PATH (no sha256sum)"
d="${WORK}/t2"; make_stubs "${d}/bin" no-sha256sum; mkdir -p "${d}/home"
PATHX="${d}/bin:${d}/bin/macbin"
if run_install "${d}/bin" "${d}/home"; then
  tok="$(env_val "${d}/home/.wardyn/.env" WARDYN_ADMIN_TOKEN)"
  if [[ "${tok}" =~ ^[0-9a-f]{48}$ ]]; then pass "${t}"
  else fail "${t}" "WARDYN_ADMIN_TOKEN='${tok}' (empty -> compose falls through to demo-admin-token)"; fi
else
  fail "${t}" "install.sh exited $? and minted nothing — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"
fi
PATHX=""

# ── T3: the second -gen-age-key run fails ──────────────────────────────────
# install.sh dies when the FIRST `-gen-age-key` run yields no key; the token
# derivation had no such guard, so a transient docker failure on the SECOND run
# hashed an empty stdin and the token became the first 48 hex of sha256("") — a
# public constant. mint_admin_token now checks the mint before hashing it.
t="T3 admin token is never sha256(\"\") when the second docker run fails"
d="${WORK}/t3"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/fail-second-run"
if run_install "${d}/bin" "${d}/home"; then
  tok="$(env_val "${d}/home/.wardyn/.env" WARDYN_ADMIN_TOKEN)"
  if [ "${tok}" = "${EMPTY_SHA48}" ] || [ -z "${tok}" ]; then
    fail "${t}" "token='${tok}' == sha256('')[0:48]='${EMPTY_SHA48}'"
  else pass "${t}"; fi
else pass "${t} (script refused instead)"; fi

# T3b — the same failure when the script is run by bash. bash clears errexit
# inside a command substitution, so without the explicit check in
# mint_admin_token the empty key was hashed and installed as the admin token.
t="T3b admin token is never sha256(\"\") when the second docker run fails under bash"
d="${WORK}/t3b"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/fail-second-run"
SHELLX=bash
if run_install "${d}/bin" "${d}/home"; then
  tok="$(env_val "${d}/home/.wardyn/.env" WARDYN_ADMIN_TOKEN)"
  if [ "${tok}" = "${EMPTY_SHA48}" ] || [ -z "${tok}" ]; then
    fail "${t}" "token='${tok}' == sha256('')[0:48]='${EMPTY_SHA48}'"
  else pass "${t}"; fi
else pass "${t} (script refused instead)"; fi
SHELLX=""

# ── T4: .env must never exist world-readable ───────────────────────────────
# `cat > .env` ran under the caller's umask (022 by default) and was chmod 600
# only afterwards. The file holds WARDYN_AGE_KEY (the secret-store master key)
# and WARDYN_ADMIN_TOKEN for that window, and the upgrade path's env_set
# `> .env.tmp && mv` had the same shape. install.sh now sets `umask 077` around
# the whole .env block and restores OLD_UMASK after it.
#
# The whole run happens under `umask 022` with the RECORD-ONLY chmod stub, so
# nothing but install.sh's own umask can produce a 0600 file — which is why
# install.sh needs no `chmod 600 .env` and no longer carries one. The stub's log
# is read only to name what it swallowed when this fails.
t="T4 .env is born 0600 under umask 022, with every chmod stubbed out"
d="${WORK}/t4"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
( umask 022; run_install "${d}/bin" "${d}/home" ) || true
mode="$(stat -c '%a' "${d}/home/.wardyn/.env" 2>/dev/null || echo '?')"
if [ "${mode}" = "600" ]; then pass "${t}"
else fail "${t}" ".env is ${mode} after the run; chmod calls the stub swallowed: $(tr '\n' ';' < "${d}/bin/state/chmod.log" 2>/dev/null || echo none)"; fi

# ── T5: upgrade path must not carry a non-credential admin token forward ───
# The upgrade branch rewrites only the version-derived lines, so a box that
# installed under T2/T3 stayed on the empty token across every upgrade and the
# "Upgrading" banner said nothing. It now re-mints and says so — and it decides
# by READING THE VALUE: the `grep -qE '^WARDYN_ADMIN_TOKEN=.'` predicate this
# replaced only asked whether SOME character followed the `=`, so `""`, `''`, a
# lone space and both placeholders an operator is likely to have pasted in all
# counted as credentials. A real token must survive untouched, so that row runs
# here too — a re-mint predicate that fires on everything is not a fix.
#
# Each row also asserts the mode: the fixture is a pre-`umask 077` install's
# 0644 .env, and install.sh has no chmod left, so 600 can only come from the
# mktemp + `mv` rewrite being born under the umask.
t5_case() { # LABEL EXISTING-VALUE EXPECT(remint|keep)
  local label="$1" existing="$2" expect="$3" t d tok mode
  t="T5/${label} upgrade re-mints WARDYN_ADMIN_TOKEN=${existing}"
  [ "${expect}" = keep ] && t="T5/${label} upgrade leaves a real WARDYN_ADMIN_TOKEN alone"
  d="${WORK}/t5-${label}"
  make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
  cat > "${d}/home/.wardyn/.env" <<EOF
# Generated by install.sh for Wardyn v0.6.5. Safe to edit.
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBOLDQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=${existing}
WARDYN_UP_PORT=8080
EOF
  /bin/chmod 644 "${d}/home/.wardyn/.env"
  if ! run_install "${d}/bin" "${d}/home"; then
    fail "${t}" "install.sh exited non-zero — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; return
  fi
  tok="$(env_val "${d}/home/.wardyn/.env" WARDYN_ADMIN_TOKEN)"
  mode="$(stat -c '%a' "${d}/home/.wardyn/.env" 2>/dev/null || echo '?')"
  if [ "${expect}" = keep ]; then
    [ "${tok}" = "${existing}" ] || { fail "${t}" "re-minted a real token: '${existing}' -> '${tok}'"; return; }
  elif ! [[ "${tok}" =~ ^[0-9a-f]{48}$ ]]; then
    fail "${t}" "left WARDYN_ADMIN_TOKEN='${tok}' (was '${existing}') — compose substitutes its published demo token for an empty value"; return
  fi
  [ "${mode}" = "600" ] || { fail "${t}" "the rewritten .env is ${mode}, not 600"; return; }
  pass "${t}"
}
t5_case empty    ''                 remint
t5_case dquoted  '""'               remint
t5_case squoted  "''"               remint
t5_case spaced   ' '                remint
t5_case demo     'demo-admin-token' remint
t5_case changeme 'change-me'        remint
t5_case real     'a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718' keep

# The upgrade path also refuses an .env whose store key is gone: minting a fresh
# WARDYN_AGE_KEY there would orphan every secret already written under the old
# one, so this is the condition install.sh stops on rather than repairs.
t="T5/nokey upgrade refuses an .env with no WARDYN_AGE_KEY"
d="${WORK}/t5-nokey"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
# Generated by install.sh for Wardyn v0.6.5. Safe to edit.
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_UP_PORT=8080
EOF
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh completed against an .env with no WARDYN_AGE_KEY line"
elif grep -q 'WARDYN_AGE_KEY' "${d}/home/install.out"; then pass "${t}"
else fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"; fi

# ── T6: tampered compose definition ────────────────────────────────────────
# install.sh fetches deploy/compose/docker-compose.yaml from a MUTABLE tag ref
# over raw.githubusercontent with no digest/SHA256SUMS check; the file is not
# among the cosign-signed release assets (release.yml's checksums +
# cosign-sign-blob steps). Accepted and published for 0.7 — docs/VERIFY.md and
# THREAT-MODEL §5 residual 32. This case never skips (#463): by default it
# PINS that accepted-risk state (the tamper is installed uncaught), and only
# asserts the fetch fails closed once WARDYN_EXPECT_COMPOSE_DIGEST=1 says a
# digest now exists — so a silent fix or a silent regression both show up.
t="T6 tampered compose file (pinned accepted-risk, or refused once digest-checked)"
d="${WORK}/t6"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/tamper-compose"
if run_install "${d}/bin" "${d}/home"; then accepted=1; else accepted=0; fi
if [ "${WARDYN_EXPECT_COMPOSE_DIGEST:-0}" != "1" ]; then
  if [ "${accepted}" = "1" ]; then
    pass "${t}"
  else
    fail "${t}" "install.sh now refuses a tampered compose file — set WARDYN_EXPECT_COMPOSE_DIGEST=1 to pin the fixed state, and update docs/VERIFY.md + THREAT-MODEL §5 residual 32"
  fi
elif [ "${accepted}" = "1" ]; then
  fail "${t}" "install.sh accepted a compose file naming evil/wardynd:latest on 0.0.0.0 with WARDYN_LOCAL_MODE=true"
else
  if grep -qi "checksum\|digest\|mismatch" "${d}/home/install.out"; then pass "${t}"
  else fail "${t}" "install.sh died for an unrelated reason: $(tail -1 "${d}/home/install.out")"; fi
fi

# ── T7: the upgrade the closing banner documents ───────────────────────────
# install.sh:328 tells the operator "Upgrade: re-run this installer at the new
# version". Every box that has ever run it has ${NS}-api on its daemon, and the
# existing-stack pre-flight fired on OUR OWN containers before the upgrade
# branch could be reached — so the documented procedure exited 1 with a message
# about a name collision, on every live install. T5's rows never saw it: their
# docker stub's `ps` printed nothing, which is the one state an upgrade is never
# in. The guard is now gated on .env NOT existing.
t="T7 the documented upgrade completes with the stack's own containers running"
d="${WORK}/t7"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
printf 'wardyn-api\nwardyn-postgres\n' > "${d}/bin/state/ps-names"   # the state a real upgrade is in
if run_install "${d}/bin" "${d}/home"; then
  img="$(env_val "${d}/home/.wardyn/.env" WARDYN_WARDYND_IMAGE)"
  if [ "${img}" = "ghcr.io/cjohnstoniv/wardynd:0.6.6" ]; then pass "${t}"
  else fail "${t}" "the upgrade ran but left WARDYN_WARDYND_IMAGE='${img}'"; fi
else
  fail "${t}" "install.sh exited $? on the procedure it prints — $(tail -4 "${d}/home/install.out" | tr '\n' ' ')"
fi

# ── T8: …and the collision it was written for still refuses ────────────────
# The counterweight to T7: gating the pre-flight on .env must not delete it. A
# FRESH install (no .env of ours anywhere) that finds a `wardyn-api` — a clone's
# stack, or another operator's — still stops, because compose would otherwise
# adopt containers this install does not own.
t="T8 a fresh install still refuses to collide with a stack it does not own"
d="${WORK}/t8"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
printf 'wardyn-api\n' > "${d}/bin/state/ps-names"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh installed straight over a foreign 'wardyn' stack"
elif grep -q "already exists" "${d}/home/install.out"; then pass "${t}"
else fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"; fi

# ── T9: the refusal's own remedy, executed ─────────────────────────────────
# The message printed `WARDYN_NS=… curl … | sh`: a command-prefix assignment
# applies to `curl`, NOT to the piped `sh` (/bin/sh is dash on most Linux), so
# pasting it verbatim re-ran the installer with a DEFAULT environment and
# reproduced the identical error. And even exported, it named no WARDYN_HOME —
# so the "second install" landed in the FIRST one's ~/.wardyn and merely
# redeployed it, sharing its age key, its admin token and its ports.
#
# This case does not read the message, it RUNS it: the only substitution is
# `curl -fsSL <this-url>` -> `cat install.sh`, which keeps the pipe and the
# assignments exactly where the message puts them.
t="T9 the printed 'install alongside it' recipe really produces a second install"
d="${WORK}/t9"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
printf 'wardyn-api\n' > "${d}/bin/state/ps-names"
WHOMEX=none; run_install "${d}/bin" "${d}/home"; WHOMEX=""
recipe="$(sed -n '/under a different name and free ports:/,/sh$/p' "${d}/home/install.out" | sed '1d')"
recipe="${recipe/curl -fsSL <this-url>/cat ${INSTALL}}"
if [ -z "${recipe}" ] || [[ "${recipe}" == *"<this-url>"* ]]; then
  fail "${t}" "no runnable recipe in the refusal: $(tr '\n' ' ' <<< "${recipe}")"
else
  env -i PATH="${d}/bin:/usr/bin:/bin" HOME="${d}/home" WARDYN_VERSION=v0.6.6 WARDYN_BUILD_CLAUDE_IMAGE=no \
      bash -c "${recipe}" > "${d}/home/recipe.out" 2>&1
  second="${d}/home/.wardyn2/.env"
  if [ ! -f "${second}" ]; then
    fail "${t}" "the recipe created no ~/.wardyn2 install — $(tail -2 "${d}/home/recipe.out" | tr '\n' ' ')"
  elif [ -e "${d}/home/.wardyn/.env" ]; then
    fail "${t}" "the recipe wrote into the FIRST install's ~/.wardyn as well"
  else
    ns="$(env_val "${second}" WARDYN_NS)"; port="$(env_val "${second}" WARDYN_UP_PORT)"
    if [ "${ns}" = wardyn2 ] && [ "${port}" = 8090 ]; then pass "${t}"
    else fail "${t}" "second install pinned WARDYN_NS='${ns}' WARDYN_UP_PORT='${port}'"; fi
  fi
fi

# ── T10: WARDYN_AGENT_IMAGES is a merge, not a rewrite ─────────────────────
# docs/UI-SANDBOXES.md tells operators to add their own images to this map. The
# upgrade branch env_set it wholesale from the three names this project
# publishes, so every hand-added entry vanished on the next upgrade — silently,
# under a comment promising "any hand edits — untouched". Rows still pointing at
# ghcr.io/<owner>/ are bumped; everything else survives; a published row the
# file never had (0.6.x seeded no claude-code) is added.
t="T10 upgrade merges WARDYN_AGENT_IMAGES and keeps a hand-added entry"
d="${WORK}/t10"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' \
  'WARDYN_AGENT_IMAGES={"codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5","aws-sso":"ghcr.io/cjohnstoniv/agent-aws-sso:0.6.5","vscode":"registry.corp.example/wardyn/agent-vscode:2.1"}'
if run_install "${d}/bin" "${d}/home"; then
  v="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [[ "${v}" != *'"vscode":"registry.corp.example/wardyn/agent-vscode:2.1"'* ]]; then
    fail "${t}" "the operator's vscode image was deleted: ${v}"
  elif [[ "${v}" != *'"codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.6"'* ]]; then
    fail "${t}" "codex-cli was not bumped to the new release: ${v}"
  elif [[ "${v}" != *'"claude-code":"ghcr.io/cjohnstoniv/agent-base:0.6.6"'* ]]; then
    fail "${t}" "claude-code — absent from 0.6.x .env files — was not added: ${v}"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# A trailing inline comment on the map line is not part of the map: the merge must still see an object,
# not read the line as malformed and replace the operator's rows with the published three.
t="T10b upgrade merges WARDYN_AGENT_IMAGES when the line ends in an inline comment"
d="${WORK}/t10b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' \
  'WARDYN_AGENT_IMAGES={"claude-code":"registry.corp.example/team/agent-claude-code:1","vscode":"registry.corp.example/wardyn/agent-vscode:2.1"} # ours'
if run_install "${d}/bin" "${d}/home"; then
  v="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [[ "${v}" != *'"vscode":"registry.corp.example/wardyn/agent-vscode:2.1"'* ]]; then
    fail "${t}" "the operator's vscode image was deleted: ${v}"
  elif [[ "${v}" != *'"claude-code":"registry.corp.example/team/agent-claude-code:1"'* ]]; then
    fail "${t}" "the operator's claude-code pin was replaced: ${v}"
  elif ls -a "${d}/home/.wardyn" | grep -q 'prev'; then
    fail "${t}" "the upgrade left its safety copies behind: $(ls -a "${d}/home/.wardyn" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T11: the banner describes the install, not the invocation ──────────────
# The upgrade branch leaves the ports in .env untouched BY DESIGN, and the
# banner printed ${WARDYN_PORT:-8080} — the process environment — so the
# documented upgrade of an 8090 install ended by sending the operator to
# http://127.0.0.1:8080, where nothing listens.
t="T11 the closing banner names the port .env pins, not this invocation's"
d="${WORK}/t11"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8090' 'WARDYN_SSH_PORT=2223'
if run_install "${d}/bin" "${d}/home"; then
  if grep -q 'Wardyn is running: http://127.0.0.1:8090' "${d}/home/install.out"; then pass "${t}"
  else fail "${t}" "banner said: $(grep 'Wardyn is running' "${d}/home/install.out")  (.env pins 8090)"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T12: the listener backfill reads .env too ──────────────────────────────
# WARDYN_SSH_ADVERTISE is what the console's attach pane and /healthz publish.
# Backfilling it from ${WARDYN_SSH_PORT:-2222} — the process environment — on a
# bare upgrade re-run advertised 2222 for a stack compose publishes on 2223,
# i.e. exactly the install the refusal message's own recipe tells you to make.
t="T12 upgrade backfills WARDYN_SSH_ADVERTISE from .env's WARDYN_SSH_PORT"
d="${WORK}/t12"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_SSH_PORT=2223'
if run_install "${d}/bin" "${d}/home"; then
  adv="$(env_val "${d}/home/.wardyn/.env" WARDYN_SSH_ADVERTISE)"
  if [ "${adv}" = "127.0.0.1:2223" ]; then pass "${t}"
  else fail "${t}" "WARDYN_SSH_ADVERTISE='${adv}' while .env publishes WARDYN_SSH_PORT=2223"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# An operator who turned the gateway off by commenting the line out must not get it back on an upgrade.
t="T12b upgrade does not re-enable an SSH listener the operator commented out"
d="${WORK}/t12b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' '# WARDYN_SSH_LISTEN=:2222'
if run_install "${d}/bin" "${d}/home"; then
  if grep -qE '^WARDYN_SSH_LISTEN=' "${d}/home/.wardyn/.env"; then
    fail "${t}" "WARDYN_SSH_LISTEN was appended over the commented-out line: $(grep -n WARDYN_SSH_LISTEN "${d}/home/.wardyn/.env" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T13: a quoted value is a value ─────────────────────────────────────────
# `WARDYN_AGE_KEY="AGE-SECRET-KEY-…"` is a shape docker compose accepts — it
# strips the quotes and the stack runs. The upgrade's refusal tested the RAW
# line, so it called that key ABSENT and stopped a healthy install with a false
# "has no WARDYN_AGE_KEY" claim. Both readers now share install.sh's env_get.
t="T13 a quoted WARDYN_AGE_KEY is read as present, not missing"
d="${WORK}/t13"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<'EOF'
# Generated by install.sh for Wardyn v0.6.5. Safe to edit.
WARDYN_AGE_KEY="AGE-SECRET-KEY-1STUBOLDQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L"
WARDYN_ADMIN_TOKEN="a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718"
WARDYN_UP_PORT=8080
EOF
if run_install "${d}/bin" "${d}/home"; then
  if grep -q 'WARDYN_AGE_KEY' "${d}/home/.wardyn/.env"; then pass "${t}"
  else fail "${t}" "the upgrade ran but the store key is gone from .env"; fi
else fail "${t}" "refused a quoted key: $(grep -m1 error "${d}/home/install.out")"; fi

# ── T14: a refusal must leave the box as it found it ───────────────────────
# The keyless-.env refusal ran AFTER the compose file had been overwritten at
# the new tag and after .env's header and image pins had been rewritten, so the
# operator was told to restore a key while the install had already been half
# moved to a version it could not start. Refusals now precede the first write.
t="T14 a refused upgrade writes nothing — .env and the compose file are untouched"
d="${WORK}/t14"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<'EOF'
# Generated by install.sh for Wardyn v0.6.5. Safe to edit.
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_UP_PORT=8080
EOF
printf 'services: {wardynd: {image: "the v0.6.5 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh completed against an .env with no WARDYN_AGE_KEY line"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" "the refusal still rewrote .env: $(diff "${d}/env.before" "${d}/home/.wardyn/.env" | tr '\n' ' ')"
elif ! grep -q 'the v0.6.5 compose file' "${d}/home/.wardyn/docker-compose.yaml"; then
  fail "${t}" "the refusal still replaced docker-compose.yaml with the new tag's"
else pass "${t}"; fi

# ── T15: no fetch may wait forever ─────────────────────────────────────────
# curl's default is to wait indefinitely, and all four fetches ran with 2>/dev/null:
# a peer that completes the handshake and then answers nothing hangs
# `curl … | sh` with no output and no exit, which is indistinguishable from a
# machine that has stopped. The stub records every invocation, so this asserts
# the options the script ACTUALLY passed, not the ones its text mentions.
t="T15 every network fetch is bounded by a timeout"
d="${WORK}/t15"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
run_install "${d}/bin" "${d}/home"
log="${d}/bin/state/curl.log"
if [ ! -s "${log}" ]; then fail "${t}" "no curl invocation was recorded at all"
else
  unbounded="$(grep -v -- '--max-time' "${log}" | head -3)"
  if [ -z "${unbounded}" ]; then pass "${t}"
  else fail "${t}" "$(wc -l < "${log}") fetches, unbounded: $(tr '\n' ';' <<< "${unbounded}")"; fi
fi

# ── T16: the upgrade says what it cannot undo, while it is still undoable ──
# The closing banner's whole instruction for an upgrade is "re-run this
# installer at the new version". True — and it omitted the half that cannot be
# taken back: migrations are forward-only (internal/db applies anything new on
# boot; there are no `down` migrations), so the Postgres dump is this box's ONLY
# rollback and it has to be taken BEFORE the re-run. The full procedure lives at
# docs/OPERATIONS.md#upgrading-a-one-line-install and nothing pointed there from
# inside the script an operator ran INSTEAD of reading it.
#
# The fresh .env's agent map is built from install.sh's AGENT_IMAGE_ROWS, so it is exactly that list.
t="T1b the fresh .env seeds WARDYN_AGENT_IMAGES from AGENT_IMAGE_ROWS"
want='{"claude-code":"ghcr.io/cjohnstoniv/agent-base:0.6.6","codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.6","aws-sso":"ghcr.io/cjohnstoniv/agent-aws-sso:0.6.6"}'
got="$(env_val "${WORK}/t1/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
if [ "${got}" = "${want}" ]; then pass "${t}"; else fail "${t}" "got '${got}'"; fi

# The reminder has to precede the first write, or it is advice about a state the
# script has already left: the compose file is refetched at the new tag before
# .env is touched at all.
t="T16 the upgrade names the pg_dump + the OPERATIONS.md anchor before its first write"
d="${WORK}/t16"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if ! grep -q 'pg_dump' "${out}"; then
    fail "${t}" "the upgrade never mentions a dump: $(tr '\n' ' ' < "${out}" | head -c 200)"
  elif ! grep -q 'OPERATIONS.md#upgrading-a-one-line-install' "${out}"; then
    fail "${t}" "no docs/OPERATIONS.md#upgrading-a-one-line-install anchor in the transcript"
  # …and it lands BEFORE the compose refetch, which is the first thing written.
  elif [ "$(grep -n 'pg_dump' "${out}" | head -1 | cut -d: -f1)" -gt \
         "$(grep -n 'Fetching the compose definition' "${out}" | head -1 | cut -d: -f1)" ]; then
    fail "${t}" "the dump reminder prints AFTER the compose file has already been rewritten at the new tag"
  # The closing banner's "Upgrade:" line must carry it too — that is where an
  # operator finishing an install reads the procedure for the NEXT one.
  elif ! awk '/^  Upgrade:/{f=1} f&&/OPERATIONS.md#upgrading-a-one-line-install/{ok=1} END{exit !ok}' "${out}"; then
    fail "${t}" "the closing banner's Upgrade: line still stops at 're-run this installer' with no anchor and no dump"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T17: a DOWNGRADE is refused, and refuses before it has written ─────────
# Migrations are forward-only, so re-running an OLDER installer over an install
# a newer wardynd has already migrated is unsupported — and nothing stopped it.
# The upgrade branch rewrites the image pins in place, so by the time anyone
# noticed, the box was pinned to images that cannot serve its own database.
t="T17 a downgrade is refused (and, like every refusal, writes nothing)"
d="${WORK}/t17"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
# Generated by install.sh for Wardyn v0.7.0. Safe to edit.
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.7.0
EOF
printf 'services: {wardynd: {image: "the v0.7.0 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then   # WARDYN_VERSION=v0.6.6 < 0.7.0
  fail "${t}" "install.sh pinned 0.7.0's install back to 0.6.6 images — forward-only migrations make that unrecoverable"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" "the refusal still rewrote .env: $(diff "${d}/env.before" "${d}/home/.wardyn/.env" | tr '\n' ' ')"
elif ! grep -q 'the v0.7.0 compose file' "${d}/home/.wardyn/docker-compose.yaml"; then
  fail "${t}" "the refusal still replaced docker-compose.yaml with the older tag's"
else pass "${t}"; fi

# The counterweight, and the one that would break every live box if the
# comparison were wrong: re-running the installer at the SAME version — what
# "Upgrade: re-run this installer" produces when there is nothing newer yet, and
# what every retry after a failed run is — must not be read as a downgrade.
t="T17/same re-running at the installed version is not a downgrade"
d="${WORK}/t17-same"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
sed -i '1s/v0\.6\.5/v0.6.6/' "${d}/home/.wardyn/.env"
if run_install "${d}/bin" "${d}/home"; then pass "${t}"
else fail "${t}" "refused a same-version re-run: $(grep -m1 -i downgrade "${d}/home/install.out" || tail -1 "${d}/home/install.out")"; fi

# The refusal must not depend on the header comment, which the file itself says is safe to edit: with the
# header line gone, the wardynd image pin carries the installed version.
t="T17/header a downgrade is refused when the .env header comment is gone"
d="${WORK}/t17-noheader"; make_stubs "${d}/bin" default; mkdir -p "${d}/home/.wardyn"
cat > "${d}/home/.wardyn/.env" <<EOF
WARDYN_AGE_KEY=AGE-SECRET-KEY-1STUBNEWQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7LQPZRY9X8GF2TVDW0S3JN54KHCE6MUA7L
WARDYN_ADMIN_TOKEN=a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718
WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.7.0
EOF
cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh pinned a 0.7.0 install back to 0.6.6 images because line 1 was not the generated header"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" "the refusal still rewrote .env"
else pass "${t}"; fi

# A release candidate is older than the final release of the same numbers, and rc.N is older than rc.M for N < M.
t="T17/rc a release candidate over its own final release is a downgrade"
d="${WORK}/t17-rc-final"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
sed -i '1s/v0\.6\.5/v0.6.6/' "${d}/home/.wardyn/.env"; cp "${d}/home/.wardyn/.env" "${d}/env.before"
if run_install "${d}/bin" "${d}/home" WARDYN_VERSION=v0.6.6-rc.2; then
  fail "${t}" "install.sh moved a final 0.6.6 install back to 0.6.6-rc.2"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" "the refusal still rewrote .env"
else pass "${t}"; fi

t="T17/rc an older release candidate over a newer one is a downgrade"
d="${WORK}/t17-rc-older"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
sed -i '1s/v0\.6\.5/v0.6.6-rc.3/' "${d}/home/.wardyn/.env"
if run_install "${d}/bin" "${d}/home" WARDYN_VERSION=v0.6.6-rc.2; then
  fail "${t}" "install.sh moved a 0.6.6-rc.3 install back to 0.6.6-rc.2"
elif ! grep -qi 'downgrade' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
else pass "${t}"; fi

t="T17/rc the final release over its own release candidate is not a downgrade"
d="${WORK}/t17-rc-up"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
sed -i '1s/v0\.6\.5/v0.6.6-rc.2/' "${d}/home/.wardyn/.env"
if run_install "${d}/bin" "${d}/home"; then pass "${t}"
else fail "${t}" "refused the final release over its release candidate: $(grep -m1 -i downgrade "${d}/home/install.out" || tail -1 "${d}/home/install.out")"; fi

# ── T18: a FRESH install has nothing to dump YET and must not say otherwise ─
# The counterweight to T16: printing the upgrade preamble unconditionally would
# satisfy it while telling a first-time installer to back up a database that
# does not exist yet, from a container that is not running. The closing banner
# is the exception and is not what this checks — it describes the NEXT upgrade,
# which is exactly where the dump belongs; the preamble is about THIS run.
t="T18 a fresh install prints no upgrade preamble and no dump instruction before the banner"
d="${WORK}/t18"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if grep -q 'Upgrading the install already in' "${out}"; then
    fail "${t}" "a first-time install took the upgrade preamble: $(grep -m1 'Upgrading the install already in' "${out}")"
  elif awk '/Wardyn is running/{exit} /pg_dump/{found=1} END{exit !found}' "${out}"; then
    fail "${t}" "told a first-time installer to dump a database that does not exist: $(grep -m1 pg_dump "${out}")"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T18b: a failed pull leaves the upgrade as it was ───────────────────────
# The upgrade rewrites the compose file and the .env pins before `docker compose pull`. A pull that failed
# (disk full, rate limit, a mirror without the tag) left .env claiming the new release while the box still
# ran the old containers, and the downgrade refusal then blocked the way back.
t="T18b a failed pull restores .env and docker-compose.yaml and leaves no copies behind"
d="${WORK}/t18b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_WARDYND_IMAGE=ghcr.io/cjohnstoniv/wardynd:0.6.5'
: > "${d}/bin/state/pull-fails"
printf 'services: {wardynd: {image: "the v0.6.5 compose file"}}\n' > "${d}/home/.wardyn/docker-compose.yaml"
cp "${d}/home/.wardyn/.env" "${d}/env.before"; cp "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh went on after docker compose pull failed"
elif ! grep -q 'could not pull' "${d}/home/install.out"; then
  fail "${t}" "died for an unrelated reason: $(tail -1 "${d}/home/install.out")"
elif ! cmp -s "${d}/home/.wardyn/.env" "${d}/env.before"; then
  fail "${t}" ".env still names the new release: $(diff "${d}/env.before" "${d}/home/.wardyn/.env" | tr '\n' ' ')"
elif ! cmp -s "${d}/home/.wardyn/docker-compose.yaml" "${d}/compose.before"; then
  fail "${t}" "docker-compose.yaml was left at the new tag's"
elif [ "$(stat -c %a "${d}/home/.wardyn/.env")" != 600 ]; then
  fail "${t}" ".env mode is $(stat -c %a "${d}/home/.wardyn/.env"), want 600"
elif ls -a "${d}/home/.wardyn" | grep -q 'prev'; then
  fail "${t}" "a copy was left behind: $(ls -a "${d}/home/.wardyn" | tr '\n' ' ')"
else pass "${t}"; fi

# ── T19: "Pulling images" says which images it did not pull and that it checks no signature ─────────
# `docker compose pull` resolves only the three default-profile services. The
# proxy sidecar and the three agent images the .env registers are pulled by
# wardynd ITSELF at the first run — four of the seven images this release
# publishes, arriving long after this transcript scrolled past. docs/VERIFY.md
# §6 documents the gap; the transcript that creates the impression did not.
t="T19 the pull step names the images it does NOT fetch (docs/VERIFY.md §6)"
d="${WORK}/t19"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if ! grep -q 'Pulling images' "${out}"; then
    fail "${t}" "the pull step is gone from the transcript entirely"
  elif ! awk '/Pulling images/{f=1} f&&/agent images are pulled by wardynd at your first run/{ok=1} END{exit !ok}' "${out}"; then
    fail "${t}" "'Pulling images' still reads as though it covered all seven: $(grep -A3 'Pulling images' "${out}" | tr '\n' ' ')"
  elif ! grep -q 'verifies no signature' "${out}" || ! grep -q 'Nothing here checks a signature' "${out}"; then
    fail "${t}" "the pull step reads as a signature check this script never runs"
  elif ! grep -q 'VERIFY.md' "${out}"; then
    fail "${t}" "the four-image gap is stated without pointing at docs/VERIFY.md §6, where it is documented"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T20: WARDYN_VERSION is a TAG, not a URL path (F183) ────────────────────
# The version string is interpolated straight into every fetch URL — the
# compose file on raw.githubusercontent.com, and the CLI asset plus the
# SHA256SUMS it is checked against on github.com — and into every image ref.
# A `../` walks OUT of the ${REPO} path segment and re-points those downloads
# at an arbitrary owner. Because it moves the asset AND its SHA256SUMS
# together, install_cli's same-origin checksum gate still passes: it compares
# the attacker's binary against the attacker's own digest.
#
# The invariant is not "die with a nice message", it is: NOTHING install.sh
# fetches may leave https://<host>/${REPO}/ .
# A URL whose path carries a `..` segment is OFF-repo even though its literal
# prefix still reads as the repo: curl resolves the dot-segments before it
# dials (RFC 3986 s5.2.4), which is the whole mechanic of this defect.
t20_offsite() { # LOGFILE -> any fetched URL that does not resolve inside ${REPO}
  grep -oE 'https?://[^ ]+' "$1" 2>/dev/null \
    | grep -vE '^https://(raw\.githubusercontent\.com|github\.com|api\.github\.com/repos)/cjohnstoniv/wardyn([/?]|$)' \
    || true
  grep -oE 'https?://[^ ]+' "$1" 2>/dev/null | grep -E '(^|/)\.\.(/|$)' || true
}

t20_case() { # LABEL VERSION
  local label="$1" ver="$2" d off
  t="T20/${label} WARDYN_VERSION with a path escape fetches nothing off-repo"
  d="${WORK}/t20-${label}"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
  run_install "${d}/bin" "${d}/home" WARDYN_VERSION="${ver}" && rc=0 || rc=$?
  off="$(t20_offsite "${d}/bin/state/curl.log")"
  if [ -n "${off}" ]; then
    fail "${t}" "install.sh fetched off-repo URL(s) for '${ver}': $(printf '%s' "${off}" | tr '\n' ' ')"
  elif [ "${rc}" = 0 ]; then
    fail "${t}" "install.sh accepted '${ver}' and ran to completion — the version is used as a path segment, so it must be refused, not merely survived"
  elif ! grep -qi 'WARDYN_VERSION' "${d}/home/install.out"; then
    fail "${t}" "died without naming WARDYN_VERSION, so the operator cannot tell what was rejected: $(tail -1 "${d}/home/install.out")"
  else pass "${t}"; fi
}

t20_case compose-escape   'v/../../../attacker/evil/main'
t20_case asset-escape     'v/../../../../../attacker/evil/releases/download/v9.9.9'
t20_case absolute         'v/attacker/evil/main'
t20_case dotdot-only      'v..'

# The counterweights: a guard that refuses everything is no guard. A plain tag
# and the pre-release form RELEASING.md mandates must both still install.
t20_ok() { # LABEL VERSION
  local label="$1" ver="$2" d
  t="T20/${label} a legitimate WARDYN_VERSION='${ver}' still installs"
  d="${WORK}/t20-${label}"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
  if run_install "${d}/bin" "${d}/home" WARDYN_VERSION="${ver}"; then pass "${t}"
  else fail "${t}" "refused a legitimate tag: $(tail -1 "${d}/home/install.out")"; fi
}
t20_ok plain      'v0.6.6'
t20_ok prerelease 'v0.7.0-rc1'

# ── T21: the success banner is an observation, not an assertion ────────────
# `docker compose up -d` exits 0 the moment the containers are CREATED. wardynd
# carries `restart: unless-stopped` and a healthcheck, so a daemon that boots and
# dies (a bad WARDYN_AGE_KEY, a failed migration, a bound port) crash-loops behind
# a zero exit — and the installer printed "Wardyn is running: http://127.0.0.1:…"
# over it, sending a first-time operator to a URL nothing answers. The
# contributor path (scripts/up.sh) has polled health and died with logs for
# releases; this one had no probe at all.
t="T21a the compose up carries --wait when this compose supports it"
d="${WORK}/t21a"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  if grep -qE '^compose up .*--wait' "${d}/bin/state/compose.log"; then pass "${t}"
  else fail "${t}" "up invocation was: $(grep '^compose up' "${d}/bin/state/compose.log" | tr '\n' ' ')"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T21b an unhealthy stack fails the install, prints the daemon log, and never claims 'Wardyn is running'"
d="${WORK}/t21b"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/up-unhealthy"
if run_install "${d}/bin" "${d}/home"; then
  fail "${t}" "install.sh exited 0 over a crash-looping wardynd — $(grep 'Wardyn is' "${d}/home/install.out" | tr '\n' ' ')"
elif grep -q 'Wardyn is running' "${d}/home/install.out"; then
  fail "${t}" "the success banner was printed anyway: $(grep 'Wardyn is running' "${d}/home/install.out")"
elif ! grep -q 'migration 0060 failed' "${d}/home/install.out"; then
  fail "${t}" "died without showing the daemon log, so the operator has no cause: $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"
else pass "${t}"; fi

t="T21c a compose too old for --wait still installs (the flag is probed, not assumed)"
d="${WORK}/t21c"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/no-wait-flag"
if run_install "${d}/bin" "${d}/home"; then
  if grep -qE '^compose up .*--wait' "${d}/bin/state/compose.log"; then
    fail "${t}" "passed --wait to a compose that does not advertise it"
  elif grep -q 'Wardyn is running' "${d}/home/install.out"; then pass "${t}"
  else fail "${t}" "no banner: $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi
else fail "${t}" "install.sh exited $? on an old compose — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T22: an upgrade never discards WARDYN_PORT in silence ──────────────────
# WARDYN_PORT is read once, on the FRESH branch, where it seeds WARDYN_UP_PORT.
# The upgrade branch rewrites only version-derived lines, so an operator who set
# the documented override on an upgrade had it dropped with nothing said — and
# T11's banner fix then correctly announced the OTHER port, which is the moment
# the discard became invisible rather than merely wrong.
t="T22 an upgrade says WARDYN_PORT was ignored and names the stored port + the remedy"
d="${WORK}/t22"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8090'
if run_install "${d}/bin" "${d}/home" WARDYN_PORT=9000; then
  out="${d}/home/install.out"
  if ! grep -q 'WARDYN_PORT=9000 was ignored' "${out}"; then
    fail "${t}" "silently discarded WARDYN_PORT=9000: $(grep -i port "${out}" | tr '\n' ' ')"
  elif ! grep -q 'already publishes 8090' "${out}"; then
    fail "${t}" "did not name the port this install actually publishes: $(grep -i ignored "${out}")"
  elif ! grep -q 'WARDYN_UP_PORT=9000' "${out}"; then
    fail "${t}" "named no remedy the operator can paste: $(grep -iA2 ignored "${out}" | tr '\n' ' ')"
  elif [ "$(env_val "${d}/home/.wardyn/.env" WARDYN_UP_PORT)" != "8090" ]; then
    fail "${t}" "the upgrade MOVED the published port — refusing is the contract, not re-publishing a live install"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T22b an upgrade whose WARDYN_PORT matches the stored port says nothing"
d="${WORK}/t22b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8090'
if run_install "${d}/bin" "${d}/home" WARDYN_PORT=8090; then
  if grep -q 'was ignored' "${d}/home/install.out"; then
    fail "${t}" "warned about an override that changes nothing: $(grep 'was ignored' "${d}/home/install.out")"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T23: the listener the installer turns on is disclosed unconditionally ──
# install.sh writes WARDYN_SSH_LISTEN=:2222 into every fresh .env (and backfills
# it on upgrade), while the daemon's own default is off — docs/ENV.md's row says
# so. The install's ONLY mention of that listener used to sit inside
# `if [ -n "${CLI_PATH}" ]`, and install_cli returns without setting CLI_PATH on
# six branches (unsupported arch/OS, download failure, SHA256SUMS unfetchable,
# asset not listed, no writable PATH dir). The stub curl here 404s every
# releases/download/* URL, so EVERY case in this file already takes one of those
# branches — which is exactly the shape in which a first-contact operator
# finished the install having been told nothing about a new listening socket.
t="T23 a fresh install discloses the SSH listener even when the CLI is skipped"
d="${WORK}/t23"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if grep -q 'CLI:' "${out}"; then
    fail "${t}" "the CLI installed after all, so this case no longer exercises the skip branch"
  elif ! grep -qi 'SSH gateway' "${out}"; then
    fail "${t}" "no SSH listener disclosure on a CLI-skipped install: $(tail -12 "${out}" | tr '\n' ' ')"
  elif ! grep -q '127.0.0.1:2222' "${out}"; then
    fail "${t}" "disclosed a listener without naming where it listens: $(grep -i 'ssh gateway' "${out}")"
  elif ! grep -q 'WARDYN_SSH_LISTEN' "${out}"; then
    fail "${t}" "named no variable the operator can turn it off with: $(grep -iA2 'ssh gateway' "${out}" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T23b an upgrade whose .env has WARDYN_SSH_LISTEN blank reports the gateway OFF"
d="${WORK}/t23b"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080' 'WARDYN_SSH_LISTEN='
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if [ -n "$(env_val "${d}/home/.wardyn/.env" WARDYN_SSH_LISTEN)" ]; then
    fail "${t}" "the upgrade re-enabled a listener the operator had deliberately blanked"
  elif ! grep -qi 'SSH gateway: *off' "${out}"; then
    fail "${t}" "claimed a listener that is not configured: $(grep -i 'ssh gateway' "${out}" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T24: an unprobed banner says it is unprobed ────────────────────────────
# T21c pins that a compose predating `up --wait` (v2.1.1) still installs. On
# that path nothing observed wardynd's health, so "Wardyn is running" is an
# assertion again — the exact claim F231 named. The banner text is unchanged
# (T21c asserts it verbatim); what this pins is that the transcript SAYS the
# claim was not probed and names the one command that shows a crash-loop.
t="T24 an old compose is told nothing probed wardynd, and where the crash-loop shows"
d="${WORK}/t24"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/no-wait-flag"
if run_install "${d}/bin" "${d}/home"; then
  out="${d}/home/install.out"
  if ! grep -q 'nothing probed wardynd' "${out}"; then
    fail "${t}" "never said the readiness probe was unavailable: $(tail -14 "${out}" | tr '\n' ' ')"
  elif ! grep -q 'docker compose logs wardynd' "${out}"; then
    fail "${t}" "named no command that shows a crash-looping daemon: $(tail -14 "${out}" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? on an old compose — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T24b a compose that DOES support --wait says no such thing"
d="${WORK}/t24b"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if run_install "${d}/bin" "${d}/home"; then
  if grep -q 'nothing probed wardynd' "${d}/home/install.out"; then
    fail "${t}" "warned about a missing probe on a compose that ran one: $(grep 'nothing here probed' "${d}/home/install.out")"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; fi

# ── T25: the rewrite temp is fresh, never a leftover or a planted path ─────
# The upgrade rewrote .env through the fixed name .env.tmp. `>` keeps an
# existing file's mode and follows a symlink, so a 0644 .env.tmp left behind
# became a 0644 .env (and stayed that way when every later key was appended),
# and a symlinked .env.tmp wrote the store key and admin token to its target.
# The fixture's .env holds none of the version keys, so every env_set appends:
# no later rewrite can restore 0600 behind the assertion's back.
t25_case() { # LABEL PLANT(file|symlink)
  local label="$1" plant="$2" t d w mode left
  t="T25${label} an upgrade over a ${plant} .env.tmp leaves .env 0600 and writes nothing through it"
  d="${WORK}/t25${label}"; upgrade_fixture "${d}" 'WARDYN_UP_PORT=8080'
  w="${d}/home/.wardyn"
  /bin/chmod 644 "${w}/.env"
  : > "${d}/elsewhere"; /bin/chmod 644 "${d}/elsewhere"
  if [ "${plant}" = symlink ]; then ln -s "${d}/elsewhere" "${w}/.env.tmp"
  else : > "${w}/.env.tmp"; /bin/chmod 644 "${w}/.env.tmp"; fi
  if ! ( umask 022; run_install "${d}/bin" "${d}/home" ); then
    fail "${t}" "install.sh exited non-zero — $(tail -2 "${d}/home/install.out" | tr '\n' ' ')"; return
  fi
  mode="$(stat -c '%a' "${w}/.env" 2>/dev/null || echo '?')"
  left="$(find "${w}" -maxdepth 1 -name '.env.?*' ! -name .env.tmp | tr '\n' ' ')"
  if [ -L "${w}/.env" ] || [ "${mode}" != 600 ]; then fail "${t}" ".env is $(ls -l "${w}/.env")"
  elif [ -s "${d}/elsewhere" ] || [ -s "${w}/.env.tmp" ]; then fail "${t}" "the store key was written through the planted .env.tmp"
  elif [ -n "${left}" ]; then fail "${t}" "a rewrite temp was left behind: ${left}"
  elif [ "$(env_val "${w}/.env" WARDYN_WARDYND_IMAGE)" != "ghcr.io/cjohnstoniv/wardynd:0.6.6" ]; then
    fail "${t}" "the upgrade did not pin the new image: $(env_val "${w}/.env" WARDYN_WARDYND_IMAGE)"
  else pass "${t}"; fi
}
t25_case a file
t25_case b symlink

# ── T26: the closing offer to build the Claude Code image ──────────────────
# WARDYN_BUILD_CLAUDE_IMAGE answers the question without a terminal. The stubs
# serve a one-file source archive and record `docker build`; the real tar runs.
cc_entry() { grep -o '"claude-code":"[^"]*"' "$1" | head -1; }

t="T26a yes: builds from the archive, pins only claude-code, .env stays 0600, daemon is recreated"
d="${WORK}/t26a"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
if ( umask 022; run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=yes ); then
  w="${d}/home/.wardyn"; st="${d}/bin/state"
  imgs="$(env_val "${w}/.env" WARDYN_AGENT_IMAGES)"
  if ! grep -q 'archive/refs/tags/v0.6.6.tar.gz' "${st}/curl.log"; then fail "${t}" "the source archive of the tag was never fetched: $(cat "${st}/curl.log" | tr '\n' ' ')"
  elif ! grep -qE -- '-f [^ ]*/deploy/images/claude-code/Dockerfile -t wardyn/agent-claude-code:local ' "${st}/build.log" 2>/dev/null; then
    fail "${t}" "no docker build of the claude-code Dockerfile tagged wardyn/agent-claude-code:local: $(cat "${st}/build.log" 2>&1)"
  elif [ "$(cc_entry "${w}/.env")" != '"claude-code":"wardyn/agent-claude-code:local"' ]; then fail "${t}" "claude-code is $(cc_entry "${w}/.env")"
  elif [[ "${imgs}" != *'"codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.6"'* || "${imgs}" != *'"aws-sso":"ghcr.io/cjohnstoniv/agent-aws-sso:0.6.6"'* ]]; then
    fail "${t}" "another image row changed: ${imgs}"
  elif [ "$(stat -c '%a' "${w}/.env" 2>/dev/null)" != 600 ]; then fail "${t}" ".env mode is $(stat -c '%a' "${w}/.env")"
  elif [ "$(grep -c '^compose up' "${st}/compose.log")" -lt 2 ]; then fail "${t}" "the daemon was not recreated after the pin: $(cat "${st}/compose.log" | tr '\n' ' ')"
  elif [ -n "$(find "${w}" -maxdepth 1 -name '.claude-image-src.*' | head -1)" ]; then fail "${t}" "scratch files left in ${w}"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi

t26_nochange() { # LABEL STUBFLAG — a failed build or fetch exits 0 and changes nothing
  local label="$1" flag="$2" t d w st
  t="T26${label} yes but ${flag}: the install still succeeds and the pin stays agent-base"
  d="${WORK}/t26${label}"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"; : > "${d}/bin/state/${flag}"
  w="${d}/home/.wardyn"; st="${d}/bin/state"
  if ! run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=yes; then
    fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; return
  fi
  if [ "$(cc_entry "${w}/.env")" != '"claude-code":"ghcr.io/cjohnstoniv/agent-base:0.6.6"' ]; then fail "${t}" "claude-code is $(cc_entry "${w}/.env")"
  elif [ "$(grep -c '^compose up' "${st}/compose.log")" -ne 1 ]; then fail "${t}" "the daemon was recreated anyway"
  elif [ -n "$(find "${w}" -maxdepth 1 \( -name '.claude-image-src.*' \) | head -1)" ]; then fail "${t}" "scratch files left in ${w}"
  elif ! grep -q 'nothing was changed' "${d}/home/install.out"; then fail "${t}" "said nothing about the skipped build: $(tail -4 "${d}/home/install.out" | tr '\n' ' ')"
  else pass "${t}"; fi
}
t26_nochange b build-fails
t26_nochange c no-archive

t="T26d no terminal and no answer: skipped, said so, nothing changed"
if ! command -v setsid >/dev/null 2>&1; then skip "${t}" "no setsid on this host"
else
  d="${WORK}/t26d"; make_stubs "${d}/bin" default; mkdir -p "${d}/home"
  if NOTTY=1 run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=ask; then
    if [ -e "${d}/bin/state/build.log" ]; then fail "${t}" "docker build ran with nobody to ask"
    elif [ "$(cc_entry "${d}/home/.wardyn/.env")" != '"claude-code":"ghcr.io/cjohnstoniv/agent-base:0.6.6"' ]; then fail "${t}" "the pin changed"
    elif ! grep -q 'no terminal to ask on' "${d}/home/install.out"; then fail "${t}" "no skip line: $(tail -4 "${d}/home/install.out" | tr '\n' ' ')"
    else pass "${t}"; fi
  else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi
fi

LOCAL_MAP='WARDYN_AGENT_IMAGES={"claude-code":"wardyn/agent-claude-code:local","codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.5"}'
t="T26e upgrade over a local build keeps the pin, bumps the published rows and builds nothing unasked"
d="${WORK}/t26e"; upgrade_fixture "${d}" "${LOCAL_MAP}"
if run_install "${d}/bin" "${d}/home"; then
  imgs="$(env_val "${d}/home/.wardyn/.env" WARDYN_AGENT_IMAGES)"
  if [ "$(cc_entry "${d}/home/.wardyn/.env")" != '"claude-code":"wardyn/agent-claude-code:local"' ]; then fail "${t}" "the local pin was overwritten: ${imgs}"
  elif [[ "${imgs}" != *'"codex-cli":"ghcr.io/cjohnstoniv/agent-codex-cli:0.6.6"'* ]]; then fail "${t}" "the published row was not bumped: ${imgs}"
  elif [ -e "${d}/bin/state/build.log" ]; then fail "${t}" "docker build ran with the answer no"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T26f upgrade over a local build with yes: rebuilt, still pinned to the local tag"
d="${WORK}/t26f"; upgrade_fixture "${d}" "${LOCAL_MAP}"
if run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=yes; then
  if [ ! -s "${d}/bin/state/build.log" ]; then fail "${t}" "no rebuild"
  elif [ "$(cc_entry "${d}/home/.wardyn/.env")" != '"claude-code":"wardyn/agent-claude-code:local"' ]; then fail "${t}" "pin is $(cc_entry "${d}/home/.wardyn/.env")"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi

t="T26g yes over a pin on someone else's registry: not built, and it says why"
d="${WORK}/t26g"; upgrade_fixture "${d}" 'WARDYN_AGENT_IMAGES={"claude-code":"registry.example/team/cc:1"}'
if run_install "${d}/bin" "${d}/home" WARDYN_BUILD_CLAUDE_IMAGE=yes; then
  if [ -e "${d}/bin/state/build.log" ]; then fail "${t}" "docker build ran over a foreign pin"
  elif [ "$(cc_entry "${d}/home/.wardyn/.env")" != '"claude-code":"registry.example/team/cc:1"' ]; then fail "${t}" "the foreign pin changed"
  elif ! grep -q 'was ignored because' "${d}/home/install.out"; then fail "${t}" "the ignored yes was silent: $(tail -4 "${d}/home/install.out" | tr '\n' ' ')"
  else pass "${t}"; fi
else fail "${t}" "install.sh exited $? — $(tail -3 "${d}/home/install.out" | tr '\n' ' ')"; fi

echo
echo "passed=${#PASSED[@]} failed=${#FAILED[@]} skipped=${#SKIPPED[@]}"
if [ "${#FAILED[@]}" -gt 0 ]; then
  printf 'FAILED: %s\n' "${FAILED[@]}"
  exit 1
fi
exit 0
