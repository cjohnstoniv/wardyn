#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-kind-server-outage-walk.sh — proves scripts/kind-server-outage-walk.sh stops before it freezes Postgres when a
# run cannot be created. start_run dies inside a command substitution, which only ends that subshell; without the
# walk's own guard it would go on and freeze the cluster's database for 70 minutes with no run to watch.
#
# Daemon-free, network-free: kubectl, curl, jq and docker are stubs on PATH. The stub cluster answers every read as a
# healthy one would, except that run creation answers 500.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WALK="${ROOT}/scripts/kind-server-outage-walk.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "${TMP}/bin"
CALLS="${TMP}/calls.log"
cat >"${TMP}/bin/kubectl" <<EOF
#!/usr/bin/env bash
echo "kubectl \$*" >>"${CALLS}"
case "\$*" in
  *serviceAccountName*) echo wardyn ;;
  *"get secret wardyn-auth"*) echo dG9r ;;
  *"auth can-i patch"*) exit 1 ;;
  *metadata.uid*) echo uid-1 ;;
  *status.phase*) echo Running ;;
  *status.podIP*) echo 10.0.0.9 ;;
  *containers*) echo agent:stub ;;
  *" exec "*) printf 'probe=connected\nprobe_ran=1\n' ;;
esac
exit 0
EOF
cat >"${TMP}/bin/curl" <<EOF
#!/usr/bin/env bash
echo "curl \$*" >>"${CALLS}"
out=""
while [ \$# -gt 0 ]; do
  case "\$1" in -o) out="\$2"; shift ;; esac
  shift
done
[ -n "\${out}" ] || exit 0
echo '{"error":"stub"}' >"\${out}"
printf 500
EOF
cat >"${TMP}/bin/docker" <<EOF
#!/usr/bin/env bash
echo "docker \$*" >>"${CALLS}"
case "\$*" in *pkill*) exit 1 ;; esac
exit 0
EOF
printf '#!/usr/bin/env bash\nexit 1\n' >"${TMP}/bin/jq"
chmod +x "${TMP}/bin/"*

rc=0
PATH="${TMP}/bin:${PATH}" DOCKER_HOST=unix:///nonexistent WARDYN_TEST_K8S=1 WARDYN_ACK_SHARED_QUICKSTART=1 \
  timeout 60 bash "${WALK}" >"${TMP}/walk.log" 2>&1 || rc=$?

[ "${rc}" -ne 0 ] || fail "the walk exited 0 with run creation refused"
[ "${rc}" -ne 77 ] || fail "the walk self-skipped (77): the stubs never reached it"
[ "${rc}" -ne 124 ] || fail "the walk was still running after 60 s"
grep -q 'POST /runs answered 500' "${TMP}/walk.log" || fail "the walk did not reach run creation: $(tail -n 3 "${TMP}/walk.log")"
if grep -q pkill "${CALLS}" || grep -q 'freezing Postgres' "${TMP}/walk.log"; then
  fail "the walk went on to freeze Postgres after run creation failed"
fi
grep -q 'kubectl.* run listener' "${CALLS}" && fail "the walk started the probe pods after run creation failed"
echo "ok  a refused run creation stops the walk before anything is frozen"

# The probes run inside the agent image, which installs socat and no nc: a dial with nc would print probe=no-tool and
# fail the walk on the cluster. The listener forks, so it stays up for every dial of the hold.
if grep -nE '(^|[^[:alnum:]_-])nc( |$)' "${WALK}" | grep -vE '^[0-9]+:[[:space:]]*#'; then
  fail "the walk dials with nc, which the agent image does not install"
fi
grep -q 'TCP-LISTEN:${PROBE_PORT},reuseaddr,fork' "${WALK}" || fail "the probe listener does not fork: it would take one connection"
echo "ok  the probes dial with socat, and the listener stays up"
