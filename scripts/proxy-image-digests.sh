#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# proxy-image-digests.sh <repository> <index-digest>
#
# Reads the wardyn-proxy image index <repository>@<index-digest> with `docker buildx imagetools inspect --raw`
# (the registry login of the calling job; DOCKER names another client, for the test) and prints two lines for
# $GITHUB_OUTPUT:
#   proxy_digests=<index>,<linux/amd64 manifest>,<linux/arm64 manifest>
#   proxy_config_digests=<amd64 image config>,<arm64 image config>
# internal/runner stamps them into the wardynd and wardyn-runnerd builds (releaseProxyDigests,
# releaseProxyConfigDigests), so a mirror's copy of the proxy image can be proven the release's. It fails, printing
# nothing, unless the index lists exactly one linux/amd64 and one linux/arm64 image (an attestation entry aside) and
# each names a sha256 image config: a release must never stamp an empty or partial set. The configs are in the
# order of the digests: amd64 first, then arm64.
set -euo pipefail

repo="${1:?usage: proxy-image-digests.sh <repository> <index-digest>}"
index="${2:?usage: proxy-image-digests.sh <repository> <index-digest>}"
docker_cli="${DOCKER:-docker}"
digest_re='^sha256:[0-9a-f]{64}$'
fail() { echo "::error::proxy-image-digests: $*" >&2; exit 1; }

[[ "$index" =~ $digest_re ]] || fail "no index digest for ${repo} (got '${index}')"
entries="$("$docker_cli" buildx imagetools inspect "${repo}@${index}" --raw \
  | jq -r '.manifests[] | [(.platform.os // ""), (.platform.architecture // ""), (.annotations["vnd.docker.reference.type"] // ""), (.digest // "")] | join("|")')" \
  || fail "could not read the index ${repo}@${index}"
amd=""; arm=""
while IFS='|' read -r os arch reftype m; do
  [ -n "$os$arch$reftype$m" ] || continue
  # Only an entry that is positively an attestation (the reference type on unknown/unknown) is not an image.
  if [ "$reftype" = "attestation-manifest" ] && [ "$os/$arch" = "unknown/unknown" ]; then continue; fi
  [[ "$m" =~ $digest_re ]] || fail "the index lists ${os}/${arch} with a digest that is not sha256 (got '${m}')"
  case "$os/$arch" in
    linux/amd64) [ -z "$amd" ] || fail "${repo}@${index} lists linux/amd64 more than once"; amd="$m" ;;
    linux/arm64) [ -z "$arm" ] || fail "${repo}@${index} lists linux/arm64 more than once"; arm="$m" ;;
    *) fail "${repo}@${index} lists ${os}/${arch}; the release image is exactly linux/amd64 and linux/arm64" ;;
  esac
done <<<"$entries"
[ -n "$amd" ] || fail "${repo}@${index} lists no linux/amd64 image"
[ -n "$arm" ] || fail "${repo}@${index} lists no linux/arm64 image"
list="${index},${amd},${arm}"
configs=""
for m in "$amd" "$arm"; do
  config="$("$docker_cli" buildx imagetools inspect "${repo}@${m}" --raw | jq -r '.config.digest // ""')" \
    || fail "could not read the platform manifest ${repo}@${m}"
  [[ "$config" =~ $digest_re ]] || fail "the platform manifest ${m} names no image config digest (got '${config}')"
  configs="${configs:+${configs},}${config}"
done
echo "proxy_digests=${list}"
echo "proxy_config_digests=${configs}"
