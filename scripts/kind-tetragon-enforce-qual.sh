#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# scripts/kind-tetragon-enforce-qual.sh: the kernel.enforce qualification (docs/operations/kubernetes-kernel-enforce.md)
# on a disposable one-node kind cluster with Tetragon, on the hosted runner's own kernel. It records the kernel and its
# BPF override support, installs Tetragon's chart at a pinned version with its images pinned by digest, and runs
# TestTetragonEnforceQual (internal/runner/k8s/kernel_enforce_qual_test.go, tags k8s,tetragonqual), which drives the
# driver's own policy, sentinel, attach check and agent wrapper against it. Each action ships only if this passes.
#
# Hosted only: it refuses to run unless CI=true and WARDYN_TEST_TETRAGON_QUAL=1 (exit 77 when not opted in). It runs
# docker, kind, helm, kubectl and go from PATH, which only the hosted job provides; it makes its own cluster, refuses
# one that already exists, and deletes it on exit. Run by lane-check.yml tetragon-qual and nightly.yml.
#
# Exit codes: 0 PASS; 1 FAIL; 2 setup error; 77 not opted in. $QUAL_EVIDENCE_DIR/RESULT holds PASS or FAIL.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"
# shellcheck source=scripts/lib/common.sh
source "${ROOT}/scripts/lib/common.sh"

[[ "${WARDYN_TEST_TETRAGON_QUAL:-}" == "1" ]] || skip_lane "kind-tetragon-enforce-qual: set WARDYN_TEST_TETRAGON_QUAL=1 on a hosted runner to run it (skipping)."
[[ "${CI:-}" == "true" ]] || { echo "kind-tetragon-enforce-qual: hosted runners only (CI=true): it runs docker, kind and helm from PATH" >&2; exit 2; }

# Pins. The chart and its three images are Tetragon v1.8.0 (Apache-2.0), digests read from quay.io's tag API for that
# release; the node image is read from ci.yml's one node_image; the two workload images are deploy/base-images.txt pins.
TETRAGON_CHART_VERSION="1.8.0"
TETRAGON_IMAGE="quay.io/cilium/tetragon@sha256:5ed9088a1582131d71b06c98e0d549a37a71ae63ab13aabefc7a47553c822a9d"
TETRAGON_OPERATOR_IMAGE="quay.io/cilium/tetragon-operator@sha256:af2b6f0a8609d66190f1d5bbdea38a160d5460f2ea416beea42a615aadd8b35a"
TETRAGON_EXPORT_IMAGE="quay.io/cilium/hubble-export-stdout@sha256:cf701f96d1c8de30231792e35733e1ab07451e11751ef4f676f482836759da06"
KIND_NODE_IMAGE="$(awk '/^ +node_image: /{print $2}' .github/workflows/ci.yml | sort -u)"
GLIBC_IMAGE="docker.io/library/debian:trixie-slim@sha256:a99cfc517144bc59b1978475ec53b46ecabec7e43635402ee5b77cc54cd1b20a"
MUSL_IMAGE="docker.io/library/alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6"

CLUSTER="wardyn-tetragon-qual"
TG_NS="tetragon"
EVIDENCE="${QUAL_EVIDENCE_DIR:?set QUAL_EVIDENCE_DIR}"
mkdir -p "${EVIDENCE}"
STATE="$(mktemp -d)"
export KUBECONFIG="${STATE}/kubeconfig"
setup_fail() { echo "kind-tetragon-enforce-qual: setup: $*" >&2; echo FAIL >"${EVIDENCE}/RESULT"; exit 2; }

[[ "$(printf '%s\n' "${KIND_NODE_IMAGE}" | grep -c .)" == 1 ]] || setup_fail "ci.yml does not name exactly one node_image"
for bin in docker kind kubectl helm go; do command -v "${bin}" >/dev/null || setup_fail "${bin} not on PATH"; done
if kind get clusters 2>/dev/null | grep -qx "${CLUSTER}"; then setup_fail "a kind cluster named ${CLUSTER} already exists"; fi

finish() {
  kubectl -n "${TG_NS}" logs -l app.kubernetes.io/name=tetragon -c export-stdout --tail=-1 --prefix >"${EVIDENCE}/tetragon-export.log" 2>&1 || true
  kubectl -n "${TG_NS}" logs -l app.kubernetes.io/name=tetragon -c tetragon --tail=400 --prefix >"${EVIDENCE}/tetragon.log" 2>&1 || true
  kubectl -n wardyn-qual get pods -o wide >"${EVIDENCE}/pods.txt" 2>&1 || true
  kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true
  rm -rf "${STATE}"
}
trap finish EXIT

# ── 1. the kernel ───────────────────────────────────────────────────────────
{
  uname -a
  for k in CONFIG_BPF_KPROBE_OVERRIDE CONFIG_FUNCTION_ERROR_INJECTION CONFIG_BPF_LSM CONFIG_DEBUG_INFO_BTF CONFIG_BPF_SYSCALL; do
    grep -E "^${k}=|^# ${k} is not set" "/boot/config-$(uname -r)" 2>/dev/null || echo "${k}: not in /boot/config-$(uname -r)"
  done
  [[ -r /sys/kernel/btf/vmlinux ]] && echo "BTF: /sys/kernel/btf/vmlinux present" || echo "BTF: /sys/kernel/btf/vmlinux missing"
} | tee "${EVIDENCE}/kernel.txt"

# ── 2. the cluster and Tetragon ─────────────────────────────────────────────
cat >"${STATE}/kind.yaml" <<'EOF'
apiVersion: kind.x-k8s.io/v1alpha4
kind: Cluster
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: /proc
        containerPath: /procHost
EOF
kind create cluster --name "${CLUSTER}" --image "${KIND_NODE_IMAGE}" --config "${STATE}/kind.yaml" --kubeconfig "${KUBECONFIG}" --wait 180s \
  >"${EVIDENCE}/kind-create.log" 2>&1 || setup_fail "kind create cluster (see kind-create.log)"
[[ "$(kubectl config current-context)" == "kind-${CLUSTER}" ]] || setup_fail "the kubeconfig does not point at kind-${CLUSTER}"

for img in "${GLIBC_IMAGE}" "${MUSL_IMAGE}"; do docker pull -q "${img}" >/dev/null || setup_fail "docker pull ${img}"; done
docker tag "${GLIBC_IMAGE}" wardyn-qual/glibc:1 && docker tag "${MUSL_IMAGE}" wardyn-qual/musl:1 || setup_fail "docker tag"
kind load docker-image --name "${CLUSTER}" wardyn-qual/glibc:1 wardyn-qual/musl:1 >/dev/null || setup_fail "kind load docker-image"

helm repo add cilium https://helm.cilium.io >/dev/null && helm repo update cilium >/dev/null || setup_fail "helm repo add cilium"
helm install tetragon cilium/tetragon --version "${TETRAGON_CHART_VERSION}" -n "${TG_NS}" --create-namespace \
  --set tetragon.hostProcPath=/procHost \
  --set tetragon.image.override="${TETRAGON_IMAGE}" \
  --set tetragonOperator.image.override="${TETRAGON_OPERATOR_IMAGE}" \
  --set export.stdout.image.override="${TETRAGON_EXPORT_IMAGE}" \
  --wait --timeout 6m >"${EVIDENCE}/helm-install.log" 2>&1 || setup_fail "helm install tetragon (see helm-install.log)"
kubectl -n "${TG_NS}" rollout status ds/tetragon --timeout=5m >/dev/null || setup_fail "the Tetragon DaemonSet is not ready"
for i in $(seq 1 60); do
  kubectl wait --for=condition=Established crd/tracingpoliciesnamespaced.cilium.io --timeout=5s >/dev/null 2>&1 && break
  [[ "${i}" == 60 ]] && setup_fail "Tetragon's tracingpoliciesnamespaced CRD was never established"
  sleep 5
done
kubectl -n "${TG_NS}" get ds/tetragon -o jsonpath='{range .spec.template.spec.containers[*]}{.name} {.image}{"\n"}{end}' >"${EVIDENCE}/images.txt"
kubectl -n "${TG_NS}" exec ds/tetragon -c tetragon -- tetra probe >"${EVIDENCE}/tetra-probe.txt" 2>&1 || true

# ── 3. the qualification ────────────────────────────────────────────────────
rc=0
QUAL_GLIBC_IMAGE=wardyn-qual/glibc:1 QUAL_MUSL_IMAGE=wardyn-qual/musl:1 QUAL_EVIDENCE_DIR="${EVIDENCE}" QUAL_TETRAGON_NAMESPACE="${TG_NS}" \
  go test -tags k8s,tetragonqual -count=1 -timeout 30m -run '^TestTetragonEnforceQual$' -v ./internal/runner/k8s/ >"${EVIDENCE}/qual-test.log" 2>&1 || rc=$?
cat "${EVIDENCE}/checks.txt" 2>/dev/null || true
if [[ "${rc}" == 0 ]] && grep -q '^--- PASS: TestTetragonEnforceQual ' "${EVIDENCE}/qual-test.log" && ! grep -q '^FAIL ' "${EVIDENCE}/checks.txt"; then
  echo PASS >"${EVIDENCE}/RESULT"
  echo "kind-tetragon-enforce-qual: PASS"
  exit 0
fi
tail -n 40 "${EVIDENCE}/qual-test.log" >&2
echo FAIL >"${EVIDENCE}/RESULT"
echo "kind-tetragon-enforce-qual: FAIL (go test exited ${rc})"
exit 1
