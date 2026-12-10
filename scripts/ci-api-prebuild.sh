#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# ci-api-prebuild.sh <workers> [--run R | --slices N [--part I/P]] [go test build flags...]: compiles internal/api's test binary
# once, so the job's next step finds it in the build cache, and measures it. That compile is the memory peak of every
# job that builds it: its largest single process reached 15.3-15.7 GB of a 16 GB hosted runner (15,983 MB of RAM and
# 11,263 MB of swap) in 28 measured compiles at GOMEMLIMIT=8GiB with DWARF off, the same as the 15.3-15.6 GB at 10GiB on
# 2026-12-04, so the limit does not lower it; the peak is live heap. Four of them (CI run 47540922555, 2026-12-05,
# attempts 3 and 4): go (lint) 15.6 GB in 12:51, test-pg-shard (api-3) 15.5 GB in 10:45 and 614k major faults, go (unit,
# race+cover) 15.6 GB in 22:31 with 3.7M major faults, mixed-version (race) 15.7 GB in 23:18. Six hosted runners were
# lost on that day, "lost communication with the server"; swap thrashing is the leading hypothesis, not a proven cause.
# GNU time's maximum resident set is that one process's peak, not the sum of the processes; it goes to the log and to a
# notice whether the compile passes or fails, and a warning when it is over 13000000 kB. vmstat writes memory to the log
# every 15 s, which a runner lost mid-step still leaves. Last, the count of internal/api compiles left for the next
# step: 0 means the cache holds them all.
#
# The callers also set GOFLAGS so internal/api compiles and links without DWARF. Measured on a hosted runner with
# the race and coverage flags, the test compile's largest process fell from 13.9 to 11.0 GiB and the link's from
# 3.2 to 2.5 GiB. The count above runs under this step's GOFLAGS, so a next step with another value compiles the
# package again unseen; the callers give both steps the same value.
#
# The test files are most of the compile (301,078 lines of prod code, 659,287 of tests). Two modes blank the top-level
# tests the step would never run, through a go -overlay written by scripts/apioverlay (no *_test.go file changes):
#   --run R      R is the `-run` selector of the step that runs the tests, taken from that step's own command. One binary
#                with only the tests R selects (and any a kept one names). Expected: about 0.48 of the lines, 9-10 GB.
#                The overlay stays in $RUNNER_TEMP/api-overlay for the steps after this one, which put its overlay.json
#                in their GOFLAGS. A selector the tool cannot prove Go reads as one plain regexp compiles every test and
#                leaves api-overlay/full-source in place of expected.list (the binary is not projected).
#   --slices N   needs WARDYN_TEST_REPORT_SPLIT_DIR (scripts/test-report.sh runs it): N binaries compiled one after
#                another, slice-i.test, each with only slice i's tests, for the go job's every-test run.
#                Expected: about 0.60 of the lines each, 12.7 GB at most under race and coverage. The N patterns are
#                scripts/lib/test_slices.py's, so every test is selected by exactly one slice.
#   --part I/P   with --slices: the N slices in P contiguous parts, one per job, and this job compiles only part I's
#                (with N=4 and P=2, part 1 is slices 1-2 and part 2 is slices 3-4), so no job compiles more than
#                ceil(N/P) binaries one after another. All N patterns are still written and checked, so the parts
#                together select every test exactly once. Part 1 also runs every other package; the others run only
#                their slices. slices.run lists this part's slices and others.run says yes or no, for
#                scripts/test-report.sh; all.list is then the names this part's slices select.
# Either way each binary must list exactly the tests the tool kept, or the step fails: a dropped test never goes
# unseen. With no mode the package is compiled whole, for callers outside this change. With
# WARDYN_TEST_REPORT_SPLIT_BIN set, that binary is written there and kept; otherwise it goes to $RUNNER_TEMP and is deleted.
set -euo pipefail
usage() { echo "usage: ci-api-prebuild.sh <workers> [--run R | --slices N [--part I/P]] [go test build flags...]" >&2; exit 2; }
workers=${1:-}
[ -n "$workers" ] || usage
shift
mode="" modearg=""
case "${1:-}" in
  --run | --slices) mode="$1" modearg="${2:-}"; [ -n "$modearg" ] || usage; shift 2 ;;
esac
part=""
if [ "$mode" = --slices ] && [ "${1:-}" = --part ]; then
  part="${2:-}"
  [[ "$modearg" =~ ^[1-9][0-9]*$ && "$part" =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] || usage
  shift 2
  [ "${BASH_REMATCH[1]}" -le "${BASH_REMATCH[2]}" ] && [ "${BASH_REMATCH[2]}" -le "$modearg" ] \
    || { echo "::error::--part $part needs 1 <= I <= P <= $modearg slices" >&2; exit 2; }
fi
# --part only right after --slices N: anywhere else it would reach go test as a build flag.
for a in "$@"; do [ "$a" != --part ] || usage; done
flags=("$@")
tmp="${RUNNER_TEMP:-/tmp}"
out="${WARDYN_TEST_REPORT_SPLIT_BIN:-$tmp/api.test}"
max_kb=13000000

tags="" race=0 prev=""
for a in ${flags[@]+"${flags[@]}"}; do
  case "$a" in -race) race=1 ;; -tags=*) tags="${a#-tags=}" ;; esac
  [ "$prev" != -tags ] || tags="$a"
  prev="$a"
done
[ "$race" = 0 ] || tags="${tags:+$tags,}race"
overlay() { go run ./scripts/apioverlay -dir internal/api -tags "$tags" "$@"; }

vmstat -t 15 &
vm=$!
trap 'kill "$vm" 2>/dev/null || true' EXIT
free -m; df -h /

# compile <notice title> <binary> [extra go test flags]: go test -c with this script's flags, measured.
compile() {
  local title="$1" bin="$2" rc=0 kb
  shift 2
  if [ -x /usr/bin/time ]; then
    /usr/bin/time -v -o "$tmp/api.time" go test -c -p "$workers" ${flags[@]+"${flags[@]}"} "$@" -o "$bin" ./internal/api/ || rc=$?
    cat "$tmp/api.time"
    echo "::notice title=$title, the largest single process::exit $rc; $(grep -E 'Maximum resident|Elapsed' "$tmp/api.time" | sed 's/^[[:space:]]*//' | paste -sd ';' -)"
    kb="$(awk '/Maximum resident/ { print $NF }' "$tmp/api.time")"
    if [ "${kb:-0}" -gt "$max_kb" ]; then
      echo "::warning title=$title is over $max_kb kB::maximum resident set $kb kB"
    fi
  else
    local start=$SECONDS
    go test -c -p "$workers" ${flags[@]+"${flags[@]}"} "$@" -o "$bin" ./internal/api/ || rc=$?
    echo "::warning title=$title::exit $rc after $((SECONDS - start)) s; /usr/bin/time is missing, so the peak is not measured"
  fi
  return "$rc"
}

# same_list <binary> <kept.list>: the binary's own test list, as Go generates it, is exactly the names the tool kept.
same_list() {
  local w="$tmp/api-list" miss unknown
  mkdir -p "$w"
  (cd internal/api && "$1" -test.list='.*') | LC_ALL=C sort > "$w/got" || { echo "::error::$1 -test.list failed"; exit 1; }
  LC_ALL=C sort "$2" > "$w/want"
  miss="$(LC_ALL=C comm -13 "$w/got" "$w/want" | paste -sd' ' -)"
  unknown="$(LC_ALL=C comm -23 "$w/got" "$w/want" | paste -sd' ' -)"
  [ -z "$miss$unknown" ] || { echo "::error title=$1 does not list the tests the overlay kept::missing: ${miss:-none}; unknown: ${unknown:-none}"; exit 1; }
}

# compiles_left <extra go test flags>: sets $left to the internal/api compiles a `go test` with these flags would still run,
# testmain aside.
compiles_left() {
  local n
  n="$(go test -n ${flags[@]+"${flags[@]}"} "$@" ./internal/api/ 2>&1)" || { printf '%s\n' "$n"; echo "::error::go test -n failed, so the compiles left were not counted"; exit 1; }
  left="$(grep '/compile ' <<<"$n" | grep -vc -- ' -p main ' || true)"
}

case "$mode" in
  --run)
    ov="$tmp/api-overlay"
    mkdir -p "$ov"
    overlay -list > "$ov/static.list"
    overlay -keep "$modearg" -out "$ov"
    rc=0
    compile "internal/api test compile" "$out" "-overlay=$ov/overlay.json" || rc=$?
    free -m; df -h /
    [ "$rc" = 0 ] || exit "$rc"
    # Package init runs here; every caller runs the tests next.
    same_list "$out" "$ov/kept.list"
    [ -n "${WARDYN_TEST_REPORT_SPLIT_BIN:-}" ] || rm -f "$out"
    compiles_left "-overlay=$ov/overlay.json"
    echo "internal/api compiles left for the next step, testmain aside: $left"
    [ "$left" = 0 ] || { echo "::error title=internal/api compiles left::$left compile(s) the next step would repeat; its GOFLAGS or overlay differ from this step's"; exit 1; }
    ;;
  --slices)
    n="$modearg"
    dir="${WARDYN_TEST_REPORT_SPLIT_DIR:?--slices needs WARDYN_TEST_REPORT_SPLIT_DIR}"
    mkdir -p "$dir" "$tmp/api-slices"
    rm -f "$dir/slices.run" "$dir/others.run"
    # The slices this job compiles: all N, or part I of P's contiguous run of them.
    first=1 last="$n" pi=1 pp=1
    if [ -n "$part" ]; then
      pi="${part%/*}" pp="${part#*/}"
      first=$(( (pi - 1) * n / pp + 1 )) last=$(( pi * n / pp ))
    fi
    overlay -list > "$dir/static.list"
    python3 -I scripts/lib/test_slices.py split "$n" < "$dir/static.list" > "$dir/slices.re"
    [ "$(wc -l < "$dir/slices.re")" = "$n" ] || { echo "::error::test_slices.py gave $(wc -l < "$dir/slices.re") patterns, wanted $n"; exit 1; }
    : > "$dir/all.list.unsorted"
    expected="$tmp/api-slices/expected.all"
    : > "$expected"
    mine="$tmp/api-slices/expected.mine"
    : > "$mine"
    for i in $(seq 1 "$n"); do
      ov="$tmp/api-slices/ov-$i"
      mkdir -p "$ov"
      overlay -keep "$(sed -n "${i}p" "$dir/slices.re")" -out "$ov"
      [ -s "$ov/expected.list" ] || { echo "::error::slice $i of $n has no expected.list: its pattern was not applied"; exit 1; }
      cat "$ov/expected.list" >> "$expected"
      # Another part's slice: its pattern is checked here and below, and its binary is that part's job's.
      [ "$i" -ge "$first" ] && [ "$i" -le "$last" ] || continue
      cat "$ov/expected.list" >> "$mine"
      compile "internal/api test compile, slice $i of $n" "$dir/slice-$i.test" "-overlay=$ov/overlay.json" || { free -m; df -h /; exit 1; }
      same_list "$dir/slice-$i.test" "$ov/kept.list"
      cat "$tmp/api-list/got" >> "$dir/all.list.unsorted"
    done
    free -m; df -h /
    # Every name selected by exactly one slice, and none lost between the tool and Go's own list.
    dup="$(LC_ALL=C sort "$expected" | uniq -d | paste -sd' ' -)"
    [ -z "$dup" ] || { echo "::error title=a test is in two slices::$dup"; exit 1; }
    LC_ALL=C sort -u "$expected" > "$tmp/api-slices/expected.sorted"
    LC_ALL=C sort "$dir/static.list" > "$tmp/api-slices/static.sorted"
    miss="$(LC_ALL=C comm -13 "$tmp/api-slices/expected.sorted" "$tmp/api-slices/static.sorted" | paste -sd' ' -)"
    [ -z "$miss" ] || { echo "::error title=a test is in no slice::$miss"; exit 1; }
    if [ -z "$part" ]; then
      LC_ALL=C sort -u "$dir/all.list.unsorted" > "$dir/all.list"
      rm -f "$dir/all.list.unsorted"
      miss="$(LC_ALL=C comm -3 "$dir/all.list" "$tmp/api-slices/static.sorted" | paste -sd' ' -)"
      [ -z "$miss" ] || { echo "::error title=the slice binaries do not list every test, or list one the source lacks::$miss"; exit 1; }
    else
      # A part's binaries also list another part's tests that a kept test names, which no pattern of this part
      # selects, so all.list is what this part's patterns select, and each of its names must be in its binaries.
      LC_ALL=C sort -u "$mine" > "$dir/all.list"
      LC_ALL=C sort -u "$dir/all.list.unsorted" > "$tmp/api-slices/got.sorted"
      rm -f "$dir/all.list.unsorted"
      miss="$(LC_ALL=C comm -23 "$dir/all.list" "$tmp/api-slices/got.sorted" | paste -sd' ' -)"
      [ -z "$miss" ] || { echo "::error title=part $part's slice binaries do not list every test its slices select::$miss"; exit 1; }
      miss="$(LC_ALL=C comm -23 "$tmp/api-slices/got.sorted" "$tmp/api-slices/static.sorted" | paste -sd' ' -)"
      [ -z "$miss" ] || { echo "::error title=part $part's slice binaries list a test the source lacks::$miss"; exit 1; }
      seq "$first" "$last" > "$dir/slices.run"
      if [ "$pi" = 1 ]; then echo yes > "$dir/others.run"; else echo no > "$dir/others.run"; fi
      echo "part $part: slices $first-$last of $n, $(wc -l < "$dir/all.list") tests selected; every other package runs in part 1/$pp"
    fi
    ;;
  *)
    rc=0
    compile "internal/api test compile" "$out" || rc=$?
    [ -n "${WARDYN_TEST_REPORT_SPLIT_BIN:-}" ] || rm -f "$out"
    free -m; df -h /
    [ "$rc" = 0 ] || exit "$rc"
    compiles_left
    echo "internal/api compiles left for the next step, testmain aside: $left"
    ;;
esac
