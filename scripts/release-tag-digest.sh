#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# release-tag-digest.sh IMAGE:TAG [BUILT_DIGEST]: the digest a release tag names. release.yml's image jobs use it so
# that a release tag, once it is there, is never moved.
#
# With one argument it prints the tag's digest, or nothing when the registry says there is no such tag. Any other
# registry answer fails, so a tag that could not be read never counts as missing. After a write, set TAG_WRITTEN=1: the
# registry can answer "not found" for a moment, so it is read up to ten times, TAG_READ_DELAY (6) seconds apart, and a
# tag that is still not there then fails.
#
# With BUILT_DIGEST it prints the digest the job goes on with: BUILT_DIGEST when the tag is not there, and otherwise
# the digest the tag names, because a re-run rebuilds an image an earlier attempt already published. That digest must
# carry the signature of this workflow, on this tag and at this commit (GITHUB_WORKFLOW_REF, GITHUB_SHA).
#
# Tested by scripts/test-release-image-tag.sh.
set -euo pipefail
die() { echo "::error::$*" >&2; exit 1; }
[ "$#" -ge 1 ] || { echo "usage: $0 IMAGE:TAG [BUILT_DIGEST]" >&2; exit 2; }
tag="$1" built="${2:-}"
err="$(mktemp)"
trap 'rm -f "$err"' EXIT
tries=1
[ -z "${TAG_WRITTEN:-}" ] || tries=10
read_tag() { local d; d="$(docker buildx imagetools inspect "$tag" --format '{{.Manifest.Digest}}' 2>"$err")" && echo "$d"; }
until now="$(read_tag)" || [ "$tries" -le 1 ] || ! grep -qF "$tag: not found" "$err"; do
  tries=$((tries - 1))
  sleep "${TAG_READ_DELAY:-6}"
done
if [ -n "$now" ]; then
  [[ "$now" =~ ^sha256:[0-9a-f]{64}$ ]] || die "$tag: no digest in the registry's answer (got '$now')"
elif grep -qF "$tag: not found" "$err"; then
  [ -z "${TAG_WRITTEN:-}" ] || die "$tag was written, but the registry still does not show it: re-run this job"
else
  cat "$err" >&2
  die "$tag: the registry read failed"
fi
if [ "$#" -eq 1 ]; then echo "$now"; exit 0; fi
[[ "$built" =~ ^sha256:[0-9a-f]{64}$ ]] || die "$tag: the build gave no digest (got '$built')"
if [ -n "$now" ] && [ "$now" != "$built" ]; then
  cosign verify "${tag%:*}@$now" \
    --certificate-identity "https://github.com/${GITHUB_WORKFLOW_REF:?}" \
    --certificate-github-workflow-sha "${GITHUB_SHA:?}" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com >/dev/null \
    || die "$tag already names $now, which this workflow did not sign at $GITHUB_SHA; a published tag is never moved"
  echo "$tag already names $now: kept, and this build's $built stays untagged" >&2
fi
echo "${now:-$built}"
