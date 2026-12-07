#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Prove that a pushed wardynd-fips image holds a binary built against the pinned
# Go Cryptographic Module snapshot:
#   scripts/check-fips-image.sh <image-ref> <snapshot>
# <image-ref> should name a digest. For each platform in the image index the
# script copies /wardynd out (no container is started, so no emulation is
# needed) and requires `go version -m` to print exactly `build GOFIPS140=<snapshot>`.
# GODEBUG=fips140=only at run time is not this check: it selects no snapshot and
# passes for an ordinary build.
# Exit 0 only when every platform matches.
set -euo pipefail
REF="${1:?usage: check-fips-image.sh <image-ref> <snapshot>}"
PIN="${2:?usage: check-fips-image.sh <image-ref> <snapshot>}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

for platform in linux/amd64 linux/arm64; do
  # The local image store keeps one platform per digest: drop the one the last
  # pass pulled, or the next platform's pull fails with "cannot overwrite digest".
  docker image rm "$REF" >/dev/null 2>&1 || true
  # A registry can answer "not found" for a digest buildx pushed under a second ago (it showed up 0.7 s after a push, #4191).
  # Retry only that answer, a few times with a growing pause, then fail as before.
  cid=""
  for attempt in 1 2 3 4 5; do
    if cid="$(docker create --platform "$platform" "$REF" /wardynd 2>"$work/create.err")"; then break; fi
    cat "$work/create.err" >&2
    if [ "$attempt" -eq 5 ] || ! grep -qi 'not found' "$work/create.err"; then exit 1; fi
    echo "docker create: ${REF} is not served yet (attempt ${attempt} of 5), retrying in $((attempt * 3)) s" >&2
    docker image rm "$REF" >/dev/null 2>&1 || true
    sleep $((attempt * 3))
  done
  docker cp "$cid:/wardynd" "$work/wardynd"
  docker rm "$cid" >/dev/null
  go version -m "$work/wardynd" > "$work/info"
  if awk -v want="GOFIPS140=${PIN}" '$1 == "build" && $2 == want { found = 1 } END { exit !found }' "$work/info"; then
    echo "OK   ${platform}: build GOFIPS140=${PIN}"
  else
    echo "FAIL ${platform}: no 'build GOFIPS140=${PIN}' line in go version -m of ${REF}:/wardynd" >&2
    grep GOFIPS140 "$work/info" >&2 || echo "     (no GOFIPS140 line at all: an ordinary build)" >&2
    exit 1
  fi
done
