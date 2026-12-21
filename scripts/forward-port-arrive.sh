#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# forward-port-arrive.sh --dest REF [--arrive-dir DIR] TAG BASE HEAD
#   Checks a first-parent merge HEAD of a v0.10.N or v0.11.N tag into BASE (its first parent):
#   every patch line the tag adds, and every line it removes, must arrive in HEAD.
#   For each file the tag changed since the merge base MB of BASE and the tag, a line's
#   count at the tag minus its count at MB is d, and its count at HEAD minus its count at
#   BASE is e. A line with d > 0 and e < d did not arrive; one with d < 0 and e > d is a
#   removal that was undone. Lines are compared exactly, whitespace included; blank lines
#   are ignored. Not compared: binary files, scripts/doc-form.d/*.budget, the lines the
#   release commit (subject `release: X.Y.Z`, the one in the tag's first-parent history)
#   adds or removes unless it is already in MB's history, and a path resolved by hand
#   (modify/delete, or added on both sides), which has no common content to count against.
#   It also compares the file state: for every path either side touched since MB, whether
#   the path exists at HEAD, and its blob and mode, each on their own, must be what the tag
#   (or BASE, where only BASE changed it) leaves. A path one side deleted and the other
#   changed may go either way; a blob or mode both sides changed differently is noted for
#   review, not failed. Printed as `path: file state: <label>`; only a `<file>` row exempts it.
#   An intended exception is a row of DIR/V.arrive, one line per row:
#     path<TAB>line<TAB>destination<TAB>base<TAB>tag<TAB>reason
#   `line` is the exact line, or `<file>`. destination is the base ref name (--dest); base
#   and tag are the full 40-hex shas of BASE and of the tag's commit. A row bound to
#   another destination, base or tag is void and exempts nothing; a live row that exempts
#   no finding fails as stale. Only V's own file is read. DIR defaults to
#   scripts/forward-port-check.d.
#
# forward-port-arrive.sh --guard BASE PR_HEAD
#   Fails when BASE...PR_HEAD deletes, renames or retypes this helper or anything under
#   scripts/forward-port-check.d.
#
# forward-port-arrive.sh --tag-merges BASE PR_HEAD
#   Prints `<merge><TAB><tag>` for each first-parent merge in BASE..PR_HEAD of a v0.10.N or v0.11.N tag,
#   then `# end <n>`; on any git failure it prints nothing and exits 2.
set -euo pipefail
export GIT_LITERAL_PATHSPECS=1 LC_ALL=C

die() { echo "forward-port-arrive: $*" >&2; exit 2; }
usage() { echo "usage: $0 --dest REF [--arrive-dir DIR] TAG BASE HEAD | --guard BASE PR_HEAD | --tag-merges BASE PR_HEAD" >&2; exit 2; }

if [ "${1:-}" = --guard ]; then
  [ $# -eq 3 ] || usage
  names="$(git diff --no-ext-diff --no-textconv --no-renames --name-status -z "$2...$3" -- scripts/forward-port-arrive.sh scripts/forward-port-check.d | tr '\0' '\n')" || die "git diff $2...$3 failed"
  refused=0; status=""
  while IFS= read -r l; do
    if [ -z "$status" ]; then status="$l"; continue; fi
    case "$status" in
      D) echo "$l: deleted: the forward-port helper and its exception directory may not be removed, renamed or replaced" >&2; refused=1 ;;
      T) echo "$l: type changed: the forward-port helper and its exception directory may not be removed, renamed or replaced" >&2; refused=1 ;;
    esac
    status=""
  done <<<"$names"
  exit "$refused"
fi

if [ "${1:-}" = --tag-merges ]; then
  [ $# -eq 3 ] || usage
  buf="$(mktemp)"; trap 'rm -f "$buf"' EXIT
  merges="$(git rev-list --first-parent --merges "$2..$3")" || die "git rev-list $2..$3 failed"
  n=0
  for m in $merges; do
    tags="$(git tag --list 'v0.1[01].*' --points-at "$m^2")" || die "git tag --list --points-at $m^2 failed"
    t="$({ grep -xE 'v0\.1[01]\.[0-9]+' <<<"$tags" || true; } | head -1)"
    [ -n "$t" ] || continue
    printf '%s\t%s\n' "$m" "$t" >>"$buf"; n=$((n + 1))
  done
  cat "$buf"; echo "# end $n"
  exit 0
fi

DEST=""; ARRIVE_DIR=""
while [ $# -gt 0 ]; do
  case "$1" in
    --dest) [ $# -ge 2 ] || die "--dest needs a value"; DEST="$2"; shift 2 ;;
    --arrive-dir) [ $# -ge 2 ] || die "--arrive-dir needs a value"; ARRIVE_DIR="$2"; shift 2 ;;
    *) break ;;
  esac
done
[ $# -eq 3 ] && [ -n "$DEST" ] || usage
TAG="$1"; BASE_REF="$2"; HEAD_REF="$3"
[[ $TAG =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || usage
V="${TAG#v}"
TAGC="$(git rev-parse -q --verify "refs/tags/$TAG^{commit}")" || die "no tag $TAG that resolves to a commit"
BASEC="$(git rev-parse -q --verify "$BASE_REF^{commit}")" || die "no such commit: $BASE_REF"
HEADC="$(git rev-parse -q --verify "$HEAD_REF^{commit}")" || die "no such commit: $HEAD_REF"
ARRIVE_DIR="${ARRIVE_DIR:-$(git rev-parse --show-toplevel)/scripts/forward-port-check.d}"
MB="$(git merge-base "$BASEC" "$TAGC")" || die "no merge-base of $BASE_REF and $TAG"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
bad=0

# 1. The release commit: the one with subject `release: V` in the tag's first-parent history.
LOG="$(git log --first-parent --format='%H%x09%s' "$TAGC")" || die "git log $TAG failed"
RALL="$(awk -F'\t' -v s="release: $V" '$2 == s { print $1 }' <<<"$LOG")"
RN="$(grep -c . <<<"$RALL" || true)"
if [ "$RN" = 0 ]; then
  echo "forward-port-arrive: no commit with subject \"release: $V\" in $TAG's first-parent history" >&2; exit 1
elif [ "$RN" -gt 1 ]; then
  echo "forward-port-arrive: more than one commit with subject \"release: $V\" in $TAG's first-parent history: $(tr '\n' ' ' <<<"$RALL")" >&2; exit 1
fi
R="$RALL"
git rev-parse -q --verify "$R^1^{commit}" >/dev/null || { echo "forward-port-arrive: the release commit $R has no parent" >&2; exit 1; }
RANC=0
git merge-base --is-ancestor "$R" "$MB" || RANC=$?
[ "$RANC" -le 1 ] || die "git merge-base --is-ancestor $R $MB failed"

# 2. The rows of V.arrive: live (all of destination, base and tag match this run) or void.
: >"$TMP/rows"
rowsfile="$ARRIVE_DIR/$V.arrive"
if [ -f "$rowsfile" ]; then
  n=0
  while IFS= read -r e || [ -n "$e" ]; do
    n=$((n + 1))
    [[ $e =~ ^[[:space:]]*(#|$) ]] && continue
    want="forward-port-arrive: $rowsfile:$n: want path<TAB>line<TAB>destination<TAB>base<TAB>tag<TAB>reason"
    tabs="${e//[^$'\t']/}"
    if [ "${#tabs}" -lt 5 ]; then echo "$want" >&2; bad=1; continue; fi
    path="${e%%$'\t'*}"; rest="${e#*$'\t'}"
    reason="${rest##*$'\t'}"; rest="${rest%$'\t'*}"
    rtag="${rest##*$'\t'}"; rest="${rest%$'\t'*}"
    rbase="${rest##*$'\t'}"; rest="${rest%$'\t'*}"
    rdest="${rest##*$'\t'}"; line="${rest%$'\t'*}"
    reason="${reason#"${reason%%[![:space:]]*}"}"; reason="${reason%"${reason##*[![:space:]]}"}"
    if [ -z "$path" ] || [ -z "$line" ] || [ -z "$rdest" ] || ! [[ $rbase =~ ^[0-9a-f]{40}$ ]] || ! [[ $rtag =~ ^[0-9a-f]{40}$ ]]; then
      echo "$want" >&2; bad=1; continue
    fi
    case "${reason,,}" in
      ''|-|n/a) echo "forward-port-arrive: $rowsfile:$n: give a real reason for $path" >&2; bad=1; continue ;;
    esac
    if [ "$rdest" != "$DEST" ]; then field=destination
    elif [ "$rbase" != "$BASEC" ]; then field=base
    elif [ "$rtag" != "$TAGC" ]; then field=tag
    else field=""; fi
    if [ -n "$field" ]; then
      echo "forward-port-arrive: note: void row ($field differs): $path: $line" >&2; continue
    fi
    printf '%s\t%s\n' "$path" "$line" >>"$TMP/rows"
  done <"$rowsfile"
fi

# 3. One checked ls-tree per revision, as `src<TAB>mode<TAB>sha<TAB>path`. A failed listing is an
# error (rc 2), so a path that is absent and one that could not be read stay distinct.
: >"$TMP/tables"
for pair in "mb:$MB" "tag:$TAGC" "base:$BASEC" "head:$HEADC"; do
  src="${pair%%:*}"; rev="${pair#*:}"
  t="$(git ls-tree -r -z --full-tree "$rev" | tr '\0' '\n')" || die "git ls-tree $rev failed"
  awk -v s="$src" '$0 != "" { p = $0; sub(/^[^\t]*\t/, "", p); split($0, a, /[ \t]/); print s "\t" a[1] "\t" a[3] "\t" p }' <<<"$t" >>"$TMP/tables"
done
declare -A ST HAND
while IFS= read -r row; do
  src="${row%%$'\t'*}"; rest="${row#*$'\t'}"
  mode="${rest%%$'\t'*}"; rest="${rest#*$'\t'}"
  sha="${rest%%$'\t'*}"; p="${rest#*$'\t'}"
  ST["$src"$'\t'"$p"]="$mode $sha"
done <"$TMP/tables"

# The file state of every path either side touched (its mode and blob at the tag or at BASE differ
# from MB's, or it is absent at one and present at the other), and the paths the merge resolves by
# hand, which have no common content to count against: modify/delete (one side deleted the file,
# the other changed its mode or content) and added on both sides. Records: `hand`, `note`, `state`.
awk 'BEGIN { FS = "\t"; q = "\047" }
  function chk(p, x, vm, vt, vb, vh, pm, pt, pb,   tc, bc, lab) {
    lab = (x == "sha") ? "blob" : "mode"
    tc = (pt && vt != vm); bc = (pb && vb != vm)
    if (tc && !bc) { if (vh != vt) print "state\t" p "\t" lab " differs from the tag" q "s" }
    else if (bc && !tc) { if (vh != vb) print "state\t" p "\t" lab " differs from BASE" q "s" }
    else if (tc && bc) {
      if (vt == vb) { if (vh != vt) print "state\t" p "\t" lab " differs from the tag" q "s" }
      else print "note\t" p "\t" lab " changed on both sides: reviewed by hand"
    } else if (pm && vh != vm) print "state\t" p "\t" lab " differs from the merge base" q "s"
  }
  { p = $0; sub(/^[^\t]*\t[^\t]*\t[^\t]*\t/, "", p); md[$1, p] = $2; sh[$1, p] = $3; has[$1, p] = 1; paths[p] = 1 }
  END {
    for (p in paths) {
      pm = (("mb", p) in has) + 0; pt = (("tag", p) in has) + 0; pb = (("base", p) in has) + 0; ph = (("head", p) in has) + 0
      sm = pm ? md["mb", p] " " sh["mb", p] : ""; stt = pt ? md["tag", p] " " sh["tag", p] : ""
      sb = pb ? md["base", p] " " sh["base", p] : ""
      if (stt == sm && sb == sm) continue
      k = ""
      if (pm && pb && !pt && sb != sm) k = "modify/delete"
      else if (pm && pt && !pb && stt != sm) k = "modify/delete"
      else if (!pm && pt && pb) k = "added on both sides"
      if (k != "") print "hand\t" p "\t" k
      tp = (pt != pm); bp = (pb != pm)
      if (tp) { e = pt; from = "tag" } else if (bp) { e = pb; from = "base" } else { e = pm; from = "" }
      if (k != "modify/delete" && ph != e) {
        if (e && !pm) lab = "added file missing at HEAD"
        else if (e) lab = "file lost at HEAD"
        else if (from == "tag") lab = "deleted by the tag, present at HEAD"
        else lab = "deleted on BASE, present at HEAD"
        print "state\t" p "\t" lab
      }
      if (ph && (e || k == "modify/delete")) {
        chk(p, "sha", sh["mb", p], sh["tag", p], sh["base", p], sh["head", p], pm, pt, pb)
        chk(p, "mode", md["mb", p], md["tag", p], md["base", p], md["head", p], pm, pt, pb)
      }
    }
  }' "$TMP/tables" | sort >"$TMP/state"
while IFS= read -r row; do
  kind="${row%%$'\t'*}"; rest="${row#*$'\t'}"; p="${rest%%$'\t'*}"; k="${rest#*$'\t'}"
  case "$kind" in
    hand) HAND["$p"]=1; echo "forward-port-arrive: note: $p $k: resolved by hand, arrival rule skipped" >&2 ;;
    note) echo "forward-port-arrive: note: $p $k" >&2 ;;
  esac
done <"$TMP/state"

# 4. The arrival rule over the files the tag changed since MB.
git diff --no-ext-diff --no-textconv --no-renames --numstat -z "$MB" "$TAGC" | tr '\0' '\n' >"$TMP/numstat" || die "git diff $MB $TAGC failed"
: >"$TMP/findings"
files=0; lines=0
while IFS= read -r ns; do
  [ -n "$ns" ] || continue
  a="${ns%%$'\t'*}"; rest="${ns#*$'\t'}"; b="${rest%%$'\t'*}"; f="${rest#*$'\t'}"
  [ "$a $b" != "- -" ] || continue
  case "$f" in scripts/doc-form.d/*.budget) continue ;; esac
  [ -z "${HAND[$f]-}" ] || continue
  ms="${ST[mb$'\t'$f]-}"; ts="${ST[tag$'\t'$f]-}"; bs="${ST[base$'\t'$f]-}"; hs="${ST[head$'\t'$f]-}"
  [ -n "$ms$ts" ] || die "$f: not in the tree listing of $MB or $TAGC (an unusual file name?)"
  case "$ms$ts$bs$hs" in *160000\ *) continue ;; esac
  files=$((files + 1))
  for pair in "mb:$MB:$ms" "tag:$TAGC:$ts" "base:$BASEC:$bs" "head:$HEADC:$hs"; do
    src="${pair%%:*}"; rest="${pair#*:}"; rev="${rest%%:*}"; have="${rest#*:}"
    if [ -n "$have" ]; then git show "$rev:$f" >"$TMP/$src.raw" || die "git show $rev:$f failed"; else : >"$TMP/$src.raw"; fi
  done
  lines=$((lines + $(wc -l <"$TMP/tag.raw")))
  awk -v mbf="$TMP/mb.raw" -v tagf="$TMP/tag.raw" -v basef="$TMP/base.raw" -v headf="$TMP/head.raw" '
    $0 !~ /^[[:space:]]*$/ {
      src = (FILENAME == mbf) ? "mb" : (FILENAME == tagf) ? "tag" : (FILENAME == basef) ? "base" : "head"
      c[src, $0]++; seen[$0] = 1
    }
    END { for (l in seen) { d = c["tag", l] - c["mb", l]; e = c["head", l] - c["base", l]
          if (d > 0 && e < d) print "arrive\t" l; else if (d < 0 && e > d) print "undone\t" l } }' \
    "$TMP/mb.raw" "$TMP/tag.raw" "$TMP/base.raw" "$TMP/head.raw" | sort >"$TMP/res"
  [ -s "$TMP/res" ] || continue
  # The release commit's own lines are exempt, unless it is already in MB's history.
  : >"$TMP/x"
  if [ "$RANC" != 0 ]; then
    git diff --text --no-ext-diff --no-textconv --no-renames -U0 "$R^1" "$R" -- "$f" >"$TMP/rdiff" || die "git diff of $f at $R failed"
    awk '/^@@/ { h = 1; next } h && /^[-+]/ { print substr($0, 2) }' "$TMP/rdiff" >"$TMP/x.all"
    grep -v '^[[:space:]]*$' "$TMP/x.all" >"$TMP/x" || [ $? = 1 ]
  fi
  while IFS= read -r row; do
    kind="${row%%$'\t'*}"; line="${row#*$'\t'}"
    if grep -qxF -e "$line" "$TMP/x"; then continue; fi
    printf '%s\t%s\t%s\n' "$f" "$kind" "$line" >>"$TMP/findings"
  done <"$TMP/res"
done <"$TMP/numstat"
while IFS= read -r row; do
  [ "${row%%$'\t'*}" = state ] || continue
  rest="${row#*$'\t'}"; printf '%s\tstate\t%s\n' "${rest%%$'\t'*}" "${rest#*$'\t'}" >>"$TMP/findings"
done <"$TMP/state"

# 5. Rows against findings.
: >"$TMP/stale"; : >"$TMP/unexempt"
awk -v rf="$TMP/rows" -v stalef="$TMP/stale" '
  FILENAME == rf {
    p = $0; sub(/\t.*/, "", p); l = $0; sub(/^[^\t]*\t/, "", l)
    nr++; rp[nr] = p; rl[nr] = l
    if (l == "<file>") fileRow[p] = 1; else lineRow[p SUBSEP l] = 1
    next
  }
  {
    p = $0; sub(/\t.*/, "", p); rest = $0; sub(/^[^\t]*\t/, "", rest)
    kind = rest; sub(/\t.*/, "", kind); l = rest; sub(/^[^\t]*\t/, "", l)
    ex = 0
    if (p in fileRow) { ex = 1; usedF[p] = 1 }
    if (kind != "state" && ((p SUBSEP l) in lineRow)) { ex = 1; usedL[p SUBSEP l] = 1 }
    if (ex) next
    if (kind == "arrive") print p ": patch line did not arrive: " l
    else if (kind == "undone") print p ": patch removal undone: " l
    else print p ": file state: " l
  }
  END {
    for (i = 1; i <= nr; i++) {
      if (rl[i] == "<file>" ? (rp[i] in usedF) : ((rp[i] SUBSEP rl[i]) in usedL)) continue
      print "forward-port-arrive: stale arrive row, the merge does not need it: " rp[i] ": " rl[i] >stalef
    }
  }' "$TMP/rows" "$TMP/findings" >"$TMP/unexempt"
cat "$TMP/unexempt"
cat "$TMP/stale" >&2
[ ! -s "$TMP/unexempt" ] || bad=1
[ ! -s "$TMP/stale" ] || bad=1
used=$(( $(wc -l <"$TMP/rows") - $(wc -l <"$TMP/stale") ))

# 6. Verdict.
if [ "$bad" != 0 ]; then
  echo "forward-port-arrive: FAIL: the merge $HEAD_REF of $TAG into $BASE_REF drops patch lines or has a bad row; list an intended exception in $rowsfile (path<TAB>line<TAB>destination<TAB>base<TAB>tag<TAB>reason)" >&2
  exit 1
fi
echo "forward-port-arrive: PASS ($files files, $lines lines compared, $used rows used)"
