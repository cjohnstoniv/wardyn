#!/usr/bin/env sh
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# install.sh — install Wardyn on this machine.
#
#   curl -fsSL https://github.com/cjohnstoniv/wardyn/releases/download/v0.12.2/install.sh | sh
#
# That URL is a release asset covered by the signed SHA256SUMS. Curling this
# file from `main` also works, but nothing signs tip-of-main. README.md carries
# the same URL; RELEASING.md step 1b sweeps the version in both.
#
# Pulls the published images BY TAG and starts the containerized control plane.
# No clone, no toolchain — Docker is the only requirement (the one build is the
# optional Claude Code image offered at the very end, which you can decline). Read
# docs/VERIFY.md §6 before you decide to trust this: those images are
# cosign-verifiABLE, and this script runs no cosign — piping it to sh is a
# decision to trust the release origin for one command.
#
# Deploying to Kubernetes instead? That path needs no clone either:
#   helm install wardyn oci://ghcr.io/cjohnstoniv/charts/wardyn --version <ver>
#
# Building from source is a CONTRIBUTOR path, not an install path: see
# CONTRIBUTING.md.
#
# Env: WARDYN_VERSION (default: latest release), WARDYN_HOME (default ~/.<NS>),
#      WARDYN_PORT (default 8080), WARDYN_NS (default "wardyn" — the container-name
#      prefix; change it to run a second install alongside the first, and the
#      install root follows it so that second stack gets its own .env and keys).
#      WARDYN_BUILD_CLAUDE_IMAGE (yes|no — answers, without asking, the closing
#      question about building the Claude Code image; unset asks on the terminal
#      when there is one and otherwise skips it).
#
# ponytail: sh, not bash — this is the one script that runs on a machine we know
# nothing about, before anything of ours is installed.
set -eu

REPO=cjohnstoniv/wardyn
# The release job rewrites this one line (and only this line) with the tag the asset was published under,
# so install.sh downloaded from a release installs that release. A raw checkout keeps the placeholder.
RELEASE_VERSION="@WARDYN_VERSION@"

say() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }

# env_re KEY — the grep/sed pattern for the start of an uncommented KEY line, in every form compose reads:
# `KEY=`, `KEY =`, `KEY:`, indented, and after `export`. Every read and write of an .env key goes through it.
env_re() { printf '%s' "^[[:space:]]*\\(export[[:space:]][[:space:]]*\\)\\{0,1\\}$1[[:space:]]*[=:]"; }

# env_get KEY [FILE] — the last uncommented KEY= value in FILE (default .env),
# stripped of surrounding whitespace and ONE layer of matching quotes (the `\1`
# back-reference is what keeps `"x'` from being unquoted). A ` # comment` after the
# closing quote, or after an unquoted value, is dropped first, as compose drops it
# (a quoted value is NOT then searched for a comment again). Known limit: the quote
# match is greedy, so a quoted value whose own comment text contains a quote followed
# by ` #` is cut at the last such quote; backslash escapes inside double quotes are
# not decoded (the agent-image merge below leaves such a value alone). EVERY read of an
# existing install's .env routes through here, because `KEY="value"` is a shape
# docker compose accepts — it strips the quotes and the stack runs — so a reader
# that tests the RAW line calls a quoted key ABSENT. That is how the upgrade
# refused a perfectly good WARDYN_AGE_KEY with "has no … line", and how the
# admin-token predicate this replaced counted `""` as a credential.
env_get() {
  sed -n "s/$(env_re "$1")//p" "${2:-.env}" 2>/dev/null | tail -1 \
    | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//' \
          -e 't clr' -e ':clr' \
          -e '/^["'\'']/{' \
          -e   's/^\(["'\'']\)\(.*\)\1[[:space:]][[:space:]]*#.*$/\2/' \
          -e   't done' \
          -e   's/^\(["'\'']\)\(.*\)\1$/\2/' \
          -e   'b done' \
          -e '}' \
          -e 's/[[:space:]][[:space:]]*#.*$//' \
          -e ':done' \
          -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//'
}

# fetch URL [curl args…] — every network read this script makes. curl's default
# is to wait FOREVER, and a peer that completes the handshake and then answers
# nothing hangs `curl … | sh` with no output and no exit — indistinguishable
# from a machine that has stopped. One wrapper keeps every fetch in step.
fetch() { curl -fsSL --connect-timeout 10 --max-time 120 "$@"; }

# The namespace names the containers AND, by default, the install root. A second
# install under a different WARDYN_NS needs its own .env or it is not a second
# install at all: it shares the first one's age key, admin token and ports and
# merely redeploys it, which is exactly what the "install alongside it" remedy
# below used to do.
NS="${WARDYN_NS:-wardyn}"
HOME_DIR="${WARDYN_HOME:-}"
if [ -z "${HOME_DIR}" ]; then
  HOME_DIR="${HOME}/.${NS}"
  # Installs made before that default all live in ~/.wardyn whatever their NS.
  # Keep upgrading THAT one when its .env claims this very namespace: deriving a
  # fresh root beside it would mint a second age key and orphan every secret the
  # first one holds.
  if [ ! -f "${HOME_DIR}/.env" ] && \
     [ "$(env_get WARDYN_NS "${HOME}/.wardyn/.env")" = "${NS}" ]; then
    HOME_DIR="${HOME}/.wardyn"
  fi
fi
PORT="${WARDYN_PORT:-8080}"

# sha256_hex [FILE] — the hex digest of FILE, or of stdin with no argument.
# macOS ships `shasum`, not GNU coreutils' `sha256sum`, so BOTH hashing sites
# route through here: install_cli's SHA256SUMS check, which already knew that,
# and mint_admin_token, which did not — and so minted an EMPTY admin token on
# every mac, which compose then substitutes with its published demo token.
# T2 of scripts/test-install-sh-trust.sh runs this whole script on a MAC-SHAPED
# PATH (no `sha256sum` anywhere on it), so the fallback below is executed there,
# not merely read.
sha256_hex() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$@"
  else
    shasum -a 256 "$@"
  fi | awk '{print $1}'
}

# mint_age_key WHAT — one `AGE-SECRET-KEY-…` line minted by the wardynd image,
# or die. BOTH mints route through here: the secret-store key written to .env,
# and the INDEPENDENT key mint_admin_token hashes (the admin token is never
# derived from the store key). The mint is checked on its OWN line before
# anything consumes it: POSIX sh has no pipefail, so `set -e` cannot see a
# docker failure inside a pipeline, and the empty stdin such a failure leaves
# behind would be hashed into sha256("")[0:48] — a public constant — and
# installed as this box's admin credential.
mint_age_key() {
  minted=$(docker run --rm "${IMG}" -gen-age-key 2>/dev/null \
           | grep -E '^AGE-SECRET-KEY-' | head -1 || true)
  [ -n "$minted" ] || die "could not mint $1 from ${IMG}"
  printf '%s' "$minted"
}

# mint_admin_token — a 48-hex admin token. The non-empty guard lives HERE, not
# at each call site: `TOKEN=$(mint_admin_token)` is a plain assignment, so a
# `die` inside the substitution surfaces as a non-zero status that the caller's
# `set -e` acts on, and one guard cannot drift out of step with the other.
mint_admin_token() {
  # Checked here, not left to `set -e`: bash (unlike dash) clears errexit inside a
  # command substitution, so `curl … | bash` would otherwise carry on and hash an
  # empty key into sha256("")[0:48].
  mint_key=$(mint_age_key "an admin token") || return 1
  TOKEN=$(printf '%s' "$mint_key" | sha256_hex | cut -c1-48)
  [ -n "$TOKEN" ] || die "could not derive this install's admin token"
  printf '%s' "$TOKEN"
}

# pin_release — the release the wardynd pin in .env names, or nothing. Only a tag in the release grammar is a
# version; a custom tag (2026.01.01-local), a digest or a registry port is not.
pin_release() {
  pin=$(env_get WARDYN_WARDYND_IMAGE); pin=${pin%%@*}; pin=${pin##*:}
  if printf '%s' "${pin}" | grep -Eq '^v?[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$'; then printf '%s' "${pin#v}"; fi
}

# older_than A B — true when A is a strictly OLDER release than B: major.minor.patch numerically, then, on equal
# numbers, a final release is newer than any of its release candidates and rc.N is older than rc.M when N < M.
# Not `sort -V`: that is a GNU extension and this is the one script that runs on a machine we know nothing about.
# Anything else (not three dotted numbers, or a pre-release other than rc.N) is NOT called older — the refusal
# below skips rather than guess an ordering it cannot justify.
older_than() {
  awk -v a="${1#v}" -v b="${2#v}" '
    function core(v,  p) { p = index(v, "-"); return p ? substr(v, 1, p - 1) : v }
    function pre(v,  p) { p = index(v, "-"); if (!p) return -1; v = substr(v, p + 1); return v ~ /^rc\.[0-9]+$/ ? substr(v, 4) + 0 : -2 }
    BEGIN {
      if (split(core(a), x, ".") < 3 || split(core(b), y, ".") < 3) exit 1
      for (i = 1; i <= 3; i++) {
        if (x[i] + 0 < y[i] + 0) exit 0
        if (x[i] + 0 > y[i] + 0) exit 1
      }
      pa = pre(a); pb = pre(b)
      if (pa == -2 || pb == -2 || pa == -1) exit 1
      if (pb == -1) exit 0
      exit !(pa < pb)
    }'
}

command -v docker >/dev/null 2>&1 || die "docker is required — https://docs.docker.com/get-docker/"
docker info >/dev/null 2>&1 || die "the docker daemon is not reachable (is Docker running?)"
docker compose version >/dev/null 2>&1 || die "docker compose v2 is required (docker-compose v1 is not supported)"

# Resolve the version. The GitHub API needs no token for a public repo; if it is
# rate-limited or offline, say so rather than silently installing something else.
#
# NOT `releases/latest`: that endpoint EXCLUDES pre-releases, and a Wardyn
# release may be one — so it can skip the newest release or return HTTP 404 (this
# script used to die two lines below on every install). `releases?per_page=100`
# lists releases of any kind, newest-created first, which is not the same as
# highest-version first (a patch on an older line can be published after a newer
# line), so the highest version is picked here. Releases that are not marked
# pre-release win; only when none is among the fetched releases does it fall back
# to the highest pre-release, and the line printed below says which it was. Only
# the first 100 releases are scanned, so a stable release older than that is not seen. RELEASING.md says the same thing
# about `releases/latest/download/`.
#
# pick_release reads the releases JSON on stdin and prints "<tag> <count> <stable|prerelease>".
# Drafts are skipped. A tag that is not X.Y.Z[-suffix] is ignored. No jq: the API
# answers one key per line, and splitting on commas keeps a compact answer working.
pick_release() {
  tr ',' '\n' | awk '
    function gt(a, b,   x, y, i, n, m, sa, sb, pa, pb) {
      sub(/^v/, "", a); sub(/^v/, "", b)
      sa = ""; sb = ""
      if (index(a, "-")) { sa = substr(a, index(a, "-") + 1); a = substr(a, 1, index(a, "-") - 1) }
      if (index(b, "-")) { sb = substr(b, index(b, "-") + 1); b = substr(b, 1, index(b, "-") - 1) }
      split(a, x, "."); split(b, y, ".")
      for (i = 1; i <= 3; i++) {
        if (x[i] + 0 > y[i] + 0) return 1
        if (x[i] + 0 < y[i] + 0) return 0
      }
      if (sa == sb) return 0
      if (sa == "") return 1
      if (sb == "") return 0
      n = split(sa, pa, "."); m = split(sb, pb, ".")
      for (i = 1; i <= n && i <= m; i++) {
        if (pa[i] ~ /^[0-9]+$/ && pb[i] ~ /^[0-9]+$/) {
          if (pa[i] + 0 > pb[i] + 0) return 1
          if (pa[i] + 0 < pb[i] + 0) return 0
        } else if (pa[i] != pb[i]) return (pa[i] > pb[i]) ? 1 : 0
      }
      return (n > m) ? 1 : 0
    }
    function flush() {
      if (tag != "" && !draft && tag ~ /^v?[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]*)?$/) {
        an++; if (best_all == "" || gt(tag, best_all)) best_all = tag
        if (!pre) { sn++; if (best_s == "" || gt(tag, best_s)) best_s = tag }
      }
      tag = ""; draft = 0; pre = 0
    }
    /^[ \t{\[]*"tag_name": *"/ { flush(); t = $0; sub(/^[^:]*: *"/, "", t); sub(/".*/, "", t); tag = t; next }
    /^[ \t{\[]*"draft": *true/ { draft = 1; next }
    /^[ \t{\[]*"prerelease": *true/ { pre = 1; next }
    END {
      flush()
      if (sn > 0) print best_s, sn, "stable"
      else if (an > 0) print best_all, an, "prerelease"
    }'
}

VERSION="${WARDYN_VERSION:-}"
# A stamped asset installs its own release; WARDYN_VERSION still overrides it.
case "$RELEASE_VERSION" in @*) ;; *) [ -n "$VERSION" ] || VERSION="$RELEASE_VERSION" ;; esac
if [ -z "$VERSION" ]; then
  say "Resolving the latest release"
  PICK=$(fetch "https://api.github.com/repos/${REPO}/releases?per_page=100" 2>/dev/null | pick_release)
  VERSION=${PICK%% *}
  [ -n "$VERSION" ] || die "could not resolve the latest release — set WARDYN_VERSION=vX.Y.Z"
  PICK_REST=${PICK#* }
  say "Installing ${VERSION} (newest of ${PICK_REST%% *} ${PICK_REST#* } releases)"
fi
case "$VERSION" in v*) ;; *) VERSION="v$VERSION" ;; esac
# A release TAG — never anything that can act as a URL path. VERSION is
# interpolated into its fetch URLs (the compose file on raw.githubusercontent,
# the CLI asset and the SHA256SUMS it is checked against, and the optional image
# build's source archive, all on github.com) and into
# every image ref below. curl resolves `..` segments BEFORE it dials (RFC 3986
# s5.2.4), so `WARDYN_VERSION=v/../../../attacker/evil/main` walks out of
# ${REPO} and re-points those downloads at an arbitrary owner — SHA256SUMS
# included, which is exactly why install_cli's same-origin checksum gate cannot
# catch it: it would compare the attacker's binary against the attacker's own
# digest. Allow exactly what a git tag needs and refuse the rest.
case "$VERSION" in
  *[!A-Za-z0-9._+-]*|*..*)
    die "WARDYN_VERSION must be a release tag (letters, digits and . _ + -), not '${VERSION}' — it is used as a URL path segment and a container image tag." ;;
esac
SEMVER="${VERSION#v}"
# The wardynd image is named four times — two mints, the fresh .env, the upgrade
# rewrite — and a version-pin that disagreed with itself across them is exactly
# the class of bug the upgrade path already shipped once. Name it once.
IMG="ghcr.io/${REPO%/*}/wardynd:${SEMVER}"
# The agent images this release publishes, as `<catalog name>:<image name>` —
# the fresh .env seeds the map below from these, and the upgrade merges into
# whatever map the box already has, row by row.
# claude-code names agent-base, which ships no coding agent: Wardyn publishes no
# Claude Code image (deploy/images/THIRD-PARTY-TERMS.md). Setup reports that pin as
# unable to sign in until one is built; offer_claude_image at the end of this script
# offers to build it here, and docs/operations/build-images.md "Claude sign-in image"
# is the same build by hand.
AGENT_IMAGE_ROWS="claude-code:agent-base codex-cli:agent-codex-cli aws-sso:agent-aws-sso"
# The JSON object the fresh .env carries, built from those rows so the two cannot drift apart.
AGENT_IMAGES_JSON=""
for row in ${AGENT_IMAGE_ROWS}; do
  AGENT_IMAGES_JSON="${AGENT_IMAGES_JSON:+${AGENT_IMAGES_JSON},}\"${row%%:*}\":\"ghcr.io/${REPO%/*}/${row#*:}:${SEMVER}\""
done
# The tag a local build of that image gets, the one `make agent-images-core` uses.
# A pin on a ref outside ghcr.io/<owner>/ is left alone by the upgrade merge below,
# so this pin survives every re-run of the installer.
CLAUDE_LOCAL_IMAGE="wardyn/agent-claude-code:local"
say "Installing Wardyn ${VERSION} into ${HOME_DIR}"

# Container names are ${WARDYN_NS:-wardyn}-*, so a stack already running from a
# clone owns them. Surface that as a sentence instead of a daemon conflict error
# fifty lines into a compose transcript.
# Only when this is a FRESH install, though. On an upgrade — "re-run this
# installer at the new version", the procedure the closing banner prints — the
# containers `docker ps -a` reports are OUR OWN, so this fired on every box that
# had ever run the installer and made the documented upgrade exit 1 with a
# message about somebody else's stack.
#
# The remedy below is written to be PASTED: a `VAR=x curl … | sh` prefix applies
# to `curl`, never to the piped `sh` (/bin/sh is dash on most Linux), so the
# form this used to print re-ran the installer with a default environment and
# reproduced the identical error.
if [ ! -f "${HOME_DIR}/.env" ] && docker ps -a --format '{{.Names}}' 2>/dev/null | grep -qx "${NS}-api"; then
  die "a Wardyn stack named '${NS}' already exists on this Docker daemon.
  Stop it first (cd ${HOME_DIR} && docker compose down), or install alongside it
  under a different name and free ports:
      curl -fsSL <this-url> | WARDYN_NS=wardyn2 WARDYN_PORT=8090 WARDYN_PG_PORT=5433 \\
        WARDYN_REGISTRY_PORT=5011 WARDYN_SSH_PORT=2223 WARDYN_UI_SANDBOX_PORT=8091 sh
  That second stack gets its own install root, ${HOME}/.wardyn2, and its own keys."
fi

mkdir -p "$HOME_DIR"
cd "$HOME_DIR"

# One run at a time in one install root. A run first leaves a file named after its process, then looks for others,
# so of two that start together neither can miss the other. macOS has no flock(1). A run that was killed leaves its
# file behind: it counts only while that process exists and still has the program name written in the file.
run_name() { ps -p "$1" -o comm= 2>/dev/null || true; }
RUN_FILE=".install-run.$$"
run_name "$$" > "${RUN_FILE}" || die "could not write in ${HOME_DIR}"
trap 'rm -f "${RUN_FILE}"' EXIT
for other in .install-run.*; do
  pid=${other#.install-run.}
  [ "${pid}" != "$$" ] || continue
  was=$(cat "${other}" 2>/dev/null) || was=""
  now=$(run_name "${pid}")
  if { [ -n "${now}" ] || kill -0 "${pid}" 2>/dev/null; } \
     && { [ -z "${was}" ] || [ -z "${now}" ] || [ "${was}" = "${now}" ]; }; then
    die "another run of this installer (process ${pid}) is working in ${HOME_DIR}. Let it finish, then run this again."
  fi
  rm -f "${other}"
done

# REFUSALS COME FIRST — before the compose file is overwritten at the new tag
# and before .env is touched — so a refusal leaves the box exactly as it was
# found. This one used to run AFTER both rewrites, which left a stopped upgrade
# pinning a version it had just been told it cannot start.
#
# An .env with no store key cannot decrypt one secret this box has already
# written, and compose would start wardynd against an empty WARDYN_AGE_KEY.
# Minting a fresh key here would be WORSE than stopping — it would silently
# orphan every existing secret behind a key that never encrypted them — so this
# is the one upgrade condition the installer refuses instead of fixing.
if [ -f .env ]; then
  case "$(env_get WARDYN_AGE_KEY)" in
    AGE-SECRET-KEY-*) ;;
    *) die "${HOME_DIR}/.env has no WARDYN_AGE_KEY=AGE-SECRET-KEY-… line.
  Minting a new one here would orphan every secret already stored on this box.
  Restore that line from your backup, or move ${HOME_DIR}/.env aside to start
  over (every stored secret then becomes unrecoverable)." ;;
  esac

  # An .env here means this is an UPGRADE, and the closing banner's whole
  # instruction for one is "re-run this installer at the new version". True, and
  # it omits the part that cannot be undone: migrations are forward-only
  # (internal/db applies anything new on boot; there are no `down` migrations),
  # so the Postgres dump is the only rollback this box has and it has to be
  # taken BEFORE the restart. Say it here, where it is still actionable, rather
  # than only in a doc the operator reached this script instead of reading.
  # The trailing `[0-9]` is what stops the greedy `[0-9.]*` from swallowing the
  # sentence-ending period of "…for Wardyn v0.6.5. Safe to edit." and reporting
  # this box as running "0.6.5." An `-rc.N` suffix is kept, so a release candidate is ordered against a final.
  INSTALLED=$(sed -n '1s/^# Generated by install\.sh for Wardyn v\{0,1\}\([0-9][0-9.]*[0-9]\(-rc\.[0-9][0-9]*\)\{0,1\}\).*/\1/p' .env)
  # The header is a comment the file itself calls "Safe to edit", so it can be gone. The wardynd image pin is
  # what the stack actually runs; its tag stands in for the header, and an unreadable one is still just skipped.
  # So does a pin the last run kept on another registry and noted there, for as long as it is still that one.
  kept=$(sed -n '1s/^# Generated by .*, wardynd kept at \([^ ]*\)\. Safe to edit\.$/\1/p' .env)
  if [ -z "${INSTALLED}" ] || [ -n "${kept}" ]; then
    pin=$(pin_release)
    if [ -z "${INSTALLED}" ] || [ "${pin}" = "${kept}" ]; then INSTALLED=${pin}; fi
  fi
  say "Upgrading the install already in ${HOME_DIR}${INSTALLED:+ (${INSTALLED})} — if you have not taken a dump, Ctrl-C and take one:"
  say "  docker exec ${NS}-postgres pg_dump -U wardyn wardyn > wardyn-\$(date +%F).sql"
  say "  Full procedure: https://github.com/${REPO}/blob/${VERSION}/docs/OPERATIONS.md#upgrading-a-one-line-install"

  # …and the same forward-only rule is why moving BACKWARDS is refused rather
  # than warned about. This branch is about to rewrite the image pins in place,
  # which is what would leave an OLDER wardynd booting against a database a
  # newer one has already migrated — unsupported, with no `down` migration to
  # walk it back. Until now nothing stopped it, at the one moment it could be.
  # Refused with the rest of the refusals, before the first write.
  if [ -n "${INSTALLED}" ] && older_than "${SEMVER}" "${INSTALLED}"; then
    die "${HOME_DIR} is running ${INSTALLED} and this installer is ${SEMVER} — that is a DOWNGRADE.
  Migrations are forward-only: there are no \`down\` migrations, so an older wardynd against a
  database a newer one has already migrated is unsupported and nothing can walk it back.
  Re-run at ${INSTALLED} or newer (WARDYN_VERSION=vX.Y.Z), or restore your pg_dump into a
  FRESH install root (WARDYN_HOME=~/.wardyn-${SEMVER}).
  https://github.com/${REPO}/blob/${VERSION}/docs/OPERATIONS.md#upgrading-a-one-line-install"
  fi
fi

# An upgrade rewrites the compose file and the .env pins BEFORE `docker compose pull` has shown the new
# images can be had. Keep the old pair, and until that pull has succeeded put them back on ANY exit, instead
# of leaving .env claiming a release the box is not running. A copy is removed only once it is not needed.
PREV_ENV=""; PREV_COMPOSE=""; COMPOSE_ABSENT=""; KEEP_PREV=""; NEW_DIR=""; REPLACING=""
# put_back renames each saved copy over the file it was made from (the copy is in the same directory, so the
# rename cannot leave a half-written file); a copy that could not be put back stays, and is named.
put_back() {
  msg=""; kept=""
  if [ -n "${PREV_ENV}" ]; then
    if mv -f "${PREV_ENV}" .env; then PREV_ENV=""; msg="${msg} ${HOME_DIR}/.env is back as it was."; else kept="${kept} ${PWD}/${PREV_ENV}"; fi
  fi
  if [ -n "${PREV_COMPOSE}" ]; then
    if mv -f "${PREV_COMPOSE}" docker-compose.yaml; then PREV_COMPOSE=""; msg="${msg} docker-compose.yaml is back as it was."; else kept="${kept} ${PWD}/${PREV_COMPOSE}"; fi
  elif [ -n "${COMPOSE_ABSENT}" ]; then
    if rm -f docker-compose.yaml; then msg="${msg} Removed the docker-compose.yaml this run fetched (there was none before)."; else kept="${kept} (could not remove the fetched ${PWD}/docker-compose.yaml)"; fi
  fi
  if [ -n "${kept}" ]; then
    KEEP_PREV=1
    msg="${msg} Could NOT put everything back; what is left:${kept}. Restore from those before anything else."
  fi
  [ -z "${msg}" ] || printf '      %s\n' "${msg}" >&2
}
on_exit() {
  [ -z "${REPLACING}" ] || put_back
  [ -z "${NEW_DIR}" ] || rm -rf "${NEW_DIR}"
  [ -n "${KEEP_PREV}" ] || rm -f "${PREV_ENV}" "${PREV_COMPOSE}"
  rm -f "${RUN_FILE}"
}
trap on_exit EXIT
trap 'exit 130' INT; trap 'exit 143' TERM; trap 'exit 129' HUP  # dash runs no EXIT trap on a signal
if [ -f .env ]; then
  PREV_ENV=$(mktemp .env.prev.XXXXXX) || die "could not keep a copy of ${HOME_DIR}/.env"
  cp -p .env "${PREV_ENV}" || die "could not keep a copy of ${HOME_DIR}/.env"
  if [ -f docker-compose.yaml ]; then
    PREV_COMPOSE=$(mktemp docker-compose.prev.XXXXXX) || die "could not keep a copy of ${HOME_DIR}/docker-compose.yaml"
    cp -p docker-compose.yaml "${PREV_COMPOSE}" || die "could not keep a copy of ${HOME_DIR}/docker-compose.yaml"
  else
    COMPOSE_ABSENT=1
  fi
fi

# The compose file comes from the tag itself, so this works the moment a release
# exists — no dependency on a release asset having been uploaded. It is fetched beside the live one and
# renamed over it only when complete.
say "Fetching the compose definition"
NEW_DIR=$(mktemp -d .new.XXXXXX) || die "could not create a temporary directory in ${HOME_DIR}"
fetch "https://raw.githubusercontent.com/${REPO}/${VERSION}/deploy/compose/docker-compose.yaml" \
  -o "${NEW_DIR}/docker-compose.yaml" || die "could not fetch the compose file for ${VERSION}"
REPLACING=1
mv -f "${NEW_DIR}/docker-compose.yaml" docker-compose.yaml || die "could not replace ${HOME_DIR}/docker-compose.yaml"

# .env holds WARDYN_AGE_KEY — the master key for every secret on this box — and
# the admin token. Born 0600, rather than chmod'd 0600 a moment after it is
# written: on a shared host that window is enough to read both. OLD_UMASK is
# restored below so install_cli's PATH directories keep their normal modes.
#
# There is no `chmod 600 .env` any more, on either branch: under `umask 077`
# both were dead code that could only ever re-assert the mode the file already
# had. An .env some older install created 0644 is not left behind by dropping
# them — the upgrade branch rewrites the file through a new mktemp file + `mv`
# (env_rewrite), and that file is born 0600 under this same umask. T4 of
# scripts/test-install-sh-trust.sh runs under `umask 022` with a RECORD-ONLY
# chmod stub and asserts the final mode is 600, so a chmod could not be what
# produced it.
OLD_UMASK=$(umask)
umask 077
if [ ! -f .env ]; then
  say "Minting this install's secret-store key"
  # Same mechanism the repo's own installers use. The key never leaves this box.
  KEY=$(mint_age_key "an age key")
  TOKEN=$(mint_admin_token)

  cat > .env <<EOF
# Generated by install.sh for Wardyn ${VERSION}. Safe to edit.
WARDYN_AGE_KEY=${KEY}
WARDYN_ADMIN_TOKEN=${TOKEN}
WARDYN_UP_PORT=${PORT}
WARDYN_NS=${NS}
WARDYN_PG_PORT=${WARDYN_PG_PORT:-5432}
WARDYN_REGISTRY_PORT=${WARDYN_REGISTRY_PORT:-5010}
WARDYN_SSH_PORT=${WARDYN_SSH_PORT:-2222}
WARDYN_UI_SANDBOX_PORT=${WARDYN_UI_SANDBOX_PORT:-8081}
# The PORT vars above only publish the host port. The LISTEN vars below are what
# actually start a listener — empty means off, and the host key is not even
# generated. Setting one without the other gives a published port that refuses
# every connection, which is what this installer shipped in 0.6.3.
WARDYN_SSH_LISTEN=:2222
WARDYN_SSH_ADVERTISE=127.0.0.1:${WARDYN_SSH_PORT:-2222}
# The UI-sandbox relay stays OFF by default: WARDYN_AGENT_IMAGES below does
# not register agent-vscode or agent-novnc (opt-in only, not part of the
# installer's default catalog), so the listener would have nothing to serve
# until you add one yourself. See docs/UI-SANDBOXES.md.
# WARDYN_UI_SANDBOX_LISTEN=:8081
# Published images — this install pulls, it never builds.
WARDYN_WARDYND_IMAGE=${IMG}
WARDYN_PROXY_IMAGE=ghcr.io/${REPO%/*}/wardyn-proxy:${SEMVER}
WARDYN_AGENT_IMAGES={${AGENT_IMAGES_JSON}}
EOF
else
  # UPGRADE PATH. This used to be the whole story — "reusing the existing .env" —
  # and that was a trap. Re-running the installer at a NEW tag overwrites
  # docker-compose.yaml (above) at that tag, while this branch skipped the
  # entire .env write INCLUDING THE IMAGE PINS. The box then ran the new
  # topology against the OLD release's images and was told "Wardyn is running".
  # WARDYN_VERSION did not help: the pins are inside the same guard.
  #
  # Rewrite exactly the version-derived lines and leave everything else — the
  # age key, the admin token, the ports, any hand edits — untouched.
  say "Upgrading the existing ${HOME_DIR}/.env to ${VERSION}"
  # env_rewrite AWK-ARGS… — awk .env into a new file beside it, then rename that
  # over .env. Never a fixed name like .env.tmp: `>` keeps a leftover file's
  # 0644 mode and follows a planted symlink, and the rename then made that the
  # .env. mktemp creates a file that did not exist, 0600 under the umask above.
  # $v reaches awk as ENVIRON["ENV_VALUE"], never as an argument: `ps` shows every local user the arguments.
  v=""
  env_rewrite() {
    envtmp=$(mktemp .env.XXXXXX) || die "could not create a temporary file in ${HOME_DIR}"
    ENV_VALUE="$v" awk "$@" .env > "${envtmp}" || { rm -f "${envtmp}"; die "could not rewrite ${HOME_DIR}/.env"; }
    mv "${envtmp}" .env
  }
  env_has() { grep -q "$(env_re "$1")" .env; }
  env_set() { # KEY VALUE — replace an uncommented KEY line (one after `export` keeps it), or append.
    k=$1; v=$2
    if env_has "$k"; then
      # shellcheck disable=SC2016 # awk reads $0 and k; the shell must not expand them
      env_rewrite -v k="$k" '
        { rest = $0; sub(/^[ \t]*/, "", rest); pre = sub(/^export[ \t]+/, "", rest) ? "export " : "" }
        index(rest, k) == 1 && substr(rest, length(k) + 1) ~ /^[ \t]*[=:]/ { print pre k "=" ENVIRON["ENV_VALUE"]; next }
        { print }'
    else
      printf '%s=%s\n' "$k" "$v" >> .env
    fi
  }
  # The header names a version too; leaving it stale makes the file lie about
  # what it pins. A wardynd pin bump_pin is about to keep at an older release is noted there: the next run must not
  # take this release for the one the database has seen.
  kept=""
  case "$(env_get WARDYN_WARDYND_IMAGE)" in ''|"ghcr.io/${REPO%/*}/"*) ;; *) kept=$(pin_release) ;; esac
  if ! older_than "${kept}" "${SEMVER}" || older_than "${kept}" "${INSTALLED}"; then kept=""; fi
  env_rewrite -v v="${VERSION}${kept:+, wardynd kept at ${kept}}" 'NR==1 && /^# Generated by install.sh for Wardyn / {print "# Generated by install.sh for Wardyn " v ". Safe to edit."; next} {print}'
  # A pin on another registry (a mirror) is kept, as the agent image rows below are.
  bump_pin() { # KEY IMAGE
    pin=$(env_get "$1")
    case "${pin}" in
      ''|"ghcr.io/${REPO%/*}/"*) env_set "$1" "$2" ;;
      *) say "Kept $1=${pin} — it is not a ghcr.io/${REPO%/*} image. Mirror ${2} and set its tag in ${HOME_DIR}/.env to run ${VERSION}" ;;
    esac
  }
  bump_pin WARDYN_WARDYND_IMAGE "${IMG}"
  bump_pin WARDYN_PROXY_IMAGE "ghcr.io/${REPO%/*}/wardyn-proxy:${SEMVER}"
  # WARDYN_AGENT_IMAGES is MERGED, not replaced. docs/UI-SANDBOXES.md tells
  # operators to add their own images to this same map, and rewriting the line
  # wholesale deleted every one of them on the next upgrade — silently, under
  # the comment above promising that hand edits survive. Only rows still
  # pointing at ghcr.io/<owner>/ are bumped, so an operator who REPOINTED a
  # known name at their own registry keeps that too; a published row the file
  # never had (0.6.x seeded no claude-code) is added.
  # A value that is not a JSON object is left exactly as the operator wrote it: there is no map to merge
  # into, and replacing it would delete whatever it said. Only an absent or empty value starts from {}.
  images=$(env_get WARDYN_AGENT_IMAGES)
  images_why="is not a JSON object"
  case "${images}" in
    *\\*) images_why="holds backslash escapes (a double-quoted value) that this installer does not decode"; images_ok="" ;;
    *)
      case "$(printf '%s' "${images}" | tr -d '[:space:]')" in
        '{'*'}') images_ok=1 ;;
        '') images='{}'; images_ok=1 ;;
        *) images_ok="" ;;
      esac ;;
  esac
  if [ -n "${images_ok}" ]; then
    for row in ${AGENT_IMAGE_ROWS}; do
      name=${row%%:*}; img="ghcr.io/${REPO%/*}/${row#*:}:${SEMVER}"
      if printf '%s' "${images}" | grep -q "\"${name}\"[[:space:]]*:[[:space:]]*\"ghcr\.io/${REPO%/*}/"; then
        images=$(printf '%s' "${images}" \
          | sed "s|\"${name}\"[[:space:]]*:[[:space:]]*\"ghcr\.io/${REPO%/*}/[^\"]*\"|\"${name}\":\"${img}\"|")
      elif ! printf '%s' "${images}" | grep -q "\"${name}\"[[:space:]]*:"; then
        images=$(printf '%s' "${images}" | sed "s|^{[[:space:]]*|{\"${name}\":\"${img}\",|")
      fi
    done
    # …which leaves `{"a":"b",}` when the map started out empty.
    env_set WARDYN_AGENT_IMAGES "$(printf '%s' "${images}" | sed 's|,[[:space:]]*}$|}|')"
  else
    say "WARDYN_AGENT_IMAGES in ${HOME_DIR}/.env ${images_why}, so it was left as it is — update its agent image rows to ${SEMVER} by hand"
  fi
  # WARDYN_PORT is read ONCE, on the FRESH branch, where it seeds WARDYN_UP_PORT.
  # This branch deliberately rewrites only the version-derived lines, so the
  # published port keeps coming from .env — which means an operator who set
  # WARDYN_PORT on an upgrade had it discarded with nothing said, while the
  # closing banner (which reads .env) announced a DIFFERENT number than the one
  # they had just asked for. Moving it here is not the fix: the port is also
  # baked into WARDYN_SSH_ADVERTISE-style values and into whatever the operator
  # has bookmarked or reverse-proxied, and re-publishing a live install on a new
  # port as a side effect of an upgrade is a bigger surprise than being told no.
  # So: say no, out loud, and name the two-step remedy.
  stored_port=$(env_get WARDYN_UP_PORT); stored_port="${stored_port:-8080}"
  if [ -n "${WARDYN_PORT:-}" ] && [ "${WARDYN_PORT}" != "${stored_port}" ]; then
    say "WARDYN_PORT=${WARDYN_PORT} was ignored — this install already publishes ${stored_port}"
    echo "                To move it: set WARDYN_UP_PORT=${WARDYN_PORT} in ${HOME_DIR}/.env, then"
    echo "                cd ${HOME_DIR} && docker compose up -d   (the container is re-created)"
  fi
  # Listeners are additive: an install from before they existed has neither, and
  # without them the published ports stay inert.
  # A commented-out line is an operator turning the gateway off, not an install that predates it.
  env_has WARDYN_SSH_LISTEN || grep -qE '^[#[:space:]]*(export[[:space:]]+)?WARDYN_SSH_LISTEN[[:space:]]*[=:]' .env || printf 'WARDYN_SSH_LISTEN=:2222\n' >> .env
  # …and from the port THIS INSTALL publishes: compose reads WARDYN_SSH_PORT
  # from the same .env, so backfilling the advertise from the process
  # environment told the console and /healthz a port nothing forwards.
  ssh_port=$(env_get WARDYN_SSH_PORT)
  env_has WARDYN_SSH_ADVERTISE || printf 'WARDYN_SSH_ADVERTISE=127.0.0.1:%s\n' "${ssh_port:-${WARDYN_SSH_PORT:-2222}}" >> .env
  # An install that landed an EMPTY admin token — 0.6.x on a host with no
  # sha256sum, or a docker run that failed mid-pipeline — carried it forward
  # through every later upgrade in silence, and the compose file substitutes its
  # PUBLISHED demo token for an empty value. Re-mint, and say so: this is the
  # credential the closing banner tells the operator to go and read.
  #
  # Read the VALUE, rather than asking `grep -qE '^WARDYN_ADMIN_TOKEN=.'` whether
  # SOME character follows the `=`: that predicate is satisfied by `=""`, by
  # `=''`, by a single space, and by both placeholders an operator is most likely
  # to have copied in — compose's published `demo-admin-token` and a `change-me`
  # — so each of those was carried forward as though it were a credential.
  case "$(env_get WARDYN_ADMIN_TOKEN)" in
    ''|demo-admin-token|change-me)
      say "The existing WARDYN_ADMIN_TOKEN is empty or a placeholder — minting a new one"
      TOKEN=$(mint_admin_token)
      env_set WARDYN_ADMIN_TOKEN "${TOKEN}"
      ;;
  esac
fi
umask "${OLD_UMASK}"

# From here on the banner describes THE INSTALL THAT NOW EXISTS, not the
# variables this invocation happened to carry. The upgrade branch leaves the
# ports in .env untouched by design, so echoing ${WARDYN_PORT:-8080} ended every
# upgrade re-run by sending the operator to a port nothing listens on. Both
# branches route through the same read: on a fresh install .env holds the values
# just written, so there is one code path and nothing to keep in step.
PORT=$(env_get WARDYN_UP_PORT); PORT="${PORT:-${WARDYN_PORT:-8080}}"
SSH_PORT=$(env_get WARDYN_SSH_PORT); SSH_PORT="${SSH_PORT:-${WARDYN_SSH_PORT:-2222}}"
# …and the LISTENER, read the same way. This installer turns the SSH gateway on
# while the daemon's own default is off (docs/ENV.md's WARDYN_SSH_LISTEN row
# records both), so the banner below discloses it — but only if it is actually
# on: an upgrade over an .env whose operator deliberately blanked the line does
# NOT get it back (the backfill appends only when the key is absent), and
# announcing a listener that is off would be the same lie in the other
# direction.
SSH_LISTEN=$(env_get WARDYN_SSH_LISTEN)

say "Pulling images (by tag — this script verifies no signature)"
if ! { docker compose pull --quiet 2>/dev/null || docker compose pull; }; then
  # Nothing has been started, so on_exit puts the old files back.
  die "could not pull the images for ${VERSION}."
fi
REPLACING=""
# `docker compose pull` resolves only the three default-profile services. The
# proxy sidecar (WARDYN_PROXY_IMAGE) and the three agent images the .env above
# registers are pulled by wardynd ITSELF, at the first run — long after this
# transcript has scrolled past — so the line above covers three of the seven
# images this release publishes. docs/VERIFY.md §6 says so; nothing said it HERE,
# where an operator counting what arrived is standing.
echo "                (the control plane: wardynd, postgres, registry. The proxy and the three"
echo "                 agent images are pulled by wardynd at your first run, by the same release"
echo "                 tag. Nothing here checks a signature; the cosign steps are docs/VERIFY.md section 6.)"

# The database password. The compose file's default is published, and a data volume keeps the password it was
# created with, whatever .env says. So the running database is changed first, over the image's trusted loopback,
# and .env records the value only then. The value waits in PG_PENDING until .env has it, so a run that stops
# anywhere in between is finished by the next one, with the same value.
unset WARDYN_PG_PASSWORD  # compose would take it over the value in .env
PG_PENDING=.env.pg-password
if [ -n "$(env_get WARDYN_PG_PASSWORD)" ]; then
  rm -f "${PG_PENDING}"
# A release before this one has no such variable in its compose file, and must keep the default.
elif grep -q WARDYN_PG_PASSWORD docker-compose.yaml; then
  say "Setting this install's database password"
  PG_PASS=$(cat "${PG_PENDING}" 2>/dev/null) || PG_PASS=""
  # Only a value this script wrote goes into the SQL below.
  if ! printf '%s' "${PG_PASS}" | grep -qxE '[0-9a-f]{48}' || [ "${#PG_PASS}" -ne 48 ]; then
    PG_PASS=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
  fi
  pg_set=""
  # NEW_DIR is 0700. Both files get their whole content there, and a rename puts each one in place.
  if [ "${#PG_PASS}" -eq 48 ] && ( umask 077; printf '%s\n' "${PG_PASS}" > "${NEW_DIR}/pg" ) \
     && cp -p .env "${NEW_DIR}/env" && printf 'WARDYN_PG_PASSWORD=%s\n' "${PG_PASS}" >> "${NEW_DIR}/env" \
     && mv -f "${NEW_DIR}/pg" "${PG_PENDING}" \
     && docker compose up -d --no-build postgres; then
    tries=0
    while [ -z "${pg_set}" ] && [ "${tries}" -lt 60 ]; do
      # -h: a first start runs a setup server that answers only on the socket and is about to stop.
      if printf "ALTER ROLE wardyn PASSWORD '%s';\n" "${PG_PASS}" \
         | docker compose exec -T postgres psql -qw -h 127.0.0.1 -U wardyn -d wardyn -v ON_ERROR_STOP=1 >/dev/null 2>&1; then pg_set=1
      else tries=$((tries + 1)); sleep 1; fi
    done
  fi
  if [ -z "${pg_set}" ]; then say "Could not set it — the database keeps the password it has. Re-run this installer to try again"
  elif mv -f "${NEW_DIR}/env" .env; then rm -f "${PG_PENDING}"
  else die "the database has its new password but ${HOME_DIR}/.env could not be written. Fix that and re-run this installer: it finishes the change."; fi
fi

# --no-build is the guarantee: the compose file carries build stanzas for
# contributors, and this install must never trigger one.
#
# --wait is what makes the closing "Wardyn is running" an OBSERVATION instead of
# an assertion. wardynd carries `restart: unless-stopped` and a healthcheck, so a
# daemon that boots and immediately exits — a bad WARDYN_AGE_KEY, a failed
# migration, a port already bound — leaves `up -d` exiting 0 while the container
# crash-loops behind it, and this installer then printed a URL nothing answers.
# The contributor path (scripts/up.sh) has polled health and died with logs for
# releases; the one-line install, which is the path a first-time operator takes,
# had no probe at all.
#
# The daemon-side healthcheck, not a host-side curl: on Docker Desktop + WSL2 NAT
# the published port is reachable from the Windows browser and NOT from this
# shell (scripts/up.sh warns about exactly that), so a host poll would fail an
# install that is perfectly healthy.
#
# Probed, not assumed: --wait landed in Compose v2.1.1 and the only floor this
# script enforces is "v2". On an older v2 the flag is unknown and the run is
# unchanged from before this probe existed — no readiness proof at all. The
# closing banner still reads "Wardyn is running" there, so it carries a note
# saying nothing observed that; see the COMPOSE_WAIT check beside it below.
say "Starting"
# An `if` CONDITION, not `cmd && VAR=x`: under `set -e` a failing AND-OR list is
# still the statement's own exit status, so the probe would abort the install on
# any docker hiccup instead of falling back.
COMPOSE_WAIT=""
if docker compose up --help 2>/dev/null | grep -q -- '--wait'; then COMPOSE_WAIT="--wait"; fi
if ! docker compose up -d --no-build ${COMPOSE_WAIT}; then
  echo >&2
  echo "The stack did not come up healthy. The last 50 lines of the daemon log:" >&2
  docker compose logs --tail 50 wardynd >&2 || true
  die "wardynd is not healthy — nothing is listening on http://127.0.0.1:${PORT}.
  Fix the cause above, then: cd ${HOME_DIR} && docker compose up -d"
fi

# The CLI. Without it this install has NO host binary at all: the only command
# path is `docker compose exec`, which is in-container and root-only, so
# `wardyn run ssh <run-id>` — the whole point of the SSH listener above — has no
# client on the machine that just enabled it.
#
# Release assets are per os/arch and listed in SHA256SUMS, so hash-check before
# installing. Be honest about the strength of that check: SHA256SUMS is fetched
# from the SAME release base as the binary, and this script does not read
# SHA256SUMS.sig/.pem. It defeats a corrupted or swapped asset, not a tampered
# release. The signature check is the operator's, in docs/VERIFY.md §5.
install_cli() {
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) say "No published wardyn CLI for $(uname -m); skipping (the console still works)"; return 0 ;;
  esac
  case "$os" in linux|darwin) ;; *) say "No published wardyn CLI for ${os}; skipping"; return 0 ;; esac

  asset="wardyn-${os}-${arch}"
  base="https://github.com/${REPO}/releases/download/${VERSION}"
  tmp="${HOME_DIR}/.wardyn-cli.$$"
  fetch "${base}/${asset}" -o "${tmp}" 2>/dev/null || {
    say "Could not download the ${asset} CLI; skipping (the console still works)"
    rm -f "${tmp}"; return 0
  }

  # Verify against the release's SHA256SUMS. A failure here is FATAL, not a
  # skip: silently installing an unverified binary onto PATH is worse than
  # having no CLI at all.
  if sums=$(fetch "${base}/SHA256SUMS" 2>/dev/null) && [ -n "${sums}" ]; then
    # SHA256SUMS lists names as `<hash>  ./<name>`, so strip the leading ./ and
    # match the basename EXACTLY — a substring match would let
    # wardyn-linux-amd64 be satisfied by a line for some other asset.
    want=$(printf '%s\n' "${sums}" | awk -v a="${asset}" '{n=$2; sub(/^\.\//,"",n); if (n==a) print $1}' | head -1)
    if [ -n "${want}" ]; then
      got=$(sha256_hex "${tmp}")
      [ "${want}" = "${got}" ] || { rm -f "${tmp}"; die "checksum mismatch for ${asset} (want ${want}, got ${got}) — refusing to install it"; }
    else
      say "SHA256SUMS lists no ${asset}; skipping the CLI rather than installing it unverified"
      rm -f "${tmp}"; return 0
    fi
  else
    say "Could not fetch SHA256SUMS; skipping the CLI rather than installing it unverified"
    rm -f "${tmp}"; return 0
  fi

  chmod 0755 "${tmp}"
  # The first of these that is writable WITHOUT sudo (made if need be) — this script
  # has not asked for privilege anywhere else and should not start here. None is
  # checked against PATH; the closing banner says when the one chosen is not on it.
  for d in /usr/local/bin "${HOME}/.local/bin" "${HOME_DIR}/bin"; do
    [ -d "${d}" ] || mkdir -p "${d}" 2>/dev/null || continue
    [ -w "${d}" ] || continue
    mv -f "${tmp}" "${d}/wardyn" 2>/dev/null || continue
    CLI_PATH="${d}/wardyn"
    return 0
  done
  rm -f "${tmp}"
  say "No writable directory for the CLI; skipping (the console still works)"
}
CLI_PATH=""
say "Installing the wardyn CLI"
install_cli

# Reached only when the stack came up healthy (or when this compose is too old to
# be asked) — the `up` above dies with the daemon log otherwise, so this line is
# no longer printed over a crash-looping container.
#
# On the too-old-to-be-asked path it is an assertion again, and it says so
# HERE, attached to the claim, rather than leaving the operator to discover it.
if [ -z "${COMPOSE_WAIT}" ]; then
  say "This docker compose predates \`up --wait\` (Compose v2.1.1), so nothing probed wardynd —"
  echo "                the next line is where it should be, not something this install observed."
  echo "                Give it up to a minute; a crash-looping daemon shows up in:"
  echo "                cd ${HOME_DIR} && docker compose logs wardynd"
fi
say "Wardyn is running: http://127.0.0.1:${PORT}"
echo
if [ -n "${CLI_PATH}" ]; then
  echo "  CLI:          ${CLI_PATH}"
  case ":${PATH}:" in
    *":$(dirname "${CLI_PATH}"):"*) ;;
    *) echo "                (not on your PATH — add: export PATH=\"$(dirname "${CLI_PATH}"):\$PATH\")" ;;
  esac
  echo "  Attach:       wardyn run ssh <run-id>"
fi
# OUTSIDE the CLI block on purpose. This is the disclosure of a network listener
# this installer turned on, and install_cli returns without setting CLI_PATH on
# six branches — unsupported arch, unsupported OS, a failed download, an
# unfetchable SHA256SUMS, an asset SHA256SUMS does not list, and no writable
# directory on PATH. On any of those the operator used to finish the install
# having been told nothing about it.
if [ -n "${SSH_LISTEN}" ]; then
  echo "  SSH gateway:  ON at 127.0.0.1:${SSH_PORT} — this installer writes WARDYN_SSH_LISTEN=${SSH_LISTEN}"
  echo "                into ${HOME_DIR}/.env; the daemon's own default is off. Published"
  echo "                loopback-only; registered public keys only, owner-or-admin: docs/SSH.md."
  echo "                Turn it off: blank that line, then cd ${HOME_DIR} && docker compose up -d"
else
  echo "  SSH gateway:  off (WARDYN_SSH_LISTEN is empty in ${HOME_DIR}/.env — no listener, no host key)"
fi
echo "  Mode:         single-user — you are the admin. Multiple people? https://github.com/${REPO}/blob/${VERSION}/docs/OPERATIONS.md#second-user-same-host"
echo "  Admin token:  grep WARDYN_ADMIN_TOKEN ${HOME_DIR}/.env"
echo "  Stop:         cd ${HOME_DIR} && docker compose down            (keeps all data)"
echo "  Upgrade:      re-run this installer at the new version"
echo "                pg_dump FIRST — migrations are forward-only, so that dump is your only"
echo "                rollback: https://github.com/${REPO}/blob/${VERSION}/docs/OPERATIONS.md#upgrading-a-one-line-install"
echo "  Uninstall:    cd ${HOME_DIR} && docker compose down            then remove ${HOME_DIR} yourself."
echo "                ${HOME_DIR}/.env holds WARDYN_AGE_KEY in cleartext: deleting it"
echo "                makes every secret stored on this box UNRECOVERABLE. \`docker compose"
echo "                down -v\` additionally destroys every run, recording and audit row."
echo "  Verify what you pulled: https://github.com/${REPO}/blob/${VERSION}/docs/VERIFY.md"
echo
echo "  No model access is configured yet — that is a supported end state."
echo "  Add one in the console under Settings -> Model provider."

# offer_claude_image — the closing question: build the Claude Code image here?
#
# Wardyn publishes no such image (the vendor CLI is not redistributable), and the
# pin written above names agent-base, which has no coding agent in it. Building it
# is a few minutes and a few GB, so it is asked, never assumed. Saying no — or
# having no terminal to ask on — leaves the install exactly as it is and points at
# the by-hand steps in docs/operations/build-images.md.
#
# Nothing here can fail the install: it runs after the stack is already healthy
# and the banner is printed, so every problem is a sentence and a return 0.
offer_claude_image() {
  docs="https://github.com/${REPO}/blob/${VERSION}/docs/operations/build-images.md#claude-sign-in-image"
  cur=$(env_get WARDYN_AGENT_IMAGES \
        | sed -n 's|.*"claude-code"[[:space:]]*:[[:space:]]*"\([^"]*\)".*|\1|p')
  # Only the two pins this installer wrote are offered a build: its own published
  # agent-base row, or an earlier local build to be redone at this version. An
  # image the operator pointed at their own registry is theirs.
  keep=""
  case "${cur}" in
    "${CLAUDE_LOCAL_IMAGE}")
      what="Rebuild the Claude Code image at ${VERSION}"
      keep=" ${CLAUDE_LOCAL_IMAGE} stays pinned at the version it was built from." ;;
    "ghcr.io/${REPO%/*}/"*) what="Build the Claude Code image" ;;
    *)
      # An explicit yes that cannot be honoured says so rather than doing nothing.
      case "${WARDYN_BUILD_CLAUDE_IMAGE:-}" in
        yes|y|1)
          if [ -n "${cur}" ]; then
            why="claude-code in ${HOME_DIR}/.env is pinned to ${cur}, not an image this installer wrote"
          else
            why="claude-code in ${HOME_DIR}/.env could not be read as an image reference"
          fi
          echo "  Claude Code image: not built. WARDYN_BUILD_CLAUDE_IMAGE=yes was ignored because ${why}." ;;
      esac
      return 0 ;;
  esac

  case "${WARDYN_BUILD_CLAUDE_IMAGE:-}" in
    yes|y|1) ans=y ;;
    no|n|0) ans=n ;;
    *)
      if ( : </dev/tty ) 2>/dev/null; then
        echo
        echo "  ${what}? Wardyn publishes no Claude Code image, and Claude sign-in and Claude Code"
        echo "  runs need one. It is built here from ${VERSION}'s recipe (a few minutes, a few GB of"
        echo "  disk) and contains Anthropic's Claude Code, which is under Anthropic's terms:"
        echo "  https://github.com/${REPO}/blob/${VERSION}/deploy/images/THIRD-PARTY-TERMS.md"
        printf '  Build it here now? No answer in 60 seconds means no. [y/N] ' >/dev/tty
        # `read -t` is not in every sh (dash has none): probe it, borrow bash for
        # the one read when it is missing, and wait without a limit only when
        # neither can time out.
        rc=0
        # shellcheck disable=SC3045 # the probe: read -t is tried, not assumed
        ( read -t 0 </dev/null ) >/dev/null 2>&1 || rc=$?
        if [ "${rc}" != 2 ]; then
          # shellcheck disable=SC3045 # reached only when the probe found read -t
          { IFS= read -r -t 60 ans </dev/tty; } 2>/dev/null || ans=n
        elif command -v bash >/dev/null 2>&1; then
          ans=$(bash -c 'IFS= read -r -t 60 a </dev/tty; printf %s "$a"' 2>/dev/null) || ans=n
        else
          { IFS= read -r ans </dev/tty; } 2>/dev/null || ans=n
        fi
        [ -n "${ans}" ] || echo
      else
        echo
        echo "  Claude Code image: not built (no terminal to ask on).${keep} To build it, re-run with"
        echo "  WARDYN_BUILD_CLAUDE_IMAGE=yes, or follow ${docs}"
        return 0
      fi ;;
  esac
  case "${ans}" in
    y|Y|yes|YES|Yes) ;;
    *)
      echo "  Claude Code image: not built.${keep} Build it later: ${docs}"
      return 0 ;;
  esac

  say "Building ${CLAUDE_LOCAL_IMAGE} from the ${VERSION} recipe"
  src=$(mktemp -d "${HOME_DIR}/.claude-image-src.XXXXXX") || {
    echo "  Could not create a temporary directory in ${HOME_DIR}; image not built. By hand: ${docs}"
    return 0
  }
  # An interrupt during the build removes the scratch files instead of leaving
  # them in the install directory.
  trap 'rm -rf "${src}" "${src}.tar.gz"; exit 1' INT TERM HUP
  # The release's own source tag, the same tag the compose file above came from.
  # Downloaded to a file first: POSIX sh has no pipefail, and a failed download
  # piped into tar can read as an empty archive that extracts nothing.
  if fetch "https://github.com/${REPO}/archive/refs/tags/${VERSION}.tar.gz" -o "${src}.tar.gz" \
     && tar -xzf "${src}.tar.gz" -C "${src}" --strip-components=1 \
     && [ -f "${src}/deploy/images/claude-code/Dockerfile" ]; then
    if docker build -f "${src}/deploy/images/claude-code/Dockerfile" -t "${CLAUDE_LOCAL_IMAGE}" "${src}"; then
      built=1
    else
      built=0
      echo "  The image build failed (output above); nothing was changed. By hand: ${docs}"
    fi
  else
    built=0
    echo "  Could not fetch the ${VERSION} source to build from; nothing was changed. By hand: ${docs}"
  fi
  trap - INT TERM HUP
  rm -rf "${src}" "${src}.tar.gz" || true
  [ "${built}" = 1 ] || return 0

  # Point the daemon at it. The row is rewritten in place, so every other image in
  # the map, and anything else in .env, stays as it was; mktemp makes the new file
  # 0600 like the rest of the install's writes to .env.
  if [ "${cur}" != "${CLAUDE_LOCAL_IMAGE}" ]; then
    envtmp=$(mktemp .env.XXXXXX) || { echo "  Built, but could not write ${HOME_DIR}/.env. Pin it by hand: ${docs}"; return 0; }
    if sed "/$(env_re WARDYN_AGENT_IMAGES)/s|\"claude-code\"[[:space:]]*:[[:space:]]*\"[^\"]*\"|\"claude-code\":\"${CLAUDE_LOCAL_IMAGE}\"|" .env > "${envtmp}" \
       && mv "${envtmp}" .env; then
      :
    else
      rm -f "${envtmp}"
      echo "  Built, but could not rewrite ${HOME_DIR}/.env. Pin it by hand: ${docs}"
      return 0
    fi
  fi
  # wardynd reads the map at start, so it is recreated to see the new pin.
  if docker compose up -d --no-build ${COMPOSE_WAIT}; then
    say "Claude Code image ready: ${CLAUDE_LOCAL_IMAGE} (a re-run of this installer keeps the pin and offers to rebuild it)"
  else
    echo "  Built and pinned ${CLAUDE_LOCAL_IMAGE}, but the daemon did not restart cleanly." >&2
    echo "  Check it: cd ${HOME_DIR} && docker compose logs wardynd" >&2
  fi
  return 0
}
offer_claude_image
