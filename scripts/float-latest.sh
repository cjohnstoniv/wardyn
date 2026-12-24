#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# float-latest.sh REF_NAME IMAGE... (with DRY_RUN=true|false): point ghcr.io/cjohnstoniv/<IMAGE>:latest at the
# highest final release that is complete, the same one for every IMAGE. release.yml's float-latest job runs it.
#
# The rule: `:latest` names the highest final X.Y.Z across every release line, so a patch to an older
# line never moves it back. A final is a candidate when its vX.Y.Z tag is on origin (read now, with
# git ls-remote) and it is at or above REF_NAME (every final, for a ref that is not a final tag). A version tag on an
# image does not make a final complete: the agent images are published before their conformance job. Complete is:
#   - REF_NAME itself, because the job runs only after every publishing job of its run, release-assets included;
#   - a final whose GitHub Release is published, which happens only after its whole run succeeded;
#   - a final that every IMAGE's :latest already names: its own run put it there, and its Release is still a draft.
# The highest complete candidate is the target of every IMAGE, whichever line's run gets here last. Each image's
# X.Y.Z tag (an anonymous registry read) must carry the signature of release.yml's run for vX.Y.Z.
#
# A prerelease tag ref (vX.Y.Z-...) is skipped: it prints a notice and exits 0 before any read, so an RC never
# floats `:latest` and never stops a publish. A non-tag ref (the dry-run proof on a branch) still prints the plan.
#
# Fails closed, before any write: an unreadable release list, a registry answer other than 200 or 404, no complete
# final, or a target that lacks an IMAGE or whose signature does not verify. Writes only for a final REF_NAME with
# DRY_RUN=false; otherwise it prints the plan and writes nothing. Needs gh with GH_TOKEN (read only).
set -euo pipefail
die() { echo "float-latest: $*" >&2; exit 1; }
[ "$#" -ge 2 ] || { echo "usage: DRY_RUN=true|false $0 REF_NAME IMAGE..." >&2; exit 2; }
case "${DRY_RUN:-}" in true|false) ;; *) echo "float-latest: DRY_RUN must be true or false" >&2; exit 2 ;; esac
REF="$1"; shift
if [[ "$REF" =~ ^v[0-9]+\.[0-9]+\.[0-9]+- ]]; then echo "float-latest: ${REF} is a prerelease tag: skipped, no write"; exit 0; fi
OWNER=cjohnstoniv
ISS=https://token.actions.githubusercontent.com
FINAL_RE='^v[0-9]+\.[0-9]+\.[0-9]+$'
ACCEPT='application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json'

# manifest IMAGE REF: prints "<http code> <digest>" for an anonymous HEAD of ghcr.io/cjohnstoniv/IMAGE:REF.
manifest() {
  local token out
  token="$(curl -fsS "https://ghcr.io/token?scope=repository:${OWNER}/$1:pull&service=ghcr.io" | jq -r '.token // empty')" || return 1
  [ -n "$token" ] || return 1
  out="$(curl -sS -I -w '\n%{http_code}' -H "Authorization: Bearer ${token}" -H "Accept: ${ACCEPT}" \
    "https://ghcr.io/v2/${OWNER}/$1/manifests/$2")" || return 1
  printf '%s %s\n' "$(tail -n 1 <<<"$out")" \
    "$(tr -d '\r' <<<"$out" | awk 'tolower($1) == "docker-content-digest:" { print $2 }' | head -n 1)"
}

# digest IMAGE REF: prints the digest the tag names, or nothing when the registry has no such tag.
digest() {
  local out code d
  out="$(manifest "$1" "$2")" || die "$1:$2: the registry read failed"
  read -r code d <<<"$out"
  case "$code" in 200) ;; 404) return 0 ;; *) die "$1:$2: the registry answered ${code}" ;; esac
  [[ "$d" =~ ^sha256:[0-9a-f]{64}$ ]] || die "$1:$2: no digest in the registry's answer"
  echo "$d"
}

mapfile -t finals < <(git ls-remote --tags --refs origin 'refs/tags/v*' | awk '{ sub("^refs/tags/", "", $2); print $2 }' \
  | grep -E "$FINAL_RE" | sort -V -r)
[ "${#finals[@]}" -gt 0 ] || die "no final release tag on origin"
is_final=0
if [[ "$REF" =~ $FINAL_RE ]]; then
  is_final=1
  grep -qxF "$REF" <<<"$(printf '%s\n' "${finals[@]}")" || die "$REF is not a tag on origin"
fi
cands=()
for t in "${finals[@]}"; do
  if [ "$is_final" = 1 ] && [ "$(printf '%s\n' "$t" "$REF" | sort -V | head -n 1)" != "$REF" ]; then break; fi
  cands+=("$t")
done

published="$(gh api --paginate "repos/${OWNER}/wardyn/releases?per_page=100" \
  --jq '.[] | select(.draft == false and .prerelease == false) | .tag_name')" || die "the release list could not be read"
declare -A latest
for img in "$@"; do latest[$img]="$(digest "$img" latest)"; done
target=""
for t in "${cands[@]}"; do
  if [ "$t" != "$REF" ] && ! grep -qxF "$t" <<<"$published"; then
    for img in "$@"; do
      d="$(digest "$img" "${t#v}")"
      [ -n "$d" ] && [ "$d" = "${latest[$img]}" ] || { echo "skip ${t}: its Release is not published"; continue 2; }
    done
  fi
  target="$t"
  break
done
[ -n "$target" ] || die "no complete final release"

plan=()
for img in "$@"; do
  d="$(digest "$img" "${target#v}")"
  [ -n "$d" ] || die "${img}:${target#v}: no such image, and ${target} is the highest complete final"
  cosign verify "ghcr.io/${OWNER}/${img}@${d}" \
    --certificate-identity "https://github.com/${OWNER}/wardyn/.github/workflows/release.yml@refs/tags/${target}" \
    --certificate-oidc-issuer "$ISS" >/dev/null 2>&1 \
    || die "${img}:${target#v} (${d}) does not carry the signature of release.yml's run for ${target}"
  action=keep
  [ "${latest[$img]}" = "$d" ] || action=move
  echo "PLAN ${img} latest=${latest[$img]:-none} target=${target} ${d} action=${action}"
  plan+=("${img} ${d} ${action}")
done

[ "$is_final" = 1 ] || { echo "float-latest: ${REF} is not a final release tag: no write"; exit 0; }
[ "$DRY_RUN" = false ] || { echo "float-latest: DRY RUN: no write"; exit 0; }
for p in "${plan[@]}"; do
  read -r img digest action <<<"$p"
  if [ "$action" = keep ]; then echo "kept ghcr.io/${OWNER}/${img}:latest -> ${digest}"; continue; fi
  cosign copy --force "ghcr.io/${OWNER}/${img}@${digest}" "ghcr.io/${OWNER}/${img}:latest"
  got="$(digest "$img" latest)"
  [ "$got" = "$digest" ] || die "${img}:latest is ${got:-unreadable} after the copy, expected ${digest}"
  echo "moved ghcr.io/${OWNER}/${img}:latest -> ${digest}"
done
