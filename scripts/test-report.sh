#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0

# Run a Go test suite and emit detailed reports under test/reports/go/<suite>/:
#   - test-output.json  : raw go test -json event stream
#   - cover.out         : coverage profile
#   - coverage.html     : HTML coverage (go tool cover)
#   - coverage-func.txt : per-func coverage + total
#
# Usage:
#   scripts/test-report.sh <suite-name> [go test args/pkgs...]
# Examples:
#   scripts/test-report.sh unit ./...
#   scripts/test-report.sh docker -tags docker ./internal/runner/...
#
# Honors env: GOFLAGS, WARDYN_TEST_PG, WARDYN_TEST_DOCKER, WARDYN_TEST_K8S (passed through to go test).
# WARDYN_TEST_REPORT_NAME renames the report directory only (the suite name still scopes the skip floor).
# WARDYN_TEST_REPORT_COVER=0 drops the coverage flags (and the three coverage files).
# WARDYN_TEST_REPORT_TAIL=<n> echoes the last n output lines of each failing test into the log (default 8); a failing
# test's -race report ("WARNING: DATA RACE" to the closing "=================="), 200 lines at most, is echoed first.
# test/go-quarantine.txt (WARDYN_GO_QUARANTINE overrides the path) lists the flaky Go tests every suite
# skips with `go test -skip`; the file is validated first and an expired or malformed entry exits 1.
# Its format and rules are the ones in ui/e2e/quarantine.txt (scripts/lib/e2e-quarantine.sh).
# Exit code mirrors the test run (non-zero if any test failed).
# WARDYN_TEST_REPORT_SPLIT_DIR=<dir> and WARDYN_TEST_REPORT_SPLIT_PKG=<an import path> run that package as concurrent
# slices of prebuilt test binaries, beside `go test` over every other package; only -race, -tags and ./... may be passed
# then. The directory holds what `scripts/ci-api-prebuild.sh --slices N` writes (ci.yml's go job): slices.re (one
# `-test.run` pattern per line, so N is its line count), all.list (every top-level test) and slice-<i>.test, each binary
# built with this run's build and coverage flags and holding only slice i's tests. Every name in all.list must be
# selected by exactly one slice and must report an outcome there (scripts/lib/test_slices.py), or the suite fails.
# A directory from `--slices N --part I/P` (ci.yml's go legs, one job per part) also holds slices.run, the slices this
# part runs (only those binaries exist), and others.run: yes runs every other package beside them, no runs only the
# slices. all.list is then the names this part selects, and the skip floors leave a name another part runs to that part.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SUITE="${1:?usage: test-report.sh <suite> [go test args...]}"
shift
PKGS=("$@")
if [ ${#PKGS[@]} -eq 0 ]; then PKGS=("./..."); fi

SPLIT_DIR="${WARDYN_TEST_REPORT_SPLIT_DIR:-}"
SPLIT_PKG="${WARDYN_TEST_REPORT_SPLIT_PKG:-}"
if [ -n "$SPLIT_DIR" ]; then
  split_die() { echo ">> SPLIT: $*" >&2; exit 2; }
  [ -n "$SPLIT_PKG" ] || split_die "WARDYN_TEST_REPORT_SPLIT_DIR is set without WARDYN_TEST_REPORT_SPLIT_PKG"
  [ -d "$SPLIT_DIR" ] || split_die "$SPLIT_DIR is not a directory (did the prebuild run?)"
  SPLIT_DIR="$(cd "$SPLIT_DIR" && pwd)"
  [ -s "$SPLIT_DIR/slices.re" ] && [ -s "$SPLIT_DIR/all.list" ] || split_die "$SPLIT_DIR has no slices.re or all.list (did the prebuild run?)"
  SPLIT_N="$(wc -l < "$SPLIT_DIR/slices.re")"
  # The slices this run runs, and whether every other package runs beside them: all of them and yes, or one part's.
  SPLIT_RUN="$(seq 1 "$SPLIT_N")" SPLIT_OTHERS=yes SPLIT_PART=0
  if [ -e "$SPLIT_DIR/slices.run" ] || [ -e "$SPLIT_DIR/others.run" ]; then
    SPLIT_PART=1
    SPLIT_RUN="$(cat "$SPLIT_DIR/slices.run" 2>/dev/null)" || split_die "$SPLIT_DIR has others.run but no slices.run"
    SPLIT_OTHERS="$(cat "$SPLIT_DIR/others.run" 2>/dev/null)" || split_die "$SPLIT_DIR has slices.run but no others.run"
    case "$SPLIT_OTHERS" in yes | no) ;; *) split_die "$SPLIT_DIR/others.run is '$SPLIT_OTHERS', not yes or no" ;; esac
    [ -n "$SPLIT_RUN" ] || split_die "$SPLIT_DIR/slices.run is empty"
    for i in $SPLIT_RUN; do
      [[ "$i" =~ ^[1-9][0-9]*$ ]] && [ "$i" -le "$SPLIT_N" ] || split_die "$SPLIT_DIR/slices.run names slice '$i' of $SPLIT_N"
    done
    [ -s "$SPLIT_DIR/static.list" ] || split_die "$SPLIT_DIR has no static.list, which a part's skip floors read"
  fi
  for i in $SPLIT_RUN; do
    [ -x "$SPLIT_DIR/slice-$i.test" ] || split_die "$SPLIT_DIR/slice-$i.test is not an executable test binary (did the prebuild run?)"
  done
  command -v python3 >/dev/null 2>&1 || split_die "python3 is needed to split $SPLIT_PKG"
  split_tags="" split_args=() split_want=0 split_all=0
  for a in "${PKGS[@]}"; do
    if [ "$split_want" = 1 ]; then split_tags="$a"; split_args+=("$a"); split_want=0; continue; fi
    case "$a" in
      -race) split_args+=("$a") ;;
      -tags) split_args+=("$a"); split_want=1 ;;
      -tags=*) split_tags="${a#-tags=}"; split_args+=("$a") ;;
      ./...) split_all=1 ;;
      *) split_die "only -race, -tags and ./... may be passed with a split, not '$a'" ;;
    esac
  done
  [ "$split_all" = 1 ] || split_die "a split runs the whole module: pass ./..."
  split_pkgs="$(go list -f '{{.ImportPath}}' ${split_tags:+-tags "$split_tags"} ./...)" || split_die "go list ./... failed"
  grep -qxF "$SPLIT_PKG" <<<"$split_pkgs" || split_die "$SPLIT_PKG is not one of this run's packages"
  mapfile -t split_rest < <(grep -vxF "$SPLIT_PKG" <<<"$split_pkgs")
  [ "${#split_rest[@]}" -gt 0 ] || split_die "no package is left to run beside $SPLIT_PKG"
  if [ "$SPLIT_OTHERS" = yes ]; then
    PKGS=("${split_args[@]}" "${split_rest[@]}")
  else
    PKGS=("${split_args[@]}" "$SPLIT_PKG")
  fi
  SPLIT_PKGDIR="$(go list -f '{{.Dir}}' ${split_tags:+-tags "$split_tags"} "$SPLIT_PKG")" || split_die "go list $SPLIT_PKG failed"
fi

OUT="$ROOT/test/reports/go/${WARDYN_TEST_REPORT_NAME:-$SUITE}"
mkdir -p "$OUT"

# ── flaky-test quarantine ────────────────────────────────────────────────────
# Validated before anything runs: a list that is expired, malformed or unreadable
# fails the suite, so a quarantine can never silently outlive its 14 days.
# Entries: <package> | <TestName[/subtest]> | #issue | @owner | YYYY-MM-DD. The name
# is matched by `go test -skip` across every package of the run (the package field
# is for the reader), each /-separated element anchored: Test$ skips Test and its
# subtests, Test/sub skips only that subtest.
. "$ROOT/scripts/lib/e2e-quarantine.sh"
QUARANTINE_FILE="${WARDYN_GO_QUARANTINE:-$ROOT/test/go-quarantine.txt}"
quarantine_validate "$QUARANTINE_FILE" "$(date -u +%F)" >&2 || exit 1
QUARANTINED="$(awk -F' [|] ' '$0 !~ /^[ \t]*#/ && NF == 5 { for (i = 1; i <= 5; i++) gsub(/^[ \t]+|[ \t]+$/, "", $i); print $1 " " $2 " " $3 " " $4 " until " $5 }' "$QUARANTINE_FILE")"
# WARDYN_TEST_REPORT_SKIP: a space-separated list of test names the caller runs elsewhere (a job of its own);
# each goes through the same escape-and-anchor as a quarantine entry and is skipped the same way, with a banner.
SKIP_NAMES=()
read -ra SKIP_NAMES <<<"${WARDYN_TEST_REPORT_SKIP:-}"
SKIP_ARGS=()
if [ -n "$QUARANTINED" ] || [ "${#SKIP_NAMES[@]}" -gt 0 ]; then
  SKIP_RE="$({ awk -F' [|] ' '$0 !~ /^[ \t]*#/ && NF == 5 { gsub(/^[ \t]+|[ \t]+$/, "", $2); print $2 }' "$QUARANTINE_FILE"
      [ "${#SKIP_NAMES[@]}" -eq 0 ] || printf '%s\n' "${SKIP_NAMES[@]}"; } \
    | while IFS= read -r name; do
        out=""
        IFS=/ read -ra parts <<<"$name"
        for part in "${parts[@]}"; do
          out="$out/^$(printf '%s' "$part" | sed 's/[][\.*^$+?(){}|]/\\&/g')\$"
        done
        printf '%s|' "${out#/}"
      done)"
  SKIP_ARGS=(-skip "${SKIP_RE%|}")
fi
if [ -n "$QUARANTINED" ]; then
  echo ">> QUARANTINED, skipped by go test -skip (fix the test and delete the line, ${QUARANTINE_FILE#"$ROOT"/}):"
  printf '>>   %s\n' "$QUARANTINED"
fi
if [ "${#SKIP_NAMES[@]}" -gt 0 ]; then
  echo ">> SKIPPED by WARDYN_TEST_REPORT_SKIP, run by another job:"
  printf '>>   %s\n' "${SKIP_NAMES[@]}"
fi

echo ">> running suite '$SUITE': go test -json $(echo "${PKGS[*]}" | cut -c1-300)"
# -coverprofile with atomic mode; -coverpkg=./... so coverage counts calls
# from any package in the module, not just calls from within the same
# package as the covered code (module-wide instrumentation regardless of
# which PKGS are under test). Capture the JSON stream to a file.
# The live-substrate suites (conformance, envbuild) turn coverage off: nobody
# reads their profile, and instrumenting the whole module is compile time spent
# inside the CI job's own timeout.
# -timeout 40m, not go's 10m per-package default: internal/api's PG suite alone runs about 10 minutes
# on a hosted runner, and a -timeout expiry is a panic that discards every verdict already produced.
# The job's timeout-minutes is the real bound; a suite's own -timeout in PKGS comes later and wins.
if [ -z "$SPLIT_DIR" ]; then
if [ "${WARDYN_TEST_REPORT_COVER:-1}" = "0" ]; then
  rm -f "$OUT/cover.out" "$OUT/coverage.html" "$OUT/coverage-func.txt"
  go test -json -timeout 40m ${SKIP_ARGS[@]+"${SKIP_ARGS[@]}"} "${PKGS[@]}" > "$OUT/test-output.json"
else
  go test -json -timeout 40m -covermode=atomic -coverprofile="$OUT/cover.out" -coverpkg=./... ${SKIP_ARGS[@]+"${SKIP_ARGS[@]}"} "${PKGS[@]}" > "$OUT/test-output.json"
fi
GO_EXIT=$?
else
  # The slices run each prebuilt binary as cmd/go would: from the package directory, through test2json, with
  # -test.paniconexit0, its own coverage directory and GOROOT/bin first on PATH (go1.27 cmd/go/internal/test).
  rm -f "$OUT"/split-*
  cp "$SPLIT_DIR/all.list" "$OUT/split-all.list"
  mapfile -t split_re < "$SPLIT_DIR/slices.re"
  [ "${#split_re[@]}" = "$SPLIT_N" ] || { echo ">> SPLIT: wanted $SPLIT_N slice patterns, got ${#split_re[@]}" >&2; exit 1; }
  for i in $SPLIT_RUN; do
    (cd "$SPLIT_PKGDIR" && "$SPLIT_DIR/slice-$i.test" -test.list="${split_re[$((i - 1))]}") > "$OUT/split-$i.list" \
      || { echo ">> SPLIT: $SPLIT_DIR/slice-$i.test -test.list failed" >&2; exit 1; }
  done
  split_pids=()
  if [ "$SPLIT_OTHERS" = no ]; then
    # Only the slices: their streams and profiles are the whole report.
    rm -f "$OUT/cover.out" "$OUT/coverage.html" "$OUT/coverage-func.txt"
    : > "$OUT/test-output.json"
  elif [ "${WARDYN_TEST_REPORT_COVER:-1}" = "0" ]; then
    rm -f "$OUT/cover.out" "$OUT/coverage.html" "$OUT/coverage-func.txt"
    go test -json -timeout 40m ${SKIP_ARGS[@]+"${SKIP_ARGS[@]}"} "${PKGS[@]}" > "$OUT/test-output.json" &
    split_pids+=("$!")
  else
    go test -json -timeout 40m -covermode=atomic -coverprofile="$OUT/cover.out" -coverpkg=./... ${SKIP_ARGS[@]+"${SKIP_ARGS[@]}"} "${PKGS[@]}" > "$OUT/test-output.json" &
    split_pids+=("$!")
  fi
  split_gcd=()
  split_path="$(go env GOROOT)/bin:$PATH"
  for i in $SPLIT_RUN; do
    gcd="$(mktemp -d)"
    split_gcd+=("$gcd")
    flags=(-test.v=test2json -test.paniconexit0 -test.timeout=40m -test.run="${split_re[$((i - 1))]}")
    [ "${#SKIP_ARGS[@]}" -eq 0 ] || flags+=(-test.skip="${SKIP_ARGS[1]}")
    [ "${WARDYN_TEST_REPORT_COVER:-1}" = "0" ] || flags+=(-test.gocoverdir="$gcd" -test.coverprofile="$OUT/split-$i.cover.out")
    (cd "$SPLIT_PKGDIR" && PATH="$split_path" GOCOVERDIR="$gcd" go tool test2json -t -p "$SPLIT_PKG" "$SPLIT_DIR/slice-$i.test" "${flags[@]}") \
      > "$OUT/split-$i.json" &
    split_pids+=("$!")
  done
  GO_EXIT=0
  for p in "${split_pids[@]}"; do wait "$p" || GO_EXIT=1; done
  rm -rf "${split_gcd[@]}"
  for i in $SPLIT_RUN; do
    cat "$OUT/split-$i.json" >> "$OUT/test-output.json"
    if [ "${WARDYN_TEST_REPORT_COVER:-1}" != "0" ]; then
      f="$OUT/split-$i.cover.out"
      if [ -s "$f" ] && [ "$(head -1 "$f")" = "mode: atomic" ]; then
        # go test's own merge: every profile after the first loses its mode line (cmd/go/internal/test/cover.go).
        # A part that runs only its slices has no go test profile, so its first slice's is the first profile.
        if [ -s "$OUT/cover.out" ]; then tail -n +2 "$f" >> "$OUT/cover.out"; elif [ "$SPLIT_OTHERS" = no ]; then cp "$f" "$OUT/cover.out"; fi
      else
        echo ">> SPLIT: slice $i of $SPLIT_PKG wrote no atomic coverage profile" >&2
        GO_EXIT=1
      fi
      rm -f "$f"
    fi
  done
  awk -F' [|] ' '$0 !~ /^[ \t]*#/ && NF == 5 { gsub(/^[ \t]+|[ \t]+$/, "", $2); if ($2 !~ /\//) print $2 }' \
    "$QUARANTINE_FILE" > "$OUT/split-skipped.list"
  # A name skipped through WARDYN_TEST_REPORT_SKIP is absent on purpose, as a quarantined one is.
  for name in ${SKIP_NAMES[@]+"${SKIP_NAMES[@]}"}; do
    case "$name" in */*) ;; *) echo "$name" >> "$OUT/split-skipped.list" ;; esac
  done
  split_pairs=()
  for i in $SPLIT_RUN; do split_pairs+=("$OUT/split-$i.list,$OUT/split-$i.json,$i"); done
  if [ "$SPLIT_PART" = 1 ]; then
    echo ">> $SPLIT_PKG as slices $(echo $SPLIT_RUN) of $SPLIT_N of the binaries in $SPLIT_DIR (the other slices run in another job); every other package: $SPLIT_OTHERS"
  else
    echo ">> $SPLIT_PKG as $SPLIT_N slices of the binaries in $SPLIT_DIR"
  fi
  python3 -I "$ROOT/scripts/lib/test_slices.py" check "$OUT/split-all.list" "$OUT/split-skipped.list" "${split_pairs[@]}" \
    || GO_EXIT=1
  rm -f "$OUT"/split-*.json
fi


# ── name the failure ─────────────────────────────────────────────────────────
# G11: a red `build`/`test-pg` job used to say only `make: *** [Makefile:195:
# test-report] Error 1` — the failing test names and any compiler output were
# visible only in the uploaded JSON artifact (gh run download -n
# go-test-reports). Surface both directly in the job log on a red run: a
# named test failure (e.g. an ordinary t.Fatalf, which the compact `go test`
# summary line never echoes) prints its own last few output lines right under
# its name (#1209), and any package that failed with no failing test to name
# (a -timeout panic, a panic in init, os.Exit or a failure in TestMain) prints
# its package name and the panic, or else its last few output lines.
# A -race failure echoes its "WARNING: DATA RACE" blocks first, since its last
# lines no longer hold the access stacks. A package whose test binary exited
# while a test ran (os.Exit inside a test, as the pool guard's) is listed under
# "failed outside any named test" too, beside its named failures, with that
# test's name and its last 200 lines: the exit skipped every later test.
if [ "$GO_EXIT" -ne 0 ] && [ -s "$OUT/test-output.json" ] && command -v python3 >/dev/null 2>&1; then
  python3 - "$OUT/test-output.json" >&2 <<'PYEOF'
import json
import os
import sys
from collections import deque

fails = set()
build_output = {}  # ImportPath -> [Output, ...], buffered until we see build-fail
build_fails = {}   # ImportPath -> [Output, ...]
pkg_fails = set()  # Package: failed with no Test and not a build failure
tail = {}          # Package -> its last few output lines
test_out = {}      # (Package, Test) -> that test's last output lines as (n, line), n counting its lines from 1 (#1209)
race = {}          # (Package, Test) -> that test's "WARNING: DATA RACE" blocks as (n, line), LONG lines at most
in_race = set()    # (Package, Test) whose output is inside a race block
count = {}         # (Package, Test) -> how many output lines that test has had
running = {}       # Package -> the tests that started and are neither ended (pass, fail or skip) nor paused
exited = {}        # Package -> the tests still running when its test binary ended: it exited inside them
panics = {}        # Package -> its first `panic:` line and the lines after it
panic_test = {}    # Package -> the test that panic was attributed to, if any
TEST_TAIL = int(os.environ.get("WARDYN_TEST_REPORT_TAIL") or 8)
# The most lines echoed for a failing test's race blocks, and for a test its binary exited inside: a race report
# holds two access stacks and two creation stacks, and an exit's cause (a guard's message and its stacks) sits
# just before the exit.
LONG = 200
REPORT = os.path.basename(sys.argv[1])


def emit(out):
    sys.stdout.write(">>     " + out if out.endswith("\n") else ">>     " + out + "\n")


def last(buf, k):
    """The last k entries of buf; none when k is 0."""
    buf = list(buf)
    return buf[len(buf) - min(k, len(buf)):]


with open(sys.argv[1]) as f:
    for line in f:
        line = line.strip()
        if not line:
            continue
        try:
            ev = json.loads(line)
        except ValueError:
            continue  # a non-JSON line (e.g. `go test` itself failed to start)
        action = ev.get("Action")
        pkg, test = ev.get("Package", ""), ev.get("Test", "")
        if action == "build-output":
            build_output.setdefault(ev.get("ImportPath", ""), []).append(ev.get("Output", ""))
        elif action == "build-fail":
            ip = ev.get("ImportPath", "")
            build_fails[ip] = build_output.get(ip, [])
        elif action in ("run", "cont") and test:
            running.setdefault(pkg, set()).add(test)
        elif action == "pause" and test:
            running.get(pkg, set()).discard(test)
        elif action == "output" and pkg:
            out = ev.get("Output", "")
            tail.setdefault(pkg, deque(maxlen=8)).append(out)
            if test:
                key = (pkg, test)
                n = count[key] = count.get(key, 0) + 1
                test_out.setdefault(key, deque(maxlen=max(TEST_TAIL, LONG))).append((n, out))
                # A -race failure names its cause in each "WARNING: DATA RACE" block, from that line to
                # the closing "==================", which a test's last lines no longer hold.
                text = out.rstrip("\n")
                if text == "WARNING: DATA RACE":
                    in_race.add(key)
                if key in in_race:
                    block = race.setdefault(key, [])
                    if len(block) < LONG:
                        block.append((n, out))
                    if text == "==================":
                        in_race.discard(key)
            # A -timeout panic is attributed to the running test but emits no
            # fail event for it, and its last lines are goroutine frames: the
            # `panic:` line and the ones after it are what name the cause.
            if pkg not in panics and out.startswith("panic: "):
                panics[pkg] = [out]
                panic_test[pkg] = test
            elif pkg in panics and len(panics[pkg]) < 8:
                panics[pkg].append(out)
        elif action in ("pass", "skip", "fail") and test:
            running.get(pkg, set()).discard(test)
            if action == "fail":
                fails.add((pkg, test))
            else:
                # Only a failing test's lines are echoed: a passed or skipped one's are dropped.
                for kept in (test_out, race, count):
                    kept.pop((pkg, test), None)
                in_race.discard((pkg, test))
        elif action == "fail" and not ev.get("FailedBuild"):
            pkg_fails.add(pkg)
            # A test that started and never ended was running when the binary exited (os.Exit or a
            # crash inside it): test2json gives it no end event, and the package's fail is all that comes.
            if running.get(pkg) and (pkg, panic_test.get(pkg)) not in fails:
                exited[pkg] = sorted(set(exited.get(pkg, [])) | running[pkg])
            running.pop(pkg, None)
        elif action == "pass" and not test:
            running.pop(pkg, None)

if fails:
    print(">> failing tests:")
    for pkg, test in sorted(fails):
        print(f">>   {pkg} {test}")
        block = race.get((pkg, test), [])
        for _, out in block:
            emit(out)
        after = block[-1][0] if block else 0
        lines = [(n, out) for n, out in last(test_out.get((pkg, test), []), TEST_TAIL) if n > after]
        if block and lines and lines[0][0] > after + 1:
            print(f">>     ... {lines[0][0] - after - 1} lines cut (the whole output is in {REPORT})")
        for _, out in lines:
            emit(out)

if build_fails:
    print(">> failed to build:")
    for ip, lines in sorted(build_fails.items()):
        print(f">>   {ip}")
        for out in lines:
            emit(out)

named_fail_pkgs = {pkg for pkg, _ in fails}
# An ordinary panic in a test fails that test, already named above; a -timeout
# panic fails no test, so it still needs its package listed here. So does a
# binary that exited inside a test: the exit skipped every later test.
orphan_panics = {p for p in panics if (p, panic_test[p]) not in fails}
unnamed = sorted(p for p in pkg_fails if p in orphan_panics or p in exited or p not in named_fail_pkgs)
if unnamed:
    print(">> failed outside any named test:")
    for pkg in unnamed:
        if pkg in exited and pkg not in orphan_panics:
            print(f">>   {pkg} (the test binary exited while {', '.join(exited[pkg])} ran)")
            for test in exited[pkg]:
                lines = last(test_out.get((pkg, test), []), LONG)
                if lines and lines[0][0] > 1:
                    print(f">>     ... {lines[0][0] - 1} earlier lines of {test} cut (the whole output is in {REPORT})")
                for _, out in lines:
                    emit(out)
            continue
        print(f">>   {pkg}")
        for out in panics.get(pkg) or tail.get(pkg, []):
            emit(out)
PYEOF
fi

# Coverage artifacts (best-effort; cover.out may be absent if build failed).
if [ -s "$OUT/cover.out" ]; then
  go tool cover -func="$OUT/cover.out" > "$OUT/coverage-func.txt" 2>/dev/null
  go tool cover -html="$OUT/cover.out" -o "$OUT/coverage.html" 2>/dev/null
  TOTAL=$(grep -E "^total:" "$OUT/coverage-func.txt" | awk '{print $NF}')
  echo ">> coverage total: ${TOTAL:-n/a}"
fi

# ── the skip floor ───────────────────────────────────────────────────────────
# A test that SKIPS produces `--- SKIP` -> `ok` -> exit 0, and everything above
# grades on the exit code alone. So a probe that quietly stopped running looked
# exactly like a probe that passed, and the invariant it proves - e.g. that
# audit_events is append-only, or that a sandbox really has no default route -
# was unfalsifiable from CI's own output.
#
# NAMED, not "no skips anywhere": a suite legitimately skips what its lane
# cannot provide (no Docker, no cluster). The floor covers the tests whose
# whole purpose is to be falsifiable proof, declared by calling
# testfloor.Mark(t, "<suite>") as the first line of the test func — NOT matched
# by test NAME. A name regex here used to couple the floor to a string that had
# nothing to do with the invariant: renaming the test silently emptied the set
# unless the rename and this script moved together. The marker lives in the
# test body, so a rename is safe and the floor still finds the same probes.
#
# Every suite (unit, pg, docker, k8s) carries its own probes. The one
# exception: the pg suite's floor applies only when the lane actually declared
# a database (WARDYN_TEST_PG set); with it unset there is no substrate, and
# skipping what the environment genuinely cannot provide is the one sanctioned
# skip.
DECLARE_FLOOR=1
if [ "$SUITE" = "pg" ] && [ -z "${WARDYN_TEST_PG:-}" ]; then
  DECLARE_FLOOR=0
fi
if [ -n "${WARDYN_TEST_REPORT_SKIP_FLOOR:-}" ]; then
  DECLARE_FLOOR=0
fi
# conformance-docker, conformance-k8s, conformance-vm, envbuild and l0-docker have no testfloor.Mark
# probes of their own (see the REQUIRE_ALL floor right below, which is their
# equivalent) — the testfloor.Mark floor further down must not run for them,
# or it would read "no package suite tested calls testfloor.Mark" as a red
# floor instead of a floor that simply lives elsewhere.
case "$SUITE" in
  conformance-docker | conformance-k8s | conformance-vm | envbuild | l0-docker) DECLARE_FLOOR=0 ;;
esac

# T-08 (G9): conformance and envbuild have no must-pass floor at all today —
# their Makefile targets call `go test` directly, never through this script —
# and their falsifiable cases are exactly the ones a capability flip or an
# unset probe silently turns into a SKIP that never reddens the job (see
# conformance.go's DefaultRouteProbe/RecordingProbe skip sites). Named by
# subtest so a rename cannot quietly empty the set, same law as the
# testfloor.Mark floor below — these three suites' must-pass cases are
# specific subtests of a single shared Test func (TestConformanceDocker,
# TestConformanceK8s), not distinct top-level funcs a source scan can find,
# so they get their own name-list floor instead of a Mark call.
# WARDYN_TEST_DOCKER/WARDYN_TEST_K8S gate whether the real driver ran at all —
# a lane without them declared has no substrate, same as the pg floor's
# default-off shape. WARDYN_TEST_REPORT_SKIP_FLOOR silences this floor too.
# Exact names, not a pattern: EVERY one must pass (checked below), so dropping
# or renaming one case reddens the job even while the others still match.
# The PlacementRouting cases cannot skip here: these substrates advertise CC1 (the k8s suite, plus at most the one class
# a leg pins; no Kata on CI), and the remote suite supplies the offline runner.
# FreezeAgentOnlyAndInspectExec does not skip where a class cannot freeze (nightly's runsc leg): it checks the refusal.
REQUIRE_ALL=""
if [ -z "${WARDYN_TEST_REPORT_SKIP_FLOOR:-}" ]; then
  if [ "$SUITE" = "conformance-docker" ] && [ "${WARDYN_TEST_DOCKER:-}" = "1" ]; then
    REQUIRE_ALL='TestConformanceDocker/L0StructuralEgress TestConformanceDocker/DNSAudit TestConformanceDocker/CreateStatusStop TestConformanceDocker/WaitExitCode TestConformanceDocker/ExecStream TestConformanceDocker/ManagedFiles TestConformanceDocker/UserDrives TestBootEgress_NoFirstUseApproval TestConformanceDocker/PlacementRouting/UnregisteredRunnerIsRefusedNeverSubstituted TestConformanceDocker/PlacementRouting/UnadvertisedClassIsRefusedNeverDowngraded TestConformanceDocker/PlacementRouting/AskedPlacementIsHonoured TestConformanceDockerThroughRemote/PlacementRouting/OfflineRunnerIsRefusedNotRoutedLocally TestConformanceDocker/InteractiveAttach TestConformanceDocker/ExecStreamLoopbackRelay TestRunLifetimeDocker/EndKeepsAgentAndCutsEgress TestRunLifetimeDocker/LostProxyCutsEgress TestRunLifetimeDocker/ReviveReusesAddressAndCA TestMemberDriveDocker TestRecordingDocker TestConformanceDocker/KillMissingRef TestConformanceDocker/NoNetwork TestRunLifetimeDocker/FreezeAgentOnlyAndInspectExec'
  fi
  if [ "$SUITE" = "conformance-k8s" ] && [ "${WARDYN_TEST_K8S:-}" = "1" ]; then
    REQUIRE_ALL='TestConformanceK8s/AgentCannotReachAPIServer TestConformanceK8s/AgentCannotReachAnythingButTheProxy TestConformanceK8s/CreateStatusStop TestConformanceK8s/WaitExitCode TestConformanceK8s/UserDrives TestConformanceK8s/PlacementRouting/UnregisteredRunnerIsRefusedNeverSubstituted TestConformanceK8s/PlacementRouting/UnadvertisedClassIsRefusedNeverDowngraded TestConformanceK8s/PlacementRouting/AskedPlacementIsHonoured TestConformanceK8s/LiveProxyNarrow TestConformanceK8s/ClosedOffAfterTeardown TestConformanceK8s/ManagedFiles TestConformanceK8s/ExecStream TestConformanceK8s/InteractiveAttach TestConformanceK8s/ExecStreamLoopbackRelay TestConformanceK8s/NoNetwork TestConformanceK8s/EphemeralDiskLimit TestRecordingK8s TestConformanceK8s/NoNetworkProxyPodReachesOnlyWardyn'
    if [ "${WARDYN_TEST_K8S_AGENT_SANDBOX:-}" = "1" ]; then
      REQUIRE_ALL="$REQUIRE_ALL TestAgentSandboxGoneAfterTeardown TestAgentSandboxNetworkPolicyFirst"
    fi
  fi
  # The ephemeral-disk case's image and environment skips are in its nested cases, and a skipped nested case
  # leaves its parent passing: each one is named, so a skip of any of them goes red.
  if [ "$SUITE" = "conformance-k8s" ] && [ "${WARDYN_TEST_K8S:-}" = "1" ]; then
    REQUIRE_ALL="$REQUIRE_ALL TestConformanceK8s/EphemeralDiskLimit/OverTheLimitTheRunIsEvicted/Tmp TestConformanceK8s/EphemeralDiskLimit/OverTheLimitTheRunIsEvicted/Workdir TestConformanceK8s/EphemeralDiskLimit/OverTheLimitTheRunIsEvicted/Cache TestConformanceK8s/EphemeralDiskLimit/AnOversizedLimitStillSchedules"
  fi
  # The held-start grant case needs the standard pod backend and an account that can edit RBAC, so only that job
  # runs it; named here, a skip or a rename there goes red. The agent-sandbox job skips it by design.
  if [ "$SUITE" = "conformance-k8s" ] && [ "${WARDYN_TEST_K8S:-}" = "1" ] && [ "${WARDYN_TEST_K8S_AGENT_SANDBOX:-}" != "1" ]; then
    REQUIRE_ALL="$REQUIRE_ALL TestGatedStartGrantWithoutRestart TestGatedStartGrantWithoutRestart/GrantHoldsWithoutARestart TestGatedStartGrantWithoutRestart/RevocationRefusesAndStays TestGatedStartGrantWithoutRestart/GrantAgain"
  fi
  # Restarting the proxy's container needs a shell on the node, which only a kind cluster gives, so only a job that
  # declares WARDYN_TEST_K8S_KIND=1 requires it. Nested, so its skip leaves LiveProxyNarrow passing (#4821).
  if [ "$SUITE" = "conformance-k8s" ] && [ "${WARDYN_TEST_K8S:-}" = "1" ] && [ "${WARDYN_TEST_K8S_KIND:-}" = "1" ]; then
    REQUIRE_ALL="$REQUIRE_ALL TestConformanceK8s/LiveProxyNarrow/ProxyContainerRestart"
  fi
  if [ "$SUITE" = "envbuild" ] && [ "${WARDYN_TEST_DOCKER:-}" = "1" ]; then
    REQUIRE_ALL='TestBuild_SmokeDockerd TestBuildFromDevcontainerFiles_BakesAgentCLI TestFinalizeBase_IDEqualsTheDaemonsAuxID'
  fi
  # #703 (T-43): these three top-level funcs all self-skip
  # (test/awsssofake.SkipUnlessDocker + requireDockerBinary's own
  # `docker image inspect wardyn/agent-aws-sso:local`) whenever that image is
  # absent — which was EVERY run of the "docker" suite in nightly.yml's
  # docker-tagged-live job, since nothing there built it. Naming them here
  # turns "the fake lane never really ran" into a red job the moment that stops
  # being true, the same shape as the three floors above.
  if [ "$SUITE" = "docker" ] && [ "${WARDYN_TEST_DOCKER:-}" = "1" ]; then
    REQUIRE_ALL='TestDeviceCodeLoginRealCLI TestParseRealAWSCLICacheFile TestAWSSSOConfigAcceptedByRealBotocore'
    # The same job is where the egress-path pair and the runner corporate-CA case really run: the job builds the
    # proxy and agent images, and its daemon is on the runner. l0-docker names the pair too, but only `make` runs
    # that suite, so without these a skip here read as a pass.
    REQUIRE_ALL="$REQUIRE_ALL TestL0_ProxyIsSoleEgressPath TestL0_HostAddressUnreachable TestRunnerTrustedCADocker"
  fi
  # Run inputs, the candidate's real staging (test/conformance run_inputs_docker_test.go and run_inputs_k8s_test.go): the
  # cases skip unless the job names the candidate's proxy image (Docker) or an image with curl (Kubernetes), so the floor
  # names them exactly where the job does, and a skip, a rename or a failure goes red.
  if { [ "$SUITE" = "conformance-docker" ] || [ "$SUITE" = "docker" ]; } && [ "${WARDYN_TEST_DOCKER:-}" = "1" ] && [ -n "${WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE:-}" ]; then
    REQUIRE_ALL="${REQUIRE_ALL:+$REQUIRE_ALL }TestRunInputsDockerThroughRemote/the_candidate_proxy_stages_the_inputs"
  fi
  if [ "$SUITE" = "conformance-k8s" ] && [ "${WARDYN_TEST_K8S:-}" = "1" ] && [ -n "${WARDYN_TEST_K8S_INPUTS_IMAGE:-}" ]; then
    REQUIRE_ALL="${REQUIRE_ALL:+$REQUIRE_ALL }TestConformanceK8s/RunInputsStaged"
  fi
  # The gateway recipes run the real LiteLLM, Portkey and Presidio images, which only the hosted job may
  # pull, so the test self-skips anywhere else; named here only where it can run, a rename or a skip goes red.
  if [ "$SUITE" = "docker" ] && [ "${WARDYN_TEST_DOCKER:-}" = "1" ] && [ "${GITHUB_ACTIONS:-}" = "true" ]; then
    REQUIRE_ALL="$REQUIRE_ALL TestGatewayRecipes_Live"
  fi
  # Revive after a reboot, which docs/RUNTIME-CONTRACT.md cites as holding. It runs on a fake daemon with no
  # skip, so every docker suite runs it, WARDYN_TEST_DOCKER or not; named here, a rename goes red.
  if [ "$SUITE" = "docker" ]; then
    REQUIRE_ALL="${REQUIRE_ALL:+$REQUIRE_ALL }TestStartSandbox_OnlyBehindARunningProxy"
  fi
  # #707: `make test-conformance-docker` ran these through a bare
  # `go test -run`, which exits 0 on "no tests to run" after a rename and on a
  # skip. Named here, the rename and the skip both go red.
  if [ "$SUITE" = "l0-docker" ] && [ "${WARDYN_TEST_DOCKER:-}" = "1" ]; then
    REQUIRE_ALL='TestL0_MetadataUnreachable TestL0_ProxyIsSoleEgressPath TestL0_NoDNSExfil TestL0_DNSQueryIsRecorded TestL0_HostAddressUnreachable TestReplaceProxy_Live_AgentReachesTheNewProxyAtOnce TestL0_DNSResolverAfterAKeptRevive'
  fi
  # The four Linux VM cases: three docs/RUNTIME-CONTRACT.md cites, and the guest proof that docs/POLICIES.md's VM
  # host rules judge plain HTTP. Both funcs skip unless all three WARDYN_TEST_VM_*_IMAGE are set; ci.yml's vm job, the suite's
  # one caller, builds and sets them, so the floor keys on the suite alone and a dropped variable goes red as a
  # skip.
  if [ "$SUITE" = "conformance-vm" ]; then
    REQUIRE_ALL='TestLinuxVMSandbox TestLinuxVMSandbox/ForwardDialsGuestLoopbackOnly TestLinuxVMSandbox/HostRulesJudgedInTheGuest TestLinuxVMDrives'
  fi
  # The SSH gateway's -L forwarding, the editor path over it, the UI relay and the macOS VM Screen Sharing
  # refusal (gateway and guest agent). None needs Postgres or Docker, so they run in the plain unit suite,
  # and none may skip or be renamed away without this job going red. Built by appends because a name is
  # matched whole: REQUIRE_ALL must stay one space-separated line.
  if [ "$SUITE" = "unit" ]; then
    REQUIRE_ALL='TestSSHGateway_DirectTCPIPLoopbackRestriction TestSSHGateway_ForwardAuditSurvivesKill'
    REQUIRE_ALL="$REQUIRE_ALL TestSSHGateway_VMRunDoors TestSSHGateway_ContainerRunForwardStaysSocat"
    REQUIRE_ALL="$REQUIRE_ALL TestSSHGateway_RemoteSSHChannelsOnOneConnection"
    REQUIRE_ALL="$REQUIRE_ALL TestUIGateway_MacOSVMScreenSharingPortRefused"
    REQUIRE_ALL="$REQUIRE_ALL TestUIRelay_AnotherAppsIdlePoolDoesNotRefuseAnApp TestUIRelay_ActiveConnectionsStillRefuseAnApp"
    REQUIRE_ALL="$REQUIRE_ALL TestForwardRefusesMacScreenSharingPorts TestForwardDialsLoopbackOnly"
  fi
fi
# One part of a split (SPLIT_PART=1) runs only its own slices of $SPLIT_PKG, and only the part with others.run=yes runs
# the other packages, so a must-pass test another part runs is that part's floor, not this one's.
# split_elsewhere <top-level name>: true when another part runs it.
split_elsewhere() {
  [ "${SPLIT_PART:-0}" = 1 ] || return 1
  ! grep -qxF "$1" "$OUT/split-all.list" || return 1
  [ "$SPLIT_OTHERS" = no ] || grep -qxF "$1" "$SPLIT_DIR/static.list"
}
if [ "${SPLIT_PART:-0}" = 1 ] && [ -n "$REQUIRE_ALL" ]; then
  split_req_kept="" split_req_moved=""
  for n in $REQUIRE_ALL; do
    if split_elsewhere "${n%%/*}"; then split_req_moved="$split_req_moved $n"; else split_req_kept="${split_req_kept:+$split_req_kept }$n"; fi
  done
  [ -z "$split_req_moved" ] || echo ">> skip floor: required by name in the part that runs them:$split_req_moved"
  REQUIRE_ALL="$split_req_kept"
fi
if [ -n "$REQUIRE_ALL" ] && [ -s "$OUT/test-output.json" ]; then
  REQUIRE_PASS="^(${REQUIRE_ALL// /|})\$"
  # go test -json emits one event per line. REQUIRE_ALL here always names a
  # subtest (e.g. "TestConformanceDocker/CreateStatusStop"), so the extraction
  # keeps the full Test field ("/" and all) — unlike the testfloor.Mark floor
  # below, which only ever inspects top-level (bare-name) test outcomes.
  names() {
    grep -o "\"Action\":\"$1\",\"Package\":\"[^\"]*\",\"Test\":\"[^\"]*\"" "$OUT/test-output.json" \
      | sed 's/.*"Test":"//; s/"$//' | grep -E "$REQUIRE_PASS" | sort -u
  }
  PASSED="$(names pass)"
  SKIPPED="$(names skip)"
  FAILED="$(names fail)"
  MISSING=""
  for n in $REQUIRE_ALL; do
    grep -qxF "$n" <<<"$PASSED" || MISSING="$MISSING $n"
  done
  if [ -z "$PASSED$SKIPPED$FAILED" ]; then
    echo ">> SKIP FLOOR: no test matching /$REQUIRE_PASS/ ran in suite '$SUITE'." >&2
    echo ">> Those probes are the falsifiable proof of the real invariant; a set that matches nothing" >&2
    echo ">> is a rename that silently removed the floor, not a suite with nothing to check." >&2
    GO_EXIT=1
  elif [ -n "$SKIPPED" ]; then
    echo ">> SKIP FLOOR: these probes SKIPPED:" >&2
    echo "$SKIPPED" | sed 's/^/>>   /' >&2
    echo ">> A skip here reports \`ok\` and exit 0 while proving nothing. These cases are falsifiable ONLY" >&2
    echo ">> against the real driver (a capability flip, a missing probe, or an unpullable image all read" >&2
    echo ">> as this same skip) — see conformance.go's skip sites for the specific cause." >&2
    GO_EXIT=1
  elif [ -n "$MISSING" ]; then
    echo ">> SKIP FLOOR: these must-pass cases did not pass (failed, or never ran: renamed, removed or -run filtered):" >&2
    printf '>>   %s\n' $MISSING >&2
    GO_EXIT=1
  else
    echo ">> skip floor: $(echo "$REQUIRE_ALL" | wc -w | tr -d ' ') probe(s) required by name, all passed"
  fi
fi

if [ "$DECLARE_FLOOR" = "1" ] && [ -s "$OUT/test-output.json" ]; then
  # Suite-scoped: a probe declares which suite it gates
  # (testfloor.Mark(t, "pg")), because files with no build tag — internal/api's,
  # notably — compile into every suite's binary, and a probe that skips on a
  # missing precondition (WARDYN_TEST_PG unset) would otherwise trip suites it
  # was never meant to gate.
  FLOOR_MARKER="WARDYN_FLOOR_PROBE:$SUITE"
  MODULE="$(sed -n 's/^module //p' "$ROOT/go.mod")"
  # Every probe is keyed "<import path> <top-level test>": test names are only
  # unique within a package. go test -json emits one event per line, and a
  # top-level test's event is the one whose Test is the bare name (subtests
  # carry a "/"). Extracted with grep/sed/awk so this needs no jq on the runner.
  #
  # The EXPECTED set is read from the SOURCE, not only from what this run
  # logged: every `testfloor.Mark(t, "<suite>")` line in a *_test.go file of a
  # package this run tested, named by the top-level func it sits in. A probe
  # that skips or returns before its Mark line never logs the marker, so a set
  # built from the run's output alone would just lose it, with no error.
  source_probes() {
    grep -o '"Package":"[^"]*"' "$OUT/test-output.json" | sed 's/^"Package":"//; s/"$//' | sort -u \
      | while IFS= read -r pkg; do
          set -- "$ROOT${pkg#"$MODULE"}"/*_test.go
          [ -f "$1" ] || continue
          awk -v pkg="$pkg" -v call="testfloor.Mark(t, \"$SUITE\")" '
            FNR == 1 { name = "" }
            /^func / { name = $2; sub(/\(.*/, "", name) }
            { line = $0; sub(/^[ \t]+/, "", line) }
            index(line, call) == 1 && name ~ /^Test/ { print pkg " " name }' "$@"
        done
  }
  # The probes that logged the marker in this run.
  marked() {
    grep -F "$FLOOR_MARKER\\n" "$OUT/test-output.json" \
      | sed -n 's/.*"Package":"\([^"]*\)","Test":"\([^"/]*\)".*/\1 \2/p' | sort -u
  }
  # The top-level tests whose outcome was $1 (pass, skip or fail).
  outcome() {
    grep -o "\"Action\":\"$1\",\"Package\":\"[^\"]*\",\"Test\":\"[^\"/]*\"" "$OUT/test-output.json" \
      | sed 's/.*"Package":"\([^"]*\)","Test":"\([^"]*\)"$/\1 \2/' | sort -u
  }
  MARKED="$(marked)"
  EXPECTED="$( { source_probes; echo "$MARKED"; } | grep . | sort -u)"
  split_probes_moved=""
  if [ "${SPLIT_PART:-0}" = 1 ]; then
    # $SPLIT_PKG's marked probes that another part's slices select: that part's floor proves them. A probe in no
    # slice's source list stays here, so it fails as "did not run" (split_elsewhere's rule).
    split_probes_moved="$(awk -v p="$SPLIT_PKG" 'FNR == 1 { f++ } f == 1 { mine[$1]; next } f == 2 { static[$1]; next }
      $1 == p && ($2 in static) && !($2 in mine)' "$OUT/split-all.list" "$SPLIT_DIR/static.list" <(echo "$EXPECTED"))"
    EXPECTED="$(comm -23 <(echo "$EXPECTED") <(echo "$split_probes_moved" | sort -u) | grep . || true)"
  fi
  PROVEN="$(comm -12 <(outcome pass) <(echo "$MARKED"))"
  MISSING="$(comm -23 <(echo "$EXPECTED") <(echo "$PROVEN"))"
  if [ -z "$EXPECTED" ] && { [ -n "$split_probes_moved" ] || [ "${SPLIT_OTHERS:-yes}" = no ]; }; then
    # A part that runs only its slices may hold no probe of this suite (docker and k8s mark none in $SPLIT_PKG); the
    # part that runs every package keeps the empty-floor check.
    echo ">> skip floor: no probe marked in this part; $(grep -c . <<<"$split_probes_moved" || true) in $SPLIT_PKG run in another part"
  elif [ -z "$EXPECTED" ]; then
    echo ">> SKIP FLOOR: no package suite '$SUITE' tested calls testfloor.Mark(t, \"$SUITE\")." >&2
    echo ">> Those probes are the falsifiable proof a real invariant holds; a suite with none marked" >&2
    echo ">> is a floor that got silently emptied, not a suite with nothing to check." >&2
    GO_EXIT=1
  elif [ -n "$MISSING" ]; then
    SKIPS="$(outcome skip)"
    FAILS="$(outcome fail)"
    PASSES="$(outcome pass)"
    echo ">> SKIP FLOOR: these probes did not pass through testfloor.Mark(t, \"$SUITE\"):" >&2
    while IFS= read -r probe; do
      if echo "$SKIPS" | grep -xF "$probe" >/dev/null; then why="SKIPPED"
      elif echo "$FAILS" | grep -xF "$probe" >/dev/null; then why="FAILED"
      elif echo "$PASSES" | grep -xF "$probe" >/dev/null; then why="passed without reaching its Mark line"
      else why="did not run"
      fi
      echo ">>   $probe — $why" >&2
    done <<<"$MISSING"
    echo ">> A probe that skips, or returns before its Mark line, reports \`ok\` and exit 0 while proving nothing." >&2
    case "$SUITE" in
      pg)
        echo ">> Give the lane a CREATE ROLE-capable role over a URL-form DSN, or set" >&2
        echo ">> WARDYN_TEST_PG_SUPERUSER=1 to assert it." >&2 ;;
      unit)
        echo ">> Put curl on PATH — these probes exist to prove a real curl round-trip and cannot do that" >&2
        echo ">> skipped. A minimal dev container without curl can set WARDYN_TEST_REPORT_SKIP_FLOOR=1." >&2 ;;
      kek-*)
        echo ">> Run the suite through scripts/kek-conformance.sh or scripts/kek-conformance-kind.sh," >&2
        echo ">> which set every variable these probes need." >&2 ;;
      *)
        echo ">> These probes need no real daemon or cluster — they are the fake-backed core cases every" >&2
        echo ">> lane can run, so a skip means the environment broke, not that it is missing." >&2
        echo ">> WARDYN_TEST_REPORT_SKIP_FLOOR=1 overrides." >&2 ;;
    esac
    GO_EXIT=1
  else
    echo ">> skip floor: $(echo "$EXPECTED" | wc -l | tr -d ' ') probe(s) marked, all passed"
  fi
fi

# The PG api shard runs only the tests scripts/pg-test-select.sh picks. The unit run
# (DSN unset) is the independent proof it misses none: a test that skipped here
# naming WARDYN_TEST_PG, and is not in that selection, would run in no PG shard.
if [ "$SUITE" = unit ] && [ -s "$OUT/test-output.json" ] && grep -qF WARDYN_TEST_PG "$OUT/test-output.json"; then
  "$ROOT/scripts/pg-test-select.sh" --guard "$OUT/test-output.json" || GO_EXIT=1
fi

if [ -n "$QUARANTINED" ]; then
  echo ">> QUARANTINED tests were skipped in this run:"
  printf '>>   %s\n' "$QUARANTINED"
fi
echo ">> reports in $OUT"
exit $GO_EXIT
