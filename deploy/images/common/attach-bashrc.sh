# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Wardyn agent ~/.bashrc — sourced by the interactive `wardyn attach` shell
# (tmux→bash / bash -i), and by the fallback shell a seeded run's boot pane execs
# once its seed finishes (agent-run --boot-seed). Its ONE job: never drop the
# operator into a workspace that isn't ready yet.
#
# An interactive/record run's main process (`agent-run --idle`) clones the repo
# THEN idles, but the attach shell becomes available the instant the container is
# up — so a shell that lands mid-clone would show an empty ~/work (a confusing
# "lost clone"). agent-run --idle writes ~/.wardyn/workdir (the resolved workspace
# dir) and, LAST, touches ~/.wardyn/prep-done. Here we wait for that marker
# and cd into the prepared workspace, so the operator always lands in a ready repo.
#
# Defensive throughout: no `set -e`, every step guarded. The wait is bounded by the
# idle process (PID 1, or WARDYN_IDLE_PID) still running, NOT by a clock: a fixed cap
# would start the agent over a half-cloned tree on a big repo or a slow proxy
# (agent-run-lib.sh boot_seed_wait_for_prep). A failed clone still writes prep-done
# (agent-run continues past clone failure), so the wait ends; if the idle process is
# gone without it, say so and do not auto-start the agent. A run with no repo or start
# folder waits too when this shell is about to start the agent: the same prep writes
# the agent CLI's own setup (its onboarding state, the MITM CA, the AWS SSO profile),
# and on Kubernetes the agent container starts beside its proxy and waits for it, so a
# first attach can arrive before any of that exists. Otherwise such a run does not wait.

# Only for interactive shells (attach); skip scripts/non-interactive execs.
case $- in *i*) ;; *) return 2>/dev/null || true ;; esac

_prep_gone=
_ws=
if [ -n "${WARDYN_REPOS:-}${WARDYN_REPO_URL:-}${WARDYN_START_FOLDER:-}" ] || [ -f "$HOME/.wardyn/workdir" ]; then _ws=1; fi
if [ -n "$_ws" ] || { [ "${WARDYN_INTERACTIVE_START:-}" = "agent" ] && [ ! -e "$HOME/.wardyn/agent-started" ]; }; then
  if [ ! -f "$HOME/.wardyn/prep-done" ]; then
    if [ -n "$_ws" ]; then
      printf '\033[36m⏳ Preparing workspace (cloning the repo)… one moment.\033[0m\n'
    else
      printf '\033[36m⏳ Preparing the sandbox for the agent… one moment.\033[0m\n'
    fi
    while [ ! -f "$HOME/.wardyn/prep-done" ] && kill -0 "${WARDYN_IDLE_PID:-1}" 2>/dev/null; do sleep 0.2 2>/dev/null || sleep 1; done
    [ -f "$HOME/.wardyn/prep-done" ] || {
      _prep_gone=1
      if [ -n "$_ws" ]; then
        printf '\033[33mwardyn: workspace preparation ended without finishing; not starting the agent. Check the run for a failed clone.\033[0m\n'
      else
        printf '\033[33mwardyn: workspace preparation ended without finishing; not starting the agent.\033[0m\n'
      fi
    }
  fi
  _wd="$(cat "$HOME/.wardyn/workdir" 2>/dev/null)"
  if [ -n "$_wd" ] && [ -d "$_wd" ]; then
    [ "$PWD" = "$_wd" ] || cd "$_wd" 2>/dev/null
    printf '\033[32m✓ workspace ready:\033[0m %s\n' "$_wd"
  fi
  unset _wd
fi
unset _ws

# Java trust store (javatrust.ShExport, the same text runner.ExecJavaTrust and install_mitm_ca carry): once this
# start's build reports ok, add -Djavax.net.ssl.trustStore and the run's proxy properties to JAVA_TOOL_OPTIONS, so a
# JVM started from this shell, or by the CLI it starts, trusts this run's CA and uses its proxy. It waits at most 15 s
# for the idle entrypoint's build.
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
      if { [ -L /tmp/wardyn-java ] || [ -e /tmp/wardyn-java ]; } && ! wardyn_jok /tmp/wardyn-java; then break; fi
      case "`wardyn_jrd /tmp/wardyn-java/state`" in
      "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) break;;
      esac
      if sleep 0.2 2>/dev/null; then wardyn_jw=`expr "$wardyn_jw" + 1`; else sleep 1; wardyn_jw=`expr "$wardyn_jw" + 5`; fi
    done
    wardyn_js=""
    if wardyn_jok /tmp/wardyn-java && [ ! -L /tmp/wardyn-java/state ] && [ ! -L /tmp/wardyn-java/truststore.p12 ]; then
      wardyn_js="`wardyn_jrd /tmp/wardyn-java/state`"
    elif [ -L /tmp/wardyn-java ] || [ -e /tmp/wardyn-java ]; then wardyn_jb=""
    fi
    case "$wardyn_js" in
    "ok $wardyn_jid $WARDYN_MITM_CA_P12")
      if [ -f /tmp/wardyn-java/truststore.p12 ] && [ ! -L /tmp/wardyn-java/truststore.p12 ] && [ -r /tmp/wardyn-java/truststore.p12 ]; then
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
          *) wardyn_jx=" -Dhttp.proxyHost=$wardyn_jh -Dhttp.proxyPort=$wardyn_jq -Dhttps.proxyHost=$wardyn_jh -Dhttps.proxyPort=$wardyn_jq -Dhttp.nonProxyHosts=localhost|127.0.0.1|::1|wardyn-proxy";;
          esac;;
        esac
        JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-Djavax.net.ssl.trustStore=/tmp/wardyn-java/truststore.p12$wardyn_jx"; export JAVA_TOOL_OPTIONS
      elif [ -n "$wardyn_jb" ]; then
        echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2
      fi;;
    "ok $wardyn_jid "*|"failed $wardyn_jid "*|"none $wardyn_jid "*) ;;
    *) if [ -n "$wardyn_jb" ]; then echo "wardyn: the Java trust store was not ready; JVM clients in this command trust only the JDK's own roots" >&2; fi;;
    esac;;
  esac
fi
unset -f wardyn_jok wardyn_jrd wardyn_jrem 2>/dev/null
unset wid wardyn_jid wardyn_jw wardyn_jb wardyn_ar wardyn_js wardyn_jt0

# Per-image attach hint, when the image ships one. An image whose box is not a
# coding agent has something to say that no generic shell greeting can (the
# aws-sso login image ships the chained login command here); every other image
# has no such file and this line is a no-op.
[ -r /usr/local/lib/wardyn-attach-hint.sh ] && . /usr/local/lib/wardyn-attach-hint.sh

# Egress-refusal hint: a blocked request returns 403 with an X-Wardyn-Egress
# response header — "approval-pending" means retry once a human approves,
# "denied" means permanently blocked. `curl -sD- URL` shows it.
printf '\033[90mℹ egress 403? check the X-Wardyn-Egress header (approval-pending = retry after approval; denied = blocked).\033[0m\n'

# WARDYN_INTERACTIVE_START=agent (CreateRunRequest.interactive_start): the
# operator asked to land IN the agent CLI rather than at a bare prompt. Placed
# after the cd above so the agent starts in the prepared workspace, not $HOME.
#
# RUN it, never exec — quitting the agent drops back to this shell in the same
# workspace instead of ending the attach session.
#
# The marker makes this a FIRST-SHELL affordance rather than a per-shell one: a
# new tmux window/pane and a second (SSH) attach each get a plain shell. Note
# the common case needs no marker at all — the attach chain is `tmux
# new-session -A -s wardyn`, so a second attach REJOINS the first session and
# never sources this file again; the marker covers the shells tmux spawns
# itself.
#
# The command is still resolved from a fixed list against PATH, never from the
# request: a one-CLI image ships exactly one of these, the harnesses image two
# (WARDYN_START_HARNESS picks between them), so no client-supplied text is parsed
# by THIS file.
#
# What this comment used to promise, and no longer can: that no client text
# reached a shell in this container AT ALL. A run may now carry a SEED (its task
# text, per interactive_start) — an initial prompt for the agent, or a startup
# command. That path deliberately does not run here: `agent-run --idle` starts it
# at boot inside the `wardyn` tmux session and pre-writes the agent-started
# marker, so the guard below skips and the human's attach JOINS that live session
# rather than launching a second agent over it.
#
# The seed stays bounded on the far side of that door: it reaches only the run
# creator's own sandbox, as the agent user, inside the same confinement and
# default-deny egress envelope; it rides the env (WARDYN_INTERACTIVE_SEED), never
# a command string; the agent form is a single quoted argv with no shell parse;
# the shell form is a deliberate parse of the operator's own startup command,
# granting nothing they don't already have the moment they attach and type; and
# server-launched reserved tasks are excluded control-plane-side. The full
# invariant lives at the --boot-seed branch in each image's agent-run.
if [ "${WARDYN_INTERACTIVE_START:-}" = "agent" ] && [ -z "$_prep_gone" ]; then
  mkdir -p "$HOME/.wardyn" 2>/dev/null
  # Two panes opened while the sandbox was still preparing can reach this line together, so the marker
  # is created exclusively (noclobber, in a subshell so it never reaches the user's shell): only the
  # pane that creates it starts the CLI. If the marker cannot be created at all (an unwritable
  # ~/.wardyn), no pane starts the CLI: a pane that cannot record a first start must not start a second copy.
  if ( set -C; : > "$HOME/.wardyn/agent-started" ) 2>/dev/null; then
    # The harnesses image carries several CLIs; dispatch names the one to start.
    # Unset (an older dispatch, or a one-CLI image) keeps the fixed list; set but empty
    # ("Your own tools") starts no CLI.
    case "${WARDYN_START_HARNESS-__unset}" in
      claude-code) _cmds="claude" ;;
      codex-cli) _cmds="codex" ;;
      "") _cmds="" ;;
      *) _cmds="claude codex" ;;
    esac
    for _c in $_cmds; do
      if command -v "$_c" >/dev/null 2>&1; then
        printf '\033[36m▸ starting %s — exit it for a shell.\033[0m\n' "$_c"
        "$_c"
        break
      fi
    done
    unset _c _cmds
  fi
fi
unset _prep_gone
