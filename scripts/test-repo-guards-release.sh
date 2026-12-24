#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# Guards 26-29 and 31 of scripts/test-repo-guards.sh: the release.yml and nightly.yml checks (CLI targets,
# Go module seeding, watched kind walks, write steps tied to a release tag ref, the guest agent's stamp). They sit in their own
# file to keep test-repo-guards.sh under the file-size limit. Not run on its own: test-repo-guards.sh
# sources it after guard 25, so these guards share its fail, bad, ok, REL, NIGHTLY and NOTIFY_EXEMPT.
#  40. preflight-green refuses a release tag that does not name the tree's own version.
#  38. float-latest joins the alias writers' concurrency group only for a run that can write (#4316).
#  37. release.yml checks each image SBOM's own scan for components before the lockfile merge.
#  36. ci.yml's go legs build with the Makefile recipes' flags; one split directory.
#  34. nightly.yml's concurrency group: a dispatch shares its ref and scope's group; a called run gets its own.
#  35. lane-check.yml's steps equal the ci.yml jobs they copy (ordered, with the named omissions).
#  33. codeql.yml runs only once WARDYN_CODEQL_ADVANCED is 'true', and #3672's
#      exclusion stays one rule on one file.

# ── 26. release.yml's CLI targets, upload steps and asserted assets agree ────
# The binaries job builds every TARGETS entry in one step, but each target has its
# own fixed upload step and its own line in the release-asset assert. A target in
# one list and not the others builds a CLI that never ships, or fails only on the
# tag. Windows ships wardyn-windows-<arch>.exe.
cli_targets="$(sed -n 's/^ *TARGETS: "\(.*\)"$/\1/p' "$REL" | tr ' ' '\n' | sed '/^$/d; s#/#-#' | sort)"
cli_uploads="$(sed -n 's/^ *name: cli-\([a-z0-9]*-[a-z0-9]*\)$/\1/p' "$REL" | sort)"
cli_asserted="$(sed -n '/Assert every required asset actually landed/,/done$/p' "$REL" \
    | grep -oE 'wardyn-(linux|darwin|windows)-[a-z0-9]+(\.exe)?' | sed 's/^wardyn-//' | sort -u)"
cli_want_assert="$(printf '%s\n' "$cli_targets" | sed '/^windows-/s/$/.exe/' | sort)"
if [ -z "$cli_targets" ]; then
    bad "release.yml: no binaries TARGETS line found — guard 26 checks nothing"
elif [ "$cli_uploads" != "$cli_targets" ] || [ "$cli_asserted" != "$cli_want_assert" ]; then
    bad "release.yml: CLI TARGETS ($(echo $cli_targets)) != upload steps cli-* ($(echo $cli_uploads)) or asserted assets ($(echo $cli_asserted)); a target needs its cli-<os>-<arch> upload step and its wardyn-<os>-<arch> (.exe on windows) assert line"
else
    ok "release.yml's $(echo "$cli_targets" | wc -l) CLI targets each have an upload step and an asserted release asset"
fi

# ── 27. nightly image builds take their Go modules from the job, not the proxy ─
# #3469: every buildx build re-downloaded all Go modules, so one module-proxy stream
# error failed a whole multi-arch build. The nightly job fills the module cache once and
# passes it as the `gomodcache` build context, and each Go Dockerfile it builds declares
# that stage (empty unless passed). release.yml keeps the cold fetch (release
# reproducibility, DECISIONS-010.md:1137), so it must pass no build-contexts at all.
gm_fail=0
gm_bps='.steps[] | select((.uses // "") | test("^docker/build-push-action@"))'
gm_ctx="$(yq -r ".jobs[\"buildx-smoke\"] | $gm_bps | .with[\"build-contexts\"] // \"\"" "$NIGHTLY")"
case "$gm_ctx" in
    "$WANT_CTX") ;;
    *) bad "$NIGHTLY: buildx-smoke's build step does not pass the filled Go module cache as 'gomodcache=' build-contexts (got '$gm_ctx') — each image build would fetch every module from the proxy (#3469)"; gm_fail=1 ;;
esac
gm_fill="$(yq -r '.jobs["buildx-smoke"].steps[] | select(.id == "gomod") | .run' "$NIGHTLY")"
case "$gm_fill" in
    *"go mod download"*"cache/download"*) ;;
    *) bad "$NIGHTLY: buildx-smoke has no step id 'gomod' that runs go mod download and outputs the cache/download dir (#3469)"; gm_fail=1 ;;
esac
gm_fill_at="$(yq -r '.jobs["buildx-smoke"].steps | to_entries | .[] | select(.value.id == "gomod") | .key' "$NIGHTLY")"
gm_build_at="$(yq -r ".jobs[\"buildx-smoke\"].steps | to_entries | .[] | select((.value.uses // \"\") | test(\"^docker/build-push-action@\")) | .key" "$NIGHTLY")"
if [ -z "$gm_fill_at" ] || [ -z "$gm_build_at" ] || [ "$gm_fill_at" -ge "$gm_build_at" ]; then
    bad "$NIGHTLY: buildx-smoke's gomod fill step must come before its build step (fill at '${gm_fill_at}', build at '${gm_build_at}')"; gm_fail=1
fi
gm_rows="$(yq -r '.jobs["buildx-smoke"].strategy.matrix.include[] | .name + " " + .dockerfile + " " + (.gomod // "")' "$NIGHTLY")"
while read -r gm_name gm_df gm_flag; do
    [ -n "$gm_name" ] || continue
    if grep -qE '^[^#]*go mod download' "$gm_df"; then
        [ "$gm_flag" = true ] || { bad "$NIGHTLY: buildx-smoke row '$gm_name' builds $gm_df, which downloads Go modules, but its gomod flag is not \"true\" — it would fetch cold"; gm_fail=1; }
        grep -q '^FROM scratch AS gomodcache$' "$gm_df" && grep -q 'from=gomodcache' "$gm_df" \
            || { bad "$gm_df: downloads Go modules but lacks the 'gomodcache' stage and its bind mount — the nightly seed would be ignored (#3469)"; gm_fail=1; }
    fi
done <<<"$gm_rows"
if [ "$(yq -r '[.jobs[].steps[]? | select((.uses // "") | test("^docker/build-push-action@")) | select(.with["build-contexts"])] | length' "$REL")" != 0 ]; then
    bad "$REL: a docker/build-push-action step passes build-contexts — release keeps the cold Go module fetch (DECISIONS-010.md:1137)"; gm_fail=1
fi
# Every Dockerfile that downloads Go modules retries the fetch (#3469); vm-linux, added after it, did not.
while read -r gm_df; do
    if grep -E '^[^#]*go mod download' "$gm_df" | grep -qv 'for i in 1 2 3; do go mod download && break'; then
        bad "$gm_df: 'go mod download' outside the three-try retry loop, so one module-proxy stream error fails the build (#3469)"; gm_fail=1
    fi
done < <(git ls-files '*Dockerfile*')
if [ "$gm_fail" = 0 ]; then ok "image builds retry the Go module fetch, nightly ones seed it from the job; release.yml builds cold"; fi

# ── 28. the kind walks stay watched, matrix legs included ────────────────────
# #3439: green-by-tree.sh reads a watched matrix job through its "name (leg)" rows, so
# k6-kind-conformance and kind-acceptance-walks (matrix jobs) and the three single walks that
# were exempt only until they had gone green are on release.yml's watched=, and none is back in
# NOTIFY_EXEMPT. A job with a matrix and no `name:` still reports "<id> (<leg>)", so the id prefixes the leg.
# Every watched job, and every exempt one that has a date to become watched, must report under a name green-by-tree.sh matches.
walk_fail=0
walk_watched="$(yq -r '.jobs["preflight-green"].steps[].run // ""' "$REL" | sed -n 's/^ *watched="\(.*\)"$/\1/p' | head -1)"
for job in kind-survival-walk k6-kind-conformance kind-acceptance-walks hybrid-walk kind-upgrade-walk; do
    case " $walk_watched " in *" $job "*) ;; *) bad "$REL: preflight-green's watched= lacks '$job' (#3439)"; walk_fail=1 ;; esac
    case " $NOTIFY_EXEMPT " in *" $job "*) bad "scripts/test-repo-guards.sh: NOTIFY_EXEMPT names '$job', which green-by-tree.sh can watch since #3439"; walk_fail=1 ;; esac
done
for job in $walk_watched $(sed 's/=[^ ]*//g' <<<"$NOTIFY_EXEMPT_UNTIL"); do
    case "$(yq -r ".jobs[\"$job\"].name // \"$job\"" "$NIGHTLY")" in
        "$job"|"$job ("*) ;;
        *) bad "$NIGHTLY: job '$job' has a name that is neither '$job' nor '$job (<leg>)' — green-by-tree.sh cannot match its checks"; walk_fail=1 ;;
    esac
done
if [ "$walk_fail" = 0 ]; then ok "the five kind walks are watched by release.yml and none is exempt; every watched or dated job reports under its own id"; fi

# ── 29. release.yml writes only on a release tag ref ─────────────────────────
# A step that leaves the runner (registry push or copy, signature, attestation, Release upload,
# notarization) must run only when the ref is a vX.Y.Z tag, so a dispatch off a branch, or a fork's
# branch, can publish nothing even with dry_run=false. A step counts as guarded only when
#   (i)   its own `if`, or its job's `if`, holds startsWith(github.ref, 'refs/tags/v') un-negated,
#         with no `||` anywhere in that expression; or
#   (ii)  its `with.push` holds the same, again with no `||`, or its `with.outputs` is exactly
#         `inputs.dry_run != true && startsWith(...) && format('...', matrix.name) || ''`; a step that sets both
#         keys is refused; or
#   (iii) its OWN env sets DRY_RUN to `inputs.dry_run == true || !startsWith(...)` or PUBLISH to
#         `inputs.dry_run != true && startsWith(...)`, exactly, and its run text reads that variable.
# A job-level env never stands in for a step: a write step added to a job must carry its own guard.
# The yq pipeline prints one row per write step with "guarded" true/false and awk filters, because
# yq 4.44's select() on a value that does not depend on `.` keeps every row.
release_write_steps() { # <workflow> -> "<guarded>\t<job>\t<step>" for each step that runs a write command
    WRITE_RE='docker( buildx)?( [a-z-]+)* push|--push|imagetools +create|(^|[^A-Za-z0-9_-])cosign +(sign|sign-blob|attest|attach|copy)([^A-Za-z0-9_-]|$)|(^|[^A-Za-z0-9_-])crane +(copy|cp|tag|push|mutate)([^A-Za-z0-9_-]|$)|skopeo +copy|(^|[^A-Za-z0-9_-])regctl([^A-Za-z0-9_-]|$)|gh +release +(create|edit|upload|delete)|gh +api .*(-X|--method)[ =]*(POST|PUT|PATCH|DELETE)|notarytool|git +push|oras +push|helm +push|build-runner-pkg\.sh|float-latest\.sh' \
    TAG_POS="(^|[^!])startsWith\\(github\\.ref, 'refs/tags/v'\\)" \
    OUT_TAG="^[$][{][{] inputs\\.dry_run != true && startsWith\\(github\\.ref, 'refs/tags/v'\\) && format\\('[^']*', matrix\\.name\\) [|][|] '' [}][}]\$" \
    ENV_DRY="\${{ inputs.dry_run == true || !startsWith(github.ref, 'refs/tags/v') }}" \
    ENV_PUBLISH="\${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') }}" \
    yq -r '
      .jobs | to_entries[] | .key as $j
      | (.value.if // "" | tostring) as $jif
      | .value.steps[]?
      | ((.run // "x") | split("\n") | map(select(test("^\\s*#") | not)) | join("\n")) as $code
      | ($code | test(strenv(WRITE_RE))) as $w
      | ((.uses // "") | test("^(docker/build-push-action|actions/attest-build-provenance)@")) as $u
      | (.if // "" | tostring) as $sif
      | (.with.push // "" | tostring) as $push
      | (.with.outputs // "" | tostring) as $outs
      | ((($sif | test(strenv(TAG_POS))) and (($sif | test("[|][|]")) | not))
         or (($jif | test(strenv(TAG_POS))) and (($jif | test("[|][|]")) | not))
         or (($push | test(strenv(TAG_POS))) and (($push | test("[|][|]")) | not) and $outs == "")
         or (($outs | test(strenv(OUT_TAG))) and $push == "")
         or ((.env.DRY_RUN // "" | tostring) == strenv(ENV_DRY) and ($code | test("[$][{]?DRY_RUN([^A-Za-z0-9_]|$)")))
         or ((.env.PUBLISH // "" | tostring) == strenv(ENV_PUBLISH) and ($code | test("[$][{]?PUBLISH([^A-Za-z0-9_]|$)")))) as $g
      | [($w or $u), $g, $j, (.name // .uses // "unnamed step")] | @tsv' "$1" \
    | awk -F'\t' '$1 == "true" { print $2 "\t" $3 "\t" $4 }'
}
unguarded_release_writes() { release_write_steps "$1" | awk -F'\t' '$1 == "false" { print $2 " / " $3 }'; }
tag_fail=0
planted="$(mktemp -d)"
cat >"$planted/w.yml" <<'PLANT'
jobs:
  steps-ok:
    steps:
      - name: sign on a tag
        if: inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v')
        run: cosign sign --yes "$REF"
      - name: build and push on a tag
        uses: docker/build-push-action@v7
        with:
          push: ${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') }}
      - name: build and push by digest on a tag
        uses: docker/build-push-action@v7
        with:
          outputs: ${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') && format('type=image,name=x/{0},push=true', matrix.name) || '' }}
      - name: guarded through its own env
        env:
          DRY_RUN: ${{ inputs.dry_run == true || !startsWith(github.ref, 'refs/tags/v') }}
        run: DRY_RUN="$DRY_RUN" scripts/build-runner-pkg.sh --out x.pkg
      - name: publish flag
        env:
          PUBLISH: ${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') }}
        run: |
          if [ "$PUBLISH" != "true" ]; then exit 0; fi
          helm push x.tgz oci://ghcr.io/x
      - name: reads and comments are not writes
        run: |
          # cosign sign would go here
          gh release view "$TAG"
          gh api repos/x/y --jq .id
          cosign verify "$REF"
  job-ok:
    if: ${{ !cancelled() && startsWith(github.ref, 'refs/tags/v') }}
    steps:
      - name: upload
        run: gh release upload "$TAG" assets/*
  bad-sign:
    steps:
      - name: sign anywhere
        if: inputs.dry_run != true
        run: cosign sign --yes "$REF"
  bad-or:
    steps:
      - name: sign on a tag or a real run
        if: inputs.dry_run != true || startsWith(github.ref, 'refs/tags/v')
        run: cosign sign --yes "$REF"
  bad-negated:
    steps:
      - name: sign off a tag
        if: '!startsWith(github.ref, ''refs/tags/v'')'
        run: cosign sign --yes "$REF"
  bad-push:
    steps:
      - uses: docker/build-push-action@v7
        with:
          push: ${{ inputs.dry_run != true }}
  bad-outputs:
    steps:
      - name: push by digest anywhere
        uses: docker/build-push-action@v7
        with:
          outputs: type=image,name=x/y,push-by-digest=true,push=true
      - name: push by digest off a tag
        uses: docker/build-push-action@v7
        with:
          outputs: ${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') && format('type=image,name=x/{0}', matrix.name) || 'type=image,name=x/y,push=true' }}
      - name: outputs beside a guarded push
        uses: docker/build-push-action@v7
        with:
          push: ${{ inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v') }}
          outputs: type=image,name=x/y,push=true
  bad-script:
    steps:
      - name: notarize
        run: |
          xcrun notarytool submit x.pkg --wait
  bad-job-env:
    env:
      DRY_RUN: ${{ inputs.dry_run == true || !startsWith(github.ref, 'refs/tags/v') }}
    steps:
      - name: sign with only a job-level env
        run: cosign sign --yes "$REF"
  bad-env-unread:
    steps:
      - name: env set but never read
        env:
          DRY_RUN: ${{ inputs.dry_run == true || !startsWith(github.ref, 'refs/tags/v') }}
        run: cosign sign --yes "$REF"
  bad-other-writers:
    steps:
      - name: imagetools
        run: docker buildx imagetools create -t ghcr.io/x/y:1 ghcr.io/x/y@sha256:0
      - name: crane
        run: crane copy a b
      - name: skopeo
        run: skopeo copy docker://a docker://b
      - name: regctl
        run: regctl image copy a b
      - name: gh api post
        run: gh api -X POST repos/x/y/releases
      - name: attach
        run: cosign attach sbom --sbom s.json "$REF"
PLANT
planted_hits="$(unguarded_release_writes "$planted/w.yml" | sort | tr '\n' '|')"
planted_want="bad-env-unread / env set but never read|bad-job-env / sign with only a job-level env|bad-negated / sign off a tag|bad-or / sign on a tag or a real run|bad-other-writers / attach|bad-other-writers / crane|bad-other-writers / gh api post|bad-other-writers / imagetools|bad-other-writers / regctl|bad-other-writers / skopeo|bad-outputs / outputs beside a guarded push|bad-outputs / push by digest anywhere|bad-outputs / push by digest off a tag|bad-push / docker/build-push-action@v7|bad-script / notarize|bad-sign / sign anywhere|"
if [ "$planted_hits" != "$planted_want" ]; then
    bad "guard 29 self-test: the detector found '$planted_hits', wanted '$planted_want' (guarded steps, reads and comments must pass; every planted write must be named)"; tag_fail=1
fi
rm -rf "$planted"
rel_writes="$(release_write_steps "$REL" | wc -l)"
rel_loose="$(unguarded_release_writes "$REL" | tr '\n' ';')"
if [ "$rel_writes" -lt 20 ]; then
    bad "$REL: guard 29 found only $rel_writes write steps (expected 20 or more) — the detector no longer reads the workflow"; tag_fail=1
fi
if [ -n "$rel_loose" ]; then
    bad "$REL: write steps with no un-negated startsWith(github.ref, 'refs/tags/v') on the step's or job's if (no ||), its with.push or with.outputs, or its own DRY_RUN/PUBLISH env that its script reads: $rel_loose — add it, ANDed with the dry_run condition"; tag_fail=1
fi
if [ "$tag_fail" = 0 ]; then ok "all $rel_writes release.yml write steps are tied to a release tag ref (self-test catches $(printf %s "$planted_want" | tr -cd "|" | wc -c) planted violations)"; fi

# ── 31. release.yml reads the release stamp back from the packaged guest agent ─
# #3636: the agent has no version command and -trimpath hides -ldflags from the build info, so the
# package step could not tell a stamped agent from an unstamped one. runner-pkg's last step before the
# upload runs scripts/check-release-stamp.sh on the agent inside the expanded package; the script's own
# test (stub `go`) proves it refuses an unstamped binary.
stamp_run="$(yq -r '.jobs["runner-pkg"].steps[] | select(.name == "The packaged guest agent carries the release stamp") | .run' "$REL")"
stamp_at="$(yq -r '.jobs["runner-pkg"].steps | to_entries | .[] | select(.value.name == "The packaged guest agent carries the release stamp") | .key' "$REL")"
pkg_at="$(yq -r '.jobs["runner-pkg"].steps | to_entries | .[] | select((.value.name // "") | test("^Build, sign and notarize")) | .key' "$REL")"
case "$stamp_run" in
    *'*/Payload/usr/local/wardyn/bin/wardyn-guest-agent'*'scripts/check-release-stamp.sh "$agent"'*) stamp_ok=1 ;;
    *) stamp_ok=0 ;;
esac
if [ "$stamp_ok" != 1 ] || [ -z "$stamp_at" ] || [ -z "$pkg_at" ] || [ "$stamp_at" -le "$pkg_at" ]; then
    bad "$REL: runner-pkg has no step after the package build that runs scripts/check-release-stamp.sh on the packaged wardyn-guest-agent (#3636) — a release could ship an agent without the stamp"
elif ! bash "$ROOT/scripts/test-check-release-stamp.sh" >/dev/null 2>&1; then
    bad "scripts/test-check-release-stamp.sh failed — check-release-stamp.sh no longer tells a stamped binary from an unstamped one (#3636)"
else
    ok "release.yml checks the packaged guest agent's release stamp, and the check refuses an unstamped binary"
fi

# ── 36. ci.yml's go job: matrix.build equals the Makefile recipe's flags, and both split steps name one directory ──
# CI-1 (r2, M1): with internal/api's tests split into slices of prebuilt binaries, the make step runs those files as
# given, so the go job's `matrix.build` decides which tags and flags internal/api's tests are built with, and nothing
# else ties it to the test-report* recipes. A recipe changed without its leg (or the reverse) would run internal/api
# under the old tag set, green, while every other package uses the new one. This guard compares each leg's `build:`
# with the recipe's words between the suite name and `./...` plus ` -covermode=atomic -coverpkg=./...`, and needs the
# two steps that set WARDYN_TEST_REPORT_SPLIT_DIR (the prebuild and the make step) to give it the same value.
ci_split_problems() {
    local ci="$1" mk="$2" rows suite tgt build want bins
    rows="$(yq -r '.jobs.go.strategy.matrix.include[] | .suite + " " + .target + " " + .build' "$ci" 2>/dev/null)" || rows=""
    [ -n "$rows" ] || { echo "the go job has no readable matrix legs"; return 0; }
    while read -r suite tgt build; do
        want="$(sed -nE "s#^[[:space:]]+WARDYN_TEST_PG= \./scripts/test-report\.sh ${suite} (.*) \./\.\.\.\$#\1#p" "$mk" | head -1)"
        if [ -z "$want" ]; then
            echo "leg $suite: no 'WARDYN_TEST_PG= ./scripts/test-report.sh $suite … ./...' recipe line in the Makefile"
        elif [ "$build" != "$want -covermode=atomic -coverpkg=./..." ]; then
            echo "leg $suite: build is '$build' but the Makefile recipe says '$want -covermode=atomic -coverpkg=./...'"
        fi
    done <<< "$rows"
    bins="$(yq -r '.jobs.go.steps[] | .env.WARDYN_TEST_REPORT_SPLIT_DIR // ""' "$ci" 2>/dev/null)"
    [ "$(printf '%s\n' "$bins" | sed '/^$/d' | wc -l)" = 2 ] || echo "exactly two go-job steps (the prebuild and the make step) must set WARDYN_TEST_REPORT_SPLIT_DIR"
    [ "$(printf '%s\n' "$bins" | sed '/^$/d' | sort -u | wc -l)" = 1 ] || echo "the go job's two WARDYN_TEST_REPORT_SPLIT_DIR values differ"
}
split_ci="$(mktemp -d)"
split_real="$(ci_split_problems .github/workflows/ci.yml Makefile)"
cp .github/workflows/ci.yml "$split_ci/ci.yml"
sed -i 's#build: -race -tags docker -covermode#build: -race -covermode#' "$split_ci/ci.yml"
split_plant="$(ci_split_problems "$split_ci/ci.yml" Makefile)"
cp .github/workflows/ci.yml "$split_ci/one.yml"
sed -i '0,/WARDYN_TEST_REPORT_SPLIT_DIR:/{/WARDYN_TEST_REPORT_SPLIT_DIR:/d}' "$split_ci/one.yml"
split_plant_one="$(ci_split_problems "$split_ci/one.yml" Makefile)"
rm -rf "$split_ci"
if [ -n "$split_real" ]; then
    bad "ci.yml's go job and the Makefile disagree about how internal/api's tests are built (CI-1): $split_real"
elif [ -z "$split_plant" ] || [ -z "$split_plant_one" ]; then
    bad "guard 36's plants (a leg without its -tags, a split step without its directory) were not both caught, so the guard checks nothing"
else
    ok "ci.yml's go legs build with the Makefile recipes' flags, and the two split steps name one directory"
fi

# ── 34. nightly.yml's concurrency key: a dispatch shares its ref and scope's group, a called run gets its own ──
# The run-id suffix belongs to the called arm only. With `A && '' || B` the empty string is falsy, so B always won and
# every dispatch got a group of its own: a re-dispatch never cancelled the run it replaced. No local tool evaluates a
# GitHub expression, so this pins the exact line, and refuses the always-falsy arm anywhere in the file.
nightly_group_line="  group: nightly-\${{ github.event_name }}-\${{ github.ref }}-\${{ inputs.scope || 'full' }}\${{ (github.event_name != 'schedule' && github.event_name != 'workflow_dispatch') && format('-{0}', github.run_id) || '' }}"
nightly_group_problems() {
    local f="$1"
    [ "$(grep -cxF -- "$nightly_group_line" "$f")" = 1 ] \
        || echo "the concurrency group is not exactly the pinned line"
    ! grep -qF "&& '' ||" "$f" || echo "a line has the always-falsy '&& '' ||' arm"
}
group_plant="$(mktemp -d)"
sed "s#^  group: nightly-.*#  group: nightly-\${{ github.event_name }}-\${{ github.ref }}-\${{ inputs.scope || 'full' }}\${{ (github.event_name == 'schedule' || github.event_name == 'workflow_dispatch') \&\& '' || format('-{0}', github.run_id) }}#" "$NIGHTLY" > "$group_plant/nightly.yml"
group_real="$(nightly_group_problems "$NIGHTLY")"
group_planted="$(nightly_group_problems "$group_plant/nightly.yml")"
rm -rf "$group_plant"
if [ -n "$group_real" ]; then
    bad "$NIGHTLY: $group_real: a dispatch must share its ref and scope's group, so a re-dispatch cancels the run it replaces; a called run must not"
elif [ -z "$group_planted" ]; then
    bad "guard 34's plant (the old always-falsy group line) was not caught, so the guard checks nothing"
else
    ok "nightly.yml's concurrency group gives a dispatch its ref and scope's group and a called run its own"
fi

# ── 35. lane-check.yml's steps are copies of the ci.yml jobs they stand in for ──
# lane-check.yml runs go (lint), go (unit) and the store and race Postgres shards on a dispatched lane branch. A copy that
# drifts from ci.yml proves nothing about the train, so each lane-check job's whole ordered step list (unnamed steps
# included) must equal its ci.yml job's, after the named omissions: the go job's docs-only step and every job's cache save.
# `if` is not compared, since lane-check drops the `needs.changes` conditions.
LC=.github/workflows/lane-check.yml
if [ -f "$LC" ]; then
    if ! command -v yq >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
        bad "guard 35 needs yq and jq (lane-check.yml parity); install them"
    else
        lc_steps() {  # FILE JOB OMIT_JSON: the job's steps, without the omitted names, as one JSON array
            yq -o=json ".jobs[\"$2\"].steps" "$1" |
                jq -c --argjson omit "$3" '[.[] | select(((.name // "") as $n | $omit | index($n)) == null) | {name, id, uses, with, run, env, shell, "working-directory", "timeout-minutes", "continue-on-error"}]'
        }
        lc_save='"Save Go build cache (push to main only)"'
        lc_docs='"Docs- or console-only change — the guard packages only (no race, no coverage)"'
        lc_pair() {  # CI_FILE LANE_FILE LANE_JOB CI_JOB OMIT_JSON
            local a b
            a="$(lc_steps "$1" "$4" "$5")"
            b="$(lc_steps "$2" "$3" '[]')"
            [ -n "$a" ] && [ "$a" != null ] && [ "$a" = "$b" ] \
                || echo "lane-check job '$3' differs from ci.yml's '$4' (ordered steps, minus the named omissions)"
        }
        lc_problems() {  # CI_FILE LANE_FILE: one line per difference
            local ci="$1" lane="$2"
            lc_pair "$ci" "$lane" lint go-lint "[$lc_save]"
            lc_pair "$ci" "$lane" unit go "[$lc_docs,$lc_save]"
            lc_pair "$ci" "$lane" pg test-pg-shard "[$lc_save]"
            lc_pair "$ci" "$lane" scripts compose '["Pull Docker Hub images through mirror.gcr.io (Docker Hub 429s)","docker compose config (validate)"]'
            # Each job's own condition, by name: the lane jobs skip when sandbox_qual, tetragon_qual or api_measure is true, and each
            # qualification job runs only on its own input. A set of conditions would let two jobs swap theirs, or a job lose
            # its condition, unseen.
            lc_pre="startsWith(github.ref, 'refs/heads/lane/')"
            lc_lane="$lc_pre && !inputs.sandbox_qual && !inputs.tetragon_qual && !inputs.api_measure"
            [ "$(yq -o=json '.jobs' "$lane" | jq -r 'to_entries[] | "\(.key)=\(.value.if)"' | sort)" \
                = "$(printf '%s\n' "api-measure=$lc_pre && inputs.api_measure" "lint=$lc_lane" "pg=$lc_lane" "sandbox-qual=$lc_pre && inputs.sandbox_qual" "scripts=$lc_lane" \
                    "tetragon-qual=$lc_pre && inputs.tetragon_qual" "unit=$lc_lane")" ] \
                || echo "lane-check jobs lint, unit, pg and scripts must each be $lc_lane, sandbox-qual must be $lc_pre && inputs.sandbox_qual, tetragon-qual must be $lc_pre && inputs.tetragon_qual, api-measure must be $lc_pre && inputs.api_measure, and there must be no other job"
            [ "$(yq -o=json -I0 '.on | keys' "$lane")" = '["workflow_dispatch"]' ] \
                || echo "lane-check's on: must hold workflow_dispatch only"
            ! yq -r '.jobs[].steps[].uses // ""' "$lane" | grep -q '^actions/cache/save@' \
                || echo "a lane-check step saves a cache; a lane ref's entries would be readable by no train"
        }
        lc_plant="$(mktemp -d)"
        lc_real="$(lc_problems .github/workflows/ci.yml "$LC")"
        # Six plants, each of which must fail: one run line changed, one unnamed step's fetch-depth deleted, one named step deleted, a lane job given the
        # sandbox-qual condition, a job left with no condition, and a lane job that still runs on a tetragon_qual dispatch.
        sed '0,/run: make ${{ matrix.target }}/s//run: make ${{ matrix.target }} -x/' "$LC" > "$lc_plant/run.yml"
        yq 'del(.jobs.lint.steps[0].with.fetch-depth)' "$LC" > "$lc_plant/depth.yml"
        yq 'del(.jobs.lint.steps[] | select(.name == "Whole-tree guard tests (every Go test that reads the repository)"))' "$LC" > "$lc_plant/gone.yml"
        yq '.jobs.lint.if = .jobs["sandbox-qual"].if' "$LC" > "$lc_plant/ifswap.yml"
        yq 'del(.jobs.pg.if)' "$LC" > "$lc_plant/ungated.yml"
        yq '.jobs.unit.if = "startsWith(github.ref, '"'refs/heads/lane/'"') && !inputs.sandbox_qual"' "$LC" > "$lc_plant/tgrun.yml"
        lc_missed=""
        for p in run depth gone ifswap ungated tgrun; do
            [ -n "$(lc_problems .github/workflows/ci.yml "$lc_plant/$p.yml")" ] || lc_missed="$lc_missed $p"
        done
        rm -rf "$lc_plant"
        if [ -n "$lc_real" ]; then
            bad "$LC: $lc_real"
        elif [ -n "$lc_missed" ]; then
            bad "guard 35's plants were not caught ($lc_missed ), so the guard checks nothing"
        else
            ok "lane-check.yml's steps equal the ci.yml jobs they copy (self-test catches a changed run line, a dropped fetch-depth and a deleted step)"
        fi
    fi
fi

# ── 33. CodeQL stays off until its repository variable is set, and its one exclusion stays narrow ──
# codeql.yml must not run while default setup is on (GitHub refuses the upload and the job goes red), so every job
# is gated on the repository variable. The overlay-proofs false positive is dropped by rule id and file
# (scripts/codeql-sarif-drop.sh); nothing may widen that to another rule, another workflow or every file.
CQ=.github/workflows/codeql.yml
if [ -f "$CQ" ]; then
    cq_fail=0
    for job in $(awk '/^jobs:/{j=1;next} j && /^  [A-Za-z0-9_-]+:$/{gsub(/[ :]/,"");print}' "$CQ"); do
        block="$(awk -v j="  $job:" '$0==j{f=1;next} f&&/^  [A-Za-z0-9_-]+:$/{exit} f{print}' "$CQ")"
        printf '%s\n' "$block" | grep -qxF "    if: vars.WARDYN_CODEQL_ADVANCED == 'true'" \
            || { bad "$CQ: job '$job' is not gated on exactly \`if: vars.WARDYN_CODEQL_ADVANCED == 'true'\`"; cq_fail=1; }
    done
    hits="$(grep -rn 'poisonable-step' .github scripts --include='*.yml' --include='*.yaml' --include='*.sh' | grep -v '^scripts/test-' || true)"
    [ "$(printf '%s\n' "$hits" | grep -c .)" = 1 ] && printf '%s' "$hits" | grep -q '^scripts/codeql-sarif-drop.sh:[0-9]*:RULE=actions/cache-poisoning/poisonable-step$' \
        || { bad "the poisonable-step exclusion must be named once, as scripts/codeql-sarif-drop.sh's RULE: ${hits:-none}"; cq_fail=1; }
    grep -qx 'FILE=.github/workflows/overlay-proofs.yml' scripts/codeql-sarif-drop.sh \
        || { bad "scripts/codeql-sarif-drop.sh's FILE must be exactly .github/workflows/overlay-proofs.yml"; cq_fail=1; }
    [ "$(grep -c 'run: .wardyn-ci/scripts/codeql-sarif-drop.sh ' "$CQ")" = 1 ] && [ "$(grep -c 'codeql-sarif-drop.sh' "$CQ")" = 2 ] \
        && grep -B2 'run: .wardyn-ci/scripts/codeql-sarif-drop.sh ' "$CQ" | grep -qF "if: matrix.language == 'actions'" \
        && [ "$(grep -cxF '          sparse-checkout: scripts/codeql-sarif-drop.sh' "$CQ")" = 1 ] \
        && [ "$(grep -cxF '          path: .wardyn-ci' "$CQ")" = 1 ] \
        && [ "$(grep -cxF '          ref: ${{ github.sha }}' "$CQ")" = 1 ] \
        || { bad "$CQ: codeql-sarif-drop.sh must run once, from the .wardyn-ci sparse checkout, in the actions leg only"; cq_fail=1; }
    cfg="$(grep -rlnE 'query-filters|paths-ignore|^[[:space:]]*paths:' .github/codeql 2>/dev/null || true)"
    [ -z "$cfg" ] || { bad "a CodeQL config filters queries or paths ($cfg): #3672's exclusion is one rule on one file, see scripts/codeql-sarif-drop.sh"; cq_fail=1; }
    grep -qE '^[[:space:]]*(config|config-file|queries):' "$CQ" \
        && { bad "$CQ: init takes no config or extra queries; an exclusion there reaches every file"; cq_fail=1; }
    [ "$cq_fail" = 0 ] && ok "codeql.yml is gated on WARDYN_CODEQL_ADVANCED and its one exclusion is one rule on one file"
fi

# ── 37. release.yml checks each image SBOM's own scan before any lockfile merge ──
# The wardynd SBOM is merged with the UI lockfile scan; a zero-components check made after the merge is satisfied by the
# lockfile entries alone. Each merge must follow a check on the registry scan that precedes it.
sbom_order_problems() {  # WORKFLOW: one line per merge with no components check between its registry scan and itself
    awk -v scan='syft "registry:' -v chk="jq '.components | length'" -v merge="jq -s '.[0].components +=" '
        index($0, scan) { s = NR; c = 0 }
        s && index($0, chk) { c = 1 }
        index($0, merge) && !c { print NR ": lockfile merge without a components check on the registry scan before it" }
    ' "$1"
}
sbom_plant="$(mktemp)"
grep -vF "jq '.components | length'" "$REL" > "$sbom_plant" || true
sbom_real="$(sbom_order_problems "$REL")"
sbom_planted="$(sbom_order_problems "$sbom_plant")"
rm -f "$sbom_plant"
if [ -n "$sbom_real" ]; then
    bad "$REL: $(printf '%s' "$sbom_real" | tr '\n' ';')"
elif [ -z "$sbom_planted" ]; then
    bad "guard 37's plant (every components check deleted) was not reported, so the guard checks nothing"
else
    ok "release.yml checks each image SBOM's own scan for components before the lockfile merge"
fi

# ── 38. float-latest joins the alias writers' concurrency group only for a run that can write ──
# #4316: a run that writes nothing (an RC, a dry run, an undashed tag such as v1.2 that float-latest.sh refuses)
# in the shared group can replace a final's pending alias job. preflight-green's `writer` step decides it once, with
# float-latest.sh's own FINAL_RE; this runs that step for each kind of ref and pins the lines that carry its answer.
fw_group="      group: \${{ needs.preflight-green.outputs.float_writer == 'true' && 'release-floating-aliases' || format('release-floating-aliases-plan-{0}', github.run_id) }}"
fw_output="      float_writer: \${{ steps.writer.outputs.float_writer }}"
fw_re="$(grep -m1 "^FINAL_RE='" scripts/float-latest.sh || true)"
float_writer_problems() {  # WORKFLOW: one line per problem
    local f="$1" run o row ref dry want got
    [ "$(grep -cxF -- "$fw_group" "$f")" = 1 ] || echo "float-latest's concurrency group is not exactly the pinned line"
    [ "$(grep -cxF -- "$fw_output" "$f")" = 1 ] || echo "preflight-green does not output float_writer from its writer step"
    [ "$(yq -r '.jobs["preflight-green"].steps[] | select(.id == "writer") | .env.DRY' "$f")" = '${{ inputs.dry_run == true }}' ] \
        || echo "the writer step's DRY is not exactly \${{ inputs.dry_run == true }}"
    run="$(yq -r '.jobs["preflight-green"].steps[] | select(.id == "writer") | .run' "$f")"
    [ -n "$run" ] || { echo "preflight-green has no step id 'writer'"; return 0; }
    { [ -n "$fw_re" ] && grep -qxF -- "$fw_re" <<<"$run"; } || echo "the writer step's FINAL_RE line is not scripts/float-latest.sh's (${fw_re:-none found})"
    o="$(mktemp)"
    # ref, dry_run, the answer: a final tag, an RC tag, a dry run, an undashed non-final tag, a branch named like a final.
    for row in "refs/tags/v0.10.6 false true" "refs/tags/v0.11.0-rc.6 false false" "refs/tags/v0.10.6 true false" \
               "refs/tags/v1.2 false false" "refs/heads/v0.10.6 false false"; do
        read -r ref dry want <<<"$row"
        : > "$o"
        GITHUB_REF="$ref" GITHUB_REF_NAME="${ref#refs/*/}" DRY="$dry" GITHUB_OUTPUT="$o" bash -e -c "$run" >/dev/null 2>&1 || true
        got="$(sed -n 's/^float_writer=//p' "$o")"
        [ "$got" = "$want" ] || echo "$ref with dry_run=$dry: float_writer='$got', want '$want'"
    done
    rm -f "$o"
}
fw_plant="$(mktemp -d)"
sed "s#^      group: \${{ needs.preflight-green.outputs.float_writer .*#      group: release-floating-aliases#" "$REL" > "$fw_plant/group.yml"
sed 's#\[\[ "\$GITHUB_REF_NAME" =~ \$FINAL_RE \]\]#[[ "$GITHUB_REF_NAME" != *-* ]]#' "$REL" > "$fw_plant/dash.yml"
fw_real="$(float_writer_problems "$REL")"
fw_missed=""
grep -qF "float-latest's concurrency group" <<<"$(float_writer_problems "$fw_plant/group.yml")" || fw_missed="$fw_missed group"
grep -qF 'refs/tags/v1.2 with' <<<"$(float_writer_problems "$fw_plant/dash.yml")" || fw_missed="$fw_missed dash"
rm -rf "$fw_plant"
if [ -n "$fw_real" ]; then
    bad "$REL: $(printf '%s' "$fw_real" | tr '\n' ';') (#4316): only a final vX.Y.Z tag that is not a dry run may join release-floating-aliases"
elif [ -n "$fw_missed" ]; then
    bad "guard 38's plants were not caught ($fw_missed ), so the guard checks nothing"
else
    ok "float-latest joins the alias writers' group only for a final tag that is not a dry run (5 refs; plants caught: the shared group, a dash-only test)"
fi

# ── 40. a release tag must name the tree's own version before any job writes ─
# Every writing job needs preflight-green, and only the chart job compared the tag with anything, in
# parallel with the image jobs. The step runs here against a throwaway tree: the matching tag passes, a
# tag that is not the tree's Version fails (charts agreeing with it), and so does either chart alone whose version is not the tag.
tv_step='.jobs["preflight-green"].steps[] | select(.name == "Check the tag against the tree'"'"'s version")'
tv_run="$(yq -r "$tv_step | .run" "$REL")"
tv_if="$(yq -r "$tv_step | .if" "$REL")"
tv_dir="$(mktemp -d)"
mkdir -p "$tv_dir/internal/version" "$tv_dir/deploy/helm/wardyn" "$tv_dir/deploy/helm/wardyn-runnerd"
printf 'const Version = "1.2.3"\n' > "$tv_dir/internal/version/version.go"
printf 'version: 1.2.3\n' | tee "$tv_dir/deploy/helm/wardyn/Chart.yaml" > "$tv_dir/deploy/helm/wardyn-runnerd/Chart.yaml"
tv_try() { (cd "$tv_dir" && TAG="$1" bash -e -c "$tv_run" >/dev/null 2>&1); }
tv_bad=""
[ "$tv_if" = "inputs.dry_run != true && startsWith(github.ref, 'refs/tags/v')" ] || tv_bad="$tv_bad if"
[ -n "$tv_run" ] && tv_try v1.2.3 || tv_bad="$tv_bad match"
printf 'version: 1.2.4\n' | tee "$tv_dir/deploy/helm/wardyn/Chart.yaml" > "$tv_dir/deploy/helm/wardyn-runnerd/Chart.yaml"
! tv_try v1.2.4 || tv_bad="$tv_bad version-differs"
printf 'version: 1.2.3\n' > "$tv_dir/deploy/helm/wardyn/Chart.yaml"
printf 'version: 1.2.2\n' > "$tv_dir/deploy/helm/wardyn-runnerd/Chart.yaml"
! tv_try v1.2.3 || tv_bad="$tv_bad runner-chart-differs"
printf 'version: 1.2.2\n' > "$tv_dir/deploy/helm/wardyn/Chart.yaml"
printf 'version: 1.2.3\n' > "$tv_dir/deploy/helm/wardyn-runnerd/Chart.yaml"
! tv_try v1.2.3 || tv_bad="$tv_bad server-chart-differs"
rm -rf "$tv_dir"
if [ -n "$tv_bad" ]; then
    bad "$REL: preflight-green's 'Check the tag against the tree's version' step is missing or wrong ($tv_bad ): a tag that does not name internal/version's Version must stop the run before any image, chart or asset is written"
else
    ok "preflight-green refuses a release tag that is not the tree's version or a chart's version (match passes; tag, version.go and chart mismatches fail)"
fi

# ── 41. a red unwatched lane opens one issue, whatever the other lanes do ────
# notify-unwatched-lanes' step runs here with a stub gh. An issue counts as open only on its exact title, one lane's
# failed create does not stop the next lane, and the job runs one at a time, so two nightlies cannot both open one.
nu_job='.jobs["notify-unwatched-lanes"]'
nu_dir="$(mktemp -d)"
cat >"$nu_dir/gh" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "issue list")
    [ -z "${LIST_FAIL:-}" ] || exit 1
    echo '[{"number":7,"title":"nightly: b is failing"},{"number":8,"title":"docs: say why nightly: c is failing again"}]' ;;
  "issue create") echo "$4" >>"$CREATED"; [ "$4" != "nightly: a is failing" ] || exit 1 ;;
esac
STUB
chmod +x "$nu_dir/gh"
yq -r "$nu_job.steps[0].run" "$NIGHTLY" >"$nu_dir/step.sh"
nu_try() { # [VAR=value]: runs the step for red lanes a, b, c and a green d
    : >"$nu_dir/created"
    env PATH="$nu_dir:$PATH" CREATED="$nu_dir/created" RUN_URL=x "$@" \
        NEEDS_JSON='{"a":{"result":"failure"},"b":{"result":"failure"},"c":{"result":"failure"},"d":{"result":"success"}}' \
        bash -e "$nu_dir/step.sh" >"$nu_dir/out" 2>&1
}
nu_bad=""
! nu_try && grep -q '::error::.* a$' "$nu_dir/out" || nu_bad="$nu_bad failed-create-not-reported"
[ "$(cat "$nu_dir/created")" = "nightly: a is failing
nightly: c is failing" ] || nu_bad="$nu_bad wrong-issues"
! nu_try LIST_FAIL=1 && [ ! -s "$nu_dir/created" ] || nu_bad="$nu_bad opened-without-the-list"
[ "$(yq -o=json -I0 "$nu_job.concurrency" "$NIGHTLY")" = '{"group":"nightly-notify-unwatched-lanes","cancel-in-progress":false}' ] || nu_bad="$nu_bad not-serialized"
rm -rf "$nu_dir"
if [ -n "$nu_bad" ]; then
    bad "$NIGHTLY: notify-unwatched-lanes is wrong ($nu_bad )"
else
    ok "notify-unwatched-lanes opens one issue per red lane: exact title, one run at a time, every lane tried"
fi
