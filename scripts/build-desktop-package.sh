#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# build-desktop-package.sh — build the desktop tier's MDM-distributable payload
# as a .deb and a tarball.
#
#   scripts/build-desktop-package.sh [--version X.Y.Z] [--out DIR] [--rpm]
#
# 🔴 THE PAYLOAD IS BUILT FROM A CLEAN GIT TREE, NEVER BY COPYING THE WORKING
# DIRECTORY. The scripts, the CLI and the version all come from one commit. deploy/compose/.env is a real file on a maintainer's box — 0600,
# gitignored, carrying a LIVE WARDYN_AGE_KEY. "Copy the compose dir" copies it;
# packaging tools normalize modes; and then the maintainer's age identity lands
# on every managed laptop, making every device's secret store decryptable by
# anyone holding the package. docs/DESKTOP.md is explicit that age.key travels
# "never via MDM". `git archive` cannot pick up an untracked or ignored file, so
# the guarantee is structural rather than a rule someone has to remember. The
# assertion below is the belt to that braces.
#
# LAYOUT — the `deploy/` level is LOAD-BEARING, not tidiness:
#
#   /usr/local/lib/wardyn/deploy/desktop/     wardyn-desktop.sh, install.sh, units
#   /usr/local/lib/wardyn/deploy/compose/     the included stack + dex.yaml + tetragon
#   /usr/local/lib/wardyn/scripts/lib/        common.sh
#   /usr/local/bin/wardyn                     the CLI
#
# wardyn-desktop.sh computes REPO_ROOT as "../.." from its own location. Rooted
# at /usr/local/lib/wardyn/desktop/ that resolves to /usr/local/lib — the wrapper
# would source /usr/local/lib/scripts/lib/common.sh (nothing there) and die at
# its own line 22 under `set -euo pipefail`. With `deploy/` present it lands on
# /usr/local/lib/wardyn and every path resolves WITH NO CODE CHANGE.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

VERSION=""
OUT="${ROOT}/dist"
while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --out) OUT="$2"; shift 2 ;;
    --rpm) WANT_RPM=1; shift ;;
    *) echo "usage: $0 [--version X.Y.Z] [--out DIR] [--rpm]" >&2; exit 1 ;;
  esac
done
PKG="wardyn-desktop"
STAGE="$(mktemp -d)"
trap 'rm -rf "$STAGE"' EXIT
# Read once, so a commit made during the build cannot mix two trees.
COMMIT="$(git rev-parse HEAD)"
SRC="${STAGE}/src"
mkdir -p "${SRC}"
git archive "${COMMIT}" | tar -x -C "${SRC}"
[ -n "$VERSION" ] || VERSION="$(sed -n 's/.*Version = "\([^"]*\)".*/\1/p' "${SRC}/internal/version/version.go" | head -1)"
[ -n "$VERSION" ] || { echo "could not resolve a version; pass --version" >&2; exit 1; }

PAYLOAD="${STAGE}/root"
PREFIX="${PAYLOAD}/usr/local/lib/wardyn"
mkdir -p "${PREFIX}" "${PAYLOAD}/usr/local/bin" "${OUT}"

echo "==> Exporting a CLEAN tree at HEAD (never the working directory)"
git archive "${COMMIT}" deploy/desktop deploy/compose scripts/lib/common.sh | tar -x -C "${PREFIX}"

# ── the assertion that makes the guarantee checkable ───────────────────────
# `-name '.env'` explicitly: a bare `*.env` shell glob does NOT match a file
# literally named `.env`, which is the ONLY one this exists to stop.
echo "==> Asserting no env file reached the payload"
leaked="$(find "${PAYLOAD}" \( -name '.env' -o -name '*.env' \) ! -name '*.example' -print)"
if [ -n "${leaked}" ]; then
  echo "REFUSING TO PACKAGE — an env file reached the payload:" >&2
  printf '  %s\n' ${leaked} >&2
  echo "  deploy/compose/.env carries a LIVE WARDYN_AGE_KEY. Shipping it makes every" >&2
  echo "  device's secret store decryptable by anyone holding this package." >&2
  exit 1
fi
# Same for a stray age key under any filename. Match the KEY SHAPE, not the bare
# prefix: `AGE-SECRET-KEY-` appears legitimately in prose all over the payload
# (deploy/compose/README.md, both wardyn.env.*.example, deploy/desktop/install.sh)
# where it names the variable rather than carrying a value. A real bech32 age
# identity is the prefix (AGE-SECRET-KEY-1, or AGE-SECRET-KEY-PQ-1 for a hybrid
# key) plus ~58 chars of base32 — that is what must never ship.
if grep -rElq 'AGE-SECRET-KEY-(PQ-)?1[0-9A-Z]{50,}' "${PAYLOAD}" 2>/dev/null; then
  echo "REFUSING TO PACKAGE — a real age identity is present in the payload:" >&2
  grep -rEl 'AGE-SECRET-KEY-(PQ-)?1[0-9A-Z]{50,}' "${PAYLOAD}" 2>/dev/null | sed 's/^/  /' >&2
  exit 1
fi

# ── the CLI ────────────────────────────────────────────────────────────────
# The tier installed NO host binary: the only command path was `compose exec`,
# which is in-container and root-only, so `wardyn run ssh` had no client and
# `wardyn secret set` (A5's own remedy) was unreachable.
# ARCHITECTURE. The payload carries a COMPILED Go binary, so neither package is
# arch-independent. Both were first written as `Architecture: all` / `BuildArch:
# noarch` — rpmbuild refuses that outright ("Arch dependent binaries in noarch
# package"), and dpkg does NOT, which is the worse failure: an `all` .deb
# installs happily on arm64 and then the CLI does not run.
GOARCH_PKG="$(go env GOARCH)"
case "${GOARCH_PKG}" in
  amd64) RPM_ARCH=x86_64 ;;
  arm64) RPM_ARCH=aarch64 ;;
  *) echo "unsupported GOARCH ${GOARCH_PKG} for packaging" >&2; exit 1 ;;
esac

echo "==> Building the wardyn CLI (linux/${GOARCH_PKG})"
# The exported tree has no .git, so the commit is stamped here.
(cd "${SRC}" && GOOS=linux CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X github.com/cjohnstoniv/wardyn/internal/version.buildRevision=${COMMIT}" \
  -o "${PAYLOAD}/usr/local/bin/wardyn" ./cmd/wardyn)
chmod 0755 "${PAYLOAD}/usr/local/bin/wardyn"
chmod 0755 "${PREFIX}/deploy/desktop/"*.sh

# ── tarball ────────────────────────────────────────────────────────────────
TARBALL="${OUT}/${PKG}-${VERSION}-${GOARCH_PKG}.tar.gz"
# Root-owned entries, and no './' entry: unpacked at / as root, the tarball
# must neither hand the builder's uid the payload nor re-own / itself.
tar --owner=0 --group=0 --numeric-owner -C "${PAYLOAD}" -czf "${TARBALL}" usr
echo "==> ${TARBALL}"

# ── .deb ───────────────────────────────────────────────────────────────────
if command -v dpkg-deb >/dev/null 2>&1; then
mkdir -p "${PAYLOAD}/DEBIAN"
# '~' sorts before the final release in dpkg; '-' would sort a candidate after it.
DEBVER="${VERSION//-/\~}"
cat > "${PAYLOAD}/DEBIAN/control" <<CONTROL
Package: ${PKG}
Version: ${DEBVER}
Section: devel
Priority: optional
Architecture: ${GOARCH_PKG}
Maintainer: The Wardyn Authors <noreply@github.com>
Depends: docker-ce-cli | docker.io, docker-compose-plugin (>= 2.24.4) | docker-compose-v2 (>= 2.24.4)
Description: Wardyn desktop tier — governed agent sandboxes on a managed laptop
 Installs the compose payload, the converge job (systemd timer) and the wardyn
 CLI. It does NOT deliver the MDM envelope: /etc/wardyn/wardyn.env, secret.env,
 policy.json and site-config.json are the management plane's files, and
 age.key is minted per-device by the postinstall and never travels in a payload.
CONTROL
cat > "${PAYLOAD}/DEBIAN/postinst" <<'POSTINST'
#!/bin/sh
set -e
[ "$1" = "configure" ] || exit 0
# Mints age.key (per-device, never from a payload) and registers the timer.
/usr/local/lib/wardyn/deploy/desktop/install.sh
POSTINST
cat > "${PAYLOAD}/DEBIAN/prerm" <<'PRERM'
#!/bin/sh
set -e
# An upgrade also runs this script, and tearing the stack down there would end live runs.
case "$1" in remove|deconfigure) ;; *) exit 0 ;; esac
# KEEPS /etc/wardyn (age.key + envelope) and the Postgres volume: a re-install
# recovers the device. `install.sh --uninstall --purge` destroys them, and that
# stays a deliberate operator act rather than a side effect of apt remove.
[ -x /usr/local/lib/wardyn/deploy/desktop/install.sh ] && \
  /usr/local/lib/wardyn/deploy/desktop/install.sh --uninstall || true
PRERM
chmod 0755 "${PAYLOAD}/DEBIAN/postinst" "${PAYLOAD}/DEBIAN/prerm"
DEB="${OUT}/${PKG}_${VERSION}_${GOARCH_PKG}.deb"
fakeroot dpkg-deb --build "${PAYLOAD}" "${DEB}" >/dev/null
echo "==> ${DEB}"
dpkg-deb --contents "${DEB}" | awk '{print $NF}' | grep -cE '^\./' | sed 's/^/    entries: /'
else
  echo "==> dpkg-deb absent — no .deb. To install the tarball, unpack it at / and run"
  echo "    /usr/local/lib/wardyn/deploy/desktop/install.sh"
fi

# ── .rpm, built inside a Fedora container ──────────────────────────────────
# rpmbuild is absent on the maintainer's host and there is no reason to install
# it there: a throwaway container is the whole answer, and it also pins the
# rpmbuild version rather than inheriting whatever the host has.
#
# Opt-in via --rpm because it costs a container pull, and because a Debian-only
# fleet has no use for it.
if [ "${WANT_RPM:-0}" = "1" ]; then
  if ! command -v docker >/dev/null 2>&1; then
    echo "==> --rpm needs docker (rpmbuild is not installed on this host by design)" >&2
    exit 1
  fi
  echo "==> Building the .rpm in a Fedora container"
  SPEC="${STAGE}/wardyn-desktop.spec"
  # Version must not contain '-': rpm uses it as the name/version/release
  # separator, so 0.7.0-dev has to become 0.7.0~dev.
  RPMVER="${VERSION//-/\~}"
  cat > "${SPEC}" <<SPECEOF
# The payload is a PREBUILT Go binary plus scripts — there is no source to
# extract debuginfo from, and Fedora's automatic debuginfo pass fails the build
# outright on "Empty %files file ... debugsourcefiles.list" rather than skipping.
%global debug_package %{nil}
# ...and for the same reason, do not strip or re-process the binary.
%global __os_install_post %{nil}

Name:           ${PKG}
Version:        ${RPMVER}
Release:        1
Summary:        Wardyn desktop tier - governed agent sandboxes on a managed laptop
License:        Apache-2.0
BuildArch:      ${RPM_ARCH}
Source0:        $(basename "${TARBALL}")
Requires:       /usr/bin/docker
Requires:       (docker-compose-plugin >= 2.24.4 or docker-compose >= 2.24.4)
AutoReqProv:    no

%description
Installs the compose payload, the converge job (systemd timer) and the wardyn
CLI. It does NOT deliver the MDM envelope: /etc/wardyn/wardyn.env, secret.env,
policy.json and site-config.json are the management plane's files, and age.key
is minted per-device by the post-install and never travels in a payload.

%prep
%setup -q -c

%install
mkdir -p %{buildroot}
cp -a usr %{buildroot}/

%post
# Mints age.key (per-device, never from a payload) and registers the timer.
# Its status is passed on: rpm keeps the package installed and reports the failed scriptlet, and install.sh
# leaves the converge job registered to finish an enrolment Docker was not there for.
/usr/local/lib/wardyn/deploy/desktop/install.sh

%preun
# \$1 == 0 is an uninstall; anything else is an upgrade, where tearing the stack
# down would be wrong. KEEPS /etc/wardyn and the Postgres volume either way:
# --purge stays a deliberate operator act, never a side effect of dnf remove.
if [ "\$1" = "0" ]; then
  /usr/local/lib/wardyn/deploy/desktop/install.sh --uninstall || :
fi

%files
/usr/local/bin/wardyn
/usr/local/lib/wardyn

%changelog
* Wed Jan 01 2025 The Wardyn Authors <noreply@github.com> - ${RPMVER}-1
- See CHANGELOG.md
SPECEOF
  RPM="${OUT}/${PKG}-${RPMVER}-1.${RPM_ARCH}.rpm"
  rm -f "${RPM}"  # an earlier build's file must not pass for this one
  docker run --rm \
    -v "${TARBALL}:/src/$(basename "${TARBALL}"):ro" \
    -v "${SPEC}:/src/wardyn-desktop.spec:ro" \
    -v "${OUT}:/out" \
    fedora:41 sh -c "
      set -eu
      dnf install -q -y rpm-build tar >/dev/null 2>&1
      mkdir -p /root/rpmbuild/{BUILD,RPMS,SOURCES,SPECS,SRPMS}
      cp /src/$(basename "${TARBALL}") /root/rpmbuild/SOURCES/
      cp /src/wardyn-desktop.spec /root/rpmbuild/SPECS/
      rpmbuild -bb /root/rpmbuild/SPECS/wardyn-desktop.spec >/dev/null
      cp /root/rpmbuild/RPMS/*/*.rpm /out/
    " || { echo "==> rpm build failed" >&2; exit 1; }
  [ -s "${RPM}" ] || { echo "==> rpm build failed: it left no ${RPM}" >&2; exit 1; }
  echo "==> ${RPM}"
fi
