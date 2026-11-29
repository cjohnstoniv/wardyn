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
  for a in "$@"; do [[ "${a}" == -c ]] && { cat >/dev/null; echo "fake: OK"; exit 0; }; done
  exec "/usr/bin/${tool}" "$@" ;;
esac
printf '%s\t%s\tKC=%s\tHCH=%s\tHCA=%s\tHDA=%s\tHRC=%s\tHRP=%s\tPROXY=%s\tAGENT=%s\tNS=%s\tCLASS=%s\tSBX=%s\tRC=%s\tISO=%s\n' \
  "${tool}" "$*" "${KUBECONFIG-}" "${HELM_CONFIG_HOME-}" "${HELM_CACHE_HOME-}" "${HELM_DATA_HOME-}" "${HELM_REGISTRY_CONFIG-}" "${HELM_REPOSITORY_CONFIG-}" \
  "${WARDYN_PROXY_IMAGE-}" "${WARDYN_TEST_K8S_AGENT_IMAGE-}" "${WARDYN_K8S_NAMESPACE-}" "${WARDYN_TEST_REQUIRE_CLASS-}" "${WARDYN_TEST_K8S_AGENT_SANDBOX-}" "${WARDYN_TEST_K8S_RUNTIMECLASS-}" "${WARDYN_TEST_K8S_ISOLATED_NODE-}" >>"${D}/log"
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
      *" -aq "*) ;;
      *) n=$(($(cat "${D}/psq" 2>/dev/null || echo 0) + 1)); echo "${n}" >"${D}/psq"; ids ;;
      esac ;;
  port) echo 127.0.0.1:34567 ;;
  image) imgid "${@: -1}" ;;
  exec) shift; while [[ "$1" == -* ]]; do shift; done; shift
    case "$1 ${2-}" in
    "crictl inspecti") jq -nc --arg id "$(imgid "${@: -1}")" '{status: {id: $id}}' ;;
    containerd*) echo "containerd github.com/containerd/containerd v1.7.13 abc" ;;
    runsc*) echo "runsc version release-20260601.0" ;;
    /opt/kata/bin/kata-runtime*) echo "kata-runtime : 3.32.0" ;;
    sh*) cat >/dev/null ;;
    esac ;;
  esac ;;
kind)
  case "$1" in
  version) echo "kind v0.23.0 go1.21.10 linux/amd64" ;;
  get) if scen kind-has-name; then echo "${FAKE_NAME}"; else echo "No kind clusters found." >&2; fi ;;
  create) while [[ "$1" != --kubeconfig ]]; do shift; done; echo "apiVersion: v1" >"$2" ;;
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
  template) printf -- '---\nkind: ValidatingAdmissionPolicy\nmetadata:\n  name: wardyn-fake-policy\n# system:serviceaccount:wardyn:wardynd system:serviceaccount:agent-sandbox-system:agent-sandbox-controller\n---\nkind: ValidatingAdmissionPolicyBinding\nmetadata:\n  name: wardyn-fake-policy-binding\n' ;;
  esac ;;
kubectl)
  if [[ "$1" != --kubeconfig || "$(basename "$2")" != admin.kubeconfig || "$3" != --context || "$4" != "kind-${FAKE_NAME}" ]]; then
    echo "VIOLATION: kubectl without the cluster's own --kubeconfig and --context: $*" >>"${D}/log"; echo "fake kubectl: violation" >&2; exit 99
  fi
  shift 4
  case "$*" in
  "version --client -o json") echo '{"clientVersion":{"gitVersion":"v1.30.1"}}' ;;
  "version -o json") echo '{"clientVersion":{"gitVersion":"v1.30.1"},"serverVersion":{"gitVersion":"v1.30.0"}}' ;;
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
        echo 'Error from server (AlreadyExists): error when creating "STDIN": validatingadmissionpolicies.admissionregistration.k8s.io "wardyn-fake-policy" already exists' >&2; exit 1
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
  *"get pod qual-kata-proof"*) if scen kata-boot-fail; then echo Pending; else echo Succeeded; fi ;;
  *"get pod"*) echo Succeeded ;;
  *"get events"*) echo '{"items":[{"reason":"FailedCreatePodSandBox","message":"Failed to create pod sandbox: failed to create shim task: qemu-system-x86_64: failed to boot the VM: could not access /dev/kvm"}]}' ;;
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
    if scen mem-drop; then printf 'MemAvailable: 3145728 kB\n' >"${QUAL_MEMINFO}"; sleep 30; fi ;;
  esac ;;
go)
  case " $* " in
  *" env GOMODCACHE "*) echo /nonexistent ;;
  *' -run ^$ '*) ;;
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
c="" RC=0 MEM_KB=20971520 LOAD1=0.50 OPTIN=1 EXTRA=()
run_case() { # <dir name> <scenarios>  (EXTRA, MEM_KB, LOAD1, OPTIN are read, then reset)
  c="${T}/$1"; local scen="$2"
  rm -rf "${c}"; mkdir -p "${c}/tmp"; cp -a "${TPL}" "${c}/repo"; : >"${c}/log"
  printf 'MemAvailable: %s kB\n' "${MEM_KB}" >"${c}/meminfo"; printf '%s 0.40 0.30 1/100 123\n' "${LOAD1}" >"${c}/loadavg"
  local optin=()
  [[ "${OPTIN}" != 1 ]] || optin=(WARDYN_TEST_AGENT_SANDBOX_QUAL=1)
  RC=0
  (cd "${c}/repo" && env HOME="${HOME_T}" TMPDIR="${c}/tmp" PATH="${BIN}:${PATH}" FAKE_DIR="${c}" FAKE_SCEN="${scen}" FAKE_NAME="${NAME}" \
    FAKE_CONTROLLER_IMAGE="${CONTROLLER_IMAGE}" FAKE_KATA_DIGEST="${KATA_DIGEST}" QUAL_EVIDENCE_DIR="${c}/evidence" \
    QUAL_MEMINFO="${c}/meminfo" QUAL_LOADAVG="${c}/loadavg" QUAL_DEVICES="/dev/null /dev/zero /dev/full" \
    QUAL_POLL_SECS=1 QUAL_POD_WAIT=2 QUAL_WATCH_SECS=1 DOCKER_HOST=unix:///nonexistent-qual.sock \
    ${optin[@]+"${optin[@]}"} ${EXTRA[@]+"${EXTRA[@]}"} bash scripts/kind-agent-sandbox-qual.sh >"${c}/out" 2>"${c}/err") || RC=$?
  MEM_KB=20971520 LOAD1=0.50 OPTIN=1 EXTRA=()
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
want_rc 2 "(g)"; grep -q 'wardyn-fake-policy' "${c}/err" || fail "(g): the message does not name the policy"
at="$(grep -n '^EXISTS-RETURNED' "${c}/log" | head -n1 | cut -d: -f1)"
[[ -n "${at}" ]] || fail "(g): the fake never returned AlreadyExists"
after="$(tail -n +"$((at + 1))" "${c}/log")"
[[ -z "$(awk -F'\t' '$1 == "kubectl" && $2 ~ / (apply|patch|replace|edit|label|annotate|taint|delete)( |$)/' <<<"${after}")" ]] || fail "(g): a changing kubectl call followed AlreadyExists"
! grep -q 'wardyn-fake-policy' <<<"${after}" || fail "(g): a call touched the policy after AlreadyExists"
grep -qE "^kind	delete cluster --name ${NAME} --kubeconfig .*/admin\.kubeconfig	" <<<"${after}" || fail "(g): the cluster was not deleted with its own kubeconfig"
[[ "$(grep -c '^docker	ps -q --no-trunc' "${c}/log")" -ge 2 ]] || fail "(g): the container ids were not compared before the delete"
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

echo "test-kind-agent-sandbox-qual: all cases passed"
