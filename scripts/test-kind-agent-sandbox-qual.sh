#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# scripts/test-kind-agent-sandbox-qual.sh: drives scripts/kind-agent-sandbox-qual.sh with fake docker, kind,
# kubectl, helm, make, go and curl on PATH, in a scratch git repo and a scratch HOME. No daemon, cluster or
# network is used. Each case asserts an exit code, the fakes' log and (where the script writes one) RESULT.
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
printf '%s\t%s\tKC=%s\tHCH=%s\tHCA=%s\tHDA=%s\tHRC=%s\tHRP=%s\tPROXY=%s\tAGENT=%s\tNS=%s\tCLASS=%s\tSBX=%s\tRC=%s\tISO=%s\tGOFLAGS=%s\n' \
  "${tool}" "$*" "${KUBECONFIG-}" "${HELM_CONFIG_HOME-}" "${HELM_CACHE_HOME-}" "${HELM_DATA_HOME-}" "${HELM_REGISTRY_CONFIG-}" "${HELM_REPOSITORY_CONFIG-}" \
  "${WARDYN_PROXY_IMAGE-}" "${WARDYN_TEST_K8S_AGENT_IMAGE-}" "${WARDYN_K8S_NAMESPACE-}" "${WARDYN_TEST_REQUIRE_CLASS-}" "${WARDYN_TEST_K8S_AGENT_SANDBOX-}" "${WARDYN_TEST_K8S_RUNTIMECLASS-}" "${WARDYN_TEST_K8S_ISOLATED_NODE-}" "${GOFLAGS-}" >>"${D}/log"
imgid() { printf 'sha256:%s\n' "$(printf '%s' "$1" | /usr/bin/sha256sum | cut -c1-64)"; }
ids() { printf '%064d\n' 1 2; if scen ids-differ && (($(cat "${D}/psq") >= 2)); then printf 'deadbeef%056d\n' 0; else printf '%064d\n' 3; fi; }
pass_event() { jq -nc --arg p "$1" --arg t "$2" '{Action: "pass", Package: $p, Test: $t}'; }
CONF=github.com/cjohnstoniv/wardyn/test/conformance MOVE=github.com/cjohnstoniv/wardyn/internal/runner/k8s
items() { jq -Rn '[inputs | split("\t") | {kind: .[0], metadata: {name: .[1], uid: ("uid-" + .[1])}}] | {kind: "List", items: .}'; }
case "${tool}" in
docker)
  case "$1" in
  info) case "$*" in *Name*) if scen daemon-elsewhere; then echo other-vm; else uname -n; fi ;; *) echo '[[driver-type io.containerd.snapshotter.v1]]' ;; esac ;;
  version) echo 27.0.0 ;;
  ps) case " $* " in
      *" --no-trunc "*) n=$(($(cat "${D}/psq" 2>/dev/null || echo 0) + 1)); echo "${n}" >"${D}/psq"; ids ;;
      *) ;; # the leftover check and the check after kind delete: no container
      esac ;;
  port) echo 127.0.0.1:34567 ;;
  build) if scen cc-build-fails && [[ "$*" == *claude-code* ]]; then echo "docker: build failed" >&2; exit 1; fi ;;
  image) imgid "${@: -1}" ;;
  exec) shift; while [[ "$1" == -* ]]; do shift; done; shift
    case "$1 ${2-}" in
    "crictl inspecti") jq -nc --arg id "$(imgid "${@: -1}")" '{status: {id: $id}}' ;;
    containerd*) if scen containerd-3; then echo "containerd github.com/containerd/containerd v3.0.0 abc"; else echo "containerd github.com/containerd/containerd v1.7.13 abc"; fi ;;
    runsc*) echo "runsc version release-20260601.0" ;;
    /opt/kata/bin/kata-runtime*) if scen kata-version-fails; then echo "exec: no such file" >&2; exit 1; fi; echo "kata-runtime : 3.32.0" ;;
    sh*) cat >/dev/null ;;
    esac ;;
  esac ;;
kind)
  case "$1" in
  version) echo "kind v0.23.0 go1.21.10 linux/amd64" ;;
  get) if scen leftover-late; then n=$(($(cat "${D}/getn" 2>/dev/null || echo 0) + 1)); echo "${n}" >"${D}/getn"; if ((n >= 2)); then echo "${FAKE_NAME}"; exit 0; fi; fi
    if scen kind-get-error; then echo "kind: cannot reach docker" >&2; exit 1; fi
    if scen kind-has-name; then echo "${FAKE_NAME}"; else echo "No kind clusters found." >&2; fi ;;
  create) if scen kind-create-fails; then echo "kind: node did not become ready" >&2; exit 1; fi
    if scen kind-create-hang; then : >"${D}/marker"; sleep 30; fi
    while [[ "$1" != --kubeconfig ]]; do shift; done; echo "apiVersion: v1" >"$2" ;;
  esac ;;
curl)
  out="" url=""
  while (($#)); do case "$1" in -o) out="$2"; shift ;; https://*) url="$1" ;; esac; shift; done
  case "${url}" in
  */sandbox.yaml) printf 'kind: Deployment\n        image: registry.k8s.io/agent-sandbox/agent-sandbox-controller:v1.0.9\n' >"${out}" ;;
  */selfsubjectreviews) echo '{"status":{"userInfo":{"username":"system:serviceaccount:wardyn:wardynd"}}}' ;;
  *) [[ -z "${out}" ]] || echo fake >"${out}" ;;
  esac ;;
helm)
  while [[ "${1-}" == --kubeconfig || "${1-}" == --kube-context ]]; do shift 2; done
  case "$1" in
  version) echo v3.14.0 ;;
  pull) while [[ "$1" != --destination ]]; do shift; done; : >"$2/kata-deploy-3.32.0.tgz"; printf 'Pulled: x\nDigest: %s\n' "${FAKE_KATA_DIGEST}" ;;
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
    pols=(sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints); ! scen vap-two || pols=(sandbox-pod-gate sandbox-pod-ungate)
    for p in "${pols[@]}"; do
      printf -- '---\nkind: ValidatingAdmissionPolicy\nmetadata:\n  name: wardyn-%s\n' "${p}"
      [[ "${p}" != sandbox-pod-gate ]] || printf '# system:serviceaccount:wardyn:wardynd system:serviceaccount:agent-sandbox-system:agent-sandbox-controller\n'
      printf -- '---\nkind: ValidatingAdmissionPolicyBinding\nmetadata:\n  name: wardyn-%s\n' "${p}"
    done
    ;;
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
  "get -f - -o json") cat >/dev/null; printf 'DaemonSet\tkata-deploy\n' | items ;;
  "get nodes -o json") printf '%s\n' "${FAKE_NAME}-control-plane" "${FAKE_NAME}-worker" "${FAKE_NAME}-worker2" | jq -Rn '{items: [inputs | {metadata: {name: ., labels: {}}, spec: {taints: []}, status: {nodeInfo: {kernelVersion: "6.6.87-node"}}}]}' ;;
  *kernelVersion*) echo 6.6.87-node ;;
  *kata-runtime*) echo true ;;
  *observedGeneration*) echo 1 ;;
  *expressionWarnings*) echo ;;
  "-n agent-sandbox-system get deployment"*) printf '%s' "${FAKE_CONTROLLER_IMAGE}" ;;
  *"get pod qual-kata-proof"*) if scen kata-boot-fail || scen kata-events-other-pod; then echo Pending; else echo Succeeded; fi ;;
  *"get pod"*) echo Succeeded ;;
  *"get events"*) who=qual-kata-proof; ! scen kata-events-other-pod || who=some-other-pod
    jq -nc --arg w "${who}" '{items: [{involvedObject: {name: $w}, reason: "FailedCreatePodSandBox", message: "Failed to create pod sandbox: failed to create shim task: qemu-system-x86_64: failed to boot the VM: could not access /dev/kvm"}]}' ;;
  *"get runtimeclass"*) echo "kind: RuntimeClass" ;;
  *"logs qual-gvisor-proof"*) echo "[    0.000000] Starting gVisor..." ;;
  *"logs qual-kata-proof"*) echo "6.12.0-kata" ;;
  *"logs daemonset/kata-deploy"*) echo "kata-deploy: installing" ;;
  *describe*) echo "Name: qual-kata-proof" ;;
  esac ;;
make)
  case "$*" in
  *test-conformance-k8s*)
    class="${WARDYN_TEST_REQUIRE_CLASS}"; out=test/reports/go/conformance-k8s/test-output.json; mkdir -p "$(dirname "${out}")"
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
      jq -nc --arg o "    x_test.go:1: runtime evidence: ${line}"$'\n' '{Action: "output", Package: "github.com/cjohnstoniv/wardyn/test/conformance", Test: "TestAgentSandboxRuntimeIsReal", Output: $o}'
    } >"${out}"
    if scen stray-file; then echo x >stray.txt; fi
    if scen commit; then git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m moved; fi
    if scen images-header-only; then head -n1 "${QUAL_EVIDENCE_DIR}/images.tsv" >"${QUAL_EVIDENCE_DIR}/images.hdr"; mv "${QUAL_EVIDENCE_DIR}/images.hdr" "${QUAL_EVIDENCE_DIR}/images.tsv"; fi
    if scen images-four-rows && [[ ! -e "${D}/fourrows" ]]; then
      : >"${D}/fourrows"
      printf 'wardyn/extra:qual-%s\t%s' "${FAKE_SHA12}" "$(imgid extra)" >>"${QUAL_EVIDENCE_DIR}/images.tsv"
      for _ in 1 2 3; do printf '\t%s' "$(imgid extra)" >>"${QUAL_EVIDENCE_DIR}/images.tsv"; done; echo >>"${QUAL_EVIDENCE_DIR}/images.tsv"
    fi
    if scen sleep-pass; then echo "$$" >"${D}/marker.pid"; : >"${D}/marker"; sleep 30; fi
    if scen mem-drop; then printf 'MemAvailable: 3145728 kB\n' >"${QUAL_MEMINFO}"; sleep 30; fi ;;
  esac ;;
go)
  case " $* " in
  *" env GOMODCACHE "*) echo /nonexistent ;;
  *' -run ^$ '*) if scen mem-drop-compile; then printf 'MemAvailable: 3145728 kB\n' >"${QUAL_MEMINFO}"; sleep 30; fi ;;
  *TestMoveState_K8sExportImport*) for t in TestMoveState_K8sExportImport TestMoveImport_WritesOnlyBeneathRoots TestMoveImport_ProxyPolicyDenyAllUntilRevive; do pass_event "${MOVE}" "${t}"; done ;;
  *TestConformanceK8sKata*) if scen kata-json-missing; then rm -f "${QUAL_EVIDENCE_DIR}/CC3/kata/test-output.json"; else pass_event "${CONF}" TestConformanceK8sKata; fi ;;
  esac ;;
esac
exit 0
FAKE
chmod +x "${BIN}/fake"
for t in docker kind kubectl helm make go curl sha512sum sha256sum; do ln -s fake "${BIN}/${t}"; done

# ── the scratch repo: the script, its lib, the real workflows (one move step added), a fake class check ──
TPL="${T}/tpl"
mkdir -p "${TPL}/scripts/lib" "${TPL}/.github/workflows"
cp "${ROOT}/scripts/kind-agent-sandbox-qual.sh" "${TPL}/scripts/"
cp "${ROOT}/scripts/lib/common.sh" "${TPL}/scripts/lib/"
cp "${ROOT}/.github/workflows/nightly.yml" "${TPL}/.github/workflows/"
anchor='      - name: Controller log and runs-namespace events (on failure)'
[[ "$(grep -cxF "${anchor}" "${ROOT}/.github/workflows/ci.yml")" == 1 ]] || fail "ci.yml has not exactly one '${anchor}' step to put the stand-in move step before"
awk -v a="${anchor}" '$0 == a {
  print "      - name: The move cases (stand-in for the step the hosted job runs)"
  print "        run: mkdir -p test/reports/go/conformance-k8s-move && go test -tags k8s -json -timeout 37m -run '"'"'^(TestMoveState_K8sExportImport|TestMoveImport_WritesOnlyBeneathRoots|TestMoveImport_ProxyPolicyDenyAllUntilRevive)$'"'"' ./internal/runner/k8s/ > test/reports/go/conformance-k8s-move/test-output.json" }
  { print }' "${ROOT}/.github/workflows/ci.yml" >"${TPL}/.github/workflows/ci.yml"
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
  (cd "${c}/repo" && env HOME="${HOME_T}" TMPDIR="${c}/tmp" PATH="${BIN}:${PATH}" FAKE_DIR="${c}" FAKE_SCEN="${scen}" FAKE_NAME="${NAME}" FAKE_SHA12="${SHA12}" \
    FAKE_CONTROLLER_IMAGE="${CONTROLLER_IMAGE}" FAKE_KATA_DIGEST="${KATA_DIGEST}" QUAL_EVIDENCE_DIR="${c}/evidence" \
    QUAL_MEMINFO="${c}/meminfo" QUAL_LOADAVG="${c}/loadavg" QUAL_DEVICES="/dev/null /dev/zero /dev/full" \
    QUAL_POLL_SECS=1 QUAL_POD_WAIT=2 QUAL_WATCH_SECS=1 DOCKER_HOST=unix:///nonexistent-qual.sock \
    ${optin[@]+"${optin[@]}"} ${EXTRA[@]+"${EXTRA[@]}"} bash scripts/kind-agent-sandbox-qual.sh >"${c}/out" 2>"${c}/err") || RC=$?
  MEM_KB=20971520 LOAD1=0.50 OPTIN=1 PRE_EVIDENCE=0 EXTRA=()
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
[[ "$(pin suite_timeout)" =~ ^[0-9]+m$ && "$(pin move_timeout)" == 37m ]] || fail "pins: timeouts"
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
[[ -z "$(awk -F'\t' -v a="KC=${state}/admin.kubeconfig" -v w="KC=${state}/wardynd.kubeconfig" 'NF > 2 && $3 != a && $3 != w' "${c}/log")" ]] || fail "(f): a logged KUBECONFIG is not the state's admin or wardynd file"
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

# (i) the Kata VM does not boot
run_case i "kata-boot-fail"
want_rc 3 "(i)"; want_result KATA-UNAVAILABLE "(i)"
[[ "$(awk -F'\t' '$1 == "make" && $2 ~ /test-conformance-k8s/' "${c}/log" | wc -l)" == 1 ]] || fail "(i): the suite did not run exactly once"
[[ -z "$(awk -F'\t' '$1 == "make" && $2 ~ /test-conformance-k8s/ && $12 != "CLASS=CC2"' "${c}/log")" ]] || fail "(i): the suite ran at another class than CC2"
[[ -z "$(awk -F'\t' '$1 == "go" && $2 ~ /TestConformanceK8sKata/' "${c}/log")" ]] || fail "(i): the Kata case ran"
passed i "the Kata VM does not boot: rc 3, KATA-UNAVAILABLE, the suite ran once at CC2 and never at CC3"

# (j) the image env, whatever the caller exported
EXTRA=(WARDYN_PROXY_IMAGE=evil/proxy:x WARDYN_TEST_K8S_AGENT_IMAGE=evil/agent:x WARDYN_K8S_NAMESPACE=evil WARDYN_TEST_K8S_ISOLATED_NODE=evil-node)
run_case j ""
want_rc 0 "(j)"
runs="$(awk -F'\t' '($1 == "make" && $2 ~ /test-conformance-k8s/) || ($1 == "go" && $2 ~ / -json /)' "${c}/log")"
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

# (o) the memory watchdog stops the running pass
started=${SECONDS}
run_case o "mem-drop"
((SECONDS - started < 25)) || fail "(o): the run took $((SECONDS - started)) s: the watchdog did not kill the pass (the fake pass sleeps 30 s)"
want_rc 1 "(o)"; want_result ABORTED-MEMORY "(o)"
[[ -n "$(awk -F'\t' '$1 == "kind" && $2 ~ /^delete cluster/' "${c}/log")" ]] || fail "(o): the cluster was not torn down after the abort"
passed o "available memory below the abort floor: the pass is killed, ABORTED-MEMORY, rc 1, teardown ran"

# (o2) the watchdog covers the compile too: no later step starts
started=${SECONDS}
run_case o2 "mem-drop-compile"
((SECONDS - started < 25)) || fail "(o2): the run took $((SECONDS - started)) s: the watchdog did not kill the compile"
want_rc 1 "(o2)"; want_result ABORTED-MEMORY "(o2)"
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^(create|delete)/) || $1 == "make" || ($1 == "docker" && $2 ~ /^build/)' "${c}/log")" ]] || fail "(o2): a step after the abort started"
passed o2 "memory below the floor during the compile: the compile is killed, ABORTED-MEMORY, and no cluster is made"

# (p) a signal kills the running pass, then tears down; (p2) the same during the cluster create
bg_signal() { # <dir> <scenarios> [signal]: starts the script, waits for the fake's marker, signals it, waits for exit
  c="${T}/$1"; local scen="$2" sig="${3:-TERM}" pid i
  rm -rf "${c}"; mkdir -p "${c}/tmp"; cp -a "${TPL}" "${c}/repo"; : >"${c}/log"
  printf 'MemAvailable: 20971520 kB\n' >"${c}/meminfo"; printf '0.50 0.40 0.30 1/100 123\n' >"${c}/loadavg"
  (cd "${c}/repo" && exec env HOME="${HOME_T}" TMPDIR="${c}/tmp" PATH="${BIN}:${PATH}" FAKE_DIR="${c}" FAKE_SCEN="${scen}" FAKE_NAME="${NAME}" FAKE_SHA12="${SHA12}" \
    FAKE_CONTROLLER_IMAGE="${CONTROLLER_IMAGE}" FAKE_KATA_DIGEST="${KATA_DIGEST}" QUAL_EVIDENCE_DIR="${c}/evidence" \
    QUAL_MEMINFO="${c}/meminfo" QUAL_LOADAVG="${c}/loadavg" QUAL_DEVICES="/dev/null /dev/zero /dev/full" QUAL_KILL_GRACE=3 \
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
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^create/) || $1 == "make" || $1 == "go"' "${c}/log")" ]] || fail "(u3): a step ran in a used bundle dir"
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
[[ -z "$(awk -F'\t' '($1 == "kind" && $2 ~ /^(create|delete)/) || $1 == "make" || $1 == "go" || ($1 == "docker" && $2 ~ /^build/)' "${c}/log")" ]] || fail "(aa): a compile, build or cluster step ran before the render failed"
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
suite="$(awk -F'\t' '$1 == "make" && $2 ~ /test-conformance-k8s/' "${T}/base/log")"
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
  got="$(jq -r '.serverVersion.gitVersion // empty' "${f}/kubectl-version.json" 2>/dev/null)"; [[ -n "${got}" ]] || m "versions/kubectl-version.json is not JSON with a server version"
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

echo "test-kind-agent-sandbox-qual: all cases passed"
