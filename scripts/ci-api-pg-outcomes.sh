#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# ci-api-pg-outcomes.sh <report dir> <overlay dir>: after a Postgres api shard ran internal/api from a binary built with
# scripts/ci-api-prebuild.sh --run, every test its selector chose has an outcome in the shard's own test-output.json.
# <report dir> is test/reports/go/<suite>; <overlay dir> is what the prebuild wrote (expected.list, or full-source when the
# selector could not be applied and nothing was blanked). The ci.yml and lane-check.yml step and
# scripts/test-ci-api-prebuild.sh both run this file. WARDYN_GO_QUARANTINE names another quarantine list.
set -euo pipefail
d="${1:?usage: ci-api-pg-outcomes.sh <report dir> <overlay dir>}" o="${2:?usage: ci-api-pg-outcomes.sh <report dir> <overlay dir>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
"$here/lib/api-actions.sh" json "$d/test-output.json" "$d/api-actions.tsv"   # fails on a missing, corrupt or empty report
if [ -e "$o/full-source" ]; then
  # unprojected build, raw selector: nothing was blanked, so the run's own checked results stand
  echo "::notice title=internal/api compiled in full::selector not representable; $(wc -l < "$d/api-actions.tsv") tests reported"
  exit 0
fi
[ -s "$o/expected.list" ] || { echo "::error title=api expected.list missing or empty::$o/expected.list"; exit 1; }
cp "$o/expected.list" "$d/api-expected.list"   # uploads with the shard's reports
# whole-test quarantine names: the rule of scripts/test-report.sh, over the quarantine list
q="$(awk -F' [|] ' '$0 !~ /^[ \t]*#/ && NF == 5 { gsub(/^[ \t]+|[ \t]+$/, "", $2); if ($2 !~ /\//) print $2 }' "${WARDYN_GO_QUARANTINE:-test/go-quarantine.txt}" | sort -u)"
got="$(cut -f1 "$d/api-actions.tsv" | sort -u)"
miss="$({ grep -v '^Benchmark' "$d/api-expected.list" || true; } | sort -u | comm -23 - <(printf '%s\n' "$q") | comm -23 - <(printf '%s\n' "$got"))"
[ -z "$miss" ] || { echo "::error title=internal/api tests selected but never reported::$(paste -sd' ' <<<"$miss")"; exit 1; }
