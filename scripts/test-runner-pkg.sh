#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# No-macOS checks for the runner's macOS package (deploy/runner/macos/, scripts/build-runner-pkg.sh).
# The build script runs against stub lipo, pkgbuild, productbuild, productsign, codesign, security and
# xcrun that record their arguments, so this proves the layout, the arguments, and that each signing
# step turns on with its own secrets and is skipped (with a log line) without them. That the real
# tools accept the result is only provable on a macOS runner (the release workflow's runner-pkg job).
#
# Usage: scripts/test-runner-pkg.sh
set -euo pipefail
# Its stub tools reach the pkg scripts through WARDYN_PKG_PATH, which they ignore on macOS (and GNU base64 -w0 is used
# below): off Linux a run would call the real launchctl and ln, so it stops before any call.
[ "$(uname -s)" = Linux ] || { echo "test-runner-pkg: skipped (Linux only)"; exit 0; }

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC="${REPO_ROOT}/deploy/runner/macos"
BUILD="${REPO_ROOT}/scripts/build-runner-pkg.sh"
fail() { echo "test-runner-pkg: FAIL: $*" >&2; exit 1; }
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

for f in "$BUILD" "${SRC}/runnerd-managed-start.sh" "${SRC}/pkg-scripts/preinstall" "${SRC}/pkg-scripts/postinstall"; do
  head -1 "$f" | grep -E '^#!/(usr/bin/env bash|bin/sh)$' >/dev/null || fail "$f has no shebang"
  [ -x "$f" ] || fail "$f is not executable (pkgbuild would ship a script macOS cannot run)"
  "$(head -1 "$f" | grep bash >/dev/null && echo bash || echo sh)" -n "$f" || fail "$f has a syntax error"
  if command -v shellcheck >/dev/null 2>&1; then shellcheck "$f" || fail "shellcheck rejected $f"; fi
done

# ---- the plists parse, and agree with the code and each other ------------------------------------
plist_get() { python3 -I -c 'import plistlib,sys; d=plistlib.load(open(sys.argv[1],"rb")); print(eval(sys.argv[2]))' "$1" "$2"; }
AGENT="${SRC}/com.wardyn.runnerd.managed.plist"
[ "$(plist_get "$AGENT" 'd["Label"]')" = com.wardyn.runnerd.managed ] || fail "the agent label changed"
[ "$(plist_get "$AGENT" 'd["ProgramArguments"][0]')" = /usr/local/wardyn/bin/runnerd-managed-start ] || fail "the agent does not run the launcher"
[ "$(plist_get "$AGENT" 'd["KeepAlive"]["SuccessfulExit"]')" = False ] || fail "the agent must restart only after a failure, or it loops while unregistered"
grep -q 'com.wardyn.runnerd.managed' "${SRC}/pkg-scripts/postinstall" "${SRC}/pkg-scripts/preinstall" || fail "the pkg scripts do not name the agent"
MC="${SRC}/wardyn-runnerd.mobileconfig"
# runnerd and the CLI both read the domain internal/managedprefs names.
domain="$(sed -n 's/^const Domain = "\(.*\)"$/\1/p' "${REPO_ROOT}/internal/managedprefs/managedprefs.go")"
[ -n "$domain" ] && [ "$(plist_get "$MC" 'd["PayloadContent"][0]["PayloadType"]')" = "$domain" ] || fail "the profile's payload type is not the domain internal/managedprefs names"
grep -qx 'const prefsDomain = managedprefs.Domain' "${REPO_ROOT}/cmd/wardyn-runnerd/managed_prefs.go" || fail "runnerd does not read the domain internal/managedprefs names"
# The keys: runnerconfig.go's managed: tags, its lockSettingKey, and each key the CLI reads with managedprefs.Read.
cli_keys="$(grep -ho 'managedprefs\.Domain, "[A-Za-z_]*"' "${REPO_ROOT}"/cmd/wardyn/*.go | sed 's/.*"\([A-Za-z_]*\)"$/\1/')"
[ -n "$cli_keys" ] || fail "found no preference the CLI reads (the extractor is scanning nothing)"
want_keys="$({ grep -ho 'managed: "[A-Za-z_]*"' "${REPO_ROOT}"/cmd/wardyn-runnerd/runnerconfig.go | sed 's/.*"\([A-Za-z_]*\)".*/\1/'; grep -ho 'lockSettingKey = "[A-Za-z_]*"' "${REPO_ROOT}/cmd/wardyn-runnerd/runnerconfig.go" | sed 's/.*"\([A-Za-z_]*\)"$/\1/'; echo "$cli_keys"; } | sort -u | tr '\n' ' ')"
have_keys="$(plist_get "$MC" '" ".join(sorted(k for k in d["PayloadContent"][0] if not k.startswith("Payload")))')"
[ "$want_keys" = "$have_keys " ] || fail "the profile's keys ($have_keys) are not the preferences runnerconfig.go and the CLI read ($want_keys)"

# ---- the launcher ---------------------------------------------------------------------------------
H="${WORK}/home"; mkdir -p "$H"
# The stub runner answers managed-org from ORG, or fails as it does on a profile it cannot read.
printf '#!/bin/sh\nif [ "$1" = managed-org ]; then [ "$ORG" != unreadable ] || { echo "plutil cannot read it" >&2; exit 1; }; echo "$ORG"; exit; fi\necho "started: $*" >>"$STUB_LOG"\n' >"${WORK}/runnerd"; chmod +x "${WORK}/runnerd"
export STUB_LOG="${WORK}/launcher.log"; : >"$STUB_LOG"
export ORG=""
launch() { WARDYN_RUNNERD_BIN="${WORK}/runnerd" WARDYN_RUNNERD_HOME="$H" sh "${SRC}/runnerd-managed-start.sh"; }
launch || fail "the launcher failed while unregistered (a nonzero exit restarts it every 10 seconds)"
[ ! -s "$STUB_LOG" ] || fail "the launcher served an unregistered computer"
grep -q 'not registered' "$H/Library/Logs/wardyn/runnerd.log" || fail "the launcher did not say why it stayed idle"
mkdir -p "$H/Library/Application Support/wardyn/runner"; : >"$H/Library/Application Support/wardyn/runner/runner.json"
mkdir -p "$H/Library/LaunchAgents"; : >"$H/Library/LaunchAgents/com.wardyn.runnerd.plist"
launch || fail "the launcher failed beside a setup agent"
[ ! -s "$STUB_LOG" ] || fail "the launcher started a second runner beside the setup agent"
rm "$H/Library/LaunchAgents/com.wardyn.runnerd.plist"
launch || fail "the launcher failed with no OrgURL (a nonzero exit restarts it every 10 seconds)"
[ ! -s "$STUB_LOG" ] || fail "the launcher served with no OrgURL in the profile"
grep -q 'sets no OrgURL' "$H/Library/Logs/wardyn/runnerd.log" || fail "the launcher did not say the profile has no OrgURL"
ORG=unreadable
launch || fail "the launcher failed on an unreadable profile (a nonzero exit restarts it every 10 seconds)"
[ ! -s "$STUB_LOG" ] || fail "the launcher served with a profile the runner cannot read"
grep -q 'plutil cannot read it' "$H/Library/Logs/wardyn/runnerd.log" && grep -q 'profile cannot be read' "$H/Library/Logs/wardyn/runnerd.log" \
  || fail "the launcher did not say the profile cannot be read"
ORG=https://wardyn.example
launch || fail "the launcher failed when registered"
[ "$(cat "$STUB_LOG")" = "started: serve --log-file $H/Library/Logs/wardyn/runnerd.log" ] || fail "serve did not start: $(cat "$STUB_LOG")"

# ---- pre/postinstall -------------------------------------------------------------------------------
TB="${WORK}/tbin"; mkdir -p "$TB"
printf '#!/bin/sh\necho 501\n' >"$TB/stat"; printf '#!/bin/sh\necho "launchctl $*" >>"$STUB_LOG"; exit 1\n' >"$TB/launchctl"
printf '#!/bin/sh\necho "$0 $*" >>"$STUB_LOG"\n' >"$TB/ln"; cp "$TB/ln" "$TB/mkdir"
printf '#!/bin/sh\necho "sleep $*" >>"$STUB_LOG"\n' >"$TB/sleep"; chmod +x "$TB"/*
: >"$STUB_LOG"
WARDYN_PKG_PATH="$TB" sh "${SRC}/pkg-scripts/preinstall" || fail "preinstall failed (a failing preinstall aborts the install)"
WARDYN_PKG_PATH="$TB" sh "${SRC}/pkg-scripts/postinstall" 2>"${WORK}/post.err" || fail "postinstall failed when launchctl refused"
[ "$(grep -c 'launchctl bootstrap' "$STUB_LOG")" = 30 ] || fail "postinstall did not retry a refused load 30 times"
[ "$(grep -c '^sleep 1$' "$STUB_LOG")" = 29 ] || fail "postinstall did not wait one second between its tries"
grep -q 'the managed agent did not load' "${WORK}/post.err" || fail "postinstall said nothing about an agent that did not load"
grep -q 'launchctl bootout gui/501/com.wardyn.runnerd.managed' "$STUB_LOG" || fail "preinstall did not stop the agent"
grep -q 'launchctl bootstrap gui/501 /Library/LaunchAgents/com.wardyn.runnerd.managed.plist' "$STUB_LOG" || fail "postinstall did not load the agent"
grep -q 'ln -sfn /usr/local/wardyn/bin/wardyn-runnerd /usr/local/bin/wardyn-runnerd' "$STUB_LOG" || fail "postinstall did not link the runner"
grep -q 'ln -sfn /usr/local/wardyn/bin/wardyn /usr/local/bin/wardyn$' "$STUB_LOG" || fail "postinstall did not link the wardyn CLI onto PATH"
# A load launchd refuses while the old job is still unloading succeeds on a later try, and says nothing.
printf '#!/bin/sh\necho "launchctl $*" >>"$STUB_LOG"; [ "$(grep -c bootstrap "$STUB_LOG")" -ge 3 ]\n' >"$TB/launchctl"
: >"$STUB_LOG"
WARDYN_PKG_PATH="$TB" sh "${SRC}/pkg-scripts/postinstall" 2>"${WORK}/post.err" || fail "postinstall failed on a load that succeeded late"
[ "$(grep -c 'launchctl bootstrap' "$STUB_LOG")" = 3 ] || fail "postinstall did not stop at the first successful load"
[ "$(grep -c '^sleep 1$' "$STUB_LOG")" = 2 ] || fail "postinstall did not wait twice before its third try"
! grep -q 'did not load' "${WORK}/post.err" || fail "postinstall reported a load that succeeded"

# ---- the build script, against stub macOS tools ----------------------------------------------------
T="${WORK}/tools"; mkdir -p "$T"
stub() { printf '#!/bin/bash\n%s\n' "$2" >"$T/$1"; chmod +x "$T/$1"; }
stub lipo 'echo "lipo $*" >>"$STUB_LOG"; out=""; ins=(); while [ $# -gt 0 ]; do case "$1" in -create) shift;; -output) out="$2"; shift 2;; *) ins+=("$1"); shift;; esac; done; cat "${ins[@]}" >"$out"'
stub pkgbuild 'echo "pkgbuild $*" >>"$STUB_LOG"; root=""; while [ $# -gt 1 ]; do [ "$1" = --root ] && root="$2"; shift; done; (cd "$root" && find . -type f | sort | sed "s/^/payload /") >>"$STUB_LOG"; echo component >"$1"'
stub productbuild 'echo "productbuild $*" >>"$STUB_LOG"; echo product >"${@: -1}"'
stub productsign 'echo "productsign $*" >>"$STUB_LOG"; cp "${@: -2:1}" "${@: -1}"; echo signed >>"${@: -1}"'
stub codesign 'echo "codesign $*" >>"$STUB_LOG"'
stub security 'echo "security $1" >>"$STUB_LOG"'
stub uuidgen 'echo 00000000-0000-0000-0000-000000000000'
stub xcrun 'echo "xcrun $1 $2" >>"$STUB_LOG"'
echo arm >"${WORK}/arm64"; echo amd >"${WORK}/amd64"; echo cli-arm >"${WORK}/cli-arm64"; echo cli-amd >"${WORK}/cli-amd64"
CERT="$(printf 'SECRETBLOB' | base64 -w0)"
EXTRA=() # more build-runner-pkg.sh arguments
build() { # build <out> [VAR=value ...]
  local out="$1"; shift
  : >"$STUB_LOG"
  env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" HOME="$WORK" "$@" "$BUILD" --version 0.9.3-rc.1 --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --cli-arm64 "${WORK}/cli-arm64" --cli-amd64 "${WORK}/cli-amd64" "${EXTRA[@]}" --out "$out" >"${WORK}/build.out" 2>&1 || { cat "${WORK}/build.out" >&2; fail "build failed ($*)"; }
}

build "${WORK}/unsigned.pkg"
[ -s "${WORK}/unsigned.pkg" ] || fail "no package written"
for p in ./Library/LaunchAgents/com.wardyn.runnerd.managed.plist ./usr/local/wardyn/bin/runnerd-managed-start ./usr/local/wardyn/bin/wardyn-runnerd ./usr/local/wardyn/bin/wardyn ./usr/local/wardyn/share/wardyn-runnerd.mobileconfig; do
  grep -qx "payload $p" "$STUB_LOG" || fail "the payload lacks $p"
done
for p in LICENSE NOTICE THIRD-PARTY-NOTICES.md LICENSING.md; do
  grep -qx "payload ./usr/local/wardyn/share/doc/$p" "$STUB_LOG" || fail "the payload lacks the $p notice"
done
[ "$(grep -c '^payload ./usr/local/wardyn/share/doc/licenses/' "$STUB_LOG")" -eq "$(find "${REPO_ROOT}/licenses/texts" -type f | wc -l)" ] \
  || fail "the payload does not carry every licenses/texts file"
grep -q -- '--version 0.9.3 ' "$STUB_LOG" || fail "pkgbuild was not given the numeric version"
grep -q -- '--identifier com.wardyn.runnerd.pkg' "$STUB_LOG" && grep -q -- "--scripts ${SRC}/pkg-scripts" "$STUB_LOG" || fail "pkgbuild lost its identifier or scripts"
grep -Eq '^(codesign|productsign|xcrun|security)' "$STUB_LOG" && fail "an unsigned build ran a signing tool"
grep -q '^lipo.* ${WORK}/cli-arm64 ${WORK}/cli-amd64\|^lipo.*cli-arm64.*cli-amd64' "$STUB_LOG" || fail "the CLI was not made universal from its two builds"
grep -q 'binary signing skipped' "${WORK}/build.out" && grep -q 'package signing skipped' "${WORK}/build.out" && grep -q 'notarization skipped' "${WORK}/build.out" || fail "a skipped step did not log"

# Installer certificate only: the package is signed, the binary is not, so no notarization.
build "${WORK}/inst.pkg" APPLE_DEVELOPER_ID_INSTALLER_P12_BASE64="$CERT" APPLE_DEVELOPER_ID_INSTALLER_P12_PASSWORD=pw "APPLE_DEVELOPER_ID_INSTALLER_IDENTITY=Developer ID Installer: Test (TEAM)" APPLE_NOTARY_APPLE_ID=a@b APPLE_NOTARY_TEAM_ID=T APPLE_NOTARY_PASSWORD=np
grep -q '^productsign --sign Developer ID Installer: Test (TEAM) ' "$STUB_LOG" || fail "productsign did not run with the installer secrets"
grep -q '^codesign' "$STUB_LOG" && fail "codesign ran without the application certificate"
grep -q '^xcrun' "$STUB_LOG" && fail "notarization ran with an unsigned binary"
tail -1 "${WORK}/inst.pkg" | grep signed >/dev/null || fail "the output is not the productsign result"

# Everything set: sign the binary, sign the package, notarize, staple, in that order, and never print a secret.
build "${WORK}/full.pkg" APPLE_DEVELOPER_ID_INSTALLER_P12_BASE64="$CERT" APPLE_DEVELOPER_ID_INSTALLER_P12_PASSWORD=pw-secret "APPLE_DEVELOPER_ID_INSTALLER_IDENTITY=Developer ID Installer: Test (TEAM)" \
  APPLE_DEVELOPER_ID_APPLICATION_P12_BASE64="$CERT" APPLE_DEVELOPER_ID_APPLICATION_P12_PASSWORD=pw-secret "APPLE_DEVELOPER_ID_APPLICATION_IDENTITY=Developer ID Application: Test (TEAM)" \
  APPLE_NOTARY_APPLE_ID=a@b APPLE_NOTARY_TEAM_ID=T APPLE_NOTARY_PASSWORD=np-secret
order="$(grep -Eo '^(codesign|pkgbuild|productsign|xcrun [a-z]+)' "$STUB_LOG" | tr '\n' ' ')"
[ "$order" = "codesign codesign pkgbuild productsign xcrun notarytool xcrun stapler " ] || fail "signing steps ran out of order: $order"
grep -q -- '--options runtime --timestamp' "$STUB_LOG" || fail "codesign lost the hardened runtime"
for b in wardyn-runnerd wardyn; do
  grep -q "^codesign .*/usr/local/wardyn/bin/${b}\$" "$STUB_LOG" || fail "codesign did not sign ${b}"
done
grep -q 'notarized and stapled' "${WORK}/build.out" || fail "no notarization line"
if grep -rq 'pw-secret\|np-secret\|SECRETBLOB' "${WORK}/build.out"; then fail "the build log printed a secret"; fi

# The macOS VM helper rides in the payload and is signed with its entitlement, with or without a Developer ID.
ENT="${SRC}/wardyn-macvm.entitlements"
[ "$(plist_get "$ENT" 'list(d.items())')" = "[('com.apple.security.virtualization', True)]" ] || fail "the helper's entitlements are not exactly the virtualization key"
echo macvm >"${WORK}/macvm"; echo agent >"${WORK}/agent"; EXTRA=(--macvm "${WORK}/macvm" --guest-agent "${WORK}/agent")
build "${WORK}/mv.pkg"
grep -qx "payload ./usr/local/wardyn/bin/wardyn-macvm" "$STUB_LOG" || fail "the payload lacks the helper"
# The postinstall runs ledger-setup from that payload path, as root.
grep -qF '"$R/usr/local/wardyn/bin/wardyn-macvm" ledger-setup "$base"' "${SRC}/pkg-scripts/postinstall" || fail "postinstall does not run ledger-setup from the payload's helper"
grep -q "^codesign --force --entitlements ${ENT} --sign - .*/usr/local/wardyn/bin/wardyn-macvm\$" "$STUB_LOG" || fail "the helper was not signed ad hoc with its entitlement"
grep -q 'signed the wardyn-macvm helper ad hoc' "${WORK}/build.out" || fail "the ad hoc helper signing did not log"
# The guest agent rides beside it at the path the helper reads, signed with no entitlement.
grep -qx "payload ./usr/local/wardyn/bin/wardyn-guest-agent" "$STUB_LOG" || fail "the payload lacks the guest agent"
grep -q "^codesign --force --sign - .*/usr/local/wardyn/bin/wardyn-guest-agent\$" "$STUB_LOG" || fail "the guest agent was not signed ad hoc without an entitlement"
grep -q 'signed the wardyn-guest-agent ad hoc' "${WORK}/build.out" || fail "the ad hoc guest agent signing did not log"
build "${WORK}/mv-full.pkg" APPLE_DEVELOPER_ID_INSTALLER_P12_BASE64="$CERT" APPLE_DEVELOPER_ID_INSTALLER_P12_PASSWORD=pw "APPLE_DEVELOPER_ID_INSTALLER_IDENTITY=Developer ID Installer: Test (TEAM)" \
  APPLE_DEVELOPER_ID_APPLICATION_P12_BASE64="$CERT" APPLE_DEVELOPER_ID_APPLICATION_P12_PASSWORD=pw "APPLE_DEVELOPER_ID_APPLICATION_IDENTITY=Developer ID Application: Test (TEAM)"
grep -q "^codesign --force --options runtime --timestamp --entitlements ${ENT} --sign Developer ID Application: Test (TEAM) .*/usr/local/wardyn/bin/wardyn-macvm\$" "$STUB_LOG" || fail "the helper was not signed with the Developer ID and its entitlement"
grep -q "^codesign --force --options runtime --timestamp --sign Developer ID Application: Test (TEAM) .*/usr/local/wardyn/bin/wardyn-guest-agent\$" "$STUB_LOG" || fail "the guest agent was not signed with the Developer ID"
grep -q -- '--sign -' "$STUB_LOG" && fail "the helper or guest agent was signed ad hoc beside a Developer ID"
for b in wardyn-runnerd wardyn wardyn-guest-agent; do
  grep -q -- "--entitlements.*/usr/local/wardyn/bin/${b}\$" "$STUB_LOG" && fail "${b} carries the virtualization entitlement"
done
EXTRA=()
: >"$STUB_LOG"
if env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" "$BUILD" --version 0.9.3 --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --cli-arm64 "${WORK}/cli-arm64" --cli-amd64 "${WORK}/cli-amd64" --macvm "${WORK}/nope" --guest-agent "${WORK}/agent" --out "${WORK}/z.pkg" >/dev/null 2>&1; then fail "a missing helper file was accepted"; fi
[ ! -s "$STUB_LOG" ] || fail "a tool ran for a missing helper file"
if env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" "$BUILD" --version 0.9.3 --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --cli-arm64 "${WORK}/cli-arm64" --cli-amd64 "${WORK}/cli-amd64" --macvm "${WORK}/macvm" --guest-agent "${WORK}/nope" --out "${WORK}/z.pkg" >/dev/null 2>&1; then fail "a missing guest agent file was accepted"; fi
[ ! -s "$STUB_LOG" ] || fail "a tool ran for a missing guest agent file"
# The helper and the agent go together: either alone exits 2 before any tool runs.
for only in "--macvm ${WORK}/macvm" "--guest-agent ${WORK}/agent"; do
  rc=0
  # shellcheck disable=SC2086
  env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" "$BUILD" --version 0.9.3 --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --cli-arm64 "${WORK}/cli-arm64" --cli-amd64 "${WORK}/cli-amd64" $only --out "${WORK}/z.pkg" >/dev/null 2>&1 || rc=$?
  [ "$rc" -eq 2 ] || fail "${only%% *} alone exited $rc, not 2"
  [ ! -s "$STUB_LOG" ] || fail "a tool ran for ${only%% *} alone"
done

# A build without the CLI is refused before any tool runs: the package always carries it.
: >"$STUB_LOG"
if env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" "$BUILD" --version 0.9.3 --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --out "${WORK}/y.pkg" >/dev/null 2>&1; then fail "a package without the CLI was built"; fi
[ ! -s "$STUB_LOG" ] || fail "a tool ran for a package without the CLI"

# A bad version is refused before any tool runs.
: >"$STUB_LOG"
if env -i PATH="$T:$PATH" STUB_LOG="$STUB_LOG" "$BUILD" --version main --arm64 "${WORK}/arm64" --amd64 "${WORK}/amd64" --out "${WORK}/x.pkg" >/dev/null 2>&1; then fail "a non-release version was accepted"; fi
[ ! -s "$STUB_LOG" ] || fail "a tool ran for a refused version"
echo "test-runner-pkg: ok"
