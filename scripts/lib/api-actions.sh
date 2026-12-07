#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# api-actions.sh <json|v> <report> <out>: the terminal action of every top-level internal/api test in a test report, as
# sorted `<name><TAB><PASS|FAIL|SKIP>` lines in <out>. Exit 1 on anything it cannot read, so a missing, empty, truncated
# or wrong-package report never reads as "nothing differs" or "everything ran".
#   json  a `go test -json` stream (test-report.sh's test-output.json). Strict on purpose: a line that is not JSON
#         fails the run (jq stops on it), where scripts/lib/test_slices.py skips such lines.
#   v     a `go test -v` log: only the column-0 `--- PASS|FAIL|SKIP: TestX (...)` lines count, so no subtest and no
#         elapsed time reaches <out>; the log must end in its package's `ok` or `FAIL` line, or it was cut short.
set -euo pipefail

die() { echo "api-actions.sh: $*" >&2; exit 1; }
mode="${1:-}" report="${2:-}" out="${3:-}"
[ -n "$mode" ] && [ -n "$report" ] && [ -n "$out" ] || die "usage: api-actions.sh <json|v> <report> <out>"
[ -s "$report" ] || die "$report is missing or empty"
pkg=github.com/cjohnstoniv/wardyn/internal/api
case "$mode" in
json)
  jq -r --arg pkg "$pkg" 'select(.Package == $pkg and .Test != null and (.Test | contains("/") | not) and (.Action == "pass" or .Action == "fail" or .Action == "skip")) | "\(.Test)\t\(.Action | ascii_upcase)"' "$report" > "$out.tmp" \
    || die "$report is not a readable go test -json stream"
  ;;
v)
  grep -Eq '^(ok|FAIL)[[:space:]]+github\.com/cjohnstoniv/wardyn/internal/api([[:space:]]|$)' "$report" \
    || die "$report has no final package line, so the log is cut short"
  sed -nE 's/^--- (PASS|FAIL|SKIP): (Test[A-Za-z0-9_]+) \(.*/\2\t\1/p' "$report" > "$out.tmp"
  ;;
*) die "unknown mode '$mode' (json or v)" ;;
esac
sort -u "$out.tmp" > "$out"
rm -f "$out.tmp"
[ -s "$out" ] || die "$report holds no internal/api top-level test outcome"
