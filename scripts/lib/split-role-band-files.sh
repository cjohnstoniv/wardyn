#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# split_role_band_files <migrations dir> <bands tsv> <anchors tsv> <unreleased-from>: the migration files below the
# main anchor that scripts/test-claims-match-code.sh's split-role check (C8h) must still read: for each open band
# that ends below <unreleased-from>, the band's files numbered at or above the band's anchor in <anchors tsv>
# ("<band first><TAB><anchor>"), the first prefix the receiving line's last final release did not ship. That is
# committed data, so a checkout with no tags reads the same input (#4531). An open band with no row, or a row that is
# not one four-digit number from the band's start to one past the tree's highest prefix in it, is an error.
split_role_band_files() {
  local dir=$1 bands=$2 anchors=$3 from=$4 first last open _ anchor top f n rc=0
  while IFS=$'\t' read -r first last open _; do
    [ "${open}" = yes ] && [ "$((10#${last}))" -lt "$((10#${from}))" ] || continue
    anchor="$(awk -F'\t' -v b="${first}" '$1 == b { print $2 }' "${anchors}")"
    [ -n "${anchor}" ] || { echo "no anchor for open band ${first}-${last} in ${anchors}" >&2; rc=1; continue; }
    # One four-digit anchor, inside the band and at most one past the highest prefix the tree holds in it (the band's
    # first when it holds none): a mistyped row would otherwise silently stop reading the band.
    top=$((10#${first} - 1))
    for f in "${dir}"/[0-9][0-9][0-9][0-9]_*.sql; do
      n=$((10#$(basename "${f}" | cut -c1-4)))
      [ "${n}" -ge "$((10#${first}))" ] && [ "${n}" -le "$((10#${last}))" ] && [ "${n}" -gt "${top}" ] && top=${n}
    done
    if ! [[ "${anchor}" =~ ^[0-9]{4}$ ]] || [ "$((10#${anchor}))" -lt "$((10#${first}))" ] || [ "$((10#${anchor}))" -gt "$((top + 1))" ]; then
      echo "anchor '${anchor}' for band ${first}-${last} in ${anchors} must be one four-digit number from ${first} to $(printf '%04d' $((top + 1)))" >&2
      rc=1
      continue
    fi
    for f in "${dir}"/[0-9][0-9][0-9][0-9]_*.sql; do
      n=$((10#$(basename "${f}" | cut -c1-4)))
      [ "${n}" -ge "$((10#${anchor}))" ] && [ "${n}" -ge "$((10#${first}))" ] && [ "${n}" -le "$((10#${last}))" ] && echo "${f}"
    done
  done < <(grep -v -e '^#' -e '^$' "${bands}")
  return "${rc}"
}
