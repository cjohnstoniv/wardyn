#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# scripts/test-kind-agent-sandbox-qual.sh: drives scripts/kind-agent-sandbox-qual.sh with fake docker, kind,
# kubectl, make, go and curl on PATH, in a scratch git repo and a scratch HOME. helm, kind and the go build of kind
# run in containers, so the fake docker answers `run` for their images and logs each as a helm or kind call. No
# daemon, cluster or network is used, and no jq: the JSON is made and read with python. A kind, helm or jq run
# from PATH is a VIOLATION in the log. Each case asserts an exit code, the fakes' log and (where the script writes
# one) RESULT.
set -euo pipefail

# Throwaway repos get no background git: a commit can leave detached auto-maintenance writing under .git
# when the EXIT trap runs rm -rf (#3328).
export GIT_CONFIG_COUNT=3 GIT_CONFIG_KEY_0=maintenance.auto GIT_CONFIG_VALUE_0=false GIT_CONFIG_KEY_1=gc.auto GIT_CONFIG_VALUE_1=0 GIT_CONFIG_KEY_2=gc.autoDetach GIT_CONFIG_VALUE_2=false
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail() { echo "FAIL: $*" >&2; exit 1; }

T="$(mktemp -d)"
trap 'rm -rf "${T}"' EXIT
HOME_T="${T}/home"
mkdir -p "${HOME_T}/.kube"
# No case reads or writes the caller's home: every case runs with HOME under T.
[[ "${HOME_T}" == "${T}"/* && "${T}" == /* ]] || { echo "test: HOME_T is not under the scratch dir" >&2; exit 2; }
echo "apiVersion: v1 # another context" >"${HOME_T}/.kube/config"
HOME_SUM="$(sha256sum "${HOME_T}/.kube/config")"

# py_json_server <file>: .serverVersion.gitVersion of a JSON file, or nothing (python in place of jq).
py_json_server() { /usr/bin/python3 -I -c 'import sys, json
v = json.load(open(sys.argv[1])).get("serverVersion", {}).get("gitVersion")
if v: print(v)' "$1"; }

# ── the fakes: one script, linked under each tool's name ─────────────────────
BIN="${T}/bin"; mkdir -p "${BIN}"
cat >"${BIN}/fake" <<'FAKE'
#!/usr/bin/env bash
tool="$(basename "$0")"
D="${FAKE_DIR}"
scen() { [[ " ${FAKE_SCEN:-} " == *" $1 "* ]]; }
case "${tool}" in sha512sum | sha256sum)
  for a in "$@"; do [[ "${a}" == -c ]] && { cat >/dev/null; if scen sha-bad; then echo "fake: FAILED" >&2; exit 1; fi; echo "fake: OK"; exit 0; }; done
  exec "/usr/bin/${tool}" "$@" ;;
esac
# logline <tool> <args...>: one tab-separated line; field 17 is DOCKER_HOST, 18 and 19 the network and volumes of a container call.
LOG_TAIL=""
logline() {
  local t=$1; shift
  printf '%s\t%s\tKC=%s\tHCH=%s\tHCA=%s\tHDA=%s\tHRC=%s\tHRP=%s\tPROXY=%s\tAGENT=%s\tNS=%s\tCLASS=%s\tSBX=%s\tRC=%s\tISO=%s\tGOFLAGS=%s\tDH=%s%s\n' \
    "${t}" "$*" "${KUBECONFIG-}" "${HELM_CONFIG_HOME-}" "${HELM_CACHE_HOME-}" "${HELM_DATA_HOME-}" "${HELM_REGISTRY_CONFIG-}" "${HELM_REPOSITORY_CONFIG-}" \
    "${WARDYN_PROXY_IMAGE-}" "${WARDYN_TEST_K8S_AGENT_IMAGE-}" "${WARDYN_K8S_NAMESPACE-}" "${WARDYN_TEST_REQUIRE_CLASS-}" "${WARDYN_TEST_K8S_AGENT_SANDBOX-}" "${WARDYN_TEST_K8S_RUNTIMECLASS-}" "${WARDYN_TEST_K8S_ISOLATED_NODE-}" "${GOFLAGS-}" "${DOCKER_HOST-}" "${LOG_TAIL}" >>"${D}/log"
}
logline "${tool}" "$@"
py() { local c=$1; shift; /usr/bin/python3 -I -c "${c}" "$@"; }
# daemon_job: with daemon-job, the container this run's client started goes on living on the "daemon" (its own session, so a
# killed client leaves it); docker kill <cid> ends it unless kill-fails, docker inspect reads whether it is still alive.
daemon_job() {
  scen daemon-job || return 0
  setsid bash -c 'echo "$$" >"$1"; exec sleep 40' _ "${D}/job.$(cat "${cidf}")" >/dev/null 2>&1 </dev/null &
  for _ in 1 2 3 4 5 6 7 8 9 10; do [[ -s "${D}/job.$(cat "${cidf}")" ]] && break; sleep 0.1; done
}
job_alive() { local pid st; pid="$(cat "${D}/job.$1" 2>/dev/null)"; [[ -n "${pid}" ]] || return 1; st="$(awk '{print $3}' "/proc/${pid}/stat" 2>/dev/null)"; [[ -n "${st}" && "${st}" != Z ]]; }
imgid() { printf 'sha256:%s\n' "$(printf '%s' "$1" | /usr/bin/sha256sum | cut -c1-64)"; }
ids() { printf '%064d\n' 1 2; if scen ids-differ && (($(cat "${D}/psq") >= 2)); then printf 'deadbeef%056d\n' 0; else printf '%064d\n' 3; fi; }
pass_event() { py 'import sys, json; print(json.dumps({"Action": "pass", "Package": sys.argv[1], "Test": sys.argv[2]}, separators=(",", ":")))' "$1" "$2"; }
CONF=github.com/cjohnstoniv/wardyn/test/conformance MOVE=github.com/cjohnstoniv/wardyn/internal/runner/k8s
items() { py 'import sys, json
rows = [l.rstrip("\n").split("\t") for l in sys.stdin if l.strip()]
print(json.dumps({"kind": "List", "items": [{"kind": r[0], "metadata": {"name": r[1], "uid": "uid-" + r[1]}} for r in rows]}))'; }
do_helm() {
  while [[ "${1-}" == --kubeconfig || "${1-}" == --kube-context ]]; do shift 2; done
  case "$1" in
  version) echo v3.17.2 ;;
  pull) while [[ "$1" != --destination ]]; do shift; done
    if scen pull-fails; then echo "Error: failed to pull" >&2; exit 1; fi
    echo fake >"$2/kata-deploy-3.32.0.tgz"
    { # helm 3.17 prints these two lines on stderr
      echo "Pulled: ghcr.io/kata-containers/kata-deploy-charts/kata-deploy:3.32.0"
      if scen pull-no-digest; then :
      elif scen pull-digest-mismatch; then echo "Digest: sha256:$(printf '%064d' 7)"
      elif scen pull-two-digests; then echo "Digest: ${FAKE_KATA_DIGEST}"; echo "Digest: ${FAKE_KATA_DIGEST}"
      else echo "Digest: ${FAKE_KATA_DIGEST}"; fi
    } >&2 ;;
  get) printf 'kind: DaemonSet\nmetadata:\n  name: kata-deploy\n' ;;
  list) echo '[]' ;;
  template) # The real chart refuses k8s.enabled without a runs namespace, and renders the policies only when both agent-sandbox values are on.
    case " $* " in
    *" k8s.runsNamespace=wardyn-conformance "*) ;;
    *) echo "Error: execution error at (wardyn/templates/validate.tpl): k8s.enabled is set with an empty k8s.runsNamespace" >&2; exit 1 ;;
    esac
    case " $* " in
    *" k8s.agentSandbox.enabled=true "*" k8s.agentSandbox.keep.enabled=true "*) ;;
    *) echo "Error: the agent-sandbox policies are not rendered without k8s.agentSandbox.enabled and keep.enabled" >&2; exit 1 ;;
    esac
    if scen helm-render-fails; then echo "Error: render failed" >&2; exit 1; fi
    case " $* " in # the governed namespace's Role and RoleBinding, the one part of rbac.yaml the script keeps
    *" templates/rbac.yaml "*) printf -- '---\nkind: Role\nmetadata:\n  name: wardyn-k8s-adoption\n  namespace: "wardyn-governed-test"\n---\nkind: RoleBinding\nmetadata:\n  name: wardyn-k8s-adoption\n  namespace: "wardyn-governed-test"\n'; return 0 ;;
    esac
    pols=(sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints); ! scen vap-two || pols=(sandbox-pod-gate sandbox-pod-ungate)
    for p in "${pols[@]}"; do
      printf -- '---\nkind: ValidatingAdmissionPolicy\nmetadata:\n  name: wardyn-%s\n' "${p}"
      [[ "${p}" != sandbox-pod-gate ]] || printf '# system:serviceaccount:wardyn:wardynd system:serviceaccount:agent-sandbox-system:agent-sandbox-controller\n'
      printf -- '---\nkind: ValidatingAdmissionPolicyBinding\nmetadata:\n  name: wardyn-%s\n' "${p}"
    done
    ;;
  esac
}
do_kind() {
  case "$1" in
  version) echo "kind v0.23.0 go1.27.3 linux/amd64" ;;
  get) if [[ "$2" == kubeconfig ]]; then
      server="https://${FAKE_NAME}-control-plane:6443"; ! scen kc-wrong-server || server="https://127.0.0.1:34567"
      printf 'apiVersion: v1\nclusters:\n- cluster:\n    certificate-authority-data: ZmFrZQ==\n    server: %s\n  name: kind-%s\ncontexts:\n- context:\n    cluster: kind-%s\n    user: kind-%s\n  name: kind-%s\n' "${server}" "${FAKE_NAME}" "${FAKE_NAME}" "${FAKE_NAME}" "${FAKE_NAME}"
      return 0
    fi
    if scen leftover-late; then n=$(($(cat "${D}/getn" 2>/dev/null || echo 0) + 1)); echo "${n}" >"${D}/getn"; if ((n >= 2)); then echo "${FAKE_NAME}"; exit 0; fi; fi
    if scen kind-get-error; then echo "kind: cannot reach docker" >&2; exit 1; fi
    if scen kind-has-name; then echo "${FAKE_NAME}"; else echo "No kind clusters found." >&2; fi ;;
  delete) if scen delete-detached; then daemon_job; echo "kind: client lost" >&2; exit 1; fi ;; # its container lives on
  create) if scen kind-create-fails; then echo "kind: node did not become ready" >&2; exit 1; fi
    for a in "$@"; do [[ "${prev-}" != --config ]] || cp "${a}" "${D}/kind.yaml.seen"; prev="${a}"; done
    if scen kind-create-hang; then daemon_job; cp "${cidf}" "${D}/marker.cid"; : >"${D}/marker"; sleep 30; fi
    while [[ "$1" != --kubeconfig ]]; do shift; done; echo "apiVersion: v1" >"$2" ;;
  esac
}
do_suite() { # bash scripts/test-report.sh conformance-k8s ...: the suite, writing under the mounted test/reports
  # suite-detached: the first suite client exits 1 with its container still alive on the "daemon"
  if scen suite-detached && [[ ! -e "${D}/detached.done" ]]; then : >"${D}/detached.done"; daemon_job; echo "fake: client lost" >&2; exit 1; fi
    class="${WARDYN_TEST_REQUIRE_CLASS}"; out="${REPORTS_SRC}/go/conformance-k8s/test-output.json"; mkdir -p "$(dirname "${out}")"
  if [[ "${class}" == CC2 ]]; then
    line="class=CC2 runtimeclass=wardyn-qual-gvisor handler=runsc node=${FAKE_NAME}-worker node_kernel=6.6.87-node node_runtime=containerd guest_kernel=4.4.0 marker=gVisor owner=Sandbox"
  else
    line="class=CC3 runtimeclass=wardyn-qual-kata handler=kata-qemu node=${FAKE_NAME}-worker2 node_kernel=6.6.87-node node_runtime=containerd guest_kernel=6.12.0 marker=none owner=Sandbox"
  fi
  {
    for t in TestFakeA TestFakeB TestFakeC TestAgentSandboxRuntimeIsReal; do
      { [[ "${t}" == TestFakeB ]] && scen sentinel-not-pass; } || pass_event "${CONF}" "${t}"
    done
    [[ "${class}" != CC3 ]] || pass_event "${CONF}" TestConformanceK8sIsolatedPool
    py 'import sys, json
print(json.dumps({"Action": "output", "Package": "github.com/cjohnstoniv/wardyn/test/conformance", "Test": "TestAgentSandboxRuntimeIsReal", "Output": sys.argv[1]}, separators=(",", ":")))' "    x_test.go:1: runtime evidence: ${line}"$'\n'
  } >"${out}"
  if scen stray-file; then echo x >stray.txt; fi
  if scen commit; then git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m moved; fi
  if scen images-header-only; then head -n1 "${QUAL_EVIDENCE_DIR}/images.tsv" >"${QUAL_EVIDENCE_DIR}/images.hdr"; mv "${QUAL_EVIDENCE_DIR}/images.hdr" "${QUAL_EVIDENCE_DIR}/images.tsv"; fi
  if scen images-four-rows && [[ ! -e "${D}/fourrows" ]]; then
    : >"${D}/fourrows"
    printf 'wardyn/extra:qual-%s\t%s' "${FAKE_SHA12}" "$(imgid extra)" >>"${QUAL_EVIDENCE_DIR}/images.tsv"
    for _ in 1 2 3; do printf '\t%s' "$(imgid extra)" >>"${QUAL_EVIDENCE_DIR}/images.tsv"; done; echo >>"${QUAL_EVIDENCE_DIR}/images.tsv"
  fi
  if scen sleep-pass; then daemon_job; echo "$$" >"${D}/marker.pid"; cp "${cidf}" "${D}/marker.cid"; : >"${D}/marker"; sleep 30; fi
  if scen mem-drop; then daemon_job; printf 'MemAvailable: 3145728 kB\n' >"${QUAL_MEMINFO}"; sleep 30; fi
}
do_go() { # a command of the go runner container
  if [[ "$1" == bash ]]; then do_suite; return; fi
  case " $* " in
  *" version "*) if scen go-runner-broken; then echo "docker: Error response from daemon: cannot start the go runner" >&2; exit 125; fi; echo "go version go1.27.3 linux/amd64" ;;
  *" install "*) # the build of kind: a file at GOBIN
    if scen kind-build-fails; then echo "go: module download failed" >&2; exit 1; fi
    : >"${GOBIN}/kind"; chmod +x "${GOBIN}/kind" ;;
  *" build "*) while [[ "$1" != -o ]]; do shift; done; echo fake >"$2" ;; # wardyn-rec
  *' -run ^$ '*) if scen mem-drop-compile; then daemon_job; printf 'MemAvailable: 3145728 kB\n' >"${QUAL_MEMINFO}"; sleep 30; fi ;;
  *TestMoveState_K8sExportImport*) for t in TestMoveState_K8sExportImport TestMoveImport_WritesOnlyBeneathRoots TestMoveImport_ProxyPolicyDenyAllUntilRevive; do pass_event "${MOVE}" "${t}"; done ;;
  *TestConformanceK8sKata*) if scen kata-json-missing; then rm -f "${QUAL_EVIDENCE_DIR}/CC3/kata/test-output.json"; else pass_event "${CONF}" TestConformanceK8sKata; fi ;;
  esac
}
case "${tool}" in
kind | helm | jq | go | make) # none runs from PATH. go also refuses what the box's go shim refuses: a -tags k8s test compile.
  echo "VIOLATION: ${tool} was run from PATH: $*" >>"${D}/log"
  case " $* " in *" -tags k8s "* | *" -tags=k8s "*) echo "go: refused: a -tags k8s compile is heavy" >&2 ;; esac
  echo "fake ${tool}: violation" >&2; exit 99 ;;
docker)
  [[ "$1" != -H ]] || shift 2
  case "$1" in
  info) case "$*" in *Name*) if scen daemon-elsewhere; then echo other-vm; else uname -n; fi ;; *) echo '[[driver-type io.containerd.snapshotter.v1]]' ;; esac ;;
  version) if scen sock-gone && compgen -G "${D}/job.*" >/dev/null; then echo "Cannot connect to the Docker daemon at unix:///run/wardyn-docker.sock" >&2; exit 1; fi; echo 27.0.0 ;;
  ps) case " $* " in
      *" --no-trunc "*) # ps-stall: once a stop failure is recorded, teardown's first ps stalls, after saving what RESULT and unstopped.cids hold
        if scen ps-stall && compgen -G "${TMPDIR}/wardyn-sandbox-qual.*/unstopped.cids" >/dev/null; then
          cp "${QUAL_EVIDENCE_DIR}/RESULT" "${D}/result.at-ps"; cp "${TMPDIR}"/wardyn-sandbox-qual.*/unstopped.cids "${D}/unstopped.at-ps"; exec sleep 30
        fi
        n=$(($(cat "${D}/psq" 2>/dev/null || echo 0) + 1)); echo "${n}" >"${D}/psq"; ids ;;
      *) ;; # the leftover check and the check after kind delete: no container
      esac ;;
  port) echo 127.0.0.1:34567 ;;
  build) if scen cc-build-fails && [[ "$*" == *claude-code* ]]; then echo "docker: build failed" >&2; exit 1; fi ;;
  kill) echo "$2" >>"${D}/killed"
    if ! scen kill-fails && [[ -s "${D}/job.$2" ]]; then kill "$(cat "${D}/job.$2")" 2>/dev/null; sleep 0.2; fi ;;
  inspect) # docker inspect -f {{.State.Running}} <cid>; the answers a real daemon gives, or the lies and failures a case asks for
    cid="${@: -1}"
    if [[ ! -e "${D}/job.${cid}" ]]; then # the form docker 29.6.1 prints (measured), or an older one on request
      if scen old-notfound; then echo "Error response from daemon: No such container: ${cid}" >&2; else echo "error: no such object: ${cid}" >&2; fi; exit 1; fi
    if scen insp-hang; then exec sleep 30; fi
    if scen sock-gone; then echo "Cannot connect: dial unix /run/wardyn-docker.sock: connect: no such file or directory" >&2; exit 1; fi
    if scen insp-other-id; then echo "error: no such object: other-${cid}" >&2; exit 1; fi
    if scen insp-true-diag; then echo true; echo "WARNING: slow daemon" >&2; exit 0; fi
    if scen insp-true-warn; then printf 'true\nwarning\n'; exit 0; fi
    if job_alive "${cid}"; then echo true; else echo false; printf 'STOPPED\t%s\n' "${cid}" >>"${D}/log"; fi ;;
  pull) if scen cli-pull-fails; then echo "docker: pull failed" >&2; exit 1; fi; : >"${D}/pulled" ;;
  image) # the pinned tool images: absent on request, and the docker CLI image only until it is pulled
    case "${@: -1}" in
    alpine/helm*) ! scen no-helm-image || exit 1 ;;
    golang@*) ! scen no-go-image || exit 1 ;;
    kindest/node*) ! scen no-node-image || exit 1 ;;
    docker:*) if scen cli-image-absent && [[ ! -e "${D}/pulled" ]]; then exit 1; fi ;;
    esac
    imgid "${@: -1}" ;;
  run) shift
    args=("$@") net="" ent="" img="" vols=() i=0 menv=() cidf=""
    while ((i < ${#args[@]})); do
      a="${args[i]}"
      case "${a}" in
      --network) net="${args[i + 1]}"; i=$((i + 2)) ;;
      --entrypoint) ent="${args[i + 1]}"; i=$((i + 2)) ;;
      -e) menv+=("${args[i + 1]}"); i=$((i + 2)) ;;
      -v) vols+=("${args[i + 1]}"); i=$((i + 2)) ;;
      --cidfile) cidf="${args[i + 1]}"; i=$((i + 2)) ;;
      -w | --user | --group-add | --tmpfs | --name) i=$((i + 2)) ;;
      -*) i=$((i + 1)) ;;
      *) img="${a}"; i=$((i + 1)); break ;;
      esac
    done
    rest=("${args[@]:i}")
    # a container's environment is only what -e gave it
    unset KUBECONFIG KUBECACHEDIR HELM_CONFIG_HOME HELM_CACHE_HOME HELM_DATA_HOME HELM_REGISTRY_CONFIG HELM_REPOSITORY_CONFIG GOFLAGS DOCKER_HOST DOCKER_CONFIG
    for e in $(compgen -e | grep '^WARDYN_' || true); do unset "${e}"; done
    for e in ${menv[@]+"${menv[@]}"}; do export "${e?}"; done
    if [[ -n "${cidf}" ]]; then # the container's id, as docker writes it: an existing file is an error
      if [[ -e "${cidf}" ]]; then echo "docker: Error response from daemon: container ID file found, make sure the other container isn't running or delete ${cidf}" >&2; exit 125; fi
      printf 'cid%s%s' "$$" "${RANDOM}" >"${cidf}"; cat "${cidf}" >>"${D}/cids"; echo >>"${D}/cids"
    fi
    REPORTS_SRC=""; for v in ${vols[@]+"${vols[@]}"}; do [[ "${v}" != *:*/test/reports ]] || REPORTS_SRC="${v%%:*}"; done
    LOG_TAIL="$(printf '\tNET=%s\tVOL=%s' "${net}" "${vols[*]-}")"
    case "${img}" in
    alpine/helm:3.17.2@sha256:*) logline helm "${rest[@]}"; do_helm "${rest[@]}" ;;
    golang@sha256:*) logline go "${rest[@]}"; do_go "${rest[@]}" ;;
    docker:*-cli@sha256:*) [[ "${ent}" == */bin/kind ]] || { echo "VIOLATION: the docker CLI image run without the kind entrypoint: ${args[*]}" >>"${D}/log"; exit 99; }
      logline kind "${rest[@]}"; do_kind "${rest[@]}" ;;
    *) echo "VIOLATION: docker run of an image no fake answers: ${img}" >>"${D}/log"; exit 99 ;;
    esac ;;
  exec) shift; while [[ "$1" == -* ]]; do shift; done; shift
    case "$1 ${2-}" in
    "crictl inspecti") py 'import sys, json; print(json.dumps({"status": {"id": sys.argv[1]}}))' "$(imgid "${@: -1}")" ;;
    containerd*) if scen containerd-3; then echo "containerd github.com/containerd/containerd v3.0.0 abc"; else echo "containerd github.com/containerd/containerd v1.7.13 abc"; fi ;;
    runsc*) echo "runsc version release-20260601.0" ;;
    /opt/kata/bin/kata-runtime*) if scen kata-version-fails; then echo "exec: no such file" >&2; exit 1; fi; echo "kata-runtime : 3.32.0" ;;
    sh*) cat >/dev/null ;;
    esac ;;
  esac ;;
curl)
  out="" url=""
  while (($#)); do case "$1" in -o) out="$2"; shift ;; https://*) url="$1" ;; esac; shift; done
  case "${url}" in
  */sandbox.yaml) printf 'kind: Deployment\n        image: registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.9\n' >"${out}" ;;
  */selfsubjectreviews) echo '{"status":{"userInfo":{"username":"system:serviceaccount:wardyn:wardynd"}}}' ;;
  *) [[ -z "${out}" ]] || echo fake >"${out}" ;;
  esac ;;
kubectl)
  if [[ "$1" != --kubeconfig || "$(basename "$2")" != admin.kubeconfig || "$3" != --context || "$4" != "kind-${FAKE_NAME}" ]]; then
    echo "VIOLATION: kubectl without the cluster's own --kubeconfig and --context: $*" >>"${D}/log"; echo "fake kubectl: violation" >&2; exit 99
  fi
  shift 4
  case "$*" in
  "version --client -o json") echo '{"clientVersion":{"gitVersion":"v1.30.1"}}' ;;
  "version -o json") echo "WARNING: version difference between client (1.30) and server (1.29)" >&2
    echo '{"clientVersion":{"gitVersion":"v1.30.1"},"serverVersion":{"gitVersion":"v1.30.0"}}' ;;
  "config current-context") echo "kind-${FAKE_NAME}" ;;
  "config view --minify -o jsonpath={.clusters[0].cluster.server}") echo https://127.0.0.1:34567 ;;
  "config view --raw --minify --flatten -o json") echo '{"apiVersion":"v1","kind":"Config","clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:34567","certificate-authority-data":"ZmFrZQ=="}}],"users":[{"name":"admin","user":{}}],"contexts":[{"name":"x","context":{"cluster":"c","user":"admin"}}],"current-context":"x"}' ;;
  "-n wardyn create token"*) echo fake-token ;;
  create*)
    case " $* " in
    *" -f - "*)
      doc="$(cat)"
      if scen exists && grep -q 'kind: ValidatingAdmissionPolicy$' <<<"${doc}"; then
        echo "EXISTS-RETURNED" >>"${D}/log"
        echo 'Error from server (AlreadyExists): error when creating "STDIN": validatingadmissionpolicies.admissionregistration.k8s.io "wardyn-sandbox-pod-gate" already exists' >&2; exit 1
      fi
      awk '/^---/{if(k!="")print k "\t" n; k="";n=""} /^kind:/{k=$2} /name:/&&n==""{s=$0; sub(/.*name: */,"",s); sub(/[,} ].*/,"",s); n=s} END{if(k!="")print k "\t" n}' <<<"${doc}" | items ;;
    *"calico.yaml"*) printf 'ConfigMap\tcalico-config\n' | items ;;
    *"sandbox.yaml"*) printf 'Deployment\tagent-sandbox-controller\n' | items ;;
    *"create namespace"*) printf 'Namespace\t%s\n' "$(awk '{for(i=1;i<NF;i++) if($i=="namespace") print $(i+1)}' <<<"$*")" | items ;;
    *"create serviceaccount"*) printf 'ServiceAccount\twardynd\n' | items ;;
    *) printf 'ClusterRoleBinding\twardyn-conformance-wardynd\n' | items ;;
    esac ;;
  *"get node "*InternalIP*) echo 172.18.0.2 ;;
  "get -f - -o json") cat >/dev/null; printf 'DaemonSet\tkata-deploy\n' | items ;;
  "get nodes -o json") printf '%s\n' "${FAKE_NAME}-control-plane" "${FAKE_NAME}-worker" "${FAKE_NAME}-worker2" | py 'import sys, json
print(json.dumps({"items": [{"metadata": {"name": l.strip(), "labels": {}}, "spec": {"taints": []}, "status": {"nodeInfo": {"kernelVersion": "6.6.87-node"}}} for l in sys.stdin if l.strip()]}))' ;;
  *kernelVersion*) echo 6.6.87-node ;;
  *kata-runtime*) echo true ;;
  *observedGeneration*) echo 1 ;;
  *expressionWarnings*) echo ;;
  "-n agent-sandbox-system get deployment"*) printf '%s' "${FAKE_CONTROLLER_IMAGE}" ;;
  *"get pod qual-kata-proof"*) if scen kata-boot-fail || scen kata-events-other-pod; then echo Pending; else echo Succeeded; fi ;;
  *"get pod"*) echo Succeeded ;;
  *"get events"*) who=qual-kata-proof; ! scen kata-events-other-pod || who=some-other-pod
    py 'import sys, json
print(json.dumps({"items": [{"involvedObject": {"name": sys.argv[1]}, "reason": "FailedCreatePodSandBox", "message": "Failed to create pod sandbox: failed to create shim task: qemu-system-x86_64: failed to boot the VM: could not access /dev/kvm"}]}))' "${who}" ;;
  *"get runtimeclass"*) echo "kind: RuntimeClass" ;;
  *"logs qual-gvisor-proof"*) echo "[    0.000000] Starting gVisor..." ;;
  *"logs qual-kata-proof"*) echo "6.12.0-kata" ;;
  *"logs daemonset/kata-deploy"*) echo "kata-deploy: installing" ;;
  *describe*) echo "Name: qual-kata-proof" ;;
  esac ;;
esac
exit 0
FAKE
chmod +x "${BIN}/fake"
for t in docker kubectl make go curl sha512sum sha256sum kind helm jq; do ln -s fake "${BIN}/${t}"; done

# ── the scratch repo: the script, its lib, the real workflows (one move step added), a fake class check ──
TPL="${T}/tpl"
mkdir -p "${TPL}/scripts/lib" "${TPL}/.github/workflows"
cp "${ROOT}/scripts/kind-agent-sandbox-qual.sh" "${TPL}/scripts/"
cp "${ROOT}/scripts/lib/common.sh" "${ROOT}/scripts/lib/kind-qual-stop.sh" "${TPL}/scripts/lib/"
cp "${ROOT}/.github/workflows/nightly.yml" "${TPL}/.github/workflows/"
# The hosted job runs the move cases itself, so the real ci.yml carries the one move step the script reads.
move_re="go test -tags k8s -json -timeout ([0-9hms]+) -run '\\^\\(TestMoveState_K8sExportImport"
[[ "$(grep -cE "${move_re}" "${ROOT}/.github/workflows/ci.yml")" == 1 ]] || fail "ci.yml has not exactly one move step"
want_move="$(grep -oE "${move_re}" "${ROOT}/.github/workflows/ci.yml" | sed -E 's/.*-timeout ([0-9hms]+) .*/\1/')"
cp "${ROOT}/.github/workflows/ci.yml" "${TPL}/.github/workflows/"
cat >"${TPL}/scripts/agent-sandbox-class-check.sh" <<'CHK'
#!/usr/bin/env bash
if [[ "${1:-}" == --sentinels ]]; then
  case "${FAKE_SENT:-ok}" in fail) echo "fake: cannot read ci.yml" >&2; exit 1 ;; empty) exit 0 ;; esac
  printf '%s\n' TestFakeA TestFakeB TestFakeC; exit 0
fi
[[ "${FAKE_CLASSCHECK:-ok}" != fail ]] || { echo "class check: a rule is broken"; exit 1; }
echo "table row"; exit 0
CHK
cat >"${TPL}/scripts/lib/image-build.sh" <<'IB'
wardyn_go_image_build() { docker build "$@"; }
IB
printf '/local/\n/test/reports/\n' >"${TPL}/.gitignore"
mkdir -p "${TPL}/deploy/compose" "${TPL}/deploy/images/claude-code"
git -C "${TPL}" init -q
git -C "${TPL}" add -A
git -C "${TPL}" commit -q -m scratch
SHA="$(git -C "${TPL}" rev-parse HEAD)"
NAME="wardyn-sandbox-qual-${SHA:0:8}" SHA12="${SHA:0:12}"
CONTROLLER_IMAGE="$(sed -n '/^  conformance-k8s-agent-sandbox:/,/^  compose:/p' "${ROOT}/.github/workflows/ci.yml" | sed -nE 's/^ +AGENT_SANDBOX_CONTROLLER_IMAGE: +([^ ]+) *$/\1/p')"
KATA_DIGEST="$(sed -n 's/^KATA_DIGEST="\(.*\)"$/\1/p' "${ROOT}/scripts/kind-agent-sandbox-qual.sh")"
[[ -n "${CONTROLLER_IMAGE}" && "${KATA_DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "could not read the controller pin or the kata digest"

# ── running one case ─────────────────────────────────────────────────────────
c="" RC=0 MEM_KB=20971520 LOAD1=0.50 OPTIN=1 PRE_EVIDENCE=0 EXTRA=()
run_case() { # <dir name> <scenarios>  (EXTRA, MEM_KB, LOAD1, OPTIN are read, then reset)
  c="${T}/$1"; local scen="$2"
  rm -rf "${c}"; mkdir -p "${c}/tmp"; cp -a "${TPL}" "${c}/repo"; : >"${c}/log"
  printf 'MemAvailable: %s kB\n' "${MEM_KB}" >"${c}/meminfo"; if [[ "${LOAD1}" == EMPTY ]]; then : >"${c}/loadavg"; else printf '%s 0.40 0.30 1/100 123\n' "${LOAD1}" >"${c}/loadavg"; fi
  if [[ "${PRE_EVIDENCE}" == 1 ]]; then mkdir -p "${c}/evidence"; echo PASS >"${c}/evidence/RESULT"; fi
  local optin=()
  [[ "${OPTIN}" != 1 ]] || optin=(WARDYN_TEST_AGENT_SANDBOX_QUAL=1)
  RC=0
  (cd "${c}/repo" && env HOME="${HOME_T}" TMPDIR="${c}/tmp" PATH="${BIN}:/usr/local/bin:/usr/bin:/bin" FAKE_DIR="${c}" FAKE_SCEN="${scen}" FAKE_NAME="${NAME}" FAKE_SHA12="${SHA12}" \
    FAKE_CONTROLLER_IMAGE="${CONTROLLER_IMAGE}" FAKE_KATA_DIGEST="${KATA_DIGEST}" QUAL_EVIDENCE_DIR="${c}/evidence" \
    QUAL_MEMINFO="${c}/meminfo" QUAL_LOADAVG="${c}/loadavg" QUAL_DEVICES="/dev/null /dev/zero /dev/full" QUAL_SOCK_STAT="${c}/meminfo" \
    QUAL_POLL_SECS=1 QUAL_POD_WAIT=2 QUAL_WATCH_SECS=1 DOCKER_HOST=unix:///nonexistent-qual.sock \
    ${optin[@]+"${optin[@]}"} ${EXTRA[@]+"${EXTRA[@]}"} bash scripts/kind-agent-sandbox-qual.sh >"${c}/out" 2>"${c}/err") || RC=$?
  MEM_KB=20971520 LOAD1=0.50 OPTIN=1 PRE_EVIDENCE=0 EXTRA=()
  ! grep -q '^VIOLATION' "${c}/log" || fail "$1: a fake logged a violation: $(grep -m1 '^VIOLATION' "${c}/log")"
}
want_rc() { [[ "${RC}" == "$1" ]] || { echo "--- out" >&2; tail -n 15 "${c}/out" >&2; echo "--- err" >&2; tail -n 15 "${c}/err" >&2; fail "$2: exit ${RC}, wanted $1"; }; }
tool_lines() { awk -F'\t' -v t="$1" '$1 == t' "${c}/log"; }
want_no_log() { [[ -z "$(awk -F'\t' -v re="$1" '$1 ~ re' "${c}/log")" ]] || fail "$2: the log has a call matching $1"; }
want_result() { [[ "$(cat "${c}/evidence/RESULT" 2>/dev/null)" == "$1" ]] || fail "$2: RESULT is '$(cat "${c}/evidence/RESULT" 2>/dev/null)', wanted '$1'"; }
result_has() { grep -q -- "$1" "${c}/evidence/RESULT" 2>/dev/null && [[ "$(head -c4 "${c}/evidence/RESULT")" == FAIL ]] || fail "$2: RESULT '$(cat "${c}/evidence/RESULT" 2>/dev/null)' is not a FAIL naming '$1'"; }
passed() { echo "ok ($1) $2"; }

# baseline: a clean pass through every step
run_case base ""
want_rc 0 "baseline"; want_result PASS "baseline"
for f in head.txt host.txt cluster.txt images.tsv created.tsv pins.txt CC2/suite/test-output.json CC2/move/test-output.json CC2/sentinel.txt CC2/runtime-evidence.txt CC2/class-evidence.txt \
  CC3/suite/test-output.json CC3/kata/test-output.json CC3/class-evidence.txt versions/kind-version.txt versions/kubectl-version.json versions/runsc-version.txt versions/helm-list.json versions/kata-runtime-version.txt; do
  [[ -s "${c}/evidence/${f}" ]] || fail "baseline: ${c}/evidence/${f} is missing or empty"
done
passed baseline "a clean fake run gives PASS and the whole bundle"
# the suite's token is made again for each pass (the first check, then CC2 and CC3), each bounded to four hours
[[ "$(awk -F'\t' '$1 == "kubectl" && $2 ~ /create token wardynd --duration=4h/' "${c}/log" | wc -l)" == 3 ]] || fail "baseline: the wardynd token was not made once at the start and once per pass, 4h each"
[[ -z "$(awk -F'\t' '$1 == "kubectl" && $2 ~ /create token/ && $2 !~ /--duration=4h/' "${c}/log")" ]] || fail "baseline: a token was made with another lifetime"
[[ "$(awk -F'\t' '$1 == "kubectl" && $2 ~ /get node [^ ]*-control-plane -o jsonpath=.*InternalIP/' "${c}/log" | wc -l)" == 3 ]] || fail "baseline: the control plane's InternalIP was not read for each suite kubeconfig (the canary dials its server from a pod)"
passed baseline-token "the suite's token is minted at the start and again before each of the two passes, 4h each, with the server the control plane's InternalIP"
# the Kata worker's /dev/shm is resized before the Kata proof: kata-qemu backs guest memory with a file there
shm_at="$(awk -F'\t' -v w="exec ${NAME}-worker2 mount -o remount,size=4g /dev/shm" '$1 == "docker" && $2 == w { print NR; exit }' "${c}/log")"
proof_at="$(awk -F'\t' '$1 == "kubectl" && $2 ~ /get pod qual-kata-proof/ { print NR; exit }' "${c}/log")"
[[ -n "${shm_at}" && -n "${proof_at}" ]] && ((shm_at < proof_at)) || fail "baseline: /dev/shm on ${NAME}-worker2 was not resized before the Kata proof (lines '${shm_at}', '${proof_at}')"
[[ -s "${c}/evidence/kata-node.txt" && ! -e "${c}/evidence/kata-diag.txt" ]] || fail "baseline: kata-node.txt is missing, or kata-diag.txt was written for a Kata proof that passed"
passed baseline-shm "the Kata worker's /dev/shm is resized before the Kata proof, and recorded in kata-node.txt"

# the pin readers hold what is at the head's ci.yml and nightly.yml
ci_block="$(sed -n '/^  conformance-k8s-agent-sandbox:/,/^  compose:/p' "${ROOT}/.github/workflows/ci.yml")"
pin() { sed -n "s/^$1=//p" "${c}/evidence/pins.txt"; }
[[ "$(pin controller_image)" == "$(sed -nE 's/^ +AGENT_SANDBOX_CONTROLLER_IMAGE: +([^ ]+)$/\1/p' <<<"${ci_block}")" ]] || fail "pins: controller image"
[[ "$(pin node_image)" == "$(sed -nE 's/^ +node_image: +([^ ]+)$/\1/p' <<<"${ci_block}")" ]] || fail "pins: node image"
[[ "$(pin agent_sandbox_url)" == "$(sed -nE 's/^ +url: +(https:[^ ]+sandbox\.yaml)$/\1/p' <<<"${ci_block}")" ]] || fail "pins: agent-sandbox url"
[[ "$(pin agent_sandbox_sha256)" == "$(sed -nE 's/^ +sha256: +([0-9a-f]{64}) *$/\1/p' <<<"${ci_block}" | head -n1)" ]] || fail "pins: agent-sandbox sha256"
[[ "$(pin calico_url)" == "$(grep -oE 'https://raw\.githubusercontent\.com/projectcalico/calico/v[0-9.]+/manifests/calico\.yaml' <<<"${ci_block}" | head -n1)" ]] || fail "pins: calico: got [$(pin calico_url)]"
[[ "$(pin runsc_release)" == "$(sed -nE 's/^ +RUNSC_RELEASE: +"([0-9]+)"$/\1/p' "${ROOT}/.github/workflows/nightly.yml" | head -n1)" ]] || fail "pins: runsc release"
[[ "$(pin runsc_sha512)" == "$(sed -nE 's/^ +RUNSC_SHA512: +([0-9a-f]{128})$/\1/p' "${ROOT}/.github/workflows/nightly.yml" | head -n1)" ]] || fail "pins: runsc sha512"
[[ "$(pin suite_timeout)" =~ ^[0-9]+m$ && "$(pin move_timeout)" == "${want_move}" ]] || fail "pins: timeouts"
passed pins "the pin readers print what ci.yml and nightly.yml hold"

# (a) opt-in unset
OPTIN=0 run_case a ""
want_rc 77 "(a)"; [[ ! -s "${c}/log" ]] || fail "(a): the log is not empty"
passed a "opt-in unset: rc 77 and an empty log"

# (b) 10 GB available
MEM_KB=10485760 run_case b ""
want_rc 75 "(b)"; want_no_log '^(docker|kind|kubectl)$' "(b)"
passed b "10 GB available: rc 75 and no docker, kind or kubectl call"

# (c) load1 150
LOAD1=150 run_case c ""
want_rc 75 "(c)"; want_no_log '^(docker|kind|kubectl)$' "(c)"
passed c "load1 150: rc 75 and no docker, kind or kubectl call"

# (d) the daemon is another VM
run_case d "daemon-elsewhere"
want_rc 2 "(d)"; want_no_log '^kind$' "(d)"
passed d "the daemon's name is not this kernel's: rc 2 and no kind call"

# (e) the cluster name already exists
run_case e "kind-has-name"
want_rc 2 "(e)"
[[ -z "$(awk -F'\t' '$1 == "kind" && $2 ~ /^(create|delete)/' "${c}/log")" ]] || fail "(e): a kind create or delete was called"
passed e "kind lists the target name: rc 2, no kind create, no kind delete"

# (f) the caller's KUBECONFIG and ~/.kube/config name another context
EXTRA=(KUBECONFIG="${T}/caller.kubeconfig")
run_case f ""
want_rc 0 "(f)"
state_of() { dirname "$(awk -F'\t' '$1 == "kind" && $2 ~ /^create cluster/ {n = split($2, a, " "); for (i = 1; i <= n; i++) if (a[i] == "--kubeconfig") print a[i + 1]}' "${c}/log")"; }
state="$(state_of)"
[[ -n "${state}" && "${state}" != . ]] || fail "(f): no state dir in the kind create call"
! grep -q VIOLATION "${c}/log" || fail "(f): a kubectl call without its own kubeconfig and context"
[[ -z "$(awk -F'\t' -v pre="--kubeconfig ${state}/admin.kubeconfig --context kind-${NAME} " '$1 == "kubectl" && index($2, pre) != 1' "${c}/log")" ]] || fail "(f): a kubectl call lacks --kubeconfig <state>/admin.kubeconfig --context kind-<name>"
[[ -n "$(tool_lines kubectl)" ]] || fail "(f): no kubectl call was logged"
[[ -z "$(awk -F'\t' -v a="KC=${state}/admin.kubeconfig" -v w="KC=${state}/wardynd.kubeconfig" 'NF > 2 && $3 != "KC=" && $3 != a && $3 != w' "${c}/log")" ]] || fail "(f): a logged KUBECONFIG is not the state's admin or wardynd file"
[[ "$(sha256sum "${HOME_T}/.kube/config")" == "${HOME_SUM}" ]] || fail "(f): the scratch ~/.kube/config changed"
passed f "every kubectl call carries its own kubeconfig and context; no logged KUBECONFIG is the caller's or empty; ~/.kube/config is unchanged"

# (g) an admission policy already exists
run_case g "exists"
want_rc 2 "(g)"; grep -q 'wardyn-sandbox-pod-gate' "${c}/err" || fail "(g): the message does not name the policy"
at="$(grep -n '^EXISTS-RETURNED' "${c}/log" | head -n1 | cut -d: -f1)"
[[ -n "${at}" ]] || fail "(g): the fake never returned AlreadyExists"
after="$(tail -n +"$((at + 1))" "${c}/log")"
[[ -z "$(awk -F'\t' '$1 == "kubectl" && $2 ~ / (apply|patch|replace|edit|label|annotate|taint|delete)( |$)/' <<<"${after}")" ]] || fail "(g): a changing kubectl call followed AlreadyExists"
! grep -q 'wardyn-fake-policy' <<<"${after}" || fail "(g): a call touched the policy after AlreadyExists"
grep -qE "^kind	delete cluster --name ${NAME} --kubeconfig .*/admin\.kubeconfig	" <<<"${after}" || fail "(g): the cluster was not deleted with its own kubeconfig"
[[ "$(grep -c '^docker	ps -aq --no-trunc' "${c}/log")" -ge 2 ]] || fail "(g): the container ids were not compared before the delete"
passed g "AlreadyExists: rc 2, the object named, no further change, the cluster deleted with its own kubeconfig after the ids matched"

# (h) a different container id at teardown
run_case h "ids-differ"
[[ "${RC}" != 0 ]] || fail "(h): rc 0"
[[ -z "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete/' "${c}/log")" ]] || fail "(h): kind delete was called"
grep -q 'deadbeef' "${c}/err" || fail "(h): the message does not name the id"
passed h "a different id at teardown: no kind delete, rc ${RC}, the id named"
# (h2) that refusal's hint: the daemon pinned literally, the ids to inspect, and nothing that deletes (never a delete by label)
grep -qF 'docker -H unix:///run/wardyn-docker.sock inspect ' "${c}/err" || fail "(h2): the hint does not inspect on the pinned daemon: $(tail -n3 "${c}/err")"
hint="$(grep -F 'to inspect them:' "${c}/err")"
[[ "${hint}" == *deadbeef* && "${hint}" == *"$(printf '%064d' 3)"* ]] || fail "(h2): the hint does not list the container ids: ${hint}"
! grep -E 'rm -f|docker rm|--filter label|ps -aq' <<<"${hint}" || fail "(h2): the hint offers a delete or a selection by label: ${hint}"
! grep -qE 'rm -f' "${c}/err" || fail "(h2): the output offers a delete: $(grep -E 'rm -f' "${c}/err")"
passed h2 "a ledger mismatch: the hint names the pinned daemon and the ids to inspect, and no delete by label"

# (i) the Kata VM does not boot
run_case i "kata-boot-fail"
want_rc 3 "(i)"; want_result KATA-UNAVAILABLE "(i)"
[[ "$(awk -F'\t' '$1 == "go" && $2 ~ /^bash scripts\/test-report.sh conformance-k8s/' "${c}/log" | wc -l)" == 1 ]] || fail "(i): the suite did not run exactly once"
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /^bash scripts\/test-report.sh conformance-k8s/ && $12 != "CLASS=CC2"' "${c}/log")" ]] || fail "(i): the suite ran at another class than CC2"
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /TestConformanceK8sKata/' "${c}/log")" ]] || fail "(i): the Kata case ran"
grep -qF -- "--- journalctl --no-pager -o short-precise -t kata -n 300" "${c}/evidence/kata-diag.txt" 2>/dev/null || fail "(i): kata-diag.txt is missing or has no kata journal section"
[[ -n "$(awk -F'\t' -v n="${NAME}-worker2" '$1 == "docker" && index($2, "exec " n " /opt/kata/bin/kata-runtime --config ") == 1 && $2 ~ / check /' "${c}/log")" ]] || fail "(i): kata-runtime check did not run on ${NAME}-worker2"
passed i "the Kata VM does not boot: rc 3, KATA-UNAVAILABLE, the suite ran once at CC2 and never at CC3, kata-diag.txt written"

# (i2) outcome B and the teardown refuses (a different container id): never a success, rc 1, RESULT a FAIL naming outcome B
run_case i2 "kata-boot-fail ids-differ"
want_rc 1 "(i2)"; result_has "RESULT was: KATA-UNAVAILABLE" "(i2)"
passed i2 "outcome B and a teardown that refuses: rc 1, RESULT FAIL (RESULT was: KATA-UNAVAILABLE), not rc 3"
# (i3) outcome B and kind delete fails (its client is lost): rc 1, RESULT FAIL
EXTRA=(QUAL_TEARDOWN_WAIT=20)
run_case i3 "kata-boot-fail daemon-job delete-detached"
for f in "${c}"/job.*; do [[ ! -s "${f}" ]] || kill "$(cat "${f}")" 2>/dev/null || true; done
want_rc 1 "(i3)"; result_has "RESULT was: KATA-UNAVAILABLE" "(i3)"
passed i3 "outcome B and a failed kind delete: rc 1, RESULT FAIL, not rc 3"
# (i4) outcome B, kind delete fails and its container cannot be shown stopped: rc 1, RESULT a FAIL naming the container
EXTRA=(QUAL_STOP_WAIT=2 QUAL_TEARDOWN_WAIT=20)
run_case i4 "kata-boot-fail daemon-job delete-detached kill-fails"
for f in "${c}"/job.*; do [[ ! -s "${f}" ]] || kill "$(cat "${f}")" 2>/dev/null || true; done
want_rc 1 "(i4)"; result_has "could not be shown stopped" "(i4)"
passed i4 "outcome B and an unstoppable container: rc 1, RESULT FAIL naming it, not rc 3"

# (j) the image env, whatever the caller exported
EXTRA=(WARDYN_PROXY_IMAGE=evil/proxy:x WARDYN_TEST_K8S_AGENT_IMAGE=evil/agent:x WARDYN_K8S_NAMESPACE=evil WARDYN_TEST_K8S_ISOLATED_NODE=evil-node)
run_case j ""
want_rc 0 "(j)"
runs="$(awk -F'\t' '($1 == "go" && $2 ~ /^bash scripts\/test-report.sh conformance-k8s/) || ($1 == "go" && $2 ~ / -json /)' "${c}/log")"
[[ "$(wc -l <<<"${runs}")" == 5 ]] || fail "(j): expected 5 pass invocations (CC2: suite, move; CC3: suite, move, kata), got $(wc -l <<<"${runs}")"
bad="$(awk -F'\t' -v p="PROXY=wardyn/wardyn-proxy:qual-${SHA12}" -v n="NS=wardyn-conformance" -v conf="AGENT=wardyn/conformance-agent:qual-${SHA12}" -v cc="AGENT=wardyn/agent-claude-code:qual-${SHA12}" \
  '{ want = ($2 ~ /TestMoveState_K8sExportImport/) ? cc : conf; if ($9 != p || $11 != n || $10 != want) print }' <<<"${runs}")"
[[ -z "${bad}" ]] || fail "(j): an invocation has another image or namespace: ${bad}"
# Nothing the caller exported reaches any tool, the compile and the image builds included, and the isolated
# node is set at CC3 only.
! grep -q 'evil' "${c}/log" || fail "(j): a caller-exported value reached a tool: $(grep -m1 evil "${c}/log")"
[[ -z "$(awk -F'\t' '$12 == "CLASS=CC2" && $15 != "ISO="' "${c}/log")" ]] || fail "(j): the isolated node is set at CC2"
[[ -z "$(awk -F'\t' -v w="ISO=${NAME}-worker2" '$12 == "CLASS=CC3" && $15 != w' "${c}/log")" ]] || fail "(j): the isolated node is not the KVM worker at CC3"
passed j "every pass invocation carries the script's own tags and namespace, the claude-code tag only for the move cases"

# (k) a pass whose raw files are missing
run_case k1 "kata-json-missing"
want_rc 1 "(k1)"; result_has 'kata/test-output.json' "(k1)"
run_case k2 "images-header-only"
want_rc 1 "(k2)"; result_has 'images.tsv' "(k2)"
passed k "a missing CC3 kata/test-output.json, and an images.tsv with only its header, write FAIL naming the predicate"

# (l) the caller's HELM_* paths
EXTRA=(HELM_CONFIG_HOME=/elsewhere/a HELM_CACHE_HOME=/elsewhere/b HELM_DATA_HOME=/elsewhere/c HELM_REGISTRY_CONFIG=/elsewhere/d HELM_REPOSITORY_CONFIG=/elsewhere/e)
run_case l ""
want_rc 0 "(l)"
state="$(state_of)"
[[ "$(tool_lines helm | wc -l)" -ge 5 ]] || fail "(l): too few helm calls were logged"
[[ -z "$(awk -F'\t' -v h="${state}/helm/" '$1 == "helm" { for (i = 4; i <= 8; i++) { v = $i; sub(/^[A-Z]+=/, "", v); if (index(v, h) != 1) print } }' "${c}/log")" ]] || fail "(l): a helm call has a HELM_* path outside <state>/helm/"
passed l "all five HELM_* paths of every helm call are under <state>/helm/"

# (m) the head moved before RESULT
run_case m1 "stray-file"
want_rc 1 "(m1)"; want_result "FAIL head moved" "(m1)"
run_case m2 "commit"
want_rc 1 "(m2)"; want_result "FAIL head moved" "(m2)"
passed m "an untracked file, or a commit, before RESULT: FAIL head moved and rc 1"

# (n) sentinels
run_case n1 "sentinel-not-pass"
want_rc 1 "(n1)"; result_has 'TestFakeB' "(n1)"
EXTRA=(FAKE_SENT=fail)
run_case n2 ""
want_rc 1 "(n2)"; want_result "FAIL sentinel list unreadable" "(n2)"
EXTRA=(FAKE_SENT=empty)
run_case n3 ""
want_rc 1 "(n3)"; want_result "FAIL sentinel list unreadable" "(n3)"
passed n "a listed name that did not pass names it; a failing or empty --sentinels is FAIL sentinel list unreadable"

# (o, o2, o3 and the stop-confirmation cases: a sibling file that shares this one's fakes and helpers)
. "${ROOT}/scripts/test-kind-agent-sandbox-qual-stop.sh"

# (p) a signal kills the running pass, then tears down; (p2) the same during the cluster create
bg_signal() { # <dir> <scenarios> [signal]: starts the script, waits for the fake's marker, signals it, waits for exit
  c="${T}/$1"; local scen="$2" sig="${3:-TERM}" pid i
  rm -rf "${c}"; mkdir -p "${c}/tmp"; cp -a "${TPL}" "${c}/repo"; : >"${c}/log"
  printf 'MemAvailable: 20971520 kB\n' >"${c}/meminfo"; printf '0.50 0.40 0.30 1/100 123\n' >"${c}/loadavg"
  (cd "${c}/repo" && exec env HOME="${HOME_T}" TMPDIR="${c}/tmp" PATH="${BIN}:/usr/local/bin:/usr/bin:/bin" FAKE_DIR="${c}" FAKE_SCEN="${scen}" FAKE_NAME="${NAME}" FAKE_SHA12="${SHA12}" \
    FAKE_CONTROLLER_IMAGE="${CONTROLLER_IMAGE}" FAKE_KATA_DIGEST="${KATA_DIGEST}" QUAL_EVIDENCE_DIR="${c}/evidence" \
    QUAL_MEMINFO="${c}/meminfo" QUAL_LOADAVG="${c}/loadavg" QUAL_DEVICES="/dev/null /dev/zero /dev/full" QUAL_KILL_GRACE=3 QUAL_SOCK_STAT="${c}/meminfo" \
    QUAL_POLL_SECS=1 QUAL_POD_WAIT=2 QUAL_WATCH_SECS=1 DOCKER_HOST=unix:///nonexistent-qual.sock WARDYN_TEST_AGENT_SANDBOX_QUAL=1 \
    bash scripts/kind-agent-sandbox-qual.sh >"${c}/out" 2>"${c}/err") &
  pid=$!
  for i in $(seq 100); do [[ -e "${c}/marker" ]] && break; sleep 0.2; done
  [[ -e "${c}/marker" ]] || { kill "${pid}" 2>/dev/null; fail "$1: the fake step never started"; }
  kill -"${sig}" "${pid}"
  started=${SECONDS}; RC=0; wait "${pid}" || RC=$?
  ((SECONDS - started < 25)) || fail "$1: the script took $((SECONDS - started)) s to stop"
}
bg_signal p "sleep-pass"
[[ "${RC}" == 143 ]] || fail "(p): exit ${RC}, wanted 143"
sleep 0.5
! kill -0 "$(cat "${c}/marker.pid")" 2>/dev/null || { kill -KILL "$(cat "${c}/marker.pid")" 2>/dev/null; fail "(p): the running pass is still alive"; }
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(p): the cluster was not torn down"
passed p "TERM during a pass: the pass's process group is killed, the cluster is torn down, rc 143"
bg_signal p2 "kind-create-hang"
[[ "${RC}" == 143 ]] || fail "(p2): exit ${RC}, wanted 143"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(p2): the half-made cluster was not torn down"
passed p2 "TERM during kind create: the cluster is torn down by name and rc is 143"

# (q) a create that fails with nodes left over still tears them down
run_case q "kind-create-fails"
want_rc 2 "(q)"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(q): the nodes left by the failed create were not deleted"
passed q "a failed kind create: rc 2 and the leftover nodes are deleted"

# (r) a fourth image row fails (the other row predicates all hold for it)
run_case r "images-four-rows"
want_rc 1 "(r)"; result_has 'images.tsv has 4 image rows' "(r)"
passed r "a four-row images.tsv writes FAIL"

# (s) another pod's boot-failure events are not the Kata pod's: not outcome B
run_case s "kata-events-other-pod"
want_rc 2 "(s)"
passed s "boot-failure events of another object do not make outcome B"

# (t) a calico.yaml that does not match its pin is never created
run_case t "sha-bad"
want_rc 2 "(t)"
[[ -z "$(awk -F'\t' '$1 == "kubectl" && $2 ~ /create/ && $2 ~ /calico/' "${c}/log")" ]] || fail "(t): a manifest that failed its sha256 was created"
passed t "a manifest that fails its pinned sha256: rc 2, nothing is created from it"

# (u) kind or docker erroring is not "no cluster"; an unreadable load average is not "no load"; a used bundle dir is refused
run_case u1 "kind-get-error"
want_rc 2 "(u1)"
[[ -z "$(awk -F'\t' '$1 == "kind" && $2 ~ /^(create|delete)/' "${c}/log")" ]] || fail "(u1): a kind create or delete was called"
LOAD1=EMPTY run_case u2 ""
want_rc 75 "(u2)"; want_no_log '^(docker|kind|kubectl)$' "(u2)"
PRE_EVIDENCE=1
run_case u3 ""
want_rc 2 "(u3)"; want_result PASS "(u3)"
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^create/) || $1 == "make" || ($1 == "go" && $2 !~ /^go (version|install)/)' "${c}/log")" ]] || fail "(u3): a step ran in a used bundle dir"
passed u "a failing kind get, an empty load field, and a non-empty bundle dir each refuse before anything is made"

# (w) a Kata version that cannot be read fails the run; (x) a containerd major with no known table is refused
run_case w "kata-version-fails"
want_rc 2 "(w)"; [[ "$(cat "${c}/evidence/RESULT" 2>/dev/null)" != PASS ]] || fail "(w): RESULT is PASS"
run_case x "containerd-3"
want_rc 2 "(x)"; grep -q 'containerd major 3' "${c}/err" || fail "(x): the refusal does not name the containerd major"
passed w "an unreadable kata-runtime version: rc 2, no PASS; an unknown containerd major: rc 2"

# (y) an image tag is queued for removal only after its build succeeded
run_case y "cc-build-fails"
want_rc 2 "(y)"
rmi="$(awk -F'\t' '$1 == "docker" && $2 ~ /^rmi /' "${c}/log")"
[[ -n "${rmi}" && "${rmi}" != *agent-claude-code* && "${rmi}" == *wardyn-proxy* ]] || fail "(y): docker rmi should name the two built tags only: ${rmi}"
passed y "a failed build's tag is not removed; the two built tags are"

# (z) the chart renders two policies, not four: FAIL naming the missing ones
run_case z "vap-two"
want_rc 1 "(z)"; result_has 'ValidatingAdmissionPolicy row named <release>-keep-service' "(z)"
passed z "two of the four policies created: FAIL naming the missing policy"

# (aa) the chart render happens before anything is made, so a refused render costs nothing
run_case aa "helm-render-fails"
want_rc 2 "(aa)"
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^(create|delete)/) || $1 == "make" || ($1 == "go" && $2 !~ /^go (version|install)/) || ($1 == "docker" && $2 ~ /^build/)' "${c}/log")" ]] || fail "(aa): a compile, build or cluster step ran before the render failed"
grep -q 'helm template of the policies failed' "${c}/err" || fail "(aa): the refusal does not name the render"
passed aa "a failing chart render: rc 2 before any compile, build or cluster"

# (ab) a cluster that appears between the first look and the create is not touched; (ac) HUP tears down like TERM
run_case ab "leftover-late"
want_rc 2 "(ab)"
[[ -z "$(awk -F'\t' '$1 == "kind" && $2 ~ /^(create|delete)/' "${c}/log")" ]] || fail "(ab): kind create or delete ran over a cluster that appeared late"
passed ab "a cluster of this name that appears just before the create: rc 2, no create, no delete"
bg_signal ac "sleep-pass" HUP
[[ "${RC}" == 129 ]] || fail "(ac): exit ${RC}, wanted 129"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(ac): the cluster was not torn down after HUP"
passed ac "HUP during a pass: rc 129 and the cluster is torn down"

# (ad) kill_tracked signals only a recorded value that is a number above 1 (the function, taken from the script)
KT="$(sed -n '/^kill_tracked() {/,/^}/p' "${ROOT}/scripts/kind-agent-sandbox-qual.sh")"
for bad in 0 1 -5 abc "" "12 34"; do
  r="$(STATE="${T}/kt" bash -c 'mkdir -p "${STATE}"; printf "%s\n" "$1" >"${STATE}/pgid"; kill() { echo "KILL $*"; return 1; }; sleep() { :; }; '"${KT}"'; kill_tracked' _ "${bad}" 2>&1)"
  [[ "${r}" != *KILL* ]] || fail "(ad): kill_tracked signalled for the recorded value '${bad}': ${r}"
done
r="$(STATE="${T}/kt" bash -c 'printf "%s\n" 4242 >"${STATE}/pgid"; kill() { echo "KILL $*"; return 1; }; sleep() { :; }; '"${KT}"'; kill_tracked' 2>&1)"
[[ "${r}" == *"KILL -TERM -- -4242"* ]] || fail "(ad): kill_tracked did not signal a good pgid: ${r}"
passed ad "kill_tracked signals a pgid above 1 and nothing else (0, 1, -5, text, empty, two numbers)"

# (v) the suite pass carries -count=1
suite="$(awk -F'\t' '$1 == "go" && $2 ~ /^bash scripts\/test-report.sh conformance-k8s/' "${T}/base/log")"
[[ -n "${suite}" && -z "$(awk -F'\t' '$16 !~ /-count=1/' <<<"${suite}")" ]] || fail "(v): a suite pass lacks -count=1 in GOFLAGS"
passed v "the suite passes run with -count=1"

# ── the bundle, read the way the release evidence check reads it ─────────────
# MUST MATCH sandbox-ga-evidence.sh, bundle_checks and version_checks (head.txt, cluster.txt, images.tsv, created.tsv
# and versions/). It returns 0 when every one of those readers is satisfied, else prints each miss.
bundle_formats() { # <bundle> <sha> <tree>
  local b=$1 commit=$2 tree=$3 hs ht nodes nm rows cnt img line id name c want sha12=${2:0:12} miss=0 f got
  m() { echo "format: $*"; miss=1; }
  read -r hs ht _ < <(tr '\n' ' ' <"${b}/head.txt" 2>/dev/null) || true
  [[ "${hs:-}" == "${commit}" ]] || m "head.txt sha '${hs:-missing}' is not the commit"
  [[ "${ht:-}" == "${tree}" ]] || m "head.txt tree '${ht:-missing}' is not the tree"
  nodes="$(sed -n 's/^node: \([^[:space:]]\{1,\}\)$/\1/p' "${b}/cluster.txt" 2>/dev/null | sort -u)"
  nm="wardyn-sandbox-qual-${commit:0:8}"
  [[ "${nodes}" == "$(printf '%s\n' "${nm}-control-plane" "${nm}-worker" "${nm}-worker2" | sort)" ]] || m "cluster.txt nodes are not the three nodes of ${nm}"
  rows="$(tail -n +2 "${b}/images.tsv" | sed '/^$/d')"; cnt="$(grep -c . <<<"${rows}")"; [[ -n "${rows}" ]] || cnt=0
  [[ "${cnt}" == 3 ]] || m "images.tsv has ${cnt} image rows, want 3"
  for img in wardyn/wardyn-proxy wardyn/conformance-agent wardyn/agent-claude-code; do
    line="$(awk -F'\t' -v i="${img}" 'index($1, i ":") == 1' <<<"${rows}")"
    if [[ -z "${line}" || "$(grep -c . <<<"${line}")" != 1 ]]; then m "images.tsv has no single row for ${img}"; continue; fi
    [[ "$(cut -f1 <<<"${line}")" == "${img}:qual-${sha12}" ]] || m "images.tsv: ${img} is not tagged qual-${sha12}"
    id="$(cut -f2 <<<"${line}")"
    [[ "${id}" =~ ^sha256:[0-9a-f]{64}$ ]] || m "images.tsv: ${img} id '${id}' is not sha256:<64 hex>"
    while IFS= read -r name; do
      [[ -n "${name}" ]] || continue
      c="$(awk -F'\t' -v n="${name}" 'NR == 1 { for (i = 3; i <= NF; i++) if ($i == n) col = i } END { print col + 0 }' "${b}/images.tsv")"
      if [[ "${c}" == 0 ]]; then m "images.tsv has no column for node ${name}"; continue; fi
      want="$(cut -f"${c}" <<<"${line}")"; [[ "${want}" == "${id}" ]] || m "images.tsv: ${img} on ${name} has '${want}', not ${id}"
    done <<<"${nodes}"
  done
  rows="$(tail -n +2 "${b}/created.tsv" | sed '/^$/d')"
  [[ -z "$(awk -F'\t' 'NF < 4 || $4 == "" { print NR }' <<<"${rows}")" ]] || m "created.tsv: a row has no UID"
  for want in "RuntimeClass wardyn-qual-gvisor" "RuntimeClass wardyn-qual-kata" "Namespace wardyn-conformance"; do
    awk -F'\t' -v k="${want%% *}" -v n="${want#* }" '$1 == k && $3 == n { f = 1 } END { exit !f }' <<<"${rows}" || m "created.tsv has no ${want} row"
  done
  for want in sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints; do
    awk -F'\t' -v p="${want}" '$1 == "ValidatingAdmissionPolicy" && ($3 == p || (length($3) > length(p) && substr($3, length($3) - length(p)) == "-" p)) { f = 1 } END { exit !f }' <<<"${rows}" \
      || m "created.tsv has no ValidatingAdmissionPolicy row named <release>-${want}"
  done
  f="${b}/versions"
  got="$(awk 'NR == 1 { print $2 }' "${f}/kind-version.txt" 2>/dev/null)"; [[ -n "${got}" ]] || m "versions/kind-version.txt has no kind version"
  got="$(py_json_server "${f}/kubectl-version.json" 2>/dev/null)"; [[ -n "${got}" ]] || m "versions/kubectl-version.json is not JSON with a server version"
  got="$(grep -oE 'release-[0-9]{8}' "${f}/runsc-version.txt" 2>/dev/null | head -n 1)"; [[ -n "${got}" ]] || m "versions/runsc-version.txt has no release-YYYYMMDD"
  got="$(grep -E '^kata-runtime' "${f}/kata-runtime-version.txt" 2>/dev/null | head -n 1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -n 1)"; [[ -n "${got}" ]] || m "versions/kata-runtime-version.txt has no kata-runtime version"
  return "${miss}"
}
TREE_T="$(git -C "${TPL}" rev-parse 'HEAD^{tree}')"
bundle_formats "${T}/base/evidence" "${SHA}" "${TREE_T}" || fail "a bundle the script wrote does not satisfy the release evidence readers"
# The readers have teeth: each of the old shapes, and the stderr in the JSON, is a miss.
mut() { rm -rf "${T}/mut"; cp -a "${T}/base/evidence" "${T}/mut"; }
mut; grep -v 'keep-endpoints' "${T}/base/evidence/created.tsv" >"${T}/mut/created.tsv"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: a bundle with three of the four policies was accepted"
mut; sed -i 's/-worker2/-worker3/' "${T}/mut/cluster.txt"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: wrong node names in cluster.txt were accepted"
mut; printf 'sha=%s\ntree=%s\n' "${SHA}" "${TREE_T}" >"${T}/mut/head.txt"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: sha=/tree= in head.txt was accepted"
mut; sed -i '1s/.*/image\ttag\tdocker_id\tcrictl:a\tcrictl:b\tcrictl:c/' "${T}/mut/images.tsv"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: the old images.tsv header was accepted"
mut; awk 'NR == 2' "${T}/mut/images.tsv" >>"${T}/mut/images.tsv"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: a fourth image row was accepted"
mut; { echo "WARNING: version difference"; cat "${T}/mut/versions/kubectl-version.json"; } >"${T}/mut/kv" && mv "${T}/mut/kv" "${T}/mut/versions/kubectl-version.json"
! bundle_formats "${T}/mut" "${SHA}" "${TREE_T}" >/dev/null || fail "format: a stderr warning inside kubectl-version.json was accepted"
passed formats "the bundle satisfies the release evidence readers, and each of the old shapes is a miss"

# ── the tools run in containers: helm, go, kind, and python for the JSON ──
SOCK=unix:///run/wardyn-docker.sock
HELM_IMG="alpine/helm:3.17.2@sha256:b80eb190fca14707e94a5090235a3f1bf2f206f26761f2890d16a1e570386236"
GO_IMG="golang@sha256:e519d3b0a5b285e5aa53ab9eef02bc6bbb9cb04608389b743a136a9ce75f0d1e"
CLI_IMG="docker:28.5.2-cli@sha256:625d9431a9f54c5a2bc90f24f0e1c3d55b1349fd857dd85035f98c2c9acbdd4d"
UG="$(id -u):$(id -g)"

# runs_of <image>: the docker run lines of an image, one per line
runs_of() { awk -F'\t' -v i="$1" '$1 == "docker" && index($2, i) && $2 ~ / run / { print $2 }' "${c}/log"; }
# every_run_has <what> <image> <flag>...: each docker run of the image carries every flag, as a whole word group
every_run_has() {
  local what=$1 img=$2 line f n=0; shift 2
  while IFS= read -r line; do
    n=$((n + 1))
    for f in "$@"; do [[ " ${line} " == *" ${f} "* ]] || fail "${what}: a run of ${img##*/} lacks '${f}': ${line:0:400}"; done
  done < <(runs_of "${img}")
  ((n > 0)) || fail "${what}: no docker run of ${img##*/}"
}
# no_run_has <what> <image> <regex>: no docker run of the image matches
no_run_has() { ! grep -qE -- "$3" <<<"$(runs_of "$2")" || fail "$1: a run of ${2##*/} matches $3"; }
# vols_are <what> <tool> <regex of the call> <network> <mount>...: every logged call matching has exactly these mounts, no more
vols_are() {
  local what=$1 tool=$2 re=$3 net=$4 line got want n=0; shift 4
  want="$(printf '%s\n' "$@" | sort)"
  while IFS=$'\t' read -r gnet vol; do
    n=$((n + 1))
    got="$(tr ' ' '\n' <<<"${vol#VOL=}" | sort)"
    [[ "${got}" == "${want}" ]] || { printf 'want:\n%s\ngot:\n%s\n' "${want}" "${got}" >&2; fail "${what}: the mounts are not exactly the expected set"; }
    [[ "${gnet}" == "NET=${net}" ]] || fail "${what}: the network is ${gnet}, wanted NET=${net}"
  done < <(awk -F'\t' -v t="${tool}" -v re="${re}" '$1 == t && $2 ~ re { print $18 "\t" $19 }' "${c}/log")
  ((n > 0)) || fail "${what}: no ${tool} call matches ${re}"
}

# (ha) every helm call has the network and the mounts its own work needs, exactly: no kubeconfig reaches the chart
# download, no worktree reaches a call that does not render the chart, and nothing is writable but <state>/helm
# (and the download directory for the pull)
run_case ha ""
want_rc 0 "(ha)"
state="$(state_of)"; repo="${c}/repo"
H_="${state}/helm:${state}/helm" KC_="${state}/helm.kubeconfig:${state}/helm.kubeconfig:ro"
vols_are "(ha) helm version" helm '^version ' none "${H_}"
vols_are "(ha) helm template" helm '^template ' none "${H_}" "${repo}/deploy/helm/wardyn:${repo}/deploy/helm/wardyn:ro"
vols_are "(ha) helm pull" helm '^pull ' bridge "${H_}" "${state}/chart:${state}/chart"
vols_are "(ha) helm install" helm ' install ' kind "${H_}" "${KC_}" "${state}/chart:${state}/chart:ro" "${state}/kata-values.yaml:${state}/kata-values.yaml:ro"
vols_are "(ha) helm get" helm ' get ' kind "${H_}" "${KC_}"
vols_are "(ha) helm list" helm ' list ' kind "${H_}" "${KC_}"
[[ "$(awk -F'\t' '$1 == "helm"' "${c}/log" | wc -l)" == 6 ]] || fail "(ha): expected 6 helm calls, got $(awk -F'\t' '$1 == "helm"' "${c}/log" | wc -l)"
[[ "$(awk -F'\t' '$1 == "helm" && $18 == "NET=bridge" && $2 !~ /^pull /' "${c}/log" | wc -l)" == 0 ]] || fail "(ha): a helm call other than pull has egress"
[[ "$(awk -F'\t' '$1 == "helm" && $2 ~ /^pull /' "${c}/log" | grep -c -- '--version 3.32.0 ')" == 1 ]] || fail "(ha): the pull is not pinned to the kata version"
[[ -z "$(awk -F'\t' '$1 == "helm" && $18 == "NET=kind" && index($2, "--kubeconfig '"${state}"'/helm.kubeconfig ") != 1' "${c}/log")" ]] || fail "(ha): a call to the cluster does not carry the run's internal kubeconfig"
[[ -z "$(awk -F'\t' '$1 == "helm" && $18 != "NET=kind" && $2 ~ /--kubeconfig/' "${c}/log")" ]] || fail "(ha): a local call carries a kubeconfig"
[[ -z "$(awk -F'\t' '$1 == "helm" && $3 != "KC="' "${c}/log")" ]] || fail "(ha): a helm container got a KUBECONFIG in its environment"
[[ -z "$(awk -F'\t' '$1 == "helm" && $17 != "DH="' "${c}/log")" ]] || fail "(ha): a helm container got a DOCKER_HOST (no daemon reaches it)"
# the image, the daemon, the root, the user, the temp: the same on every helm run
every_run_has "(ha)" "${HELM_IMG}" "-H ${SOCK} run" --rm --pull=never --read-only "--tmpfs /tmp" "--user ${UG}"
[[ "$(runs_of "${HELM_IMG}" | wc -l)" == 6 ]] || fail "(ha): expected 6 docker runs of the helm image"
passed ha "helm: each call has exactly its own mounts and network (the pull has no kubeconfig and no worktree), read-only root, the caller's user"

# (hb) a tool image that is not on the daemon refuses before anything is made, and is never pulled
for sc in no-helm-image no-go-image; do
  run_case "hb-${sc}" "${sc}"
  want_rc 2 "(hb ${sc})"
  grep -q 'is not on the docker daemon at .*never pulls it' "${c}/err" || fail "(hb ${sc}): the refusal does not say the image is absent: $(head -n3 "${c}/err")"
  [[ -z "$(awk -F'\t' '($1 == "docker" && ($2 ~ /(^| )run / || $2 ~ /^(-H [^ ]+ )?pull/)) || $1 == "kind" || $1 == "helm"' "${c}/log")" ]] || fail "(hb ${sc}): a container ran or an image was pulled"
done
run_case hb-node "no-node-image"
want_rc 2 "(hb node)"
grep -q "kindest/node.* is not on the docker daemon at .*never pulls it" "${c}/err" || fail "(hb node): the refusal does not name the node image: $(head -n3 "${c}/err")"
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^create/) || ($1 == "docker" && $2 ~ /(^| )pull .*kindest/)' "${c}/log")" ]] || fail "(hb node): a cluster was made or the node image pulled"
passed hb "an absent helm, go or node image: rc 2, the message says it is never pulled, no cluster"

# (hc) the docker CLI image kind needs is pulled by digest when absent; a failed pull refuses
run_case hc1 "cli-image-absent"
want_rc 0 "(hc1)"
[[ "$(awk -F'\t' -v i="${CLI_IMG}" '$1 == "docker" && $2 ~ /^pull / && index($2, i)' "${c}/log" | wc -l)" == 1 ]] || fail "(hc1): the CLI image was not pulled once, by its digest"
run_case hc2 "cli-image-absent cli-pull-fails"
want_rc 2 "(hc2)"; want_no_log '^kind$' "(hc2)"
passed hc "an absent kind CLI image is pulled by digest; a failed pull refuses"

# (hd) the one daemon: whatever DOCKER_HOST the caller had, every docker call carries the pinned one; no container but kind's
# gets any, and kind's reaches only the mounted socket
run_case hd ""
want_rc 0 "(hd)"
[[ -z "$(awk -F'\t' '$1 == "docker" && $17 != "DH=unix:///run/wardyn-docker.sock"' "${c}/log")" ]] || fail "(hd): a docker call did not carry DOCKER_HOST=${SOCK}"
[[ -z "$(awk -F'\t' '($1 == "helm" || $1 == "go") && $17 != "DH="' "${c}/log")" ]] || fail "(hd): a helm or go container got a DOCKER_HOST"
[[ -z "$(awk -F'\t' '$1 == "kind" && $17 != "DH=unix:///var/run/docker.sock"' "${c}/log")" ]] || fail "(hd): a kind call does not reach the daemon through the mounted socket"
[[ "$(awk -F'\t' '$1 == "kind"' "${c}/log" | wc -l)" -ge 5 ]] || fail "(hd): too few kind calls were logged"
passed hd "DOCKER_HOST is the wardyn socket for every docker call, over the caller's nonexistent one; helm and go containers get none; kind reaches only the mounted socket"

# (he) kind: built once in the go runner (the only network use of the build), then run from a docker CLI image with no network
state="$(state_of)"; repo="${c}/repo"; sockgid="$(stat -c %g "${c}/meminfo")"; G_="${state}/go:${state}/go"
vols_are "(he) kind build" go '^go install sigs.k8s.io/kind@v0.23.0$' bridge "${G_}" "${state}/bin:${state}/bin"
[[ "$(awk -F'\t' '$1 == "go" && $2 ~ /^go install /' "${c}/log" | wc -l)" == 1 ]] || fail "(he): kind was not built exactly once"
every_run_has "(he) kind runs" "${CLI_IMG}" "-H ${SOCK} run" --rm --pull=never --read-only --network none "--user ${UG}" "--group-add ${sockgid}" "--entrypoint ${state}/bin/kind"
# the kind runs mount exactly the daemon's socket and the state directory
for l in $(seq "$(runs_of "${CLI_IMG}" | wc -l)"); do
  line="$(runs_of "${CLI_IMG}" | sed -n "${l}p")"
  got="$(grep -oE -- ' -v [^ ]+' <<<"${line}" | sed 's/^ -v //' | sort)"
  want="$(printf '%s\n' "/run/wardyn-docker.sock:/var/run/docker.sock" "${state}:${state}" | sort)"
  [[ "${got}" == "${want}" ]] || fail "(he): a kind run's mounts are not exactly the socket and the state directory: ${got}"
done
[[ "$(runs_of "${CLI_IMG}" | wc -l)" -ge 6 ]] || fail "(he): too few runs of the kind CLI image"
grep -qE -- "--image kindest/node:v1.30.0@sha256:[0-9a-f]{64} --config ${state}/kind.yaml --kubeconfig ${state}/admin.kubeconfig " <<<"$(awk -F'\t' '$1 == "kind" && $2 ~ /^create cluster /' "${c}/log")" || fail "(he): kind create does not pass the pinned node image and the run's own kubeconfig"
[[ "$(awk -F'\t' '$1 == "kind" && $2 ~ /^get kubeconfig --internal --name /' "${c}/log" | wc -l)" == 1 ]] || fail "(he): the internal kubeconfig was not read once"
[[ "$(awk -F'\t' '$1 == "kind" && $2 ~ /^version/' "${c}/log" | wc -l)" -ge 2 ]] || fail "(he): kind version was not read before and after"
run_case he2 "kc-wrong-server"
want_rc 2 "(he2)"; grep -q "internal kubeconfig's server is not" "${c}/err" || fail "(he2): the refusal does not name the kubeconfig server"
run_case he3 "kind-build-fails"
want_rc 2 "(he3)"; grep -q 'cannot build kind v0.23.0' "${c}/err" || fail "(he3): the refusal does not name the build"
[[ -z "$(awk -F'\t' '$1 == "kind" || ($1 == "docker" && $2 ~ /^build/)' "${c}/log")" ]] || fail "(he3): a step ran after the failed kind build"
passed he "kind: built once in the go runner, one extra mount; every kind run has a read-only root, the caller's user, the socket's group and exactly the socket and state mounts, no network"

# (hg) every go command runs in the pinned go image, never from the host: the host go is a fake that logs a
# violation (and refuses -tags k8s, as the box's shim does); each go container has exactly its mounts
run_case hg ""
want_rc 0 "(hg)"
state="$(state_of)"; repo="${c}/repo"; G_="${state}/go:${state}/go"; R_="${repo}:${repo}:ro"
[[ "$(awk -F'\t' '$1 == "go"' "${c}/log" | wc -l)" == "$(runs_of "${GO_IMG}" | wc -l)" ]] || fail "(hg): a go call was not a run of the pinned go image"
[[ "$(awk -F'\t' '$1 == "go"' "${c}/log" | wc -l)" -ge 9 ]] || fail "(hg): too few go calls"
every_run_has "(hg)" "${GO_IMG}" "-H ${SOCK} run" --rm --pull=never --read-only "--user ${UG}" "-e GOTOOLCHAIN=local" "-e GOFLAGS=-modcacherw"
no_run_has "(hg)" "${GO_IMG}" '-v [^ ]*docker\.sock|--group-add|--privileged|--network host'
vols_are "(hg) go version" go '^go version$' none "${G_}"
vols_are "(hg) compile" go '^go test -tags k8s -count=1 -timeout ' bridge "${G_}" "${R_}"
vols_are "(hg) wardyn-rec build" go '^go build ' bridge "${G_}" "${R_}" "${state}/rec:${state}/rec"
T_="${state}/go/reports:${repo}/test/reports" S_="${state}/wardynd.kubeconfig:${state}/wardynd.kubeconfig:ro"
vols_are "(hg) suite" go '^bash scripts/test-report.sh conformance-k8s ' kind "${G_}" "${R_}" "${T_}" "${S_}"
vols_are "(hg) move" go ' -json .*internal/runner/k8s/' kind "${G_}" "${R_}" "${T_}" "${S_}"
vols_are "(hg) kata" go ' -json .*TestConformanceK8sKata' kind "${G_}" "${R_}" "${T_}" "${S_}" /dev/kvm:/dev/kvm:ro
[[ "$(awk -F'\t' '$1 == "go" && $2 ~ /^(bash|go test .* -json )/' "${c}/log" | wc -l)" == 5 ]] || fail "(hg): expected 5 test runs"
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /^go test .* -tags k8s / && $2 !~ / -run \^\$ / && $2 !~ / -json /' "${c}/log")" ]] || fail "(hg): a go test of another shape"
[[ -z "$(awk -F'\t' '$1 == "go" && $3 != "KC=" && $3 != "KC='"${state}"'/wardynd.kubeconfig"' "${c}/log")" ]] || fail "(hg): a go container has another kubeconfig than the suite's"
# the module download is on the default bridge; the kind network is the cluster's
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /^(go install|go build|go test .* -run \^\$ )/ && $18 != "NET=bridge"' "${c}/log")" ]] || fail "(hg): a build is not on the default bridge"
# the script's own text: no go command of the host (the continuation lines of a go_cmd call are its arguments)
code="$(grep -hvE '^[[:space:]]*#' "${ROOT}/scripts/kind-agent-sandbox-qual.sh" "${ROOT}/scripts/lib/kind-qual-stop.sh" | sed -E 's/[[:space:]]#[[:space:]].*$//' | awk 'prev ~ /\\$/ { prev = $0; next } { print; prev = $0 }')"
[[ "$(grep -cE '(^|[;&|(]|\$\()[[:space:]]*(go|make)[[:space:]]' <<<"${code}")" == 0 ]] || fail "(hg) the script runs go or make bare: $(grep -E '(^|[;&|(]|\$\()[[:space:]]*(go|make)[[:space:]]' <<<"${code}" | head -n1)"
[[ "$(grep -cE 'for need in .*\b(go|make|helm|kind|jq)\b' <<<"${code}")" == 0 ]] || fail "(hg) the host PATH loop still names go, make, helm, kind or jq"
passed hg "every go command runs in the pinned go image with exactly its mounts; the host go is never called; the PATH loop no longer names go"

# (hh) the go runner is checked before anything is pulled, built or made; a runner that does not start refuses by name
run_case hh "go-runner-broken"
want_rc 2 "(hh)"
grep -q "the go runner (the container image ${GO_IMG}) cannot run 'go version'" "${c}/err" || fail "(hh): the refusal does not name the go runner image: $(head -n3 "${c}/err")"
[[ -z "$(awk -F'\t' '$1 == "kind" || $1 == "helm" || ($1 == "docker" && ($2 ~ /(^| )pull / || $2 ~ /(^| )build / || ($2 ~ / run / && index($2, "'"${GO_IMG}"'") == 0)))' "${c}/log")" ]] || fail "(hh): something was pulled, built or made before the go runner was checked"
[[ ! -e "${c}/evidence/RESULT" ]] || fail "(hh): a bundle was begun"
passed hh "a go runner that cannot run go version: rc 2 naming the image, before any pull, build or cluster"

# (hi) helm pull: Helm prints Pulled and Digest on stderr. Exactly one Digest line, the pinned one, and the pull's own
# exit status; a refusal keeps the stderr in the bundle and names it, and nothing is installed
for sc in pull-no-digest pull-digest-mismatch pull-two-digests pull-fails; do
  run_case "hi-${sc}" "${sc}"
  want_rc 2 "(hi ${sc})"
  [[ -s "${c}/evidence/helm-pull.err" ]] || fail "(hi ${sc}): the pull's stderr is not in the bundle"
  grep -qF "${c}/evidence/helm-pull.err" "${c}/err" || fail "(hi ${sc}): the refusal does not name the kept stderr: $(tail -n2 "${c}/err")"
  [[ -z "$(awk -F'\t' '$1 == "helm" && $2 ~ / install /' "${c}/log")" ]] || fail "(hi ${sc}): helm install ran after a refused pull"
done
run_case hi-n "pull-no-digest"; grep -q 'printed 0 Digest lines' "${c}/err" || fail "(hi): no digest line is not named"
run_case hi-m "pull-digest-mismatch"; grep -q 'is not the pinned digest' "${c}/err" || fail "(hi): a mismatching digest is not named"
run_case hi-t "pull-two-digests"; grep -q 'printed 2 Digest lines, not one' "${c}/err" || fail "(hi): two digest lines are not named"
run_case hi-ok ""; [[ ! -e "${c}/evidence/helm-pull.err" ]] || fail "(hi): a good pull left diagnostics in the bundle"
passed hi "the pull's stderr digest: none, a wrong one, two, or a failed pull each refuse (rc 2) with the stderr kept in the bundle and no install"

# (hj) the API server's address and port are chosen on the host and written into kind.yaml (kind has no network to test a port)
run_case hj ""
want_rc 0 "(hj)"
seen="${c}/kind.yaml.seen"
[[ -s "${seen}" ]] || fail "(hj): the fake kind saw no config"
grep -qx '  apiServerAddress: 127.0.0.1' "${seen}" || fail "(hj): kind.yaml has no apiServerAddress 127.0.0.1"
grep -qE '^  apiServerPort: [0-9]+$' "${seen}" || fail "(hj): kind.yaml has no numeric apiServerPort"
port="$(sed -n 's/^  apiServerPort: //p' "${seen}")"; ((port > 1023 && port < 65536)) || fail "(hj): the port ${port} is not an unprivileged port"
grep -qx '  disableDefaultCNI: true' "${seen}" || fail "(hj): the config lost disableDefaultCNI"
passed hj "kind.yaml carries apiServerAddress 127.0.0.1 and a host-picked apiServerPort"

# (hk) every runner container is found by its own --cidfile (never a name); a stale file is removed before each run;
# a step killed mid-run is docker-killed by that id
run_case hk ""
want_rc 0 "(hk)"
state="$(state_of)"
no_run_has "(hk)" "${GO_IMG}" ' --name |-runner'
no_run_has "(hk)" "${CLI_IMG}" '-runner'
every_run_has "(hk)" "${GO_IMG}" "--cidfile ${state}/run.cid"
every_run_has "(hk)" "${CLI_IMG}" "--cidfile ${state}/run.cid"
[[ "$(wc -l <"${c}/cids")" -ge 12 ]] || fail "(hk): the fake wrote too few container ids: a stale cid file must have been refused"
for sc in p p2; do
  [[ -s "${T}/${sc}/killed" && -s "${T}/${sc}/marker.cid" ]] || fail "(hk ${sc}): no container was killed by id"
  [[ "$(tail -n1 "${T}/${sc}/killed")" == "$(cat "${T}/${sc}/marker.cid")" ]] || fail "(hk ${sc}): the killed id is not the interrupted step's own container"
done
passed hk "runner containers carry --cidfile and no name; a killed step's container is docker-killed by its own id"

# (hl) the socket's group is read or the run refuses (never group 0 by default)
EXTRA=(QUAL_SOCK_STAT=/nonexistent/qual-sock)
run_case hl ""
want_rc 2 "(hl)"; grep -q 'cannot read the group of /nonexistent/qual-sock' "${c}/err" || fail "(hl): the refusal does not name the socket: $(head -n2 "${c}/err")"
[[ -z "$(awk -F'\t' '$1 == "kind" || ($1 == "docker" && $2 ~ / run /)' "${c}/log")" ]] || fail "(hl): a container ran with no group read"
passed hl "an unreadable socket group refuses, with no container started"

# (hm) a pre-existing cluster: the hint is one look on the pinned daemon, never a delete, never a kind on PATH
run_case hm "kind-has-name"
want_rc 2 "(hm)"
grep -qF 'docker -H unix:///run/wardyn-docker.sock ps -a --filter label=io.x-k8s.kind.cluster=' "${c}/err" || fail "(hm): the hint is not a look on the pinned daemon: $(tail -n2 "${c}/err")"
! grep -qE 'rm -f|docker rm|kind delete' "${c}/err" || fail "(hm): the hint offers a delete: $(grep -E 'rm -f|docker rm|kind delete' "${c}/err")"
passed hm "a pre-existing cluster: the cleanup hint is a docker -H look on the pinned daemon and offers no delete"

# (hf) the JSON the script reads: each former jq program's fixture through its python form, against the output
# jq gave (recorded here as literals, not produced by running jq)
eval "$(sed -n '/^# json-lib-begin$/,/^# json-lib-end$/p' "${ROOT}/scripts/kind-agent-sandbox-qual.sh")"
same() { # <what> <want> <input> <function and args...>: stdout, newlines included, is exactly <want>
  local what=$1 want=$2 in=$3 got; shift 3
  got="$(printf '%s' "${in}" | "$@"; printf x)"
  [[ "${got}" == "${want}x" ]] || { printf 'want: %q\ngot:  %q\n' "${want}" "${got%x}" >&2; fail "(hf) ${what}"; }
}
same "clientVersion" $'v1.30.1\n' '{"clientVersion":{"major":"1","gitVersion":"v1.30.1"}}' j_client_version
same "clientVersion missing" $'null\n' '{}' j_client_version
same "ca" $'ZmFrZQ==\n' '{"clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:34567","certificate-authority-data":"ZmFrZQ=="}}]}' j_ca
same "server" $'https://127.0.0.1:34567\n' '{"clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:34567","certificate-authority-data":"ZmFrZQ=="}}]}' j_server
same "username" $'system:serviceaccount:wardyn:wardynd\n' '{"status":{"userInfo":{"username":"system:serviceaccount:wardyn:wardynd","groups":["a"]}}}' j_username
same "status id" $'sha256:0a1b\n' '{"status":{"id":"sha256:0a1b","size":5}}' j_status_id
rows_in='{"kind":"List","items":[{"kind":"Namespace","metadata":{"name":"wardyn","uid":"u1"}},{"kind":"Role","metadata":{"namespace":"kube-system","name":"a\tb\\c","uid":"u2"}},{"kind":"ConfigMap","metadata":{"namespace":false,"name":"nouid"}}]}'
same "rows of a list" $'Namespace\t-\twardyn\tu1\nRole\tkube-system\ta\\tb\\\\c\tu2\nConfigMap\t-\tnouid\t\n' "${rows_in}" j_rows list-or-one
same "rows of one object" $'Namespace\t-\tn\tu\n' '{"kind":"Namespace","metadata":{"name":"n","uid":"u"}}' j_rows list-or-one
same "rows of items" $'DaemonSet\tkube-system\tkata-deploy\tu9\n' '{"kind":"List","items":[{"kind":"DaemonSet","metadata":{"namespace":"kube-system","name":"kata-deploy","uid":"u9"}}]}' j_rows items
kc_in='{"apiVersion":"v1","kind":"Config","clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:34567","certificate-authority-data":"ZmFrZQ=="}}],"users":[{"name":"admin","user":{"client-key-data":"x"}}],"contexts":[{"name":"x","context":{"cluster":"c","user":"admin"}}],"current-context":"x"}'
kc_want=$'{\n  "apiVersion": "v1",\n  "kind": "Config",\n  "clusters": [\n    {\n      "name": "c",\n      "cluster": {\n        "server": "https://127.0.0.1:34567",\n        "certificate-authority-data": "ZmFrZQ=="\n      }\n    }\n  ],\n  "users": [\n    {\n      "name": "wardynd",\n      "user": {\n        "token": "tok"\n      }\n    }\n  ],\n  "contexts": [\n    {\n      "name": "x",\n      "context": {\n        "cluster": "c",\n        "user": "wardynd"\n      }\n    }\n  ],\n  "current-context": "x"\n}'
same "suite kubeconfig" "${kc_want}"$'\n' "${kc_in}" j_suite_kubeconfig tok
same "suite kubeconfig, server replaced" "${kc_want/https:\/\/127.0.0.1:34567/https://kind-control-plane:6443}"$'\n' "${kc_in}" j_suite_kubeconfig tok https://kind-control-plane:6443
ev_in='{"items":[{"involvedObject":{"name":"other"},"reason":"Failed","message":"not this pod"},{"involvedObject":{"name":"qual-kata-proof"},"reason":"Pulled","message":"not a failure"},{"involvedObject":{"name":"qual-kata-proof"},"reason":"Failed","message":"boot failed: qemu"},{"involvedObject":{"name":"qual-kata-proof"},"reason":"FailedCreatePodSandBox"}]}'
same "kata events" $'boot failed: qemu\nnull\n' "${ev_in}" j_kata_events
nodes_in='{"items":[{"metadata":{"name":"n1","labels":{"a":"b"}},"spec":{"taints":[{"key":"k","effect":"NoSchedule"}]},"status":{"nodeInfo":{"kernelVersion":"6.6"}}},{"metadata":{"name":"n2"},"spec":{},"status":{}}]}'
nodes_want=$'{\n  "name": "n1",\n  "nodeInfo": {\n    "kernelVersion": "6.6"\n  },\n  "labels": {\n    "a": "b"\n  },\n  "taints": [\n    {\n      "key": "k",\n      "effect": "NoSchedule"\n    }\n  ]\n}\n{\n  "name": "n2",\n  "nodeInfo": null,\n  "labels": null,\n  "taints": null\n}'
same "nodes" "${nodes_want}"$'\n' "${nodes_in}" j_nodes
stream_in=$'{"Action":"run","Package":"p","Test":"T0"}\n{"Action":"pass","Package":"p","Test":"T1"}\n{"Action":"pass","Package":"p"}\n{"Action":"fail","Package":"p","Test":"T2"}\n{"Action":"pass","Package":"p","Test":"T3"}'
same "passed events" $'p\tT1\np\tT3\n' "${stream_in}" j_passed
out_in=$'{"Action":"output","Output":"a: runtime evidence: x=1\\n"}\n{"Action":"run"}\n{"Action":"output","Output":"caf\\u00e9\\tb"}'
same "output lines" $'a: runtime evidence: x=1\n\ncaf\xc3\xa9\tb\n' "${out_in}" j_output
same "valid stream" "" $'{"a":1}\n{"b":2}\n' j_valid
same "empty is valid" "" "" j_valid
[[ -z "$(printf '{"a":' | j_valid 2>/dev/null && echo accepted)" ]] || fail "(hf) an unterminated value was accepted"
[[ -z "$(printf '{"a":1} x' | j_valid 2>/dev/null && echo accepted)" ]] || fail "(hf) trailing text was accepted"
code="$(grep -hvE '^[[:space:]]*#' "${ROOT}/scripts/kind-agent-sandbox-qual.sh" "${ROOT}/scripts/lib/kind-qual-stop.sh" | sed -E 's/[[:space:]]#[[:space:]].*$//')"
[[ "$(grep -cw jq <<<"${code}")" == 0 ]] || fail "(hf) the script still names jq"
[[ "$(grep -cE '(^|[;&|(]|\$\()[[:space:]]*(kind|helm)[[:space:]]' <<<"${code}")" == 0 ]] || fail "(hf) the script runs kind or helm bare: $(grep -E '(^|[;&|(]|\$\()[[:space:]]*(kind|helm)[[:space:]]' <<<"${code}" | head -n1)"
passed hf "each jq program replaced by its python form gives the recorded jq output, newlines included; no jq, bare kind or bare helm is left"

# (hv) the hosted job's verdict: only (exit 0, RESULT PASS) and (exit 3, RESULT KATA-UNAVAILABLE) pass
# shellcheck source=scripts/lib/kind-qual-result.sh
. "${ROOT}/scripts/lib/kind-qual-result.sh"
vd="${T}/verdict"; mkdir -p "${vd}"
verdict_is() { # <want 0|1> <exit code> <RESULT text, or MISSING> <label>
  local want="$1" rcv="$2" res="$3" label="$4" got=0
  rm -rf "${vd:?}"/*; if [[ "${res}" != MISSING ]]; then printf '%s\n' "${res}" >"${vd}/RESULT"; fi
  qual_verdict "${rcv}" "${vd}" >/dev/null || got=1
  [[ "${got}" == "${want}" ]] || fail "(hv) ${label}: verdict ${got}, wanted ${want}"
}
verdict_is 0 0 PASS "exit 0 and PASS"
verdict_is 0 3 KATA-UNAVAILABLE "exit 3 and KATA-UNAVAILABLE"
verdict_is 1 0 KATA-UNAVAILABLE "exit 0 with a Kata RESULT"
verdict_is 1 3 PASS "exit 3 with a PASS RESULT"
verdict_is 1 3 "FAIL the teardown did not complete (RESULT was: KATA-UNAVAILABLE)" "exit 3 after a cleanup failure"
verdict_is 1 0 "FAIL the runner containers x could not be shown stopped (RESULT was: PASS)" "exit 0 after a cleanup failure"
verdict_is 1 3 MISSING "exit 3 and no RESULT"
verdict_is 1 0 MISSING "exit 0 and no RESULT"
verdict_is 1 1 PASS "exit 1 with PASS"
verdict_is 1 2 KATA-UNAVAILABLE "exit 2 with a Kata RESULT"
verdict_is 1 75 PASS "exit 75"
verdict_is 1 "" PASS "no exit code recorded"
[[ -n "$(qual_verdict 0 "${T}/no-such-dir" 2>&1 | grep '^FAIL')" ]] && ! qual_verdict 0 "${T}/no-such-dir" >/dev/null || fail "(hv) a missing evidence directory passed"
passed hv "the verdict passes only exit 0 with PASS and exit 3 with KATA-UNAVAILABLE; a mismatch, a cleanup FAIL, a missing RESULT or directory and any other code fail"

echo "test-kind-agent-sandbox-qual: all cases passed"
