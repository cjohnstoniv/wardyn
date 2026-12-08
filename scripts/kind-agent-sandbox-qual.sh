#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# scripts/kind-agent-sandbox-qual.sh: the local CC2 and CC3 qualification of the agent-sandbox backend, on a
# disposable kind cluster this run creates and deletes. It makes one cluster (a control plane, a worker with
# gVisor and a worker with Kata), builds the three images at the head, proves both runtimes from inside a pod,
# runs the conformance suite and the three move cases at CC2 and again at CC3, and writes one evidence bundle.
#
# Heavy: it needs about 15 GB of free memory, KVM and a docker daemon on this kernel. Run it from a worktree
# at the release sha with an empty `git status`, inside a gate slot and the heavy slot, one run at a time.
# It is opt-in: WARDYN_TEST_AGENT_SANDBOX_QUAL=1.
#
# It never reads or changes another cluster: every kubectl and helm call carries its own kubeconfig and
# context and is checked against the cluster it made. Objects are made with `kubectl create` only; an
# object that already exists refuses the run.
#
# Tools. helm, kind and every go command (the test compiles, the move and Kata cases, the suite, the kind build, the
# wardyn-rec build) run in containers from images pinned by digest, on the one docker daemon at
# /run/wardyn-docker.sock (this script sets DOCKER_HOST to it, whatever the caller had). No go, helm, kind or jq is
# run from PATH or from ~/.local/bin, and the script needs no go on the host. JSON is read with /usr/bin/python3
# (standard library only). Each container gets only the mounts its call needs (see helm_run and go_cmd).
#
# Exit codes: 0 PASS (outcome A); 1 FAIL or ABORTED-MEMORY; 2 refusal or setup error; 3 KATA-UNAVAILABLE
# (outcome B: the Kata VM does not boot here; the CC2 pass is kept); 75 memory or load not available, nothing
# was made; 77 not opted in.
#
# Inputs, all optional: QUAL_MIN_AVAILABLE_GB (15), QUAL_MAX_LOAD1 (100), QUAL_ABORT_AVAILABLE_GB (6),
# QUAL_EVIDENCE_DIR (local/evidence/agent-sandbox-qual/<sha>-<UTC stamp>). Test knobs: QUAL_MEMINFO,
# QUAL_LOADAVG, QUAL_DEVICES, QUAL_SOCK_STAT (the file whose group --group-add reads), QUAL_POLL_SECS, QUAL_POD_WAIT,
# QUAL_WATCH_SECS. The stop and teardown budgets (scripts/lib/kind-qual-stop.sh): QUAL_STOP_WAIT (30 s),
# QUAL_TEARDOWN_WAIT (120 s), QUAL_KILL_DOCKER_WAIT (10 s).
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"
# shellcheck source=scripts/lib/common.sh
. "${ROOT}/scripts/lib/common.sh"
# shellcheck source=scripts/lib/kind-qual-stop.sh
. "${ROOT}/scripts/lib/kind-qual-stop.sh"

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
GO_DIR="${STATE}/go"
mkdir -p "${DOCKER_CONFIG}" "${STATE}/helm" "${STATE}/chart" "${STATE}/dl" "${STATE}/bin" "${STATE}/home" "${STATE}/tmp" "${STATE}/rec" \
  "${GO_DIR}/mod" "${GO_DIR}/cache" "${GO_DIR}/tmp" "${GO_DIR}/home" "${GO_DIR}/path" "${GO_DIR}/reports"
# One daemon for everything. kind, the helm container and every docker call below use this socket: the "kind"
# docker network a helm container joins must be the one kind made. A DOCKER_HOST the caller had is replaced.
DOCKER_SOCK=/run/wardyn-docker.sock
export DOCKER_HOST="unix://${DOCKER_SOCK}"
wardyn_pick_docker_host
scrub_wardyn # wardyn_pick_docker_host exports WARDYN_DOCKER_SOCK; the passes get exactly the env step 11 names

# The tools that run in containers, pinned by digest. All but CLI_IMAGE must already be on the daemon: this script
# never pulls them. CLI_IMAGE (a docker CLI for kind to call) is pulled by its digest when it is absent.
# GO_IMAGE is golang:1.27.3 (Debian trixie; it must carry bash, which scripts/test-report.sh needs, and git, which a go build
# stamps from; the Alpine image of the same Go version has neither); KIND_VERSION is the kind release the node image in ci.yml was built for.
HELM_IMAGE="alpine/helm:3.17.2@sha256:b80eb190fca14707e94a5090235a3f1bf2f206f26761f2890d16a1e570386236"
GO_IMAGE="golang@sha256:e519d3b0a5b285e5aa53ab9eef02bc6bbb9cb04608389b743a136a9ce75f0d1e"
CLI_IMAGE="docker:28.5.2-cli@sha256:625d9431a9f54c5a2bc90f24f0e1c3d55b1349fd857dd85035f98c2c9acbdd4d"
KIND_VERSION="v0.23.0"
UIDGID="$(id -u):$(id -g)"
HELM_KC="${STATE}/helm.kubeconfig"

MIN_GB="${QUAL_MIN_AVAILABLE_GB:-15}" MAX_LOAD1="${QUAL_MAX_LOAD1:-100}" ABORT_GB="${QUAL_ABORT_AVAILABLE_GB:-6}"
MEMINFO="${QUAL_MEMINFO:-/proc/meminfo}" LOADAVG="${QUAL_LOADAVG:-/proc/loadavg}"
POLL="${QUAL_POLL_SECS:-3}" POD_WAIT="${QUAL_POD_WAIT:-240}"
NS="wardyn-conformance"
CI=".github/workflows/ci.yml" NIGHTLY=".github/workflows/nightly.yml"
keep_state=0 created=0 ledger_pending=0 outcome_b=0 built_tags=() fails=() NODES=() LEDGER_IDS="" WATCH_PID=""

# ── 15. teardown, from the trap, only when this process made the cluster ─────
# kill_tracked: stop the process group of the step now running (recorded by `tracked`): TERM, a grace period, KILL.
# Then ask the daemon to kill the step's container (by the id it wrote): a killed docker client leaves it running.
kill_tracked() {
  local pg t=0
  if [[ -s "${STATE}/pgid" ]]; then
    pg="$(cat "${STATE}/pgid")"
    # A recorded value that is not a number above 1 is never signalled: kill -- -0 and -1 reach far more than this step.
    if [[ "${pg}" =~ ^[0-9]+$ ]] && ((pg > 1)); then
      kill -TERM -- "-${pg}" 2>/dev/null
      while kill -0 -- "-${pg}" 2>/dev/null && ((t < ${QUAL_KILL_GRACE:-5})); do sleep 1; t=$((t + 1)); done
      kill -KILL -- "-${pg}" 2>/dev/null
    else
      echo "qual: the recorded process group '${pg}' is not a pid above 1; killing nothing" >&2
    fi
  fi
  [[ ! -s "${STATE}/run.cid" ]] || timeout --kill-after=2 "${QUAL_KILL_DOCKER_WAIT:-10}" docker kill "$(cat "${STATE}/run.cid")" >/dev/null 2>&1 || true
  return 0
}
on_exit() {
  local rc=$? keep=0
  trap - EXIT INT TERM HUP; IN_EXIT=1
  [[ -z "${WATCH_PID}" ]] || kill "${WATCH_PID}" 2>/dev/null
  kill_tracked
  # Independent of the process group and of the watchdog: the last container is stopped, and seen stopped, before teardown. One
  # not shown stopped is already in unstopped.cids, so run.cid is released. The failure is recorded (RESULT, the bundle, stderr)
  # before any other daemon call, since teardown's calls may stall; a later unconfirmed id is appended to it, never replacing it.
  runner_stop || rm -f "${STATE}/run.cid"
  # A cleanup that did not finish overrides a would-be success (0 PASS, 3 KATA-UNAVAILABLE) with a failure; every other code stays.
  if [[ -s "${STATE}/unstopped.cids" ]]; then keep=1; [[ "${rc}" != 0 && "${rc}" != 3 ]] || rc=1; report_unstopped; fi
  if [[ "${created}" == 1 ]]; then teardown || { keep=1; [[ "${rc}" != 0 && "${rc}" != 3 ]] || rc=1; mark_failed "the teardown did not complete"; }; fi
  runner_stop || rm -f "${STATE}/run.cid" # the client of teardown's own kind call, if it did not exit 0
  if [[ -s "${STATE}/unstopped.cids" ]]; then keep=1; [[ "${rc}" != 0 && "${rc}" != 3 ]] || rc=1; report_unstopped; fi
  # Only the three tags this run built, and only those; not while the daemon is known to be stalled.
  if ((${#built_tags[@]})) && [[ "${DAEMON_DOWN}" != 1 && "${TD_STALLED}" != 1 ]]; then timeout --kill-after=2 30 docker rmi "${built_tags[@]}" >/dev/null 2>&1 || true; fi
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
# j_suite_kubeconfig <token> [server]: the kubeconfig on stdin, its one user replaced by a token user (and, with a
# server, its first cluster's server replaced), pretty-printed.
j_suite_kubeconfig() {
  pyj 'for d in vals():
    d["users"] = [{"name": "wardynd", "user": {"token": sys.argv[1]}}]
    d["contexts"][0].setdefault("context", {})["user"] = "wardynd"
    if len(sys.argv) > 2:
        d["clusters"][0]["cluster"]["server"] = sys.argv[2]
    out(pretty(d))' "$@"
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

# ── containers: helm, go and kind ───────────────────────────────────────────
# helm_run <mode> <helm args...>: helm in its own container, never from PATH. Each mode has the network and the
# mounts its call needs, and no more; every one gets <state>/helm (the five HELM_* paths) writable. "kind" below is the
# docker network kind made for this cluster (selected by name; this script has not checked that it blocks egress).
#   none        version: no network, nothing else mounted;
#   render      template: no network; only the chart directory deploy/helm/wardyn, read-only;
#   kind        get manifest, list: the kind network, and the internal kubeconfig (HELM_KC) read-only;
#   kind-chart  install: the same, plus the downloaded chart and the values file, read-only;
#   egress      pull: the default bridge, and the chart download directory writable. No kubeconfig, no worktree.
helm_run() {
  local net=$1; shift
  local a=(--rm --pull=never --read-only --tmpfs /tmp --user "${UIDGID}" -e HOME=/tmp -w /tmp
    -e "HELM_CONFIG_HOME=${HELM_CONFIG_HOME}" -e "HELM_CACHE_HOME=${HELM_CACHE_HOME}" -e "HELM_DATA_HOME=${HELM_DATA_HOME}"
    -e "HELM_REGISTRY_CONFIG=${HELM_REGISTRY_CONFIG}" -e "HELM_REPOSITORY_CONFIG=${HELM_REPOSITORY_CONFIG}"
    -v "${STATE}/helm:${STATE}/helm")
  case "${net}" in
  none) a+=(--network none) ;;
  render) a+=(--network none -v "${ROOT}/deploy/helm/wardyn:${ROOT}/deploy/helm/wardyn:ro" -w "${ROOT}") ;;
  kind) a+=(--network kind -v "${HELM_KC}:${HELM_KC}:ro") ;;
  kind-chart) a+=(--network kind -v "${HELM_KC}:${HELM_KC}:ro" -v "${STATE}/chart:${STATE}/chart:ro" -v "${STATE}/kata-values.yaml:${STATE}/kata-values.yaml:ro") ;;
  egress) a+=(--network bridge -v "${STATE}/chart:${STATE}/chart") ;;
  *) echo "qual: helm_run: unknown mode '${net}'" >&2; return 2 ;;
  esac
  docker -H "unix://${DOCKER_SOCK}" run "${a[@]}" "${HELM_IMAGE}" "$@"
}
# go_cmd <network> [-v <mount> | -e <env> | -w <dir>]... <command...>: sets GOARGV to a docker run of the pinned go image
# (never a go on the host), to run as "${GOARGV[@]}" (an array, so `tracked` can exec it). Always: the caller's uid:gid,
# a read-only root, GOMODCACHE, GOCACHE, GOPATH and the temp dir under <state>/go (the one mount every call has,
# with GOFLAGS=-modcacherw so the state dir can be removed), no docker socket, no home mount. The caller adds the rest:
# the worktree read-only, a build's output directory, a kubeconfig. A killed step's container is found by id so it can be
# kill it (kill_tracked), since killing the docker client alone does not stop it: --cidfile records the container's own
# id, and the caller removes a stale file first (fresh_cid).
GOARGV=()
go_cmd() {
  local net=$1; shift
  GOARGV=(docker -H "unix://${DOCKER_SOCK}" run --rm --cidfile "${STATE}/run.cid" --pull=never --read-only --user "${UIDGID}" --network "${net}"
    -e "HOME=${GO_DIR}/home" -e "TMPDIR=${GO_DIR}/tmp" -e "GOPATH=${GO_DIR}/path" -e "GOMODCACHE=${GO_DIR}/mod" -e "GOCACHE=${GO_DIR}/cache"
    -e GOTOOLCHAIN=local -e "GOFLAGS=${GOFLAGS_RUN}" -e "GOGC=${GOGC_RUN}" -e "GOMAXPROCS=${GOMAXPROCS_RUN}"
    -v "${GO_DIR}:${GO_DIR}" -w "${GO_DIR}")
  while (($#)) && [[ "$1" == -v || "$1" == -e || "$1" == -w ]]; do GOARGV+=("$1" "$2"); shift 2; done
  GOARGV+=("${GO_IMAGE}" "$@")
}
GOFLAGS_RUN="-modcacherw" GOGC_RUN="50" GOMAXPROCS_RUN="8"
# The worktree, read-only, as the working directory: for every go call that reads the source.
SRC_MOUNT=(-v "${ROOT}:${ROOT}:ro" -w "${ROOT}")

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
for need in docker kubectl git curl; do command -v "${need}" >/dev/null 2>&1 || refuse "${need} is not on PATH"; done
[[ -x "${PYJ}" ]] || refuse "${PYJ} is not there (it reads the JSON)"
for d in ${QUAL_DEVICES:-/dev/kvm /dev/vhost-vsock /dev/vhost-net}; do [[ -c "${d}" ]] || refuse "${d} is not a character device"; done
[[ "$(docker info -f '{{.Name}}')" == "$(uname -n)" ]] || refuse "the docker daemon is in another VM (its name is not $(uname -n)): it cannot pass /dev/kvm through"
# helm and the go image must be on the daemon already, and are never pulled; kind's docker CLI image is pulled by digest.
for img in "${HELM_IMAGE}" "${GO_IMAGE}"; do
  docker image inspect "${img}" >/dev/null 2>&1 || refuse "the image ${img} is not on the docker daemon at ${DOCKER_HOST}; this script never pulls it (load it first)"
done
# The socket's group, for --group-add: a container user that is not root needs it to use the socket.
SOCK_GID="$(stat -c %g "${QUAL_SOCK_STAT:-${DOCKER_SOCK}}" 2>/dev/null)" && [[ "${SOCK_GID}" =~ ^[0-9]+$ ]] || refuse "cannot read the group of ${QUAL_SOCK_STAT:-${DOCKER_SOCK}}"
# The go runner: every go command below runs in GO_IMAGE. Check it works before anything is pulled, built or made.
go_cmd none go version
fresh_cid || refuse "the runner container ${RUNNER_UNSTOPPED} could not be shown stopped"
go_v="$("${GOARGV[@]}" 2>"${STATE}/go-runner.err")" && [[ "${go_v}" == "go version go"* ]] \
  || refuse "the go runner (the container image ${GO_IMAGE}) cannot run 'go version': $(head -n2 "${STATE}/go-runner.err") ${go_v}"
rm -f "${STATE}/run.cid" # the client exited 0: its container has exited
docker image inspect "${CLI_IMAGE}" >/dev/null 2>&1 || docker pull -q "${CLI_IMAGE}" >/dev/null || refuse "the image ${CLI_IMAGE} is not on the docker daemon at ${DOCKER_HOST} and cannot be pulled"
ver_ge() { [[ "$(printf '%s\n%s\n' "${1#v}" "${2#v}" | sort -V | head -n1)" == "${2#v}" ]]; }
SHA="$(git rev-parse HEAD)"; SHA12="${SHA:0:12}"
NAME="wardyn-sandbox-qual-${SHA:0:8}"
[[ "${NAME}" =~ ^wardyn-sandbox-qual-[0-9a-f]{8}$ ]] || refuse "the cluster name ${NAME} is not wardyn-sandbox-qual-<8 hex>"
# kubectl is asked for its client version only, and still carries the kubeconfig and context flags.
# KIND_CMD: the kind CLI (built just below into <state>/bin) in a container with a docker CLI, the daemon's socket
# mounted and no network. It mounts the whole state directory at its own path because it must write the kubeconfig
# there (ADMIN_KC and its lock file), read kind.yaml and use a temp directory for `kind load`; it has no network.
KIND_CMD=(docker -H "unix://${DOCKER_SOCK}" run --rm --cidfile "${STATE}/run.cid" --pull=never --network none --read-only --user "${UIDGID}" --group-add "${SOCK_GID}"
  -e "HOME=${STATE}/home" -e "TMPDIR=${STATE}/tmp" -e DOCKER_HOST=unix:///var/run/docker.sock -e "DOCKER_CONFIG=${DOCKER_CONFIG}"
  -v "${DOCKER_SOCK}:/var/run/docker.sock" -v "${STATE}:${STATE}" -w "${STATE}" --entrypoint "${STATE}/bin/kind" "${CLI_IMAGE}")
# A client that exits 0 has seen its container exit, so its id is released; any other end leaves it for fresh_cid to settle.
kind_run() { local rc; fresh_cid || return 1; "${KIND_CMD[@]}" "$@"; rc=$?; ((rc != 0)) || rm -f "${STATE}/run.cid"; return "${rc}"; } # a kind call that is not a tracked step
# kind is built once, from its pinned release, in the go runner on the default bridge (the module download is the
# only network use), mounting only <state>/go and the output directory <state>/bin. Nothing builds or runs a kind on PATH.
go_cmd bridge -v "${STATE}/bin:${STATE}/bin" -e "GOBIN=${STATE}/bin" -e CGO_ENABLED=0 go install "sigs.k8s.io/kind@${KIND_VERSION}"
fresh_cid || refuse "the runner container ${RUNNER_UNSTOPPED} could not be shown stopped"
"${GOARGV[@]}" >"${STATE}/kind-build.log" 2>&1 \
  || { tail -n 15 "${STATE}/kind-build.log" >&2; refuse "cannot build kind ${KIND_VERSION}"; }
rm -f "${STATE}/run.cid"
[[ -x "${STATE}/bin/kind" ]] || refuse "the kind build left no ${STATE}/bin/kind"
KIND_V="$(kind_run version | awk '{print $2}')"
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
  clusters="$(kind_run get clusters 2>"${STATE}/kind-get.err")" || refuse "kind get clusters failed: $(head -n2 "${STATE}/kind-get.err")"
  leftover="$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=${NAME}")" || refuse "docker ps failed while looking for an earlier ${NAME}"
  if grep -qxF "${NAME}" <<<"${clusters}" || [[ -n "${leftover}" ]]; then
    # It may be somebody else's, so only a look at it is offered, on the daemon this script uses.
    printf 'qual: REFUSED: a cluster or container named %s exists from an earlier run; this run never reuses or deletes it.\nqual: to look at it: docker -H unix://%s ps -a --filter label=io.x-k8s.kind.cluster=%s\n' \
      "${NAME}" "${DOCKER_SOCK}" "${NAME}" >&2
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
# kind create is given this image by name, and must find it on the daemon: it is never pulled implicitly.
docker image inspect "${NODE_IMAGE}" >/dev/null 2>&1 || refuse "the image ${NODE_IMAGE} is not on the docker daemon at ${DOCKER_HOST}; this script never pulls it (load it first)"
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
# The adoption policies render with the same release and ServiceAccount, bound to the governed test namespace.
GOV_NS="wardyn-governed-test"
policies="$(helm_run render template wardyn deploy/helm/wardyn -n wardyn "${CHART_VALUES[@]}" --set serviceAccount.name=wardynd \
  --set "k8s.adoption.namespaces={${GOV_NS}}" --kube-version 1.30.0 --api-versions admissionregistration.k8s.io/v1 \
  --show-only templates/agent-sandbox-policy.yaml --show-only templates/agent-sandbox-keep-policy.yaml \
  --show-only templates/pod-adoption-policy.yaml)" || refuse "helm template of the policies failed"
# The Role and RoleBinding of the governed namespace come from the same chart render, the rest of rbac.yaml dropped.
adoption_rbac="$(helm_run render template wardyn deploy/helm/wardyn -n wardyn "${CHART_VALUES[@]}" --set serviceAccount.name=wardynd \
  --set "k8s.adoption.namespaces={${GOV_NS}}" --kube-version 1.30.0 --api-versions admissionregistration.k8s.io/v1 --show-only templates/rbac.yaml \
  | "${PYJ}" -I -c 'import re, sys
gov = sys.argv[1]
docs = re.split(r"(?m)^---[ \t]*$", sys.stdin.read())
sys.stdout.write("".join("---" + d for d in docs if re.search(r"(?m)^  namespace: \"?" + re.escape(gov) + r"\"?$", d)))' "${GOV_NS}")" || refuse "helm template of the governed namespace's Role failed"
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
  fresh_cid || refuse "the runner container ${RUNNER_UNSTOPPED} could not be shown stopped, so the next step does not start"
  if [[ "${err}" == '&1' ]]; then
    setsid bash -c 'echo "$$" >"$1"; shift; exec "$@"' _ "${STATE}/pgid" "$@" >"${out}" 2>&1 &
  else
    setsid bash -c 'echo "$$" >"$1"; shift; exec "$@"' _ "${STATE}/pgid" "$@" >"${out}" 2>"${err}" &
  fi
  wait "$!"; TRACK_RC=$?
  rm -f "${STATE}/pgid"
  # A client that exited 0 has seen its container exit; any other end leaves the container's fate to runner_stop.
  ((TRACK_RC != 0)) || rm -f "${STATE}/run.cid"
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
GOFLAGS_RUN="-modcacherw ${GOFLAGS:--p=1}" GOGC_RUN="${GOGC:-50}" GOMAXPROCS_RUN="${GOMAXPROCS:-8}"
mkdir -p test/reports # the mount point of <state>/go/reports in the go runner (git ignores it)
say "compiling the k8s test binaries (no tests run)"
# On the default bridge: the module download. The packages compiled here include internal/api and internal/store
# (the runner/k8s tests import them), so this is the peak of memory use; ./test/conformance/ does not.
go_cmd bridge "${SRC_MOUNT[@]}" go test -tags k8s -count=1 -timeout "${SUITE_TIMEOUT}" -run '^$' ./test/conformance/ ./internal/runner/k8s/
run_logged compile "${GOARGV[@]}"
# The images are built at this head, tagged with it, and their ids recorded. A tag is queued for removal only
# after its build succeeded.
say "building the three images at ${SHA12}"
run_logged build-proxy bash -c 'export WARDYN_BUILD_GOMODCACHE="$2"
  # shellcheck source=scripts/lib/image-build.sh
  . scripts/lib/image-build.sh
  wardyn_go_image_build -f deploy/compose/Dockerfile.proxy -t "$1" .' _ "${PROXY_IMG}" "${GO_DIR}/mod"
built_tags+=("${PROXY_IMG}")
# MUST MATCH the Makefile target build-conformance-agent-image: wardyn-rec built for linux with no cgo, staged alone as the
# build context of deploy/kind/Dockerfile.conformance-agent. The go build runs in the go runner, writing only <state>/rec
# (-buildvcs=false: the worktree's .git is a file pointing outside the mounted tree).
go_cmd bridge "${SRC_MOUNT[@]}" -v "${STATE}/rec:${STATE}/rec" -e CGO_ENABLED=0 -e GOOS=linux go build -buildvcs=false -o "${STATE}/rec/wardyn-rec" ./cmd/wardyn-rec
run_logged build-wardyn-rec "${GOARGV[@]}"
run_logged build-conformance docker build -f deploy/kind/Dockerfile.conformance-agent -t "${CONF_IMG}" "${STATE}/rec"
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
# kind runs with no network, so it cannot test which host port is free: the API server's address and port are chosen
# here, on the host, and written into the config.
API_PORT="$("${PYJ}" -I -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')" || refuse "cannot pick a free port for the API server"
[[ "${API_PORT}" =~ ^[0-9]+$ ]] || refuse "the free port '${API_PORT}' is not a number"
cat >"${STATE}/kind.yaml" <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  apiServerAddress: 127.0.0.1
  apiServerPort: ${API_PORT}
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
kind_run get kubeconfig --internal --name "${NAME}" >"${HELM_KC}" || refuse "cannot read the internal kubeconfig of ${NAME}"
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
      [runtime]
      disable_guest_empty_dir = true
nodeSelector:
  pool: isolated
snapshotter:
  setup: []
YAML
# Helm 3.17 writes the "Pulled:" and "Digest:" lines of an OCI pull to stderr, so stderr is read: into a private file, kept
# in the bundle when the pull is refused. The pull must exit 0 and print exactly one Digest line, the pinned one.
pull_err="${STATE}/helm-pull.err"
pull_refused() { cp "${pull_err}" "${BUNDLE}/helm-pull.err" 2>/dev/null; refuse "$1 (the pull's stderr is kept in ${BUNDLE}/helm-pull.err)"; }
helm_run egress pull "${KATA_CHART}" --version "${KATA_VERSION}" --destination "${STATE}/chart" >"${STATE}/helm-pull.out" 2>"${pull_err}" \
  || pull_refused "cannot pull the kata-deploy chart"
mapfile -t pull_digests < <(sed -n 's/^Digest: //p' "${pull_err}")
((${#pull_digests[@]} == 1)) || pull_refused "the pull printed ${#pull_digests[@]} Digest lines, not one"
[[ "${pull_digests[0]}" == "${KATA_DIGEST}" ]] || pull_refused "the kata-deploy chart ${KATA_VERSION} is not the pinned digest ${KATA_DIGEST}: it is ${pull_digests[0]}"
[[ -s "${STATE}/chart/kata-deploy-${KATA_VERSION}.tgz" ]] || pull_refused "the pull left no kata-deploy-${KATA_VERSION}.tgz"
helm_run kind-chart --kubeconfig "${HELM_KC}" --kube-context "kind-${NAME}" install kata-deploy "${STATE}/chart/kata-deploy-${KATA_VERSION}.tgz" -n kube-system -f "${STATE}/kata-values.yaml" || refuse "helm install of kata-deploy failed"
step_row "kata-deploy-${KATA_VERSION}" "${KATA_DIGEST}"
manifest="$(H get manifest kata-deploy -n kube-system)" || refuse "cannot read the kata-deploy manifest"
K get -f - -o json <<<"${manifest}" | j_rows items >>"${BUNDLE}/created.tsv"
kata_labelled() { [[ "$(K get node "${NAME}-worker2" -o 'jsonpath={.metadata.labels.katacontainers\.io/kata-runtime}')" == true ]]; }
wait_until 900 "kata-deploy" kata_labelled || refuse "${NAME}-worker2 never got katacontainers.io/kata-runtime=true"
K taint node "${NAME}-worker2" isolated=true:NoSchedule || refuse "cannot taint ${NAME}-worker2"
# kata-qemu backs guest memory with a shared file in /dev/shm (virtio-fs needs share=on: Kata 3.32's virtcontainers/qemu.go,
# setupFileBackedMem), and a kind node's /dev/shm is docker's default 64 MiB tmpfs. A 512 MiB guest then faults once it has
# touched more than that (KVM_RUN: Bad address), its agent never answers, and the shim gives up with "timed out connecting to
# vsock". The size is a cap, not a reservation: it bounds what the Kata VMs on this node can hold. kata-node.txt records it.
KATA_SHM=4g
{ echo '--- /dev/shm before'; docker exec "${NAME}-worker2" df -k /dev/shm; } >"${BUNDLE}/kata-node.txt" 2>&1
docker exec "${NAME}-worker2" mount -o "remount,size=${KATA_SHM}" /dev/shm || refuse "cannot resize /dev/shm on ${NAME}-worker2 to ${KATA_SHM}"
{
  echo "--- /dev/shm after remount,size=${KATA_SHM}"; docker exec "${NAME}-worker2" df -k /dev/shm
  echo '--- pid 1'; docker exec "${NAME}-worker2" grep -E '^(Seccomp|NoNewPrivs|CapEff):' /proc/1/status
  echo '--- devices'; docker exec "${NAME}-worker2" ls -l /dev/kvm /dev/vhost-vsock /dev/vhost-net
} >>"${BUNDLE}/kata-node.txt" 2>&1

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
# MUST MATCH ci.yml conformance-k8s-agent-sandbox, step "Create the governed test namespace": a dedicated namespace that
# enforces Pod Security restricted (no pinned version, which readiness refuses), with the chart's Role and RoleBinding for it.
create_obj "namespace ${GOV_NS}" -f - <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: ${GOV_NS}
  labels:
    pod-security.kubernetes.io/enforce: restricted
YAML
[[ -n "${adoption_rbac}" ]] || refuse "the chart rendered no Role for the governed namespace ${GOV_NS}"
create_obj "governed namespace Role and RoleBinding" -f - <<<"${adoption_rbac}"
create_obj "namespace wardyn" namespace wardyn
create_obj "serviceaccount wardynd" serviceaccount wardynd -n wardyn
create_obj "clusterrolebinding wardyn-conformance-wardynd" clusterrolebinding wardyn-conformance-wardynd --clusterrole=cluster-admin --serviceaccount=wardyn:wardynd
# mint_suite_kc: a fresh wardynd token and the suite's kubeconfig made from it, checked to be that account. One pass (the suite,
# 108m at most, and the move step, 48m) must fit in a token, so each pass makes its own: a slow CC2 pass cannot leave CC3 with
# a token that expired. 4 hours covers one pass and the Kata case with margin.
mint_suite_kc() {
  local token base server who cp_ip
  token="$(K -n wardyn create token wardynd --duration=4h)" || refuse "cannot make the wardynd token"
  base="$(K config view --raw --minify --flatten -o json)" || refuse "cannot read the cluster's connection"
  # The suite runs in the go runner on the kind network, so its kubeconfig's server is the control plane there. It is the node's
  # InternalIP, not its name: the driver's egress canary dials the kubeconfig's host:port from a pod, and a node's container name
  # is not one a pod resolves (ci.yml, "Repoint KUBECONFIG at the node's internal IP", does the same). The apiserver's certificate
  # names the node's IP.
  cp_ip="$(K get node "${NAME}-control-plane" -o 'jsonpath={.status.addresses[?(@.type=="InternalIP")].address}')" || refuse "cannot read the control plane's InternalIP"
  [[ "${cp_ip}" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || refuse "the control plane's InternalIP '${cp_ip}' is not an IPv4 address"
  j_suite_kubeconfig "${token}" "https://${cp_ip}:6443" <<<"${base}" >"${SUITE_KC}" && chmod 600 "${SUITE_KC}"
  j_ca <<<"${base}" | base64 -d >"${STATE}/ca.pem"
  server="$(j_server <<<"${base}")"
  who="$(curl -fsS --cacert "${STATE}/ca.pem" -H "Authorization: Bearer ${token}" -H 'Content-Type: application/json' -X POST \
    "${server}/apis/authentication.k8s.io/v1/selfsubjectreviews" -d '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview"}' | j_username)"
  [[ "${who}" == system:serviceaccount:wardyn:wardynd ]] || refuse "the suite would run as '${who}'"
}
mint_suite_kc

# ── 10 (second half). load the images; every node must hold the id docker has ─
say "loading the images"
kind_run load docker-image "${IMAGES[@]}" --name "${NAME}" || refuse "kind load failed"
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
# kata_diag: what the Kata worker and this host show when the Kata proof pod does not start, for kata-diag.txt. Each read is
# bounded in time and output, and its failure is recorded, never acted on. The runtime logs qemu's stderr at error level.
KATA_CONF=/opt/kata/share/defaults/kata-containers/runtimes/qemu/configuration-qemu.toml
kdx() { echo "--- $*"; timeout --kill-after=5 120 docker exec "${NAME}-worker2" "$@" 2>&1 | tail -n 300; }
kata_diag() {
  kdx df -k /dev/shm
  kdx /opt/kata/bin/kata-runtime --config "${KATA_CONF}" check --verbose --no-network-checks
  kdx /opt/kata/bin/kata-runtime --config "${KATA_CONF}" env
  kdx sh -c "cat ${KATA_CONF%/*}/config.d/*.toml"
  kdx journalctl --no-pager -o short-precise -t kata -n 300
  kdx journalctl --no-pager -o short-precise -u containerd -n 300
  kdx sh -c 'grep -H . /proc/sys/net/vsock/* 2>&1; ls -l /run/vc/vm 2>&1'
  echo '--- host'; lsmod 2>&1 | grep -E '^(vhost|vsock|vmw_vsock|kvm)'; grep -H . /proc/sys/net/vsock/* 2>&1; ls -l /dev/kvm /dev/vhost-vsock /dev/vhost-net 2>&1
}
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
  kata_diag >"${BUNDLE}/kata-diag.txt" 2>&1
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
kind_run version >"${BUNDLE}/versions/kind-version.txt" 2>>"${ERRLOG}" || refuse "kind version failed"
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
    "WARDYN_TEST_K8S_AGENT_IMAGE=${CONF_IMG}" "WARDYN_TEST_REQUIRE_CLASS=$1" "WARDYN_TEST_K8S_RUNTIMECLASS=$2" "KUBECONFIG=${SUITE_KC}" \
    "WARDYN_TEST_ADOPTION_NS=${GOV_NS}"
  [[ "$1" != CC3 ]] || echo "WARDYN_TEST_K8S_ISOLATED_NODE=${NAME}-worker2"
}
do_pass() { # <CLASS> <runtimeclass>
  local class=$1 rcname=$2 dir="${BUNDLE}/$1" base
  mkdir -p "${dir}/suite" "${dir}/move"
  mint_suite_kc # this pass's own token, so a long earlier pass cannot have used up its lifetime
  rm -f "${STATE}/guard.ok"; guard || refuse "the context guard failed before ${class}"
  mapfile -t base < <(pass_base "${class}" "${rcname}")
  # The go runner's mounts for a pass beyond the worktree: where test-report.sh writes, and the suite's own kubeconfig (read-only).
  local tvols=(-v "${GO_DIR}/reports:${ROOT}/test/reports" -v "${SUITE_KC}:${SUITE_KC}:ro") tenv=() w
  for w in "${base[@]}"; do tenv+=(-e "${w}"); done
  say "${class}: the conformance suite"
  rm -rf "${GO_DIR}/reports/go/conformance-k8s"
  # What `make test-conformance-k8s` runs, in the go runner: GOFLAGS carries -count=1 so no cached result stands in for a live
  # suite. The worktree is read-only there, so test/reports is the one writable mount (<state>/go/reports).
  go_cmd kind "${SRC_MOUNT[@]}" "${tvols[@]}" "${tenv[@]}" -e WARDYN_TEST_K8S=1 -e WARDYN_TEST_REPORT_COVER=0 -e "GOFLAGS=${GOFLAGS_RUN} -count=1" \
    bash scripts/test-report.sh conformance-k8s -tags k8s -timeout "${SUITE_TIMEOUT}" ./test/conformance/...
  run_pass "${dir}/suite/make.log" "${GOARGV[@]}"
  echo "suite (test-report.sh conformance-k8s) rc=${PASS_RC}" >"${dir}/suite/rc.txt"
  cp "${GO_DIR}/reports/go/conformance-k8s/test-output.json" "${dir}/suite/test-output.json" 2>/dev/null
  [[ "${PASS_RC}" == 0 ]] || add_fail "${class}: the suite exited ${PASS_RC}"
  say "${class}: the move cases"
  local mbase=("${base[@]/#WARDYN_TEST_K8S_AGENT_IMAGE=*/WARDYN_TEST_K8S_AGENT_IMAGE=${CC_IMG}}") menv=() w
  for w in "${mbase[@]}"; do menv+=(-e "$w"); done
  go_cmd kind "${SRC_MOUNT[@]}" "${tvols[@]}" "${menv[@]}" go test -tags k8s -json -count=1 -timeout "${MOVE_TIMEOUT}" \
    -run "^($(IFS='|'; echo "${MOVE_CASES[*]}"))\$" ./internal/runner/k8s/
  run_pass "${dir}/move/test-output.json" "${GOARGV[@]}"
  echo "go test (move) rc=${PASS_RC}" >"${dir}/move/rc.txt"
  [[ "${PASS_RC}" == 0 ]] || add_fail "${class}: the move cases exited ${PASS_RC}"
  if [[ "${class}" == CC3 ]]; then
    say "CC3: the Kata cluster qualification"
    mkdir -p "${dir}/kata"
    local kenv=()
    for w in "${base[@]}"; do [[ "${w}" == WARDYN_TEST_K8S_AGENT_SANDBOX=* ]] || kenv+=(-e "${w}"); done
    # The case skips without /dev/kvm on the host it runs on: the node, read-only, so only its presence is seen.
    go_cmd kind "${SRC_MOUNT[@]}" "${tvols[@]}" -v /dev/kvm:/dev/kvm:ro "${kenv[@]}" -e WARDYN_TEST_K8S_KATA_RUNTIMECLASS=wardyn-qual-kata \
      go test -tags k8s -json -count=1 -run '^TestConformanceK8sKata$' ./test/conformance/
    run_pass "${dir}/kata/test-output.json" "${GOARGV[@]}"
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
