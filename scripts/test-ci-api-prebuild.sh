#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Daemon-free test of the internal/api compile-trimming pieces: scripts/ci-api-prebuild.sh (--run and --slices),
# scripts/apioverlay, scripts/lib/make_run.py, scripts/lib/api-actions.sh and the two oracle scripts the workflows run
# (scripts/ci-api-pg-outcomes.sh, scripts/ci-api-provider-ran.sh). A fixture module stands in for the repository with a
# stub `go` that compiles nothing: its fake test binary lists what the overlay kept, so each planted defect (a name
# lost between the tool and the binary, in two slices or in none, a compile left over, a missing or empty report, a
# skipped live test) has to fail the step that guards it and name the test. Needs bash, python3, jq and a go.
#
# Usage: scripts/test-ci-api-prebuild.sh   (exit 0 = PASS, non-zero = FAIL)
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "test-ci-api-prebuild: FAIL: $*" >&2; exit 1; }
ok() { echo "  [pass] $*"; }
command -v jq >/dev/null 2>&1 || fail "jq is needed (scripts/lib/api-actions.sh)"
REAL_GO="$(command -v go)" || fail "go is needed (the tool runs through go run)"
export REAL_GO
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

# ── the fixture repository and the stub go ───────────────────────────────────
fx="${tmp}/fx" rt="${tmp}/rt" stub="${tmp}/stub"
mkdir -p "${fx}/internal/api" "${fx}/scripts/apioverlay" "${fx}/scripts/lib" "${rt}" "${stub}"
cp "${ROOT}/scripts/apioverlay/main.go" "${fx}/scripts/apioverlay/"
cp "${ROOT}/scripts/lib/test_slices.py" "${fx}/scripts/lib/"
printf 'module fixture\n\ngo 1.20\n' > "${fx}/go.mod"
printf 'package api\n' > "${fx}/internal/api/api.go"
cat > "${fx}/internal/api/a_test.go" <<'GO'
package api

import (
	"strings"
	"testing"
)

// TestAaOne is the only test here that uses strings.
func TestAaOne(t *testing.T)   { _ = strings.ToUpper("a") }
func TestBbTwo(t *testing.T)   {}
func TestCcThree(t *testing.T) {}
GO
cat > "${fx}/internal/api/b_test.go" <<'GO'
package api

import "testing"

func TestDdFour(t *testing.T) {}
func TestEeFive(t *testing.T) {}
func TestFfSix(t *testing.T)  {}
GO
all_names="TestAaOne TestBbTwo TestCcThree TestDdFour TestEeFive TestFfSix"
cat > "${stub}/go" <<'SH'
#!/usr/bin/env bash
# run and list are the real go (the overlay tool is real); test -c writes a fake binary that lists what the overlay kept;
# test -n prints STUB_COMPILES compile lines. STUB_DROP and STUB_ADD change the fake binary's list; STUB_PLANT_TWICE and
# STUB_PLANT_NONE change a slice's expected.list after the real tool wrote it.
case "$1" in
  run)
    "$REAL_GO" "$@" || exit $?
    out=""
    prev=""
    for a in "$@"; do [ "$prev" != -out ] || out="$a"; prev="$a"; done
    case "$out" in
      */ov-2) [ -z "${STUB_PLANT_TWICE:-}" ] || head -1 "${out%/ov-2}/ov-1/expected.list" >> "$out/expected.list" ;;
      */ov-1) [ -z "${STUB_PLANT_NONE:-}" ] || sed -i 1d "$out/expected.list" ;;
    esac
    ;;
  test)
    case " $* " in
      *" -c "*)
        ov="" bin="" prev=""
        for a in "$@"; do
          case "$a" in -overlay=*) ov="$(dirname "${a#-overlay=}")" ;; esac
          [ "$prev" != -o ] || bin="$a"
          prev="$a"
        done
        cat > "$bin" <<BIN
#!/usr/bin/env bash
{ cat "$ov/kept.list"; [ -z "\${STUB_ADD:-}" ] || echo "\$STUB_ADD"; } | { [ -z "\${STUB_DROP:-}" ] && cat || grep -vx "\$STUB_DROP"; }
BIN
        chmod +x "$bin" ;;
      *" -n "*)
        echo "cd /fixture"
        for _ in $(seq 1 "${STUB_COMPILES:-0}"); do echo "/usr/lib/go/pkg/tool/compile -o \$WORK/b001/_pkg_.a -p fixture/internal/api ./api.go"; done
        echo "/usr/lib/go/pkg/tool/compile -o \$WORK/b002/_pkg_.a -p main ./_testmain.go" ;;
    esac ;;
  *) exec "$REAL_GO" "$@" ;;
esac
SH
chmod +x "${stub}/go"
pre() { # <args...>: ci-api-prebuild.sh in the fixture, with the stub go first on PATH; prints its log, returns its status
  (cd "${fx}" && env -u GOFLAGS PATH="${stub}:${PATH}" RUNNER_TEMP="${rt}" "${ROOT}/scripts/ci-api-prebuild.sh" "$@" 2>&1)
}
pre_with() { # <VAR=value>... <args...>: pre, with each leading VAR=value set for the run
  (while [[ "${1:-}" =~ ^[A-Z_]+= ]]; do export "$1"; shift; done; pre "$@")
}
expect_fail() { # <label> <needle> <cmd...>: the command must fail, and its output must hold <needle>
  local label="$1" needle="$2" log
  shift 2
  log="$("$@" 2>&1)" && fail "${label}: must fail, got: ${log}"
  grep -qF -- "${needle}" <<<"${log}" || fail "${label}: no '${needle}' in: ${log}"
  ok "${label}"
}
sorted() { LC_ALL=C sort "$1" | paste -sd' ' -; }

# ── --run: the happy path, then each planted defect ──────────────────────────
R='^(TestAaOne|TestBbTwo)$'
log="$(pre 2 --run "${R}" -race)" || fail "--run: should pass, got: ${log}"
ov="${rt}/api-overlay"
[ "$(sorted "${ov}/expected.list")" = "TestAaOne TestBbTwo" ] || fail "--run: expected.list is $(sorted "${ov}/expected.list")"
[ "$(sorted "${ov}/static.list")" = "$(tr ' ' '\n' <<<"${all_names}" | paste -sd' ' -)" ] || fail "--run: static.list is $(sorted "${ov}/static.list")"
[ ! -e "${ov}/full-source" ] || fail "--run: a projected run left a full-source marker"
jq -e --arg f "${fx}/internal/api/b_test.go" '.Replace[$f] != null' "${ov}/overlay.json" >/dev/null || fail "--run: overlay.json does not replace b_test.go: $(cat "${ov}/overlay.json")"
[ "$(wc -l < "${ov}/src/b_test.go")" = "$(wc -l < "${fx}/internal/api/b_test.go")" ] || fail "--run: the blanked copy changed the line count"
grep -q 'TestDdFour' "${ov}/src/b_test.go" && fail "--run: TestDdFour was not blanked"
grep -q '^func TestAaOne' "${ov}/src/a_test.go" || fail "--run: TestAaOne was blanked"
grep -q 'compiles left for the next step, testmain aside: 0' <<<"${log}" || fail "--run: no zero-compiles line in: ${log}"
ok "--run compiles only the selected tests, and the binary lists exactly them"

expect_fail "--run: a binary that lacks a kept name fails and names it" "TestBbTwo" pre_with STUB_DROP=TestBbTwo 2 --run "${R}"
expect_fail "--run: a binary that lists an unknown name fails and names it" "TestZzGhost" pre_with STUB_ADD=TestZzGhost 2 --run "${R}"
expect_fail "--run: a compile left over fails" "1 compile(s) the next step would repeat" pre_with STUB_COMPILES=1 2 --run "${R}"

# a selector the tool cannot prove Go reads as one regexp: every test compiled, the marker written, no expected.list
log="$(pre 2 --run 'TestAaOne|TestBb Two')" || fail "full source: should pass, got: ${log}"
[ -e "${ov}/full-source" ] && [ ! -e "${ov}/expected.list" ] && [ "$(sorted "${ov}/kept.list")" = "$(sorted "${ov}/static.list")" ] \
  || fail "full source: want the marker, no expected.list and every test kept"
[ "$(cat "${ov}/full-source")" = 'TestAaOne|TestBb Two' ] || fail "full source: the marker does not hold the raw selector"
ok "--run with a selector the tool cannot apply compiles every test, leaves the marker and no expected.list"
expect_fail "--run: a selector that matches no test fails" "matches no test" pre_with 2 --run '^TestNone$'

# ── --slices ─────────────────────────────────────────────────────────────────
sd="${rt}/api-slices"
expect_fail "--slices: needs WARDYN_TEST_REPORT_SPLIT_DIR" "WARDYN_TEST_REPORT_SPLIT_DIR" pre_with 2 --slices 4
log="$(pre_with WARDYN_TEST_REPORT_SPLIT_DIR="${sd}" 2 --slices 4 -race)" || fail "--slices: should pass, got: ${log}"
for i in 1 2 3 4; do [ -x "${sd}/slice-${i}.test" ] || fail "--slices: slice-${i}.test is missing"; done
[ "$(wc -l < "${sd}/slices.re")" = 4 ] || fail "--slices: slices.re is not 4 lines"
[ "$(cat "${sd}/all.list" | paste -sd' ' -)" = "$(sorted "${sd}/static.list")" ] || fail "--slices: all.list is not the static list"
[ "$(grep -c 'internal/api test compile, slice [1-4] of 4' <<<"${log}")" = 4 ] || fail "--slices: want four slice notices in: ${log}"
ok "--slices compiles four binaries that together list every test once"
expect_fail "--slices: a name in two slices fails and names it" "a test is in two slices" pre_with STUB_PLANT_TWICE=1 WARDYN_TEST_REPORT_SPLIT_DIR="${sd}" 2 --slices 4
expect_fail "--slices: a name in no slice fails and names it" "a test is in no slice::Test" pre_with STUB_PLANT_NONE=1 WARDYN_TEST_REPORT_SPLIT_DIR="${sd}" 2 --slices 4
expect_fail "--slices: a slice binary that lacks a name fails and names it" "TestEeFive" pre_with STUB_DROP=TestEeFive WARDYN_TEST_REPORT_SPLIT_DIR="${sd}" 2 --slices 4

# ── make_run.py ──────────────────────────────────────────────────────────────
mr="${ROOT}/scripts/lib/make_run.py"
[ "$(printf '%s\n' "go test -run 'A|B' ./internal/api/..." "echo go test ./internal/api/" | python3 -I "${mr}" ./internal/api)" = "A|B" ] || fail "make_run.py: one -run line"
[ "$(printf '%s\n' "go test -run=X ./internal/api" "go test -v -run 'Y' ./internal/api/... ./cmd/wardynd/..." | python3 -I "${mr}" ./internal/api)" = "(X)|(Y)" ] || fail "make_run.py: two lines"
ok "make_run.py reads the -run of each naming line, and skips echo"
expect_fail "make_run.py: a naming line with no -run fails" "has no -run" bash -c "echo 'go test ./internal/api/...' | python3 -I '${mr}' ./internal/api"
expect_fail "make_run.py: no line names the package" "no line of the dry run names" bash -c "echo 'go test -run X ./cmd/...' | python3 -I '${mr}' ./internal/api"
expect_fail "make_run.py: a line that will not split fails" "cannot split" bash -c "echo \"go test -run 'X ./internal/api\" | python3 -I '${mr}' ./internal/api"

# ── api-actions.sh ───────────────────────────────────────────────────────────
aa="${ROOT}/scripts/lib/api-actions.sh"
P=github.com/cjohnstoniv/wardyn/internal/api
ev() { printf '{"Action":"%s","Package":"%s","Test":"%s"}\n' "$1" "$2" "$3"; }
{ ev pass "${P}" TestOne; ev skip "${P}" TestTwo; ev pass "${P}" TestOne/sub; ev fail "${P}" TestThree; ev pass other/pkg TestOther; ev output "${P}" TestOne; } > "${tmp}/good.json"
"${aa}" json "${tmp}/good.json" "${tmp}/good.tsv" || fail "api-actions.sh json: the good stream must pass"
[ "$(paste -sd',' "${tmp}/good.tsv")" = "$(printf 'TestOne\tPASS,TestThree\tFAIL,TestTwo\tSKIP')" ] || fail "api-actions.sh json: records are $(paste -sd',' "${tmp}/good.tsv")"
: > "${tmp}/empty"
printf '{"Action":"pass"\n' > "${tmp}/corrupt.json"
ev pass other/pkg TestOther > "${tmp}/other.json"
expect_fail "api-actions.sh json: a missing file fails" "missing or empty" "${aa}" json "${tmp}/nope.json" "${tmp}/o.tsv"
expect_fail "api-actions.sh json: an empty file fails" "missing or empty" "${aa}" json "${tmp}/empty" "${tmp}/o.tsv"
expect_fail "api-actions.sh json: corrupt JSON fails" "not a readable go test -json stream" "${aa}" json "${tmp}/corrupt.json" "${tmp}/o.tsv"
expect_fail "api-actions.sh json: another package's events only fail" "no internal/api top-level test outcome" "${aa}" json "${tmp}/other.json" "${tmp}/o.tsv"
ok "api-actions.sh json: only top-level internal/api outcomes count"
{ echo '=== RUN   TestOne'; echo '--- PASS: TestOne (0.01s)'; echo '    --- PASS: TestOne/sub (0.00s)'; echo '--- SKIP: TestTwo (0.00s)'; echo "ok  	${P}	0.5s"; } > "${tmp}/a.log"
sed 's/(0.01s)/(7.30s)/; s/0.5s/9.9s/' "${tmp}/a.log" > "${tmp}/b.log"
"${aa}" v "${tmp}/a.log" "${tmp}/a.tsv" && "${aa}" v "${tmp}/b.log" "${tmp}/b.tsv" || fail "api-actions.sh v: a good log must pass"
cmp -s "${tmp}/a.tsv" "${tmp}/b.tsv" && [ "$(paste -sd',' "${tmp}/a.tsv")" = "$(printf 'TestOne\tPASS,TestTwo\tSKIP')" ] || fail "api-actions.sh v: two logs that differ in elapsed times must give one result"
ok "api-actions.sh v: no subtest and no elapsed time reaches the result"
printf '    --- PASS: TestOne/sub (0.00s)\nok  \t%s\t0.5s\n' "${P}" > "${tmp}/sub.log"
grep -v '^ok' "${tmp}/a.log" > "${tmp}/cut.log"
expect_fail "api-actions.sh v: a missing log fails" "missing or empty" "${aa}" v "${tmp}/nope.log" "${tmp}/o.tsv"
expect_fail "api-actions.sh v: a log with no package line fails" "cut short" "${aa}" v "${tmp}/cut.log" "${tmp}/o.tsv"
expect_fail "api-actions.sh v: a log with only indented subtest lines fails" "no internal/api top-level test outcome" "${aa}" v "${tmp}/sub.log" "${tmp}/o.tsv"
"${aa}" json "${tmp}/good.json" "${tmp}/g1.tsv"
{ ev pass "${P}" TestOne; ev pass "${P}" TestTwo; } > "${tmp}/other-head.json"
"${aa}" json "${tmp}/other-head.json" "${tmp}/g2.tsv"
diff "${tmp}/g1.tsv" "${tmp}/g2.tsv" >/dev/null && fail "diff of two differing json outputs must exit 1"
ok "diff of two differing json outputs exits 1"

# ── the oracle scripts the workflows run ─────────────────────────────────────
ov2="${tmp}/ov"
mkdir -p "${ov2}" "${tmp}/rep"
printf 'TestOne\nTestTwo\nTestQuar\nBenchmarkX\n' > "${ov2}/expected.list"
printf 'x | TestQuar | #1 | @o | 2099-01-01\n' > "${tmp}/quar.txt"
pgo() { WARDYN_GO_QUARANTINE="${tmp}/quar.txt" "${ROOT}/scripts/ci-api-pg-outcomes.sh" "${tmp}/rep" "$1"; }
{ ev pass "${P}" TestOne; ev pass "${P}" TestTwo; } > "${tmp}/rep/test-output.json"
pgo "${ov2}" >/dev/null 2>&1 || fail "pg oracle: every selected test reported (a quarantined and a benchmark name aside) must pass"
cmp -s "${ov2}/expected.list" "${tmp}/rep/api-expected.list" || fail "pg oracle: expected.list was not copied beside the report"
ok "pg oracle: passes when every selected test has an outcome"
ev pass "${P}" TestOne > "${tmp}/rep/test-output.json"
expect_fail "pg oracle: a selected test with no outcome fails and names it" "TestTwo" pgo "${ov2}"
rm "${ov2}/expected.list"
{ ev pass "${P}" TestOne; ev pass "${P}" TestTwo; } > "${tmp}/rep/test-output.json"
expect_fail "pg oracle: a projected run whose expected.list is missing fails" "expected.list missing or empty" pgo "${ov2}"
: > "${ov2}/expected.list"
expect_fail "pg oracle: an empty expected.list fails" "expected.list missing or empty" pgo "${ov2}"
printf 'TestOne|TestTwo' > "${ov2}/full-source"
o=$(pgo "${ov2}" 2>&1) && grep -q 'compiled in full' <<<"${o}" || fail "pg oracle: the full-source branch does not say so"
: > "${tmp}/rep/test-output.json"
expect_fail "pg oracle: with the full-source marker, an empty report fails" "missing or empty" pgo "${ov2}"
rm "${ov2}/full-source"

LIVE=TestProviderSubscriptionDocker_PerPersonCaptureAndRunIsolation
printf '%s\nTestProviderSubscriptionDocker_Other\n' "${LIVE}" > "${ov2}/expected.list"
{ echo "prebuild noise"; echo "--- PASS: ${LIVE} (1.2s)"; echo "--- PASS: TestProviderSubscriptionDocker_Other (0.1s)"; echo "ok  	${P}	3s"; } > "${tmp}/prov.log"
pvo() { "${ROOT}/scripts/ci-api-provider-ran.sh" "${tmp}/prov.log" "${ov2}" "${tmp}"; }
pvo >/dev/null 2>&1 || fail "provider oracle: both tests passed must pass"
grep -q 'checked names and outcomes' "${tmp}/prov.log" || fail "provider oracle: the checked outcomes were not appended to the log"
ok "provider oracle: passes when every selected test passed, and logs what it checked"
{ echo "--- SKIP: ${LIVE} (0.0s)"; echo "--- PASS: TestProviderSubscriptionDocker_Other (0.1s)"; echo "ok  	${P}	3s"; } > "${tmp}/prov.log"
expect_fail "provider oracle: a SKIP of the live test fails" "did not PASS" pvo
{ echo "--- PASS: ${LIVE} (0.0s)"; echo "--- PASS: TestProviderSubscriptionDocker_Other (0.1s)"; echo "--- PASS: TestUnselected (0.1s)"; echo "ok  	${P}	3s"; } > "${tmp}/prov.log"
expect_fail "provider oracle: an unselected test that ran fails" "did not PASS" pvo
{ echo "--- PASS: ${LIVE} (0.0s)"; echo "FAIL	${P}"; } > "${tmp}/prov.log"
expect_fail "provider oracle: a selected test that never ran fails" "did not PASS" pvo
{ echo "--- PASS: TestProviderSubscriptionDocker_Other (0.1s)"; echo "ok  	${P}	3s"; } > "${tmp}/prov.log"
printf 'TestProviderSubscriptionDocker_Other\n' > "${ov2}/expected.list"
expect_fail "provider oracle: a selection without the live test fails" "the live test is not selected" pvo
rm "${ov2}/expected.list"
expect_fail "provider oracle: a projected run whose expected.list is missing fails" "expected.list missing or empty" pvo
: > "${ov2}/expected.list"
expect_fail "provider oracle: an empty expected.list fails" "expected.list missing or empty" pvo
printf 'x' > "${ov2}/full-source"
{ echo "--- PASS: ${LIVE} (0.0s)"; echo "ok  	${P}	3s"; } > "${tmp}/prov.log"
pvo >/dev/null 2>&1 || fail "provider oracle: with the full-source marker, the log's own passes must stand"
: > "${tmp}/prov.log"
expect_fail "provider oracle: with the full-source marker, an empty log fails" "missing or empty" pvo
echo "test-ci-api-prebuild: PASS"
