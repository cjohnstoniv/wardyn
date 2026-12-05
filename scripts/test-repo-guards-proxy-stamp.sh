#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Part of guard 16 of scripts/test-repo-guards.sh. Not run on its own: test-repo-guards.sh sources it inside guard 16, so
# it shares its yq, bad, REL, NIGHTLY, stage_fail and ROOT.
#
# The images that judge a proxy image carry the release's proxy digests (internal/runner releaseProxyDigests and
# releaseProxyConfigDigests): wardynd, wardynd-fips and the Kubernetes runner image build after the proxy image, in
# release.yml's `images` and nightly's `buildx-smoke`, and take its digests as build-args. A row without them, or a job
# that does not wait for the proxy job, would ship an image that cannot prove a mirror's copy of the proxy image.
proxy_stamp_problems() { # <workflow file> <job that builds the three rows>
    local f="$1" job="$2" n a
    [ "$(yq -r ".jobs[\"$job\"].needs // [] | ([.] | flatten) | map(select(. == \"proxy-image\")) | length" "$f")" = 1 ] \
        || echo "$f: job '$job' does not list proxy-image in needs — its wardynd and runner image rows would build before the digests exist"
    for n in wardynd wardynd-fips wardyn-runnerd; do
        a="$(yq -r ".jobs[\"$job\"].strategy.matrix.include[] | select(.name == \"$n\") | .[\"build-args\"] // \"\"" "$f")"
        for k in proxy_digests:PROXY_DIGESTS proxy_config_digests:PROXY_CONFIG_DIGESTS; do
            printf '%s\n' "$a" | grep -qxE "[[:space:]]*${k#*:}=\\\$\{\{ needs\.proxy-image\.outputs\.${k%%:*} \}\}" \
                || echo "$f: $job's '$n' row has no ${k#*:}=\${{ needs.proxy-image.outputs.${k%%:*} }} build-arg"
        done
    done
    for k in proxy_digests proxy_config_digests; do
        [ "$(yq -r ".jobs[\"proxy-image\"].outputs.$k // \"\"" "$f")" != "" ] || echo "$f: job 'proxy-image' exposes no $k output"
    done
}
for pair in "$REL images" "$NIGHTLY buildx-smoke"; do
    set -- $pair
    while IFS= read -r line; do
        [ -n "$line" ] && { bad "$line"; stage_fail=1; }
    done <<<"$(proxy_stamp_problems "$1" "$2")"
done
# The check must catch what it exists for: a row without the build-args, and a job without the needs.
mut_dir="$(mktemp -d)"
for mut in "$REL@@images@@.jobs.images.strategy.matrix.include[] |= (select(.name == \"wardynd\") | .[\"build-args\"] = \"RELEASE_BUILD=true\")" \
           "$REL@@images@@.jobs.images.needs = [\"preflight-green\"]" \
           "$NIGHTLY@@buildx-smoke@@.jobs[\"buildx-smoke\"].strategy.matrix.include[] |= (select(.name == \"wardyn-runnerd\") | .[\"build-args\"] = \"RELEASE_BUILD=true\")" \
           "$NIGHTLY@@buildx-smoke@@.jobs[\"buildx-smoke\"].needs = []"; do
    src="${mut%%@@*}"; rest="${mut#*@@}"; job="${rest%%@@*}"; expr="${rest#*@@}"
    yq "$expr" "$src" >"$mut_dir/wf.yml"
    [ -n "$(proxy_stamp_problems "$mut_dir/wf.yml" "$job")" ] \
        || { bad "guard 16 self-test: a planted $job without its proxy digests went unnoticed ($expr)"; stage_fail=1; }
done
rm -rf "$mut_dir"
bash scripts/test-proxy-image-digests.sh >/dev/null \
    || { bad "scripts/test-proxy-image-digests.sh failed — the digests a release stamps could be empty or partial"; stage_fail=1; }

# The proxy-image jobs are staged as release.yml builds them: the same build-args, taken from the matrix row.
for n in $(yq -r '.jobs["proxy-image"].strategy.matrix.include[].name' "$REL"); do
    rel_args="$(yq -r ".jobs[\"proxy-image\"].strategy.matrix.include[] | select(.name == \"$n\") | .[\"build-args\"] // \"\"" "$REL")"
    stage_args="$(yq -r ".jobs[\"proxy-image\"].strategy.matrix.include[] | select(.name == \"$n\") | .[\"build-args\"] // \"\"" "$NIGHTLY")"
    [ "$rel_args" = "$stage_args" ] \
        || { bad "$NIGHTLY: '$n' build-args differ from $REL's proxy-image row — release: [$rel_args] vs nightly: [$stage_args]"; stage_fail=1; }
done
got_args="$(yq -r ".jobs[\"proxy-image\"] | $bps | .with[\"build-args\"]" "$NIGHTLY")"
[ "$got_args" = '${{ matrix.build-args }}' ] \
    || { bad "$NIGHTLY: proxy-image's build step must take build-args from the matrix row, not '$got_args'"; stage_fail=1; }
