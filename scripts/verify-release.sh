#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Post-release verification (RELEASING step 6), READ-ONLY against the published release:
#   V=X.Y.Z scripts/verify-release.sh      (or: scripts/verify-release.sh X.Y.Z)
#   scripts/verify-release.sh --assets X.Y.Z   only prints the asset names that release must hold, reading nothing online
#                                              (release.yml's release-assets job and release-patch.sh check against it)
#   scripts/verify-release.sh --latest X.Y.Z   only prints the tag the Latest label must name once X.Y.Z is published
#                                              (release-patch.sh labels by it, so the label and the check below follow one rule)
# Every release image is cosign-verified BY INDEX DIGEST against the release workflow run for THIS tag (an exact
# certificate identity, so another tag's signature is refused), the asset NAMES are compared with the set that version shipped,
# the SHA256SUMS blob is verified as the installers read it (SHA256SUMS.sig with SHA256SUMS.pem, required) and by its Sigstore bundle when the release has one, and every asset is checked against it, the install.sh URL is fetched and each helm chart (wardyn, and from 0.11.0-rc.8 also wardyn-runnerd) is cosign-verified by digest against the
# same exact identity (docs/VERIFY.md section 4) with its name, version and appVersion compared to the chart and $V. It never creates,
# edits, deletes or retags a release or image.
# The image list is derived from .github/workflows/release.yml (every `- name: <image>` matrix entry); the
# expected assets are one sbom-<image>.cdx.json per image, every name on the release-assets job's `for want in`
# list (that list includes the macOS runner package, wardyn-runnerd.pkg, which exists from 0.9.3, the licence tarball, wardyn-licenses.tar.gz, which exists from 0.9.4, and the CLI installers, install-cli.sh and install-cli.ps1, and the Windows CLI binaries, wardyn-windows-amd64.exe and wardyn-windows-arm64.exe, which exist from 0.10.0, and docker-compose.yaml, which exists from 0.12.3; older versions are checked without them), wardyn-$V.tgz and, from 0.11.0-rc.8, wardyn-runnerd-$V.tgz. A missing name AND an extra name are each a failure.
# Every image index must also contain linux/amd64 and linux/arm64; a missing platform fails with the image name.
# WSL law: an empty DOCKER_CONFIG so the desktop credential helper cannot break anonymous pulls of public packages.
# For every tag, the GitHub Latest label and :latest on every image release.yml floats must both name the highest published final release.
# Exit status = the number of failures (capped at 255).
set -uo pipefail
MODE=; case "${1:-}" in --assets|--latest) MODE=$1; shift ;; esac
V=${1:-${V:-}}; [ -n "$V" ] || { echo "usage: V=X.Y.Z $0   (or $0 X.Y.Z)" >&2; exit 2; }
# $V names the tag the signer is bound to below, so it must be a plain version before anything
# runs: no network call, no interpolation of an arbitrary string into an identity.
[[ "$V" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || { echo "not a release version (X.Y.Z or X.Y.Z-suffix): $V" >&2; exit 2; }
TAG=v$V
# read_releases sets rels to every release, one "tag isLatest isDraft isPrerelease" line each. gh release list returns
# at most --limit releases, so the list is read again with twice the limit until a read returns fewer than it asked
# for: that read reached the last page. A failed read returns gh's code, and a partial list never stands in for the whole.
read_releases() {
  limit=100
  while :; do
    rels=$(gh release list --repo cjohnstoniv/wardyn --limit "$limit" --json tagName,isLatest,isDraft,isPrerelease --jq '.[] | "\(.tagName) \(.isLatest) \(.isDraft) \(.isPrerelease)"') || { relrc=$?; rels=; return "$relrc"; }
    [ "$(grep -c . <<<"$rels")" -ge "$limit" ] || return 0
    limit=$((limit * 2))
  done
}
# highest_final [TAG]: the highest published final vX.Y.Z in rels, across every line, with TAG counted as published too.
highest_final() {
  { awk '$3 == "false" && $4 == "false" { print $1 }' <<<"$rels"; echo "${1:-}"; } | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | sort -V | tail -1
}
if [ "$MODE" = --latest ]; then
  read_releases || { echo "the release list could not be read (gh release list --limit $limit exited $relrc)" >&2; exit 1; }
  highest_final "$TAG"; exit 0
fi
RELEASE_YML="$(cd "$(dirname "$0")/.." && pwd)/.github/workflows/release.yml"
[ -r "$RELEASE_YML" ] || { echo "cannot read $RELEASE_YML" >&2; exit 2; }
IMAGES=$(grep -oE '^[[:space:]]+- name: [a-z0-9-]+$' "$RELEASE_YML" | awk '{print $3}' | sort -u)
ALL_IMAGES=$IMAGES
# An older release is checked against the images it shipped (#3404): each image below first shipped in the
# version named (the first tag whose release.yml matrix names it), so a version before it never had its image
# or its SBOM.
img_since() { case "$1" in wardynd-fips) echo 0.8.6 ;; wardyn-runnerd) echo 0.9.3 ;; agent-base) echo 0.6.2 ;;
  agent-vscode|agent-novnc) echo 0.8.0 ;; agent-novnc-signin) echo 0.10.0 ;; *) echo 0.0.0 ;; esac; }
IMAGES=$(for img in $IMAGES; do
  since=$(img_since "$img")
  [ "$(printf '%s\n' "${V%%-*}" "$since" | sort -V | head -1)" = "$since" ] || continue
  # wardyn-runnerd, like its macOS package, first shipped in 0.9.3-rc.3.
  [[ "$img" == wardyn-runnerd && ( "$V" == 0.9.3-rc.1 || "$V" == 0.9.3-rc.2 ) ]] && continue
  echo "$img"
done)
# The images release.yml keeps :latest on (its float-latest rows).
FLOATS=$(awk '/^[[:space:]]+- name: [a-z0-9-]+$/ { n = $3 } /^[[:space:]]+float-latest: "true"$/ { print n }' "$RELEASE_YML" | sort -u)
WANT=$(sed -n '/for want in/,/; do/p' "$RELEASE_YML" | sed -e 's/.*for want in//' -e 's/; do.*//' -e 's/\\$//' | tr -s ' \n' '\n\n' | grep .)
# The macOS package first shipped in 0.9.3-rc.3; an older tag, and the 0.9.3 rc.1 and rc.2 built just before
# its job landed, never had it. (A plain sort -V on the full string cannot say this: it puts 0.9.3 before its rcs.)
case "$V" in 0.9.3-rc.1|0.9.3-rc.2) WANT=$(grep -vx 'wardyn-runnerd.pkg' <<<"$WANT") ;; esac
[ "$(printf '%s\n' "${V%%-*}" 0.9.3 | sort -V | head -1)" = 0.9.3 ] || WANT=$(grep -vx 'wardyn-runnerd.pkg' <<<"$WANT")
# The licence tarball first shipped in 0.9.4.
[ "$(printf '%s\n' "${V%%-*}" 0.9.4 | sort -V | head -1)" = 0.9.4 ] || WANT=$(grep -vx 'wardyn-licenses.tar.gz' <<<"$WANT")
# The two CLI installers (install-cli.sh, install-cli.ps1), the Sigstore bundle SHA256SUMS.sigstore.json and the Windows CLI binaries (wardyn-windows-*.exe) first shipped in 0.10.0.
[ "$(printf '%s\n' "${V%%-*}" 0.10.0 | sort -V | head -1)" = 0.10.0 ] || WANT=$(grep -vE '^(install-cli\.|SHA256SUMS\.sigstore\.json$|wardyn-windows-)' <<<"$WANT")
# The compose file install.sh checks first shipped as an asset in 0.12.3.
[ "$(printf '%s\n' "${V%%-*}" 0.12.3 | sort -V | head -1)" = 0.12.3 ] || WANT=$(grep -vx 'docker-compose.yaml' <<<"$WANT")
# The chart refs are the ones release.yml's chart job signs, `cosign sign --yes "<ref>@<digest>"`: wardyn, and from 0.11.0-rc.8 on also wardyn-runnerd.
CHART_REFS=$(sed -n 's/.*cosign sign --yes "\(ghcr\.io\/[^@"]*charts[^@"]*\)@.*/\1/p' "$RELEASE_YML" | sort -u)
RUNNERD_CHART=
case "$V" in 0.11.0-rc.[0-7]) ;; *) [ "$(printf '%s\n' "${V%%-*}" 0.11.0 | sort -V | head -1)" = 0.11.0 ] && RUNNERD_CHART=1 ;; esac
# A release before that carries one chart; the runner chart's ref is not checked for it, nor is its package expected as an asset.
[ -n "$RUNNERD_CHART" ] || CHART_REFS=$(grep -v '/wardyn-runnerd$' <<<"$CHART_REFS")
# The server chart's ref is required on every tag by itself, so the runner chart's ref cannot stand in for it.
grep -qx 'ghcr.io/cjohnstoniv/charts/wardyn' <<<"$CHART_REFS" || { echo "could not derive the server chart from $RELEASE_YML" >&2; exit 2; }
[ -z "$RUNNERD_CHART" ] || grep -qx 'ghcr.io/cjohnstoniv/charts/wardyn-runnerd' <<<"$CHART_REFS" || { echo "could not derive the runner chart from $RELEASE_YML" >&2; exit 2; }
[ -n "$IMAGES" ] && [ -n "$WANT" ] && [ -n "$CHART_REFS" ] && [ -n "$FLOATS" ] || { echo "could not derive the image, asset, chart or float list from $RELEASE_YML" >&2; exit 2; }
expected=$({ for img in $IMAGES; do echo "sbom-$img.cdx.json"; done; echo "$WANT"; echo "wardyn-$V.tgz"; [ -z "$RUNNERD_CHART" ] || echo "wardyn-runnerd-$V.tgz"; } | sort -u)
[ -z "$MODE" ] || { echo "$expected"; exit 0; }
OUT=$(mktemp -d)
export DOCKER_CONFIG="$OUT/dockercfg"; mkdir -p "$DOCKER_CONFIG"; echo '{}' > "$DOCKER_CONFIG/config.json"
fails=0
# The derived list must still name every product image; one dropped from release.yml is a failure, not a shorter check.
for need in wardynd wardyn-proxy wardyn-runnerd; do
  grep -qx "$need" <<<"$ALL_IMAGES" || { echo "FAIL $need: release.yml publishes no such image"; fails=$((fails+1)); }
done
# The EXACT identity of the release workflow run for the requested tag: an image or checksum file signed
# by any other tag's run is refused. (A promotion adds its own signature at the target tag: RELEASING.md.)
ID="https://github.com/cjohnstoniv/wardyn/.github/workflows/release.yml@refs/tags/$TAG"
ISS=https://token.actions.githubusercontent.com
for img in $IMAGES; do
  ref="ghcr.io/cjohnstoniv/$img:$V"
  digest=$(docker buildx imagetools inspect "$ref" --format '{{json .Manifest.Digest}}' 2>"$OUT/imagetools-$img.err" | tr -d '"')
  if [[ -z "$digest" ]]; then echo "FAIL $img: no index digest"; tail -3 "$OUT/imagetools-$img.err"; fails=$((fails+1)); continue; fi
  # The tag is mutable and is resolved once, above: the platform list is read from that digest, the one cosign verifies below.
  plats=$(docker buildx imagetools inspect "ghcr.io/cjohnstoniv/$img@$digest" --format '{{range .Manifest.Manifests}}{{.Platform.OS}}/{{.Platform.Architecture}} {{end}}' 2>/dev/null)
  # Every published index must carry both laptop architectures (an arm64 laptop pulls the same tag).
  for plat in linux/amd64 linux/arm64; do
    [[ " $plats" == *" $plat "* ]] || { echo "FAIL $img: index has no $plat [$plats]"; fails=$((fails+1)); }
  done
  if cosign verify "ghcr.io/cjohnstoniv/$img@$digest" --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" >"$OUT/cosign-$img.json" 2>"$OUT/cosign-$img.err"; then
    echo "OK   $img@$digest  [$plats]"
  else echo "FAIL $img cosign verify"; tail -3 "$OUT/cosign-$img.err"; fails=$((fails+1)); fi
done
echo "--- assets"
gh release view "$TAG" --repo cjohnstoniv/wardyn --json isPrerelease,isDraft,name,assets --jq '"prerelease=\(.isPrerelease) draft=\(.isDraft) assets=\(.assets|length) title=\(.name|tojson)", (.assets[].name)' | tee "$OUT/assets.txt"
# The Release title is "Wardyn $TAG", set by release.yml's draft and by release-patch.sh; releases before 0.10.0 were cut by hand and are not held to it.
# It is read JSON-encoded, on the first line only, so a title with line breaks can neither pass nor add names to the asset list below.
if [ "$(printf '%s\n' "${V%%-*}" 0.10.0 | sort -V | head -1)" = 0.10.0 ]; then
  title=$(head -1 "$OUT/assets.txt" | sed -n 's/^prerelease=[^ ]* draft=[^ ]* assets=[0-9]* title=//p')
  if [[ "$title" == "\"Wardyn $TAG\"" ]]; then echo "OK   release title"; else echo "FAIL release title: $title (want \"Wardyn $TAG\")"; fails=$((fails+1)); fi
  # A final must be published and not a prerelease, or releases/latest keeps serving the last final; an RC stays a prerelease.
  state=$(head -1 "$OUT/assets.txt" | sed -n 's/^\(prerelease=[^ ]* draft=[^ ]*\) .*/\1/p')
  want="prerelease=false draft=false"; [[ "$V" == *-* ]] && want="prerelease=true draft=false"
  if [[ "$state" == "$want" ]]; then echo "OK   release state ($state)"; else echo "FAIL release state: $state (want $want)"; fails=$((fails+1)); fi
fi
# Latest names the highest published final across every line, whatever V is: a patch to an older line leaves
# it on the newer line's final, and an RC never takes it. A failed read of the list fails the check.
relrc=0; read_releases 2>"$OUT/releases.err"
highest=$(highest_final)
latest=$(awk '$2 == "true" { print $1 }' <<<"$rels" | head -1)
if [ "$relrc" != 0 ]; then echo "FAIL latest release: the release list could not be read (gh release list --limit $limit exited $relrc)"; tail -3 "$OUT/releases.err"; fails=$((fails+1))
elif [ -z "$highest" ]; then echo "FAIL latest release: no published final release found"; fails=$((fails+1))
elif [ "$latest" = "$highest" ]; then echo "OK   latest release ($latest)"
else echo "FAIL latest release: ${latest:-none} (want $highest, the highest published final)"; fails=$((fails+1)); fi
# :latest on every image release.yml floats is that same final's image (anonymous reads: DOCKER_CONFIG is empty).
for img in $FLOATS; do
  [ -n "$highest" ] || break
  # wardynd joined the float in 0.12.3; before that final is published its :latest is still a build of main (#4194).
  [ "$img" != wardynd ] || [ "$(printf '%s\n' "${highest#v}" 0.12.3 | sort -V | head -1)" = 0.12.3 ] || continue
  dl=$(docker buildx imagetools inspect "ghcr.io/cjohnstoniv/$img:latest" --format '{{json .Manifest.Digest}}' 2>/dev/null | tr -d '"')
  dh=$(docker buildx imagetools inspect "ghcr.io/cjohnstoniv/$img:${highest#v}" --format '{{json .Manifest.Digest}}' 2>/dev/null | tr -d '"')
  if [[ -n "$dh" && "$dl" == "$dh" ]]; then echo "OK   $img:latest is $highest's image ($dh)"
  else echo "FAIL $img:latest is ${dl:-unreadable}, not $highest's image (${dh:-unreadable})"; fails=$((fails+1)); fi
done
have=$(tail -n +2 "$OUT/assets.txt" | sort -u)
for name in $(comm -23 <(echo "$expected") <(echo "$have")); do echo "FAIL missing asset: $name"; fails=$((fails+1)); done
for name in $(comm -13 <(echo "$expected") <(echo "$have")); do echo "FAIL unexpected asset: $name"; fails=$((fails+1)); done
[[ "$expected" == "$have" ]] && echo "OK   asset names match the expected set ($(echo "$expected" | wc -l))"
echo "--- SHA256SUMS"
rm -rf "$OUT/dl"; mkdir -p "$OUT/dl"
# Every asset, not a sample: the checksum pass below is only as strong as the set of files it can see.
gh release download "$TAG" --repo cjohnstoniv/wardyn --dir "$OUT/dl" >"$OUT/download.log" 2>&1 \
  || { echo "FAIL release download (exit $?)"; tail -3 "$OUT/download.log"; fails=$((fails+1)); }
ls "$OUT/dl"
if [[ -f "$OUT/dl/SHA256SUMS" ]]; then
  bundle=$(ls "$OUT/dl"/SHA256SUMS.* 2>/dev/null | head -5 | tr '\n' ' ')
  echo "signature material: $bundle"
  # The CLI installers (install-cli.sh, install-cli.ps1) verify SHA256SUMS.sig with SHA256SUMS.pem and nothing else, so
  # that pair is required and verified for every release; a Sigstore bundle, when the release has one, is verified too.
  if [[ -f "$OUT/dl/SHA256SUMS.sig" && -f "$OUT/dl/SHA256SUMS.pem" ]]; then
    cosign verify-blob "$OUT/dl/SHA256SUMS" --signature "$OUT/dl/SHA256SUMS.sig" --certificate "$OUT/dl/SHA256SUMS.pem" --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" && echo "OK   SHA256SUMS verify-blob (sig+pem)" || { echo "FAIL verify-blob (sig+pem)"; fails=$((fails+1)); }
  else echo "FAIL SHA256SUMS.sig and SHA256SUMS.pem are required: the CLI installers verify only that pair"; fails=$((fails+1)); fi
  for b in SHA256SUMS.sigstore.json SHA256SUMS.bundle; do
    [[ -f "$OUT/dl/$b" ]] || continue
    cosign verify-blob "$OUT/dl/SHA256SUMS" --bundle "$OUT/dl/$b" --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" && echo "OK   SHA256SUMS verify-blob ($b)" || { echo "FAIL verify-blob ($b)"; fails=$((fails+1)); }
  done
  # No ignore-missing flag: a file SHA256SUMS lists that was not downloaded is a failure, and so is a
  # release asset (other than the signature material) that SHA256SUMS does not list.
  (cd "$OUT/dl" && sha256sum -c SHA256SUMS) || { echo "FAIL checksum"; fails=$((fails+1)); }
  listed=$(awk '{x=$2; sub(/^\*/,"",x); sub(/^\.\//,"",x); print x}' "$OUT/dl/SHA256SUMS" | sort -u)
  # Walk the release's own asset list ($have), not the download folder: a partial download must not hide an asset.
  for f in $(grep -v '^SHA256SUMS' <<<"$have"); do
    grep -qxF "$f" <<<"$listed" || { echo "FAIL checksum: $f is a release asset that SHA256SUMS does not list"; fails=$((fails+1)); }
  done
else echo "FAIL SHA256SUMS missing"; fails=$((fails+1)); fi
echo "--- install.sh URL"
code=$(curl -s -o /dev/null -w '%{http_code}' "https://github.com/cjohnstoniv/wardyn/releases/download/$TAG/install.sh"); echo "install.sh -> HTTP $code"; [[ "$code" == 302 || "$code" == 200 ]] || fails=$((fails+1))
grep -c "releases/download/$TAG/install.sh" "$OUT/dl/install.sh" 2>/dev/null | sed 's/^/install.sh self-pin count: /'
echo "--- helm chart"
# The OCI tag is mutable, so the digest it resolves to now is signature-checked as the images are, and the chart's
# own metadata is read from that same digest: the verified bytes must be this release's chart.
for CHART_REF in $CHART_REFS; do
  cname=${CHART_REF##*/}; label="helm chart"; [ "$cname" = wardyn ] || label="helm chart $cname"
  cdigest=$(docker buildx imagetools inspect "$CHART_REF:$V" --format '{{json .Manifest.Digest}}' 2>"$OUT/imagetools-$cname.err" | tr -d '"')
  if [[ -z "$cdigest" ]]; then echo "FAIL $label: no digest"; tail -3 "$OUT/imagetools-$cname.err"; fails=$((fails+1)); continue; fi
  if cosign verify "$CHART_REF@$cdigest" --certificate-identity "$ID" --certificate-oidc-issuer "$ISS" >"$OUT/cosign-$cname.json" 2>"$OUT/cosign-$cname.err"; then
    echo "OK   $label@$cdigest"
  else echo "FAIL $label cosign verify"; tail -3 "$OUT/cosign-$cname.err"; fails=$((fails+1)); fi
  helm show chart "oci://$CHART_REF@$cdigest" >"$OUT/chart-$cname.txt" 2>&1
  grep -E '^(version|appVersion|name):' "$OUT/chart-$cname.txt" || { echo "FAIL $label"; fails=$((fails+1)); }
  app=$(sed -n 's/^appVersion:[[:space:]]*//p' "$OUT/chart-$cname.txt" | tr -d "\"'")
  cver=$(sed -n 's/^version:[[:space:]]*//p' "$OUT/chart-$cname.txt" | tr -d "\"'")
  [[ "$cver" == "$V" ]] || { echo "FAIL $label version '$cver' is not $V"; fails=$((fails+1)); }
  [[ "$app" == "$V" ]] || { echo "FAIL $label appVersion '$app' is not $V"; fails=$((fails+1)); }
  # The name inside the verified bytes is the chart this ref names: a swapped chart under the runner's ref is refused.
  [[ "$(sed -n 's/^name:[[:space:]]*//p' "$OUT/chart-$cname.txt" | tr -d "\"'")" == "$cname" ]] || { echo "FAIL $label name is not $cname"; fails=$((fails+1)); }
done
echo "fails=$fails"
if [[ $fails -eq 0 ]]; then rm -rf "$OUT"; else echo "evidence kept in $OUT"; fi
exit $(( fails > 255 ? 255 : fails ))
