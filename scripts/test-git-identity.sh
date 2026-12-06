#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# configure_git_identity (deploy/images/common/agent-run-lib.sh) with the system git: the run's author (the
# person) moves from GIT_AUTHOR_* into git's global config, so a repository's own user.* names the author,
# while GIT_COMMITTER_* stays in the env and a commit's committer still names the run. The broker rewrites
# already in ~/.gitconfig are kept, a boot pane's second call only drops the env, and a failed write keeps
# the env as dispatch sent it. The macOS launcher's half is internal/vm/guestagent's TestAgentRunGitIdentity.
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
    && "$(git config --file "$home/.gitconfig" --get-all user.email)" == "alice@wardyn.local" ]] \
    && ok "a second call leaves one user.email and drops the env" || bad "second call: $got"

# A ~/.gitconfig that cannot be written: the env stays, so the person is still the author.
bad_home="$tmp/badhome"; mkdir -p "$bad_home/.gitconfig"
left="$(env -i PATH="$PATH" "${quiet[@]}" HOME="$bad_home" GIT_CONFIG_NOSYSTEM=1 GIT_AUTHOR_NAME=alice GIT_AUTHOR_EMAIL=alice@wardyn.local \
    bash -c 'set -euo pipefail; . "$1"; configure_git_identity; echo "${GIT_AUTHOR_NAME-}|${GIT_AUTHOR_EMAIL-}"' _ "$LIB")"
[[ "$left" == "alice|alice@wardyn.local" ]] && ok "a failed write keeps the author env" || bad "failed write: $left"

# Dispatch from before this change, or a hand-run container: no author env, nothing written.
none="$tmp/nohome"; mkdir -p "$none"
env -i PATH="$PATH" "${quiet[@]}" HOME="$none" GIT_CONFIG_NOSYSTEM=1 bash -c 'set -euo pipefail; . "$1"; configure_git_identity' _ "$LIB"
[[ ! -e "$none/.gitconfig" ]] && ok "no author env: ~/.gitconfig is not touched" || bad "no author env wrote ~/.gitconfig"

echo "git $(git --version | awk '{print $3}')"
echo "--- test-git-identity: $([[ $fail -eq 0 ]] && echo PASS || echo FAIL) ---"
exit "$fail"
