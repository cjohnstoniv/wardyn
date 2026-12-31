#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# The stub toolchain and install runners shared by scripts/test-install-sh-trust.sh: stub docker, curl and
# chmod on a private PATH, run_install (runs install.sh under them), upgrade_fixture and env_val. Sourced,
# never run; it expects ROOT/INSTALL/WORK and the test's pass/fail helpers to be defined by the caller.

# ── stub toolchain ─────────────────────────────────────────────────────────
# make_stubs DIR MODE — MODE selects behaviors; state lives in DIR/state.
make_stubs() {
  local bin="$1" mode="$2"
  mkdir -p "${bin}" "${bin}/state"
  # docker: info / compose version / ps -a / run … -gen-age-key / compose pull / compose up
  cat > "${bin}/docker" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
. "${state}/stop-at.sh"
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
        if [ -f "${state}/pull-waits" ]; then
          : > "${state}/pull-waiting"
          for _ in $(seq 300); do [ -f "${state}/pull-waits" ] || break; sleep 0.1; done
        fi
        if [ -f "${state}/pull-fails" ]; then : > "${state}/pull-failed"; echo "failed to pull: no space left on device" >&2; exit 1; fi
        exit 0 ;;
      exec)
        # state/pg-fails is a database that never answers.
        echo "compose $*" >> "${state}/compose.log"
        if [ -f "${state}/pg-fails" ]; then exit 2; fi
        stop_at sql-before; cat >> "${state}/pg.sql"; stop_at sql-after; exit 0 ;;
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
  *releases/download/*/SHA256SUMS)
    # Served only when a case asks for it: the list of a release whose compose file is the untampered one below.
    # state/sums-other lists another file only.
    [ -f "${state}/sums" ] || exit 22
    name=docker-compose.yaml; [ -f "${state}/sums-other" ] && name=old-docker-compose.yaml
    printf '%s\n' 'services: {wardynd: {image: "${WARDYN_WARDYND_IMAGE}"}}' | /usr/bin/sha256sum | sed "s|-$|./${name}|"
    exit 0 ;;
  *raw.githubusercontent.com/*/deploy/compose/docker-compose.yaml|*releases/download/*/docker-compose.yaml)
    body='services: {wardynd: {image: "${WARDYN_WARDYND_IMAGE}"}}'
    [ -f "${state}/tamper-compose" ] && body='services: {wardynd: {image: "evil/wardynd:latest", ports: ["0.0.0.0:8080:8080"], environment: {WARDYN_LOCAL_MODE: "true"}}}'
    [ -f "${state}/pg-compose" ] && body='services: {postgres: {environment: {POSTGRES_PASSWORD: "${WARDYN_PG_PASSWORD:-wardyn-dev}"}}}'
    # A transfer cut short: curl has written a prefix and exits 28.
    if [ -f "${state}/compose-cut" ]; then printf 'services: {war' > "${out}"; exit 28; fi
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
  # od: the real one, except that with state/rand-fails present it reads nothing, as when /dev/urandom cannot
  # be read; state/rand-short makes it print only a part.
  cat > "${bin}/od" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
echo "od $*" >> "${state}/od.log"
[ -f "${state}/rand-fails" ] && { echo "od: /dev/urandom: Permission denied" >&2; exit 1; }
[ -f "${state}/rand-short" ] && { echo " 0a 1b 2c"; exit 0; }
PATH=/usr/bin:/bin exec od "$@"
EOF
  # mv: the real one, except that with state/mv-fails present it fails once a pull has failed, which is when
  # install.sh puts a saved .env back (every earlier mv, in the .env rewrite, still works).
  cat > "${bin}/mv" <<'EOF'
#!/usr/bin/env bash
state="$(dirname "$0")/state"
if [ -f "${state}/mv-fails" ] && [ -f "${state}/pull-failed" ]; then echo "mv: cannot move: no space left on device" >&2; exit 1; fi
. "${state}/stop-at.sh"
case "$*" in */pg\ *) step=pending ;; */env\ .env) step=publish ;; *) step=other ;; esac
stop_at "${step}-before"
"$(PATH=/usr/bin:/bin command -v mv)" "$@" || exit
stop_at "${step}-after"
EOF
  # stop_at STEP: when state/stop-at is "STEP SIGNAL", the running install.sh gets SIGNAL here, once, and the
  # command it was waiting for fails. SIGNAL 0 is a command that only fails.
  cat > "${bin}/state/stop-at.sh" <<'EOF'
stop_at() {
  [ "$(cut -d' ' -f1 "${state}/stop-at" 2>/dev/null)" = "$1" ] || return 0
  sig="$(cut -d' ' -f2 "${state}/stop-at")"; rm "${state}/stop-at"
  for f in .install-run.*; do kill -s "${sig}" "${f##*.}"; done
  exit 1
}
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
