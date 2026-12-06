#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# split_role_band_files <migrations dir> <bands tsv> <anchors tsv> <unreleased-from>: the migration files below the
# main anchor that scripts/test-claims-match-code.sh's split-role check (C8h) must still read: for each open band
# that ends below <unreleased-from>, the band's files numbered at or above the band's anchor in <anchors tsv>
# ("<band first><TAB><anchor>"), the first prefix the receiving line's last final release did not ship. That is
# committed data, so a checkout with no tags reads the same input (#4531). An open band with no row is an error.
split_role_band_files() {
  local dir=$1 bands=$2 anchors=$3 from=$4 first last open _ anchor f n rc=0
  while IFS=$'\t' read -r first last open _; do
    [ "${open}" = yes ] && [ "$((10#${last}))" -lt "$((10#${from}))" ] || continue
    anchor="$(awk -F'\t' -v b="${first}" '$1 == b { print $2 }' "${anchors}")"
    [ -n "${anchor}" ] || { echo "no anchor for open band ${first}-${last} in ${anchors}" >&2; rc=1; continue; }
    for f in "${dir}"/[0-9][0-9][0-9][0-9]_*.sql; do
      n=$((10#$(basename "${f}" | cut -c1-4)))
      [ "${n}" -ge "$((10#${anchor}))" ] && [ "${n}" -ge "$((10#${first}))" ] && [ "${n}" -le "$((10#${last}))" ] && echo "${f}"
    done
  done < <(grep -v -e '^#' -e '^$' "${bands}")
  return "${rc}"
}
