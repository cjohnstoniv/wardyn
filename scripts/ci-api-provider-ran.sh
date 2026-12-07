#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# ci-api-provider-ran.sh <go test -v log> <overlay dir> <work dir>: the provider-subscription tests nightly.yml selected
# all ran and passed. The log is the step's `go test -v` output; <overlay dir> is what scripts/ci-api-prebuild.sh --run
# wrote. A skip fails: the live test skips without Docker or PG and `go test` still exits 0. The checked names and
# outcomes are appended to the log, which the job uploads. nightly.yml and scripts/test-ci-api-prebuild.sh both run this
# file.
set -euo pipefail
log="${1:?usage: ci-api-provider-ran.sh <log> <overlay dir> <work dir>}" o="${2:?usage: ci-api-provider-ran.sh <log> <overlay dir> <work dir>}" w="${3:?usage: ci-api-provider-ran.sh <log> <overlay dir> <work dir>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
"$here/lib/api-actions.sh" v "$log" "$w/prov.tsv"   # fails on a missing, truncated or empty log
if [ -e "$o/full-source" ]; then cut -f1 "$w/prov.tsv" > "$w/prov-want"
else [ -s "$o/expected.list" ] || { echo "::error::$o/expected.list missing or empty"; exit 1; }; cp "$o/expected.list" "$w/prov-want"; fi
grep -qx 'TestProviderSubscriptionDocker_PerPersonCaptureAndRunIsolation' "$w/prov-want" \
  || { echo "::error::the live test is not selected"; exit 1; }
sed 's/$/\tPASS/' "$w/prov-want" | sort > "$w/prov-want.tsv"
{ echo "checked names and outcomes:"; cat "$w/prov.tsv"; } | tee -a "$log"
diff "$w/prov-want.tsv" "$w/prov.tsv" \
  || { echo "::error title=provider-subscription::a selected test did not PASS (a SKIP fails), or an unselected one ran"; exit 1; }
