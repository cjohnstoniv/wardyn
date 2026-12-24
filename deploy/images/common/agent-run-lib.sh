# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# deploy/images/common/agent-run-lib.sh — shared shell functions sourced by
# every agent image's /usr/local/bin/agent-run (claude-code, codex-cli, ...).
# Installed at /usr/local/bin/agent-run-lib.sh in each image (see the Dockerfile
# COPY next to agent-run's own COPY). Byte-identical across images before this
# extraction; keep it that way — any per-agent divergence belongs back in the
# agent's own agent-run, not here.
#
# Requires `set -euo pipefail` and bash (matches agent-run itself).

# wait_for_proxy — hold until the run's proxy accepts connections, for at most
# WARDYN_PROXY_WAIT_SECS (default 10). The runner starts the agent only after the
# proxy has said it is listening; this is the belt for a runner that does not
# (an older one), where the first requests would otherwise be refused. It fails
# OPEN: on the bound it prints one line and carries on, which is what an agent
# did before this wait existed. A proxy host that does not resolve is not a
# proxied run, so it returns at once.
wait_for_proxy() {
    local url="${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}" hp host port max i
    hp="${url#*://}"; hp="${hp%%/*}"; host="${hp%:*}"; port="${hp##*:}"
    [[ "$port" =~ ^[0-9]+$ ]] || return 0
    getent hosts "$host" >/dev/null 2>&1 || return 0
    max="${WARDYN_PROXY_WAIT_SECS:-10}"
    for ((i = 0; i < max * 5; i++)); do
        if (exec 3<>"/dev/tcp/$host/$port") 2>/dev/null; then return 0; fi
        sleep 0.2
    done
    echo "agent-run: the proxy at $host:$port did not accept connections within ${max}s; continuing, so early requests may be refused" >&2
    return 0
}

# ── What the agent CLI fetches on its OWN behalf, OFF ────────────────────────
# Each of these parks a first_use_approval against the shipped default policy
# (examples/policies/default.json) before the operator has asked the agent to do
# anything — the FIRST thing a new member sees of the governance model being a
# prompt about a host they did not choose. Delete the traffic, don't widen the
# policy. Measured host-by-host through a real proxy (see the lane evidence);
# each var below names what it actually removes, because the obvious guess was
# wrong once already.
#
# CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL — the one that removes the
# reported pair. On first REPL start the CLI auto-installs the official PLUGIN
# MARKETPLACE from downloads.claude.ai, with a git fallback to github.com. Beyond
# the approvals: a governed, version-pinned image must not fetch and install a
# plugin marketplace at start — that is third-party code entering the sandbox
# outside the artifact the operator pinned and scanned.
#
# DISABLE_AUTOUPDATER — NOT what removes downloads.claude.ai. On an npm install
# (this image's default, at a pinned CLAUDE_CODE_VERSION) the updater's startup
# check dials registry.npmjs.org, which the default policy already allows. Off
# anyway: a version-pinned sandbox that upgrades itself mid-run is not the
# artifact that was scanned. A human's `claude update` still works.
#
# CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC — the changelog fetch from
# raw.githubusercontent.com, plus telemetry / error intake.
#
# Set HERE as well as in the image Dockerfile, and NEITHER place is redundant nor
# a substitute for the other. This export reaches only agent-run's own process
# tree: task mode, and the boot pane of a SEEDED interactive run. The DEFAULT
# interactive run carries no seed, so `claude` is started by attach-bashrc.sh in
# a fresh attach exec that is not a descendant of agent-run — nothing here can
# reach it, and only the image ENV does. A BYOI/corp image that COPYs agent-run
# and this library but not our Dockerfile therefore gets the two paths above and
# MUST set these itself for interactive runs. `:-` throughout, so an operator who
# deliberately wants any of them can set it to 0 on the run. Exported at SOURCE
# time, not from a prep function, so `--selftest` (which returns long before any
# prep) reports the same env a real run gets.
export DISABLE_AUTOUPDATER="${DISABLE_AUTOUPDATER:-1}"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="${CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC:-1}"
export CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL="${CLAUDE_CODE_DISABLE_OFFICIAL_MARKETPLACE_AUTOINSTALL:-1}"

# Only an idle entrypoint builds the Java trust store (install_mitm_ca); an inherited value never counts. Each
# agent-run sets it again, for --idle and --revive only, right after sourcing this file. A task that is its container's
# main process (an exec-less runtime, WARDYN_JAVA_IDLE=inline) has no idle entrypoint, so its install_mitm_ca builds.
unset WARDYN_JAVA_BUILDER

# ── TLS-MITM CA install ───────────────────────────────────────────────────────
# When the run opts into intercept_tls, dispatch delivers the per-run CA PUBLIC
# cert in WARDYN_MITM_CA_PEM and points NODE_EXTRA_CA_CERTS at the bare CA
# written here (additive trust — Node keeps its bundled roots). For everything
# OpenSSL-shaped (curl, Python requests, Ruby, ...), dispatch points
# SSL_CERT_FILE/REQUESTS_CA_BUNDLE/CURL_CA_BUNDLE at the COMBINED bundle
# (system roots + per-run CA) assembled here — those vars REPLACE the client's
# trust store, so the bare CA there would break non-MITM'd CONNECT-tunneled
# hosts. Files live under /tmp/wardyn (any-uid-writable) so images with
# arbitrary USER/HOME work; the idle main process (driver.go agentIdleScript,
# keep in lockstep) may have written them already as a different uid, hence the
# best-effort rewrites — within one run the content is identical, so a failed
# rewrite over a correct file is harmless. Best-effort system-trust install
# covers remaining clients. The CA PRIVATE key never enters the sandbox; only
# the proxy holds it. A laptop runner's own CA bundle, mounted read-only at
# /etc/wardyn-trusted-ca.pem (runner.TrustedCAMountPath), is appended after the
# PEM. No-op when WARDYN_MITM_CA_PEM is unset and nothing is mounted there.
# WARDYN_MITM_CA_DIR and WARDYN_TRUSTED_CA_PATH override the directory and the
# mounted file for tests that run the script on a shared host; no run sets them.
install_mitm_ca() {
    local corp="${WARDYN_TRUSTED_CA_PATH:-/etc/wardyn-trusted-ca.pem}"
    local dir="${WARDYN_MITM_CA_DIR:-/tmp/wardyn}" sys="" c
    # The Java trust store (javatrust): only an idle entrypoint (agent-run --idle or --revive sets
    # WARDYN_JAVA_BUILDER, or a main-process task, WARDYN_JAVA_IDLE=inline) prepares $j and builds; any other task's
    # agent-run only exports. The helper variables are local so none leaks into agent-run, which sources this file
    # under set -u.
    local j="${dir}-java" jown="" jok="" id="" wid="" o="" k="" st="" h="" src="" f="" s="" p="" i=""
    local wardyn_jid="" wardyn_jw="" wardyn_jb="" wardyn_ar="" wardyn_js="" wardyn_jt0=""
    if [[ "${WARDYN_JAVA_BUILDER:-}" == 1 || "${WARDYN_JAVA_IDLE:-}" == inline ]]; then
    jown=""; jok=""
    wid="${WARDYN_JAVA_BOOT:-c}"
    case "$wid" in ""|*[!0-9a-f]*) wid="";; esac
    if [ -n "$wid" ]; then wid="${WARDYN_RUN_ID:-norun}.$wid"; fi
    id="$wid"
    wardyn_rmstage() {
      if [ -L "$1" ]; then rm -f "$1" 2>/dev/null
      elif [ -d "$1" ] && [ -O "$1" ]; then
        rm -f "$1/src.out" "$1/src.fps" "$1/t.p12" "$1/merge.out" "$1/list.out" "$1/dst.fps" 2>/dev/null
        rmdir "$1" 2>/dev/null || true
      fi
      return 0
    }
    if [ -n "$id" ] && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ] && [ ! -e "$j" ] && [ ! -L "$j" ]; then mkdir "$j" 2>/dev/null && chmod 0755 "$j" 2>/dev/null; fi
    if [ -L "$j" ]; then jok=""
    elif [ -d "$j" ] && { [ -O "$j" ] || [ "${WARDYN_JAVA_VOLUME:-}" = 1 ]; }; then jok=1
    fi
    if [ -n "${WARDYN_JAVA_NOSTATE:-}" ]; then jok=""; fi
    if [ -z "$jok" ] && { [ -e "$j" ] || [ -L "$j" ]; } && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ]; then
      echo "wardyn: the Java trust directory is a link or not this user's, so this sandbox has no Java trust store; JVM clients trust only the JDK's own roots" >&2
    fi
    if [ -z "$id" ]; then
      if [ -n "${WARDYN_MITM_CA_P12:-}" ]; then echo "wardyn: this sandbox's start identity is malformed, so it has no Java trust store; JVM clients trust only the JDK's own roots" >&2; fi
    elif [ -n "$jok" ] && ( set -C && : > "$j/.lock.$id" ) 2>/dev/null; then
      jown=1
      rm -f "$j/state" "$j/.state" "$j/truststore.p12" 2>/dev/null
      for o in "$j"/.lock.*; do
        if [ "$o" = "$j/.lock.$id" ]; then continue; fi
        if [ -L "$o" ] || [ -f "$o" ]; then rm -f "$o" 2>/dev/null || true; elif [ -d "$o" ]; then rmdir "$o" 2>/dev/null || true; fi
      done
      for o in "$j"/.build.*; do wardyn_rmstage "$o"; done
      if [ -n "${WARDYN_MITM_CA_P12:-}" ]; then
        { printf 'pending %s %s\n' "$id" "$WARDYN_MITM_CA_P12" > "$j/.state"; } 2>/dev/null && mv -f "$j/.state" "$j/state" 2>/dev/null
      fi
    fi
    fi
    [[ -n "${WARDYN_MITM_CA_PEM:-}" || -s "$corp" ]] || return 0
    mkdir -p "$dir" 2>/dev/null || true
    chmod 1777 "$dir" 2>/dev/null || true
    # Each file goes to a temp file in the same directory and is renamed into place,
    # mitm-ca.pem first and ca-bundle.pem last, so a reader never sees a partial file.
    local tmp="$dir/.ca-tmp.$$"
    { { [[ -z "${WARDYN_MITM_CA_PEM:-}" ]] || printf '%s\n' "$WARDYN_MITM_CA_PEM"; [[ ! -s "$corp" ]] || cat "$corp"; } > "$tmp" \
        && chmod 0644 "$tmp" && mv -f "$tmp" "$dir/mitm-ca.pem"; } 2>/dev/null || rm -f "$tmp" 2>/dev/null || true
    for c in /etc/ssl/certs/ca-certificates.crt /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt; do
        [[ -f "$c" ]] && sys="$c" && break
    done
    if [[ -n "$sys" ]]; then
        { cat "$sys" "$dir/mitm-ca.pem" > "$tmp" \
            && chmod 0644 "$tmp" && mv -f "$tmp" "$dir/ca-bundle.pem"; } 2>/dev/null || rm -f "$tmp" 2>/dev/null || true
    else
        { cp "$dir/mitm-ca.pem" "$tmp" \
            && chmod 0644 "$tmp" && mv -f "$tmp" "$dir/ca-bundle.pem"; } 2>/dev/null || rm -f "$tmp" 2>/dev/null || true
        echo "agent-run: WARNING: no system CA bundle found; ca-bundle.pem is proxy-CA-only (non-MITM TLS hosts will not verify)" >&2
    fi
    if command -v update-ca-certificates >/dev/null 2>&1; then
        cp "$dir/mitm-ca.pem" /usr/local/share/ca-certificates/wardyn-mitm.crt 2>/dev/null \
            && update-ca-certificates >/dev/null 2>&1 || true
    fi
    wardyn_kt() {
      o="$1"; shift
      ( unset JAVA_TOOL_OPTIONS JDK_JAVA_OPTIONS _JAVA_OPTIONS CLASSPATH; exec "$k" "$@" ) > "$o" 2>&1 < /dev/null &
      p=$!; i=0
      while kill -0 "$p" 2>/dev/null; do
        if [ "$i" -ge 75 ]; then kill -9 "$p" 2>/dev/null; break; fi
        if sleep 0.2 2>/dev/null; then i=`expr "$i" + 1`; else sleep 1; i=`expr "$i" + 5`; fi
      done
      wait "$p"
    }
    wardyn_fpset() {
      awk '/^Certificate fingerprints:/ { f = 1; next }
           f && /^[ \t]*SHA256: / { v = $0; sub(/^[ \t]*SHA256: */, "", v); sub(/[ \t]*$/, "", v)
                                    if (length(v) == 95 && v ~ /^[0-9A-F][0-9A-F](:[0-9A-F][0-9A-F])*$/) print v; f = 0; next }
           /^$/ { f = 0 }' "$1"
    }
    wardyn_fps() {
      [ -s "$1" ] || return 1
      for f in $WARDYN_MITM_CA_SHA256; do grep -Fx "$f" "$2" >/dev/null 2>&1 || return 1; done
      grep -Fxv -f "$2" "$1" >/dev/null 2>&1; [ "$?" = 1 ] || return 1
      return 0
    }
    wardyn_noentry() { grep -E 'PrivateKeyEntry|SecretKeyEntry' "$1" >/dev/null 2>&1; [ "$?" = 1 ]; }
    if [ -n "${jown:-}" ] && [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -d "$j" ]; then
      k="${WARDYN_KEYTOOL:-}"
      if [ -z "$k" ]; then
        if [ -n "${JAVA_HOME:-}" ] && [ -x "$JAVA_HOME/bin/keytool" ]; then k="$JAVA_HOME/bin/keytool"; fi
        [ -n "$k" ] || k=`command -v keytool 2>/dev/null` || k=""
      fi
      st=none
      if [ -n "$k" ] && [ -x "$k" ]; then
        st=failed
        h=`readlink -f "$k" 2>/dev/null` || h="$k"; h="${h%/bin/keytool}"; if [ -d "$h/jre/lib/security" ]; then h="$h/jre"; fi
        src=""; for f in "$h/lib/security/jssecacerts" "$h/lib/security/cacerts"; do if [ -f "$f" ]; then src="$f"; break; fi; done
        s=`mktemp -d "$j/.build.XXXXXX" 2>/dev/null` || s=""
        if [ -n "$src" ] && [ -n "$s" ] && [ -n "${WARDYN_MITM_CA_SHA256:-}" ] \
          && wardyn_kt "$s/src.out" -list -v -keystore "$src" -storepass changeit -J-Duser.language=en -J-Duser.country=US \
          && wardyn_fpset "$s/src.out" > "$s/src.fps" \
          && { printf '%s' "$WARDYN_MITM_CA_P12" | base64 -d > "$s/t.p12" 2>/dev/null || printf '%s' "$WARDYN_MITM_CA_P12" | base64 -D > "$s/t.p12" 2>/dev/null; } \
          && wardyn_kt "$s/merge.out" -importkeystore -noprompt -srckeystore "$src" -srcstorepass changeit -destkeystore "$s/t.p12" -deststoretype PKCS12 -deststorepass changeit \
               -J-Dkeystore.pkcs12.certProtectionAlgorithm=NONE -J-Dkeystore.pkcs12.macAlgorithm=NONE \
          && wardyn_kt "$s/list.out" -list -v -keystore "$s/t.p12" -storetype PKCS12 -storepass wardyn-unused -J-Duser.language=en -J-Duser.country=US \
          && wardyn_noentry "$s/list.out" \
          && wardyn_fpset "$s/list.out" > "$s/dst.fps" \
          && wardyn_fps "$s/src.fps" "$s/dst.fps" \
          && chmod 0644 "$s/t.p12" && mv -f "$s/t.p12" "$j/truststore.p12"; then st=ok; fi
        if [ -n "$s" ]; then wardyn_rmstage "$s"; fi
        if [ "$st" != ok ]; then echo "wardyn: could not build the Java trust store; JVM clients in this sandbox trust only the JDK's own roots" >&2; fi
      fi
      { printf '%s %s %s\n' "$st" "$id" "$WARDYN_MITM_CA_P12" > "$j/.state"; } 2>/dev/null && mv -f "$j/.state" "$j/state" 2>/dev/null
    fi
    if [ -n "${WARDYN_MITM_CA_P12:-}" ] && [ -z "${WARDYN_JAVA_NOSTATE:-}" ]; then
      case " ${JAVA_TOOL_OPTIONS:-} ${JDK_JAVA_OPTIONS:-} ${_JAVA_OPTIONS:-} " in
      *-Djavax.net.ssl.trustStore*) ;;
      *)
        wardyn_jok() { [ ! -L "$1" ] && [ -d "$1" ] && { [ -O "$1" ] || [ "${WARDYN_JAVA_VOLUME:-}" = 1 ]; }; }
        wardyn_jrem() {
          wardyn_jn=`date +%s 2>/dev/null` || wardyn_jn=""
          case "$wardyn_jn" in ""|*[!0-9]*) echo 0; return 0;; esac
          case "${wardyn_jt0:-}" in ""|*[!0-9]*) echo 0; return 0;; esac
          wardyn_jn=`expr "$wardyn_jn" - "$wardyn_jt0" 2>/dev/null` || true
          case "$wardyn_jn" in ""|*[!0-9]*) echo 0; return 0;; esac
          wardyn_jn=`expr 15 - "$wardyn_jn" 2>/dev/null` || true
          case "$wardyn_jn" in ""|0|*[!0-9]*) echo 0;; 1) echo 1;; *) echo 2;; esac
          return 0
        }
        wardyn_jrd() {
          if [ -f "$1" ] && [ ! -L "$1" ]; then
            wardyn_jl=`expr ${#wardyn_jid} + ${#WARDYN_MITM_CA_P12} + 17` || wardyn_jl=0
            wardyn_jr=`wardyn_jrem`
            wardyn_jv=""
            if [ "$wardyn_jr" != 0 ]; then
              if command -v timeout >/dev/null 2>&1; then wardyn_jv=`timeout "$wardyn_jr" head -c "$wardyn_jl" "$1" 2>/dev/null; printf '@%s' "$?"`
              elif dd if=/dev/null of=/dev/null iflag=nonblock 2>/dev/null; then wardyn_jv=`dd if="$1" iflag=nonblock bs="$wardyn_jl" count=1 2>/dev/null; printf '@%s' "$?"`
              fi
            fi
            case "$wardyn_jv" in
            *@0) wardyn_jv="${wardyn_jv%@0}"; if [ "${#wardyn_jv}" -lt "$wardyn_jl" ]; then printf '%s' "$wardyn_jv"; fi;;
            esac
          fi
          return 0
        }
    wid="${WARDYN_JAVA_BOOT:-c}"
    case "$wid" in ""|*[!0-9a-f]*) wid="";; esac
    if [ -n "$wid" ]; then wid="${WARDYN_RUN_ID:-norun}.$wid"; fi
        wardyn_jid="$wid"; wardyn_jw=0; wardyn_jb=""
        wardyn_jt0=`date +%s 2>/dev/null` || wardyn_jt0=""
        case "${WARDYN_JAVA_IDLE:-}" in
        script) wardyn_jb=1;;
        agent-run)
          wardyn_ar=`command -v agent-run 2>/dev/null` || wardyn_ar=""
          if [ -n "$wardyn_ar" ] && grep -q 'WARDYN_JAVA_BUILDER=1' "$wardyn_ar" 2>/dev/null \
            && grep -q 'WARDYN_JAVA_BUILDER' /usr/local/bin/agent-run-lib.sh 2>/dev/null; then wardyn_jb=1; fi;;
        esac
        if [ -z "$wardyn_jid" ]; then wardyn_jb=""; fi
        while [ -n "$wardyn_jb" ] && [ "$wardyn_jw" -lt 75 ] && [ "`wardyn_jrem`" != 0 ]; do
          if { [ -L $j ] || [ -e $j ]; } && ! wardyn_jok $j; then break; fi
          case "`wardyn_jrd $j/state`" in
          "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) break;;
          esac
          if sleep 0.2 2>/dev/null; then wardyn_jw=`expr "$wardyn_jw" + 1`; else sleep 1; wardyn_jw=`expr "$wardyn_jw" + 5`; fi
        done
        wardyn_js=""
        if wardyn_jok $j && [ ! -L $j/state ] && [ ! -L $j/truststore.p12 ]; then
          wardyn_js="`wardyn_jrd $j/state`"
        elif [ -L $j ] || [ -e $j ]; then wardyn_jb=""
        fi
        case "$wardyn_js" in
        "ok $wardyn_jid $WARDYN_MITM_CA_P12")
          if [ -f $j/truststore.p12 ] && [ ! -L $j/truststore.p12 ] && [ -r $j/truststore.p12 ]; then
            wardyn_jx=""
            case " ${JAVA_TOOL_OPTIONS:-} ${JDK_JAVA_OPTIONS:-} ${_JAVA_OPTIONS:-} " in
            *-Dhttp.proxy*|*-Dhttps.proxy*|*-Dhttp.nonProxyHosts*) ;;
            *)
              wardyn_jp="${WARDYN_PROXY_URL:-}"; wardyn_jp="${wardyn_jp#https://}"; wardyn_jp="${wardyn_jp#http://}"
              while [ "${wardyn_jp%/}" != "$wardyn_jp" ]; do wardyn_jp="${wardyn_jp%/}"; done
              wardyn_jh="$wardyn_jp"; wardyn_jq=3128
              case "$wardyn_jp" in
              \[*\]) ;;
              \[*\]:*) wardyn_jh="${wardyn_jp%:*}"; wardyn_jq="${wardyn_jp##*:}";;
              \[*) ;;
              *:*) wardyn_jh="${wardyn_jp%:*}"; wardyn_jq="${wardyn_jp##*:}";;
              esac
              case "$wardyn_jh" in
              \[*\])
                wardyn_jz="${wardyn_jh#?}"; wardyn_jz="${wardyn_jz%?}"
                case "$wardyn_jz" in *:*) ;; *) wardyn_jq="";; esac
                case "$wardyn_jz" in *[!0-9A-Fa-f:.]*) wardyn_jq="";; esac;;
              ""|*[!0-9A-Za-z._-]*) wardyn_jq="";;
              esac
              case "$wardyn_jq" in
              ""|*[!0-9]*) ;;
              *) wardyn_jx=" -Dhttp.proxyHost=$wardyn_jh -Dhttp.proxyPort=$wardyn_jq -Dhttps.proxyHost=$wardyn_jh -Dhttps.proxyPort=$wardyn_jq -Dhttp.nonProxyHosts=localhost|127.0.0.1|::1|$wardyn_jh";;
              esac;;
            esac
            JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-Djavax.net.ssl.trustStore=$j/truststore.p12$wardyn_jx"; export JAVA_TOOL_OPTIONS
          elif [ -n "$wardyn_jb" ]; then
            echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2
          fi;;
        "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) ;;
        *) if [ -n "$wardyn_jb" ]; then echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2; fi;;
        esac;;
      esac
    fi
}

# ── Claude config dir (writable) ─────────────────────────────────────────────
# claude-code needs a WRITABLE config dir for session-env/, history, etc. In
# subscription mode the operator's credentials are bind-mounted READ-ONLY at
# ~/.claude, so claude-code fails EROFS trying to mkdir ~/.claude/session-env.
# Dispatch points CLAUDE_CONFIG_DIR at a writable path; populate it here from the
# read-only mount (the creds + ~/.claude.json) so claude reads the creds AND can
# write its runtime state. No-op unless CLAUDE_CONFIG_DIR is set to a path other
# than ~/.claude (i.e. api-key/no-mount runs, which keep the writable image default).
prepare_claude_config_dir() {
    local cfg="${CLAUDE_CONFIG_DIR:-}"
    [[ -n "$cfg" && "$cfg" != "${HOME}/.claude" ]] || return 0
    mkdir -p "$cfg" || return 0
    [[ -d "${HOME}/.claude" ]] && cp -a "${HOME}/.claude/." "$cfg/" 2>/dev/null || true
    [[ -f "${HOME}/.claude.json" ]] && cp -a "${HOME}/.claude.json" "$cfg/.claude.json" 2>/dev/null || true
}

# ── Ephemeral workspace sources ───────────────────────────────────────────────
# A workspace may hold ephemeral sources: scratch directories that exist ONLY
# inside the sandbox and die with it. They are deliberately NOT mounts — there
# is no host path to bind, so dispatch just names their targets in
# WARDYN_EPHEMERAL_DIRS (comma-separated) and we mkdir them here, before the
# task or any clone runs. Best-effort per dir: a target the image already owns
# (or cannot create) must not take the whole run down over scratch space.
# ponytail: plain mkdir on the sandbox rootfs; a tmpfs with a size cap is the
# upgrade path if a run ever needs the scratch dir bounded.
make_ephemeral_dirs() {
    [[ -n "${WARDYN_EPHEMERAL_DIRS:-}" ]] || return 0
    local IFS=',' d
    for d in ${WARDYN_EPHEMERAL_DIRS}; do
        [[ -n "$d" ]] || continue
        mkdir -p "$d" 2>/dev/null || echo "wardyn: could not create ephemeral dir $d" >&2
    done
}

# ── Toolchain temp dirs ───────────────────────────────────────────────────────
# Dispatch points GOTMPDIR at the exec-allowed HOME when the workspace's scans
# detected Go (runs_dispatch.go's sandboxEnv — the sandbox mounts /tmp noexec),
# and unlike GOCACHE the go tool REFUSES to create GOTMPDIR itself ("stat
# …/.gotmp: no such file or directory" on the first build). The full image
# bakes the dir at build time, but an envbuilt or BYO image has no reason to
# know that contract — so create it here from the env var itself (no second
# copy of the path), best-effort: a read-only HOME leaves the same clear go
# error this exists to prevent.
make_toolchain_dirs() {
    [[ -n "${GOTMPDIR:-}" ]] && mkdir -p "$GOTMPDIR" 2>/dev/null || true
}

# ── Mounted-repo git trust ────────────────────────────────────────────────────
# A dir-mounted workspace keeps its HOST ownership (uid 1000), while the
# session may run as whatever user the image declares (root in many envbuilt
# images) — git then refuses the repo with "detected dubious ownership" (exit
# 128), which also kills go's VCS stamping ("error obtaining VCS status").
# safe.directory '*' is the right call INSIDE the sandbox: the ownership check
# defends multi-user hosts against planted .git dirs, but everything mounted
# here is exactly what the operator onboarded, and the config dies with the
# container. Keep in lockstep with attachShell (runner/docker/session.go),
# which applies the same trust for shells that open before prep finishes.
trust_mounted_repos() {
    command -v git >/dev/null 2>&1 && git config --global --add safe.directory '*' 2>/dev/null || true
}

# The run's author (the person) goes into git's global config and leaves the
# environment: git's GIT_AUTHOR_* env beats every config file, so with it set a
# repository's own user.* could never name the author. GIT_COMMITTER_* stays in
# the env, so a commit's committer still names the run. Only a user.name or
# user.email neither global file sets is written, at the START of git's XDG
# file (${XDG_CONFIG_HOME:-~/.config}/git/config), which git reads before
# ~/.gitconfig: ~/.gitconfig (install_artifact_config's), a [user], [include]
# or [includeIf] (a work identity for some repositories) in either file, and a
# repository's own config all win. Call it after install_artifact_config. The
# env stays when the write fails. A boot pane calls it again after prep, to
# drop the copy the tmux server inherited.
configure_git_identity() {
    command -v git >/dev/null 2>&1 || return 0
    [[ -n "${GIT_AUTHOR_NAME:-}${GIT_AUTHOR_EMAIL:-}" ]] || return 0
    local xdg="${XDG_CONFIG_HOME:-$HOME/.config}/git/config" head k v
    head="$(mktemp)" || return 0
    for k in name email; do
        if [[ "$k" == name ]]; then v="${GIT_AUTHOR_NAME:-}"; else v="${GIT_AUTHOR_EMAIL:-}"; fi
        [[ -n "$v" ]] || continue
        git config --file "$HOME/.gitconfig" --includes --get "user.$k" >/dev/null 2>&1 && continue
        git config --file "$xdg" --includes --get "user.$k" >/dev/null 2>&1 && continue
        git config --file "$head" "user.$k" "$v" 2>/dev/null || { rm -f "$head"; return 0; }
    done
    if [[ -s "$head" ]] && ! prepend_config "$xdg" "$head"; then
        rm -f "$head"
        return 0
    fi
    rm -f "$head"
    unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL
}

# prepend_config <file> <head>: <head> then <file>'s content, written to a
# temporary file beside <file> (a link followed to its target) and renamed over
# it, so a failed write leaves <file> as it was. The old mode is kept; a new
# file is 0644, in a 0755 directory.
prepend_config() {
    local target tmp mode=644
    mkdir -p -m 0755 "$(dirname "$1")" 2>/dev/null || return 1
    target="$(readlink -f -- "$1")" || return 1
    [[ ! -d "$target" ]] || return 1
    if [[ -e "$target" ]]; then mode="$(stat -c %a -- "$target")" || return 1; fi
    tmp="$(mktemp "$(dirname "$target")/.wardyn-gitconfig.XXXXXX")" || return 1
    if cat -- "$2" >"$tmp" && { [[ ! -e "$target" ]] || cat -- "$target" >>"$tmp"; } \
        && chmod "$mode" "$tmp" && mv -f -- "$tmp" "$target"; then
        return 0
    fi
    rm -f -- "$tmp"
    return 1
}

# ── Claude subscription (proxy-injected) ──────────────────────────────────────
# A Claude subscription run gets NO credential in the sandbox. Dispatch delivers
# an inert SENTINEL .credentials.json in WARDYN_CLAUDE_MANAGED_B64 (base64 of the
# JSON): a placeholder access token, blank refresh token, far-future expiry. It only lets `claude` consider itself
# logged in and start cleanly; the LIVE token is injected proxy-side per request
# (Authorization: Bearer, replacing whatever the sandbox sends), so no usable
# credential is ever resident. Written into CLAUDE_CONFIG_DIR (dispatch points it
# at a writable dir). No-op when WARDYN_CLAUDE_MANAGED_B64 is unset. Must run
# AFTER prepare_claude_config_dir (which created the dir).
materialize_managed_claude_config() {
    [[ -n "${WARDYN_CLAUDE_MANAGED_B64:-}" ]] || return 0
    local cfg="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}"
    mkdir -p "$cfg" 2>/dev/null || true
    if printf '%s' "$WARDYN_CLAUDE_MANAGED_B64" | base64 -d > "$cfg/.credentials.json" 2>/dev/null; then
        chmod 0600 "$cfg/.credentials.json" 2>/dev/null || true
    fi
    # The onboarding marker this function used to write for the managed lane alone
    # is now seed_claude_onboarding below, called UNCONDITIONALLY — every mode
    # needs it, not just managed. Managed mode is unchanged: the same two files
    # with the same one key, written before this runs.
}

# ── Claude onboarding seed (product onboarding, never a security prompt) ─────
# A first-run `claude` with no state file walks the operator through its own
# first-use screens BEFORE it can reach the model: the theme picker and the
# "Security notes / Press Enter to continue" page. Under bedrock_sso nothing
# writes that state file (the managed-subscription path above is the only thing
# that ever did, and it returns immediately unless WARDYN_CLAUDE_MANAGED_B64 is
# set), so an INTERACTIVE run came up on a product tour instead of a prompt — the
# reason ui/e2e/walk/sso-member.spec.ts could only ever launch an AUTONOMOUS run.
#
# Measured on claude 2.1.231:
# `{"hasCompletedOnboarding": true}` alone removes BOTH of those screens, so that
# is the WHOLE key set. Deliberately NOT seeded:
#   - `theme` — the picker is already gone with the key above; seeding it would
#     invent a user-visible default nobody chose.
#   - `projects.<workdir>.hasTrustDialogAccepted` — the workspace-trust screen is
#     a SECURITY prompt ("do you trust this folder's code and its project
#     settings?"), and it is the one screen a human is MEANT to see. Pre-accepting
#     it cannot even buy an unattended seeded run: under WARDYN_SEED_AUTO_TOOLS=1
#     the CLI raises its own "Bypass Permissions mode" confirmation, whose default
#     selection is `No, exit`. So the seed would hide a security question and
#     still not start the run.
#   - `bypassPermissionsModeAccepted` — answering that confirmation on the
#     operator's behalf is a new security decision, not product onboarding.
# Wardyn pre-answers product onboarding only. That boundary is pinned by test
# (TestSeedClaudeOnboarding_NeverSeedsASecurityKey) precisely because the next
# "one more key and it boots unattended" edit is the tempting one.
#
# BOTH files, fill-missing only: claude v1 reads $HOME/.claude.json, v2 with
# CLAUDE_CONFIG_DIR set keeps its state INSIDE the config dir. CLAUDE_CONFIG_DIR
# is UNSET on the bedrock lane (dispatch sets it only for the subscription and
# managed lanes), so the second path is the ${CLAUDE_CONFIG_DIR:-$HOME/.claude}
# fallback there. Never clobbers: a resident state file, or one claude itself
# wrote, is the operator's — this only fills a file that is not there at all.
seed_claude_onboarding() {
    local cfg="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}"
    mkdir -p "$cfg" 2>/dev/null || true
    # `2>/dev/null` BEFORE the `>`: redirections are applied left to right, and
    # the "cannot create" a read-only target produces is the SHELL's own message
    # on fd 2 — with the order reversed it is emitted while fd 2 is still the
    # real one and lands on the container's stderr, or on the boot pane the human
    # is attached to. Failing to seed is survivable; narrating the failure at an
    # operator who can do nothing about it is the thing this function exists to
    # avoid.
    local f
    for f in "${HOME}/.claude.json" "${cfg}/.claude.json"; do
        [[ -f "$f" ]] || printf '%s\n' '{"hasCompletedOnboarding":true}' 2>/dev/null > "$f" || true
    done
}

# ── Artifact-registry redirect config ────────────────────────────────────────
# When the operator has configured artifact-registry redirects (site-config),
# dispatch delivers the per-tool config files (URL-only, NO token — a token is
# injected proxy-side) in WARDYN_ARTIFACT_CONFIG_B64 as newline-delimited
# "<home-relative-path>\t<base64(content)>" records. Materialize each under $HOME
# before any clone/install so npm/pip/cargo/maven/nuget pull from the corp mirror
# (go rides GOPROXY/GOSUMDB env, set directly on the sandbox). A file of the image's
# or the user's own is kept beside it (write_home_record). Paths are a fixed,
# control-plane-generated set; reject any "../" defensively (never sandbox input).
# WARDYN_ARTIFACT_DEFAULTS_B64 has the same records, each created only where the
# path does not exist yet, and replacing only a file Wardyn wrote and nobody changed:
# the mirrors of ecosystems the run's allowlist does not name, and a proxies-only
# ~/.m2/settings.xml, so Maven reaches Maven Central through wardyn-proxy without
# touching the image's or the user's own settings. Of all the records for one path
# only the first is read, so a mirror's settings.xml from the first set is kept.
# No-op when both are unset.
install_artifact_config() {
    local seen=$'\n'
    write_home_records "${WARDYN_ARTIFACT_CONFIG_B64:-}" config
    write_home_records "${WARDYN_ARTIFACT_DEFAULTS_B64:-}" default
}

write_home_records() {
    local records=$1 mode=$2 relpath b64
    while IFS=$'\t' read -r relpath b64; do
        [[ -n "$relpath" && -n "$b64" ]] || continue
        case "$relpath" in
            /*|*..*) echo "agent-run: skipping unsafe artifact-config path: $relpath" >&2; continue ;;
        esac
        [[ "$seen" != *$'\n'"$relpath"$'\n'* ]] || continue
        seen+="$relpath"$'\n'
        write_home_record "$relpath" "$b64" "$mode" \
            || echo "agent-run: WARNING failed to write artifact ${mode} ${relpath}; a file already there is unchanged, and this run sets no mirror for that tool" >&2
    done <<< "$records"
}

# write_home_record puts a record's content at $HOME/<relpath>, whole or not at all.
# ~/.wardyn/mirror-files/<relpath> is a copy of what was last written: a file still
# equal to it is Wardyn's and is replaced. Any other file is a person's or the
# image's: a default leaves it, and a config first moves it to <file>.wardyn-saved,
# or .wardyn-saved.2 and so on where that name is taken. Fails, with what was there
# in place, when it cannot be moved or the new file cannot be written. A default
# kept out by a file that has no copy, so whose it is is unknown, says so once.
write_home_record() {
    local relpath=$1 b64=$2 mode=$3 dst="${HOME}/$1" copy="${HOME}/.wardyn/mirror-files/$1"
    local told="${HOME}/.wardyn/mirror-kept/$1" tmp saved="" n=1 there="" ours=""
    if [[ -e "$dst" || -L "$dst" ]]; then there=1; fi
    if [[ -f "$dst" && ! -L "$dst" ]] && same_content "$dst" "$copy"; then ours=1; fi
    if [[ -f "$dst" ]] && same_content "$dst" <(printf '%s' "$b64" | base64 -d 2>/dev/null); then return 0; fi
    if [[ -n "$there" && -z "$ours" && $mode == default ]]; then
        if [[ ! -r "$copy" && ! -e "$told" ]]; then
            echo "agent-run: WARNING Wardyn has no record of writing ${relpath}, so that file stays as it is and may not name the organisation's current mirror or proxy; to have Wardyn write it, move the file away and start again" >&2
            { mkdir -p "$(dirname "$told")" && : > "$told"; } 2>/dev/null || true
        fi
        return 0
    fi
    if [[ -d "$dst" ]]; then return 1; fi
    mkdir -p "$(dirname "$dst")" 2>/dev/null || return 1
    tmp=$(prepare_home_default "$dst" "$b64") || return 1
    if [[ -z "$there" ]]; then
        n=0
        install_home_default "$tmp" "$dst" || n=$?
        # Something else took the name meanwhile: it stays, and is not Wardyn's.
        if [[ $n == 2 && $mode == default ]]; then return 0; fi
        if [[ $n != 0 ]]; then return 1; fi
    else
        if [[ -z "$ours" ]]; then
            saved="$dst.wardyn-saved"
            while [[ -e "$saved" || -L "$saved" ]]; do n=$((n + 1)); saved="$dst.wardyn-saved.$n"; done
            if ! mv -fT "$dst" "$saved" 2>/dev/null; then rm -f "$tmp"; return 1; fi
        fi
        if ! mv -fT "$tmp" "$dst" 2>/dev/null; then
            [[ -z "$saved" ]] || mv -fT "$saved" "$dst"
            rm -f "$tmp"
            return 1
        fi
        [[ -z "$saved" ]] || echo "agent-run: ${relpath} now names the organisation's mirror; the file that was there is ${saved#"$HOME"/}" >&2
    fi
    if ! { mkdir -p "$(dirname "$copy")" && tmp=$(prepare_home_default "$copy" "$b64") && mv -fT "$tmp" "$copy"; } 2>/dev/null; then
        rm -f "$copy" 2>/dev/null || true
        echo "agent-run: WARNING could not record that Wardyn wrote ${relpath}; a later start takes it for a person's file, so it may not follow a changed mirror; to have Wardyn write it again, move the file away and start again" >&2
    fi
}

# same_content compares two files by their base64, since an image may have no cmp. One
# that cannot be read is not the same as any other.
same_content() {
    local a b
    a=$(base64 "$1" 2>/dev/null) && b=$(base64 "$2" 2>/dev/null) && [[ "$a" == "$b" ]]
}

# prepare_home_default writes a record's whole content to a private temp file in
# dst's directory and prints its path, so the install below is one link or rename.
prepare_home_default() {
    local dst=$1 b64=$2 tmp
    tmp=$(mktemp "$(dirname "$dst")/.wardyn-default.XXXXXX" 2>/dev/null) || return 1
    if printf '%s' "$b64" | base64 -d > "$tmp" 2>/dev/null && chmod 0644 "$tmp"; then
        printf '%s\n' "$tmp"
        return 0
    fi
    rm -f "$tmp"
    return 1
}

# install_home_default puts tmp at dst only if nothing has that name: ln -T creates
# dst itself, never a link inside a directory dst names, and fails if any file,
# directory or symlink holds the name, even one that appeared after the temp file
# was written. What is there stays. tmp is removed. It returns 0 when it created dst,
# 2 when something else is there, and 1 when nothing is.
install_home_default() {
    local tmp=$1 dst=$2 rc=0
    if [[ -d "$dst" ]] || ! ln -T "$tmp" "$dst" 2>/dev/null; then
        if [[ -e "$dst" || -L "$dst" ]]; then rc=2; else rc=1; fi
    fi
    rm -f "$tmp"
    return $rc
}

# ── AWS SSO session (containerized `aws sso login`) ──────────────────────────
# Materialize the minimal synthetic ~/.aws the control plane generated from a
# CAPTURED AWS SSO session: an ~/.aws/config binding a [sso-session wardyn] +
# [profile wardyn], and the SSO token cache the AWS SDK reads to mint SHORT-LIVED
# role credentials itself (portal.sso.<region> GetRoleCredentials). Same
# newline-delimited "<home-relative-path>\t<base64>" shape as
# install_artifact_config, but 0600 (this carries a live SSO access token, not a
# registry URL) and WITHOUT that function's `-n "$b64"` guard — an empty record is
# never emitted here, and dropping it keeps a zero-length file writable if one ever
# is. No-op when the var is unset (every non-SSO run).
materialize_aws_sso_config() {
    [[ -n "${WARDYN_AWS_SSO_CONFIG_B64:-}" ]] || return 0
    materialize_home_records aws-sso "$WARDYN_AWS_SSO_CONFIG_B64"
    link_aws_cli_cache_to_tmpfs
}

# link_aws_cli_cache_to_tmpfs [root]: point ~/.aws/cli/cache, where the AWS CLI
# keeps the role credentials it derives from the session, at a directory under
# root (default /tmp, the sandbox's tmpfs), so they end when the sandbox stops
# instead of outliving the run in a kept container. A real directory left there
# by an earlier start is deleted, credentials and all.
link_aws_cli_cache_to_tmpfs() {
    local target="${1:-/tmp}/wardyn-aws-cli-cache" link="${HOME}/.aws/cli/cache"
    mkdir -p "${HOME}/.aws/cli" && mkdir -p -m 0700 "$target" || return 0
    [[ -L "$link" ]] || rm -rf "$link"
    ln -sfn "$target" "$link"
}

# materialize_home_records <label> <records>: write each "<home-relative-path>\t<base64>"
# record under $HOME, 0600. Shared by the two lanes whose control plane generates
# a CLI's home directory: the AWS SSO session above and the Azure CLI profile below.
materialize_home_records() {
    local label="$1" relpath b64 dst
    while IFS=$'\t' read -r relpath b64; do
        [[ -n "$relpath" ]] || continue
        case "$relpath" in
            /*|*..*) echo "agent-run: skipping unsafe ${label}-config path: $relpath" >&2; continue ;;
        esac
        dst="${HOME}/${relpath}"
        mkdir -p "$(dirname "$dst")"
        if printf '%s' "$b64" | base64 -d > "$dst" 2>/dev/null; then
            chmod 0600 "$dst"
        else
            echo "agent-run: WARNING failed to write ${label} config ${relpath}" >&2
        fi
    done <<< "$2"
}

# ── Azure CLI profile (an Azure CLI component) ───────────────────────────────
# Materialize the ~/.azure the control plane generated for a run that attached
# an Azure CLI component: azureProfile.json listing the component's
# subscriptions, and a token cache whose one access token is an inert
# placeholder. No Azure credential is in either file: wardyn-proxy adds the
# real token to each request it lets through to management.azure.com. No-op
# when the var is unset (every other run), and harmless on an image without az.
materialize_azure_cli_config() {
    [[ -n "${WARDYN_AZURE_CLI_CONFIG_B64:-}" ]] || return 0
    materialize_home_records azure-cli "$WARDYN_AZURE_CLI_CONFIG_B64"
}

# ── kubectl config (a kubectl component) ─────────────────────────────────────
# Materialize the ~/.kube/config the control plane generated for a run that
# attached a kubectl component: the cluster's API server, the run's own CA and
# an inert placeholder token. No cluster credential is in it: wardyn-proxy adds
# a short-lived token to each request it lets through to the API server. No-op
# when the var is unset (every other run), and harmless on an image without
# kubectl.
materialize_kubectl_config() {
    [[ -n "${WARDYN_KUBECTL_CONFIG_B64:-}" ]] || return 0
    materialize_home_records kubectl "$WARDYN_KUBECTL_CONFIG_B64"
}

# ── git credential helper caller-auth secret ─────────────────────────────────
# Provision the per-run secret that gates wardyn-git-helper credential emission.
# Only meaningful when the run can mint a git credential — i.e. it has a
# github_token grant (WARDYN_GITHUB_GRANT_ID) OR a git_pat grant
# (WARDYN_GIT_PAT_GRANTS).  A run with neither never reaches the helper's mint
# path, so we skip it.
#
# The secret is written to a 0400 file OWNED BY the agent uid (this script runs as
# agent) so it is not group/other-readable, and exported as WARDYN_GIT_HELPER_SECRET
# for THIS process tree only — the subsequent `git clone` and the exec'd agent
# inherit it, but a separate `wardyn attach` exec (a fresh docker exec, not a
# descendant of this script) does NOT.  The credential helper compares the
# presented env value against the file before emitting a credential.
#
# MUST be called directly (not in a subshell) so the `export` survives for the
# clone and the exec below.  No-op (returns 0) when there is no git grant.
# The secret is never echoed to stdout/stderr.
provision_git_helper_secret() {
    [[ -n "${WARDYN_GITHUB_GRANT_ID:-}" || -n "${WARDYN_GIT_PAT_GRANTS:-}" ]] || return 0
    local dir="${HOME}/.wardyn"
    local secret_file="${dir}/git-helper.secret"
    mkdir -p "$dir"
    # Several agents in one run (agent-run-set --tasks): the first agent's prep wrote
    # the secret, and every agent's git presents that one. A fresh one here would
    # leave the agents already running with a secret the helper no longer accepts.
    if [[ -n "${WARDYN_TASK_PREPPED:-}" && -r "$secret_file" ]]; then
        WARDYN_GIT_HELPER_SECRET="$(cat "$secret_file")"
        export WARDYN_GIT_HELPER_SECRET
        return 0
    fi
    # Generate a fresh 256-bit random secret as hex (no shell-special chars).
    # /dev/urandom + od are always present in the trixie-slim base image.
    local secret
    secret="$(od -An -tx1 -N 32 /dev/urandom | tr -d ' \n')"
    if [[ -z "$secret" ]]; then
        echo "agent-run: WARNING could not generate git-helper secret; private git auth disabled this run" >&2
        return 0
    fi
    # Write 0400, agent-owned. umask guards the create window; chmod is explicit.
    # A revive (booted_before) finds the last boot's 0400 file, which even its
    # owner cannot open for writing: remove it first, or prep dies here.
    rm -f "$secret_file"
    ( umask 077; printf '%s' "$secret" > "$secret_file" )
    chmod 0400 "$secret_file"
    export WARDYN_GIT_HELPER_SECRET="$secret"
}

# ── git-broker insteadOf (Option C: repo-scoped git egress) ──────────────────
# When the run has a github_token grant, route every GRANTED GitHub repo's git
# traffic through the Wardyn git-broker (WARDYN_PROXY_URL/wardyn/gh/<org>/<repo>)
# instead of dialing github.com directly. git rewrites the transport via
# url.<broker>.insteadOf; the proxy enforces the per-repo allowlist and mints the
# scoped installation token SERVER-SIDE (it never enters this sandbox). Dispatch
# subtracts AND denies the broker-managed github hosts for any run with git grants
# (api.confineGitBrokerEgress), so an un-brokered github URL has no route at all —
# the repo is the unit of trust. No-op when there is no github grant.
#
# Only bare "<org>/<repo>" slugs (the github_token clone form) are rewritten. The
# ssh-form is additionally rewritten ONLY when the run has no ssh_key grants, so an
# ssh_key-backed repo keeps its own ssh-over-443 lane (the broker is HTTPS-only).
# MUST be called before dispatch_repo_clones so the clone uses the broker URL.
configure_git_broker_insteadof() {
    [[ -n "${WARDYN_GITHUB_GRANT_ID:-}" ]] || return 0
    local base="${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}"
    base="${base%/}"
    local records="${WARDYN_REPOS:-}"
    if [[ -z "$records" && -n "${WARDYN_REPO_SLUG:-}" ]]; then
        records=$'\t\t'"${WARDYN_REPO_SLUG}"
    fi
    [[ -n "$records" ]] || return 0
    local have_ssh=0
    [[ -n "${WARDYN_SSH_GRANTS:-}" && "${WARDYN_SSH_GRANTS}" != "{}" ]] && have_ssh=1
    local rec _u _d slug _ref broker
    # The url, dest and ref fields are not used here, only named so the split fills them.
    while IFS= read -r rec; do
        repo_record_fields "$rec" _u _d slug _ref
        slug="${slug%.git}"
        # A full https github URL names the SAME repo as its bare slug, and the
        # control plane derives the broker key from either (gitBrokerKeyFromSlug),
        # so normalize it down instead of skipping it. Skipping left the record
        # dialing github.com directly — a route a brokered run's egress no longer
        # has (confineGitBrokerEgress), so an unrewritten record would just fail.
        case "$slug" in
            https://github.com/*|http://github.com/*) slug="${slug#*://github.com/}" ;;
        esac
        # bare <org>/<repo> only — ssh slugs and deeper paths keep their own lane.
        [[ "$slug" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || continue
        broker="${base}/wardyn/gh/${slug}"
        git config --global url."${broker}".insteadOf "https://github.com/${slug}" || true
        if [[ "$have_ssh" -eq 0 ]]; then
            git config --global --add url."${broker}".insteadOf "git@github.com:${slug}" || true
            git config --global --add url."${broker}".insteadOf "ssh://git@github.com/${slug}" || true
        fi
    done <<< "$records"
}

# ── git_pat broker insteadOf (never-resident PATs for non-GitHub forges) ─────
# WARDYN_GIT_PAT_BROKER_HOSTS is a space-separated host list set by dispatch when
# the never-resident git_pat lane is on. For each host, rewrite git's HTTPS URL to
# the proxy's plain-HTTP broker path so the proxy TERMINATES the request, mints the
# PAT server-side and injects Basic auth itself.
#
# WHY THE REWRITE IS THE MECHANISM. git-over-HTTPS is an opaque CONNECT tunnel; a
# proxy cannot inject credentials into one. Rewriting to plain HTTP against the
# sidecar removes the tunnel — the sandbox speaks cleartext to its OWN proxy over
# a loopback-equivalent hop, and the credential lives only on the outbound leg.
#
# There is no fallback to a direct HTTPS clone, deliberately: falling back would
# mean a broker failure silently reverts to a lane where the PAT is resident,
# which is the posture this exists to remove. If the broker is unreachable the
# clone fails and says so.
#
# An entry may also be `<user>@<host>`: the URL Azure DevOps' own Clone button
# hands out is https://<org>@dev.azure.com/..., and git's insteadOf is a prefix
# match, so that spelling needs its own rewrite onto the SAME broker path. The
# user part is dropped — the broker supplies the credential.
configure_git_pat_broker_insteadof() {
    [[ -n "${WARDYN_GIT_PAT_BROKER_HOSTS:-}" ]] || return 0
    command -v git >/dev/null 2>&1 || return 0
    local base entry host
    base="${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}"
    base="${base%/}"
    for entry in $WARDYN_GIT_PAT_BROKER_HOSTS; do
        # Host-shaped only. The value is server-set, but this is the string that
        # becomes a URL prefix, so it is validated here rather than trusted.
        [[ "$entry" =~ ^([A-Za-z0-9-]+@)?[A-Za-z0-9.-]+$ ]] || continue
        host="${entry#*@}"
        git config --global --add url."${base}/wardyn/git/${host}/".insteadOf "https://${entry}/" || true
    done
}

# close_ssh_agent closes the run proxy's ssh agent for the rest of the run
# (internal/egress/proxy/ssh_agent.go): it serves an ssh_key grant's SSH sign-in
# for the start-up clones only, so every start script calls this once they are
# done. No-op without WARDYN_SSH_GRANTS; idempotent; never fatal.
close_ssh_agent() {
    [[ -n "${WARDYN_SSH_GRANTS:-}" && "${WARDYN_SSH_GRANTS}" != "{}" ]] || return 0
    local proxy="${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}"
    curl -fsS --noproxy '*' -X POST "${proxy%/}/wardyn/v1/ssh-agent/close" >/dev/null 2>&1 \
        || echo "agent-run: WARNING could not close the proxy's ssh agent" >&2
}

# ── run branch (push branch-namespace confinement) ───────────────────────────
# name_run_branch <repo-dir> — check a freshly-cloned repo out onto THIS run's own
# branch, `wardyn/$WARDYN_RUN_ID/work`.
#
# That is the namespace the git-broker enforces on push: the proxy parses the
# pkt-line command section of every POST git-receive-pack and refuses any ref
# outside refs/heads/wardyn/<run-id>/ (proxy.BranchNSPrefix, in lockstep with
# broker.branchNamespaceFormat). Enforcement is ON by default, and THIS is what
# makes that non-breaking: the agent starts on a compliant branch instead of the
# operator having to pin the convention in task text. push.default=current so a
# bare `git push` targets the same-named remote branch rather than failing on a
# missing upstream.
#
# BEST-EFFORT by design: an empty repo, an odd checkout state, or a git that
# dislikes the name logs a warning and continues. The proxy's parser is the gate,
# not this — a run that never gets its branch simply gets a 403 on an
# out-of-namespace push, which is the correct outcome. No-op without
# WARDYN_RUN_ID (always set by dispatch; absent only for a hand-run container).
name_run_branch() {
    local dir="$1" branch
    [[ -n "${WARDYN_RUN_ID:-}" && -n "$dir" ]] || return 0
    branch="wardyn/${WARDYN_RUN_ID}/work"
    git config --global push.default current 2>/dev/null || true
    if git -C "$dir" checkout -b "$branch" 2>/dev/null; then
        echo "agent-run: on run branch ${branch} (${dir})" >&2
    else
        echo "agent-run: WARNING could not create run branch ${branch} in ${dir}; a push outside wardyn/${WARDYN_RUN_ID}/* will be refused by the proxy" >&2
    fi
}

# Clone the run's repo(s) into the workspace, if requested and not already present.
# WARDYN_REPOS (multi) supersedes the legacy single WARDYN_REPO_URL: a
# newline-delimited list of TAB-separated <url>\t<dest>\t<slug>\t<ref> records
# built by the control plane. Every field is control-plane-sanitised (no
# whitespace/control chars, repoFieldSafe) and every dest is a validated
# in-container path — ALWAYS quote, never interpolate into a shell word. A
# clone is attempted only when the dest has no existing .git, so a
# pre-populated / bind-mounted repo is never clobbered. Failure is a
# governance signal, not fatal: log and continue.
# url_host — the lower-cased host of a clone URL (scheme://[user@]host[:port]/…
# or scp-like [user@]host:path); empty for a local path or file:// URL.
url_host() {
    local u="$1"
    case "$u" in
        file://*|/*|.*) return 0 ;;
        *://*) u="${u#*://}"; u="${u%%/*}"; u="${u##*@}"; u="${u%%:*}" ;;
        *:*) u="${u%%:*}"; u="${u##*@}" ;;
        *) return 0 ;;
    esac
    printf '%s' "${u,,}"
}

# ado_lane_hint — after a failed clone, says when the run was not given the
# per-person Azure DevOps credential (WARDYN_ADO_LANE_DECLINED, a closed code
# dispatch sets) and where the reason is, naming the repository ($1) whose
# clone failed. Silent when the variable is unset, and silent for a URL ($2)
# whose host is not one of the declining repositories' hosts
# (WARDYN_ADO_LANE_DECLINED_HOSTS, space-separated) when dispatch names them.
ado_lane_hint() {
    [[ -n "${WARDYN_ADO_LANE_DECLINED:-}" ]] || return 0
    if [[ -n "${WARDYN_ADO_LANE_DECLINED_HOSTS:-}" ]]; then
        local host
        host="$(url_host "${2:-}")"
        [[ " ${WARDYN_ADO_LANE_DECLINED_HOSTS} " == *" ${host} "* && -n "$host" ]] || return 0
    fi
    echo "agent-run: cloning ${1}: this run was not given an Azure DevOps credential (${WARDYN_ADO_LANE_DECLINED}); the run's Credentials panel and 'wardyn run get ${WARDYN_RUN_ID:-<run-id>}' say why" >&2
}

# Clone outcomes for wardynd (#3159). dispatch_repo_clones writes {"v":1,"done":false,"repos":[]} when it starts, so
# wardynd can tell a clone still running from an image that writes nothing. Each clone_one result is noted, and at
# its end dispatch_repo_clones writes them once, as one line of JSON, to a file wardynd reads over the exec channel
# (internal/api/run_clone_status.go), as it reads the service supervisor's. v1, at the end:
#   {"v":1,"done":true,"repos":[{"dest":"<path>","outcome":"ok|present|skipped|failed","cause":"|not_a_checkout|cannot_create|clone_failed|ref_failed"}]}
# The stderr lines stay as they are. WARDYN_CLONE_STATE_FILE is the test's seam only.
_clone_results=()
_clone_note() {  # $1=dest $2=outcome $3=cause
    local d="${1//\\/\\\\}"; d="${d//\"/\\\"}"
    _clone_results+=("{\"dest\":\"${d}\",\"outcome\":\"$2\",\"cause\":\"$3\"}")
}
_clone_state_write() {  # $1=true|false (done)
    local f="${WARDYN_CLONE_STATE_FILE:-/home/agent/.wardyn/clones.json}" IFS=,
    mkdir -p "${f%/*}" 2>/dev/null || return 0
    if [[ "$1" == true ]]; then
        printf '{"v":1,"done":true,"repos":[%s]}\n' "${_clone_results[*]}" > "$f.tmp" 2>/dev/null || return 0
    else
        printf '{"v":1,"done":false,"repos":[]}\n' > "$f.tmp" 2>/dev/null || return 0
    fi
    mv -f "$f.tmp" "$f" 2>/dev/null || :
}

clone_one() {  # $1=url  $2=dest  $3=slug  $4=ref (optional: branch/tag/sha; "" = the remote's default branch)
    local url="$1" dest="$2" slug="$3" ref="${4:-}"
    [[ -n "$url" && -n "$dest" ]] || return 0
    [[ -e "${dest}/.git" ]] && { _clone_note "$dest" present ""; return 0; }   # never clobber a populated/bind-mounted repo
    # Anything else already at dest (a host folder through a writable mount)
    # is never deleted or cloned over: the clone is skipped instead.
    if [[ -e "$dest" && ( ! -d "$dest" || -n "$(ls -A -- "$dest" 2>/dev/null)" ) ]]; then
        echo "agent-run: clone SKIPPED for ${dest} — it already holds files that are not a checkout of ${slug:-$url}; they are left as they are; continuing" >&2
        _clone_note "$dest" skipped not_a_checkout
        return 0
    fi
    if ! mkdir -p -- "$dest" 2>/dev/null; then
        echo "agent-run: clone SKIPPED for ${dest} — the folder cannot be created (a read-only mount?); continuing" >&2
        _clone_note "$dest" skipped cannot_create
        return 0
    fi
    echo "agent-run: cloning ${slug:-$url}${ref:+ @ ${ref}} into ${dest} (shallow, via wardyn-proxy)" >&2
    if [[ -z "$ref" ]]; then
        if git clone --depth 1 -- "$url" "$dest"; then
            echo "agent-run: clone OK (${dest})" >&2
            _clone_note "$dest" ok ""
            name_run_branch "$dest"
        else
            echo "agent-run: clone FAILED for ${dest} — the egress policy or credential broker may have blocked it (a governance signal); continuing" >&2
            _clone_note "$dest" failed clone_failed
            ado_lane_hint "${slug:-$url}" "$url"
        fi
        return 0
    fi
    # A branch/tag clones shallow directly. `--branch` cannot take an arbitrary
    # commit sha, so that case (and any other failure of the direct attempt)
    # falls back to a shallow fetch of the exact ref + checkout FETCH_HEAD —
    # GitHub and the git-broker both support fetching by full sha.
    if git clone --depth 1 --branch "$ref" -- "$url" "$dest" 2>/dev/null; then
        echo "agent-run: clone OK (${dest} @ ${ref})" >&2
        _clone_note "$dest" ok ""
        name_run_branch "$dest"
        return 0
    fi
    # dest was empty or absent above, so what is in it now is the failed
    # attempt's own; empty it for the fallback, never the folder itself, which
    # may be a mount point.
    find "$dest" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} + 2>/dev/null || true
    if git clone --no-checkout --depth 1 -- "$url" "$dest" 2>/dev/null \
        && git -C "$dest" fetch --depth 1 origin "$ref" \
        && git -C "$dest" checkout FETCH_HEAD; then
        echo "agent-run: clone OK (${dest} @ ${ref}, via fetch)" >&2
        _clone_note "$dest" ok ""
        name_run_branch "$dest"
    else
        # Leave dest as the attempt found it (empty): a bare .git left here would read as a
        # populated checkout to the next start, which then never retries.
        find "$dest" -mindepth 1 -maxdepth 1 -exec rm -rf -- {} + 2>/dev/null || true
        echo "agent-run: clone FAILED for ${dest} @ ${ref} — the ref may not exist, or the egress policy/credential broker may have blocked it (a governance signal); continuing" >&2
        _clone_note "$dest" failed ref_failed
        ado_lane_hint "${slug:-$url}" "$url"
    fi
}

# repo_record_fields <record> <url> <dest> <slug> <ref> — splits one tab-separated
# WARDYN_REPOS record into the four named variables, keeping EMPTY fields. `read`
# with a tab IFS treats tab as whitespace, so consecutive tabs collapse and every
# field after an empty one moves up a place (an empty slug let the ref take its
# slot, and the legacy "\t\t<slug>" record read as a url). Tabs are swapped for a
# non-whitespace delimiter first, which `read` splits on exactly. A short record
# (no ref, from an older control plane) leaves the missing fields empty.
repo_record_fields() {
    IFS=$'\x1f' read -r "${@:2}" <<< "${1//$'\t'/$'\x1f'}" || :
}

# dispatch_repo_clones — runs clone_one over WARDYN_REPOS (preferred) or falls
# back to the legacy single WARDYN_REPO_URL. Reads/writes the caller's
# `workdir` global (must be set before calling); MUST be called directly (not
# in a subshell/function-with-local-workdir) if the caller wants `workdir`
# itself to reflect any legacy single-repo naming — it does not mutate
# `workdir` itself, only uses it to compute clone destinations.
dispatch_repo_clones() {
    local rec r_url r_dest r_slug r_ref
    _clone_results=()
    _clone_state_write false
    if [[ -n "${WARDYN_REPOS:-}" ]]; then
        while IFS= read -r rec; do
            repo_record_fields "$rec" r_url r_dest r_slug r_ref
            [[ -n "$r_url" ]] || continue
            clone_one "$r_url" "$r_dest" "$r_slug" "$r_ref"
        done <<< "$WARDYN_REPOS"
    elif [[ -n "${WARDYN_REPO_URL:-}" ]]; then
        # Legacy single-repo fallback (one release; superseded by WARDYN_REPOS).
        local existing reponame
        existing="$(find "$workdir" -maxdepth 2 -mindepth 1 -type d -name ".git" \
                     2>/dev/null | head -1 || true)"
        if [[ -z "$existing" ]]; then
            reponame="${WARDYN_REPO_URL##*/}"
            reponame="${reponame%.git}"
            [[ -z "$reponame" ]] && reponame="repo"
            clone_one "$WARDYN_REPO_URL" "${workdir}/${reponame}" "${WARDYN_REPO_SLUG:-}"
        fi
    fi
    _clone_state_write true
}

# resolve_workdir — the ONE place a start path's working directory is chosen.
# WARDYN_START_FOLDER is the run's starting folder, resolved by the server:
#   - "image_default": keep the caller's `workdir`, the image's own directory,
#     even after a clone;
#   - an absolute path: that folder inside one attachment. It must exist and be
#     reached through no symlink (its real path is itself), so a link inside a
#     repo cannot move the start out of its mount; otherwise the start fails
#     rather than landing somewhere else;
#   - unset: prefer a cloned/discovered repo workspace if one exists below
#     `workdir`, else leave it as-is. Matches both a repo cloned into
#     workdir/<reponame> (its .git is one level down) and a pre-populated
#     workdir that is itself a repo (.git directly under it).
# MUST be called directly (not in a subshell) so the `workdir` reassignment
# survives for the caller.
resolve_workdir() {
    case "${WARDYN_START_FOLDER:-}" in
        "") ;;
        image_default) return 0 ;;
        /*)
            local real
            real="$(cd -P -- "$WARDYN_START_FOLDER" 2>/dev/null && pwd -P || true)"
            if [[ "$real" != "$WARDYN_START_FOLDER" ]]; then
                echo "agent-run: the starting folder $WARDYN_START_FOLDER is missing or not a plain folder; not starting elsewhere" >&2
                return 1
            fi
            workdir="$real"
            git config --global --add safe.directory "$real" 2>/dev/null || true
            return 0 ;;
        *)
            echo "agent-run: WARDYN_START_FOLDER must be image_default or an absolute path" >&2
            return 1 ;;
    esac
    if [[ -d "$workdir" ]]; then
        local repo
        repo="$(find "$workdir" -maxdepth 2 -mindepth 1 -type d -name ".git" \
                 -exec dirname {} \; 2>/dev/null | head -1 || true)"
        if [[ -n "$repo" ]]; then
            workdir="$repo"
            # A bind-mounted workspace is owned by the HOST user, whose uid rarely
            # matches the sandbox agent's — and some runtimes squash the owner
            # outright. git then refuses every command with "detected dubious
            # ownership", which reads like a Wardyn bug rather than a uid mismatch.
            # The repo is operator-onboarded and already mounted, so trusting it
            # grants nothing new.
            git config --global --add safe.directory "$repo" 2>/dev/null || true
        fi
    fi
}

# repo_scan_ok — for the scan-only lane ONLY: false when a repo clone was
# requested (WARDYN_REPOS / WARDYN_REPO_URL) but no .git shows up under
# `workdir` after dispatch_repo_clones + resolve_workdir — i.e. the clone
# FAILED (egress policy or credential broker blocked it; clone_one already
# logged and continued rather than aborting the run). Without this check a
# scan-only run silently scans the empty ~/work dir and uploads a
# high-confidence EMPTY profile: false green on a stock no-GitHub-App
# install. A dir-kind scan (no repo requested) has no repo to fail cloning,
# so it always passes here. Call ONLY from the WARDYN_SCAN_ONLY branch — an
# agent/exec run tolerates a missing repo by design.
repo_scan_ok() {
    [[ -z "${WARDYN_REPOS:-}" && -z "${WARDYN_REPO_URL:-}" ]] && return 0
    [[ -d "$workdir" ]] || return 1
    find "$workdir" -maxdepth 2 -mindepth 1 -type d -name ".git" 2>/dev/null | grep . >/dev/null
}

# ── Agent config from drives ─────────────────────────────────────────────────
# WARDYN_AGENT_CONFIG_DIRS (internal/api/run_agent_config.go) names the drives this run takes agent config
# from. wardyn-agent-config (cmd/wardyn-agent-config, internal/agentconfig) installs their skills, agents,
# commands and memory files under what the image and the repository provide, says on stderr what it took and
# skipped, and writes ~/.wardyn/agent-config.json for the server. The macOS guest runs the same installer in
# process. Call after resolve_workdir; it never fails the run.
layer_agent_config() {
    [[ -n "${WARDYN_AGENT_CONFIG_DIRS:-}" ]] || return 0
    # Several agents in one run (agent-run-set --tasks) share the home and the supervisor's fresh marks folder.
    # The first to run the installer marks it there (.agent-config) as soon as the installer returns, before
    # the rest of its prep, so a later agent leaves the drives' config even when the first exited before its
    # prep mark: the start's one state file says what was installed, not what a second pass found in place.
    local mark=""
    [[ -z "${WARDYN_TASK_PREPPED:-}" ]] || mark="${WARDYN_TASK_PREPPED%/*}/.agent-config"
    if [[ -n "$mark" && -e "$mark" ]]; then
        echo "agent-run: agent config: an earlier agent of this run took the drives' config" >&2
        return 0
    fi
    if ! command -v wardyn-agent-config >/dev/null 2>&1; then
        echo "agent-run: agent config: this image has no wardyn-agent-config, so nothing is taken from the drives" >&2
        return 0
    fi
    wardyn-agent-config "${workdir:-$HOME/work}" || true
    [[ -z "$mark" ]] || : >"$mark" || true
}

# ── service supervisor (WARDYN_SERVICE=1) ─────────────────────────────────────
# A service run keeps its command up inside the ONE agent exec: on k8s that exec
# is an add-only ephemeral container, so the control plane cannot restart it,
# and neither docker's nor the pod's restart policy reaches an exec. wardynd
# reads the state file below over the exec channel it already has and mirrors it
# onto the run, so the file is a contract. v1:
#   {"v":1,"health":"starting|healthy|unhealthy","reason":"|restarting|probe_failing",
#    "restarts":<int>,"last_exit_code":<int>|null}
# WARDYN_SERVICE_STATE_FILE is the test's seam only: the control plane never sets
# it, and a run's own env cannot carry a WARDYN_ name.
_svc_pid="" _svc_health="" _svc_reason="" _svc_restarts=0 _svc_exit=null

# service_state — rewrite the state file atomically (tmp + mv), so a reader
# never sees half of one.
service_state() {
    local f="${WARDYN_SERVICE_STATE_FILE:-/home/agent/.wardyn/service.json}"
    mkdir -p "${f%/*}"
    printf '{"v":1,"health":"%s","reason":"%s","restarts":%d,"last_exit_code":%s}\n' \
        "$_svc_health" "$_svc_reason" "$_svc_restarts" "$_svc_exit" > "$f.tmp" &&
        mv -f "$f.tmp" "$f"
}

# service_probe <port> [path] — TCP connect to 127.0.0.1:<port>; with a path, an
# HTTP/1.0 GET on the same fd that passes on a 2xx or 3xx status line. Plain bash
# (/dev/tcp, as wait_for_proxy does), so a service image needs no curl. Its own
# bash, so fd 3 never leaks into the supervisor, under timeout: the whole probe,
# the connect included (a listener whose backlog is full never answers it), fails
# after 5 s.
service_probe() {
    # shellcheck disable=SC2016 # expanded by the inner bash
    timeout 5 bash -c '
        exec 3<>"/dev/tcp/127.0.0.1/$1" || exit 1
        [[ -n "$2" ]] || exit 0
        printf "GET %s HTTP/1.0\r\nHost: 127.0.0.1\r\n\r\n" "$2" >&3 || exit 1
        read -r line <&3 || exit 1
        [[ "$line" =~ ^HTTP/1\.[0-9]\ [23][0-9][0-9] ]]
    ' _ "$1" "${2:-}" 2>/dev/null
}

# service_kill_group — TERM the command's whole process group, KILL what is
# left after 10 s, and record the command's exit code.
service_kill_group() {
    local i
    [[ -n "$_svc_pid" ]] || return 0
    kill -TERM -- "-$_svc_pid" 2>/dev/null
    for ((i = 0; i < 50; i++)); do
        kill -0 -- "-$_svc_pid" 2>/dev/null || break
        sleep 0.2
    done
    kill -KILL -- "-$_svc_pid" 2>/dev/null
    wait "$_svc_pid"
    _svc_exit=$?
    _svc_pid=""
}

# service_stop — the TERM/INT trap. A stopped service is never restarted.
service_stop() {
    trap - TERM INT
    service_kill_group
    service_state
    exit 143
}

# run_service "<command>" — run the command as /bin/sh -c, restart it per
# WARDYN_SERVICE_RESTART (on_failure | never), and probe WARDYN_SERVICE_PORT
# when health is set (WARDYN_SERVICE_HEALTH_INTERVAL, _THRESHOLD, optional _PATH).
# Returns the code the run ends with: 0 when the command exits 0 on its own, the
# command's code under restart=never. on_failure never gives up (the run's end
# and walls bound it); its backoff is 1, 2, 4 … 300 s and resets after 600 s up.
# Every wait is `sleep & wait`, so a stop lands at once.
run_service() {
    # agent-run runs under -e, and a failing command is this loop's normal case.
    set +e
    local cmd="$1" restart="${WARDYN_SERVICE_RESTART:-on_failure}" port="${WARDYN_SERVICE_PORT:-}"
    local path="${WARDYN_SERVICE_HEALTH_PATH:-}" interval="${WARDYN_SERVICE_HEALTH_INTERVAL:-}"
    local threshold="${WARDYN_SERVICE_HEALTH_THRESHOLD:-3}" backoff=1 started fails tick killed
    [[ -n "$port" ]] || interval=""
    _svc_health=starting _svc_reason="" _svc_restarts=0 _svc_exit=null
    trap service_stop TERM INT
    while :; do
        # -m only around the launch, so the command leads its own process group
        # (one kill reaches its children); left on, bash prints a line per job.
        set -m
        /bin/sh -c "$cmd" &
        _svc_pid=$!
        set +m
        # A relaunch with a check starts as the first launch does, until its first passing probe.
        if [[ -z "$interval" ]]; then _svc_health=healthy _svc_reason=""; else _svc_health=starting _svc_reason=""; fi
        service_state
        started=$SECONDS fails=0 tick=0 killed=0
        while kill -0 "$_svc_pid" 2>/dev/null; do
            sleep 1 & wait $!
            if [[ -z "$interval" ]] || (( ++tick < interval )); then continue; fi
            tick=0
            kill -0 "$_svc_pid" 2>/dev/null || break
            if service_probe "$port" "$path"; then
                fails=0
                if [[ "$_svc_health" != healthy ]]; then _svc_health=healthy _svc_reason=""; service_state; fi
            elif (( ++fails >= threshold )) && [[ "$_svc_reason" != probe_failing ]]; then
                _svc_health=unhealthy _svc_reason=probe_failing
                service_state
                echo "agent-run: service failed $fails health checks in a row" >&2
                # Liveness: the group's exit takes the restart path below.
                if [[ "$restart" != never ]]; then service_kill_group; killed=1; fi
            fi
        done
        # The command is gone, but a child it left in its group may not be: kill
        # the group before a restart or the return. wait still yields the
        # command's own exit code.
        service_kill_group
        if (( _svc_exit == 0 && ! killed )); then service_state; return 0; fi
        if [[ "$restart" == never ]]; then
            _svc_health=unhealthy _svc_reason=""
            service_state
            return "$_svc_exit"
        fi
        if (( SECONDS - started >= 600 )); then backoff=1; fi
        _svc_restarts=$((_svc_restarts + 1)) _svc_health=unhealthy _svc_reason=restarting
        service_state
        echo "agent-run: service exited $_svc_exit; restart $_svc_restarts in ${backoff}s" >&2
        sleep "$backoff" & wait $!
        backoff=$((backoff * 2 > 300 ? 300 : backoff * 2))
    done
}

# maybe_exec_task_mode "<task>" — exec task mode (BYOA/CI lane): when the
# control plane set WARDYN_TASK_MODE=exec, run the task as a plain shell
# command INSTEAD of the agent harness and never return. No-op otherwise.
# This only chooses WHAT gets exec'd, and it deliberately skips the LLM auth
# wiring (a plain command needs no model). A harness image's agent-run does its
# full prep (MITM CA, clone, brokered creds, recording) before this call; the
# base image's stub does the workspace prep only when the run clones a repository or names a starting folder.
# The command's exit code propagates to the caller (0 -> COMPLETED, else FAILED).
# A service (WARDYN_SERVICE=1) runs under run_service instead and exits with the
# code it returns.
maybe_exec_task_mode() {
    # Several agents in one run (agent-run-set --tasks): this launcher's shared prep
    # is done, so the next agent's may start.
    if [[ -n "${WARDYN_TASK_PREPPED:-}" ]]; then
        : > "$WARDYN_TASK_PREPPED"
        unset WARDYN_TASK_PREPPED
    fi
    if [[ "${WARDYN_TASK_MODE:-}" == "exec" ]]; then
        echo "agent-run: exec task mode — running task as a shell command (no agent harness)" >&2
        # Plain `-c`, NOT `-l`: this process already has the env it needs (it
        # survives `sh -c` fine), and a login shell sources /etc/profile,
        # which reassembles PATH from scratch — destroying every BYOI/
        # devcontainer image's own Dockerfile ENV PATH toolchain.
        # Dispatch sets WARDYN_SERVICE on every run, 0 for one that is no service, so an
        # image's own ENV never makes a plain command a service.
        if [[ "${WARDYN_SERVICE:-}" == "1" ]]; then
            run_service "$1"
            exit $?
        fi
        exec /bin/sh -c "$1"
    fi
}

# ── the `wardyn` tmux session, created ONCE, here ────────────────────────────
# start_wardyn_session <pane-cmd> — create the persistent `wardyn` session
# running <pane-cmd>, or take over the one an attach already made.
#
# ONE COPY, because this is one race and three images meet it. Both drivers
# attach with `tmux new-session -A -s wardyn bash` (attach-OR-create, same uid —
# attachShell in internal/runner/docker/session.go and its k8s sibling) the
# INSTANT the container runs, and the console opens the run seconds later, while
# the shared prep is a measured ~18 s. So:
#
#   - the session is created BEFORE prep, or an early attach wins the name and
#     `new-session` fails as `duplicate session: wardyn` — the pane's whole job
#     silently dropped, with only a warning on a stderr nobody reads;
#   - and for the attach that beats even that, the belt: respawn THAT session's
#     pane on our command instead. `-k` kills the bare `bash` the attach created;
#     the human's client stays attached and watches the real thing start.
#
# Three copies of this is how it drifted: claude-code handed state to the respawn
# path via `set-environment` and aws-sso did not, and codex-cli had neither the
# respawn nor the ordering — the SAME race the other two had already fixed, in an
# image that IS published.
#
# WARDYN_IDLE_PID is exported for the pane's own liveness-bounded wait (see
# boot_seed_wait_for_prep). The tmux server inherits it on the create path; on the
# respawn path the server is the ATTACH's, so it is handed over explicitly —
# best-effort, since the pane falls back to pid 1, which is this same process on
# both runners.
#
# CONTRACT: callers check for tmux themselves (what a missing tmux costs differs
# per image, and so does what they say about it), and callers own their own
# markers. Returns 0 with WARDYN_SESSION_START set to `created` or `respawned`;
# returns 1 when tmux refused BOTH, which is the caller's signal to undo whatever
# it wrote in anticipation of a pane that does not exist.
start_wardyn_session() {
    WARDYN_SESSION_START=""
    export WARDYN_IDLE_PID=$$
    if LANG=C.UTF-8 tmux new-session -d -s wardyn "$1"; then
        WARDYN_SESSION_START="created"
        return 0
    fi
    tmux set-environment -t wardyn WARDYN_IDLE_PID "$$" 2>/dev/null || true
    if tmux respawn-pane -k -t wardyn "$1"; then
        WARDYN_SESSION_START="respawned"
        return 0
    fi
    return 1
}

# ── revive: a container started again after a reboot ─────────────────────────
# booted_before — true when this container's `agent-run --idle` has run before:
# the control plane revived a run lost to a reboot (long-holds design rev 4, §4
# row 3), `docker start` re-ran the container's main process, and the writable
# layer still holds the marker the first boot wrote. The first boot writes it
# and answers false. Images call it at the top of --idle and, on true, take
# their --revive branch instead: the same prep over the kept files, but the
# run's seed is NEVER started again (it already ran; a revive continues or
# starts fresh, it does not replay the operator's first prompt or startup
# command). An image built before this function re-runs --idle as it was and
# re-seeds; that is the documented ceiling for pre-revive images.
booted_before() {
    local m="${HOME:-/home/agent}/.wardyn/booted"
    [[ -e "$m" ]] && return 0
    mkdir -p "${m%/*}" 2>/dev/null || true
    : > "$m" 2>/dev/null || true
    return 1
}

# revive_markers — reset what the last boot left that would lie to this one:
# prep-done, so attach-bashrc.sh and a revive pane wait for THIS boot's prep
# (the clone skips a repo already there, but the CA, the git-helper secret and
# the broker rewrites are redone), and agent-started, so a harness the image
# does not continue is started fresh by attach-bashrc.sh on the first attach.
# An image that does continue its harness writes agent-started back itself.
revive_markers() {
    rm -f "${HOME:-/home/agent}/.wardyn/prep-done" "${HOME:-/home/agent}/.wardyn/agent-started"
    # The clones run again too: the first start's final outcome is replaced by the in-progress marker at once (#3159).
    _clone_results=(); _clone_state_write false
}

# harness_dir — this run's harness directory on the work drive,
# ~/work/.wardyn/harness/run-<WARDYN_RUN_ID> (run-local for a hand-run
# container). Each run keeps its own, so a work drive reused by a later run
# never resumes an earlier run's conversation, and a move, which keeps the run
# id, finds its own.
harness_dir() {
    local id="${WARDYN_RUN_ID:-}"
    [[ "$id" =~ ^[0-9a-fA-F-]{36}$ ]] || id="local"
    printf '%s\n' "$HOME/work/.wardyn/harness/run-$id"
}

# HARNESS_ID_RE is the conversation id shape both harnesses use, a UUID: it
# starts with a hex digit, so an id never reads as an option to the CLI.
HARNESS_ID_RE='^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'

# harness_plain_dirs PATH... — refuse a planted path (a symlink, or a
# non-directory where a directory belongs) with one line.
harness_plain_dirs() {
    local p
    for p in "$@"; do
        if [[ -L "$p" || ( -e "$p" && ! -d "$p" ) ]]; then
            echo "agent-run: not using the harness state: $p is not a plain directory" >&2
            return 1
        fi
    done
}

# link_harness_state <agent> — keep the harness's conversation transcripts on the
# run's work drive, so a stopped pause, a revive or a move carries the
# conversation: Claude Code's projects/ and Codex's sessions/ become symlinks into
# this run's harness_dir. Only the transcripts move: the rest of the config
# directory, where an in-sandbox login keeps its credential, stays where it is.
# Runs after prepare_claude_config_dir and materialize_managed_claude_config
# (whose copy could otherwise meet the link), on boot and on revive.
link_harness_state() {
    local src dst hd
    hd="$(harness_dir)"
    case "${1:-}" in
        claude-code) src="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects"; dst="$hd/claude/projects" ;;
        codex-cli) src="${CODEX_HOME:-$HOME/.codex}/sessions"; dst="$hd/codex/sessions" ;;
        *) return 0 ;;
    esac
    harness_plain_dirs "$HOME/work/.wardyn" "$HOME/work/.wardyn/harness" "$hd" "${dst%/*}" "$dst" || return 1
    mkdir -p "$dst" || return 1
    if [[ -d "$src" && ! -L "$src" ]]; then
        cp -a "$src/." "$dst/" && rm -rf "$src" || return 1
    fi
    if [[ ! -L "$src" ]]; then
        mkdir -p "${src%/*}" && ln -s "$dst" "$src"
    fi
}

# harness_session_record <agent> — write this run's session.json (mode 0600)
# naming the harness's newest conversation among this run's own transcripts, the
# directory it was started in and the run, and print it:
# {"harness","run_id","conversation_id","project_path"}, or one with an empty
# conversation_id when the run has no transcript. The record is written to a
# temp file and renamed over the old one; it is printed only once the rename
# landed, and a failure prints nothing and returns 1. Ids and a path, never a
# credential.
harness_session_record() {
    local h="${1:-}" hd f="" id="" pp line tmp run
    hd="$(harness_dir)"; run="${hd##*/run-}"
    case "$h" in
        claude-code) f="$(ls -t "$hd"/claude/projects/*/*.jsonl 2>/dev/null | head -n 1)"; id="${f##*/}"; id="${id%.jsonl}" ;;
        codex-cli) f="$(ls -t "$hd"/codex/sessions/*/*/*/rollout-*.jsonl 2>/dev/null | head -n 1)"
            id="$(printf '%s' "${f##*/}" | grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\.jsonl$' || true)"; id="${id%.jsonl}" ;;
        *) return 0 ;;
    esac
    [[ "$id" =~ $HARNESS_ID_RE ]] || id=""
    harness_plain_dirs "$HOME/work/.wardyn" "$HOME/work/.wardyn/harness" "$hd" || return 1
    if [[ -z "$id" ]]; then
        line="{\"harness\":\"$h\",\"run_id\":\"$run\",\"conversation_id\":\"\"}"
    else
        pp="$(cat "$HOME/.wardyn/workdir" 2>/dev/null || true)"
        [[ -n "$pp" && "$pp" != *[[:cntrl:]]* ]] || pp="$HOME/work"
        pp="${pp//\\/\\\\}"; pp="${pp//\"/\\\"}"
        line="{\"harness\":\"$h\",\"run_id\":\"$run\",\"conversation_id\":\"$id\",\"project_path\":\"$pp\"}"
    fi
    mkdir -p "$hd" || return 1
    # The rename must land on the file itself: a directory, symlink or other non-file at session.json would take the
    # temp file inside it or follow it, so it is refused before, and the result checked after.
    if [[ -L "$hd/session.json" || ( -e "$hd/session.json" && ! -f "$hd/session.json" ) ]]; then
        echo "agent-run: could not record the harness session: session.json is not a regular file" >&2
        return 1
    fi
    tmp="$(umask 077; mktemp "$hd/.session.json.XXXXXX" 2>/dev/null)" || return 1
    if ! { printf '%s\n' "$line" > "$tmp" && chmod 600 "$tmp" && mv -f "$tmp" "$hd/session.json"; } ||
        [[ -e "$tmp" || -L "$hd/session.json" || ! -f "$hd/session.json" ]]; then
        rm -f "$tmp"
        echo "agent-run: could not record the harness session" >&2
        return 1
    fi
    printf '%s\n' "$line"
}

# harness_session_line — this run's session.json, only when it names this run.
harness_session_line() {
    local hd f line
    hd="$(harness_dir)"; f="$hd/session.json"
    [[ -f "$f" && ! -L "$f" ]] || return 0
    line="$(head -c 8192 "$f")"
    [[ "$line" == *"\"run_id\":\"${hd##*/run-}\""* ]] && printf '%s\n' "$line"
    return 0
}

# harness_session_id <agent> — the conversation id this run's record names for
# this harness, or nothing.
harness_session_id() {
    local line id
    line="$(harness_session_line)"
    [[ "$line" == *"\"harness\":\"${1:-}\""* ]] || return 0
    id="$(printf '%s' "$line" | sed -n 's/.*"conversation_id":"\([0-9a-fA-F-]*\)".*/\1/p')"
    [[ "$id" =~ $HARNESS_ID_RE ]] && printf '%s\n' "$id"
    return 0
}

# harness_session_path — the project_path this run's record names, only when it
# is a directory under ~/work reached through no symlink; Claude Code keys a
# conversation by its directory, so a moved run resumes from the same path.
harness_session_path() {
    local p q
    p="$(harness_session_line | sed -n 's/.*"project_path":"\([^"\\]*\)".*/\1/p')"
    [[ "$p" == "$HOME/work" || "$p" == "$HOME/work/"* ]] || return 0
    [[ "$p" != *"/../"* && "$p" != *"/.." && "$p" != *"/./"* && "$p" != *"/." && "$p" != *"//"* && -d "$p" ]] || return 0
    q="$p"
    while [[ "$q" != "$HOME/work" ]]; do
        [[ -L "$q" ]] && return 0
        q="${q%/*}"
    done
    printf '%s\n' "$p"
    return 0
}

# DRAFT (M2 canon pending) — the only two lines a human reads in a boot pane
# before the agent takes it over. The pane is created BEFORE the workspace prep
# it waits on, so without the first line an operator who attaches during an 18 s
# clone joins a blank pane and reads the run as broken. The second is the honest
# end of that wait: the idle process that owed us prep-done is gone, so the seed
# is about to run against whatever the workspace turned out to be.
#
# HERE, not in one image's agent-run, because both boot panes print them and two
# copies of one sentence is drift with extra steps.
BOOT_SEED_PREPARING='⏳ Preparing workspace… the agent starts here when it is ready.'
BOOT_SEED_PREP_GONE='wardyn: workspace preparation ended without finishing — starting the agent anyway; check the run for a failed clone.'

# boot_seed_wait_for_prep — hold the boot pane until --idle's prep is done.
#
# The pane opens while ~/work may still be empty and ~/.wardyn/workdir unwritten,
# because it had to be created before prep to win the session name. A seed that
# started there would run the agent against a workspace with no repo in it, which
# is the failure the boot session exists to prevent.
#
# THE BOUND IS PREP ITSELF STILL RUNNING, NOT A CLOCK. Before this pane existed
# the seed simply started after prep, however long the clone took, and a fixed cap
# would silently reintroduce exactly that bug on a big repo: at the cap the pane
# would start the agent on the operator's already-submitted prompt against a
# half-cloned tree. --idle writes prep-done LAST and UNCONDITIONALLY (even when
# the clone failed) and then idles in a TERM-aware wait loop as PID 1 (same pid),
# so "the idle process is gone" is the only honest other end, and this cannot hang.
#
# Says so BEFORE the loop, not after: a human attaching during an 18 s prep joins
# this pane, and a blank one reads as a broken run.
#
# No stdin drain, deliberately: an agent CLI discards type-ahead, so an Enter a
# human sends into this pane while it waits does not answer a prompt the agent
# raises afterwards (verified by execution). The SHELL seed form's buffered bytes
# reach its own `exec bash` — the operator's own typing in their own sandbox,
# exactly as before this pane existed.
boot_seed_wait_for_prep() {
    printf '%s\n' "$BOOT_SEED_PREPARING" >&2
    # PID 1 is the fallback because it IS `agent-run --idle` on both runners (the
    # driver launches it as the container's whole main process, and it then idles
    # in a TERM-aware wait loop as PID 1, same pid); WARDYN_IDLE_PID is the exact one
    # start_wardyn_session handed over.
    local idle_pid="${WARDYN_IDLE_PID:-1}"
    while [[ ! -f "$HOME/.wardyn/prep-done" ]] && kill -0 "$idle_pid" 2>/dev/null; do sleep 0.2 2>/dev/null || sleep 1; done
    [[ -f "$HOME/.wardyn/prep-done" ]] || printf '%s\n' "$BOOT_SEED_PREP_GONE" >&2
    boot_seed_wait_for_release
}

# A held boot seed. While WARDYN_START_AFTER_READBACK is on, the server sends an
# interactive run's seed as WARDYN_HELD_SEED, not WARDYN_INTERACTIVE_SEED, so an
# image from before the hold starts nothing at boot. held_seed_adopt makes it this
# image's seed. Each agent-run calls it on the line after sourcing this file, and
# the server checks for that exact line before it releases the seed.
BOOT_SEED_HELD='Waiting for the network policy to be confirmed; the agent starts here then.'
BOOT_SEED_HOLD_GONE='wardyn: the network policy was not confirmed before the sandbox stopped, so the agent was not started.'

held_seed_adopt() {
    if [[ -n "${WARDYN_HELD_SEED:-}" && -z "${WARDYN_INTERACTIVE_SEED:-}" ]]; then
        export WARDYN_INTERACTIVE_SEED="$WARDYN_HELD_SEED"
    fi
}

# boot_seed_wait_for_release: hold a held seed's boot pane until the server writes
# ~/.wardyn/seed-release, after the run's proxy confirmed its policy. Bounded by
# the idle process, as boot_seed_wait_for_prep is. If that process ends first,
# the seed never starts: the pane drops to a shell.
boot_seed_wait_for_release() {
    [[ -n "${WARDYN_HELD_SEED:-}" ]] || return 0
    [[ -f "$HOME/.wardyn/seed-release" ]] && return 0
    printf '%s\n' "$BOOT_SEED_HELD" >&2
    local idle_pid="${WARDYN_IDLE_PID:-1}"
    while [[ ! -f "$HOME/.wardyn/seed-release" ]] && kill -0 "$idle_pid" 2>/dev/null; do sleep 0.2 2>/dev/null || sleep 1; done
    [[ -f "$HOME/.wardyn/seed-release" ]] && return 0
    printf '%s\n' "$BOOT_SEED_HOLD_GONE" >&2
    exec bash
}

# recover_git_helper_secret — the OTHER cost of creating the session first.
#
# The tmux SERVER inherited --idle's env from BEFORE prep, and
# provision_git_helper_secret exports WARDYN_GIT_HELPER_SECRET DURING it — so a
# boot pane no longer receives it by inheritance the way it did when the session
# was created last. Without it the credential helper REFUSES to mint (the secret
# file exists, so it does not fall open) and a seeded agent's git silently loses
# brokered auth. Re-read it from the 0400 file prep wrote: the same file the
# helper checks the presented secret against, readable by this uid by design.
# `tmux set-environment` cannot do this job — it reaches NEW panes, and this pane
# is already running.
recover_git_helper_secret() {
    if [[ -z "${WARDYN_GIT_HELPER_SECRET:-}" && -r "$HOME/.wardyn/git-helper.secret" ]]; then
        WARDYN_GIT_HELPER_SECRET="$(cat "$HOME/.wardyn/git-helper.secret")"
        export WARDYN_GIT_HELPER_SECRET
    fi
}

# ── boot-seed session recording wrap ─────────────────────────────────────────
# boot_seed_rec_wrap fills the global WARDYN_REC_WRAP array with the wardyn-rec
# prefix a boot-seed pane runs its seed under, or leaves it EMPTY when this
# sandbox has no recording configured.  Callers always expand
# "${WARDYN_REC_WRAP[@]}" ahead of the real argv, so the empty case simply runs
# the seed bare.  Shared because both agent images' --boot-seed branches need
# byte-identical behaviour here; a drifting copy is how one of them would start
# silently eating seeds.
#
# Two guards, both load-bearing:
#
#  1. IS RECORDING CONFIGURED?  WARDYN_RECORDING=1, stamped into the container
#     env by the docker driver when its Config.Record is on — env because it is
#     race-free.  The earlier signal ("the one-shot root exec's /var/log/wardyn
#     dir exists") LOST a race on this very path: that exec lands after
#     container start, and an ephemeral workspace's --idle prep reaches this
#     helper first, so the wrap silently sat out a recorded deployment's boot
#     seed.  k8s sets no such flag (its driver has no Record config) and an
#     older driver predates it — both degrade the same way: the seed runs
#     unrecorded rather than not at all.
#
#  2. A CAST DIR THE AGENT CAN ACTUALLY WRITE.  wardyn-rec hard-errors BEFORE
#     running its argv if it cannot create -cast-dir, and /var/log/wardyn is only
#     agent-writable in case (1) above.  So we pin ~/.wardyn/cast — agent-owned by
#     construction — and never inherit wardyn-rec's default.  In a DETACHED tmux
#     pane that failure would be invisible: the seed would simply never run.
#
# Delivery is the brokered upload through wardyn-proxy (the run token is injected
# proxy-side, masking happens control-plane-side), never the unmasked shared
# mount.  It lands under the bare-runID cast key; per-attach recordings use
# composite runID:sessionID keys, so the boot cast collides with nothing.  The
# cast uploads in parts while the seed runs (every 24 h or 32 MiB, wardyn-rec's
# tail upload) and the rest when it exits — a force-killed session loses only
# the span since the last part, the same window an autonomous run already has,
# and the attached span is covered again by the per-attach-session recorder.
boot_seed_rec_wrap() {
    WARDYN_REC_WRAP=()
    [[ "${WARDYN_RECORDING:-}" == "1" ]] || return 0
    [[ -n "${WARDYN_RUN_ID:-}" ]] || return 0
    command -v wardyn-rec >/dev/null 2>&1 || return 0
    local cast="${HOME}/.wardyn/cast"
    mkdir -p "$cast" 2>/dev/null || return 0
    WARDYN_REC_WRAP=(wardyn-rec \
        -cast-dir "$cast" \
        -upload-url "${WARDYN_PROXY_URL:-http://wardyn-proxy:3128}/wardyn/v1/recordings/${WARDYN_RUN_ID}" \
        -run "$WARDYN_RUN_ID" --)
}

# ── selftest blocks ───────────────────────────────────────────────────────────
# selftest_check_bins <image-bin>... — the required-binary loop every image's
# --selftest runs, with <image-bin>... the image's own tools (claude / codex /
# aws + wardyn-aws-sso). RETURNS nonzero when a REQUIRED binary is missing;
# callers write `selftest_check_bins claude || ok=0`, keeping the PASS/FAIL
# decision with them.
#
# exec task mode (BYOA/CI) runs the task as a plain shell command: no agent
# harness, so the image bins are informational, and git gates only when the run
# actually clones a repo. Harness mode requires them all. This relaxation is the
# documented image contract (deploy/images/README.md), which is exactly why it
# lives here — hand-copied per image, aws-sso silently shipped without it.
selftest_check_bins() {
    local rc=0 bin
    local imagebins=("$@")
    local required=(wardyn-rec wardyn-git-helper git "${imagebins[@]}")
    if [[ "${WARDYN_TASK_MODE:-}" == "exec" ]]; then
        required=(wardyn-rec wardyn-git-helper)
        [[ -n "${WARDYN_REPO_URL:-}${WARDYN_REPOS:-}" ]] && required+=(git)
        echo "  (task_mode=exec: ${imagebins[*]} optional; git required only with repo wiring)"
    fi
    for bin in wardyn-rec wardyn-git-helper git "${imagebins[@]}"; do
        if command -v "$bin" >/dev/null 2>&1; then
            echo "  FOUND   $bin ($(command -v "$bin"))"
        else
            case " ${required[*]} " in
                *" $bin "*) echo "  MISSING $bin"; rc=1 ;;
                *) echo "  ABSENT  $bin (not required for this task mode)" ;;
            esac
        fi
    done
    return $rc
}

# Shared selftest output, split in two because claude-code prints its
# anthropic-auth section between them, so the output order stays
# CA -> (anthropic auth) -> repo/git. selftest_report_mitm_ca is pure
# report-only (echo/inspect, never mutates $ok). selftest_report_repo_and_git
# is NOT — see its own doc comment.
selftest_report_mitm_ca() {
    echo "--- TLS-MITM CA trust (selftest: report only) ---"
    if [[ -n "${WARDYN_MITM_CA_PEM:-}" ]]; then
        # The same dir install_mitm_ca writes, so the report names where THIS
        # run's CA really is rather than where the default would put it.
        local dir="${WARDYN_MITM_CA_DIR:-/tmp/wardyn}"
        [[ -f "$dir/mitm-ca.pem" ]] \
            && echo "  proxy CA: INSTALLED ($dir/mitm-ca.pem)" \
            || echo "  proxy CA: DELIVERED but not yet installed (installed at idle/task start)"
        if [[ -f "$dir/ca-bundle.pem" ]]; then
            local sys_found=0
            for c in /etc/ssl/certs/ca-certificates.crt /etc/ssl/cert.pem /etc/pki/tls/certs/ca-bundle.crt; do
                [[ -f "$c" ]] && sys_found=1 && break
            done
            if [[ $sys_found -eq 1 ]]; then
                echo "  combined bundle: PRESENT ($dir/ca-bundle.pem = system roots + proxy CA)"
            else
                echo "  combined bundle: PROXY-CA-ONLY (no system CA bundle in image; non-MITM TLS hosts will not verify)"
            fi
        else
            echo "  combined bundle: not yet assembled"
        fi
    else
        echo "  proxy CA: not delivered (run did not opt into TLS-MITM)"
    fi
}

# selftest_report_repo_and_git — mostly report-only (repo wiring is always
# informational), EXCEPT the gitconfig check: RETURNS nonzero when a git grant
# is present (WARDYN_GITHUB_GRANT_ID or WARDYN_GIT_PAT_GRANTS) but the system
# gitconfig has no credential.helper wired. A BYOI-wrapped image copies the
# wardyn-git-helper binary onto PATH (finalizeImage's tools/ COPY) but never
# wires `git config --system credential.helper` — only the prebuilt
# claude-code/codex-cli images bake that RUN line in. Without it git never
# invokes the helper, so a granted run's credential brokering silently
# no-ops. Report-only would let that ship quietly; callers write
# `selftest_report_repo_and_git || ok=0` so the documented fail-closed
# contract (deploy/images/README.md §6) is actually enforced, not just echoed.
selftest_report_repo_and_git() {
    local rc=0
    echo "--- repo wiring (selftest never clones) ---"
    echo "  WARDYN_REPO_URL=${WARDYN_REPO_URL:-<unset (no repo to clone)>}"
    echo "  WARDYN_REPO_SLUG=${WARDYN_REPO_SLUG:-<unset>}"
    if [ -n "$(find "${HOME}/work" -maxdepth 2 -mindepth 1 -type d -name ".git" 2>/dev/null | head -1)" ]; then
        echo "  workspace repo: PRESENT (a .git exists under ~/work)"
    else
        echo "  workspace repo: ABSENT (would clone WARDYN_REPO_URL if set)"
    fi
    echo "--- git credential helper ---"
    echo "  WARDYN_GIT_PAT_GRANTS=${WARDYN_GIT_PAT_GRANTS:-<unset (no git_pat grants)>}"
    # Absent git is NOT a wiring failure: there is no git here to no-op, so the
    # grant is simply unusable in this image — a property of the base the user
    # brought, not a misconfiguration of ours. Reporting it as "helper not wired"
    # made every BYOI base without git (ubuntu:24.04, alpine, distroless) fail
    # closed the moment a policy declared a github_token grant, which contradicts
    # selftest_check_bins two blocks up: in exec mode it has already ruled git
    # "not required for this task mode". Two halves of one selftest disagreeing
    # is what kept `desktop-envelope` red.
    #
    # This is NOT a hole: when git absence actually matters — harness mode, or
    # exec mode with repo wiring — selftest_check_bins requires git and fails
    # there. That check owns the decision; this one must not second-guess a
    # config it cannot read.
    if ! command -v git >/dev/null 2>&1; then
        echo "  n/a (no git in this image — a git grant cannot be exercised here)"
    elif git config --system --get credential.helper >/dev/null 2>&1; then
        echo "  OK (system config, global)"
    else
        echo "  MISSING (system gitconfig not wired)"
        if [[ -n "${WARDYN_GITHUB_GRANT_ID:-}" || -n "${WARDYN_GIT_PAT_GRANTS:-}" ]]; then
            echo "  FAIL: a git grant is present but the credential helper is not wired — brokered git would silently no-op"
            rc=1
        fi
    fi
    # Caller-auth gate (selftest never provisions — that happens at task time):
    if [[ -n "${WARDYN_GITHUB_GRANT_ID:-}" || -n "${WARDYN_GIT_PAT_GRANTS:-}" ]]; then
        echo "  caller-auth gate: ACTIVE at task time (a git grant is present; agent-run will provision WARDYN_GIT_HELPER_SECRET + a 0400 secret file)"
    else
        echo "  caller-auth gate: not provisioned (no git grant; helper fails open so unmatched-host git is unaffected)"
    fi
    return $rc
}

# go_duration_to_ms converts a Go time.Duration string (h/m/s/ms components,
# e.g. "24h0m0s", "90m", "1h30m0s" — the shape WARDYN_APPROVAL_EXPIRY_AFTER
# arrives in, dispatch's mirror of the SAME ceiling the approval-expiry
# sweeper expires a PENDING approval at) to whole milliseconds on stdout.
# Unparseable input prints nothing (empty stdout) rather than failing the
# run — callers fall back to their own default; it always returns 0, so a
# bare `x=$(go_duration_to_ms ...)` is safe under set -e. RL-1: this is how
# agent-run sizes MCP_TOOL_TIMEOUT to the real ceiling.
go_duration_to_ms() {
    local d="$1" total=0 num unit chunk
    [[ -n "$d" ]] || return 0
    while [[ "$d" =~ ^([0-9]+(\.[0-9]+)?)(h|ms|m|s) ]]; do
        num="${BASH_REMATCH[1]}"
        unit="${BASH_REMATCH[3]}"
        case "$unit" in
            h) chunk=$(awk "BEGIN{printf \"%.0f\", $num*3600000}") ;;
            m) chunk=$(awk "BEGIN{printf \"%.0f\", $num*60000}") ;;
            s) chunk=$(awk "BEGIN{printf \"%.0f\", $num*1000}") ;;
            ms) chunk=$(awk "BEGIN{printf \"%.0f\", $num}") ;;
        esac
        total=$((total + chunk))
        d="${d#"${BASH_REMATCH[0]}"}"
    done
    [[ -z "$d" ]] || return 0  # trailing garbage: refuse to guess, print nothing
    if (( total > 0 )); then echo "$total"; fi
}
