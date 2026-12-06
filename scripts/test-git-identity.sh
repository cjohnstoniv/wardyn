#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# configure_git_identity (deploy/images/common/agent-run-lib.sh) with the system git: the run's author (the
# person) moves from GIT_AUTHOR_* into the start of git's XDG file, so a repository's own user.*, ~/.gitconfig's
# identity and an includeIf work identity in either file name the author, while GIT_COMMITTER_* stays in the env
# and a commit's committer still names the run. The broker rewrites already in ~/.gitconfig are kept, a boot
# pane's second call only drops the env, a link and the file's mode are kept, and a failed write keeps both the
# file and the env as they were. The macOS launcher's half is internal/vm/guestagent's TestAgentRunGitIdentity.
set -euo pipefail
cd "$(dirname "$0")/.."
LIB="$PWD/deploy/images/common/agent-run-lib.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail=0
ok() { echo "ok: $*"; }
# No git auto-maintenance: a detached gc could still be writing when the EXIT trap removes $tmp.
quiet=(GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto
    GIT_CONFIG_VALUE_1=0 GIT_CONFIG_KEY_2=gc.autoDetach GIT_CONFIG_VALUE_2=false)
bad() { echo "FAIL: $*"; fail=1; }

# run <home> <repo-setup> : configure the identity as a launcher does, then commit in a fresh repository
# after <repo-setup> runs in it, printing "author|committer|env-left".
run() {
    local home=$1 setup=$2 repo
    repo="$(mktemp -d "$tmp/repo.XXXXXX")"
    env -i PATH="$PATH" "${quiet[@]}" HOME="$home" GIT_CONFIG_NOSYSTEM=1 \
        GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
        GIT_COMMITTER_NAME=wardyn-agent:claude-code GIT_COMMITTER_EMAIL=run-1@agent.wardyn.local \
        bash -c 'set -euo pipefail; . "$1"; configure_git_identity; cd "$2"; git init -q; eval "$3"
            git commit -q --allow-empty -m t
            echo "$(git log -1 --format="%an <%ae>|%cn <%ce>")|${GIT_AUTHOR_NAME-}${GIT_AUTHOR_EMAIL-}"' \
        _ "$LIB" "$repo" "$setup"
}

home="$tmp/home"; mkdir -p "$home"
git config --file "$home/.gitconfig" url."http://wardyn-proxy:3128/wardyn/gh/o/r".insteadOf https://github.com/o/r
got="$(run "$home" :)"
[[ "$got" == "alice <alice@wardyn.local>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "no repository identity: the author is the person, the committer the run" || bad "default identity: $got"
[[ "$(git config --file "$home/.gitconfig" --get url.http://wardyn-proxy:3128/wardyn/gh/o/r.insteadOf)" == "https://github.com/o/r" ]] \
    && ok "the broker rewrite already in ~/.gitconfig is kept" || bad "the broker rewrite was lost"

got="$(run "$home" 'git config user.email dev@example.com')"
[[ "$got" == "alice <dev@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "a repository's own user.email is the author's email" || bad "local user.email: $got"

got="$(run "$home" 'git config user.name Dev; git config user.email dev@example.com')"
[[ "$got" == "Dev <dev@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "a repository's complete user.* is the author; the committer stays the run" || bad "local user.*: $got"

# A boot pane: prep already wrote the config; the tmux server's env still has the author.
got="$(run "$home" :)"
[[ "$got" == "alice <alice@wardyn.local>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" \
    && "$(git config --file "$home/.config/git/config" --get-all user.email)" == "alice@wardyn.local" ]] \
    && ok "a second call leaves one user.email and drops the env" || bad "second call: $got"

# A work identity an includeIf reads for some repositories wins over the run's; a repository's own user.* wins
# over both; the committer stays the run.
work="$tmp/work"; mkdir -p "$work/repos"
printf '[core]\n\teditor = vi\n[includeIf "gitdir:%s/"]\n\tpath = %s\n' "$work/repos" "$work/work.gitconfig" >"$work/.gitconfig"
printf '[user]\n\tname = Work\n\temail = work@example.com\n' >"$work/work.gitconfig"
wrun() { # <repo-setup>: run, in a repository under the includeIf's directory
    local repo; repo="$(mktemp -d "$work/repos/r.XXXXXX")"
    env -i PATH="$PATH" "${quiet[@]}" HOME="$work" GIT_CONFIG_NOSYSTEM=1 \
        GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
        GIT_COMMITTER_NAME=wardyn-agent:claude-code GIT_COMMITTER_EMAIL=run-1@agent.wardyn.local \
        bash -c 'set -euo pipefail; . "$1"; configure_git_identity; cd "$2"; git init -q; eval "$3"
            git commit -q --allow-empty -m t
            echo "$(git log -1 --format="%an <%ae>|%cn <%ce>")|${GIT_AUTHOR_NAME-}${GIT_AUTHOR_EMAIL-}"' \
        _ "$LIB" "$repo" "$1"
}
got="$(wrun :)"
[[ "$got" == "Work <work@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "an includeIf work identity is the author in its repositories" || bad "includeIf work identity: $got"
got="$(wrun 'git config user.email dev@example.com')"
[[ "$got" == "Work <dev@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "a repository's own user.email beats the work identity" || bad "includeIf plus local user.email: $got"
got="$(run "$work" :)"
[[ "$got" == "alice <alice@wardyn.local>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "outside the includeIf's directory the author is the person" || bad "outside includeIf: $got"

# A ~/.gitconfig with its own identity keeps it.
own="$tmp/own"; mkdir -p "$own"; printf '[user]\n\tname = Pat\n\temail = pat@example.com\n' >"$own/.gitconfig"
got="$(run "$own" :)"
[[ "$got" == "Pat <pat@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" ]] \
    && ok "~/.gitconfig's own identity is the author" || bad "own identity: $got"

# The same with the includeIf in git's XDG file beside an unrelated ~/.gitconfig.
xwork="$tmp/xwork"; mkdir -p "$xwork/repos" "$xwork/.config/git"
printf '[core]\n\teditor = vi\n' >"$xwork/.gitconfig"
printf '[includeIf "gitdir:%s/"]\n\tpath = %s\n' "$xwork/repos" "$work/work.gitconfig" >"$xwork/.config/git/config"
repo="$(mktemp -d "$xwork/repos/r.XXXXXX")"
got="$(env -i PATH="$PATH" "${quiet[@]}" HOME="$xwork" GIT_CONFIG_NOSYSTEM=1 \
    GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
    GIT_COMMITTER_NAME=wardyn-agent:claude-code GIT_COMMITTER_EMAIL=run-1@agent.wardyn.local \
    bash -c 'set -euo pipefail; . "$1"; configure_git_identity; cd "$2"; git init -q; git commit -q --allow-empty -m t
        git log -1 --format="%an <%ae>|%cn <%ce>"' _ "$LIB" "$repo")"
[[ "$got" == "Work <work@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>" ]] \
    && ok "an includeIf work identity in the XDG file beats the run's beside an unrelated ~/.gitconfig" \
    || bad "XDG includeIf beside ~/.gitconfig: $got"

# A ~/.gitconfig identity beside an XDG file keeps it; nothing is written.
gown="$tmp/gown"; mkdir -p "$gown/.config/git"; printf '[user]\n\tname = Pat\n\temail = pat@example.com\n' >"$gown/.gitconfig"
printf '[core]\n\teditor = vi\n' >"$gown/.config/git/config"
got="$(run "$gown" :)"
[[ "$got" == "Pat <pat@example.com>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" \
    && "$(cat "$gown/.config/git/config")" == "$(printf '[core]\n\teditor = vi')" ]] \
    && ok "~/.gitconfig's identity beside an XDG file is the author; the XDG file is untouched" || bad "~/.gitconfig identity beside XDG: $got"

# An XDG file that is a link to a 0600 file: the target gets the author first, keeps its mode, and stays linked.
lnk="$tmp/lnk"; mkdir -p "$lnk/.config/git" "$lnk/dot"; printf '[core]\n\teditor = vi\n' >"$lnk/dot/gitconfig"
chmod 600 "$lnk/dot/gitconfig"; ln -s "$lnk/dot/gitconfig" "$lnk/.config/git/config"
got="$(run "$lnk" :)"
[[ "$got" == "alice <alice@wardyn.local>|wardyn-agent:claude-code <run-1@agent.wardyn.local>|" && -L "$lnk/.config/git/config" \
    && "$(stat -c %a "$lnk/dot/gitconfig")" == 600 && "$(head -1 "$lnk/dot/gitconfig")" == "[user]" \
    && "$(tail -1 "$lnk/dot/gitconfig")" == "$(printf '\teditor = vi')" ]] \
    && ok "a linked XDG file: its target gets the author first and keeps its mode" || bad "linked XDG file: $got $(stat -c %a "$lnk/dot/gitconfig")"

# A failed rename (mv refuses): the XDG file keeps its content and mode, no temporary file is left, the env stays.
fail_home="$tmp/failhome"; mkdir -p "$fail_home/.config/git" "$tmp/shim"
printf '[core]\n\teditor = vi\n' >"$fail_home/.config/git/config"; chmod 640 "$fail_home/.config/git/config"
before="$(cat "$fail_home/.config/git/config")"
printf '#!/bin/sh\nexit 1\n' >"$tmp/shim/mv"; chmod +x "$tmp/shim/mv"
left="$(env -i PATH="$tmp/shim:$PATH" "${quiet[@]}" HOME="$fail_home" GIT_CONFIG_NOSYSTEM=1 GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
    bash -c 'set -euo pipefail; . "$1"; configure_git_identity; echo "${GIT_AUTHOR_NAME-}|${GIT_AUTHOR_EMAIL-}"' _ "$LIB")"
[[ "$left" == "alice|alice@wardyn.local" && "$(cat "$fail_home/.config/git/config")" == "$before" \
    && "$(stat -c %a "$fail_home/.config/git/config")" == 640 && -z "$(find "$fail_home/.config/git" -name '.wardyn-gitconfig.*')" ]] \
    && ok "a failed write keeps the XDG file, its mode and the author env" || bad "failed rename: $left"

# An XDG file that cannot be written (a directory): the env stays, so the person is still the author.
bad_home="$tmp/badhome"; mkdir -p "$bad_home/.config/git/config"
left="$(env -i PATH="$PATH" "${quiet[@]}" HOME="$bad_home" GIT_CONFIG_NOSYSTEM=1 GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
    bash -c 'set -euo pipefail; . "$1"; configure_git_identity; echo "${GIT_AUTHOR_NAME-}|${GIT_AUTHOR_EMAIL-}"' _ "$LIB")"
[[ "$left" == "alice|alice@wardyn.local" ]] && ok "a failed write keeps the author env" || bad "failed write: $left"

# Dispatch from before this change, or a hand-run container: no author env, nothing written.
none="$tmp/nohome"; mkdir -p "$none"
env -i PATH="$PATH" "${quiet[@]}" HOME="$none" GIT_CONFIG_NOSYSTEM=1 bash -c 'set -euo pipefail; . "$1"; configure_git_identity' _ "$LIB"
[[ ! -e "$none/.gitconfig" && ! -e "$none/.config" ]] && ok "no author env: no git config is written" || bad "no author env wrote a git config"

echo "git $(git --version | awk '{print $3}')"
echo "--- test-git-identity: $([[ $fail -eq 0 ]] && echo PASS || echo FAIL) ---"
exit "$fail"
