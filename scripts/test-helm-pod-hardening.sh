#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-helm-pod-hardening.sh — the three pod hardening switches (k8s.userNamespaces.enabled, k8s.readOnlyRoot.enabled,
# k8s.readNamespaceLabels) must be OFF by default and cost nothing off. Asserts on rendered output:
#   - off (the default, and each block null) renders the same bytes, with none of WARDYN_K8S_USER_NAMESPACES,
#     WARDYN_K8S_READONLY_ROOT, WARDYN_K8S_READ_NAMESPACE_LABELS and no `namespaces` rule in the ClusterRole;
#   - each on renders its own variable and no other, and readNamespaceLabels renders a get on the runs namespace by
#     name (resourceNames) and nothing wider.
# `make helm-lint` runs it. Needs helm.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/common.sh
source "$ROOT/scripts/lib/common.sh"
cd "$ROOT"

CHART=deploy/helm/wardyn
ALLON="$CHART/ci/all-on-values.yaml"
command -v helm >/dev/null || die "helm not installed: this test cannot run, and a skip proves nothing"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
ok() { echo "ok  $1"; }
render() { helm template r "$CHART" -f "$ALLON" "$@"; }
VARS='WARDYN_K8S_USER_NAMESPACES|WARDYN_K8S_READONLY_ROOT|WARDYN_K8S_READ_NAMESPACE_LABELS'

render >"$TMP/default.out"
grep -q 'name: WARDYN_K8S_READ_NODES' "$TMP/default.out" || die "the all-on render has no k8s env: the absence checks would pass on nothing"
render --set k8s.userNamespaces=null --set k8s.readOnlyRoot=null --set k8s.readNamespaceLabels=null >"$TMP/null.out"
cmp -s "$TMP/default.out" "$TMP/null.out" || die "an explicit null renders differently from the default (--reuse-values from a release without the keys)"
if grep -qE "$VARS" "$TMP/default.out"; then die "off: a pod hardening variable rendered"; fi
if grep -q 'resources: \["namespaces"\]' "$TMP/default.out"; then die "off: a namespaces rule rendered"; fi
ok "off: no variable, no namespaces rule; null renders the same bytes"

for pair in "k8s.userNamespaces.enabled=true:WARDYN_K8S_USER_NAMESPACES" "k8s.readOnlyRoot.enabled=true:WARDYN_K8S_READONLY_ROOT" "k8s.readNamespaceLabels=true:WARDYN_K8S_READ_NAMESPACE_LABELS"; do
  key="${pair%%:*}" var="${pair##*:}"
  render --set "$key" >"$TMP/on.out"
  [[ "$(grep -cE "name: ($VARS)\$" "$TMP/on.out")" == "1" ]] || die "$key: want exactly one pod hardening variable"
  grep -qE "name: $var\$" "$TMP/on.out" || die "$key: no $var"
  ok "$key renders $var alone"
done

render --set k8s.readNamespaceLabels=true >"$TMP/rbac.out"
grep -A3 'resources: \["namespaces"\]' "$TMP/rbac.out" | grep -q 'resourceNames: \["wardyn-runs"\]' || die "readNamespaceLabels: the namespaces rule is not limited to the runs namespace by name"
grep -A3 'resources: \["namespaces"\]' "$TMP/rbac.out" | grep -q 'verbs: \["get"\]' || die "readNamespaceLabels: the namespaces rule is not get alone"
ok "readNamespaceLabels: get on the runs namespace by name, nothing wider"
echo "helm pod hardening gate: PASS"
