#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-forward-port-arrive.sh — pins forward-port-arrive.sh in throwaway repos: a tag merge that
# carries the patch's lines passes; one that drops a patch line, undoes a removal, or loses a
# line that differs only in whitespace fails and names it; the release commit's own lines are
# exempt unless it is already in the merge base's history; a row of <V>.arrive exempts one
# finding only for its own destination, base and tag, and a row that exempts nothing fails; a
# tag with no release commit, or two, fails; the run stays inside a minute on a 720-file tag.
# The last block runs the helper over a real tag merge of this repo's history (skipped with a
# printed SKIP when a clone lacks the objects).
set -euo pipefail
# Throwaway repos get no background git: auto-maintenance can write under .git while the EXIT trap runs rm -rf.
export GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0 GIT_CONFIG_KEY_2=gc.autoDetach GIT_CONFIG_VALUE_2=false
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ARRIVE="$ROOT/scripts/forward-port-arrive.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
out="$TMP/out"
AD="$TMP/arrive"; mkdir -p "$AD"

REPO="$TMP/r"; mkdir -p "$REPO"; cd "$REPO"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p scripts/doc-form.d
commit() { git add -A && git commit -q -m "$1"; }
head_sha() { git rev-parse HEAD; }

# run_in DIR ARGS...: the helper, from DIR, with --dest ${DEST:-main} and the rows directory; output in $out, status in $rc
run_in() { local d="$1"; shift; rc=0; (cd "$d" && "$ARRIVE" --dest "${DEST:-main}" --arrive-dir "$AD" "$@") >"$out" 2>&1 || rc=$?; }
# want N what ARGS...: the helper in the main fixture repo exits N
want() {
  local n="$1" what="$2"; shift 2
  run_in "$REPO" "$@"
  [ "$rc" = "$n" ] || fail "$what: exit $rc, want $n: $(cat "$out")"
  echo "ok: $what"
}
has() { grep -qxF -- "$1" "$out" || fail "$2: no line '$1': $(cat "$out")"; }
hasnot() { ! grep -qF -- "$1" "$out" || fail "$2: unexpected '$1': $(cat "$out")"; }
hasin() { grep -qF -- "$1" "$out" || fail "$2: output lacks '$1': $(cat "$out")"; }
row() { printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$@"; }  # row PATH LINE DEST BASE TAG REASON
setrows() { rm -f "$AD"/*; [ $# -eq 0 ] || { local v="$1"; shift; cat >"$AD/$v.arrive"; }; }

# ---- the fixture: C0, a release branch with a patch, a release commit and an annotated tag, and a main that moved
printf 'one\n' >patch.txt
printf 'x\nx\ny\n' >dup.txt
printf 's1\n' >shared.txt
printf 'a\n\tindented\nb\n' >tabs.txt
printf '  p\np\n' >ws.txt
printf '1.2.2\n' >VERSION
printf 'budget 10\n' >scripts/doc-form.d/A.budget
printf 'm0\n' >main.txt
printf 'i0\n' >ident.txt
printf 'blob0\n' >blob.txt; printf 'del\n' >del.txt; printf 'd2\n' >del2.txt; printf 'd3\n' >del3.sh
printf 'gone\n' >gone.txt; printf 'mode\n' >mode.sh; printf 'both\n' >both.txt; printf 'dm\n' >destmode.sh; printf 'chm\n' >chm.sh
printf '\0one' >bin.dat
commit C0; C0="$(head_sha)"

git checkout -q -b rel
printf 'one\ntwo\n' >patch.txt
printf 'x\ny\n' >dup.txt
printf 's1\ns2\n' >shared.txt
printf 'a\nb\n' >tabs.txt
printf 'p\n' >ws.txt
printf 'added\n' >added.txt; printf 'same\n' >bothadd2.txt; printf 'tag\n' >bothadd.txt
printf 'blob1\n' >blob.txt; git rm -q del.txt del2.txt del3.sh
chmod +x mode.sh chm.sh; printf 'both text\n' >both.txt; printf '\0two' >bin.dat
commit "patch"
printf '1.2.3\n' >VERSION; printf 'budget 11\n' >scripts/doc-form.d/A.budget
commit "release: 1.2.3"
git tag -a -m v1.2.3 v1.2.3
TAGC="$(git rev-parse 'v1.2.3^{commit}')"

# a release commit that sits above no `release:` commit, and one that has two
git checkout -q -b rel4 "$C0"; printf 'x\n' >r4.txt; commit "no release commit here"; git tag -a -m v1.2.4 v1.2.4
git checkout -q -b rel5 "$C0"; printf '1.2.5\n' >VERSION; commit "release: 1.2.5"; printf '1.2.5\n\n' >VERSION; commit "release: 1.2.5"; git tag -a -m v1.2.5 v1.2.5

# a line both sides change identically
git checkout -q -b rel2 "$C0"; printf 'i0\nz\n' >ident.txt; commit "ident patch"
printf '1.2.6\n' >VERSION; commit "release: 1.2.6"; git tag -a -m v1.2.6 v1.2.6
TAG6C="$(git rev-parse 'v1.2.6^{commit}')"

git checkout -q main
printf 'm1\n' >main.txt
printf 'a\n\tindented\nb\nm4\n' >tabs.txt
printf 's1\nm2\n' >shared.txt
printf 'x\nx\ny\nm3\n' >dup.txt
printf '1.3.0\n' >VERSION
printf 'budget 12\n' >scripts/doc-form.d/A.budget
printf 'i0\nz\n' >ident.txt
printf 'd2 main\n' >del2.txt; chmod +x del3.sh; chmod +x both.txt destmode.sh; git rm -q gone.txt
printf 'same\n' >bothadd2.txt; printf 'main\n' >bothadd.txt
commit "main moves on"
BASE="$(head_sha)"

# resolve_good: the clean resolution of a v1.2.3 tag merge
resolve_good() {
  printf 'one\ntwo\n' >patch.txt
  printf 's1\ns2\nm2\n' >shared.txt
  printf 'x\ny\nm3\n' >dup.txt
  printf 'a\nb\nm4\n' >tabs.txt
  printf 'p\n' >ws.txt
  printf '1.3.0\n' >VERSION
  printf 'budget 12\n' >scripts/doc-form.d/A.budget
  git show "$TAGC:added.txt" >added.txt; git show "$TAGC:blob.txt" >blob.txt; git show "$TAGC:bin.dat" >bin.dat
  rm -f del.txt; git show "$BASE:del2.txt" >del2.txt; git show "$BASE:del3.sh" >del3.sh; chmod +x del3.sh
  chmod +x mode.sh chm.sh destmode.sh; git show "$TAGC:both.txt" >both.txt; chmod +x both.txt
  rm -f gone.txt; git show "$BASE:bothadd.txt" >bothadd.txt; git show "$BASE:bothadd2.txt" >bothadd2.txt
}
# variant NAME TAG EDITFN: a --no-commit merge of TAG onto BASE, resolved as GOOD, then EDITFN; the commit is $NAME's sha
variant() {
  local name="$1" tag="$2" edit="${3:-:}"
  git checkout -q -b "v-$name" "$BASE"
  git merge -q --no-ff --no-commit "$tag" >/dev/null 2>&1 || [ -f .git/MERGE_HEAD ] || fail "fixture: merge of $tag for $name did not start"
  resolve_good; "$edit"
  git add -A; git commit -q -m "merge $tag ($name)"
  eval "$name=\$(head_sha)"
  git checkout -q main
}
e_dropa() { printf 'one\n' >patch.txt; }
e_dropb() { printf 's1\nm2\n' >shared.txt; }
e_undone() { printf 'x\nx\ny\nm3\n' >dup.txt; }
e_undonetab() { printf 'a\n\tindented\nb\nm4\n' >tabs.txt; }
e_ws() { printf '  p\n' >ws.txt; }
variant GOOD v1.2.3
variant DROPA v1.2.3 e_dropa
variant DROPB v1.2.3 e_dropb
variant UNDONE v1.2.3 e_undone
variant UNDONETAB v1.2.3 e_undonetab
variant WS v1.2.3 e_ws
e_addmissing() { rm -f added.txt; }
e_bothaddlost() { rm -f bothadd2.txt; }
e_delpresent() { git show "$C0:del.txt" >del.txt; }
e_modelost() { chmod -x mode.sh; }
e_tagchmoddel() { rm -f chm.sh; }
e_blobmis() { git show "$C0:blob.txt" >blob.txt; }
e_binmis() { git show "$C0:bin.dat" >bin.dat; }
e_destmodetext() { chmod -x both.txt; }
e_destonlychmod() { chmod -x destmode.sh; }
e_goneback() { git show "$C0:gone.txt" >gone.txt; }
e_del2gone() { rm -f del2.txt; }
e_del3gone() { rm -f del3.sh; }
variant ADDMISSING v1.2.3 e_addmissing
variant BOTHADDLOST v1.2.3 e_bothaddlost
variant DELPRESENT v1.2.3 e_delpresent
variant MODELOST v1.2.3 e_modelost
variant TAGCHMODDEL v1.2.3 e_tagchmoddel
variant BLOBMIS v1.2.3 e_blobmis
variant BINMIS v1.2.3 e_binmis
variant DESTMODETEXT v1.2.3 e_destmodetext
variant DESTONLYCHMOD v1.2.3 e_destonlychmod
variant GONEBACK v1.2.3 e_goneback
variant DEL2GONE v1.2.3 e_del2gone
variant DEL3GONE v1.2.3 e_del3gone

# IDENT: the merge of v1.2.6 keeps one z; the tag's patch and main's are the same line
git checkout -q -b v-IDENT "$BASE"
git merge -q --no-ff --no-commit v1.2.6 >/dev/null 2>&1 || [ -f .git/MERGE_HEAD ] || fail "fixture: IDENT merge did not start"
printf 'i0\nz\n' >ident.txt; printf '1.3.0\n' >VERSION
git add -A; git commit -q -m "merge v1.2.6"; IDENT="$(head_sha)"; git checkout -q main

# ---- part 1 plants
setrows
want 0 "GOOD: the release commit's lines and the budget line are exempt" v1.2.3 "$BASE" "$GOOD"
hasin "forward-port-arrive: PASS (" "GOOD"
for hp in "del2.txt modify/delete" "del3.sh modify/delete" "bothadd.txt added on both sides" "bothadd2.txt added on both sides"; do
  has "forward-port-arrive: note: $hp: resolved by hand, arrival rule skipped" "GOOD hand-resolved note"
done
has "forward-port-arrive: note: bothadd.txt blob changed on both sides: reviewed by hand" "GOOD both-sides note"
grep -qxF 1.2.3 <(git show "$GOOD:VERSION") && fail "fixture: GOOD carries the tag's VERSION"
good_budget="$(git show "$GOOD:scripts/doc-form.d/A.budget")"; grep -qxF 'budget 11' <<<"$good_budget" && fail "fixture: GOOD carries the tag's budget line"

want 1 "DROP-A: a tag-only file without a patch line" v1.2.3 "$BASE" "$DROPA"
has "patch.txt: patch line did not arrive: two" "DROP-A"
has "patch.txt: file state: blob differs from the tag's" "DROP-A"
want 1 "DROP-B: a both-sides file without a patch line" v1.2.3 "$BASE" "$DROPB"
has "shared.txt: patch line did not arrive: s2" "DROP-B"
want 1 "UNDONE: a removal the merge puts back" v1.2.3 "$BASE" "$UNDONE"
has "dup.txt: patch removal undone: x" "UNDONE"
want 1 "UNDONE-TAB: a removed line with a leading TAB is put back" v1.2.3 "$BASE" "$UNDONETAB"
has "$(printf 'tabs.txt: patch removal undone: \tindented')" "UNDONE-TAB"
want 1 "WS: lines that differ only in leading space are counted apart" v1.2.3 "$BASE" "$WS"
has "ws.txt: patch removal undone:   p" "WS"
hasnot "ws.txt: patch line did not arrive" "WS"
has "ws.txt: file state: blob differs from the tag's" "WS"

want 1 "IDENT: a line both sides added identically (the rule's documented false positive)" v1.2.6 "$BASE" "$IDENT"
has "ident.txt: patch line did not arrive: z" "IDENT"
setrows 1.2.6 < <(row ident.txt z main "$BASE" "$TAG6C" "both sides added the same line")
want 0 "IDENT with a line row bound to main, BASE and the tag" v1.2.6 "$BASE" "$IDENT"
hasin "1 rows used" "IDENT row"

# rows: DROP-B with a line row
rb() { row shared.txt s2 "${1:-main}" "${2:-$BASE}" "${3:-$TAGC}" "the merge kept main's wording"; }
setrows 1.2.3 < <(rb)
want 0 "DROP-B with a correct line row" v1.2.3 "$BASE" "$DROPB"
setrows 1.2.3 < <(rb release/0.11)
want 1 "DROP-B with a row for another destination" v1.2.3 "$BASE" "$DROPB"
hasin "void row (destination differs)" "destination row"
setrows 1.2.3 < <(rb main "$C0")
want 1 "DROP-B with a row for another base" v1.2.3 "$BASE" "$DROPB"
hasin "void row (base differs)" "base row"
setrows 1.2.3 < <(rb main "$BASE" "$C0")
want 1 "DROP-B with a row for another tag commit" v1.2.3 "$BASE" "$DROPB"
hasin "void row (tag differs)" "tag row"
setrows 1.2.3 < <(row patch.txt two main "$BASE" "$TAGC" "r")
want 1 "DROP-B with a row for another path stays red and the row is stale" v1.2.3 "$BASE" "$DROPB"
hasin "stale arrive row" "stale other-path row"
setrows 1.2.4 < <(rb)
want 1 "a 1.2.4.arrive file is ignored while checking 1.2.3" v1.2.3 "$BASE" "$DROPB"
setrows 1.2.3 < <(row tabs.txt "$(printf '\tindented')" main "$BASE" "$TAGC" "main keeps the indented line")
want 0 "UNDONE-TAB with a row whose line starts with a TAB" v1.2.3 "$BASE" "$UNDONETAB"

# rows that are malformed or stale
setrows 1.2.3 < <(row shared.txt s2 main "$BASE" "$TAGC" "an arriving line")
want 1 "GOOD with a row for a line that arrives is stale" v1.2.3 "$BASE" "$GOOD"
hasin "stale arrive row, the merge does not need it: shared.txt: s2" "stale row"
setrows 1.2.3 < <(printf 'shared.txt\ts2\tmain\t%s\t%s\n' "$BASE" "$TAGC")
want 1 "a row with 5 fields" v1.2.3 "$BASE" "$GOOD"
hasin "want path<TAB>line<TAB>destination<TAB>base<TAB>tag<TAB>reason" "5-field row"
for reason in '' ' ' '-' 'n/a' 'N/A'; do
  setrows 1.2.3 < <(row shared.txt s2 main "$BASE" "$TAGC" "$reason")
  want 1 "a row with the reason '$reason'" v1.2.3 "$BASE" "$GOOD"
done
setrows 1.2.3 < <(row shared.txt s2 main "${BASE:0:39}" "$TAGC" "r")
want 1 "a row whose base is 39 hex" v1.2.3 "$BASE" "$GOOD"
setrows 1.2.3 < <(row shared.txt s2 main "${BASE^^}" "$TAGC" "r")
want 1 "a row whose base is uppercase" v1.2.3 "$BASE" "$GOOD"
setrows 1.2.3 < <(row shared.txt s2 main "$BASE" "${TAGC:0:39}" "r")
want 1 "a row whose tag is 39 hex" v1.2.3 "$BASE" "$GOOD"
setrows 1.2.3 < <(row shared.txt s2 main "$BASE" "${TAGC^^}" "r")
want 1 "a row whose tag is uppercase" v1.2.3 "$BASE" "$GOOD"
setrows 1.2.3 < <(row shared.txt s2 '' "$BASE" "$TAGC" "r")
want 1 "a row with an empty destination" v1.2.3 "$BASE" "$GOOD"
setrows 1.2.3 < <(printf '# a comment\n\n')
want 0 "comments and blank lines in the rows file are ignored" v1.2.3 "$BASE" "$GOOD"
setrows

# DROP-A with rows: a line row does not waive the blob finding, a <file> row does
setrows 1.2.3 < <(row patch.txt two main "$BASE" "$TAGC" "the line is kept elsewhere")
want 1 "DROP-A with a line row: the blob finding stays" v1.2.3 "$BASE" "$DROPA"
has "patch.txt: file state: blob differs from the tag's" "DROP-A line row"
hasnot "patch line did not arrive" "DROP-A line row"
setrows 1.2.3 < <(row patch.txt '<file>' main "$BASE" "$TAGC" "the file is kept as main has it")
want 0 "DROP-A with a <file> row" v1.2.3 "$BASE" "$DROPA"
setrows 1.2.3 < <(row blob.txt '<file>' main "$BASE" "$TAGC" "a file that is fine")
want 1 "a <file> row for a file that needs none is stale" v1.2.3 "$BASE" "$GOOD"
hasin "stale arrive row, the merge does not need it: blob.txt: <file>" "stale file row"
setrows

# ---- part 2 plants: the file state at HEAD against the tag's and BASE's
want 0 "PASS control: del2.txt deleted at HEAD (the other modify/delete resolution)" v1.2.3 "$BASE" "$DEL2GONE"
want 0 "PASS control: del3.sh deleted at HEAD (a chmod on BASE against the tag's delete)" v1.2.3 "$BASE" "$DEL3GONE"
hasnot "deleted by the tag, present at HEAD" "del3.sh"
fs() {  # fs N what NAME FILE LABEL: the variant fails with `FILE: file state: LABEL`
  want "$1" "$2" v1.2.3 "$BASE" "${!3}"
  has "$4: file state: $5" "$2"
}
fs 1 "ADD-MISSING: a file the tag added is gone" ADDMISSING added.txt "added file missing at HEAD"
fs 1 "BOTHADD-LOST: a file both sides added is gone" BOTHADDLOST bothadd2.txt "added file missing at HEAD"
fs 1 "DEL-PRESENT: a file the tag deleted is kept" DELPRESENT del.txt "deleted by the tag, present at HEAD"
fs 1 "MODE-LOST: the tag's chmod is lost" MODELOST mode.sh "mode differs from the tag's"
fs 1 "TAGCHMOD-DELETED: a file the tag only chmod'd is deleted" TAGCHMODDEL chm.sh "file lost at HEAD"
fs 1 "BLOB-MISMATCH: a text file at the merge base's blob" BLOBMIS blob.txt "blob differs from the tag's"
fs 1 "BIN-MISMATCH: a binary file at the merge base's blob" BINMIS bin.dat "blob differs from the tag's"
fs 1 "DEST-MODE-LOST-WITH-TEXT: the tag's text, BASE's chmod lost" DESTMODETEXT both.txt "mode differs from BASE's"
fs 1 "DEST-ONLY-CHMOD-LOST: BASE's chmod of a file the tag never touched is lost" DESTONLYCHMOD destmode.sh "mode differs from BASE's"
fs 1 "BASE-DELETED-RESURRECTED: a file BASE deleted is back" GONEBACK gone.txt "deleted on BASE, present at HEAD"
setrows 1.2.3 < <(row added.txt '<file>' main "$BASE" "$TAGC" "the file moved to another name")
want 0 "ADD-MISSING with a <file> row" v1.2.3 "$BASE" "$ADDMISSING"
setrows

# an unreadable listing is never read as an absent file
mkdir -p "$TMP/shim"
printf '#!/bin/sh\ncase "$1" in ls-tree) case " $* " in *" %s "*) exit 128 ;; esac ;; esac\nexec %s "$@"\n' "$BASE" "$(command -v git)" >"$TMP/shim/git"; chmod +x "$TMP/shim/git"
PATH="$TMP/shim:$PATH" run_in "$REPO" v1.2.3 "$BASE" "$GOOD"
[ "$rc" = 2 ] || fail "a failing ls-tree of BASE: exit $rc, want 2: $(cat "$out")"; echo "ok: a failing ls-tree of BASE exits 2"
rm -rf "$TMP/shim"

# the release commit
want 1 "no release commit (v1.2.4)" v1.2.4 "$BASE" "$GOOD"
hasin 'release: 1.2.4' "no release commit"
want 1 "two release commits (v1.2.5)" v1.2.5 "$BASE" "$GOOD"
hasin 'more than one' "two release commits"

# usage and unresolvable input
want 2 "a TAG that is no vX.Y.Z" 1.2.3 "$BASE" "$GOOD"
rc=0; (cd "$REPO" && "$ARRIVE" v1.2.3 "$BASE" "$GOOD") >"$out" 2>&1 || rc=$?
[ "$rc" = 2 ] || fail "no --dest: exit $rc, want 2"; echo "ok: no --dest"
want 2 "an unresolvable BASE" v1.2.3 0000000000000000000000000000000000000001 "$GOOD"

# R is already in the merge base's history: the merge keeps a line the tag removed and the release commit added
RR="$TMP/rr"; mkdir -p "$RR"; cd "$RR"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
printf 'n0\n' >notes.txt; printf '1.2.2\n' >VERSION; commit C0
git checkout -q -b rel; printf 'n0\nrel-note\n' >notes.txt; printf '1.2.7\n' >VERSION; commit "release: 1.2.7"
git checkout -q main; git merge -q --no-ff -m "main takes the release commit" rel
printf 'n0\nrel-note\nm-note\n' >notes.txt; commit "main note"; RBASE="$(head_sha)"
git checkout -q rel; printf 'n0\n' >notes.txt; commit "later: remove the note"; git tag -a -m v1.2.7 v1.2.7
git checkout -q -b v-ranc "$RBASE"; git merge -q --no-ff --no-commit v1.2.7 >/dev/null 2>&1 || [ -f .git/MERGE_HEAD ] || fail "fixture: R-ancestor merge did not start"
printf 'n0\nrel-note\nm-note\n' >notes.txt; git add -A; git commit -q -m "merge v1.2.7, keeping the note"; RANC="$(head_sha)"
git checkout -q main
run_in "$RR" v1.2.7 "$RBASE" "$RANC"
[ "$rc" = 1 ] || fail "R an ancestor of the merge base: exit $rc, want 1: $(cat "$out")"
has "notes.txt: patch removal undone: rel-note" "R-ancestor"
echo "ok: R already in the merge base's history: the line it added is not exempt"
cd "$REPO"


# ---- part 3: the ci.yml dco steps "Forward-port helper is kept" and "Forward-port keeps main's content",
# run as written (their `run:` blocks are cut out of ci.yml) in a scratch repo laid out as the forward-port
# selftest lays out its own: a base that carries both scripts, a release chain with `release: 0.10.3` and an
# annotated v0.10.3, and a published candidate v0.11.0-rc.3 on a branch that tag-merged v0.10.3.
CIY="$ROOT/.github/workflows/ci.yml"
cut_step() {  # cut_step NAME OUT: the first `run: |` block of the step whose name starts with NAME, from $CIY
  awk -v name="- name: $1" 'index($0, name) { s = 1 } s && /^        run: \|/ { r = 1; next }
       r { if ($0 ~ /^          / || $0 ~ /^$/) { sub(/^          /, ""); print } else exit }' "$CIY" >"$2"
  [ -s "$2" ] || fail "no run block found for the step '$1' in ci.yml"
}
GSTEP="$TMP/guard-step.sh"; DSTEP="$TMP/dco-step.sh"
cut_step "Forward-port helper is kept" "$GSTEP"; cut_step "Forward-port keeps main" "$DSTEP"
grep -qF "if: \${{ github.event_name == 'pull_request' }}" <(grep -A1 -F -- '- name: Forward-port helper is kept' "$CIY") || fail "the guard step does not run on every pull request"
grep -qF 'DEST: ${{ github.base_ref }}' "$CIY" || fail "the forward-port step does not pass the destination"
CI3="$TMP/ci3"; mkdir -p "$CI3" "$TMP/rt3"; cd "$CI3"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p scripts/forward-port-check.d
cp "$ROOT/scripts/forward-port-check.sh" scripts/; cp "$ARRIVE" scripts/forward-port-arrive.sh
printf '# an old release: no exceptions\n' >scripts/forward-port-check.d/0.10.2.allow
printf '# an older release: no exceptions\n' >scripts/forward-port-check.d/0.10.1.allow
printf '# Notes\n\nshared line\n' >NOTES.md
printf 'a1\na2\na3\na4\na5\n' >shared.txt
printf '# Changelog\n\n## [Unreleased]\n\n## [0.10.2]\n\n- old entry\n' >CHANGELOG.md
printf '0.10.2\n' >VERSION
commit base; git tag v0.10.2
git checkout -q -b rel
printf '# Notes 0.10.3\n\nshared line\n' >NOTES.md
printf 'a1\na2\na3\na4\na5\ntag-add\n' >shared.txt
printf '# Changelog\n\n## [Unreleased]\n\n## [0.10.3]\n\n- patch line\n\n## [0.10.2]\n\n- old entry\n' >CHANGELOG.md
commit patch
printf '0.10.3\n' >VERSION; commit "release: 0.10.3"; git tag -a -m v0.10.3 v0.10.3
T3C="$(git rev-parse 'v0.10.3^{commit}')"
git checkout -q main
printf 'main-add\na1\na2\na3\na4\na5\n' >shared.txt
printf '# Notes\n\nshared line\nmain-only line\n' >NOTES.md
commit "main moves on"; CIBASE="$(head_sha)"
tagmerge() { git merge -q --no-ff "$@" -m "Merge tag v0.10.3" v0.10.3 >/dev/null 2>&1; }
mk() {  # mk VAR FROM COMMANDS: a branch h-VAR from FROM with the commands run and committed; VAR = its sha
  git checkout -q -b "h-$1" "$2"; eval "$3"; commit "$1"; eval "$1=\$(head_sha)"
}
mkm() {  # mkm VAR FROM COMMANDS: a no-commit tag merge onto FROM, the commands run, committed
  git checkout -q -b "h-$1" "$2"; tagmerge --no-commit; eval "$3"; git add -A; git commit -q -m "Merge tag v0.10.3 ($1)"; eval "$1=\$(head_sha)"
}
mkm TGOOD "$CIBASE" ':'
mkm TDROPB "$CIBASE" 'printf "main-add\na1\na2\na3\na4\na5\n" >shared.txt'
mk TDROPBROW "$TDROPB" "printf 'shared.txt\ttag-add\tmain\t%s\t%s\tthe merge kept main wording\n' '$CIBASE' '$T3C' >scripts/forward-port-check.d/0.10.3.arrive"
mk TDROPBBAD "$TDROPB" "printf 'shared.txt\ttag-add\trelease/0.11\t%s\t%s\tthe merge kept main wording\n' '$CIBASE' '$T3C' >scripts/forward-port-check.d/0.10.3.arrive"
mkm TALLOW "$CIBASE" 'printf "# Notes 0.10.3\n\nshared line\n" >NOTES.md; printf "NOTES.md\tmain-only line\treplaced by the release wording\n" >scripts/forward-port-check.d/0.10.3.allow'
mk TDEL "$CIBASE" 'git rm -q scripts/forward-port-arrive.sh'
# guard plants: heads that remove, move or replace the helper or its directory, and controls
mk GDEL "$CIBASE" 'git rm -q scripts/forward-port-arrive.sh'
mk GMV "$CIBASE" 'git mv scripts/forward-port-arrive.sh scripts/fpa.sh'
mk GLINK "$CIBASE" 'git rm -q scripts/forward-port-arrive.sh; ln -s forward-port-check.sh scripts/forward-port-arrive.sh'
mk GDELALL "$CIBASE" 'git rm -q -r scripts/forward-port-check.d'
mk GMVDIR "$CIBASE" 'git mv scripts/forward-port-check.d scripts/fpc.d'
mk GDELONE "$CIBASE" 'git rm -q scripts/forward-port-check.d/0.10.1.allow'
mk GEDIT "$CIBASE" 'printf "# a note\n" >>scripts/forward-port-arrive.sh'
mk GADD "$CIBASE" "printf 'x\ty\tmain\t%s\t%s\tr\n' '$CIBASE' '$T3C' >scripts/forward-port-check.d/0.10.9.arrive"
mk GOTHER "$CIBASE" 'printf "x\n" >other.txt'
# a base that lacks the helper, and one whose helper is a link
mk NOHELP "$CIBASE" 'git rm -q scripts/forward-port-arrive.sh'
mk NOHELPTRAIN "$NOHELP" 'printf "train work\n" >train.txt'
mk NOHELPADD "$NOHELP" "cp '$ARRIVE' scripts/forward-port-arrive.sh"
git checkout -q -b h-NOHELPHEAD "$NOHELPADD"; tagmerge; NOHELPHEAD="$(head_sha)"
mk LINKBASE "$CIBASE" 'git rm -q scripts/forward-port-arrive.sh; ln -s forward-port-check.sh scripts/forward-port-arrive.sh'
mk LINKHEAD "$LINKBASE" 'printf "x\n" >other.txt'
# a base whose helper was cut down to `exit 0`
mk TRUNCBASE "$CIBASE" "printf '#!/bin/sh\nexit 0\n' >scripts/forward-port-arrive.sh"
git checkout -q -b h-TTRUNC "$TRUNCBASE"; tagmerge; TTRUNC="$(head_sha)"
# the escape from the guard: one pull request relaxes the guard's list, the next removes the path
mk RELAX "$CIBASE" "sed -i 's| -- scripts/forward-port-arrive.sh scripts/forward-port-check.d | -- scripts/forward-port-arrive.sh |' scripts/forward-port-arrive.sh"
[ "$(git diff --numstat "$CIBASE" "$RELAX" | cut -f1,2)" = "$(printf '1\t1')" ] || fail "fixture: the relaxed guard list is not a one-line change"
mk RELAXDEL "$RELAX" 'git rm -q -r scripts/forward-port-check.d'
# the published candidate that holds v0.10.3 through its own tag merge, and two incoming branches
git checkout -q -b rcline "$CIBASE"; tagmerge; printf 'rc\n' >rcline.txt; commit "rc line work"; git tag -a -m rc v0.11.0-rc.3
git checkout -q -b incoming-fix v0.11.0-rc.3; printf 'fix\n' >fix.txt; commit "an ordinary fix"
git checkout -q -b h-TINCFIX "$CIBASE"; git merge -q --no-ff -m "Merge incoming" incoming-fix >/dev/null; TINCFIX="$(head_sha)"
git checkout -q -b incoming-v v0.10.3; printf 'fix\n' >fix2.txt; commit "an ordinary fix"
git checkout -q -b h-TINCV "$CIBASE"; git merge -q --no-ff -m "Merge incoming" incoming-v >/dev/null; TINCV="$(head_sha)"
git checkout -q main

mkshim() {  # mkshim CASE_BODY: a git that runs CASE_BODY first, then the real one
  mkdir -p "$TMP/shim"; printf '#!/bin/sh\n%s\nexec %s "$@"\n' "$1" "$(command -v git)" >"$TMP/shim/git"; chmod +x "$TMP/shim/git"
}
step3() {  # step3 SCRIPT HEAD_REF BASE PR_HEAD [DEST]: the step as the runner runs it, with the PR head checked out
  rm -rf "$TMP/rt3"; mkdir -p "$TMP/rt3"
  git checkout -q --detach "$4"
  HEAD_REF="$2" BASE_SHA="$3" PR_HEAD="$4" GIT_ATTR_SOURCE="$3" DEST="${5:-main}" RUNNER_TEMP="$TMP/rt3" bash -eo pipefail "$1" >"$out" 2>&1
}
want3() {  # want3 N what SCRIPT HEAD_REF BASE PR_HEAD [DEST]
  local n="$1" what="$2"; shift 2; rc=0; step3 "$@" || rc=$?
  [ "$rc" = "$n" ] || fail "ci step: $what exited $rc, want $n: $(cat "$out")"
  echo "ok: ci step: $what"
}
cd "$CI3"

# the helper and its directory are kept
want3 0 "guard: edit the helper" "$GSTEP" feature/g "$CIBASE" "$GEDIT"
want3 0 "guard: add a .arrive" "$GSTEP" feature/g "$CIBASE" "$GADD"
want3 0 "guard: an unrelated change" "$GSTEP" feature/g "$CIBASE" "$GOTHER"
for g in GDEL:"delete the helper" GMV:"rename the helper" GLINK:"replace the helper by a link" GDELALL:"delete every file in the exception directory" GMVDIR:"rename the exception directory" GDELONE:"delete one old .allow"; do
  gv="${g%%:*}"; want3 1 "guard: ${g#*:}" "$GSTEP" feature/g "$CIBASE" "${!gv}"
done
mkshim 'case "$1" in diff) exit 128 ;; esac'
PATH="$TMP/shim:$PATH" want3 2 "guard: a failing git diff exits 2" "$GSTEP" feature/g "$CIBASE" "$GOTHER"
rm -rf "$TMP/shim"
want3 0 "guard escape: the pull request that relaxes the guard's list" "$GSTEP" feature/g "$CIBASE" "$RELAX"
want3 0 "guard escape: the next pull request deletes the path against the relaxed base" "$GSTEP" feature/g "$RELAX" "$RELAXDEL"
want3 1 "guard escape: the same deletion against the unrelaxed base" "$GSTEP" feature/g "$CIBASE" "$RELAXDEL"

# a helper that was cut down to `exit 0` cannot pass the dco step: it prints no PASS line
want3 1 "a truncated base helper on a clean tag merge" "$DSTEP" train/trunc "$TRUNCBASE" "$TTRUNC"
hasin "printed no PASS line" "truncated helper"

# warnings and bootstrap
want3 0 "dco step: base and head both lack the helper (train head)" "$DSTEP" train/x "$NOHELP" "$NOHELPTRAIN"
hasin "::warning::neither the base nor the pull request has scripts/forward-port-arrive.sh" "neither"
want3 0 "guard step: base and head both lack the helper (train head)" "$GSTEP" train/x "$NOHELP" "$NOHELPTRAIN"
hasin "::warning::neither" "guard neither"
want3 0 "guard step: base and head both lack the helper (other head): no warning at all" "$GSTEP" feature/x "$NOHELP" "$NOHELPTRAIN"
hasnot "::warning::" "feature head"
want3 0 "dco step: the base lacks the helper, the head has it: the head's copy runs" "$DSTEP" train/x "$NOHELP" "$NOHELPHEAD"
hasin "::warning::the base has no scripts/forward-port-arrive.sh" "head copy"
hasin "forward-port-arrive: PASS (" "head copy ran"
want3 0 "guard step: the base lacks the helper, the head has it" "$GSTEP" train/x "$NOHELP" "$NOHELPADD"
want3 1 "guard step: the base's helper is a link" "$GSTEP" feature/g "$LINKBASE" "$LINKHEAD"
hasin "is not a regular file" "link base"
mkshim 'case "$1" in ls-tree) case " $* " in *forward-port-arrive.sh*) exit 128 ;; esac ;; esac'
PATH="$TMP/shim:$PATH" want3 1 "guard step: an unreadable base is no bootstrap" "$GSTEP" train/x "$CIBASE" "$GOTHER"
rm -rf "$TMP/shim"
hasin "could not read it" "unreadable base"
hasnot "skipped" "unreadable base"

# a subsequent train, the base has the helper
want3 1 "subsequent train: a head that deletes the helper (guard step)" "$GSTEP" train/del "$CIBASE" "$TDEL"
want3 1 "subsequent train: a tag merge that drops a patch line" "$DSTEP" train/dropb "$CIBASE" "$TDROPB"
hasin "did not arrive" "dropb"
want3 0 "subsequent train: the clean tag merge" "$DSTEP" train/good "$CIBASE" "$TGOOD"
hasin "forward-port-check: PASS" "clean merge"; hasin "forward-port-arrive: PASS (" "clean merge"
want3 0 "subsequent train: a correct .arrive row committed after the merge" "$DSTEP" train/dropb "$CIBASE" "$TDROPBROW"
want3 1 "subsequent train: a row for another destination" "$DSTEP" train/dropb "$CIBASE" "$TDROPBBAD"
want3 1 "subsequent train: the row for main, run against release/0.11" "$DSTEP" train/dropb "$CIBASE" "$TDROPBROW" release/0.11

# #4412: a failed read of the allow file is an error, never "no allow file"
want3 0 "the allow file in the tag merge" "$DSTEP" train/allow "$CIBASE" "$TALLOW"
hasin "1 allow-listed" "allow file"
mkshim 'case "$1" in ls-tree) case "$*" in *forward-port-check.d/*) exit 128 ;; esac ;; esac'
PATH="$TMP/shim:$PATH" want3 1 "a failing ls-tree of the allow file" "$DSTEP" train/allow "$CIBASE" "$TALLOW"
hasin "could not read it" "ls-tree shim"
hasnot "NOTES.md: main-only line" "ls-tree shim"
mkshim 'case "$1" in show) case "$*" in *forward-port-check.d/0.10.3.allow*) exit 128 ;; esac ;; esac'
PATH="$TMP/shim:$PATH" want3 1 "a failing git show of the allow file" "$DSTEP" train/allow "$CIBASE" "$TALLOW"
hasin "git show" "show shim"
hasnot "NOTES.md: main-only line" "show shim"
rm -rf "$TMP/shim"
want3 0 "no allow file and no .arrive at all" "$DSTEP" train/good "$CIBASE" "$TGOOD"

# #4413: an incoming branch whose first parent is a published candidate, or the tag itself
want3 0 "train/incfix: an incoming branch on a published candidate, plus a fix" "$DSTEP" train/incfix "$CIBASE" "$TINCFIX"
want3 1 "train/incv: an incoming branch on the tag itself, plus a fix" "$DSTEP" train/incv "$CIBASE" "$TINCV"
hasin "v0.10.3 is in train/incv but not through a first-parent tag merge" "incv"
cd "$REPO"

# ---- part 4: the go-job step "Forward-port version tests at each tag merge", run as written with a stub `go`
# that prints test2json events of the real shape; lane-check.yml's unit job carries the identical step.
LCY="$ROOT/.github/workflows/lane-check.yml"
VSTEP="$TMP/version-step.sh"; VSTEP_LC="$TMP/version-step-lc.sh"
CIY="$CIY" cut_step "Forward-port version tests" "$VSTEP"
CIY="$LCY" cut_step "Forward-port version tests" "$VSTEP_LC"
cmp -s "$VSTEP" "$VSTEP_LC" || fail "the version-test step's run block differs between ci.yml and lane-check.yml"
for f in "$CIY" "$LCY"; do
  blk="$(grep -A2 -F -- '- name: Forward-port version tests' "$f")"
  for want in "matrix.suite == 'unit'" "startsWith(github.head_ref, 'train/')" "startsWith(github.base_ref, 'release/')" "github.event_name == 'pull_request'"; do
    grep -qF -- "$want" <<<"$blk" || fail "the version-test step's if in $(basename "$f") lacks: $want"
  done
done
echo "ok: the version-test step is the same in ci.yml and lane-check.yml and runs on train heads of the unit leg"

mkdir -p "$TMP/stub"
cat >"$TMP/stub/go" <<'STUB'
#!/bin/sh
echo "$(pwd) $*" >>"$STUB_LOG"
mod=github.com/cjohnstoniv/wardyn; pkg=$mod/cmd/wardyn
ev() { printf '{"Time":"2026-11-28T00:00:00Z","Action":"%s","Package":"%s","Test":"%s","Elapsed":0}\n' "$1" "$2" "$3"; }
A=TestVersionMatchesChangelog; B=TestShippedVersionStringsAgree
case "$STUB_MODE" in
  both) ev pass $pkg $A; ev pass $pkg $B ;;
  missing) ev pass $pkg $A ;;
  skip) ev pass $pkg $A; ev skip $pkg $B ;;
  sub) ev pass $pkg $A; ev pass $pkg $B/sub ;;
  wrongpkg) ev pass $pkg $A; ev pass $mod/other $B ;;
  fail) ev pass $pkg $A; ev fail $pkg $B; exit 1 ;;
  exit1) ev pass $pkg $A; ev pass $pkg $B; exit 1 ;;
esac
STUB
chmod +x "$TMP/stub/go"
CI4="$TMP/ci4"; mkdir -p "$CI4"; cd "$CI4"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p scripts; cp "$ROOT/scripts/forward-port-check.sh" scripts/; cp "$ARRIVE" scripts/forward-port-arrive.sh
printf 'module github.com/cjohnstoniv/wardyn\n\ngo 1.27\n' >go.mod
printf '0.10.2\n' >VERSION; printf 'a\n' >f.txt; printf 'm\n' >main.txt
commit base; git tag v0.10.2
git checkout -q -b rel
printf 'a\nb\n' >f.txt; commit patch3; printf '0.10.3\n' >VERSION; commit "release: 0.10.3"; git tag -a -m v0.10.3 v0.10.3
printf 'a\nb\nc\n' >f.txt; commit patch4; printf '0.10.4\n' >VERSION; commit "release: 0.10.4"; git tag -a -m v0.10.4 v0.10.4
git checkout -q main; printf 'm\nmain2\n' >main.txt; commit "main moves on"; B4="$(head_sha)"
tm4() { git merge -q --no-ff -m "Merge tag $1" "$1" >/dev/null 2>&1; }
git checkout -q -b train4a "$B4"; tm4 v0.10.3; T4A="$(head_sha)"
git checkout -q -b train4b "$T4A"; tm4 v0.10.4; T4B="$(head_sha)"
git checkout -q -b train4n "$B4"; printf 'x\n' >train.txt; commit "train work"; T4N="$(head_sha)"
git checkout -q -b sub4 "$B4"; tm4 v0.10.3
git checkout -q -b train4s "$B4"; git merge -q --no-ff -m "Merge sub" sub4 >/dev/null 2>&1; T4S="$(head_sha)"
git checkout -q -b base4t "$B4"; printf '#!/bin/sh\nexit 0\n' >scripts/forward-port-arrive.sh; commit "a helper that does nothing"; BASE4T="$(head_sha)"
git checkout -q -b train4t "$BASE4T"; tm4 v0.10.3; T4T="$(head_sha)"
git checkout -q -b base4h "$B4"; git rm -q scripts/forward-port-arrive.sh; commit "no helper"; BASE4H="$(head_sha)"
git checkout -q -b train4h "$BASE4H"; printf 'x\n' >train.txt; commit "train work"; T4H="$(head_sha)"
git checkout -q main
STUBLOG="$TMP/stub.log"
step4() {  # step4 MODE HEAD [BASE]: the version-test step on the PR head, with the stub go
  rm -rf "$TMP/rt4"; mkdir -p "$TMP/rt4"; : >"$STUBLOG"
  git checkout -q --detach "$2"
  STUB_MODE="$1" STUB_LOG="$STUBLOG" PATH="$TMP/stub:$PATH" HEAD_REF=train/x BASE_SHA="${3:-$B4}" PR_HEAD="$2" RUNNER_TEMP="$TMP/rt4" bash -eo pipefail "$VSTEP" >"$out" 2>&1
}
want4() {  # want4 N what CALLS MODE HEAD [BASE]
  local n="$1" what="$2" calls="$3"; shift 3; rc=0; step4 "$@" || rc=$?
  [ "$rc" = "$n" ] || fail "version step: $what exited $rc, want $n: $(cat "$out")"
  [ "$(grep -c . "$STUBLOG")" = "$calls" ] || fail "version step: $what called go $(grep -c . "$STUBLOG") times, want $calls: $(cat "$STUBLOG")"
  echo "ok: version step: $what"
}
want4 0 "both tests pass at two tag merges" 2 both "$T4B"
hasin "version tests passed at the tag merge" "both"
grep -qF -- "tag-merge." "$STUBLOG" || fail "version step: go did not run in a tag-merge worktree: $(cat "$STUBLOG")"
[ "$(grep -cxF -- "test -json -count=1 ./cmd/wardyn -run ^(TestVersionMatchesChangelog|TestShippedVersionStringsAgree)\$" <(sed 's/^[^ ]* //' "$STUBLOG"))" = 2 ] || fail "version step: unexpected go arguments: $(cat "$STUBLOG")"
ran="$(for w in $(awk '{print $1}' "$STUBLOG"); do git -C "$w" rev-parse HEAD 2>/dev/null || echo gone; done | sort)"
want_m="$(git rev-list --first-parent --merges "$B4..$T4B" | sort)"
[ "$ran" = "$want_m" ] || fail "version step: go ran at '$ran', want the tag merges '$want_m'"
echo "ok: version step: go runs in worktrees at the tag merges, with the exact arguments"
for mode in missing skip sub wrongpkg; do
  want4 1 "mode $mode: a test without a pass event" 1 "$mode" "$T4A"
  hasin "TestShippedVersionStringsAgree did not pass at the tag merge" "mode $mode"
done
for mode in fail exit1; do
  want4 1 "mode $mode: go test fails" 1 "$mode" "$T4A"
  hasin "go test failed (exit 1) at the tag merge" "mode $mode"
  hasin '"Action":"pass"' "mode $mode JSON tail"
done
rc=0; step4 both "$T4A"; rc1=$rc; rc=0; PATH="$TMP/stub:$PATH" STUB_MODE=both STUB_LOG="$STUBLOG" HEAD_REF=train/x BASE_SHA="$B4" PR_HEAD="$T4A" RUNNER_TEMP="$TMP/rt4" bash -eo pipefail "$VSTEP" >"$out" 2>&1 || rc=$?
[ "$rc1" = 0 ] && [ "$rc" = 0 ] || fail "version step: two runs on the same tag merge: $rc1, $rc: $(cat "$out")"
echo "ok: version step: two runs on the same tag merge both pass"
want4 0 "no tag merge in the range" 0 both "$T4N"
hasin "nothing to test" "no tag merge"
want4 0 "a tag merged on a sub-train is no tag merge" 0 both "$T4S"
want4 0 "the base has no helper: skipped with a warning" 0 both "$T4H" "$BASE4H"
hasin "::warning::neither" "no helper"

# a tag of any v0.N line is listed like a v0.10.N one
T4V=()
for v in 0.11.1 0.12.1 0.20.0; do
  git checkout -q rel; printf '%s\n' "$v" >VERSION; commit "release: $v"; git tag -a -m "v$v" "v$v"
  git checkout -q -b "train4-$v" "$B4"; tm4 "v$v"; h="$(head_sha)"; T4V+=("$h")
  rc=0; "$ARRIVE" --tag-merges "$B4" "$h" >"$out" 2>&1 || rc=$?
  [ "$rc" = 0 ] && grep -qxF "$h"$'\t'"v$v" "$out" && grep -qxF '# end 1' "$out" || fail "--tag-merges did not list the v$v tag merge: exit $rc: $(cat "$out")"
done
git checkout -q main
echo "ok: --tag-merges lists a tag merge of any v0.N line"

# the list of tag merges: a failing git leaves nothing on stdout, and the step stops before it runs go
mkshim 'case "$1" in rev-list) exit 128 ;; esac'
rc=0; (cd "$CI4" && git checkout -q --detach "$T4B" && PATH="$TMP/shim:$PATH" "$ARRIVE" --tag-merges "$B4" "$T4B") >"$out" 2>"$TMP/err" || rc=$?
[ "$rc" = 2 ] && [ ! -s "$out" ] || fail "--tag-merges with a failing rev-list: exit $rc, stdout: $(cat "$out")"
PATH="$TMP/shim:$PATH" want4 1 "a failing rev-list in the helper" 0 both "$T4B"
hasin "listing the tag merges failed" "rev-list shim"
rm -f "$TMP/count"
mkshim 'case "$1" in tag) n=$(cat '"$TMP"'/count 2>/dev/null || echo 0); n=$((n + 1)); echo $n >'"$TMP"'/count; [ "$n" -lt 2 ] || exit 128 ;; esac'
rc=0; (cd "$CI4" && PATH="$TMP/shim:$PATH" "$ARRIVE" --tag-merges "$B4" "$T4B") >"$out" 2>"$TMP/err" || rc=$?
[ "$rc" = 2 ] && [ ! -s "$out" ] || fail "--tag-merges failing after the first row: exit $rc, stdout: $(cat "$out")"
rm -f "$TMP/count"
PATH="$TMP/shim:$PATH" want4 1 "a failing tag listing after the first row" 0 both "$T4B"
hasin "listing the tag merges failed" "tag shim"
rm -rf "$TMP/shim"
want4 1 "a helper cut down to exit 0 lists nothing" 0 both "$T4T" "$BASE4T"
hasin "did not end with '# end 0'" "truncated helper"

# the same list as the dco step's own loop
for h in "$T4A" "$T4B" "$T4N" "$T4S" "${T4V[@]}"; do
  git checkout -q --detach "$h"
  mine="$("$ARRIVE" --tag-merges "$B4" "$h" | { grep -v '^# end ' || true; } | tr '\t' ' ')"
  rm -rf "$TMP/rt3"; mkdir -p "$TMP/rt3"
  HEAD_REF=train/x BASE_SHA="$B4" PR_HEAD="$h" GIT_ATTR_SOURCE="$B4" DEST=main RUNNER_TEMP="$TMP/rt3" bash -eo pipefail "$DSTEP" >"$out" 2>&1 || true
  theirs="$(sed -n 's/^tag merge \([0-9a-f]*\) (v\(.*\)) on .*/\1 v\2/p' "$out")"
  [ "$mine" = "$theirs" ] || fail "the tag merges differ between the helper and the dco step on $h: '$mine' vs '$theirs'"
done
echo "ok: --tag-merges lists the same tag merges as the dco step (none, one, two, a side-train tag, later v0.N lines)"
cd "$REPO"

# ---- a tag that changes 720 of 800 files: the run stays inside a minute
LG="$TMP/lg"; mkdir -p "$LG"; cd "$LG"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p d
for i in $(seq 1 800); do { echo "orig-$i"; seq 2 20 | sed "s/^/line-$i-/"; } >"d/f$i.txt"; done
printf '1.2.2\n' >VERSION; commit C0
git checkout -q -b rel
for i in $(seq 1 720); do sed -i "1s/.*/tag-$i/" "d/f$i.txt"; done
commit patch
printf '1.2.8\n' >VERSION; commit "release: 1.2.8"; git tag -a -m v1.2.8 v1.2.8
git checkout -q main
for i in $(seq 681 800); do sed -i "20s/.*/main-$i/" "d/f$i.txt"; done
commit "main moves on"; LBASE="$(head_sha)"
git checkout -q -b v-lg "$LBASE"; git merge -q --no-ff -m "merge v1.2.8" v1.2.8 >/dev/null; LGOOD="$(head_sha)"
git checkout -q -b v-lgdrop "$LBASE"; git merge -q --no-ff --no-commit v1.2.8 >/dev/null 2>&1
sed -i '1s/.*/orig-350/' d/f350.txt; git add -A; git commit -q -m "merge v1.2.8, dropping a line"; LDROP="$(head_sha)"
git checkout -q main
t0=$SECONDS; run_in "$LG" v1.2.8 "$LBASE" "$LGOOD"; t1=$((SECONDS - t0))
[ "$rc" = 0 ] || fail "large clean merge: exit $rc, want 0: $(cat "$out")"
echo "ok: large clean merge (720 tag-changed files) in ${t1}s"; [ "$t1" -lt 60 ] || fail "large clean merge took ${t1}s, want under 60"
t0=$SECONDS; run_in "$LG" v1.2.8 "$LBASE" "$LDROP"; t2=$((SECONDS - t0))
[ "$rc" = 1 ] || fail "large merge with a dropped line: exit $rc, want 1: $(cat "$out")"
has "d/f350.txt: patch line did not arrive: tag-350" "large drop"
echo "ok: large merge with a dropped line in file 350 in ${t2}s"; [ "$t2" -lt 60 ] || fail "large dropped-line run took ${t2}s, want under 60"
cd "$REPO"

# ---- the real record: v0.10.4 merged into train/0.11-w1 (evidence of no crash only)
cd "$ROOT"
if git cat-file -e bf6cb32ce7^{commit} 2>/dev/null && git rev-parse -q --verify 'refs/tags/v0.10.4^{commit}' >/dev/null; then
  rc=0; "$ARRIVE" --dest main v0.10.4 bf6cb32ce7^1 bf6cb32ce7 >"$out" 2>&1 || rc=$?
  [ "$rc" = 0 ] || [ "$rc" = 1 ] || fail "real record: exit $rc: $(cat "$out")"
  echo "ok: real record v0.10.4 at bf6cb32ce7 exited $rc ($(grep -c . "$out") output lines)"
else
  echo "SKIP: real record (this clone lacks bf6cb32ce7 or v0.10.4)"
fi
cd "$TMP"

echo "test-forward-port-arrive: ok"
