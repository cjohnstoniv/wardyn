#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# The desktop tier's enrolment, sign-in and package cases, beside scripts/test-desktop-profile.sh:
#   - sign-in (OIDC) does not start on the published demo admin token; local mode still needs none
#   - an install with Docker stopped says so, registers the converge job, and the job mints the key later
#   - build-desktop-package.sh --rpm builds the .rpm on a host with no dpkg-deb, or fails
#
# No docker, no network, no root: docker, curl, id, chown and systemctl are stubs on a private PATH, and
# install.sh runs from a copy whose /etc and /var paths point into the scratch directory.
#
# Usage: scripts/test-desktop-install.sh
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DESK="${ROOT}/deploy/desktop"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK:?}"' EXIT
fail() { echo "test-desktop-install: FAIL: $*" >&2; exit 1; }
last() { tail -"${2:-1}" "$1" | tr '\n' ' '; }

# stubs DIR — docker answers from the word in DIR/docker-is and logs its argv; the rest do nothing real.
stubs() {
  mkdir -p "$1/bin"
  cat > "$1/bin/docker" <<STUB
#!/usr/bin/env bash
echo "\$*" >> "$1/docker.log"
is="\$(cat "$1/docker-is")"
case "\$1" in
  info) [ "\$is" != stopped ] ;;
  run) [ "\$is" = up ] && echo AGE-SECRET-KEY-1STUB ;;
  compose) [ "\${2:-}" != version ] || echo 2.30.0 ;;
esac
STUB
  printf '#!/usr/bin/env bash\necho "$*" >> "%s/systemctl.log"\n' "$1" > "$1/bin/systemctl"
  printf '#!/usr/bin/env bash\n[ "${1:-}" = -u ] && [ -n "${STUB_ROOT:-}" ] && { echo 0; exit 0; }\nexec /usr/bin/id "$@"\n' > "$1/bin/id"
  printf '#!/usr/bin/env bash\necho Linux\n' > "$1/bin/uname"
  for s in curl chown; do printf '#!/usr/bin/env bash\nexit 0\n' > "$1/bin/${s}"; done
  chmod +x "$1/bin/"*
  echo up > "$1/docker-is"; : > "$1/docker.log"; : > "$1/systemctl.log"
}
launch() { # DIR MANAGED_DIR SUBCOMMAND — the real launcher against the stubs
  env -u WARDYN_ADMIN_TOKEN -u WARDYN_OIDC_ISSUER -u WARDYN_USER_DESKTOP -u WARDYN_AGE_KEY PATH="$1/bin:${PATH}" \
    DOCKER_HOST=unix:///nonexistent-desktop.sock WARDYN_MANAGED_DIR="$2" timeout 30 "${DESK}/wardyn-desktop.sh" "$3" > "$1/out.log" 2>&1
}

# ── sign-in never starts on the demo admin token ────────────────────────────
token=0123456789abcdef0123456789abcdef
signin() { # ENVELOPE_LINE SECRET_LINE -> 0 when `up` reached compose
  d="$(mktemp -d -p "${WORK}")"; stubs "${d}"; mkdir "${d}/etc"
  printf 'WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:aa\n%s\n' "$1" > "${d}/etc/wardyn.env"
  echo AGE-SECRET-KEY-1FAKE > "${d}/etc/age.key"
  if [ -n "$2" ]; then echo "$2" > "${d}/etc/secret.env"; chmod 0600 "${d}/etc/secret.env"; fi
  launch "${d}" "${d}/etc" up && grep -q ' up -d ' "${d}/docker.log"
}
for issuer in WARDYN_OIDC_ISSUER=https://idp.example/v2.0 'export WARDYN_OIDC_ISSUER="https://idp.example/v2.0"'; do
  for secret in '' WARDYN_OIDC_CLIENT_SECRET=s3cret WARDYN_ADMIN_TOKEN=demo-admin-token "WARDYN_ADMIN_TOKEN=${token%?}"; do
    if signin "${issuer}" "${secret}"; then fail "'${issuer}' started with secret.env '${secret}'"; fi
    grep -q 'sign-in (WARDYN_OIDC_ISSUER)' "${d}/out.log" || fail "'${issuer}' with secret.env '${secret}' was refused without naming why: $(last "${d}/out.log")"
    if grep -q ' up -d ' "${d}/docker.log"; then fail "'${issuer}' with secret.env '${secret}' reached compose up"; fi
  done
  signin "${issuer}" "WARDYN_ADMIN_TOKEN=${token}" || fail "'${issuer}' with a real admin token was refused: $(last "${d}/out.log")"
done
if signin '# envelope' WARDYN_OIDC_ISSUER=https://idp.example/v2.0; then fail "an issuer from secret.env started with no admin token"; fi
signin WARDYN_LOCAL_MODE=true '' || fail "local mode now needs an admin token: $(last "${d}/out.log")"
signin WARDYN_OIDC_ISSUER= '' || fail "an empty issuer now needs an admin token: $(last "${d}/out.log")"
echo "test-desktop-install: sign-in refuses the demo admin token PASS"

# ── a first install with Docker stopped is finished by the converge job ─────
enrol() { # DIR — install.sh, its system paths under DIR
  env -u DOCKER_HOST -u WARDYN_DOCKER_SOCK STUB_ROOT=1 PATH="$1/bin:${PATH}" WARDYN_INSTALL_IMAGE="ghcr.io/example/wardynd@sha256:bb" \
    timeout 30 bash "$1/deploy/desktop/install.sh" > "$1/out.log" 2>&1
}
for cause in stopped no-image; do
  d="${WORK}/enrol-${cause}"; stubs "${d}"
  mkdir -p "${d}/deploy/desktop" "${d}/scripts/lib" "${d}/etc/systemd/system" "${d}/etc/logrotate.d" "${d}/var/log"
  cp "${DESK}"/wardyn* "${d}/deploy/desktop/"; cp "${ROOT}/scripts/lib/common.sh" "${d}/scripts/lib/"
  sed -e "s#/etc/#${d}/etc/#g" -e "s#/var/log/#${d}/var/log/#g" "${DESK}/install.sh" > "${d}/deploy/desktop/install.sh"
  if grep -nE "(^|[^a-zA-Z0-9./_-])/(etc|var)/" "${d}/deploy/desktop/install.sh"; then fail "the scratch copy of install.sh still names a system path"; fi
  managed="${d}/etc/wardyn"
  echo "${cause}" > "${d}/docker-is"
  if enrol "${d}"; then fail "install.sh (${cause}) exited 0 with no age.key"; fi
  grep -q 'enrolment is INCOMPLETE' "${d}/out.log" || fail "install.sh (${cause}) did not say the enrolment is incomplete: $(last "${d}/out.log" 3)"
  if grep -q 'install.sh: done' "${d}/out.log"; then fail "install.sh (${cause}) reported done"; fi
  grep -qx 'enable --now wardyn.timer' "${d}/systemctl.log" || fail "install.sh (${cause}) registered no converge job, so starting Docker later recovers nothing"
  [ ! -e "${managed}/age.key" ] || fail "install.sh (${cause}) left an age.key: $(cat "${managed}/age.key")"

  # The converge tick: still incomplete while the cause lasts, then minted with the same image and up.
  printf 'WARDYN_LOCAL_MODE=true\n' > "${managed}/wardyn.env"
  if launch "${d}" "${managed}" up; then fail "the converge job (${cause}) went on with no age.key"; fi
  if launch "${d}" "${managed}" down; then fail "down (${cause}) went on with no age.key"; fi
  [ ! -e "${managed}/age.key" ] || fail "the converge job (${cause}) wrote an age.key it did not mint"
  echo up > "${d}/docker-is"; : > "${d}/docker.log"
  launch "${d}" "${managed}" up || fail "the converge job (${cause}) did not finish the enrolment: $(last "${d}/out.log" 3)"
  grep -qx 'run --rm ghcr.io/example/wardynd@sha256:bb -gen-age-key' "${d}/docker.log" || fail "the retry did not mint with the image install.sh was given: $(grep '^run' "${d}/docker.log")"
  grep -qx AGE-SECRET-KEY-1STUB "${managed}/age.key" || fail "the retry wrote no age.key"
  [ "$(stat -c %a "${managed}/age.key" 2>/dev/null || stat -f %Lp "${managed}/age.key")" = 600 ] || fail "the retry's age.key is not 0600"
  grep -q ' up -d ' "${d}/docker.log" || fail "the retry minted a key and did not bring the stack up"

  # A key lost later is never replaced by the job: that would orphan every stored secret.
  mv "${managed}/age.key" "${d}/lost.key"
  if launch "${d}" "${managed}" up; then fail "the converge job replaced an age.key that was lost after enrolment"; fi
  [ ! -e "${managed}/age.key" ] || fail "the converge job minted a new age.key over a lost one"
  enrol "${d}" || fail "install.sh run again with Docker up failed: $(last "${d}/out.log" 3)"
  { [ -s "${managed}/age.key" ] && [ ! -e "${managed}/age.key.pending" ]; } || fail "install.sh run again left no key, or its pending marker"
done
echo "test-desktop-install: enrolment with Docker stopped PASS"

# ── --rpm builds an .rpm or fails ───────────────────────────────────────────
# A PATH with this host's tools but no dpkg-deb, and a docker that writes the .rpm unless told not to.
p="${WORK}/pkg"; mkdir -p "${p}/bin" "${p}/out"
for tool in bash sh env git tar gzip sed find grep awk mktemp mkdir chmod basename dirname ls head cat rm; do
  ln -s "$(command -v "${tool}")" "${p}/bin/${tool}"
done
cat > "${p}/bin/go" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  env) echo amd64 ;;
  build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; exit 0; }; shift; done ;;
esac
STUB
cat > "${p}/bin/docker" <<STUB
#!/usr/bin/env bash
for a in "\$@"; do case "\$a" in *:/src/wardyn-desktop.spec:ro) cat "\${a%:/src/*}" > "${p}/spec" ;; esac; done
[ -e "${p}/no-rpm" ] || echo rpm > "${p}/out/wardyn-desktop-0.0.0~test-1.x86_64.rpm"
STUB
chmod +x "${p}/bin/go" "${p}/bin/docker"
package() { PATH="${p}/bin" "${ROOT}/scripts/build-desktop-package.sh" --version 0.0.0-test --out "${p}/out" "$@" > "${p}/log" 2>&1; }
package || fail "the tarball build failed on a host with no dpkg-deb: $(last "${p}/log" 3)"
package --rpm || fail "--rpm failed on a host with docker and no dpkg-deb: $(last "${p}/log" 3)"
[ -s "${p}/out/wardyn-desktop-0.0.0~test-1.x86_64.rpm" ] || fail "--rpm on a host with no dpkg-deb exited 0 without an .rpm: $(last "${p}/log" 3)"
: > "${p}/no-rpm"
if package --rpm; then fail "--rpm exited 0 on an earlier build's .rpm"; fi
grep -q 'rpm build failed' "${p}/log" || fail "--rpm with no .rpm built failed without saying so: $(last "${p}/log" 3)"
# The .rpm's post-install passes install.sh's status on, so rpm reports a failed enrolment.
post="$(sed -n '/^%post$/,/^%preun$/p' "${p}/spec" | grep -v '^[#%]' | sed '/^$/d')"
[ "${post}" = /usr/local/lib/wardyn/deploy/desktop/install.sh ] || fail "the .rpm %post hides install.sh's status: ${post}"
echo "test-desktop-install: --rpm PASS"

echo "test-desktop-install: self-test PASS"
