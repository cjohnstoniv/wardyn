#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# api-compile-measure.sh: lane-check's api-measure job. Compiles internal/api (and one small package) five ways, each
# under `/usr/bin/time -v` with `vmstat 5` logging in the background and an empty build cache, and prints one
# `::notice` line per compile with its peak resident set and wall time. A failed compile (an OOM kill included) is
# recorded with its exit code and the next one still runs. With a case name as $1 it runs only that compile (the job
# runs one case per runner). Hosted runners only; never run it locally.
set -u
only=${1:-}

vm=/tmp/api-measure-vmstat.log
out=/tmp/api-measure.bin
vmstat 5 >"$vm" 2>&1 &
vmpid=$!
trap 'kill "$vmpid" 2>/dev/null' EXIT

# name|command: the five compiles of API-SPLIT-PLAN.md section 3 P0.1, smallest first, because the
# race + coverpkg build lost the hosted runner in run 49611450187 and a lost runner ends the job.
cases=(
  'plain|go test -c -o /tmp/api-measure.bin ./internal/api'
  'production|go build -o /tmp/api-measure.bin ./internal/api'
  'proxy-race-coverpkg|go test -c -race -coverpkg=./... -o /tmp/api-measure.bin ./internal/egress/proxy'
  'race|go test -c -race -o /tmp/api-measure.bin ./internal/api'
  'race-coverpkg|go test -c -race -coverpkg=./... -o /tmp/api-measure.bin ./internal/api'
)

for c in "${cases[@]}"; do
  name=${c%%|*}
  cmd=${c#*|}
  [ -z "$only" ] || [ "$only" = "$name" ] || continue
  go clean -cache
  tlog=/tmp/api-measure-time-$name.log
  echo "::group::api-measure $name: $cmd"
  # shellcheck disable=SC2086 # the command is a fixed word list above
  /usr/bin/time -v -o "$tlog" $cmd
  rc=$?
  rm -f "$out"
  echo "::endgroup::"
  rss=$(sed -n 's/^[[:space:]]*Maximum resident set size (kbytes): //p' "$tlog")
  wall=$(sed -n 's/^[[:space:]]*Elapsed (wall clock) time (h:mm:ss or m:ss): //p' "$tlog")
  echo "::notice title=api-measure $name::max_rss_kb=${rss:-unknown} wall=${wall:-unknown} exit=$rc"
done

echo "::group::vmstat 5 log"
cat "$vm"
echo "::endgroup::"
