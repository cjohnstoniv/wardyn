#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-split-role-band-files.sh — the split-role check's older-band reading (scripts/lib/split-role-band-files.sh)
# picks up a forward-port that first lands in the receiving line, and fails closed on a band with no anchor (#4531).
# Daemon-free, network-free, no git: it runs the function over a throwaway directory.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=scripts/lib/split-role-band-files.sh
. "${ROOT}/scripts/lib/split-role-band-files.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
printf '0300\t0399\tyes\trelease/0.10\t-\tv0.10.*\n0400\t0599\tyes\tmain\t-\t-\n' >"$TMP/bands.tsv"
# 0300 and 0301 shipped in the receiving line's last final; 0302 is a 0.10.x table forwarded for the first time.
printf '0300\t0302\n' >"$TMP/anchors.tsv"
mkdir "$TMP/m"
for n in 0300_a 0301_b 0302_c 0465_d; do echo "CREATE TABLE t_${n#*_} (id int);" >"$TMP/m/$n.sql"; done
got="$(split_role_band_files "$TMP/m" "$TMP/bands.tsv" "$TMP/anchors.tsv" 0465 | xargs -n1 basename | tr '\n' ' ')"
[ "$got" = "0302_c.sql " ] || fail "the first forward-port 0302_c.sql must be read and the shipped 0300/0301 not: got '$got'"
echo "ok  a forward-port first landing in the receiving line is read"
got="$(split_role_band_files "$TMP/m" "$TMP/bands.tsv" "$TMP/anchors.tsv" 0302 | tr '\n' ' ')"
[ -z "$got" ] || fail "a band holding the main anchor is the anchor's own to read: got '$got'"
echo "ok  the band that holds the main anchor adds nothing"
: >"$TMP/empty.tsv"
if split_role_band_files "$TMP/m" "$TMP/bands.tsv" "$TMP/empty.tsv" 0465 >/dev/null 2>&1; then fail "an open band with no anchor must fail"; fi
echo "ok  an open band with no anchor fails"
for bad in 0402 0304 0299 02 0302x; do
  printf '0300\t%s\n' "$bad" >"$TMP/bad.tsv"
  if split_role_band_files "$TMP/m" "$TMP/bands.tsv" "$TMP/bad.tsv" 0465 >/dev/null 2>&1; then fail "anchor '$bad' for band 0300 must fail"; fi
done
printf '0300\t0302\n0300\t0302\n' >"$TMP/bad.tsv"
if split_role_band_files "$TMP/m" "$TMP/bands.tsv" "$TMP/bad.tsv" 0465 >/dev/null 2>&1; then fail "two rows for one band must fail"; fi
echo "ok  a mistyped anchor (too high, below the band, short, not a number, repeated) fails"
echo "test-split-role-band-files: all cases passed"
