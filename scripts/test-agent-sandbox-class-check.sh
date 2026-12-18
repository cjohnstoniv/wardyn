#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-agent-sandbox-class-check.sh — daemon-free test of scripts/agent-sandbox-class-check.sh, on small go test JSON
# fixtures and on copies of the tree's own .github/workflows/ci.yml (the sentinel list is never a made-up one).
# Usage: scripts/test-agent-sandbox-class-check.sh   (exit 0 = PASS, non-zero = FAIL)
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHECK="$ROOT/scripts/agent-sandbox-class-check.sh"
CI="$ROOT/.github/workflows/ci.yml"
TESTS="$ROOT/test/conformance"
PKG=github.com/cjohnstoniv/wardyn/test/conformance
JOB=conformance-k8s-agent-sandbox
STEP='The agent-sandbox cases ran and passed (a skip fails here)'
fail() { echo "test-agent-sandbox-class-check: FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# The exact list the job requires at this head: the 14 at the base (ci.yml's loop) plus the runtime case this lane adds.
EXPECT=(
  TestAgentSandboxBackendIsReallyOn TestAgentSandboxNetworkPolicyFirst TestAgentSandboxSquatterPodIsRefused
  TestAgentSandboxGoneAfterTeardown TestAgentSandboxPodReplacedOutsideWardynEndsTheRun TestAgentSandboxAdmission
  TestAgentSandboxStagedSecretStarts TestAgentSandboxKeepProxyThroughService
  TestAgentSandboxKeepEndpointSliceElsewhereIsDropped TestAgentSandboxKeepLiveReplaceProxy TestAgentSandboxKeepAPISequence
  TestWarmPoolPlaceholderHoldsNothing TestWarmPoolPlaceholderClaimedAndRefilled TestAgentSandboxKeepAdmissionBoundsServices
  TestAgentSandboxRuntimeIsReal
)
[ "${#EXPECT[@]}" = 15 ] || fail "the expected list has ${#EXPECT[@]} names, not 14 + 1"
EXPECT_TXT="$(printf '%s\n' "${EXPECT[@]}")"

# ── --sentinels ──
got="$(bash "$CHECK" --sentinels)" || fail "--sentinels on the tree's ci.yml exited non-zero"
[ "$got" = "$EXPECT_TXT" ] || fail "--sentinels on the tree's ci.yml printed:
$got
want exactly:
$EXPECT_TXT"
for gone in ConsoleOwner IoregUUID AutoLoginWriteAndReadBack CarryCopiesAsAnotherAccount; do
  ! grep -q "$gone" <<<"$got" || fail "--sentinels printed $gone, a name from the macos job"
  grep -q "$gone" "$CI" || fail "ci.yml no longer has $gone, so this fixture no longer proves the macos job is left out"
done
ok "--sentinels on the tree's ci.yml prints exactly the job's 15 names and none of the macos job's"

same15() { # <label> <ci.yml copy>
  local out
  out="$(bash "$CHECK" --ci-yml "$2" --sentinels)" || fail "$1: --sentinels exited non-zero"
  [ "$out" = "$EXPECT_TXT" ] || fail "$1: --sentinels printed
$out
want the same 15 as the tree's ci.yml"
  ok "$1: the same 15 names"
}
out="$(bash "$CHECK" --ci-yml - --sentinels <"$CI")" || fail "--ci-yml - exited non-zero"
[ "$out" = "$EXPECT_TXT" ] || fail "--ci-yml - with the tree's ci.yml on stdin printed
$out"
ok "--ci-yml - with the tree's ci.yml on stdin prints the same 15"

# The macos job moved above the agent-sandbox job.
awk -v job="  $JOB:" '
  NR == FNR {
    if ($0 == "  macos:") on = 1; else if (on && /^  [a-z][A-Za-z0-9_-]*:$/) on = 0
    if (on) blk[++n] = $0
    next
  }
  FNR == 1 { on = 0 }
  { if ($0 == "  macos:") on = 1; else if (on && /^  [a-z][A-Za-z0-9_-]*:$/) on = 0 }
  on { next }
  $0 == job { for (i = 1; i <= n; i++) print blk[i] }
  { print }
' "$CI" "$CI" >"$WORK/ci-macos-first.yml"
grep -q ConsoleOwner "$WORK/ci-macos-first.yml" || fail "the macos job was lost in the moved copy"
[ "$(grep -n '^  macos:$' "$WORK/ci-macos-first.yml" | cut -d: -f1)" -lt "$(grep -n "^  $JOB:\$" "$WORK/ci-macos-first.yml" | cut -d: -f1)" ] ||
  fail "the macos job is not above the agent-sandbox job in the moved copy"
same15 "macos job above the agent-sandbox job" "$WORK/ci-macos-first.yml"

# An unrelated job before the agent-sandbox job whose step has the sentinel step's own name and a loop of its own, and an
# earlier step inside the agent-sandbox job that has a loop of its own. A reader without the job scope, or without the
# step scope, prints the planted name.
cat >"$WORK/plant-job.yml" <<EOF
  other-job-with-the-same-step:
    runs-on: ubuntu-latest
    steps:
      - name: $STEP
        run: |
          for t in TestOtherJobOnly; do
            echo "\$t"
          done
EOF
cat >"$WORK/plant-step.yml" <<'EOF'
      - name: An earlier step of the same job
        run: |
          for t in TestOtherStepOnly; do
            echo "$t"
          done
EOF
plant() { # <snippet> <line to insert it before> <in> <out>
  awk -v snip="$1" -v at="$2" '$0 == at { while ((getline l < snip) > 0) print l } { print }' "$3" >"$4"
  [ "$(wc -l <"$4")" -gt "$(wc -l <"$3")" ] || fail "nothing was planted before: $2"
}
plant "$WORK/plant-job.yml" "  $JOB:" "$CI" "$WORK/ci-other-job.yml"
# The planted step goes in front of the FIRST step of the agent-sandbox job, so it precedes every loop the job holds
# (the adoption step's own loop sits ahead of the sentinel step), not only the sentinel step.
awk -v job="  $JOB:" -v snip="$WORK/plant-step.yml" '
  $0 == job { inj = 1; print; next }
  inj && /^  [a-z][A-Za-z0-9_-]*:$/ { inj = 0 }
  inj && !done && /^      - / { while ((getline l < snip) > 0) print l; done = 1 }
  { print }
' "$CI" >"$WORK/ci-other-step.yml"
[ "$(wc -l <"$WORK/ci-other-step.yml")" -gt "$(wc -l <"$CI")" ] || fail "nothing was planted before the first step of the $JOB job"
# Control: the readers that drop one scope are fooled by these copies, so the exact-output check has teeth.
reader() { # <ci.yml> <job scope 1|0> <step scope 1|0>: the first for t in loop's names
  awk -v job="  $JOB:" -v step="      - name: $STEP" -v jobscope="$2" -v stepscope="$3" '
    jobscope == 1 && $0 == job { inj = 1; next }
    jobscope == 1 && inj && /^  [a-z][A-Za-z0-9_-]*:$/ { inj = 0 }
    jobscope == 1 && !inj { next }
    /^      - / { ins = ($0 == step) }
    stepscope == 1 && !ins { next }
    !done && index($0, "for t in ") { print substr($0, index($0, "for t in ") + 9); done = 1 }
  ' "$1" | grep -oE 'Test[A-Za-z0-9_]+' || true
}
grep -qx TestOtherJobOnly < <(reader "$WORK/ci-other-job.yml" 0 1) || fail "control: a reader without the job scope is not fooled by the planted job"
grep -qx TestOtherStepOnly < <(reader "$WORK/ci-other-step.yml" 1 0) || fail "control: a reader without the step scope is not fooled by the planted step"
ok "control: readers without the job scope, or without the step scope, print the planted names"
same15 "an unrelated job with a same-named step, before the agent-sandbox job (TestOtherJobOnly)" "$WORK/ci-other-job.yml"
same15 "an earlier step in the agent-sandbox job with a loop of its own (TestOtherStepOnly)" "$WORK/ci-other-step.yml"

# Failures: each exits 1 and names which part is missing.
sentinel_fails() { # <label> <ci.yml copy> <words the message must hold>
  local msg rc=0
  msg="$(bash "$CHECK" --ci-yml "$2" --sentinels 2>&1)" || rc=$?
  [ "$rc" = 1 ] || fail "$1: exit $rc, want 1: $msg"
  grep -qF -- "$3" <<<"$msg" || fail "$1: the message does not name $3: $msg"
  ok "$1: exit 1, naming $3"
}
sed "s/^      - name: $STEP\$/      - name: The agent-sandbox cases ran (renamed)/" "$CI" >"$WORK/ci-renamed.yml"
cmp -s "$CI" "$WORK/ci-renamed.yml" && fail "the renamed copy is unchanged"
sentinel_fails "the step renamed" "$WORK/ci-renamed.yml" "has no step named"
awk -v step="      - name: $STEP" '
  /^      - / { ins = ($0 == step) }
  ins && index($0, "for t in ") { skip = 1 }
  skip && /; do$/ { skip = 0; next }
  skip { next }
  { print }
' "$CI" >"$WORK/ci-noloop.yml"
cmp -s "$CI" "$WORK/ci-noloop.yml" && fail "the loopless copy is unchanged"
sentinel_fails "the step keeps its name but loses its loop" "$WORK/ci-noloop.yml" "has no \`for t in"
sed 's/^  conformance-k8s-agent-sandbox:$/  conformance-k8s-agent-sandbox-renamed:/' "$CI" >"$WORK/ci-nojob.yml"
sentinel_fails "the job renamed" "$WORK/ci-nojob.yml" "has no job"
awk -v step="      - name: $STEP" '
  /^      - / { ins = ($0 == step) }
  ins && index($0, "for t in ") { print "          for t in ; do"; skip = 1 }
  skip && /; do$/ { skip = 0; next }
  skip { next }
  { print }
' "$CI" >"$WORK/ci-nonames.yml"
cmp -s "$CI" "$WORK/ci-nonames.yml" && fail "the nameless copy is unchanged"
sentinel_fails "a loop with no names" "$WORK/ci-nonames.yml" "names no tests"
rc=0
bash "$CHECK" --ci-yml "$WORK/does-not-exist.yml" --sentinels >/dev/null 2>&1 || rc=$?
[ "$rc" = 1 ] || fail "a missing ci.yml: exit $rc, want 1"
ok "a missing ci.yml: exit 1"

# ── The class check ──
# Where each sentinel makes its runs, read from the case's own body (the function in the file named): "own" logs under
# its own name, "subs" logs under its subtests only, "refused" and "none" make no successful create and log nothing.
# The test reads each cited body and fails when it does not hold what the row says, so a body that changes has to change
# its row. Line numbers are the lines read at this head.
#   name | form | file | line read | what the body must hold
TABLE=(
  "TestAgentSandboxBackendIsReallyOn|own|agentsandbox_k8s_test.go|410|e.startRun("
  "TestAgentSandboxNetworkPolicyFirst|own|agentsandbox_k8s_test.go|475|e.startRun("
  "TestAgentSandboxSquatterPodIsRefused|refused|agentsandbox_k8s_test.go|517|a run started over a pod it did not make"
  "TestAgentSandboxGoneAfterTeardown|subs:Kill,Stop|agentsandbox_k8s_test.go|565|e.startRun("
  "TestAgentSandboxPodReplacedOutsideWardynEndsTheRun|own|agentsandbox_k8s_test.go|606|e.startRun("
  "TestAgentSandboxAdmission|none|agentsandbox_k8s_test.go|647|func TestAgentSandboxAdmission("
  "TestAgentSandboxStagedSecretStarts|own|agentsandbox_k8s_test.go|448|e.startRun("
  "TestAgentSandboxKeepProxyThroughService|own|agentsandbox_keep_k8s_test.go|158|e.startRun("
  "TestAgentSandboxKeepEndpointSliceElsewhereIsDropped|own|agentsandbox_keep_k8s_test.go|196|e.startRun("
  "TestAgentSandboxKeepLiveReplaceProxy|own|agentsandbox_keep_k8s_test.go|319|e.startRun("
  "TestAgentSandboxKeepAPISequence|own|agentsandbox_keep_k8s_test.go|351|e.startRun("
  "TestWarmPoolPlaceholderHoldsNothing|none|warm_pool_k8s_test.go|98|func TestWarmPoolPlaceholderHoldsNothing("
  "TestWarmPoolPlaceholderClaimedAndRefilled|own|warm_pool_k8s_test.go|139|e.startRun("
  "TestAgentSandboxKeepAdmissionBoundsServices|none|agentsandbox_keep_k8s_test.go|485|func TestAgentSandboxKeepAdmissionBoundsServices("
  "TestAgentSandboxRuntimeIsReal|own|agentsandbox_runtime_k8s_test.go|99|e.startRun("
)
row() { local r; for r in "${TABLE[@]}"; do [ "${r%%|*}" = "$1" ] && { echo "$r"; return; }; done; return 1; }
body() { # <file> <func>: the function's text
  awk -v f="func $2(" 'index($0, f) == 1 { on = 1 } on { print } on && /^}$/ { exit }' "$TESTS/$1"
}
for n in $(bash "$CHECK" --sentinels); do
  r="$(row "$n")" || fail "ci.yml's list has $n, which the table of real bodies lacks: add its row (where it makes its runs, read from its body)"
  IFS='|' read -r _ form file line needle <<<"$r"
  txt="$(body "$file" "$n")"
  [ -n "$txt" ] || fail "$n: no func $n in $file"
  grep -qF -- "$needle" <<<"$txt" || fail "$n: its body in $file (read at line $line) no longer holds \"$needle\", which its table row relies on"
  case "$form" in
    none) ! grep -qE 'startRun\(|CreateSandbox\(' <<<"$txt" || fail "$n: its body makes a run, but its row says it makes none" ;;
    subs:*) grep -qF 't.Run(' <<<"$txt" || fail "$n: its body has no t.Run, but its row says it logs under subtests" ;;
  esac
done
for r in "${TABLE[@]}"; do
  grep -qx "${r%%|*}" <<<"$(bash "$CHECK" --sentinels)" || fail "the table has ${r%%|*}, which ci.yml's list does not"
done
ok "every sentinel of ci.yml has a row, and each row holds against the body it was read from"

ev() { # <test> <requested> <enforced> <runtimeclass>
  printf '{"Action":"output","Package":"%s","Test":"%s","Output":"    x_test.go:1: class evidence: requested=%s enforced=%s runtimeclass=%s node=kind-control-plane\\n"}\n' "$PKG" "$1" "$2" "$3" "$4"
}
act() { printf '{"Action":"%s","Package":"%s","Test":"%s"}\n' "$1" "$PKG" "$2"; }

# good_leg <class> <runtimeclass> <file>: what a good leg logs, from the table.
good_leg() {
  local class=$1 rc=$2 r n form s
  {
    for r in "${TABLE[@]}"; do
      IFS='|' read -r n form _ <<<"$r"
      case "$form" in
        own) ev "$n" "$class" "$class" "$rc" ;;
        subs:*) for s in $(tr ',' ' ' <<<"${form#subs:}"); do ev "$n/$s" "$class" "$class" "$rc"; done ;;
      esac
      act pass "$n"
    done
    ev TestConformanceK8s/Capabilities "$class" "$class" "$rc"
    ev TestConformanceK8s/CreateStatusStop "$class" "$class" "$rc"
    act pass TestConformanceK8s/CreateStatusStop
    ev TestProxyHopTLSK8s/pinned_CA_resolves_over_TLS CC1 CC1 -
    act pass TestProxyHopTLSK8s/pinned_CA_resolves_over_TLS
    act pass TestProxyHopTLSK8s
  } >"$3"
}
good_leg CC1 - "$WORK/good-cc1.json"
good_leg CC2 gvisor "$WORK/good-cc2.json"
good_leg CC3 wardyn-qual-kata "$WORK/good-cc3.json"

passes() { # <label> <json> <class> <runtimeclass> [extra args]
  local out rc=0
  out="$(bash "$CHECK" "${@:5}" "$2" "$3" "$4" 2>&1)" || rc=$?
  [ "$rc" = 0 ] || fail "$1: exit $rc, want 0: $out"
  ok "$1: exit 0"
}
fails_with() { # <label> <json> <class> <runtimeclass> <rule> <test name> [extra args]
  local out rc=0
  out="$(bash "$CHECK" "${@:7}" "$2" "$3" "$4" 2>&1)" || rc=$?
  [ "$rc" = 1 ] || fail "$1: exit $rc, want 1: $out"
  grep -qF "FAIL rule ($5)" <<<"$out" || fail "$1: no \"FAIL rule ($5)\" in: $out"
  rule_lines="$(grep -F "FAIL rule ($5)" <<<"$out" || true)"; grep -qF "$6" <<<"$rule_lines" || fail "$1: no rule ($5) line names $6 in: $out"
  ok "$1: exit 1, rule ($5) naming $6"
}
# without <test> <file>: the file without the class lines of the test and its subtests.
without() {
  grep -vF -e "\"Test\":\"$1\",\"Output\"" -e "\"Test\":\"$1/" "$2" || true
}
# mutate <test> <from> <to> <file>: one line's text, only on that test's lines.
mutate() { sed "\\#\"Test\":\"$1\",\"Output\"#s/$2/$3/" "$4"; }

passes "a good CC1 leg" "$WORK/good-cc1.json" CC1 -
passes "a good CC2 leg" "$WORK/good-cc2.json" CC2 gvisor
passes "a good CC3 leg" "$WORK/good-cc3.json" CC3 wardyn-qual-kata
out="$(bash "$CHECK" "$WORK/good-cc2.json" CC2 gvisor)"
grep -q 'TestAgentSandboxRuntimeIsReal .*CC2 .*CC2 .*gvisor' <<<"$out" || fail "the table has no row for the runtime case: $out"
grep -q 'TestProxyHopTLSK8s/pinned_CA_resolves_over_TLS .*CC1 .*CC1 .*-' <<<"$out" || fail "the table has no row for the control: $out"
ok "the CC2 table has one row per line"
passes "a good CC2 leg, ci.yml on stdin" "$WORK/good-cc2.json" CC2 gvisor --ci-yml - <"$CI"

# Rule (e): a sentinel that creates and has no line; GoneAfterTeardown with neither subtest; a stale no-line name.
without TestAgentSandboxNetworkPolicyFirst "$WORK/good-cc2.json" >"$WORK/e1.json"
fails_with "one sentinel that creates, with no line" "$WORK/e1.json" CC2 gvisor e TestAgentSandboxNetworkPolicyFirst
without TestAgentSandboxGoneAfterTeardown "$WORK/good-cc2.json" >"$WORK/e2.json"
fails_with "TestAgentSandboxGoneAfterTeardown with neither subtest's line" "$WORK/e2.json" CC2 gvisor e TestAgentSandboxGoneAfterTeardown
grep -vF 'TestAgentSandboxGoneAfterTeardown/Stop","Output"' "$WORK/good-cc2.json" >"$WORK/e2b.json"
passes "TestAgentSandboxGoneAfterTeardown with one subtest's line" "$WORK/e2b.json" CC2 gvisor
without TestAgentSandboxRuntimeIsReal "$WORK/good-cc2.json" >"$WORK/e3.json"
fails_with "the runtime case with no line" "$WORK/e3.json" CC2 gvisor e TestAgentSandboxRuntimeIsReal
without TestConformanceK8s/CreateStatusStop "$WORK/good-cc2.json" >"$WORK/e4.json"
fails_with "TestConformanceK8s/CreateStatusStop with no line" "$WORK/e4.json" CC2 gvisor e TestConformanceK8s/CreateStatusStop
# A line at another class does not count for the leg's class.
mutate TestAgentSandboxStagedSecretStarts 'requested=CC2 enforced=CC2 runtimeclass=gvisor' 'requested=CC1 enforced=CC1 runtimeclass=-' "$WORK/good-cc2.json" >"$WORK/e5.json"
fails_with "a sentinel whose only line is at another class" "$WORK/e5.json" CC2 gvisor e TestAgentSandboxStagedSecretStarts
sed 's/ TestWarmPoolPlaceholderHoldsNothing / /' "$CI" >"$WORK/ci-stale.yml"
cmp -s "$CI" "$WORK/ci-stale.yml" && fail "the stale copy is unchanged: ci.yml's list does not hold TestWarmPoolPlaceholderHoldsNothing between spaces"
fails_with "TestWarmPoolPlaceholderHoldsNothing dropped from ci.yml's list (a stale no-line name)" "$WORK/good-cc2.json" CC2 gvisor e TestWarmPoolPlaceholderHoldsNothing --ci-yml "$WORK/ci-stale.yml"

# Rules (a)-(d).
grep -vF 'class evidence' "$WORK/good-cc2.json" >"$WORK/a.json"
fails_with "no lines" "$WORK/a.json" CC2 gvisor a "class evidence"
mutate TestAgentSandboxNetworkPolicyFirst 'enforced=CC2' 'enforced=CC1' "$WORK/good-cc2.json" >"$WORK/b.json"
fails_with "requested not equal to enforced" "$WORK/b.json" CC2 gvisor b TestAgentSandboxNetworkPolicyFirst
mutate TestAgentSandboxNetworkPolicyFirst 'runtimeclass=gvisor' 'runtimeclass=-' "$WORK/good-cc2.json" >"$WORK/c.json"
fails_with "a CC2 line with runtimeclass=-" "$WORK/c.json" CC2 gvisor c TestAgentSandboxNetworkPolicyFirst
mutate TestAgentSandboxNetworkPolicyFirst 'runtimeclass=gvisor' 'runtimeclass=other' "$WORK/good-cc2.json" >"$WORK/c2.json"
fails_with "a CC2 line under another RuntimeClass" "$WORK/c2.json" CC2 gvisor c TestAgentSandboxNetworkPolicyFirst
{ cat "$WORK/good-cc2.json"; ev TestAgentSandboxAdmission CC1 CC1 -; } >"$WORK/d.json"
fails_with "a CC1 line on the CC2 leg from another test" "$WORK/d.json" CC2 gvisor d TestAgentSandboxAdmission
{ cat "$WORK/good-cc1.json"; ev TestAgentSandboxAdmission CC2 CC2 gvisor; } >"$WORK/d2.json"
fails_with "a CC2 line on the CC1 leg from another test" "$WORK/d2.json" CC1 - d TestAgentSandboxAdmission
{ cat "$WORK/good-cc2.json"; printf '{"Action":"output","Package":"%s","Test":"TestAgentSandboxAdmission","Output":"    x_test.go:1: class evidence: requested=CC1\\n"}\n' "$PKG"; } >"$WORK/m.json"
fails_with "a line not in the logged shape" "$WORK/m.json" CC2 gvisor b TestAgentSandboxAdmission

# Rule (f): the CC1 control.
grep -vF 'TestProxyHopTLSK8s' "$WORK/good-cc2.json" >"$WORK/f1.json"
fails_with "TestProxyHopTLSK8s absent" "$WORK/f1.json" CC2 gvisor f "is absent"
sed 's/^{"Action":"pass","Package":"[^"]*","Test":"TestProxyHopTLSK8s"}$/{"Action":"skip","Package":"'"${PKG//\//\\/}"'","Test":"TestProxyHopTLSK8s"}/' "$WORK/good-cc2.json" >"$WORK/f2.json"
cmp -s "$WORK/good-cc2.json" "$WORK/f2.json" && fail "the skipped copy is unchanged"
fails_with "TestProxyHopTLSK8s present but skipped" "$WORK/f2.json" CC2 gvisor f "was skipped"
without TestProxyHopTLSK8s "$WORK/good-cc2.json" >"$WORK/f3.json"
fails_with "TestProxyHopTLSK8s passing with no class line" "$WORK/f3.json" CC2 gvisor f "made no class evidence line"
mutate TestProxyHopTLSK8s/pinned_CA_resolves_over_TLS 'requested=CC1 enforced=CC1 runtimeclass=-' 'requested=CC2 enforced=CC2 runtimeclass=gvisor' "$WORK/good-cc2.json" >"$WORK/f4.json"
fails_with "TestProxyHopTLSK8s with a requested=CC2 line" "$WORK/f4.json" CC2 gvisor f "requested=CC2"
mutate TestProxyHopTLSK8s/pinned_CA_resolves_over_TLS 'runtimeclass=-' 'runtimeclass=gvisor' "$WORK/good-cc2.json" >"$WORK/f5.json"
fails_with "TestProxyHopTLSK8s with runtimeclass=gvisor" "$WORK/f5.json" CC2 gvisor f "runtimeclass=gvisor"

# Usage errors are exit 2, so a mistaken call never reads as a verdict.
for args in "CC2 -" "CC1 gvisor" "CC9 gvisor" "CC2"; do
  rc=0
  # shellcheck disable=SC2086 # the words are the arguments
  bash "$CHECK" "$WORK/good-cc2.json" $args >/dev/null 2>&1 || rc=$?
  [ "$rc" = 2 ] || fail "arguments '$args': exit $rc, want 2"
done
ok "a class with the wrong RuntimeClass, an unknown class and a missing argument: exit 2"

echo "test-agent-sandbox-class-check: PASS"
