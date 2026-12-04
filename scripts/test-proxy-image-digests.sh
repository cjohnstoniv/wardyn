#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Pins scripts/proxy-image-digests.sh with a stand-in `docker` that serves a canned index and platform manifests:
# the index digest, both platform manifests and both image config digests come out in order; an empty config digest, a
# missing platform, a third platform, a non-digest index and a failing registry each fail with nothing on stdout.
# Run by guard 16 of test-repo-guards.sh. Daemon-free, network-free.
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$ROOT/scripts/proxy-image-digests.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fails=0
h() { printf 'sha256:%064d' "$1"; }
IDX="$(h 1)"; AMD="$(h 2)"; ARM="$(h 3)"; S390="$(h 4)"; CAMD="$(h 5)"; CARM="$(h 6)"; CS390="$(h 7)"

# The stand-in: MODE picks what the registry holds. argv is `buildx imagetools inspect <repo>@<digest> --raw`.
cat >"$WORK/docker" <<SH
#!/usr/bin/env bash
ref="\$4"; d="\${ref#*@}"
[ "\$MODE" = down ] && exit 1
case "\$d" in
  $IDX)
    m='{"platform":{"os":"linux","architecture":"amd64"},"digest":"$AMD"},{"platform":{"os":"linux","architecture":"arm64"},"digest":"$ARM"},{"platform":{"os":"unknown","architecture":"unknown"},"annotations":{"vnd.docker.reference.type":"attestation-manifest"},"digest":"$(h 9)"}'
    [ "\$MODE" = oneplatform ] && m='{"platform":{"os":"linux","architecture":"amd64"},"digest":"$AMD"}'
    [ "\$MODE" = threeplatforms ] && m="\$m"',{"platform":{"os":"linux","architecture":"s390x"},"digest":"$S390"}'
    [ "\$MODE" = dupamd64 ] && m='{"platform":{"os":"linux","architecture":"amd64"},"digest":"$AMD"},{"platform":{"os":"linux","architecture":"amd64"},"digest":"$ARM"}'
    [ "\$MODE" = wrongarch ] && m='{"platform":{"os":"linux","architecture":"amd64"},"digest":"$AMD"},{"platform":{"os":"linux","architecture":"s390x"},"digest":"$S390"}'
    [ "\$MODE" = plainunknown ] && m="\$m"',{"platform":{"os":"unknown","architecture":"unknown"},"digest":"$(h 8)"}'
    echo "{\"manifests\":[\$m]}" ;;
  $AMD) echo '{"config":{"digest":"$CAMD"}}' ;;
  $ARM) if [ "\$MODE" = noconfig ]; then echo '{"config":{}}'; else echo '{"config":{"digest":"$CARM"}}'; fi ;;
  $S390) echo '{"config":{"digest":"$CS390"}}' ;;
  *) exit 1 ;;
esac
SH
chmod +x "$WORK/docker"

check() { # name, mode, index, want-rc, want-stdout
  local out rc
  out="$(MODE="$2" DOCKER="$WORK/docker" "$SCRIPT" ghcr.io/example/wardyn-proxy "$3" 2>/dev/null)"; rc=$?
  if [ "$rc" != "$4" ] || [ "$out" != "$5" ]; then
    echo "FAIL: $1: rc=$rc (want $4), stdout=[$out] (want [$5])"; fails=1
  else
    echo "ok: $1"
  fi
}
check "a release image gives its digests and configs" ok "$IDX" 0 "proxy_digests=$IDX,$AMD,$ARM
proxy_config_digests=$CAMD,$CARM"
check "a platform with no config digest fails loudly" noconfig "$IDX" 1 ""
check "one linux platform fails" oneplatform "$IDX" 1 ""
check "three linux platforms fail" threeplatforms "$IDX" 1 ""
check "two amd64 entries and no arm64 fail" dupamd64 "$IDX" 1 ""
check "an amd64 entry and a wrong architecture fail" wrongarch "$IDX" 1 ""
check "an unknown platform that is not an attestation fails" plainunknown "$IDX" 1 ""
check "an index that is not a digest fails" ok "latest" 1 ""
check "an empty index digest fails" ok "" 1 ""
check "an unreadable registry fails" down "$IDX" 1 ""
[ "$fails" = 0 ] || exit 1
echo "--- test-proxy-image-digests: PASS ---"
