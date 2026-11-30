#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# scripts/kind-agent-sandbox-qual.sh: the local CC2 and CC3 qualification of the agent-sandbox backend, on a
# disposable kind cluster this run creates and deletes. It makes one cluster (a control plane, a worker with
# gVisor and a worker with Kata), builds the three images at the head, proves both runtimes from inside a pod,
# runs the conformance suite and the three move cases at CC2 and again at CC3, and writes one evidence bundle.
#
# Heavy: it needs about 14 GB of free memory, KVM and a docker daemon on this kernel. Run it from a worktree
# at the release sha with an empty `git status`, inside a gate slot and the heavy slot, one run at a time.
# It is opt-in: WARDYN_TEST_AGENT_SANDBOX_QUAL=1.
#
# It never reads or changes another cluster: every kubectl and helm call carries its own kubeconfig and
# context and is checked against the cluster it made. Objects are made with `kubectl create` only; an
# object that already exists refuses the run.
#
# Tools. helm, kind and the go build of kind run in containers from images pinned by digest, on the one docker
# daemon at /run/wardyn-docker.sock (this script sets DOCKER_HOST to it, whatever the caller had): nothing runs
# from ~/.local/bin. JSON is read with /usr/bin/python3 (standard library only), not jq. `go` is still the one on
# PATH: the caller first puts the directory of its go shim first on PATH.
#
# Exit codes: 0 PASS (outcome A); 1 FAIL or ABORTED-MEMORY; 2 refusal or setup error; 3 KATA-UNAVAILABLE
# (outcome B: the Kata VM does not boot here; the CC2 pass is kept); 75 memory or load not available, nothing
# was made; 77 not opted in.
#
# Inputs, all optional: QUAL_MIN_AVAILABLE_GB (14), QUAL_MAX_LOAD1 (100), QUAL_ABORT_AVAILABLE_GB (6),
# QUAL_EVIDENCE_DIR (local/evidence/agent-sandbox-qual/<sha>-<UTC stamp>). Test knobs: QUAL_MEMINFO,
# QUAL_LOADAVG, QUAL_DEVICES, QUAL_POLL_SECS, QUAL_POD_WAIT, QUAL_WATCH_SECS.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"
# shellcheck source=scripts/lib/common.sh
. "${ROOT}/scripts/lib/common.sh"

# abort_if: once the watchdog has seen memory below the floor, no later step starts.
abort_if() {
  [[ -e "${STATE:-/nonexistent}/aborted" ]] || return 0
  [[ ! -d "${BUNDLE:-}" ]] || echo ABORTED-MEMORY >"${BUNDLE}/RESULT"
  echo "qual: the memory watchdog stopped the run (available memory fell below ${ABORT_GB} GB)" >&2
  exit 1
}
say() { abort_if; printf 'qual: %s\n' "$*"; }
# refuse: a refusal or setup error (exit 2). Never call it inside $( ... ): that exits the subshell only.
refuse() { printf 'qual: REFUSED: %s\n' "$*" >&2; exit 2; }

[[ "${WARDYN_TEST_AGENT_SANDBOX_QUAL:-}" == "1" ]] || { say "set WARDYN_TEST_AGENT_SANDBOX_QUAL=1 to run the agent-sandbox qualification (not opted in)"; exit 77; }

# ── 1. a clean environment ───────────────────────────────────────────────────
STATE="$(mktemp -d "${TMPDIR:-/tmp}/wardyn-sandbox-qual.XXXXXX")"
scrub_wardyn() { local v; while IFS= read -r v; do unset "${v}"; done < <(compgen -e | grep '^WARDYN_' || true); }
scrub_wardyn
ADMIN_KC="${STATE}/admin.kubeconfig"
SUITE_KC="${STATE}/wardynd.kubeconfig"
export KUBECONFIG="${ADMIN_KC}" KUBECACHEDIR="${STATE}/kubecache"
export DOCKER_CONFIG="${STATE}/docker-config"
export HELM_CONFIG_HOME="${STATE}/helm/config" HELM_CACHE_HOME="${STATE}/helm/cache" HELM_DATA_HOME="${STATE}/helm/data"
export HELM_REGISTRY_CONFIG="${STATE}/helm/registry.json" HELM_REPOSITORY_CONFIG="${STATE}/helm/repositories.yaml"
mkdir -p "${DOCKER_CONFIG}" "${STATE}/helm" "${STATE}/dl" "${STATE}/bin" "${STATE}/home" "${STATE}/tmp" "${STATE}/gopath" "${STATE}/gocache"
# One daemon for everything. kind, the helm container and every docker call below use this socket: the "kind"
# docker network a helm container joins must be the one kind made. A DOCKER_HOST the caller had is replaced.
DOCKER_SOCK=/run/wardyn-docker.sock
export DOCKER_HOST="unix://${DOCKER_SOCK}"
wardyn_pick_docker_host
scrub_wardyn # wardyn_pick_docker_host exports WARDYN_DOCKER_SOCK; the passes get exactly the env step 11 names

# The tools that run in containers, pinned by digest. All but CLI_IMAGE must already be on the daemon: this script
# never pulls them. CLI_IMAGE (a docker CLI for kind to call) is pulled by its digest when it is absent.
# GO_IMAGE is Go 1.27.3; KIND_VERSION is the kind release the node image in ci.yml was built for.
HELM_IMAGE="alpine/helm:3.17.2@sha256:b80eb190fca14707e94a5090235a3f1bf2f206f26761f2890d16a1e570386236"
GO_IMAGE="golang@sha256:fa3d596898d9f126af7c01d14ee7597bab3f39cccf392ef36b69fe77cd681f18"
CLI_IMAGE="docker:28.5.2-cli@sha256:625d9431a9f54c5a2bc90f24f0e1c3d55b1349fd857dd85035f98c2c9acbdd4d"
KIND_VERSION="v0.23.0"
UIDGID="$(id -u):$(id -g)" SOCK_GID="$(stat -c %g "${DOCKER_SOCK}" 2>/dev/null || echo 0)"
HELM_KC="${STATE}/helm.kubeconfig"

MIN_GB="${QUAL_MIN_AVAILABLE_GB:-14}" MAX_LOAD1="${QUAL_MAX_LOAD1:-100}" ABORT_GB="${QUAL_ABORT_AVAILABLE_GB:-6}"
MEMINFO="${QUAL_MEMINFO:-/proc/meminfo}" LOADAVG="${QUAL_LOADAVG:-/proc/loadavg}"
POLL="${QUAL_POLL_SECS:-3}" POD_WAIT="${QUAL_POD_WAIT:-240}"
NS="wardyn-conformance"
CI=".github/workflows/ci.yml" NIGHTLY=".github/workflows/nightly.yml"
keep_state=0 created=0 ledger_pending=0 outcome_b=0 built_tags=() fails=() NODES=() LEDGER_IDS="" WATCH_PID=""

# ── 15. teardown, from the trap, only when this process made the cluster ─────
# kill_tracked: stop the process group of the step now running (recorded by `tracked`): TERM, a grace period, KILL.
kill_tracked() {
  local pg t=0
  [[ -s "${STATE}/pgid" ]] || return 0
  pg="$(cat "${STATE}/pgid")"
  # A recorded value that is not a number above 1 is never signalled: kill -- -0 and -1 reach far more than this step.
  [[ "${pg}" =~ ^[0-9]+$ ]] && ((pg > 1)) || { echo "qual: the recorded process group '${pg}' is not a pid above 1; killing nothing" >&2; return 0; }
  kill -TERM -- "-${pg}" 2>/dev/null
  while kill -0 -- "-${pg}" 2>/dev/null && ((t < ${QUAL_KILL_GRACE:-5})); do sleep 1; t=$((t + 1)); done
  kill -KILL -- "-${pg}" 2>/dev/null
  return 0
}
teardown() {
  local now
  # -a: a stopped or OOM-killed node still carries the label and is still removed.
  now="$(docker ps -aq --no-trunc --filter "label=io.x-k8s.kind.cluster=${NAME}" | sort)" || { echo "qual: teardown: docker ps failed; deleting nothing" >&2; return 1; }
  # A create that did not finish: step 4 saw no container with this label, so what carries it now is this run's.
  [[ "${ledger_pending}" != 1 ]] || LEDGER_IDS="${now}"
  if [[ "${now}" != "${LEDGER_IDS}" ]]; then
    printf 'qual: teardown REFUSED: the containers now labelled for %s are [%s], the ledger has [%s]; deleting nothing\n' \
      "${NAME}" "$(tr '\n' ' ' <<<"${now}")" "$(tr '\n' ' ' <<<"${LEDGER_IDS}")" >&2
    printf 'qual: to delete it by hand: kind delete cluster --name %s --kubeconfig %s\n' "${NAME}" "${ADMIN_KC}" >&2
    return 1
  fi
  "${KIND_CMD[@]}" delete cluster --name "${NAME}" --kubeconfig "${ADMIN_KC}" || return 1
  if [[ -n "$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=${NAME}")" ]]; then
    echo "qual: teardown: a container labelled for ${NAME} remains after kind delete" >&2
    return 1
  fi
  return 0
}
on_exit() {
  local rc=$?
  trap - EXIT INT TERM HUP
  [[ -z "${WATCH_PID}" ]] || kill "${WATCH_PID}" 2>/dev/null
  kill_tracked
  local keep=0
  if [[ "${created}" == 1 ]]; then teardown || { keep=1; [[ "${rc}" != 0 ]] || rc=1; }; fi
  # Only the three tags this run built, and only those.
  if ((${#built_tags[@]})); then docker rmi "${built_tags[@]}" >/dev/null 2>&1 || true; fi
  [[ "${keep}" == 1 || "${keep_state}" == 1 ]] || rm -rf "${STATE}"
  exit "${rc}"
}
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# ── JSON, with python's standard library only (replaces jq) ──────────────────
# json-lib-begin
PYJ=/usr/bin/python3
PYJ_LIB='import sys, json
def vals():
    s = sys.stdin.buffer.read().decode("utf-8", "replace")
    dec, i, n = json.JSONDecoder(), 0, len(s)
    while True:
        while i < n and s[i] in " \t\r\n":
            i += 1
        if i >= n:
            return
        v, i = dec.raw_decode(s, i)
        yield v
def g(d, *ks):
    for k in ks:
        if d is None:
            return None
        if isinstance(d, dict) and isinstance(k, str):
            d = d.get(k)
        elif isinstance(d, list) and isinstance(k, int):
            d = d[k] if -len(d) <= k < len(d) else None
        else:
            raise TypeError("cannot index")
    return d
def pretty(v):
    return json.dumps(v, indent=2, ensure_ascii=False).replace("\x7f", "\\u007f")
def raw(v):
    return v if isinstance(v, str) else pretty(v)
def cell(v):
    if v is None:
        return ""
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, str):
        return v.replace("\\", "\\\\").replace("\t", "\\t").replace("\n", "\\n").replace("\r", "\\r")
    return json.dumps(v)
def out(s):
    sys.stdout.buffer.write((s + "\n").encode("utf-8", "replace"))
'
pyj() { "${PYJ}" -I -c "${PYJ_LIB}"$'\n'"$1" "${@:2}"; }
# Each takes its JSON on stdin, and prints what the jq program named beside it printed.
j_client_version() { pyj 'for d in vals(): out(raw(g(d, "clientVersion", "gitVersion")))'; } # jq -r .clientVersion.gitVersion
j_ca() { pyj 'for d in vals(): out(raw(g(d, "clusters", 0, "cluster", "certificate-authority-data")))'; } # jq -r '.clusters[0].cluster["certificate-authority-data"]'
j_server() { pyj 'for d in vals(): out(raw(g(d, "clusters", 0, "cluster", "server")))'; } # jq -r .clusters[0].cluster.server
j_username() { pyj 'for d in vals(): out(raw(g(d, "status", "userInfo", "username")))'; } # jq -r .status.userInfo.username
j_status_id() { pyj 'for d in vals(): out(raw(g(d, "status", "id")))'; } # jq -r .status.id
# j_rows list-or-one | items: one tab-separated row per object: kind, namespace ("-" when none), name, uid.
j_rows() {
  pyj 'mode = sys.argv[1]
for d in vals():
    rows = d["items"] if mode == "items" or g(d, "kind") == "List" else [d]
    for r in rows:
        ns = g(r, "metadata", "namespace")
        out("\t".join([cell(g(r, "kind")), cell("-" if ns is None or ns is False else ns), cell(g(r, "metadata", "name")), cell(g(r, "metadata", "uid"))]))' "$1"
}
# j_suite_kubeconfig <token>: the kubeconfig on stdin, its one user replaced by a token user, pretty-printed.
j_suite_kubeconfig() {
  pyj 'for d in vals():
    d["users"] = [{"name": "wardynd", "user": {"token": sys.argv[1]}}]
    d["contexts"][0].setdefault("context", {})["user"] = "wardynd"
    out(pretty(d))' "$1"
}
j_kata_events() { # the messages of the Kata proof pod's failure events
  pyj 'for d in vals():
    for e in d["items"]:
        if g(e, "involvedObject", "name") == "qual-kata-proof" and g(e, "reason") in ("FailedCreatePodSandBox", "Failed"):
            out(raw(g(e, "message")))'
}
j_nodes() { # name, nodeInfo, labels and taints of every node
  pyj 'for d in vals():
    for n in d["items"]:
        out(pretty({"name": g(n, "metadata", "name"), "nodeInfo": g(n, "status", "nodeInfo"), "labels": g(n, "metadata", "labels"), "taints": g(n, "spec", "taints")}))'
}
j_valid() { pyj 'for d in vals(): pass'; } # jq -c . (the exit code only)
j_passed() { # the package and test of each "pass" event of a go test -json stream
  pyj 'for d in vals():
    if g(d, "Action") == "pass" and g(d, "Test") is not None:
        out("\t".join([cell(g(d, "Package")), cell(g(d, "Test"))]))'
}
j_output() { pyj 'for d in vals():
    if g(d, "Output") is not None:
        out(raw(g(d, "Output")))'; } # jq -r 'select(.Output != null) | .Output'
# json-lib-end

# ── containers: helm, and kind with the go build of it ──────────────────────
# helm_run <none|render|kind|egress> <helm args...>: helm in its own container, never from PATH. The network is the call's:
#   none    a call that reads nothing outside the state directory (version): no network;
#   render  the same, with the worktree mounted read-only, to render the chart (template);
#   kind    a call to the cluster: the "kind" docker network only, with a kubeconfig whose server is the control
#           plane's name on that network (HELM_KC);
#   egress  the one pull of the kata-deploy chart: the default bridge network, and the download directory writable.
# The state directory is mounted read-only with <state>/helm (where the five HELM_* paths are) writable.
helm_run() {
  local net=$1; shift
  local a=(--rm --pull=never --read-only --tmpfs /tmp --user "${UIDGID}" -e HOME=/tmp
    -e "HELM_CONFIG_HOME=${HELM_CONFIG_HOME}" -e "HELM_CACHE_HOME=${HELM_CACHE_HOME}" -e "HELM_DATA_HOME=${HELM_DATA_HOME}"
    -e "HELM_REGISTRY_CONFIG=${HELM_REGISTRY_CONFIG}" -e "HELM_REPOSITORY_CONFIG=${HELM_REPOSITORY_CONFIG}"
    -v "${STATE}:${STATE}:ro" -v "${STATE}/helm:${STATE}/helm")
  case "${net}" in
  none) a+=(--network none -w "${STATE}") ;;
  render) a+=(--network none -v "${ROOT}:${ROOT}:ro" -w "${ROOT}") ;;
  kind) a+=(--network kind -w "${STATE}") ;;
  egress) a+=(--network bridge -v "${STATE}/dl:${STATE}/dl" -w "${STATE}") ;;
  *) echo "qual: helm_run: unknown network '${net}'" >&2; return 2 ;;
  esac
  docker -H "unix://${DOCKER_SOCK}" run "${a[@]}" "${HELM_IMAGE}" "$@"
}
# KIND_CMD: the kind CLI (built into <state>/bin below) in a container with a docker CLI, the daemon's socket mounted
# and no network. It writes the kubeconfig into the state directory, which is mounted at its own path.
KIND_CMD=(docker -H "unix://${DOCKER_SOCK}" run --rm --pull=never --network none --read-only --user "${UIDGID}" --group-add "${SOCK_GID}"
  -e "HOME=${STATE}/home" -e "TMPDIR=${STATE}/tmp" -e DOCKER_HOST=unix:///var/run/docker.sock -e "DOCKER_CONFIG=${DOCKER_CONFIG}"
  -v "${DOCKER_SOCK}:/var/run/docker.sock" -v "${STATE}:${STATE}" -w "${STATE}" --entrypoint "${STATE}/bin/kind" "${CLI_IMAGE}")

# ── 2. resources ─────────────────────────────────────────────────────────────
avail_kb() { awk '/^MemAvailable:/{print $2}' "${MEMINFO}"; }
check_resources() {
  local kb load
  kb="$(avail_kb)"; load="$(awk '{print $1}' "${LOADAVG}")"
  [[ -n "${load}" ]] || { echo "qual: the load average could not be read from ${LOADAVG}; nothing was made" >&2; exit 75; }
  if [[ -z "${kb}" ]] || ((kb < MIN_GB * 1048576)); then
    echo "qual: only ${kb:-0} kB of memory available, ${MIN_GB} GB needed; nothing was made" >&2; exit 75
  fi
  if ! awk -v l="${load}" -v m="${MAX_LOAD1}" 'BEGIN{exit !(l < m)}'; then
    echo "qual: load1 is ${load}, not below ${MAX_LOAD1}; nothing was made" >&2; exit 75
  fi
}
check_resources

# ── 3. host ──────────────────────────────────────────────────────────────────
for need in docker kubectl git curl go make; do command -v "${need}" >/dev/null 2>&1 || refuse "${need} is not on PATH"; done
[[ -x "${PYJ}" ]] || refuse "${PYJ} is not there (it reads the JSON)"
for d in ${QUAL_DEVICES:-/dev/kvm /dev/vhost-vsock /dev/vhost-net}; do [[ -c "${d}" ]] || refuse "${d} is not a character device"; done
[[ "$(docker info -f '{{.Name}}')" == "$(uname -n)" ]] || refuse "the docker daemon is in another VM (its name is not $(uname -n)): it cannot pass /dev/kvm through"
# helm and the go image must be on the daemon already, and are never pulled; kind's docker CLI image is pulled by digest.
for img in "${HELM_IMAGE}" "${GO_IMAGE}"; do
  docker image inspect "${img}" >/dev/null 2>&1 || refuse "the image ${img} is not on the docker daemon at ${DOCKER_HOST}; this script never pulls it (load it first)"
done
docker image inspect "${CLI_IMAGE}" >/dev/null 2>&1 || docker pull -q "${CLI_IMAGE}" >/dev/null || refuse "the image ${CLI_IMAGE} is not on the docker daemon at ${DOCKER_HOST} and cannot be pulled"
ver_ge() { [[ "$(printf '%s\n%s\n' "${1#v}" "${2#v}" | sort -V | head -n1)" == "${2#v}" ]]; }
SHA="$(git rev-parse HEAD)"; SHA12="${SHA:0:12}"
NAME="wardyn-sandbox-qual-${SHA:0:8}"
[[ "${NAME}" =~ ^wardyn-sandbox-qual-[0-9a-f]{8}$ ]] || refuse "the cluster name ${NAME} is not wardyn-sandbox-qual-<8 hex>"
# kubectl is asked for its client version only, and still carries the kubeconfig and context flags.
# kind is built once, from its pinned release, in a container with the one network call of the build (the module
# download); the kind CLI then runs in KIND_CMD, with no network. Nothing here builds or runs a kind on PATH.
docker -H "unix://${DOCKER_SOCK}" run --rm --pull=never --read-only --network bridge --user "${UIDGID}" -v "${STATE}:${STATE}" -w "${STATE}" \
  -e "HOME=${STATE}/home" -e "TMPDIR=${STATE}/tmp" -e "GOPATH=${STATE}/gopath" -e "GOCACHE=${STATE}/gocache" -e "GOBIN=${STATE}/bin" \
  -e CGO_ENABLED=0 -e GOTOOLCHAIN=local -e GOFLAGS=-modcacherw "${GO_IMAGE}" go install "sigs.k8s.io/kind@${KIND_VERSION}" >"${STATE}/kind-build.log" 2>&1 \
  || { tail -n 15 "${STATE}/kind-build.log" >&2; refuse "cannot build kind ${KIND_VERSION}"; }
[[ -x "${STATE}/bin/kind" ]] || refuse "the kind build left no ${STATE}/bin/kind"
KIND_V="$("${KIND_CMD[@]}" version | awk '{print $2}')"
KUBECTL_V="$(kubectl --kubeconfig "${ADMIN_KC}" --context "kind-${NAME}" version --client -o json | j_client_version)"
# No cluster is reached by this helm call, nor by `helm pull` and `helm template` below: they read no kubeconfig.
HELM_V="$(helm_run none version --template '{{.Version}}')"
DOCKER_V="$(docker version -f '{{.Server.Version}}')"
[[ "${KIND_V}" == "${KIND_VERSION}" ]] || refuse "the kind built is ${KIND_V}, not ${KIND_VERSION}"
ver_ge "${KUBECTL_V}" v1.30 || refuse "kubectl ${KUBECTL_V} is older than v1.30"
ver_ge "${HELM_V}" v3.8 || refuse "helm ${HELM_V} is older than v3.8 (OCI charts)"
nested=""
for m in kvm_intel kvm_amd; do
  [[ -r "/sys/module/${m}/parameters/nested" ]] && nested="${nested}${m} nested=$(cat "/sys/module/${m}/parameters/nested") "
done

# ── 4. head and name ─────────────────────────────────────────────────────────
[[ -z "$(git status --porcelain)" ]] || refuse "the worktree is not clean (git status --porcelain is not empty)"
TREE="$(git rev-parse 'HEAD^{tree}')"
# An error from kind or docker is not "none": the check would pass over a cluster it could not see.
# It runs here and again just before the create, since the host is shared and the run is long.
no_leftover() {
  clusters="$("${KIND_CMD[@]}" get clusters 2>"${STATE}/kind-get.err")" || refuse "kind get clusters failed: $(head -n2 "${STATE}/kind-get.err")"
  leftover="$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=${NAME}")" || refuse "docker ps failed while looking for an earlier ${NAME}"
  if grep -qxF "${NAME}" <<<"${clusters}" || [[ -n "${leftover}" ]]; then
    printf 'qual: REFUSED: a cluster or container named %s exists from an earlier run; this run never reuses or deletes it.\nqual: delete it by hand: kind delete cluster --name %s --kubeconfig %s\n' \
      "${NAME}" "${NAME}" "${ADMIN_KC}" >&2
    keep_state=1; exit 2
  fi
}
no_leftover
BUNDLE="${QUAL_EVIDENCE_DIR:-${ROOT}/local/evidence/agent-sandbox-qual/${SHA}-$(date -u +%Y%m%dT%H%M%SZ)}"
# A bundle is one run's: an earlier RESULT or file in the directory would be read as this run's.
[[ ! -d "${BUNDLE}" || -z "$(ls -A "${BUNDLE}")" ]] || refuse "${BUNDLE} exists and is not empty"
mkdir -p "${BUNDLE}/versions" || refuse "cannot make ${BUNDLE}"
ERRLOG="${BUNDLE}/stderr.txt"
NODES=("${NAME}-control-plane" "${NAME}-worker" "${NAME}-worker2")
PROXY_IMG="wardyn/wardyn-proxy:qual-${SHA12}" CONF_IMG="wardyn/conformance-agent:qual-${SHA12}" CC_IMG="wardyn/agent-claude-code:qual-${SHA12}"
printf '%s %s\n' "${SHA}" "${TREE}" >"${BUNDLE}/head.txt"
{
  printf 'kind=%s\nkubectl=%s\nhelm=%s\ndocker=%s\nkernel=%s\nnested=%s\n' "${KIND_V}" "${KUBECTL_V}" "${HELM_V}" "${DOCKER_V}" "$(uname -r)" "${nested:-unknown}"
  printf 'devices=%s\n' "${QUAL_DEVICES:-/dev/kvm /dev/vhost-vsock /dev/vhost-net}"
} >"${BUNDLE}/host.txt"
printf 'kind\tnamespace\tname\tuid\n' >"${BUNDLE}/created.tsv"

# ── pins, read from the workflows (never edited here) ────────────────────────
job_block() { awk -v j="  $2:" '$0 == j {on=1; next} on && /^  [A-Za-z0-9_-]+:[[:space:]]*$/ {exit} on' "$1"; }
# one <text> <regex with one capture group>: the capture of the one line of $BLOCK that matches, else an error.
one() {
  local n
  n="$(grep -cE -- "$2" <<<"${BLOCK}")"
  [[ "${n}" == 1 ]] || { echo "qual: REFUSED: expected exactly one ${1} in ${BLOCK_FROM}, found ${n}" >&2; return 1; }
  # The match becomes its own line (the capture) between what came before and after it on the line.
  sed -nE "s#$2#\n\1\n#p" <<<"${BLOCK}" | sed -n 2p
}
JOB="conformance-k8s-agent-sandbox"
BLOCK="$(job_block "${CI}" "${JOB}")" BLOCK_FROM="${CI} job ${JOB}"
[[ -n "${BLOCK}" ]] || refuse "${CI} has no job ${JOB}"
SP='[[:space:]]'
CONTROLLER_IMAGE="$(one 'AGENT_SANDBOX_CONTROLLER_IMAGE pin' "^${SP}+AGENT_SANDBOX_CONTROLLER_IMAGE:${SP}+([^[:space:]]+)${SP}*\$")" || exit 2
NODE_IMAGE="$(one 'node_image pin' "^${SP}+node_image:${SP}+([^[:space:]]+)${SP}*\$")" || exit 2
CALICO_URL="$(one 'Calico manifest' "kubectl apply -f (https://raw\.githubusercontent\.com/projectcalico/calico/v[0-9.]+/manifests/calico\.yaml)")" || exit 2
# The manifest ci.yml applies by version only; here it is pinned by content too. The version must be ci.yml's.
CALICO_VERSION="v3.28.0" CALICO_SHA256="93e7f39c3f93f9dc67ee2386aa7240d8d13ff62e54535a2f5f6432e8c6c0f24f"
[[ "${CALICO_URL}" == "https://raw.githubusercontent.com/projectcalico/calico/${CALICO_VERSION}/manifests/calico.yaml" ]] \
  || refuse "ci.yml applies ${CALICO_URL}, not Calico ${CALICO_VERSION}: update CALICO_VERSION and CALICO_SHA256 with it"
SUITE_TIMEOUT="$(one 'CONFORMANCE_K8S_TIMEOUT' "make test-conformance-k8s CONFORMANCE_K8S_TIMEOUT=([0-9]+m)")" || exit 2
MOVE_TIMEOUT="$(one 'move step -timeout' "go test -tags k8s -json -timeout ([0-9hms]+) -run '\^\(TestMoveState_K8sExportImport")" || exit 2
[[ "$(grep -cE "^      - name: Fetch agent-sandbox v[0-9.]+ " <<<"${BLOCK}")" == 1 ]] || refuse "${BLOCK_FROM}: expected exactly one Fetch agent-sandbox step"
BLOCK="$(awk '/^      - name: Fetch agent-sandbox v[0-9.]+ /{on=1; next} on && /^      - name:/{exit} on' <<<"${BLOCK}")" BLOCK_FROM="the Fetch agent-sandbox step of ${CI}"
AS_URL="$(one 'url' "^${SP}+url:${SP}+(https://[^[:space:]]+/sandbox\.yaml)${SP}*\$")" || exit 2
AS_SHA256="$(one 'sha256' "^${SP}+sha256:${SP}+([0-9a-f]{64})${SP}*\$")" || exit 2
AS_VERSION="$(sed -nE 's|.*/download/(v[0-9.]+)/sandbox\.yaml|\1|p' <<<"${AS_URL}")"
[[ -n "${AS_VERSION}" ]] || refuse "no version in ${AS_URL}"
BLOCK="$(job_block "${NIGHTLY}" gvisor-cc2-live)" BLOCK_FROM="${NIGHTLY} job gvisor-cc2-live"
RUNSC_RELEASE="$(one 'RUNSC_RELEASE' "^${SP}+RUNSC_RELEASE:${SP}+\"([0-9]+)\"${SP}*\$")" || exit 2
RUNSC_SHA512="$(one 'RUNSC_SHA512' "^${SP}+RUNSC_SHA512:${SP}+([0-9a-f]{128})${SP}*\$")" || exit 2
# MUST MATCH ci.yml conformance-k8s-agent-sandbox: the sha512 published at
# https://storage.googleapis.com/gvisor/releases/release/<RUNSC_RELEASE>/x86_64/containerd-shim-runsc-v1.sha512
RUNSC_SHIM_SHA512="03db6ad270bf0500bca64a4a664faa09b996b06992846d37c8224c2c21bcfe9234a5f3b3a0edd7b68bd39d28f69b303bc23f8179dc511923278296e90ec9b38d"
# kata-deploy: a released chart, by version and by the digest of its OCI manifest (read from the registry).
KATA_CHART="oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy" KATA_VERSION="3.32.0"
KATA_DIGEST="sha256:1dd6588beb6fc76dbdc429c4b4c2e316971630a6486ff91ae585b92ea5410c2d"
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, WARDYN_CHART_VALUES: the values the chart renders k8s and the
# agent-sandbox policies with. The three that make the render legal are read from ci.yml, each exactly once;
# the chart refuses "k8s.enabled" without a runs namespace.
BLOCK="$(job_block "${CI}" "${JOB}")" BLOCK_FROM="${CI} job ${JOB}"
RUNS_NS_SET="$(one 'k8s.runsNamespace' '--set (k8s\.runsNamespace=[^[:space:]]+)')" || exit 2
AS_ENABLED_SET="$(one 'k8s.agentSandbox.enabled' '--set (k8s\.agentSandbox\.enabled=[^[:space:]]+)')" || exit 2
KEEP_ENABLED_SET="$(one 'k8s.agentSandbox.keep.enabled' '--set (k8s\.agentSandbox\.keep\.enabled=[^[:space:]]+)')" || exit 2
[[ "${RUNS_NS_SET}" == "k8s.runsNamespace=${NS}" ]] || refuse "ci.yml renders the chart with ${RUNS_NS_SET}, not the namespace ${NS} this script prepares"
[[ "${AS_ENABLED_SET}" == k8s.agentSandbox.enabled=true && "${KEEP_ENABLED_SET}" == k8s.agentSandbox.keep.enabled=true ]] \
  || refuse "ci.yml sets ${AS_ENABLED_SET} and ${KEEP_ENABLED_SET}, not both true"
CHART_VALUES=(--set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true
  --set serviceAccount.automount=true --set k8s.enabled=true --set "k8s.proxyImage=${PROXY_IMG}"
  --set "${RUNS_NS_SET}" --set "${AS_ENABLED_SET}" --set "${KEEP_ENABLED_SET}")
# Rendered here, before anything is built or created, so a render the chart refuses costs nothing.
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Install the chart's agent-sandbox admission policies".
policies="$(helm_run render template wardyn deploy/helm/wardyn -n wardyn "${CHART_VALUES[@]}" --set serviceAccount.name=wardynd \
  --show-only templates/agent-sandbox-policy.yaml --show-only templates/agent-sandbox-keep-policy.yaml)" || refuse "helm template of the policies failed"
grep -qF "system:serviceaccount:wardyn:wardynd" <<<"${policies}" || refuse "the rendered policies do not name wardyn/wardynd"
grep -qF "system:serviceaccount:agent-sandbox-system:agent-sandbox-controller" <<<"${policies}" || refuse "the rendered policies do not name the controller"
{
  printf 'controller_image=%s\nnode_image=%s\ncalico_url=%s\ncalico_sha256=%s\nsuite_timeout=%s\nmove_timeout=%s\n' "${CONTROLLER_IMAGE}" "${NODE_IMAGE}" "${CALICO_URL}" "${CALICO_SHA256}" "${SUITE_TIMEOUT}" "${MOVE_TIMEOUT}"
  printf 'agent_sandbox_url=%s\nagent_sandbox_sha256=%s\nrunsc_release=%s\nrunsc_sha512=%s\nrunsc_shim_sha512=%s\n' "${AS_URL}" "${AS_SHA256}" "${RUNSC_RELEASE}" "${RUNSC_SHA512}" "${RUNSC_SHIM_SHA512}"
  printf 'kata_chart=%s\nkata_version=%s\nkata_digest=%s\n' "${KATA_CHART}" "${KATA_VERSION}" "${KATA_DIGEST}"
} >"${BUNDLE}/pins.txt"
TESTS_SENTINEL_EXTRA="TestAgentSandboxRuntimeIsReal"
MOVE_CASES=(TestMoveState_K8sExportImport TestMoveImport_WritesOnlyBeneathRoots TestMoveImport_ProxyPolicyDenyAllUntilRevive)
CONF_PKG="github.com/cjohnstoniv/wardyn/test/conformance" MOVE_PKG="github.com/cjohnstoniv/wardyn/internal/runner/k8s"

# ── 14. watchdog, over the whole run ─────────────────────────────────────────
start_watchdog() {
  local abort_kb=$((ABORT_GB * 1048576)) every="${QUAL_WATCH_SECS:-10}"
  (
    while sleep "${every}"; do
      kb="$(awk '/^MemAvailable:/{print $2}' "${MEMINFO}")"
      if [[ -n "${kb}" ]] && ((kb < abort_kb)); then
        echo aborted >"${STATE}/aborted"
        kill_tracked
        exit 0
      fi
    done
  ) &
  WATCH_PID=$!
}
# tracked <stdout file> <stderr file, or &1 for the same file> <cmd...>: runs the command in its own process group, recorded for the
# watchdog and for teardown (never pkill -f). TRACK_RC is its exit code. A step that follows an abort never starts.
tracked() {
  local out=$1 err=$2; shift 2
  abort_if
  if [[ "${err}" == '&1' ]]; then
    setsid bash -c 'echo "$$" >"$1"; shift; exec "$@"' _ "${STATE}/pgid" "$@" >"${out}" 2>&1 &
  else
    setsid bash -c 'echo "$$" >"$1"; shift; exec "$@"' _ "${STATE}/pgid" "$@" >"${out}" 2>"${err}" &
  fi
  wait "$!"; TRACK_RC=$?
  rm -f "${STATE}/pgid"
  abort_if
  return "${TRACK_RC}"
}
# run_logged <what> <cmd...>: tracked, with one log; a failure names the log's tail.
run_logged() {
  local what=$1; shift
  tracked "${STATE}/${what}.log" '&1' "$@" || { tail -n 15 "${STATE}/${what}.log" >&2; refuse "${what} failed"; }
}
run_pass() { # <stdout file> <cmd...>
  local out=$1; shift
  tracked "${out}" "${out}.err" "$@"; PASS_RC=$?
}
start_watchdog

# ── 5. compile and build first, so the compile peak and the cluster never overlap ─
export GOFLAGS="${GOFLAGS:--p=1}" GOGC="${GOGC:-50}" GOMAXPROCS="${GOMAXPROCS:-8}"
say "compiling the k8s test binaries (no tests run)"
run_logged compile go test -tags k8s -count=1 -timeout "${SUITE_TIMEOUT}" -run '^$' ./test/conformance/ ./internal/runner/k8s/
# The images are built at this head, tagged with it, and their ids recorded. A tag is queued for removal only
# after its build succeeded.
say "building the three images at ${SHA12}"
run_logged build-proxy bash -c 'export WARDYN_BUILD_GOMODCACHE="$(go env GOMODCACHE)"
  # shellcheck source=scripts/lib/image-build.sh
  . scripts/lib/image-build.sh
  wardyn_go_image_build -f deploy/compose/Dockerfile.proxy -t "$1" .' _ "${PROXY_IMG}"
built_tags+=("${PROXY_IMG}")
run_logged build-conformance make build-conformance-agent-image "CONFORMANCE_AGENT_IMAGE=${CONF_IMG}"
built_tags+=("${CONF_IMG}")
run_logged build-code-agent docker build -f deploy/images/claude-code/Dockerfile -t "${CC_IMG}" .
built_tags+=("${CC_IMG}")
IMAGES=("${PROXY_IMG}" "${CONF_IMG}" "${CC_IMG}")
declare -A IMG_ID
for i in "${IMAGES[@]}"; do IMG_ID[$i]="$(docker image inspect -f '{{.Id}}' "${i}")" || refuse "cannot read the id of ${i}"; done
check_resources

# ── 7. the context guard ─────────────────────────────────────────────────────
guard() {
  local cur server port
  cur="$(kubectl --kubeconfig "${ADMIN_KC}" --context "kind-${NAME}" config current-context 2>/dev/null)"
  [[ "${cur}" == "kind-${NAME}" ]] || { echo "qual: context guard: the current context is '${cur}', not kind-${NAME}" >&2; return 1; }
  server="$(kubectl --kubeconfig "${ADMIN_KC}" --context "kind-${NAME}" config view --minify -o 'jsonpath={.clusters[0].cluster.server}' 2>/dev/null)"
  port="$(docker port "${NAME}-control-plane" 6443/tcp | head -n1 | sed 's/.*://')"
  [[ -n "${port}" && "${server}" == "https://127.0.0.1:${port}" ]] || { echo "qual: context guard: the server is '${server}', not https://127.0.0.1:${port:-?}" >&2; return 1; }
  : >"${STATE}/guard.ok"
}
K() {
  [[ -e "${STATE}/guard.ok" ]] || guard || return 97
  kubectl --kubeconfig "${ADMIN_KC}" --context "kind-${NAME}" "$@"
}
H() { helm_run kind --kubeconfig "${HELM_KC}" --kube-context "kind-${NAME}" "$@"; }
# create_obj <what> <kubectl create args...>: create-only, and each created object goes into created.tsv.
create_obj() {
  local what=$1 out err="${STATE}/create.err"; shift
  if ! out="$(K create "$@" -o json 2>"${err}")"; then
    if grep -q 'AlreadyExists' "${err}"; then
      refuse "${what}: $(grep -m1 -o '"[^"]*" already exists' "${err}") already exists (the line is: $(head -n1 "${err}")); create-only, so nothing more was changed"
    fi
    refuse "${what}: kubectl create failed: $(head -n3 "${err}")"
  fi
  j_rows list-or-one <<<"${out}" >>"${BUNDLE}/created.tsv"
}
step_row() { printf 'Step\t-\t%s\t%s\n' "$1" "$2" >>"${BUNDLE}/created.tsv"; }
wait_until() { # <seconds> <description> <cmd...>
  local limit=$1 what=$2 start=${SECONDS}; shift 2
  until "$@"; do
    ((SECONDS - start < limit)) || return 1
    sleep "${POLL}"
  done
}

# ── 6. create ────────────────────────────────────────────────────────────────
cat >"${STATE}/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
nodes:
  - role: control-plane
    image: ${NODE_IMAGE}
  - role: worker
    image: ${NODE_IMAGE}
  - role: worker
    image: ${NODE_IMAGE}
    extraMounts:
      - {hostPath: /dev/kvm, containerPath: /dev/kvm}
      - {hostPath: /dev/vhost-vsock, containerPath: /dev/vhost-vsock}
      - {hostPath: /dev/vhost-net, containerPath: /dev/vhost-net}
YAML
say "creating ${NAME}"
# Set before the create, so a signal during it, or a create that fails with nodes left over, still tears down
# by name: until the create returns, the ledger is "whatever carries the label", which step 4 found empty.
no_leftover
created=1 ledger_pending=1
run_logged kind-create "${KIND_CMD[@]}" create cluster --name "${NAME}" --image "${NODE_IMAGE}" --config "${STATE}/kind.yaml" --kubeconfig "${ADMIN_KC}" --wait 180s
LEDGER_IDS="$(docker ps -aq --no-trunc --filter "label=io.x-k8s.kind.cluster=${NAME}" | sort)" || refuse "docker ps failed after the create"
ledger_pending=0
[[ -n "${LEDGER_IDS}" ]] || refuse "no container carries the label of ${NAME}; teardown will refuse to delete it"
while read -r id; do printf 'KindNode\t-\t%s\t%s\n' "${NAME}" "${id}" >>"${BUNDLE}/created.tsv"; done <<<"${LEDGER_IDS}"
guard || refuse "the context guard failed"
# helm runs in a container on the "kind" network: the same cluster's own kubeconfig, its server the control plane's name there.
"${KIND_CMD[@]}" get kubeconfig --internal --name "${NAME}" >"${HELM_KC}" || refuse "cannot read the internal kubeconfig of ${NAME}"
chmod 600 "${HELM_KC}"
grep -qE "^[[:space:]]+server: https://${NAME}-control-plane:6443\$" "${HELM_KC}" || refuse "the internal kubeconfig's server is not https://${NAME}-control-plane:6443"

# ── 8. create-only installs ──────────────────────────────────────────────────
say "Calico"
curl -fsSL --proto '=https' -o "${STATE}/dl/calico.yaml" "${CALICO_URL}" || refuse "cannot download ${CALICO_URL}"
(cd "${STATE}/dl" && echo "${CALICO_SHA256}  calico.yaml" | sha256sum -c -) || refuse "calico.yaml does not match its pinned sha256"
create_obj "Calico" -f "${STATE}/dl/calico.yaml"
K -n kube-system rollout status daemonset/calico-node --timeout=180s || refuse "calico-node did not roll out"
K -n kube-system rollout status deployment/calico-kube-controllers --timeout=180s || refuse "calico-kube-controllers did not roll out"
K wait --for=condition=Ready nodes --all --timeout=180s || refuse "the nodes are not Ready"

say "node prep: gVisor on ${NAME}-worker"
K label node "${NAME}-worker" wardyn.dev/runtime=gvisor || refuse "cannot label ${NAME}-worker"
for f in runsc containerd-shim-runsc-v1; do
  curl -fsSL --proto '=https' -o "${STATE}/dl/${f}" "https://storage.googleapis.com/gvisor/releases/release/${RUNSC_RELEASE}/x86_64/${f}" || refuse "cannot download ${f}"
  want="${RUNSC_SHA512}"; [[ "${f}" == runsc ]] || want="${RUNSC_SHIM_SHA512}"
  (cd "${STATE}/dl" && echo "${want}  ${f}" | sha512sum -c -) || refuse "${f} does not match its pinned sha512"
  docker cp "${STATE}/dl/${f}" "${NAME}-worker:/usr/local/bin/${f}" || refuse "cannot copy ${f} to ${NAME}-worker"
  docker exec "${NAME}-worker" chmod 0755 "/usr/local/bin/${f}" || refuse "cannot chmod ${f}"
done
cv="$(docker exec "${NAME}-worker" containerd --version)" || refuse "cannot read containerd's version on ${NAME}-worker"
say "${NAME}-worker runs: ${cv}"
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Install gVisor runsc in the kind node": containerd 1.x
# reads the CRI plugin's table from grpc.v1.cri, 2.x from cri.v1.runtime, and any other major is refused.
[[ "${cv}" =~ v?([0-9]+)\.[0-9]+\.[0-9]+ ]] || refuse "no containerd version in: ${cv}"
case "${BASH_REMATCH[1]}" in
  1) crit='plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runsc' ;;
  2) crit="plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc" ;;
  *) refuse "containerd major ${BASH_REMATCH[1]}: no CRI table known for it" ;;
esac
printf '\n[%s]\n  runtime_type = "io.containerd.runsc.v1"\n' "${crit}" | docker exec -i "${NAME}-worker" sh -c 'cat >>/etc/containerd/config.toml' || refuse "cannot extend containerd's config on ${NAME}-worker"
docker exec "${NAME}-worker" systemctl restart containerd || refuse "containerd did not restart on ${NAME}-worker"
docker exec "${NAME}-worker" systemctl is-active containerd || refuse "containerd is not active on ${NAME}-worker after the restart"
K wait --for=condition=Ready "node/${NAME}-worker" --timeout=120s || refuse "${NAME}-worker is not Ready after the containerd restart"
K label node "${NAME}-worker2" pool=isolated || refuse "cannot label ${NAME}-worker2"
step_row "runsc-install" "${RUNSC_RELEASE}"

say "kata-deploy ${KATA_VERSION}"
cat >"${STATE}/kata-values.yaml" <<YAML
shims:
  disableAll: true
  qemu:
    enabled: true
    dropIn: |
      [hypervisor.qemu]
      default_memory = 512
      default_vcpus = 1
nodeSelector:
  pool: isolated
snapshotter:
  setup: []
YAML
pulled="$(helm_run egress pull "${KATA_CHART}" --version "${KATA_VERSION}" --destination "${STATE}/dl")" || refuse "cannot pull the kata-deploy chart"
[[ "$(sed -n 's/^Digest: //p' <<<"${pulled}")" == "${KATA_DIGEST}" ]] || refuse "the kata-deploy chart ${KATA_VERSION} is not the pinned digest ${KATA_DIGEST}: ${pulled}"
H install kata-deploy "${STATE}/dl/kata-deploy-${KATA_VERSION}.tgz" -n kube-system -f "${STATE}/kata-values.yaml" || refuse "helm install of kata-deploy failed"
step_row "kata-deploy-${KATA_VERSION}" "${KATA_DIGEST}"
manifest="$(H get manifest kata-deploy -n kube-system)" || refuse "cannot read the kata-deploy manifest"
K get -f - -o json <<<"${manifest}" | j_rows items >>"${BUNDLE}/created.tsv"
kata_labelled() { [[ "$(K get node "${NAME}-worker2" -o 'jsonpath={.metadata.labels.katacontainers\.io/kata-runtime}')" == true ]]; }
wait_until 900 "kata-deploy" kata_labelled || refuse "${NAME}-worker2 never got katacontainers.io/kata-runtime=true"
K taint node "${NAME}-worker2" isolated=true:NoSchedule || refuse "cannot taint ${NAME}-worker2"

create_obj "RuntimeClass wardyn-qual-gvisor" -f - <<YAML
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: wardyn-qual-gvisor}
handler: runsc
overhead: {podFixed: {cpu: 50m, memory: 64Mi}}
scheduling: {nodeSelector: {wardyn.dev/runtime: gvisor}}
YAML
create_obj "RuntimeClass wardyn-qual-kata" -f - <<YAML
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata: {name: wardyn-qual-kata}
handler: kata-qemu
overhead: {podFixed: {cpu: 250m, memory: 160Mi}}
scheduling:
  nodeSelector: {pool: isolated}
  tolerations:
    - {key: isolated, operator: Equal, value: "true", effect: NoSchedule}
YAML

say "agent-sandbox controller ${AS_VERSION}"
curl -fsSL --proto '=https' -o "${STATE}/dl/sandbox.yaml" "${AS_URL}" || refuse "cannot download ${AS_URL}"
(cd "${STATE}/dl" && echo "${AS_SHA256}  sandbox.yaml" | sha256sum -c -) || refuse "sandbox.yaml does not match its pinned sha256"
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Pin the agent-sandbox controller by digest".
tagged="registry.k8s.io/agent-sandbox/agent-sandbox-controller:${AS_VERSION}"
[[ "$(grep -cF "image: ${tagged}" "${STATE}/dl/sandbox.yaml")" == 1 ]] || refuse "expected exactly one '${tagged}' image line in sandbox.yaml"
sed -i "s|image: ${tagged}\$|image: ${CONTROLLER_IMAGE}|" "${STATE}/dl/sandbox.yaml"
imgs="$(grep -E '^[[:space:]]*(- )?image:[[:space:]]*[^[:space:]]' "${STATE}/dl/sandbox.yaml")"
if grep -v '@sha256:[0-9a-f]\{64\}$' <<<"${imgs}"; then refuse "an image above is not pinned by digest"; fi
grep -qF "image: ${CONTROLLER_IMAGE}" "${STATE}/dl/sandbox.yaml" || refuse "the controller digest is not in sandbox.yaml"
create_obj "agent-sandbox controller" -f "${STATE}/dl/sandbox.yaml"
step_row "controller-install" "${CONTROLLER_IMAGE}"
K -n agent-sandbox-system rollout status deployment/agent-sandbox-controller --timeout=180s || refuse "the agent-sandbox controller did not roll out"
got="$(K -n agent-sandbox-system get deployment agent-sandbox-controller -o 'jsonpath={.spec.template.spec.containers[0].image}')"
[[ "${got}" == "${CONTROLLER_IMAGE}" ]] || refuse "the controller runs ${got}"

# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Label a PSS-restricted namespace for runs".
create_obj "namespace ${NS}" -f - <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${NS}
  labels:
    pod-security.kubernetes.io/enforce: restricted
    pod-security.kubernetes.io/enforce-version: v1.30
YAML
create_obj "admission policies" -f - <<<"${policies}"
while IFS=$'\t' read -r kind _ pname _; do
  [[ "${kind}" == ValidatingAdmissionPolicy ]] || continue
  observed() { [[ "$(K get validatingadmissionpolicy "${pname}" -o 'jsonpath={.status.observedGeneration}')" == 1 ]]; }
  wait_until 60 "policy ${pname}" observed || refuse "policy ${pname} was not observed"
  warn="$(K get validatingadmissionpolicy "${pname}" -o 'jsonpath={.status.typeChecking.expressionWarnings}')"
  [[ -z "${warn}" ]] || refuse "policy ${pname} is not type-checked clean: ${warn}"
done < <(tail -n +2 "${BUNDLE}/created.tsv")
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Authenticate the suite as wardyn/wardynd".
create_obj "namespace wardyn" namespace wardyn
create_obj "serviceaccount wardynd" serviceaccount wardynd -n wardyn
create_obj "clusterrolebinding wardyn-conformance-wardynd" clusterrolebinding wardyn-conformance-wardynd --clusterrole=cluster-admin --serviceaccount=wardyn:wardynd
token="$(K -n wardyn create token wardynd --duration=2h)" || refuse "cannot make the wardynd token"
base="$(K config view --raw --minify --flatten -o json)" || refuse "cannot read the cluster's connection"
j_suite_kubeconfig "${token}" <<<"${base}" >"${SUITE_KC}" && chmod 600 "${SUITE_KC}"
j_ca <<<"${base}" | base64 -d >"${STATE}/ca.pem"
server="$(j_server <<<"${base}")"
who="$(curl -fsS --cacert "${STATE}/ca.pem" -H "Authorization: Bearer ${token}" -H 'Content-Type: application/json' -X POST \
  "${server}/apis/authentication.k8s.io/v1/selfsubjectreviews" -d '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}' | j_username)"
[[ "${who}" == system:serviceaccount:wardyn:wardynd ]] || refuse "the suite would run as '${who}'"

# ── 10 (second half). load the images; every node must hold the id docker has ─
say "loading the images"
"${KIND_CMD[@]}" load docker-image "${IMAGES[@]}" --name "${NAME}" || refuse "kind load failed"
# The format the release evidence check reads: header "image<TAB>id<TAB><node>...", then one row per image,
# "<repo>:qual-<sha12><TAB><docker id><TAB><crictl id on each node, in header order>".
{ printf 'image\tid'; for n in "${NODES[@]}"; do printf '\t%s' "${n}"; done; echo; } >"${BUNDLE}/images.tsv"
for i in "${IMAGES[@]}"; do
  printf '%s\t%s' "${i}" "${IMG_ID[$i]}" >>"${BUNDLE}/images.tsv"
  for n in "${NODES[@]}"; do
    cid="$(docker exec "${n}" crictl inspecti -o json "${i}" | j_status_id)"
    printf '\t%s' "${cid}" >>"${BUNDLE}/images.tsv"
    [[ "${cid}" == "${IMG_ID[$i]}" ]] || { docker info -f '{{.DriverStatus}}' >&2; refuse "${n} holds ${i} as ${cid}, docker has ${IMG_ID[$i]}"; }
  done
  echo >>"${BUNDLE}/images.tsv"
done

# ── 9. runtime proofs ────────────────────────────────────────────────────────
proof_pod() { # <name> <runtimeclass>  <command...>
  local pname=$1 rc=$2; shift 2
  create_obj "proof pod ${pname}" -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: ${pname}, namespace: default}
spec:
  runtimeClassName: ${rc}
  restartPolicy: Never
  containers:
    - {name: proof, image: "${CONF_IMG}", imagePullPolicy: Never, command: [$(printf '"%s", ' "$@" | sed 's/, $//')]}
YAML
}
pod_done() { local ph; ph="$(K -n default get pod "$1" -o 'jsonpath={.status.phase}')"; [[ "${ph}" == Succeeded || "${ph}" == Failed ]]; }
say "gVisor proof"
proof_pod qual-gvisor-proof wardyn-qual-gvisor dmesg
wait_until "${POD_WAIT}" gvisor-proof pod_done qual-gvisor-proof || refuse "the gVisor proof pod did not finish; see ${BUNDLE}/gvisor-proof.log"
K -n default logs qual-gvisor-proof >"${BUNDLE}/gvisor-proof.log" 2>&1
grep -q gVisor "${BUNDLE}/gvisor-proof.log" || refuse "dmesg under wardyn-qual-gvisor does not say gVisor"
say "Kata proof"
proof_pod qual-kata-proof wardyn-qual-kata uname -r
if wait_until "${POD_WAIT}" kata-proof pod_done qual-kata-proof; then
  K -n default logs qual-kata-proof >"${BUNDLE}/kata-proof.log" 2>&1
  nodek="$(K get node "${NAME}-worker2" -o 'jsonpath={.status.nodeInfo.kernelVersion}')"
  guestk="$(tr -d '[:space:]' <"${BUNDLE}/kata-proof.log")"
  { [[ -n "${guestk}" && "${guestk}" != "${nodek}" ]] || refuse "the Kata pod's kernel (${guestk}) is the node's (${nodek}): it did not run in a VM"; }
else
  K -n default get events -o json >"${BUNDLE}/kata-proof-events.json" 2>&1
  K -n default describe pod qual-kata-proof >"${BUNDLE}/kata-proof-describe.txt" 2>&1
  K -n kube-system logs daemonset/kata-deploy --tail=300 >"${BUNDLE}/kata-deploy.log" 2>&1
  # The Kata proof pod's own events (not the namespace's) show a VM, hypervisor or KVM failure: the VM does not boot here.
  kata_msgs="$(j_kata_events <"${BUNDLE}/kata-proof-events.json" 2>/dev/null)"
  if grep -qiE 'qemu|hypervisor|vsock|kvm|boot|shim|vm ' <<<"${kata_msgs}"; then
    outcome_b=1; say "outcome B: the Kata VM did not boot; the CC2 pass is kept and CC3 is skipped"
  else
    refuse "the Kata proof pod did not start, and its events do not show a VM boot failure (see ${BUNDLE}/kata-proof-events.json)"
  fi
fi

# ── 13 (part). cluster and versions, while the cluster is up ─────────────────
{
  for n in "${NODES[@]}"; do echo "node: ${n}"; done
  echo '--- kubectl version'; K version -o json
  echo '--- nodes'; K get nodes -o json | j_nodes
  echo '--- runtimeclasses'; K get runtimeclass wardyn-qual-gvisor wardyn-qual-kata -o yaml
  echo '--- kata-deploy'; echo "chart=${KATA_CHART} version=${KATA_VERSION} digest=${KATA_DIGEST}"
  echo '--- controller'; K -n agent-sandbox-system get deployment agent-sandbox-controller -o 'jsonpath={.spec.template.spec.containers[0].image}'; echo
} >"${BUNDLE}/cluster.txt" 2>>"${ERRLOG}"
# The versions/ files are stdout only (kubectl prints a version-skew warning to stderr, which would otherwise land
# inside the JSON); stderr goes to ${ERRLOG}. A read that fails fails the run.
"${KIND_CMD[@]}" version >"${BUNDLE}/versions/kind-version.txt" 2>>"${ERRLOG}" || refuse "kind version failed"
K version -o json >"${BUNDLE}/versions/kubectl-version.json" 2>>"${ERRLOG}" || refuse "kubectl version failed"
docker exec "${NAME}-worker" runsc --version >"${BUNDLE}/versions/runsc-version.txt" 2>>"${ERRLOG}" || refuse "runsc --version failed on ${NAME}-worker"
H list --all-namespaces -o json >"${BUNDLE}/versions/helm-list.json" 2>>"${ERRLOG}" || refuse "helm list failed"
docker exec "${NAME}-worker2" /opt/kata/bin/kata-runtime --version >"${BUNDLE}/versions/kata-runtime-version.txt" 2>>"${ERRLOG}" \
  || refuse "/opt/kata/bin/kata-runtime --version failed on ${NAME}-worker2 (the version is read from the runtime kata-deploy installed, never from the chart)"

# ── bundle predicates (over the raw files) ────────────────────────────
add_fail() { local f; for f in "${fails[@]:-}"; do [[ "${f}" != "$1" ]] || return 0; done; fails+=("$1"); }
json_ok() { [[ -s "$1" ]] && j_valid <"$1" >/dev/null 2>&1; }
passed_of() { j_passed <"$1" 2>/dev/null; }
evidence_lines() { j_output <"$1" 2>/dev/null | sed -n 's/.*runtime evidence: //p'; }
ev() { tr ' ' '\n' <<<"$2" | sed -n "s/^$1=//p" | head -n1; }

verify_pass() { # <CLASS> <runtimeclass> <class label>
  local class=$1 rcname=$2 dir="${BUNDLE}/$1" names name list line
  local suite="${dir}/suite/test-output.json" move="${dir}/move/test-output.json"
  : >"${dir}/sentinel.txt"
  json_ok "${suite}" || add_fail "${class} suite/test-output.json is missing or does not parse"
  json_ok "${move}" || add_fail "${class} move/test-output.json is missing or does not parse"
  if names="$(bash scripts/agent-sandbox-class-check.sh --sentinels 2>"${dir}/sentinels.err")" && [[ -n "${names}" ]]; then
    list="$(passed_of "${suite}")"; local movelist; movelist="$(passed_of "${move}")"
    for name in ${names} "${TESTS_SENTINEL_EXTRA}"; do
      if grep -qxF "${CONF_PKG}"$'\t'"${name}" <<<"${list}"; then echo "pass ${name}" >>"${dir}/sentinel.txt"
      else echo "NOT-PASS ${name}" >>"${dir}/sentinel.txt"; add_fail "${class}: ${name} did not pass in the suite"; fi
    done
    for name in "${MOVE_CASES[@]}"; do
      if grep -qxF "${MOVE_PKG}"$'\t'"${name}" <<<"${movelist}"; then echo "pass ${name}" >>"${dir}/sentinel.txt"
      else echo "NOT-PASS ${name}" >>"${dir}/sentinel.txt"; add_fail "${class}: ${name} did not pass"; fi
    done
  else
    echo "sentinel list unreadable" >>"${dir}/sentinel.txt"; add_fail "sentinel list unreadable"
  fi
  evidence_lines "${suite}" | grep "^class=${class} " >"${dir}/runtime-evidence.txt"
  line="$(head -n1 "${dir}/runtime-evidence.txt")"
  if [[ -z "${line}" ]]; then add_fail "${class}: no runtime evidence line in the suite output"
  else
    local handler marker gk nk owner rc node
    handler="$(ev handler "${line}")" marker="$(ev marker "${line}")" gk="$(ev guest_kernel "${line}")" nk="$(ev node_kernel "${line}")"
    owner="$(ev owner "${line}")" rc="$(ev runtimeclass "${line}")" node="$(ev node "${line}")"
    [[ "${gk}" != "${nk}" && -n "${gk}" ]] || add_fail "${class}: guest kernel equals the node kernel"
    [[ "${owner}" == Sandbox ]] || add_fail "${class}: runtime evidence owner is '${owner}'"
    [[ "${rc}" == "${rcname}" ]] || add_fail "${class}: runtime evidence runtimeclass is '${rc}'"
    if [[ "${class}" == CC2 ]]; then
      [[ "${handler}" == runsc* && "${marker}" == gVisor ]] || add_fail "CC2: handler '${handler}' or marker '${marker}' is not runsc and gVisor"
    else
      [[ "${handler}" == kata* && "${marker}" == none && "${node}" == "${NAME}-worker2" ]] || add_fail "CC3: handler '${handler}', marker '${marker}' or node '${node}' is not kata, none and ${NAME}-worker2"
    fi
  fi
  bash scripts/agent-sandbox-class-check.sh "${suite}" "${class}" "${rcname}" >"${dir}/class-evidence.txt" 2>&1 \
    || add_fail "${class}: the class check failed (see ${class}/class-evidence.txt)"
  if [[ "${class}" == CC3 ]]; then
    grep -qxF "${CONF_PKG}"$'\t'"TestConformanceK8sIsolatedPool" <<<"$(passed_of "${suite}")" \
      && echo "TestConformanceK8sIsolatedPool pass: scheduling proof only" >>"${dir}/sentinel.txt" \
      || add_fail "CC3: TestConformanceK8sIsolatedPool did not pass"
    if json_ok "${dir}/kata/test-output.json" && grep -qxF "${CONF_PKG}"$'\t'"TestConformanceK8sKata" <<<"$(passed_of "${dir}/kata/test-output.json")"; then
      echo "TestConformanceK8sKata pass: cluster qualification only" >>"${dir}/sentinel.txt"
    else add_fail "CC3: CC3/kata/test-output.json is missing, does not parse, or TestConformanceK8sKata did not pass"; fi
  fi
}

# ── 11. passes ───────────────────────────────────────────────────────────────
pass_base() { # <CLASS> <runtimeclass>: the env of all three invocations, one word per line
  printf '%s\n' WARDYN_TEST_K8S=1 WARDYN_TEST_K8S_AGENT_SANDBOX=1 "WARDYN_K8S_NAMESPACE=${NS}" "WARDYN_PROXY_IMAGE=${PROXY_IMG}" \
    "WARDYN_TEST_K8S_AGENT_IMAGE=${CONF_IMG}" "WARDYN_TEST_REQUIRE_CLASS=$1" "WARDYN_TEST_K8S_RUNTIMECLASS=$2" "KUBECONFIG=${SUITE_KC}"
  [[ "$1" != CC3 ]] || echo "WARDYN_TEST_K8S_ISOLATED_NODE=${NAME}-worker2"
}
do_pass() { # <CLASS> <runtimeclass>
  local class=$1 rcname=$2 dir="${BUNDLE}/$1" base
  mkdir -p "${dir}/suite" "${dir}/move"
  rm -f "${STATE}/guard.ok"; guard || refuse "the context guard failed before ${class}"
  mapfile -t base < <(pass_base "${class}" "${rcname}")
  say "${class}: the conformance suite"
  rm -rf test/reports/go/conformance-k8s
  # GOFLAGS carries -count=1 so no cached result stands in for a live suite (the Makefile target takes no flag for it).
  run_pass "${dir}/suite/make.log" env "${base[@]}" "GOFLAGS=${GOFLAGS} -count=1" make test-conformance-k8s "CONFORMANCE_K8S_TIMEOUT=${SUITE_TIMEOUT}"
  echo "make test-conformance-k8s rc=${PASS_RC}" >"${dir}/suite/rc.txt"
  cp test/reports/go/conformance-k8s/test-output.json "${dir}/suite/test-output.json" 2>/dev/null
  [[ "${PASS_RC}" == 0 ]] || add_fail "${class}: the suite exited ${PASS_RC}"
  say "${class}: the move cases"
  local mbase=("${base[@]/#WARDYN_TEST_K8S_AGENT_IMAGE=*/WARDYN_TEST_K8S_AGENT_IMAGE=${CC_IMG}}")
  run_pass "${dir}/move/test-output.json" env "${mbase[@]}" go test -tags k8s -json -count=1 -timeout "${MOVE_TIMEOUT}" \
    -run "^($(IFS='|'; echo "${MOVE_CASES[*]}"))\$" ./internal/runner/k8s/
  echo "go test (move) rc=${PASS_RC}" >"${dir}/move/rc.txt"
  [[ "${PASS_RC}" == 0 ]] || add_fail "${class}: the move cases exited ${PASS_RC}"
  if [[ "${class}" == CC3 ]]; then
    say "CC3: the Kata cluster qualification"
    mkdir -p "${dir}/kata"
    local kbase=() w
    for w in "${base[@]}"; do [[ "${w}" == WARDYN_TEST_K8S_AGENT_SANDBOX=* ]] || kbase+=("${w}"); done
    run_pass "${dir}/kata/test-output.json" env "${kbase[@]}" WARDYN_TEST_K8S_KATA_RUNTIMECLASS=wardyn-qual-kata \
      go test -tags k8s -json -count=1 -run '^TestConformanceK8sKata$' ./test/conformance/
    echo "go test (kata) rc=${PASS_RC}" >"${dir}/kata/rc.txt"
    [[ "${PASS_RC}" == 0 ]] || add_fail "CC3: the Kata case exited ${PASS_RC}"
  fi
  verify_pass "${class}" "${rcname}"
}
do_pass CC2 wardyn-qual-gvisor
[[ "${outcome_b}" == 1 ]] || do_pass CC3 wardyn-qual-kata
check_resources_after() { local kb; kb="$(avail_kb)"; ((kb >= ABORT_GB * 1048576)) || { echo ABORTED-MEMORY >"${BUNDLE}/RESULT"; exit 1; }; }
check_resources_after

# ── 13. the bundle checks, then RESULT ───────────────────────────────────────
# images.tsv, read the way the release evidence check reads it: three rows, each "<repo>:qual-<sha12>" with a
# sha256 id, and, in the column named for each node of cluster.txt, the same id.
cnodes="$(sed -n 's/^node: \([^[:space:]]\{1,\}\)$/\1/p' "${BUNDLE}/cluster.txt" | sort -u)"
irows="$(tail -n +2 "${BUNDLE}/images.tsv" | sed '/^$/d')"
n_irows=0; [[ -z "${irows}" ]] || n_irows="$(grep -c . <<<"${irows}")"
[[ "${n_irows}" == 3 ]] || add_fail "images.tsv has ${n_irows} image rows, not 3"
for want in wardyn/wardyn-proxy wardyn/conformance-agent wardyn/agent-claude-code; do
  line="$(awk -F'\t' -v i="${want}" 'index($1, i ":") == 1' <<<"${irows}")"
  if [[ -z "${line}" || "$(grep -c . <<<"${line}")" != 1 ]]; then add_fail "images.tsv has no single row for ${want}"; continue; fi
  [[ "$(cut -f1 <<<"${line}")" == "${want}:qual-${SHA12}" ]] || add_fail "images.tsv: ${want} is not tagged qual-${SHA12}"
  did="$(cut -f2 <<<"${line}")"
  [[ "${did}" =~ ^sha256:[0-9a-f]{64}$ ]] || add_fail "images.tsv: ${want} has id '${did}'"
  while IFS= read -r nn; do
    [[ -n "${nn}" ]] || continue
    col="$(awk -F'\t' -v n="${nn}" 'NR == 1 { for (i = 3; i <= NF; i++) if ($i == n) col = i } END { print col + 0 }' "${BUNDLE}/images.tsv")"
    if [[ "${col}" == 0 ]]; then add_fail "images.tsv has no column for node ${nn}"; continue; fi
    [[ "$(cut -f"${col}" <<<"${line}")" == "${did}" ]] || add_fail "images.tsv: ${want} on node ${nn} is not ${did}"
  done <<<"${cnodes}"
done
[[ "$(grep -c . <<<"${cnodes}")" == 3 ]] || add_fail "cluster.txt does not name three nodes"
[[ -z "$(awk -F'\t' 'NR > 1 && $4 == ""' "${BUNDLE}/created.tsv")" ]] || add_fail "created.tsv has a row with an empty uid"
for want in "RuntimeClass.*wardyn-qual-gvisor" "RuntimeClass.*wardyn-qual-kata" "Namespace.*${NS}"; do
  grep -qE "${want}" "${BUNDLE}/created.tsv" || add_fail "created.tsv has no row for ${want}"
done
# The chart's two policy templates render four policies, named <helm fullname>-<suffix>; each must be a created row.
for pol in sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints; do
  awk -F'\t' -v p="${pol}" '$1 == "ValidatingAdmissionPolicy" && length($3) > length(p) && substr($3, length($3) - length(p)) == "-" p { f = 1 } END { exit !f }' "${BUNDLE}/created.tsv" \
    || add_fail "created.tsv has no ValidatingAdmissionPolicy row named <release>-${pol}"
done
# The head must be the one step 4 saw (the evidence is for this commit).
if [[ "$(git rev-parse HEAD)" != "${SHA}" || "$(git rev-parse 'HEAD^{tree}')" != "${TREE}" || -n "$(git status --porcelain)" ]]; then
  fails=("head moved")
fi
if ((${#fails[@]})); then
  { printf 'FAIL'; printf ' %s;' "${fails[@]}"; echo; } | sed 's/;$//' >"${BUNDLE}/RESULT"
  cat "${BUNDLE}/RESULT"; exit 1
elif [[ "${outcome_b}" == 1 ]]; then echo KATA-UNAVAILABLE >"${BUNDLE}/RESULT"; echo "qual: KATA-UNAVAILABLE (outcome B)"; exit 3
fi
echo PASS >"${BUNDLE}/RESULT"; echo "qual: PASS"; exit 0
