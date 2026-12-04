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
# nothing, unless the index lists exactly two linux platform manifests and each names a sha256 image config: a
# release must never stamp an empty or partial set.
set -euo pipefail

repo="${1:?usage: proxy-image-digests.sh <repository> <index-digest>}"
index="${2:?usage: proxy-image-digests.sh <repository> <index-digest>}"
docker_cli="${DOCKER:-docker}"
digest_re='^sha256:[0-9a-f]{64}$'
fail() { echo "::error::proxy-image-digests: $*" >&2; exit 1; }

[[ "$index" =~ $digest_re ]] || fail "no index digest for ${repo} (got '${index}')"
manifests="$("$docker_cli" buildx imagetools inspect "${repo}@${index}" --raw | jq -r '.manifests[] | select(.platform.os == "linux") | .digest')" \
  || fail "could not read the index ${repo}@${index}"
count=0
configs=""
list="$index"
for m in $manifests; do
  [[ "$m" =~ $digest_re ]] || fail "the index lists a platform manifest that is not a sha256 digest (got '${m}')"
  config="$("$docker_cli" buildx imagetools inspect "${repo}@${m}" --raw | jq -r '.config.digest // ""')" \
    || fail "could not read the platform manifest ${repo}@${m}"
  [[ "$config" =~ $digest_re ]] || fail "the platform manifest ${m} names no image config digest (got '${config}')"
  list="${list},${m}"
  configs="${configs:+${configs},}${config}"
  count=$((count + 1))
done
[ "$count" -eq 2 ] || fail "${repo}@${index} lists ${count} linux platform manifests; the release image has 2 (amd64 and arm64)"
echo "proxy_digests=${list}"
echo "proxy_config_digests=${configs}"
