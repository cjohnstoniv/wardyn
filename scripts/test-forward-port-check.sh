#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-forward-port-check.sh — pins forward-port-check.sh in a throwaway repo:
# a forward-port that carries only the release delta passes; one that drops a
# main-only line (a prose line, a bullet, a budget line, a glob-named file) or
# reverts main's binary fails and names it; <V>.allow lists the removals a port
# makes on purpose (a stale, reasonless or other-version entry does not count);
# a port that edits the script or another version's allow file is refused; a
# duplicate CHANGELOG heading fails; --prev-tag picks the right baseline. The
# last block replays four real forward-ports from this repo's history (skipped
# with a printed SKIP when a clone lacks those merges or tags). A block before it runs the ci.yml
# forward-port step as written, on a chore branch and on train heads with and without a tag merge.
set -euo pipefail
# Throwaway repos get no background git: auto-maintenance can write under .git while the EXIT trap runs rm -rf.
export GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0 GIT_CONFIG_KEY_2=gc.autoDetach GIT_CONFIG_VALUE_2=false
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CHECK="$ROOT/scripts/forward-port-check.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cd "$TMP"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p scripts/doc-form.d
commit() { git add -A && git commit -q -m "$1"; }

printf '# Notes\n\nshared line\n' >NOTES.md
printf '# Changelog\n\n## [Unreleased]\n\n## [1.2.2]\n\n- old entry\n' >CHANGELOG.md
printf 'budget 10\n' >scripts/doc-form.d/A.budget
printf 'shared\n' >g1.md
printf 'shared\n' >'g[1].md'
printf '\0one' >bin.dat
printf '\0kept' >old.bin
commit base
BASEC="$(git rev-parse HEAD)"
git tag v1.2.2
git tag v1.3.0-rc.1
git tag v1.2.3-rc.1

# a release branch cut from the base, for the X.Y.0 branch-point cases
git checkout -q -b rel
printf 'r1\n' >rel.txt; commit r1; git tag v1.4.0-rc.1
printf 'r2\n' >rel.txt; commit r2; git tag v1.4.0-rc.2
printf 'r3\n' >rel.txt; commit r3; git tag v1.4.0-rc.3
printf 'r4\n' >rel.txt; commit r4; git tag v1.4.0
git checkout -q main

printf '# Notes\n\nshared line\nmain-only line\n- main-only bullet\n' >NOTES.md
printf 'budget 12\n' >scripts/doc-form.d/A.budget
printf 'shared\nmain-only g\n' >g1.md
printf '\0two' >bin.dat
printf '\0added' >main.bin
commit "main-only content"
MAIN="$(git rev-parse HEAD)"

# good: release delta only (a CHANGELOG entry)
git checkout -q -b good "$MAIN"
printf '# Changelog\n\n## [Unreleased]\n\n## [1.2.3]\n\n- new entry\n\n## [1.2.2]\n\n- old entry\n' >CHANGELOG.md
commit good
GOOD="$(git rev-parse HEAD)"
branch() { git checkout -q -b "$1" "${2:-$MAIN}"; }

# bad: a forward-port that rebuilt NOTES.md from the release branch
branch bad
printf '# Notes\n\nshared line\n' >NOTES.md
commit bad
BAD="$(git rev-parse HEAD)"

branch dup "$GOOD"
printf '# Changelog\n\n## [1.2.3]\n\n- a\n\n## [1.2.3]\n\n- b\n\n## [1.2.2]\n\n- old entry\n' >CHANGELOG.md
commit dup
DUP="$(git rev-parse HEAD)"

branch nohead "$GOOD"
printf 'nothing to see\n' >CHANGELOG.md
commit nohead
NOHEAD="$(git rev-parse HEAD)"

branch budget
printf 'budget 13\n' >scripts/doc-form.d/A.budget
commit budget
BUDGET="$(git rev-parse HEAD)"

branch binrev
printf '\0one' >bin.dat
commit binrev
BINREV="$(git rev-parse HEAD)"

branch bindel
git rm -q main.bin
commit bindel
BINDEL="$(git rev-parse HEAD)"

branch bindelchanged
git rm -q bin.dat
commit bindelchanged
BINDELCHANGED="$(git rev-parse HEAD)"

branch bindelsame
git rm -q old.bin
commit bindelsame
BINDELSAME="$(git rev-parse HEAD)"

branch binnew
printf '\0three' >bin.dat
commit binnew
BINNEW="$(git rev-parse HEAD)"

branch glob
printf 'shared\n' >g1.md
printf 'changed\n' >'g[1].md'
commit glob
GLOB="$(git rev-parse HEAD)"

branch touchscript
mkdir -p scripts; printf '#!/bin/sh\n' >scripts/forward-port-check.sh
commit touchscript
TOUCHSCRIPT="$(git rev-parse HEAD)"

branch touchother "$GOOD"
mkdir -p scripts/forward-port-check.d; printf '# other\n' >scripts/forward-port-check.d/1.2.4.allow
commit touchother
TOUCHOTHER="$(git rev-parse HEAD)"

branch gitattr "$BAD"
printf '* -diff\n' >.gitattributes
commit gitattr
GITATTR="$(git rev-parse HEAD)"

branch linkdir "$GOOD"
mkdir -p scripts; ln -s ../docs scripts/forward-port-check.d
commit linkdir
LINKDIR="$(git rev-parse HEAD)"

branch ownallow "$BUDGET"
mkdir -p scripts/forward-port-check.d
printf 'scripts/doc-form.d/A.budget\tbudget 12\tbudget: main 12 replaced by the release value 13\n' >scripts/forward-port-check.d/1.2.3.allow
commit ownallow
OWNALLOW="$(git rev-parse HEAD)"
git checkout -q main

out="$TMP/out"
run() { "$CHECK" "$@" >"$out" 2>&1; }
want_rc() {  # want_rc N what -- args...
  local want="$1" what="$2" rc=0; shift 3
  run "$@" || rc=$?
  [ "$rc" = "$want" ] || fail "$what exited $rc, want $want: $(cat "$out")"
}
allow() {  # allow V <file contents on stdin>: the working-tree allow file the check reads
  mkdir -p "$TMP/scripts/forward-port-check.d"; cat >"$TMP/scripts/forward-port-check.d/$1.allow"
}
noallow() { rm -f "$TMP"/scripts/forward-port-check.d/*.allow; }
BUD=$'scripts/doc-form.d/A.budget\tbudget 12\tbudget: main 12 replaced by the release value 13'

want_rc 0 "good forward-port" -- v1.2.2 "$MAIN" "$GOOD"
grep -q 'PASS' "$out" || fail "good forward-port printed no PASS"
want_rc 0 "good forward-port with a version and no allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$GOOD"

want_rc 1 "bad forward-port" -- v1.2.2 "$MAIN" "$BAD"
grep -qxF 'NOTES.md: main-only line' "$out" || fail "main-only line not named: $(cat "$out")"
grep -qxF 'NOTES.md: - main-only bullet' "$out" || fail "main-only bullet not named: $(cat "$out")"
want_rc 1 "bad forward-port with a version and no allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$BAD"

want_rc 1 "duplicate heading" -- v1.2.2 "$MAIN" "$DUP"
grep -q '## \[1.2.3\]' "$out" || fail "duplicate heading not named: $(cat "$out")"
want_rc 0 "a CHANGELOG with no heading" -- v1.2.2 "$MAIN" "$NOHEAD"
grep -q "no '## \[' heading" "$out" || fail "no-heading CHANGELOG was silent: $(cat "$out")"

# a budget removal is main-only content like any other: it must be listed
want_rc 1 "unlisted budget removal" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"
grep -qxF 'scripts/doc-form.d/A.budget: budget 12' "$out" || fail "budget line not named: $(cat "$out")"
printf '%s\n' "$BUD" | allow 1.2.3
want_rc 0 "listed budget removal" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"
want_rc 1 "listed budget removal without --version" -- v1.2.2 "$MAIN" "$BUDGET"
printf '# comment\n\n%s\n' "$BUD" | allow 1.2.3
want_rc 0 "comments and blank lines in the allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"
printf '%s\n' "$BUD" | allow 1.2.4
noallow; printf '%s\n' "$BUD" | allow 1.2.4
want_rc 1 "another version's allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"

# the bad port's lines, listed with a reason, pass; a stale entry beside them fails
printf 'NOTES.md\tmain-only line\trebuilt from the release branch\nNOTES.md\t- main-only bullet\trebuilt from the release branch\n' | allow 1.2.3
want_rc 0 "listed prose removals" -- --version 1.2.3 v1.2.2 "$MAIN" "$BAD"
printf 'NOTES.md\tmain-only line\ta\nNOTES.md\t- main-only bullet\ta\nNOTES.md\tshared line\tthis port keeps it\n' | allow 1.2.3
want_rc 1 "stale allow entry" -- --version 1.2.3 v1.2.2 "$MAIN" "$BAD"
grep -q 'stale allow entry.*NOTES.md: shared line' "$out" || fail "stale entry not named: $(cat "$out")"
printf 'NOTES.md\tmain-only line\ta\n' | allow 1.2.3
want_rc 1 "one of two removals listed" -- --version 1.2.3 v1.2.2 "$MAIN" "$BAD"
grep -qxF 'NOTES.md: - main-only bullet' "$out" || fail "unlisted bullet not named: $(cat "$out")"

for r in '' ' ' '-' 'n/a' ' N/A ' 'N/a'; do
  printf 'scripts/doc-form.d/A.budget\tbudget 12\t%s\n' "$r" | allow 1.2.3
  want_rc 1 "reason '$r'" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"
  grep -q 'give a real reason' "$out" || fail "reason '$r' not refused by name: $(cat "$out")"
done
printf 'scripts/doc-form.d/A.budget\tbudget 12\n' | allow 1.2.3
want_rc 1 "an entry with no reason field" -- --version 1.2.3 v1.2.2 "$MAIN" "$BUDGET"
noallow

# a port may not edit the check or the exceptions of any version but its own
want_rc 1 "a port that edits the script" -- --version 1.2.3 v1.2.2 "$MAIN" "$TOUCHSCRIPT"
grep -q 'may not change scripts/forward-port-check.sh' "$out" || fail "script edit not named: $(cat "$out")"
want_rc 1 "a port that edits another version's allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$TOUCHOTHER"
grep -q 'may not change scripts/forward-port-check.d/1.2.4.allow' "$out" || fail "other allow file not named: $(cat "$out")"
want_rc 1 "a port that carries a .gitattributes" -- --version 1.2.3 v1.2.2 "$MAIN" "$GITATTR"
grep -q 'may not change .gitattributes' "$out" || fail ".gitattributes not named: $(cat "$out")"
want_rc 1 "a port that replaces the allow directory with a link" -- --version 1.2.3 v1.2.2 "$MAIN" "$LINKDIR"
grep -q 'may not change scripts/forward-port-check.d$' "$out" || fail "linked allow directory not named: $(cat "$out")"
want_rc 1 "a port that edits an allow file with no version given" -- v1.2.2 "$MAIN" "$OWNALLOW"
git checkout -q ownallow   # CI runs the check in a checkout of the port, so its own allow file is on disk
want_rc 0 "a port that carries its own allow file" -- --version 1.2.3 v1.2.2 "$MAIN" "$OWNALLOW"
git checkout -q main

# binary: main's content reverted to the previous release's fails; any other change does not
want_rc 1 "a reverted binary" -- v1.2.2 "$MAIN" "$BINREV"
grep -qxF 'bin.dat: <binary reverted to PREV>' "$out" || fail "reverted binary not named: $(cat "$out")"
printf 'bin.dat\t<binary>\tthe release rebuilt it from the same source\n' | allow 1.2.3
want_rc 0 "a listed reverted binary" -- --version 1.2.3 v1.2.2 "$MAIN" "$BINREV"
noallow
want_rc 1 "a binary main added, deleted by the port" -- v1.2.2 "$MAIN" "$BINDEL"
grep -qxF 'main.bin: <binary reverted to PREV>' "$out" || fail "deleted main-only binary not named: $(cat "$out")"
want_rc 1 "a binary main changed, deleted by the port" -- v1.2.2 "$MAIN" "$BINDELCHANGED"
grep -qxF 'bin.dat: <binary reverted to PREV>' "$out" || fail "deleted changed binary not named: $(cat "$out")"
want_rc 0 "a binary main left alone, deleted by the port" -- v1.2.2 "$MAIN" "$BINDELSAME"
want_rc 0 "a binary changed to something new" -- v1.2.2 "$MAIN" "$BINNEW"

# a filename with glob characters is a literal path
want_rc 1 "a glob-named file beside a plain one" -- v1.2.2 "$MAIN" "$GLOB"
[ "$(grep -c ': main-only g' "$out")" = 1 ] || fail "glob output wrong: $(cat "$out")"
grep -qxF 'g1.md: main-only g' "$out" || fail "glob output wrong: $(cat "$out")"
grep -q '^g\[1\]\.md:' "$out" && fail "g[1].md matched g1.md: $(cat "$out")"

# a failing git diff is not read as "nothing removed"
mkdir "$TMP/shim"
printf '#!/bin/sh\ncase " $* " in *" -U0 "*) exit 128 ;; esac\nexec %s "$@"\n' "$(command -v git)" >"$TMP/shim/git"
chmod +x "$TMP/shim/git"
rc=0; PATH="$TMP/shim:$PATH" "$CHECK" v1.2.2 "$MAIN" "$BAD" >"$out" 2>&1 || rc=$?
[ "$rc" != 0 ] || fail "a failing git diff passed: $(cat "$out")"
grep -q PASS "$out" && fail "a failing git diff printed PASS: $(cat "$out")"

# --prev-tag
[ "$("$CHECK" --prev-tag 1.2.3)" = v1.2.2 ] || fail "--prev-tag 1.2.3 is not v1.2.2 (an rc is skipped for a final)"
[ "$("$CHECK" --prev-tag 1.2.3-rc.2)" = v1.2.3-rc.1 ] || fail "--prev-tag 1.2.3-rc.2 is not v1.2.3-rc.1"
[ -z "$("$CHECK" --prev-tag 1.2.2)" ] || fail "--prev-tag 1.2.2 should print nothing"
[ "$("$CHECK" --prev-tag 1.4.0 main)" = "$BASEC" ] || fail "--prev-tag 1.4.0 is not the branch point"
[ "$("$CHECK" --prev-tag 1.4.0-rc.1 main)" = "$BASEC" ] || fail "--prev-tag 1.4.0-rc.1 is not the branch point"
[ "$("$CHECK" --prev-tag 1.4.0-rc.2)" = v1.4.0-rc.1 ] || fail "--prev-tag 1.4.0-rc.2 is not v1.4.0-rc.1"
[ "$("$CHECK" --prev-tag 1.4.0-rc.3)" = v1.4.0-rc.2 ] || fail "--prev-tag 1.4.0-rc.3 is not v1.4.0-rc.2"
[ "$("$CHECK" --prev-tag 1.4.1)" = v1.4.0 ] || fail "--prev-tag 1.4.1 is not v1.4.0"
rc=0; "$CHECK" --prev-tag 1.4.0-rc.5 >"$out" 2>&1 || rc=$?
[ "$rc" != 0 ] || fail "--prev-tag 1.4.0-rc.5 named a candidate that was never cut: $(cat "$out")"
rc=0; "$CHECK" --prev-tag 1.5.0 main >"$out" 2>&1 || rc=$?
[ "$rc" != 0 ] || fail "--prev-tag 1.5.0 with no tag to cut from printed: $(cat "$out")"

# The ci.yml step "Forward-port keeps main's content", run as written (its `run:` block is cut out of
# ci.yml) in a scratch repo: a chore/forward-port-* branch, and a train/* head with a v0.10.* tag merge.
STEP="$TMP/step.sh"
awk '/- name: Forward-port keeps main/ { s = 1 } s && /^        run: \|/ { r = 1; next }
     r { if ($0 ~ /^          / || $0 ~ /^$/) { sub(/^          /, ""); print } else exit }' "$ROOT/.github/workflows/ci.yml" >"$STEP"
[ -s "$STEP" ] || fail "no run block found for the forward-port step in ci.yml"
grep -qF "startsWith(github.base_ref, 'release/')" "$ROOT/.github/workflows/ci.yml" || fail "the forward-port step does not take release/** bases"
grep -qE "^ +GIT_ATTR_SOURCE: .*pull_request.base.sha" "$ROOT/.github/workflows/ci.yml" || fail "the forward-port step does not read attributes from the base"
grep -qF "startsWith(github.head_ref, 'train/')" "$ROOT/.github/workflows/ci.yml" || fail "the forward-port step does not take train/* heads"
mkdir -p "$TMP/ci" "$TMP/rt"; cd "$TMP/ci"
git init -q -b main .
git config user.name t; git config user.email t@example.invalid; git config commit.gpgsign false
mkdir -p scripts; cp "$CHECK" scripts/forward-port-check.sh
printf '# Notes\n\nshared line\n' >NOTES.md
printf '# Changelog\n\n## [Unreleased]\n\n## [0.10.2]\n\n- old entry\n' >CHANGELOG.md
commit base; git tag v0.10.2
git checkout -q -b rel
printf '# Changelog\n\n## [Unreleased]\n\n## [0.10.3]\n\n- patch line\n\n## [0.10.2]\n\n- old entry\n' >CHANGELOG.md
commit patch; git tag -a -m v0.10.3 v0.10.3      # annotated: the step must see through the tag object
git tag -a -m rc v0.10.3-rc.1 'v0.10.3^{commit}'             # a candidate on the same commit: the final's allow file is the one read
git checkout -q main
printf '# Notes\n\nshared line\nmain-only line\n' >NOTES.md
commit "main moves on"
CIBASE="$(git rev-parse HEAD)"
tagmerge() { git merge -q --no-ff "$@" -m "Merge tag v0.10.3" v0.10.3; }
git checkout -q -b chore/forward-port-v0.10.3 "$CIBASE"; tagmerge; CHORE="$(git rev-parse HEAD)"
git checkout -q -b train/incoming "$CIBASE"
printf 'train work\n' >train.txt; commit "train work"; tagmerge; printf 'more\n' >>train.txt; commit "after the merge"
TRAIN="$(git rev-parse HEAD)"
git checkout -q -b train/side "$CIBASE"; git checkout -q -b side; printf 'x\n' >side.txt; commit side
git checkout -q train/side; git merge -q --no-ff -m "Merge side" side; TRAINNONE="$(git rev-parse HEAD)"
git checkout -q -b train/drop "$CIBASE"; tagmerge --no-commit >/dev/null
printf '# Notes\n\nshared line\n' >NOTES.md; git add -A; git commit -q -m "Merge tag v0.10.3, dropping a main line"; TRAINDROP="$(git rev-parse HEAD)"
git checkout -q -b train/allow "$CIBASE"; tagmerge --no-commit >/dev/null
printf '# Notes\n\nshared line\n' >NOTES.md; mkdir -p scripts/forward-port-check.d
printf 'NOTES.md\tmain-only line\treplaced by the release wording\n' >scripts/forward-port-check.d/0.10.3.allow
git add -A; git commit -q -m "Merge tag v0.10.3, with its allow entry"; TRAINALLOW="$(git rev-parse HEAD)"
# an allow row that a later commit deletes, and one that a later commit only leaves alone
git checkout -q -b train/del "$CIBASE"; tagmerge --no-commit >/dev/null
printf '# Notes\n\nshared line\n' >NOTES.md; mkdir -p scripts/forward-port-check.d
printf 'NOTES.md\tmain-only line\treplaced by the release wording\n' >scripts/forward-port-check.d/0.10.3.allow
git add -A; git commit -q -m "Merge tag v0.10.3, with its allow entry"
git rm -q scripts/forward-port-check.d/0.10.3.allow; commit "drop the allow entry"; TRAINDEL="$(git rev-parse HEAD)"
git checkout -q train/allow; printf 'later\n' >later.txt; commit "after the allow merge"; TRAINALLOW="$(git rev-parse HEAD)"
# a loss in the tag merge, and a later .gitattributes that marks the file -diff
git checkout -q -b train/attr train/drop; printf 'NOTES.md -diff\n' >.gitattributes; commit "mark NOTES.md -diff"; TRAINATTR="$(git rev-parse HEAD)"
# a tag merged on a sub-train, which the train then merges: no first-parent tag merge
git checkout -q -b sub "$CIBASE"; tagmerge --no-commit >/dev/null
printf '# Notes\n\nshared line\n' >NOTES.md; git add -A; git commit -q -m "sub-train tag merge, dropping a main line"
git checkout -q -b train/outer "$CIBASE"; git merge -q --no-ff -m "Merge sub" sub; TRAINSUB="$(git rev-parse HEAD)"
# a release/** destination: its own tip, a clean tag merge into it
git checkout -q -b release/0.11 "$CIBASE"; printf 'release only\n' >REL.txt; commit "release only"; RELBASE="$(git rev-parse HEAD)"
git checkout -q -b train/rel "$RELBASE"; tagmerge; TRAINREL="$(git rev-parse HEAD)"
# released history must pass: only v0.10.4 merged on the first parent (v0.10.3 is below its second parent) ...
git checkout -q rel
printf '# Changelog\n\n## [Unreleased]\n\n## [0.10.4]\n\n- later patch line\n\n## [0.10.3]\n\n- patch line\n\n## [0.10.2]\n\n- old entry\n' >CHANGELOG.md
commit patch4; git tag -a -m v0.10.4 v0.10.4
git checkout -q -b train/two "$CIBASE"; git merge -q --no-ff -m "Merge tag v0.10.4" v0.10.4; TRAINTWO="$(git rev-parse HEAD)"
# ... and a tag a published 0.11 candidate already contains, reached through a sub-train's merge
git checkout -q -b train/rc "$CIBASE"; git merge -q --no-ff -m "Merge sub, as an earlier candidate did" sub; git tag -a -m rc v0.11.0-rc.1
printf 'later\n' >later2.txt; commit "after the candidate"; TRAINRC="$(git rev-parse HEAD)"
# the same with a lightweight tag: not a published candidate, so the side-merged tag is refused
git checkout -q -b train/rcl "$CIBASE"; git merge -q --no-ff -m "Merge sub, under a lightweight tag" sub; git tag v0.11.0-rc.2
printf 'later\n' >later3.txt; commit "after the lightweight tag"; TRAINRCL="$(git rev-parse HEAD)"
# the sub-train's tag merge drops a main line, then the train merges v0.10.4 on its first parent
git checkout -q -b train/late "$CIBASE"; git merge -q --no-ff -m "Merge sub" sub; git merge -q --no-ff -m "Merge tag v0.10.4" v0.10.4; TRAINLATE="$(git rev-parse HEAD)"
# a published candidate line that holds v0.10.3 through its own tag merge (annotated v0.11 candidate)
git checkout -q -b rcline "$CIBASE"; tagmerge; printf 'rc\n' >rcline.txt; commit "rc line work"; git tag -a -m rc v0.11.0-rc.3
# the train merges that published candidate directly: the candidate is where v0.10.3 first came in
git checkout -q -b train/rcimp "$CIBASE"; git merge -q --no-ff -m "Merge the published candidate" v0.11.0-rc.3; TRAINRCIMP="$(git rev-parse HEAD)"
# a sub-train brings v0.10.3 in first, then the same published candidate (which also holds it) is merged later
git checkout -q -b train/refresh "$CIBASE"; git merge -q --no-ff -m "Merge sub" sub; git merge -q --no-ff -m "Merge the published candidate" v0.11.0-rc.3; TRAINREFRESH="$(git rev-parse HEAD)"
# the incoming branch merged its own v0.10.3 before it merged the published candidate
git checkout -q -b incoming "$CIBASE"; git merge -q --no-ff -m "Merge tag v0.10.3 on the incoming branch" v0.10.3
git merge -q --no-ff -m "Merge the published candidate on the incoming branch" v0.11.0-rc.3
git checkout -q -b train/branchform "$CIBASE"; git merge -q --no-ff -m "Merge incoming" incoming; TRAINBRANCHFORM="$(git rev-parse HEAD)"
# a released train takes a first-parent fix after the commit that brought v0.10.3 in, and is tagged only then
git checkout -q -b train/prefix "$CIBASE"; git merge -q --no-ff -m "Merge sub, as the released train did" sub
printf 'fix\n' >fix.txt; commit "a fix after the merge"; git tag -a -m rc v0.11.0-rc.4
printf 'later\n' >later4.txt; commit "after the candidate"; TRAINPREFIX="$(git rev-parse HEAD)"
step() {  # step HEAD_REF PR_HEAD [BASE]: with the PR head checked out, as the runner has it (attributes read from the base)
  git checkout -q --detach "$2"
  HEAD_REF="$1" BASE_SHA="${3:-$CIBASE}" PR_HEAD="$2" GIT_ATTR_SOURCE="${3:-$CIBASE}" RUNNER_TEMP="$TMP/rt" bash -e "$STEP" >"$out" 2>&1
}
want_step() {  # want_step N what HEAD_REF PR_HEAD [BASE]
  local rc=0; step "$3" "$4" "${5:-}" || rc=$?
  [ "$rc" = "$1" ] || fail "ci step: $2 exited $rc, want $1: $(cat "$out")"
}
want_step 0 "chore route" chore/forward-port-v0.10.3 "$CHORE"
grep -q 'forward-port-check: PASS' "$out" || fail "ci step: chore route printed no PASS: $(cat "$out")"
want_step 0 "train route with a v0.10.3 tag merge" train/incoming "$TRAIN"
grep -q 'tag merge .* (v0.10.3)' "$out" && grep -q 'forward-port-check: PASS' "$out" || fail "ci step: train route did not check the tag merge: $(cat "$out")"
want_step 0 "train range with no tag merge" train/side "$TRAINNONE"
grep -q 'nothing to check' "$out" || fail "ci step: no-tag-merge range did not say so: $(cat "$out")"
want_step 1 "train route that drops a main line" train/drop "$TRAINDROP"
grep -qxF 'NOTES.md: main-only line' "$out" || fail "ci step: dropped line not named: $(cat "$out")"
want_step 0 "train route with the allow entry in the tag merge, a commit after it" train/allow "$TRAINALLOW"
grep -q '1 allow-listed' "$out" || fail "ci step: the allow entry was not used: $(cat "$out")"
want_step 1 "train route whose allow entry is deleted after the tag merge" train/del "$TRAINDEL"
grep -q 'differs between the tag merge' "$out" || fail "ci step: deleted allow entry not named: $(cat "$out")"
want_step 1 "train route with a later .gitattributes, PR head checked out" train/attr "$TRAINATTR"
grep -q 'may not change a .gitattributes' "$out" || fail "ci step: .gitattributes not refused: $(cat "$out")"
want_step 1 "train route with the tag merged on a sub-train" train/outer "$TRAINSUB"
grep -q 'v0.10.3 is in train/outer but not through a first-parent tag merge' "$out" || fail "ci step: side-branch tag not named: $(cat "$out")"
want_step 0 "train route with v0.10.3 below the merged v0.10.4" train/two "$TRAINTWO"
grep -q 'tag merge .* (v0.10.4)' "$out" && grep -q 'forward-port-check: PASS' "$out" || fail "ci step: v0.10.4 tag merge not checked: $(cat "$out")"
want_step 0 "train route whose sub-train tag is inside a published v0.11 candidate" train/rc "$TRAINRC"
want_step 1 "train route whose sub-train tag is under a lightweight v0.11 tag" train/rcl "$TRAINRCL"
grep -q 'v0.10.3 is in train/rcl but not through' "$out" || fail "ci step: lightweight-tag case not refused: $(cat "$out")"
want_step 1 "train route that merges a sub-train's v0.10.3, then v0.10.4 on the first parent" train/late "$TRAINLATE"
grep -q 'v0.10.3 is in train/late but not through' "$out" || fail "ci step: late v0.10.4 hid the sub-train's v0.10.3: $(cat "$out")"
want_step 0 "train route tagged a first-parent commit after the one that brought v0.10.3 in" train/prefix "$TRAINPREFIX"
want_step 0 "train route that merges a published candidate holding v0.10.3 directly" train/rcimp "$TRAINRCIMP"
want_step 1 "train route whose sub-train brought v0.10.3 in before a published candidate refresh" train/refresh "$TRAINREFRESH"
grep -q 'v0.10.3 is in train/refresh but not through' "$out" || fail "ci step: candidate refresh hid the sub-train's v0.10.3: $(cat "$out")"
want_step 1 "train route that merges a branch which merged its own v0.10.3 before a published candidate" train/branchform "$TRAINBRANCHFORM"
grep -q 'v0.10.3 is in train/branchform but not through' "$out" || fail "ci step: incoming branch's own v0.10.3 was not refused: $(cat "$out")"
# a failing tag listing is an error, never "no tags": the shim fails one git operation of the step at a time
for sh in "tag:--points-at:train/incoming:$TRAIN:git tag --list --points-at" "tag:--merged:train/side:$TRAINNONE:git tag --merged" "for-each-ref:--contains:train/rc:$TRAINRC:git for-each-ref --contains" "diff:--name-only:train/side:$TRAINNONE:git diff --name-only"; do
  IFS=: read -r sub flag href phead msg <<<"$sh"
  printf '#!/bin/sh\ncase "$1" in %s) case " $* " in *" %s"*) exit 128 ;; esac ;; esac\nexec %s "$@"\n' "$sub" "$flag" "$(command -v git)" >"$TMP/shim/git"
  rc=0; PATH="$TMP/shim:$PATH" step "$href" "$phead" || rc=$?
  [ "$rc" = 1 ] || fail "ci step: a failing '$msg' exited $rc, want 1: $(cat "$out")"
  grep -qF "$msg" "$out" || fail "ci step: a failing '$msg' was not named: $(cat "$out")"
  grep -q 'nothing to check' "$out" && fail "ci step: a failing '$msg' read as no tags: $(cat "$out")"
done
# the same for the ancestry check of a tag below a checked tag merge's second parent (not read as "not an ancestor")
printf '#!/bin/sh\ncase "$1" in merge-base) exit 128 ;; esac\nexec %s "$@"\n' "$(command -v git)" >"$TMP/shim/git"
rc=0; PATH="$TMP/shim:$PATH" step train/two "$TRAINTWO" || rc=$?
[ "$rc" = 1 ] || fail "ci step: a failing merge-base exited $rc, want 1: $(cat "$out")"
grep -qE '^git merge-base --is-ancestor v0\.10\.3\^\{commit\} [0-9a-f]+\^2 failed$' "$out" || fail "ci step: a failing merge-base at the tag merge's second parent was not named: $(cat "$out")"
want_step 0 "train route into a release/** base" train/rel "$TRAINREL" "$RELBASE"
grep -q 'forward-port-check: PASS' "$out" || fail "ci step: release/** route printed no PASS: $(cat "$out")"
cd "$TMP"

# Four real forward-ports: each fails with no allow file and passes with the one fixture under
# scripts/test-forward-port-check.d, whose entries each carry the reason read from the release commits.
cd "$ROOT"
mainref=""
for r in origin/main main; do git rev-parse -q --verify "$r" >/dev/null 2>&1 && { mainref="$r"; break; }; done
for v in 0.9.4 0.9.3 0.8.6 0.8.2; do
  M=""; [ -z "$mainref" ] || M="$(git log "$mainref" --merges --format=%H -1 --grep="chore/forward-port-v\?$v" 2>/dev/null || true)"
  prev="$("$CHECK" --prev-tag "$v" 2>/dev/null || true)"
  if [ -z "$M" ] || [ -z "$prev" ] || ! git rev-parse -q --verify "$M^2" >/dev/null 2>&1; then
    echo "SKIP: real forward-port $v (this clone lacks its merge or the tag below it)"; continue
  fi
  b="$(git merge-base "$M^1" "$M^2")"
  want_rc 1 "real forward-port $v with no allow file" -- "$prev" "$b" "$M^2"
  want_rc 0 "real forward-port $v with its allow file" -- --version "$v" --allow-dir "$ROOT/scripts/test-forward-port-check.d" "$prev" "$b" "$M^2"
done

echo "test-forward-port-check: ok"
