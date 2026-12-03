#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# agent-sandbox-class-check.sh — holds a leg of the agent-sandbox conformance suite to the class it asked for.
#
#   agent-sandbox-class-check.sh [--ci-yml <file>|-] <test-output.json> <CC1|CC2|CC3> <RuntimeClass|->
#   agent-sandbox-class-check.sh [--ci-yml <file>|-] --sentinels
#
# The first form reads the `go test -json` output of the suite. Every run the suite makes logs one line,
# `class evidence: requested=<class> enforced=<class> runtimeclass=<name or -> node=<node>` (test/conformance's
# checkClass, which reads the run's agent pod from the API). This prints one table row per line and exits 0 only when
# every rule holds; otherwise it names each broken rule and the test, and exits 1. The leg's RuntimeClass is `-` for CC1.
#
#   (a) at least one line exists.
#   (b) every line has `requested` equal to `enforced`.
#   (c) every line at the leg's class has `runtimeclass` equal to the leg's RuntimeClass.
#   (d) every line at another class comes from TestProxyHopTLSK8s, the CC1 control.
#   (e) every sentinel that makes a successful create has at least one line at the leg's class. A line whose test is
#       <name>/<anything> counts for <name>. The sentinels are the names `--sentinels` prints, less the no-line list
#       below, plus TestAgentSandboxRuntimeIsReal and TestConformanceK8s/CreateStatusStop. A no-line name that is not
#       in ci.yml's list also fails, so a rename cannot leave a stale exemption.
#   (f) TestProxyHopTLSK8s passed, made at least one line, and every one of its lines is
#       `requested=CC1 enforced=CC1 runtimeclass=-`.
#
# `--sentinels` prints the names ci.yml's "cases ran and passed" step requires, one per line, and exits 0. It reads the
# way test/conformance/agentsandbox_budget_test.go does: only the block of job conformance-k8s-agent-sandbox (up to the
# next two-space-indented job key); in it only the step named below; in that step the first `for t in ... ; do`, across
# its backslash-continued lines, taking each Test\w+. A missing job, step or loop, or a loop with no names, exits 1
# naming which. Both forms read ci.yml from --ci-yml: a file, or `-` for stdin (a caller that holds a release sha's
# ci.yml as data pipes `git show` in). The default is .github/workflows/ci.yml under the working directory.
set -euo pipefail

JOB=conformance-k8s-agent-sandbox
STEP='The agent-sandbox cases ran and passed (a skip fails here)'
HOP=TestProxyHopTLSK8s
# The sentinels that make no successful create, so log no class line. The reason for each is the case's own body.
#  - TestAgentSandboxAdmission, TestAgentSandboxKeepAdmissionBoundsServices and TestWarmPoolPlaceholderHoldsNothing make
#    only raw pods, Services or EndpointSlices, or read a placeholder; none calls startRun( or CreateSandbox(.
#  - TestAgentSandboxSquatterPodIsRefused's one create is refused on purpose (the squatter holds the pod's name); a
#    class line comes only after a successful create.
NOLINE=(TestAgentSandboxAdmission TestAgentSandboxKeepAdmissionBoundsServices TestWarmPoolPlaceholderHoldsNothing TestAgentSandboxSquatterPodIsRefused)
# Sentinels that create but are not in ci.yml's list.
EXTRA=(TestAgentSandboxRuntimeIsReal TestConformanceK8s/CreateStatusStop)

usage() {
  [ $# -eq 0 ] || echo "agent-sandbox-class-check: $*" >&2
  echo "usage: agent-sandbox-class-check.sh [--ci-yml <file>|-] <test-output.json> <CC1|CC2|CC3> <RuntimeClass|->" >&2
  echo "       agent-sandbox-class-check.sh [--ci-yml <file>|-] --sentinels" >&2
  exit 2
}
die() { echo "agent-sandbox-class-check: $*" >&2; exit 1; }

CI_YML=.github/workflows/ci.yml
WANT_SENTINELS=0
ARGS=()
while [ $# -gt 0 ]; do
  case "$1" in
    --ci-yml) [ $# -ge 2 ] || usage "--ci-yml needs a file or -"; CI_YML=$2; shift 2 ;;
    --sentinels) WANT_SENTINELS=1; shift ;;
    -h | --help) usage ;;
    --*) usage "unknown option $1" ;;
    *) ARGS+=("$1"); shift ;;
  esac
done
command -v jq >/dev/null 2>&1 || die "jq is not on PATH"

# The sentinel names, one per line, from the ci.yml text in $1.
sentinels() {
  local ci=$1 job step loop names
  job=$(awk -v key="  $JOB:" '
    $0 == key { on = 1; next }
    on && /^  [a-z][A-Za-z0-9_-]*:$/ { exit }
    on { print }
  ' <<<"$ci")
  [ -n "$job" ] || die "ci.yml has no job $JOB"
  step=$(STEP_NAME="$STEP" awk '
    /^      - / { on = ($0 == "      - name: " ENVIRON["STEP_NAME"]) }
    on { print }
  ' <<<"$job")
  [ -n "$step" ] || die "job $JOB has no step named \"$STEP\""
  loop=$(awk '
    {
      if (!found) {
        i = index($0, "for t in ")
        if (i == 0) next
        found = 1
        rest = substr($0, i + 9)
      } else {
        rest = $0
      }
      j = index(rest, "; do")
      if (j > 0) { acc = acc substr(rest, 1, j - 1); done = 1; exit }
      acc = acc rest " "
    }
    END { if (done) print "loop:" acc }
  ' <<<"$step")
  [ -n "$loop" ] || die "step \"$STEP\" has no \`for t in ... ; do\` loop"
  names=$(grep -oE 'Test[A-Za-z0-9_]+' <<<"${loop#loop:}" || true)
  [ -n "$names" ] || die "the \`for t in\` loop of step \"$STEP\" names no tests"
  printf '%s\n' "$names"
}

if [ "$CI_YML" = - ]; then
  CI_TEXT=$(cat) || die "cannot read ci.yml from stdin"
else
  [ -f "$CI_YML" ] || die "no ci.yml at $CI_YML"
  CI_TEXT=$(cat -- "$CI_YML") || die "cannot read $CI_YML"
fi

if [ "$WANT_SENTINELS" = 1 ]; then
  [ ${#ARGS[@]} -eq 0 ] || usage "--sentinels takes no other argument"
  sentinels "$CI_TEXT"
  exit 0
fi

[ ${#ARGS[@]} -eq 3 ] || usage
JSON=${ARGS[0]} CLASS=${ARGS[1]} LEG_RC=${ARGS[2]}
case "$CLASS" in
  CC1) [ "$LEG_RC" = - ] || usage "CC1 has no RuntimeClass: pass -" ;;
  CC2 | CC3) [ "$LEG_RC" != - ] || usage "$CLASS needs the leg's RuntimeClass, not -" ;;
  *) usage "class $CLASS is not CC1, CC2 or CC3" ;;
esac
[ -f "$JSON" ] || die "no test output at $JSON"
SENT=$(sentinels "$CI_TEXT")

# Each class evidence line with its test, tab separated. Captured before it is matched. A line that is not in the
# logged shape becomes a row no rule can pass.
LINES=$(jq -r '
  select(.Action == "output" and .Test != null and ((.Output // "") | contains("class evidence: ")))
  | .Test as $t
  | ((.Output | capture("class evidence: requested=(?<req>\\S+) enforced=(?<enf>\\S+) runtimeclass=(?<rc>\\S+) node=(?<node>\\S+)"))
     // {req: "MALFORMED", enf: "-", rc: "-", node: "-"})
  | [$t, .req, .enf, .rc, .node] | @tsv' "$JSON") || die "cannot read $JSON as go test JSON"
HOPACT=$(jq -r --arg t "$HOP" 'select(.Test == $t) | .Action' "$JSON" | sort -u) || die "cannot read $JSON as go test JSON"

T=() REQ=() ENF=() RCL=() NODE=()
if [ -n "$LINES" ]; then
  while IFS=$'\t' read -r t req enf rcl node; do
    T+=("$t") REQ+=("$req") ENF+=("$enf") RCL+=("$rcl") NODE+=("$node")
  done <<<"$LINES"
fi

fails=0
bad() { echo "FAIL rule $1" >&2; fails=$((fails + 1)); }
# under <test> <name>: the test is the name or one of its subtests.
under() { [ "$1" = "$2" ] || [[ $1 == "$2"/* ]]; }

printf '%-72s %-9s %-9s %-14s %s\n' TEST REQUESTED ENFORCED RUNTIMECLASS NODE
for i in "${!T[@]}"; do
  printf '%-72s %-9s %-9s %-14s %s\n' "${T[i]}" "${REQ[i]}" "${ENF[i]}" "${RCL[i]}" "${NODE[i]}"
done

# (a)
[ ${#T[@]} -gt 0 ] || bad "(a): $JSON has no \"class evidence:\" line, so no run was checked"
for i in "${!T[@]}"; do
  # (b)
  [ "${REQ[i]}" = "${ENF[i]}" ] || bad "(b): ${T[i]}: requested=${REQ[i]} enforced=${ENF[i]}"
  if [ "${REQ[i]}" = "$CLASS" ]; then
    # (c)
    [ "${RCL[i]}" = "$LEG_RC" ] || bad "(c): ${T[i]}: a $CLASS run has runtimeclass=${RCL[i]}, want $LEG_RC"
  else
    # (d)
    under "${T[i]}" "$HOP" || bad "(d): ${T[i]}: a run at ${REQ[i]} on the $CLASS leg, which only $HOP may make"
  fi
done

# (e)
for n in "${NOLINE[@]}"; do
  grep -qxF "$n" <<<"$SENT" || bad "(e): $n is in the no-line list but not in ci.yml's list of sentinels (a stale exemption)"
done
MUST=()
while IFS= read -r n; do
  skip=0
  for z in "${NOLINE[@]}"; do [ "$n" = "$z" ] && skip=1; done
  [ "$skip" = 1 ] || MUST+=("$n")
done <<<"$SENT"
for n in "${EXTRA[@]}"; do
  grep -qxF "$n" <<<"$SENT" || MUST+=("$n")
done
for n in "${MUST[@]}"; do
  seen=0
  for i in "${!T[@]}"; do
    if under "${T[i]}" "$n" && [ "${REQ[i]}" = "$CLASS" ]; then seen=1; break; fi
  done
  [ "$seen" = 1 ] || bad "(e): $n made no class evidence line at $CLASS"
done

# (f)
if [ -z "$HOPACT" ]; then
  bad "(f): $HOP is absent from $JSON"
elif grep -qx fail <<<"$HOPACT"; then
  bad "(f): $HOP failed"
elif grep -qx skip <<<"$HOPACT"; then
  bad "(f): $HOP was skipped"
elif ! grep -qx pass <<<"$HOPACT"; then
  bad "(f): $HOP has no pass"
fi
hop_lines=0
for i in "${!T[@]}"; do
  under "${T[i]}" "$HOP" || continue
  hop_lines=$((hop_lines + 1))
  if [ "${REQ[i]}" != CC1 ] || [ "${ENF[i]}" != CC1 ] || [ "${RCL[i]}" != - ]; then
    bad "(f): ${T[i]}: requested=${REQ[i]} enforced=${ENF[i]} runtimeclass=${RCL[i]}, want requested=CC1 enforced=CC1 runtimeclass=-"
  fi
done
[ "$hop_lines" -gt 0 ] || bad "(f): $HOP made no class evidence line"

if [ "$fails" -gt 0 ]; then
  echo "class check: $fails broken rule(s) on the $CLASS leg" >&2
  exit 1
fi
echo "class check: ${#T[@]} line(s) hold on the $CLASS leg"
