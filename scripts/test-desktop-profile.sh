#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# No-docker, no-network honesty checks for the desktop tier's install lane
# (deploy/desktop/). Catches the failure modes that pass a code review but
# break the actual laptop install: a var the example envelope sets that
# docs/ENV.md never documents (DESKTOP.md's own promise — "Every variable ...
# already exists and is already documented"), a policy path that has drifted
# from the MDM file table, a plist that isn't valid XML, an install script
# with a syntax error. Daemon-free by construction — see Makefile test-scripts.
#
# Usage: scripts/test-desktop-profile.sh
set -euo pipefail
. "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DESK_DIR="${REPO_ROOT}/deploy/desktop"
ENV_MD="${REPO_ROOT}/docs/ENV.md"

fail() { echo "test-desktop-profile: FAIL: $*" >&2; exit 1; }

# Sections 1-3 run over EVERY shipped envelope variant, not just the a-prime
# one. They used to read a single hardcoded wardyn.env.example, so the m-prime
# (member-mode) envelope would have shipped with no syntax check, no ENV.md
# parity check and no policy-path check — while still printing PASS.
#
# The glob is `wardyn.env*.example`, NOT `*.env.example`: the m-prime file is
# named wardyn.env.m-prime.example, which does NOT end in `.env.example`. The
# narrower glob would match only the a-prime file, iterate once, skip m-prime
# entirely, and still pass — which is the exact hole this loop exists to close.
# The count assertion below is what makes that unfixable by a later rename.
shopt -s nullglob
ENV_EXAMPLES=("${DESK_DIR}"/wardyn.env*.example)
shopt -u nullglob
[ "${#ENV_EXAMPLES[@]}" -ge 2 ] \
  || fail "expected at least 2 envelope variants under ${DESK_DIR} (a-prime + m-prime), found ${#ENV_EXAMPLES[@]}: ${ENV_EXAMPLES[*]:-<none>}. A variant that the glob misses is a variant with NO syntax, parity or policy-path check."

for ENV_EXAMPLE in "${ENV_EXAMPLES[@]}"; do
ENV_NAME="$(basename "${ENV_EXAMPLE}")"

# ── 1. wardyn.env.example parses as shell/env syntax ────────────────────────
# Every uncommented, non-blank line must be a bare KEY=VALUE assignment (what
# an MDM env-rendering step and `docker compose --env-file` both expect) —
# catches a stray shell-ism (export, quotes MDM won't strip, a heredoc) that
# would silently corrupt every device's envelope.
[ -f "${ENV_EXAMPLE}" ] || fail "${ENV_EXAMPLE} not found"
bad_lines="$(grep -vE '^\s*(#.*)?$' "${ENV_EXAMPLE}" | grep -vE '^[A-Za-z_][A-Za-z0-9_]*=' || true)"
[ -z "${bad_lines}" ] || fail "${ENV_NAME} has non-KEY=VALUE lines:
${bad_lines}"

# ── 2. every var it SETS (uncommented) is a real documented var ─────────────
# DESKTOP.md's own claim: "There is NOTHING NEW here ... already documented in
# docs/ENV.md". A var present here but absent from ENV.md is either a typo an
# operator would silently misconfigure, or an env-doc gap — either way, this
# is the guard that catches it before a device ships it.
[ -f "${ENV_MD}" ] || fail "${ENV_MD} not found"
vars="$(grep -oE '^[A-Za-z_][A-Za-z0-9_]*=' "${ENV_EXAMPLE}" | tr -d '=' | sort -u)"
[ -n "${vars}" ] || fail "${ENV_NAME} set no variables — parsing regressed"
missing=""
while IFS= read -r v; do
  grep -qE "\`${v}\`" "${ENV_MD}" || missing="${missing}${v}\n"
done <<<"${vars}"
[ -z "${missing}" ] || fail "vars set in ${ENV_NAME} but not documented in docs/ENV.md:
$(printf '%b' "${missing}")"

# ── 2b. every var it SETS is actually FORWARDED to wardynd by compose ───────
# Section 2 proves the var is DOCUMENTED. That is not the same as reaching the
# daemon: the desktop stack is `docker compose --env-file wardyn.env ...` over
# deploy/compose/docker-compose.yaml, and compose passes a variable into the
# container ONLY if that file's `environment:` block lists it. An envelope key
# with no forward is silently inert — the file MDM ships says the posture is on
# and wardynd never sees it. That is how WARDYN_USER_DESKTOP (every m' laptop
# booting as the plain admin-token tier, every member host mount refused) and
# WARDYN_EGRESS_SECOND_HUMAN (the four-eyes egress gate OFF where the envelope
# claims it on) both shipped: two High config-drift findings, one missing
# mechanism. Sections 1-3 all passed on them, which is why this one exists.
#
# The exemptions are the vars compose consumes during INTERPOLATION rather than
# forwarding — a host port mapping and the wardynd image tag. Neither has, or
# wants, a reader inside the container (cmd/wardynd/envdoc_guard_test.go's
# envDocShellOnly says the same thing from the Go side). Anything else added
# here is a var that needs a forward, not an exemption.
COMPOSE_YAML="${REPO_ROOT}/deploy/compose/docker-compose.yaml"
[ -f "${COMPOSE_YAML}" ] || fail "${COMPOSE_YAML} not found"
unforwarded=""
while IFS= read -r v; do
  case "${v}" in
    WARDYN_UP_PORT|WARDYN_WARDYND_IMAGE) continue ;;  # compose-interpolation only, never forwarded
  esac
  grep -qE "^[[:space:]]+${v}:[[:space:]]" "${COMPOSE_YAML}" || unforwarded="${unforwarded}${v}\n"
done <<<"${vars}"
[ -z "${unforwarded}" ] || fail "vars set in ${ENV_NAME} that deploy/compose/docker-compose.yaml never forwards to wardynd — the envelope claims a posture the daemon never sees. Add each to the wardynd service's environment: block as \${VAR:-<docs/ENV.md default>}, or (only if compose itself consumes it during interpolation) to this check's exemption list:
$(printf '%b' "${unforwarded}")"

# ── 3. the policy path resolves per the MDM file table ──────────────────────
policy_line="$(grep -E '^WARDYN_DEFAULT_POLICY=' "${ENV_EXAMPLE}" || true)"
[ -n "${policy_line}" ] || fail "WARDYN_DEFAULT_POLICY not set in ${ENV_NAME}"
policy_val="${policy_line#WARDYN_DEFAULT_POLICY=}"
[ "${policy_val}" = "/etc/wardyn/policy.json" ] || fail "${ENV_NAME}: WARDYN_DEFAULT_POLICY='${policy_val}', want /etc/wardyn/policy.json (docs/DESKTOP.md 'The MDM file table')"
grep -q '/etc/wardyn/policy.json' "${REPO_ROOT}/docs/DESKTOP.md" \
  || fail "docs/DESKTOP.md no longer mentions /etc/wardyn/policy.json — the MDM file table and the example envelope have drifted apart"

done

# ── 4. the included stack still mounts that managed dir, and the desktop
#       entrypoint still sets it ────────────────────────────────────────────
# The mount lives in the INCLUDED file, not the desktop one: re-declaring
# services.wardynd beside an `include:` that already declares it is a collision
# older Compose refuses outright ("conflicts with imported resource"), which
# broke the desktop-envelope CI job while passing on a newer local Compose.
grep -qE '^\s*-\s*\$\{WARDYN_MANAGED_DIR:-[^}]+\}:/etc/wardyn:ro\s*$' "${REPO_ROOT}/deploy/compose/docker-compose.yaml" \
  || fail "deploy/compose/docker-compose.yaml no longer bind-mounts \${WARDYN_MANAGED_DIR}:/etc/wardyn:ro — WARDYN_DEFAULT_POLICY would point at a path the container can't see"
grep -qE '^\s*export\s+WARDYN_MANAGED_DIR=' "${DESK_DIR}/wardyn-desktop.sh" \
  || fail "deploy/desktop/wardyn-desktop.sh no longer exports WARDYN_MANAGED_DIR — the managed dir would mount as the empty default"
grep -qE '^\s*-\s*\.\./compose/docker-compose\.yaml\s*$' "${DESK_DIR}/docker-compose.yaml" \
  || fail "deploy/desktop/docker-compose.yaml no longer includes ../compose/docker-compose.yaml — it would no longer be a configuration of the same stack"
if grep -qE '^\s*services:\s*$' "${DESK_DIR}/docker-compose.yaml"; then
  fail "deploy/desktop/docker-compose.yaml re-declares services: beside its include: — that collides with the imported stack on older Compose (services.wardynd conflicts with imported resource)"
fi

# The tier publishes only the console, the SSH port and the build registry (5010),
# which the host daemon pulls a finished devcontainer build from. The base stack
# also maps Postgres 5432 and the UI relay 8081 on loopback, which fails
# `compose up` on a laptop already running its own Postgres or Metro (#2165).
if awk '/^  [a-z]/ {svc=$1} svc=="registry:" && /ports:/ {found=1} END {exit !found}' "${DESK_DIR}/docker-compose.ports.yaml"; then
  fail "deploy/desktop/docker-compose.ports.yaml changes the registry's ports: with 127.0.0.1:5010 gone, every devcontainer build fails when the host daemon pulls its result"
fi
if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  pub="$(docker compose --env-file "${DESK_DIR}/wardyn.env.example" -f "${DESK_DIR}/docker-compose.yaml" config 2>/dev/null | awk '/published:/ {gsub(/"/, "", $2); print $2}' | sort -n | tr '\n' ' ')"
  [ "${pub}" = "2222 5010 8080 " ] \
    || fail "the desktop compose config publishes host ports [${pub}], want exactly [2222 5010 8080]: the Postgres and UI-relay publishes must stay dropped (deploy/desktop/docker-compose.ports.yaml)"
fi

# ── install.sh refuses --purge without --uninstall (#2171) ─────────────────
# The refusal sits before the root check, so this runs unprivileged.
purge_out="$(bash "${DESK_DIR}/install.sh" --purge 2>&1)" && purge_rc=0 || purge_rc=$?
{ [ "${purge_rc}" -ne 0 ] && grep -q -- '--purge only works with --uninstall' <<<"${purge_out}"; } \
  || fail "install.sh --purge without --uninstall must refuse with '--purge only works with --uninstall' (rc=${purge_rc}): ${purge_out}"

# ── the packages require the compose plugin, not just a docker binary (#2183) ─
grep -qE '^Depends: .*docker-compose-plugin \(>= 2\.24\.4\) \| docker-compose-v2 \(>= 2\.24\.4\)' "${REPO_ROOT}/scripts/build-desktop-package.sh" \
  || fail "the .deb Depends no longer requires the Docker Compose v2 plugin; wardyn-desktop.sh runs 'docker compose'"
grep -qE '^Requires:\s+\(docker-compose-plugin >= 2\.24\.4 or docker-compose >= 2\.24\.4\)' "${REPO_ROOT}/scripts/build-desktop-package.sh" \
  || fail "the .rpm Requires no longer names the Docker Compose v2 plugin"
grep -q "docker compose version" "${DESK_DIR}/install.sh" \
  || fail "install.sh no longer preflights 'docker compose version'; a host without the plugin registers a converge job that fails every tick"

# ── the Compose floor is 2.24.4, enforced (#2165) ───────────────────────────
# `!override` replaces a list from 2.24.4; 2.24.0 merges it and still publishes
# 5432 and 8081. Drives the REAL compose_too_old() from install.sh against a
# stub `docker` that reports each version; the launcher must carry the same check.
fn="$(sed -n '/^compose_too_old() {/,/^}/p' "${DESK_DIR}/install.sh")"
[ -n "${fn}" ] || fail "could not extract compose_too_old() from install.sh"
eval "${fn}"
docker() { printf '%s\n' "${STUB_COMPOSE_VERSION}"; }
for v in v2.24.0 2.24.3 2.23.9 1.29.2 v2.9.0; do
  STUB_COMPOSE_VERSION="${v}"; compose_too_old || fail "compose_too_old accepted Compose ${v}, which is below the 2.24.4 floor"
done
for v in 2.24.4 v2.24.4-desktop.1 2.24.10 2.30.1 3.0.0 "" unknown; do
  STUB_COMPOSE_VERSION="${v}"; compose_too_old && fail "compose_too_old refused '${v}'; it is at or above the floor or unparseable"
done
unset -f docker
grep -q 'compose_too_old' "${DESK_DIR}/install.sh" && grep -q 'compose_too_old &&' "${DESK_DIR}/wardyn-desktop.sh" \
  || fail "install.sh and wardyn-desktop.sh must both refuse a Compose older than 2.24.4"

# ── 5. the plist is valid XML ────────────────────────────────────────────────
PLIST="${DESK_DIR}/com.wardyn.daemon.plist"
[ -f "${PLIST}" ] || fail "${PLIST} not found"
if command -v xmllint >/dev/null 2>&1; then
  xmllint --noout "${PLIST}" || fail "${PLIST} is not valid XML (xmllint)"
else
  python3 -c "import xml.dom.minidom as m; m.parse('${PLIST}')" || fail "${PLIST} is not valid XML (python3 xml.dom.minidom)"
fi
grep -q '__WARDYN_DESKTOP_SH__' "${PLIST}" || fail "${PLIST} lost its install.sh placeholder (__WARDYN_DESKTOP_SH__) — install.sh's sed substitution would silently no-op"

# ── 6. install.sh and wardyn-desktop.sh: syntax, and shellcheck if present ──
for f in install.sh wardyn-desktop.sh; do
  s="${DESK_DIR}/${f}"
  [ -x "${s}" ] || fail "${s} missing or not executable"
  bash -n "${s}" || fail "${s} failed bash -n"
  if command -v shellcheck >/dev/null 2>&1; then
    shellcheck "${s}" || fail "${s} failed shellcheck"
  fi
done


# ── 7. the m-prime (member-mode) envelope's own invariants ──────────────────
# Sections 1-3 prove it PARSES and that every var it sets is documented. Those
# would pass on a file that merely mentions the right variable names. These
# check what the profile actually MEANS, which is what an MDM copies fleet-wide.
MPRIME="${DESK_DIR}/wardyn.env.m-prime.example"
[ -f "${MPRIME}" ] || fail "${MPRIME} not found — the member-mode profile docs/DESKTOP.md documents has no shipped envelope"


# (a) It is actually member mode, with SSO. Either half alone is not m'.
[ "$(env_get "${MPRIME}" WARDYN_USER_DESKTOP)" = "true" ] \
  || fail "m-prime envelope does not set WARDYN_USER_DESKTOP=true"
[ "$(env_get "${MPRIME}" WARDYN_LOCAL_MODE)" = "false" ] \
  || fail "m-prime envelope must set WARDYN_LOCAL_MODE=false — a configured issuer plus explicit local mode is refused at boot, and would silently disable the SSO RBAC that makes this profile mean anything"
[ -n "$(env_get "${MPRIME}" WARDYN_OIDC_ISSUER)" ] \
  || fail "m-prime envelope sets no WARDYN_OIDC_ISSUER — OIDC is mandatory on m', it is the only thing authenticating the member"
grep -qE '^WARDYN_OIDC_EMAIL_DOMAINS=$' "${MPRIME}" \
  || fail "m-prime envelope must set WARDYN_OIDC_EMAIL_DOMAINS= (empty): unset, compose keeps the demo's wardyn.local allowlist and every Entra sign-in is refused"

# (b) The member can actually mount their own project directory. Unset means
#     "members may not mount host directories at all", which turns off the one
#     power m' exists to add.
roots="$(env_get "${MPRIME}" WARDYN_USER_WORKSPACE_ROOTS)"
[ -n "${roots}" ] \
  || fail "m-prime envelope leaves WARDYN_USER_WORKSPACE_ROOTS unset — members may then mount NOTHING, which is the one power m' exists to add"

# (c) ...and those roots are NARROW. `/` or a home directory leaves the dotfile
#     deny-list as the only thing between a member and the operator's ~/.ssh,
#     ~/.aws and ~/.claude — and wardynd logs that at boot and starts anyway.
#     Arm (i) of A5's acceptance (a member is refused a mount outside the roots)
#     cannot catch this: it is a property of the FILE MDM copies, not of the
#     running daemon.
IFS=',' read -r -a _roots <<< "${roots}"
for r in "${_roots[@]}"; do
  r="$(echo "${r}" | tr -d '[:space:]')"
  [ -n "${r}" ] || continue
  case "${r}" in
    /|/root|/home|/Users|/home/|/Users/|'$HOME'|'~')
      fail "m-prime WARDYN_USER_WORKSPACE_ROOTS contains '${r}' — a root that wide leaves the dotfile deny-list as the ONLY thing between a member and the operator's credentials. MDM copies this file to every laptop." ;;
  esac
  case "${r}" in
    /*) ;;
    *) fail "m-prime WARDYN_USER_WORKSPACE_ROOTS entry '${r}' is not an absolute path (docs/ENV.md: CSV of absolute paths)" ;;
  esac
done

# (d) The admin token must NOT be in this 0644 file. compose falls back to the
#     PUBLISHED literal `demo-admin-token`, which wardynd refuses to start
#     member mode with (validateMemberModePosture), so an omitted token is a
#     stack that does not come up. It belongs in secret.env at 0600.
if grep -qE '^WARDYN_ADMIN_TOKEN=' "${MPRIME}"; then
  fail "m-prime envelope SETS WARDYN_ADMIN_TOKEN in the 0644 wardyn.env — it must ship in /etc/wardyn/secret.env at 0600"
fi
grep -q 'secret\.env' "${MPRIME}" \
  || fail "m-prime envelope never names secret.env — the admin token and the OIDC client secret have no stated delivery file, and the compose default is a PUBLISHED token"
grep -q 'WARDYN_ADMIN_TOKEN' "${MPRIME}" \
  || fail "m-prime envelope never mentions WARDYN_ADMIN_TOKEN at all — an operator following it ships the published demo-admin-token to every laptop"

# (e) The org control-plane hybrid posture (issue #105) is NAMED, so an
#     operator wiring a device to an org control plane has both var names to
#     find. grep for the NAME, not env_get: env_get only reads UNCOMMENTED
#     assignments, and (f) below asserts this one must NOT be uncommented.
grep -q 'WARDYN_ORG_URL' "${MPRIME}" \
  || fail "m-prime envelope never mentions WARDYN_ORG_URL — an operator wiring this device to an org control plane has no pointer to the hybrid posture (issue #105, validateHybridPosture in cmd/wardynd/boot_posture.go)"
grep -q 'WARDYN_ORG_ENROLMENT_TOKEN' "${MPRIME}" \
  || fail "m-prime envelope never mentions WARDYN_ORG_ENROLMENT_TOKEN — an operator has no pointer to where the device's enrolment token ships (secret.env)"

# (f) ...and it must stay COMMENTED. Section 2b's vars-forwarded loop and
#     compose's own vars-set check only ever look at UNCOMMENTED `^VAR=`
#     lines, so an uncommented WARDYN_ORG_URL here would silently make every
#     laptop that copies this file hybrid — a posture m' does not default to.
if grep -qE '^WARDYN_ORG_URL=' "${MPRIME}"; then
  fail "m-prime envelope SETS WARDYN_ORG_URL uncommented — it must stay a commented example, or every fleet that copies this file becomes hybrid by default (issue #105)"
fi
if grep -qE '^WARDYN_ORG_ENROLMENT_TOKEN=' "${MPRIME}"; then
  fail "m-prime envelope SETS WARDYN_ORG_ENROLMENT_TOKEN uncommented in the 0644 wardyn.env — it must ship in /etc/wardyn/secret.env at 0600, and only as a commented pointer here"
fi

# ── 7b. the listeners the tier's own promise depends on ────────────────────
# Both listener vars default to EMPTY in the included stack, and empty means
# off — no listener, not even a generated host key. The compose topology
# publishes 127.0.0.1:2222 and :8081 regardless, so an envelope that sets
# neither ships PUBLISHED PORTS THAT REFUSE EVERY CONNECTION while
# docs/DESKTOP.md promises the developer reaches a governed sandbox from their
# own terminal. Phase A used to touch no listener and Phase B no envelope, so
# nothing joined them: that seam is what this asserts.
for f in "${ENV_EXAMPLES[@]}"; do
  grep -qE '^WARDYN_SSH_LISTEN=' "${f}" \
    || fail "$(basename "${f}") sets no WARDYN_SSH_LISTEN — compose still publishes 2222, so the tier ships a port that refuses every connection and `wardyn run ssh` does not answer"
  grep -qE '^WARDYN_SSH_ADVERTISE=' "${f}" \
    || fail "$(basename "${f}") sets no WARDYN_SSH_ADVERTISE — the console's 'Attach from your terminal' pane then prints no usable ssh command"
done

# ── 7c. every envelope pins BOTH images, by DIGEST ─────────────────────────
# Presence is asserted as hard as the format. A check that only validates the
# VALUE passes vacuously on an unset variable — which is the exact defect here:
# deploy/desktop/ set WARDYN_PROXY_IMAGE nowhere, so the base compose file
# handed wardynd `wardyn/wardyn-proxy:local`, a ref no laptop can resolve, and
# EVERY run's egress sidecar was unresolvable. The stack still reached healthy
# and the console still loaded; the first RUN was the first symptom.
#
# Digest, not tag: publish-image.yml pushes wardynd:latest on every push to
# main, so a mutable tag has managed laptops tracking tip-of-main, unreleased,
# several times a day, on a 300s timer.
for f in "${ENV_EXAMPLES[@]}"; do
  n="$(basename "${f}")"
  for v in WARDYN_WARDYND_IMAGE WARDYN_PROXY_IMAGE; do
    val="$(grep -E "^${v}=" "${f}" | tail -1 | cut -d= -f2-)"
    [ -n "${val}" ] \
      || fail "${n} does not set ${v} — the launcher then falls back to a mutable tag (wardynd) or to wardyn/wardyn-proxy:local, which no laptop can pull, making every run's egress sidecar unresolvable"
    case "${val}" in
      *@sha256:*) ;;
      *) fail "${n}: ${v}='${val}' is not digest-pinned — a mutable tag means a rebuild upstream silently changes what every laptop runs, on a 300s timer" ;;
    esac
  done
done

# ── 8. no envelope pins an image this project does not publish ─────────────
# release.yml's publish matrix is wardynd, wardyn-proxy, agent-base,
# agent-codex-cli, agent-aws-sso. agent-claude-code is NOT in it — 0.6.2 stopped
# publishing it (it bundles a vendor CLI whose terms are not readable from
# inside the image) and agent-base ships in its place. An envelope naming it
# points every managed laptop at a registry 404, which is what
# wardyn.env.example did for three releases.
#
# Keyed on the ghcr ref, so a LOCAL build (`make agent-images` ->
# wardyn/agent-claude-code:local) that an operator deliberately points at is
# still allowed — that is the supported way to get the vendor CLI.
for f in "${ENV_EXAMPLES[@]}"; do
  if grep -qE 'ghcr\.io/[^"]*/agent-claude-code' "${f}"; then
    fail "$(basename "${f}") pins ghcr.io/.../agent-claude-code, which this project does NOT publish (release.yml's matrix ships agent-base in its place) — every device would 404. Use agent-base, or a locally-built ref."
  fi
done

# ── 9. the Linux/systemd lane ──────────────────────────────────────────────
# deploy/desktop/install.sh hard-refused every non-Darwin host, so the tier had
# no Linux path at all. These assert the units exist, still carry the
# placeholder install.sh's sed looks for, and — where systemd is present —
# actually parse.
UNIT="${DESK_DIR}/wardyn.service"
TIMER="${DESK_DIR}/wardyn.timer"
[ -f "${UNIT}" ]  || fail "${UNIT} not found — the Linux converge job has no unit"
[ -f "${TIMER}" ] || fail "${TIMER} not found — wardyn.service is a oneshot; without the timer nothing ever fires it"
if grep -qE '^(Requires|Wants|BindsTo)=.*wardyn\.service' "${TIMER}"; then
  fail "${TIMER} pulls in wardyn.service when the timer starts — a second converge at boot beside OnBootSec"
fi

grep -q '__WARDYN_DESKTOP_SH__' "${UNIT}" \
  || fail "${UNIT} lost its install.sh placeholder (__WARDYN_DESKTOP_SH__) — install.sh's sed would silently no-op and ExecStart would point at nothing"
# The plist's RunAtLoad + StartInterval 300 has to survive the translation, or
# the two platforms converge on different schedules.
grep -q '^OnBootSec=' "${TIMER}"       || fail "${TIMER} sets no OnBootSec — the launchd side converges at load (RunAtLoad); Linux must too"
grep -q '^OnUnitActiveSec=300' "${TIMER}" || fail "${TIMER} does not re-assert every 300s — the plist's StartInterval is 300, and the two platforms must not drift"
grep -q '^Type=oneshot' "${UNIT}"      || fail "${UNIT} is not Type=oneshot — 'wardyn-desktop.sh up' converges and exits, and a Restart= would fight the timer"
grep -q '^User=root' "${UNIT}"         || fail "${UNIT} does not run as root — it reads /etc/wardyn/age.key (0600) and must match the macOS LaunchDaemon"

# install.sh must actually branch, not just stop refusing Linux.
DESK_INSTALL="${DESK_DIR}/install.sh"
# Anchored on the ENABLE, not the string: "wardyn.timer" also appears in the
# uninstall path and in the destination path, so a bare match survives deleting
# the registration entirely.
grep -q 'systemctl enable --now wardyn.timer' "${DESK_INSTALL}" \
  || fail "${DESK_INSTALL} never ENABLES wardyn.timer — the Linux branch would install unit files that nothing ever fires"
grep -q 'chown root:root' "${DESK_INSTALL}" \
  || fail "${DESK_INSTALL} has no root:root chown for the Linux units — 'wheel' does not exist on Debian/Ubuntu and would hard-fail under set -euo pipefail"
# Same: "--uninstall" appears in the usage header and the closing hints, so
# match the DISPATCH that makes it do anything.
grep -q 'MODE=uninstall' "${DESK_INSTALL}" \
  || fail "${DESK_INSTALL} has no uninstall dispatch (grep -rn uninstall deploy/ used to return nothing at all)"
grep -q 'down --purge' "${DESK_INSTALL}" \
  || fail "${DESK_INSTALL}'s uninstall cannot purge — the age.key/volume decision has no implementation"

# ...and if this host runs systemd, the RENDERED units must parse.
if command -v systemd-analyze >/dev/null 2>&1; then
  _t="$(mktemp -d)"
  sed "s#__WARDYN_DESKTOP_SH__#${DESK_DIR}/wardyn-desktop.sh#" "${UNIT}" > "${_t}/wardyn.service"
  cp "${TIMER}" "${_t}/wardyn.timer"
  # Keep only lines about our two units; the host's own units warn too, and
  # which ones changes with the runner image (ubuntu-26.04's systemd flags
  # CPUAccounting= in xfs_scrub and walinuxagent units).
  # CAPTURE, THEN MATCH — never `grep | grep -q` under `pipefail`: `grep -q`
  # exits on its first match while systemd-analyze/the upstream grep are still
  # writing, the upstream takes SIGPIPE, and pipefail reports the pipeline
  # failed even on a clean (matching) verdict.
  # A nonzero status fails on its own, whatever it printed: a verifier that could not start names
  # neither unit.
  _verify_rc=0
  _verify_out="$(systemd-analyze verify "${_t}/wardyn.service" "${_t}/wardyn.timer" 2>&1)" || _verify_rc=$?
  _verify_warnings="$(grep -E 'wardyn\.(service|timer)' <<<"${_verify_out}" || true)"
  if [[ ${_verify_rc} -eq 0 ]] && ! grep -q . <<<"${_verify_warnings}"; then
    :  # status 0 and no line about our units => clean
  else
    if [[ ${_verify_rc} -ne 0 ]]; then _verify_warnings="systemd-analyze verify exited ${_verify_rc}:"$'\n'"${_verify_out}"; fi
    printf '%s\n' "${_verify_warnings}" >&2
    rm -rf "${_t}"
    fail "the rendered systemd units do not verify"
  fi
  rm -rf "${_t}"
  echo "test-desktop-profile: systemd units verify"
else
  echo "test-desktop-profile: systemd-analyze absent — unit syntax not verified on this host"
fi

# ── 10. the packaging script's clean-tree guarantee ────────────────────────
# deploy/compose/.env is a real file on a maintainer's box — 0600, gitignored,
# carrying a LIVE WARDYN_AGE_KEY. If the payload is ever built by copying the
# working directory instead of exporting from git, that key ships to every
# managed laptop and every device's secret store becomes decryptable by anyone
# holding the package. docs/DESKTOP.md says age.key travels "never via MDM".
PKGR="${REPO_ROOT}/scripts/build-desktop-package.sh"
[ -x "${PKGR}" ] || fail "${PKGR} missing or not executable"
grep -qF 'git archive "${COMMIT}"' "${PKGR}" \
  || fail "${PKGR} no longer exports from git — a working-directory copy picks up deploy/compose/.env and its LIVE age key"
# Matched on the whole find EXPRESSION, not on "name '.env'" alone: that
# substring also appears in the script's own explanatory comment, so the
# narrower match stayed green with the real check deleted.
grep -qF -e "-name '.env' -o -name '*.env'" "${PKGR}" \
  || fail "${PKGR} lost the literal '.env' assertion — a bare *.env glob does NOT match a file named '.env', which is the only one this stops"
# The `deploy/` level in the payload is load-bearing: wardyn-desktop.sh computes
# REPO_ROOT as ../.. from itself, so a payload rooted at .../wardyn/desktop/
# resolves to /usr/local/lib and the wrapper dies sourcing common.sh.
# The payload carries a COMPILED Go binary, so neither package is
# arch-independent. Both were first written `Architecture: all` / `BuildArch:
# noarch`. rpmbuild refuses that outright; dpkg does NOT — and that is the worse
# failure, because an `all` .deb installs happily on arm64 and only then does the
# CLI fail to run.
grep -qF 'Architecture: ${GOARCH_PKG}' "${PKGR}" \
  || fail "${PKGR}'s .deb no longer declares a real architecture — an 'all' package ships an amd64 binary to arm64 hosts and dpkg will not stop it"
grep -qF 'BuildArch:      ${RPM_ARCH}' "${PKGR}" \
  || fail "${PKGR}'s .rpm no longer declares a real architecture"
grep -q 'PREFIX="${PAYLOAD}/usr/local/lib/wardyn"' "${PKGR}" \
  || fail "${PKGR}'s payload prefix changed — wardyn-desktop.sh's REPO_ROOT='../..' depends on the deploy/ level being present"

# The tarball is unpacked at / as root: every entry root-owned, and no './'
# entry that would re-own / itself. Built for real, with stubs for go (no
# compile) and the .deb tools.
pkg_tmp="$(mktemp -d)"
mkdir -p "${pkg_tmp}/bin" "${pkg_tmp}/out"
cat > "${pkg_tmp}/bin/go" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  env) echo amd64 ;;
  build) while [ $# -gt 0 ]; do [ "$1" = -o ] && { : > "$2"; exit 0; }; shift; done ;;
esac
STUB
printf '#!/usr/bin/env bash\nexec "$@"\n' > "${pkg_tmp}/bin/fakeroot"
printf '#!/usr/bin/env bash\ncase "$1" in --build) : > "$3" ;; --contents) echo "x ./usr/" ;; esac\n' > "${pkg_tmp}/bin/dpkg-deb"
chmod +x "${pkg_tmp}/bin/"*
PATH="${pkg_tmp}/bin:${PATH}" "${PKGR}" --version 0.0.0-test --out "${pkg_tmp}/out" >"${pkg_tmp}/log" 2>&1 \
  || { cat "${pkg_tmp}/log" >&2; fail "${PKGR} failed with stubbed go/dpkg-deb"; }
tarball="${pkg_tmp}/out/wardyn-desktop-0.0.0-test-amd64.tar.gz"
listing="$(tar --numeric-owner -tvzf "${tarball}")"
[ -n "${listing}" ] || fail "${tarball} is empty"
not_root="$(awk '$2 != "0/0"' <<<"${listing}")"
[ -z "${not_root}" ] || fail "the desktop tarball has entries not owned 0/0 — unpacked at / as root they belong to the builder's uid:
${not_root}"
# One read of the names: a `tar | grep -q` pipeline under pipefail fails whenever grep exits
# first and tar takes the SIGPIPE.
names="$(tar -tzf "${tarball}")"
if grep -qE '^\.(/|$)' <<<"${names}"; then
  fail "the desktop tarball has a './' entry — unpacked at / as root it re-owns / itself"
fi
grep -qx 'usr/local/lib/wardyn/deploy/desktop/wardyn-desktop.sh' <<<"${names}" \
  || fail "the desktop tarball no longer carries usr/local/lib/wardyn/deploy/desktop/wardyn-desktop.sh"
# The script again, in a throwaway repository: what it ships is the commit, and it refuses an age identity.
repo="${pkg_tmp}/repo"
mkdir -p "${repo}/scripts/lib" "${repo}/deploy/desktop" "${repo}/deploy/compose" "${repo}/internal/version" "${repo}/cmd/wardyn"
cp "${PKGR}" "${repo}/scripts/"
: > "${repo}/scripts/lib/common.sh"
printf '#!/bin/sh\n' > "${repo}/deploy/desktop/install.sh"
echo 'prose naming AGE-SECRET-KEY-1 or AGE-SECRET-KEY-PQ-1 carries no value' > "${repo}/deploy/compose/README.md"
echo 'const Version = "1.2.3-rc.1"' > "${repo}/internal/version/version.go"
echo committed > "${repo}/cmd/wardyn/main.go"
in_repo() { env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE git -C "${repo}" -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@"; }
commit_repo() { in_repo add -A && in_repo commit -qm fixture; }
in_repo init -q
commit_repo
echo uncommitted > "${repo}/cmd/wardyn/main.go"
echo 'const Version = "9.9.9"' > "${repo}/internal/version/version.go"
cat > "${pkg_tmp}/bin/go" <<STUB
#!/usr/bin/env bash
case "\$1" in
  env) echo amd64 ;;
  build) { echo "GOOS=\${GOOS:-}"; cat cmd/wardyn/main.go; } > "${pkg_tmp}/built"
    while [ \$# -gt 0 ]; do [ "\$1" = -o ] && { : > "\$2"; exit 0; }; shift; done ;;
esac
STUB
printf '#!/usr/bin/env bash\ncase "$1" in --build) cp "$2/DEBIAN/control" "%s"; : > "$3" ;; --contents) echo "x ./usr/" ;; esac\n' "${pkg_tmp}/control" > "${pkg_tmp}/bin/dpkg-deb"
package_repo() { env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE GOOS=darwin PATH="${pkg_tmp}/bin:${PATH}" "${repo}/scripts/build-desktop-package.sh" --out "${repo}/out" >"${pkg_tmp}/log" 2>&1; }
package_repo || { cat "${pkg_tmp}/log" >&2; fail "the desktop package build failed on a repository holding only prose about age keys"; }
[ "$(cat "${pkg_tmp}/built")" = "GOOS=linux
committed" ] || fail "the desktop CLI must be built for linux from the committed source, not the working directory: $(cat "${pkg_tmp}/built")"
[ -f "${repo}/out/wardyn-desktop-1.2.3-rc.1-amd64.tar.gz" ] || fail "the package version must be the committed one, not the working directory's"
debver="$(sed -n 's/^Version: //p' "${pkg_tmp}/control")"
[ "${debver}" = '1.2.3~rc.1' ] || fail "the .deb Version of a candidate is '${debver}', want '1.2.3~rc.1' so the final release upgrades it"
if command -v dpkg >/dev/null 2>&1; then
  dpkg --compare-versions "${debver}" lt 1.2.3 || fail "dpkg does not sort ${debver} before 1.2.3"
fi
for key in AGE-SECRET-KEY-1 AGE-SECRET-KEY-PQ-1; do
  printf '%s%058d\n' "${key}" 0 > "${repo}/deploy/compose/README.md"   # key-shaped, made up
  commit_repo
  rm -rf "${repo}/out"
  if package_repo; then fail "the desktop package build accepted a payload holding an ${key} identity"; fi
  grep -q 'a real age identity is present' "${pkg_tmp}/log" || { cat "${pkg_tmp}/log" >&2; fail "the ${key} fixture failed the build for another reason"; }
  [ -z "$(ls -A "${repo}/out")" ] || fail "a refused package build still wrote into the output directory"
done
rm -rf "${pkg_tmp}"

echo "test-desktop-profile: m-prime invariants PASS"

# The launcher is driven for real below, on stub docker and curl. The owner and mode checks on the files it reads
# are in scripts/test-desktop-envelope-trust.sh.
DESKTOP_SH="${DESK_DIR}/wardyn-desktop.sh"
[ -f "${DESKTOP_SH}" ] || fail "${DESKTOP_SH} not found"
LAUNCH_TMP="$(mktemp -d)"
trap 'rm -rf "${LAUNCH_TMP}"' EXIT

# ── #1493: the published port the launcher probes is the one compose publishes ─
#
# Compose takes WARDYN_UP_PORT from the process environment, then --env-file.
# The launcher read only the process environment, so an envelope-only port made
# it probe 8080 forever (or pass on whatever else answered there). Stubs only:
# curl records its argv, docker records its argv, neither touches a network.
f1493_run() { # MANAGED_DIR [VAR=VALUE...] -> exit code; argv logs in MANAGED_DIR
  local md="$1"; shift
  : > "${md}/curl.log"; : > "${md}/docker.log"
  printf '#!/usr/bin/env bash\necho "$*" >> "%s/curl.log"\nexit 0\n' "${md}" > "${md}/bin-curl"
  printf '#!/usr/bin/env bash\necho "$* internal_issuer=${WARDYN_OIDC_INTERNAL_ISSUER-unset}" >> "%s/docker.log"\nexit 0\n' "${md}" > "${md}/bin-docker"
  mkdir -p "${md}/bin"; mv "${md}/bin-curl" "${md}/bin/curl"; mv "${md}/bin-docker" "${md}/bin/docker"
  chmod +x "${md}/bin/curl" "${md}/bin/docker"
  printf '{}\n' > "${md}/site-config.json"; chmod 0644 "${md}/site-config.json"
  timeout 30 env -u WARDYN_UP_PORT PATH="${md}/bin:${PATH}" \
      DOCKER_HOST="unix:///nonexistent-f1493.sock" WARDYN_MANAGED_DIR="${md}" "$@" \
      "${DESKTOP_SH}" up >"${md}/out.log" 2>&1
}
f1493_fixture() { # ENVELOPE_PORT_LINE [SECRET_LINE] -> managed dir
  local md; md="$(mktemp -d -p "${LAUNCH_TMP}")"
  printf 'WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:aa\n%s\ntouch "%s/ENVELOPE_SOURCED"\n' "$1" "${md}" > "${md}/wardyn.env"
  chmod 0644 "${md}/wardyn.env"
  printf 'AGE-SECRET-KEY-1FAKE\n' > "${md}/age.key"
  if [ -n "${2:-}" ]; then printf '%s\n' "$2" > "${md}/secret.env"; chmod 0600 "${md}/secret.env"; fi
  printf '%s' "${md}"
}
f1493_probed() { head -1 "$1/curl.log"; }

# envelope only: probes the envelope's port, then applies site-config.
md="$(f1493_fixture 'WARDYN_UP_PORT=8097')"
f1493_run "${md}" || fail "launcher failed with WARDYN_UP_PORT=8097 only in the envelope (#1493): $(tail -1 "${md}/out.log")"
f1493_probed "${md}" | grep '127.0.0.1:8097/healthz' >/dev/null \
  || fail "launcher probed '$(f1493_probed "${md}")', not the envelope's port 8097 (#1493)"
grep -q 'site-config set' "${md}/docker.log" || fail "site-config was never applied with an envelope-only port (#1493)"
[ ! -e "${md}/ENVELOPE_SOURCED" ] || fail "the envelope was SOURCED as root shell code to read one value (#1493)"
# in every line form compose reads: it publishes 8097 for each of these.
for line in 'WARDYN_UP_PORT="8097"' "WARDYN_UP_PORT='8097' # ours" 'export WARDYN_UP_PORT=8097' 'WARDYN_UP_PORT = 8097 '; do
  md="$(f1493_fixture "${line}")"
  f1493_run "${md}" || fail "launcher refused '${line}', which compose publishes as 8097: $(tail -1 "${md}/out.log")"
  f1493_probed "${md}" | grep '127.0.0.1:8097/healthz' >/dev/null || fail "launcher probed '$(f1493_probed "${md}")' for '${line}'"
done
# the shell wins over the envelope.
md="$(f1493_fixture 'WARDYN_UP_PORT=8097')"
f1493_run "${md}" WARDYN_UP_PORT=8098 || fail "launcher failed with a shell WARDYN_UP_PORT (#1493)"
f1493_probed "${md}" | grep '127.0.0.1:8098/healthz' >/dev/null || fail "a shell WARDYN_UP_PORT no longer beats the envelope (#1493): $(f1493_probed "${md}")"
# a SET-but-empty process value (a blank line in secret.env under set -a) wins
# over the envelope and means 8080, because compose's ${WARDYN_UP_PORT:-8080}
# sees the shell variable first and treats empty as unset.
md="$(f1493_fixture 'WARDYN_UP_PORT=8097')"
f1493_run "${md}" WARDYN_UP_PORT= || fail "launcher failed with an empty shell WARDYN_UP_PORT (#1493)"
f1493_probed "${md}" | grep '127.0.0.1:8080/healthz' >/dev/null || fail "a set-but-empty WARDYN_UP_PORT did not resolve to 8080 as compose does (#1493): $(f1493_probed "${md}")"
# secret.env is part of the process environment, so its value wins over the envelope.
md="$(f1493_fixture 'WARDYN_UP_PORT=8097' 'WARDYN_UP_PORT=8099')"
f1493_run "${md}" || fail "launcher failed with a secret.env WARDYN_UP_PORT (#1493)"
f1493_probed "${md}" | grep '127.0.0.1:8099/healthz' >/dev/null || fail "a secret.env WARDYN_UP_PORT did not beat the envelope (#1493): $(f1493_probed "${md}")"
# neither: 8080.
md="$(f1493_fixture '# no port')"
f1493_run "${md}" || fail "launcher failed with no WARDYN_UP_PORT anywhere (#1493)"
f1493_probed "${md}" | grep '127.0.0.1:8080/healthz' >/dev/null || fail "the default port is no longer 8080 (#1493): $(f1493_probed "${md}")"
# an unusable value dies naming the key, before any probe or compose call that publishes it.
for bad in 'abc' '"abc"' '0' '65536' '80 97' '-1'; do
  md="$(f1493_fixture "WARDYN_UP_PORT=${bad}")"
  if f1493_run "${md}"; then fail "launcher accepted WARDYN_UP_PORT='${bad}' (#1493)"; fi
  grep -q 'WARDYN_UP_PORT' "${md}/out.log" || fail "launcher refused WARDYN_UP_PORT='${bad}' without naming the key (#1493)"
  [ ! -s "${md}/curl.log" ] || fail "launcher probed after refusing WARDYN_UP_PORT='${bad}' (#1493)"
done
echo "test-desktop-profile: published-port resolution PASS"

# ── #4829: site-config.json is applied when there is something to put back ──
# The docker stub plays the store: `set` copies the file in and prints it, `get` prints it. A store.next is a file
# MDM delivers while the `set` is running.
md="$(f1493_fixture '# no port')"
mkdir -p "${md}/bin"
printf '#!/usr/bin/env bash\nexit 0\n' > "${md}/bin/curl"
cat > "${md}/bin/docker" <<'DOCKER_STUB'
#!/usr/bin/env bash
store="${WARDYN_MANAGED_DIR}/store"
case "$*" in
  *'site-config set '*) echo set >> "${store}.log"; [ ! -e "${store}.refuse" ] || exit 1
    f="${!#}"; [ "${f}" != - ] || f=/dev/stdin
    cat "${f}" > "${store}"
    [ ! -e "${store}.next" ] || mv "${store}.next" "${WARDYN_MANAGED_DIR}/site-config.json"
    cat "${store}" ;;
  *'site-config get') cat "${store}" ;;
esac
DOCKER_STUB
chmod +x "${md}/bin/curl" "${md}/bin/docker"
f4829_ticks() { # WANT_SETS WHAT: two ticks, and the number of sets they made
  : > "${md}/store.log"
  for _ in 1 2; do
    timeout 30 env PATH="${md}/bin:${PATH}" DOCKER_HOST="unix:///nonexistent-f4829.sock" WARDYN_MANAGED_DIR="${md}" \
      "${DESKTOP_SH}" up >"${md}/out.log" 2>&1 || fail "launcher failed ($2) (#4829): $(tail -1 "${md}/out.log")"
  done
  [ "$(grep -c set "${md}/store.log" || true)" = "$1" ] || fail "$2: $(grep -c set "${md}/store.log" || true) applies in two ticks, want $1 (#4829)"
}
printf '{"scm_hosts":["a.example"]}\n' > "${md}/site-config.json"; chmod 0644 "${md}/site-config.json"
f4829_ticks 1 "a new file"
f4829_ticks 0 "an unchanged file"
mode="$(stat -c '%a' "${md}/site-config.applied" 2>/dev/null || stat -f '%OLp' "${md}/site-config.applied")"
[ "${mode}" = 600 ] || fail "site-config.applied is mode ${mode}, not 0600 (#4829)"
echo '{"scm_hosts":["console.example"]}' > "${md}/store"
f4829_ticks 1 "a console edit"
grep -q 'a.example' "${md}/store" || fail "a console edit outlived the file, which is the authority (#4829)"
printf '{"scm_hosts":["b.example"]}\n' > "${md}/site-config.json"
f4829_ticks 1 "a changed file"
printf '{"scm_hosts":["old.example"]}\n' > "${md}/site-config.json"; printf '{"scm_hosts":["new.example"]}\n' > "${md}/store.next"
f4829_ticks 2 "a file replaced while the one before it is applied"
grep -q 'new.example' "${md}/store" || fail "a file delivered during an apply was recorded as applied but never was (#4829)"
f4829_ticks 0 "that file once applied"
printf '{"scm_hosts":["c.example"]}\n' > "${md}/site-config.json"; : > "${md}/store.refuse"
f4829_ticks 2 "a refused file"
rm "${md}/store.refuse"
printf '{"branding":{"logo_path":"/etc/wardyn/logo.svg"}}\n' > "${md}/site-config.json"
f4829_ticks 2 "a file that names a logo"
# A file that is there and cannot be read is not one that was never delivered (cat fails on it, whoever runs this).
printf '{"scm_hosts":["d.example"]}\n' > "${md}/site-config.json"; cp "${md}/site-config.applied" "${md}/applied.before"
printf '#!/usr/bin/env bash\ncase "$*" in *site-config.json) echo "cat: Input/output error" >&2; exit 1 ;; esac\nexec "%s" "$@"\n' "$(command -v cat)" > "${md}/bin/cat"; chmod +x "${md}/bin/cat"
f4829_ticks 0 "an unreadable file"
{ grep -q 'could not read .*/site-config.json' "${md}/out.log" && ! grep -q 'delivered yet' "${md}/out.log"; } || fail "an unreadable site-config.json was not reported as such: $(tail -2 "${md}/out.log")"
cmp -s "${md}/site-config.applied" "${md}/applied.before" || fail "an unreadable site-config.json changed site-config.applied"
rm "${md}/bin/cat"; f4829_ticks 1 "that file once readable"
rm "${md}/site-config.json"; f4829_ticks 0 "no file"
grep -q 'delivered yet' "${md}/out.log" || fail "a missing site-config.json was not reported as not delivered"
echo "test-desktop-profile: site-config is applied only when something changed PASS"

# ── #2151: an envelope naming a real IdP reaches it server-side too ─────────
# compose defaults WARDYN_OIDC_INTERNAL_ISSUER to Dex's http://dex:5556, which
# no desktop stack runs. Unset everywhere, the launcher hands compose the issuer.
f2151_internal() { grep ' up -d ' "$1/docker.log" | sed -n 's/.* internal_issuer=//p'; }
entra='https://login.microsoftonline.com/t/v2.0'
idp_token=WARDYN_ADMIN_TOKEN=0123456789abcdef0123456789abcdef  # sign-in needs one that is not the demo's
md="$(f1493_fixture "WARDYN_OIDC_ISSUER=${entra}" "${idp_token}")"
f1493_run "${md}" || fail "launcher failed with an IdP issuer in the envelope (#2151): $(tail -1 "${md}/out.log")"
[ "$(f2151_internal "${md}")" = "${entra}" ] || fail "an envelope IdP issuer with no internal issuer reached compose as internal '$(f2151_internal "${md}")', not the issuer (#2151)"
md="$(f1493_fixture 'WARDYN_OIDC_ISSUER=http://localhost:5556' "${idp_token}")"
f1493_run "${md}" || fail "launcher failed with the Dex issuer (#2151)"
[ "$(f2151_internal "${md}")" = unset ] || fail "the Dex (loopback) issuer no longer keeps compose's dex:5556 default (#2151): '$(f2151_internal "${md}")'"
md="$(f1493_fixture "$(printf 'WARDYN_OIDC_ISSUER=%s\nWARDYN_OIDC_INTERNAL_ISSUER=https://idp.internal' "${entra}")" "${idp_token}")"
f1493_run "${md}" || fail "launcher failed with both issuers in the envelope (#2151)"
[ "$(f2151_internal "${md}")" = unset ] || fail "the launcher overrode the envelope's own internal issuer (#2151): '$(f2151_internal "${md}")'"
md="$(f1493_fixture "WARDYN_OIDC_ISSUER=${entra}" "${idp_token}")"
f1493_run "${md}" WARDYN_OIDC_INTERNAL_ISSUER=https://shell.internal || fail "launcher failed with a shell internal issuer (#2151)"
[ "$(f2151_internal "${md}")" = https://shell.internal ] || fail "a shell WARDYN_OIDC_INTERNAL_ISSUER no longer wins (#2151): '$(f2151_internal "${md}")'"
echo "test-desktop-profile: OIDC internal issuer resolution PASS"

# ── #2161/#2162: what the launcher hands compose ────────────────────────────
#
# Stubs only: docker records the environment it was started with, curl answers.
f21_run() { # MANAGED_DIR -> runs `up`; the stub's environment lands in MANAGED_DIR/env.log
  local md="$1"
  mkdir -p "${md}/bin"
  cat > "${md}/bin/docker" <<'DOCKER_STUB'
#!/usr/bin/env bash
printf 'SOCK=%s\nHOST=%s\nSINKS=%s\n' "${WARDYN_DOCKER_SOCK-<unset>}" "${DOCKER_HOST-<unset>}" "${WARDYN_AUDIT_SINKS-<unset>}" >> "${ENVLOG}"
exit 0
DOCKER_STUB
  printf '#!/usr/bin/env bash\nexit 0\n' > "${md}/bin/curl"
  chmod +x "${md}/bin/docker" "${md}/bin/curl"
  printf '{}\n' > "${md}/site-config.json"
  : > "${md}/env.log"
  timeout 30 env -u WARDYN_DOCKER_SOCK -u WARDYN_AUDIT_SINKS PATH="${md}/bin:${PATH}" ENVLOG="${md}/env.log" \
      DOCKER_HOST="unix:///nonexistent-f21.sock" WARDYN_MANAGED_DIR="${md}" "${DESKTOP_SH}" up >"${md}/out.log" 2>&1
}
f21_fixture() { # ENVELOPE_LINE [SECRET_FILE_BODY] -> managed dir
  local md; md="$(mktemp -d -p "${LAUNCH_TMP}")"
  printf 'WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:aa\n%s\n' "$1" > "${md}/wardyn.env"
  printf 'AGE-SECRET-KEY-1FAKE\n' > "${md}/age.key"
  if [ -n "${2:-}" ]; then printf '%s\n' "$2" > "${md}/secret.env"; chmod 0600 "${md}/secret.env"; fi
  printf '%s' "${md}"
}

# #2162: an envelope WARDYN_DOCKER_SOCK goes through the same Colima/Rancher
# remap as an auto-detected one (the host-side socket is not bind-mountable);
# any other socket is mounted as given.
for pair in '/Users/dev/.colima/default/docker.sock=/var/run/docker.sock' \
            '/Users/dev/.rd/docker.sock=/var/run/docker.sock' \
            '/run/user/1000/docker.sock=/run/user/1000/docker.sock'; do
  given="${pair%%=*}"; want="${pair#*=}"
  md="$(f21_fixture "WARDYN_DOCKER_SOCK=${given}")"
  f21_run "${md}" || fail "launcher failed with WARDYN_DOCKER_SOCK=${given} in the envelope (#2162): $(tail -1 "${md}/out.log")"
  grep -qx "SOCK=${want}" "${md}/env.log" \
    || fail "an envelope WARDYN_DOCKER_SOCK=${given} reached compose as '$(grep -m1 '^SOCK=' "${md}/env.log")', not ${want} (#2162)"
  grep -qx "HOST=unix://${given}" "${md}/env.log" \
    || fail "DOCKER_HOST no longer follows the envelope socket ${given} (#2162): $(grep -m1 '^HOST=' "${md}/env.log")"
done
echo "test-desktop-profile: envelope docker socket remap PASS"

# #2161: secret.env is sourced as shell, so the envelopes' WARDYN_AUDIT_SINKS
# example must survive that: sourced verbatim it has to reach compose as JSON.
for envelope in "${DESK_DIR}"/wardyn.env*.example; do
  line="$(grep -m1 '^# WARDYN_AUDIT_SINKS=' "${envelope}" | sed 's/^# //')"
  [ -n "${line}" ] || fail "${envelope} no longer carries a WARDYN_AUDIT_SINKS example"
  md="$(f21_fixture '# no sock' "${line}")"
  f21_run "${md}" || fail "launcher failed on ${envelope}'s own WARDYN_AUDIT_SINKS example in secret.env (#2161): $(tail -1 "${md}/out.log")"
  grep -m1 '^SINKS=' "${md}/env.log" | sed 's/^SINKS=//' | python3 -c 'import json,sys; json.load(sys.stdin)' 2>/dev/null \
    || fail "${envelope}: the WARDYN_AUDIT_SINKS example, copied into secret.env, reaches compose as '$(grep -m1 '^SINKS=' "${md}/env.log")' - not JSON, so wardynd would refuse to boot (#2161)"
done
echo "test-desktop-profile: audit-sinks example survives secret.env PASS"

# ── member mode never starts on the published demo admin token ──────────────
#
# Under WARDYN_USER_DESKTOP, compose would substitute `demo-admin-token` for a
# missing WARDYN_ADMIN_TOKEN and wardynd refuses to start on it, so the stack
# restarts in a loop. The launcher refuses `up` until secret.env is
# there with a real token; `down` still stops an incomplete install. Stubs only:
# docker records its argv, curl answers.
member_run() { # MANAGED_DIR SUBCOMMAND [VAR=VALUE...] -> exit code; docker argv in MANAGED_DIR/docker.log
  local md="$1" sub="$2"; shift 2
  mkdir -p "${md}/bin"
  printf '#!/usr/bin/env bash\necho "$*" >> "%s/docker.log"\nexit 0\n' "${md}" > "${md}/bin/docker"
  printf '#!/usr/bin/env bash\nexit 0\n' > "${md}/bin/curl"
  chmod +x "${md}/bin/docker" "${md}/bin/curl"
  : > "${md}/docker.log"
  timeout 30 env -u WARDYN_USER_DESKTOP -u WARDYN_ADMIN_TOKEN PATH="${md}/bin:${PATH}" \
      DOCKER_HOST="unix:///nonexistent-member.sock" WARDYN_MANAGED_DIR="${md}" "$@" "${DESKTOP_SH}" "${sub}" >"${md}/out.log" 2>&1
}
member_token=0123456789abcdef0123456789abcdef
for envelope in 'WARDYN_USER_DESKTOP=true' 'WARDYN_USER_DESKTOP=1' 'WARDYN_USER_DESKTOP=TRUE' 'WARDYN_USER_DESKTOP="true"' 'WARDYN_USER_DESKTOP=true # member' 'export WARDYN_USER_DESKTOP=on' \
                'WARDYN_USER_DESKTOP = true' 'WARDYN_USER_DESKTOP =true' 'WARDYN_USER_DESKTOP: true' 'WARDYN_USER_DESKTOP=  true'; do
  md="$(f21_fixture "${envelope}")"
  if member_run "${md}" up; then fail "member mode (${envelope}) started with no secret.env - compose falls back to the published demo admin token"; fi
  grep -q 'secret.env not found' "${md}/out.log" || fail "member mode with no secret.env was refused without naming the file: $(tail -1 "${md}/out.log")"
  if grep -q ' up -d ' "${md}/docker.log"; then fail "member mode with no secret.env reached compose up"; fi
done
for body in '# no token' 'WARDYN_ADMIN_TOKEN=' 'WARDYN_ADMIN_TOKEN=demo-admin-token' "WARDYN_ADMIN_TOKEN=${member_token%?}"; do
  md="$(f21_fixture 'WARDYN_USER_DESKTOP=true' "${body}")"
  if member_run "${md}" up; then fail "member mode started with secret.env '${body}' - not a real admin token"; fi
  grep -q 'needs WARDYN_ADMIN_TOKEN' "${md}/out.log" || fail "member mode with secret.env '${body}' was refused without naming the token: $(tail -1 "${md}/out.log")"
  if grep -q ' up -d ' "${md}/docker.log"; then fail "member mode with secret.env '${body}' reached compose up"; fi
done
# A UTF-8 BOM before the envelope's first line does not hide the setting.
md="$(f21_fixture '# bom')"
printf '\357\273\277WARDYN_USER_DESKTOP=true\n' > "${md}/wardyn.env"
if member_run "${md}" up; then fail "member mode behind a UTF-8 BOM started with no secret.env"; fi
grep -q 'secret.env not found' "${md}/out.log" || fail "member mode behind a UTF-8 BOM was not read as on: $(tail -1 "${md}/out.log")"
# A line that names the setting in a form the check cannot parse is refused, never read as off.
md="$(f21_fixture 'WARDYN_USER_DESKTOP true')"
if member_run "${md}" up; then fail "an unparseable WARDYN_USER_DESKTOP line was read as off"; fi
grep -q 'line 2 of .* names WARDYN_USER_DESKTOP but is not of the form' "${md}/out.log" \
  || fail "an unparseable WARDYN_USER_DESKTOP line was refused without naming the line: $(tail -1 "${md}/out.log")"
# An indent this check does not read as a space (a no-break space, U+0085) is refused too, never read as off.
for indent in '\302\240' '\302\205'; do
  md="$(f21_fixture "$(printf "${indent}WARDYN_USER_DESKTOP=1")")"
  if member_run "${md}" up; then fail "a WARDYN_USER_DESKTOP line indented with ${indent} was read as off"; fi
  grep -q 'line 2 of .* names WARDYN_USER_DESKTOP but is not of the form' "${md}/out.log" \
    || fail "a WARDYN_USER_DESKTOP line indented with ${indent} was refused without naming the line: $(tail -1 "${md}/out.log")"
done
# The envelope's token is read the same way: a tokenless secret.env leaves it as the value checked.
for line in 'WARDYN_ADMIN_TOKEN="demo-admin-token"' 'WARDYN_ADMIN_TOKEN=short-token # a long trailing comment, well over thirty-two bytes' \
            'WARDYN_ADMIN_TOKEN short-token'; do
  md="$(f21_fixture "$(printf 'WARDYN_USER_DESKTOP=true\n%s' "${line}")" '# no token')"
  if member_run "${md}" up; then fail "member mode started on the envelope's '${line}'"; fi
  if grep -q ' up -d ' "${md}/docker.log"; then fail "member mode with the envelope's '${line}' reached compose up"; fi
done
# A value compose would expand is refused, naming its line; single quotes keep it literal.
for line in 'WARDYN_ADMIN_TOKEN=${UNRENDERED_FLEET_TOKEN_PLACEHOLDER}' 'WARDYN_ADMIN_TOKEN="0123456789abcdef0123456789abcdef\\x"' \
            'WARDYN_ADMIN_TOKEN=0123456789abcdef0123456789abcdef$x'; do
  md="$(f21_fixture "$(printf 'WARDYN_USER_DESKTOP=true\n%s' "${line}")" '# no token')"
  if member_run "${md}" up; then fail "member mode started on the envelope's expandable '${line}'"; fi
  grep -q 'line 3 of .* sets WARDYN_ADMIN_TOKEN to a value with' "${md}/out.log" \
    || fail "the envelope's expandable '${line}' was refused without naming the line: $(tail -1 "${md}/out.log")"
done
md="$(f21_fixture "$(printf "WARDYN_USER_DESKTOP=true\nWARDYN_ADMIN_TOKEN='%s\$x'" "${member_token}")" '# no token')"
member_run "${md}" up || fail "member mode with a single-quoted envelope token holding \$ was refused: $(tail -1 "${md}/out.log")"
# A quote left open on its line is refused: compose would read the next line into the value.
md="$(f21_fixture "$(printf 'WARDYN_USER_DESKTOP="\ntrue"')")"
if member_run "${md}" up; then fail "a WARDYN_USER_DESKTOP quote spanning two lines was read as off"; fi
grep -q 'line 2 of .* opens a quoted WARDYN_USER_DESKTOP value' "${md}/out.log" \
  || fail "a WARDYN_USER_DESKTOP quote spanning two lines was refused without naming the line: $(tail -1 "${md}/out.log")"
# The refusal of an unreadable setting never echoes the line's value.
md="$(f21_fixture 'WARDYN_USER_DESKTOP=maybe-sekret-value')"
if member_run "${md}" up; then fail "member mode with WARDYN_USER_DESKTOP=maybe-sekret-value started"; fi
if grep -q 'sekret' "${md}/out.log"; then fail "the WARDYN_USER_DESKTOP refusal echoed the value"; fi
md="$(f21_fixture "$(printf 'WARDYN_USER_DESKTOP=true\nWARDYN_ADMIN_TOKEN="%s" # fleet token' "${member_token}")" '# no token')"
member_run "${md}" up || fail "member mode with a quoted 32-byte token in the envelope was refused: $(tail -1 "${md}/out.log")"
# Off, spelled out, starts without secret.env.
for envelope in 'WARDYN_USER_DESKTOP=false' 'WARDYN_USER_DESKTOP=0'; do
  md="$(f21_fixture "${envelope}")"
  member_run "${md}" up || fail "${envelope} now needs secret.env: $(tail -1 "${md}/out.log")"
done
# The 32-byte minimum counts bytes, as wardynd does, also in a UTF-8 locale: 16 two-byte characters are enough,
# 15 of them and one more byte are not.
mb16="$(printf '\303\251%.0s' $(seq 16))"
md="$(f21_fixture 'WARDYN_USER_DESKTOP=true' "WARDYN_ADMIN_TOKEN=${mb16}")"
member_run "${md}" up LC_ALL=C.UTF-8 || fail "a 32-byte token of 16 two-byte characters was refused in a UTF-8 locale: $(tail -1 "${md}/out.log")"
mb15="$(printf '\303\251%.0s' $(seq 15))"
md="$(f21_fixture 'WARDYN_USER_DESKTOP=true' "WARDYN_ADMIN_TOKEN=${mb15}a")"
if member_run "${md}" up LC_ALL=C.UTF-8; then fail "a 31-byte token of 16 characters was accepted in a UTF-8 locale"; fi
md="$(f21_fixture 'WARDYN_USER_DESKTOP=maybe')"
if member_run "${md}" up; then fail "member mode with an unrecognised WARDYN_USER_DESKTOP spelling started"; fi
grep -q 'use 1/true/yes/on or 0/false/no/off' "${md}/out.log" || fail "an unrecognised WARDYN_USER_DESKTOP was refused without naming the spellings: $(tail -1 "${md}/out.log")"
md="$(f21_fixture 'WARDYN_USER_DESKTOP=true' "WARDYN_ADMIN_TOKEN=${member_token}")"
member_run "${md}" up || fail "member mode with a 32-byte admin token in secret.env was refused: $(tail -1 "${md}/out.log")"
grep -q ' up -d ' "${md}/docker.log" || fail "member mode with a real admin token never reached compose up"
md="$(f21_fixture '# not member mode')"
member_run "${md}" up || fail "the default profile now needs secret.env: $(tail -1 "${md}/out.log")"
md="$(f21_fixture 'WARDYN_USER_DESKTOP=true')"
member_run "${md}" down || fail "down no longer stops a member-mode install that has no secret.env: $(tail -1 "${md}/out.log")"
grep -q 'compose.* down' "${md}/docker.log" || fail "down on a member-mode install with no secret.env never called compose down"
echo "test-desktop-profile: member mode refuses the demo admin token PASS"

# The wardynd pin is read in every line form compose accepts: the launcher's
# exported value beats the env-file, so a form it missed would run the fallback instead.
for line in 'export WARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:bb' 'WARDYN_WARDYND_IMAGE = ghcr.io/example/wardynd@sha256:bb' \
            'WARDYN_WARDYND_IMAGE: ghcr.io/example/wardynd@sha256:bb' 'WARDYN_WARDYND_IMAGE="ghcr.io/example/wardynd@sha256:bb"'; do
  md="$(mktemp -d -p "${LAUNCH_TMP}")"; mkdir -p "${md}/bin"
  printf '%s\n' "${line}" > "${md}/wardyn.env"
  printf 'AGE-SECRET-KEY-1FAKE\n' > "${md}/age.key"
  printf '#!/usr/bin/env bash\necho "$* image=${WARDYN_WARDYND_IMAGE-unset}" >> "%s/docker.log"\nexit 0\n' "${md}" > "${md}/bin/docker"
  printf '#!/usr/bin/env bash\nexit 0\n' > "${md}/bin/curl"
  chmod +x "${md}/bin/docker" "${md}/bin/curl"; : > "${md}/docker.log"
  timeout 30 env -u WARDYN_WARDYND_IMAGE -u WARDYN_USER_DESKTOP PATH="${md}/bin:${PATH}" \
      DOCKER_HOST="unix:///nonexistent-pin.sock" WARDYN_MANAGED_DIR="${md}" "${DESKTOP_SH}" up >"${md}/out.log" 2>&1 || true
  grep -q ' up -d .*image=ghcr.io/example/wardynd@sha256:bb$' "${md}/docker.log" \
    || fail "envelope line '${line}' did not reach compose up as the wardynd pin: $(grep ' up -d ' "${md}/docker.log" | tail -1)"
done
# pin_run ENVELOPE SUBCOMMAND -> exit code; docker argv + the exported pin in MANAGED_DIR/docker.log
pin_run() {
  local md; md="$(mktemp -d -p "${LAUNCH_TMP}")"; mkdir -p "${md}/bin"
  printf '%b\n' "$1" > "${md}/wardyn.env"
  printf 'AGE-SECRET-KEY-1FAKE\n' > "${md}/age.key"
  printf '#!/usr/bin/env bash\necho "$* image=${WARDYN_WARDYND_IMAGE-unset}" >> "%s/docker.log"\nexit 0\n' "${md}" > "${md}/bin/docker"
  printf '#!/usr/bin/env bash\nexit 0\n' > "${md}/bin/curl"
  chmod +x "${md}/bin/docker" "${md}/bin/curl"; : > "${md}/docker.log"
  PIN_DIR="${md}"
  timeout 30 env -u WARDYN_WARDYND_IMAGE -u WARDYN_USER_DESKTOP PATH="${md}/bin:${PATH}" \
      DOCKER_HOST="unix:///nonexistent-pin.sock" WARDYN_MANAGED_DIR="${md}" "${DESKTOP_SH}" "$2" >"${md}/out.log" 2>&1
}
# The pin's name in another variable's inline comment is that variable's, not a pin line.
mention='EXAMPLE=1 # see WARDYN_WARDYND_IMAGE\nWARDYN_WARDYND_IMAGE=ghcr.io/example/wardynd@sha256:bb'
pin_run "${mention}" up || fail "up died on an inline comment naming WARDYN_WARDYND_IMAGE: $(tail -1 "${PIN_DIR}/out.log")"
grep -q ' up -d .*image=ghcr.io/example/wardynd@sha256:bb$' "${PIN_DIR}/docker.log" \
  || fail "an inline comment naming WARDYN_WARDYND_IMAGE hid the pin: $(grep ' up -d ' "${PIN_DIR}/docker.log" | tail -1)"
pin_run "${mention}" down || fail "down died on an inline comment naming WARDYN_WARDYND_IMAGE: $(tail -1 "${PIN_DIR}/out.log")"
grep -q 'compose.* down' "${PIN_DIR}/docker.log" || fail "down with an inline comment naming WARDYN_WARDYND_IMAGE never called compose down"
# A pin line the reader cannot parse is still refused, never read as absent.
if pin_run 'WARDYN_WARDYND_IMAGE ghcr.io/example/wardynd@sha256:bb' up; then fail "an unparseable WARDYN_WARDYND_IMAGE line fell back to the release image"; fi
grep -q 'names WARDYN_WARDYND_IMAGE but is not of the form' "${PIN_DIR}/out.log" \
  || fail "an unparseable WARDYN_WARDYND_IMAGE line was refused without naming the line: $(tail -1 "${PIN_DIR}/out.log")"
# With no pin the device runs the release this launcher shipped with, and says so; never :latest.
release_image="ghcr.io/cjohnstoniv/wardynd:$(sed -n 's/^const Version = "\(.*\)"$/\1/p' "${REPO_ROOT}/internal/version/version.go")"
pin_run '# no pin' up || fail "up died on an envelope with no wardynd pin: $(tail -1 "${PIN_DIR}/out.log")"
grep -q " up -d .*image=${release_image}\$" "${PIN_DIR}/docker.log" \
  || fail "an envelope with no pin did not run ${release_image}: $(grep ' up -d ' "${PIN_DIR}/docker.log" | tail -1)"
grep -q 'pins no WARDYN_WARDYND_IMAGE' "${PIN_DIR}/out.log" || fail "an envelope with no wardynd pin was not reported"
echo "test-desktop-profile: wardynd image pin line forms PASS"

# ── #2163: a plain uninstall that cannot stop the stack says so ──────────────
#
# install.sh runs as root and removes init files, so it is exercised from a copy
# in a scratch tree with `id`, `rm` and the init tools stubbed: nothing real is touched.
f2163_run() { # LAUNCHER_RC DOCKER_RC -> runs install.sh --uninstall; docker argv in $t/docker.log
  local t; t="$(mktemp -d -p "${LAUNCH_TMP}")"
  mkdir -p "${t}/deploy/desktop" "${t}/scripts/lib" "${t}/bin"
  mkdir "${t}/run"; sed "s#/var/run/#${t}/run/#" "${DESK_DIR}/install.sh" > "${t}/deploy/desktop/install.sh"
  cp "${REPO_ROOT}/scripts/lib/common.sh" "${t}/scripts/lib/common.sh"
  printf '#!/usr/bin/env bash\nexit %s\n' "$1" > "${t}/deploy/desktop/wardyn-desktop.sh"
  chmod +x "${t}/deploy/desktop/wardyn-desktop.sh"
  printf '#!/usr/bin/env bash\n[ "${1:-}" = -u ] && { echo 0; exit 0; }\nexec /usr/bin/id "$@"\n' > "${t}/bin/id"
  printf '#!/usr/bin/env bash\necho "$*" >> "%s/docker.log"\nexit %s\n' "${t}" "$2" > "${t}/bin/docker"
  for stub in rm launchctl systemctl; do printf '#!/usr/bin/env bash\nexit 0\n' > "${t}/bin/${stub}"; done
  chmod +x "${t}/bin/"*
  : > "${t}/docker.log"
  F2163_DIR="${t}"
  PATH="${t}/bin:${PATH}" timeout 30 bash "${t}/deploy/desktop/install.sh" --uninstall >"${t}/out.log" 2>&1
}
f2163_run 1 0 || fail "plain uninstall failed although 'docker compose -p wardyn-desktop down' stopped the stack (#2163): $(tail -2 "${F2163_DIR}/out.log")"
grep -qx 'compose -p wardyn-desktop down' "${F2163_DIR}/docker.log" \
  || fail "plain uninstall did not fall back to the project-label down when the launcher failed (#2163): $(cat "${F2163_DIR}/docker.log")"
if f2163_run 1 1; then fail "plain uninstall exited 0 although nothing stopped the stack (#2163)"; fi
grep -q 'docker compose -p wardyn-desktop down' "${F2163_DIR}/out.log" \
  || fail "plain uninstall did not name the command that stops the stack (#2163): $(tail -3 "${F2163_DIR}/out.log")"
f2163_run 0 1 || fail "plain uninstall failed although the launcher stopped the stack (#2163)"
[ ! -s "${F2163_DIR}/docker.log" ] || fail "plain uninstall ran the fallback although the launcher stopped the stack (#2163)"
echo "test-desktop-profile: plain uninstall stop fallback PASS"

# ── install.sh refuses a bundle path its init units cannot carry ─────────────
# Same scratch-tree stubs; no unit templates are copied, so a missed refusal
# stops at "missing" instead of writing anything.
t="$(mktemp -d -p "${LAUNCH_TMP}")/Wardyn Desktop"
mkdir -p "${t}/deploy/desktop" "${t}/scripts/lib" "${t}/bin"
mkdir "${t}/run"; sed "s#/var/run/#${t}/run/#" "${DESK_DIR}/install.sh" > "${t}/deploy/desktop/install.sh"
cp "${REPO_ROOT}/scripts/lib/common.sh" "${t}/scripts/lib/common.sh"
printf '#!/usr/bin/env bash\nexit 0\n' > "${t}/deploy/desktop/wardyn-desktop.sh"
printf '#!/usr/bin/env bash\n[ "${1:-}" = -u ] && { echo 0; exit 0; }\nexec /usr/bin/id "$@"\n' > "${t}/bin/id"
printf '#!/usr/bin/env bash\nexit 1\n' > "${t}/bin/docker"
chmod +x "${t}/deploy/desktop/wardyn-desktop.sh" "${t}/bin/"*
if PATH="${t}/bin:${PATH}" timeout 30 bash "${t}/deploy/desktop/install.sh" >"${t}/out.log" 2>&1; then
  fail "install.sh accepted a bundle path with a space, which systemd's ExecStart splits"
fi
grep -q "cannot carry" "${t}/out.log" || fail "install.sh did not refuse a bundle path with a space: $(tail -2 "${t}/out.log")"
echo "test-desktop-profile: install path refusal PASS"

# ── F113/F184: the enrolment image is disclosed where it is decided ─────────
#
# install.sh's default WARDYN_INSTALL_IMAGE is this release's tag, whose
# signature nothing in this lane verifies, and it runs AS ROOT to mint the
# device's age identity. The envelope pins WARDYN_WARDYND_IMAGE by digest, so a
# reader of DESKTOP.md would reasonably assume the whole lane is pinned.
# scripts/check-image-pins.sh pins the console warning; this pins the doc.
DESKTOP_MD="${REPO_ROOT}/docs/DESKTOP.md"
grep -q 'WARDYN_INSTALL_IMAGE' "${DESKTOP_MD}" \
  || fail "docs/DESKTOP.md never names WARDYN_INSTALL_IMAGE — the one override that pins the enrolment image is undiscoverable from the tier's own doc (F113/F184)"
grep -qi 'nothing in this lane verifies that signature' "${DESKTOP_MD}" \
  || fail "docs/DESKTOP.md does not say that nothing in this lane verifies the enrolment image's signature — the envelope pins a digest, so a reader assumes the whole lane is verified (F113/F184)"
grep -qi 'echo ".*nothing in this lane verifies that signature' "${DESK_DIR}/install.sh" \
  || fail "deploy/desktop/install.sh does not tell the console that nothing in this lane verifies the enrolment image's signature (F113/F184)"
grep -qF 'is a MUTABLE tag, not a digest' "${DESK_DIR}/install.sh" \
  || fail "deploy/desktop/install.sh no longer warns at the console when the enrolment ref floats — the person who needs that is the one RUNNING it, not the one reading the source (F113/F184)"
echo "test-desktop-profile: enrolment-image disclosure PASS"

echo "test-desktop-profile: self-test PASS"
