#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-helm-acr-identity.sh — imageAdmission.azureWorkloadIdentity, the proxy image proof's Azure Container
# Registry reads with the pod's workload identity. Asserts:
#   - with ACR only (no Key Vault), the render has the webhook's pod label and service-account annotation, and
#     WARDYN_AZURE_TENANT_ID and WARDYN_AZURE_CLIENT_ID once each, and no Key Vault setting;
#   - with Key Vault too, each of the two is still rendered once;
#   - the switch without secretStore.azure.tenantId and clientId refuses to render;
#   - the default render has none of it.
# `make helm-lint` runs it. Needs helm.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/common.sh
source "$ROOT/scripts/lib/common.sh"
cd "$ROOT"

CHART=deploy/helm/wardyn
BASAL=(--set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true)
command -v helm >/dev/null || die "helm not installed: this test cannot run, and a skip proves nothing"
render() { helm template r "$CHART" "${BASAL[@]}" "$@"; }
ok() { echo "ok  $1"; }
# envOnce <label> <render> <name> <value>: the name renders once, with the value.
envOnce() {
  [[ "$(grep -c "name: $3\$" <<<"$2")" == 1 ]] || die "$1: $3 does not render exactly once"
  grep -A1 "name: $3\$" <<<"$2" | grep "value: \"$4\"" >/dev/null || die "$1: $3 is not $4"
}

ACR=(--set imageAdmission.azureWorkloadIdentity=true --set secretStore.azure.tenantId=tenant-1 --set secretStore.azure.clientId=client-1)
out="$(render "${ACR[@]}")"
grep -q 'azure.workload.identity/use: "true"' <<<"$out" || die "ACR only: no workload identity pod label"
grep -q 'azure.workload.identity/client-id: client-1' <<<"$out" || die "ACR only: no workload identity service-account annotation"
envOnce "ACR only" "$out" WARDYN_AZURE_TENANT_ID tenant-1
envOnce "ACR only" "$out" WARDYN_AZURE_CLIENT_ID client-1
if grep -q 'name: WARDYN_AZURE_KV_URL$' <<<"$out"; then die "ACR only: rendered a Key Vault setting"; fi
ok "ACR only renders the workload identity, its tenant and client id, and no Key Vault"

out="$(render "${ACR[@]}" --set kek.provider=azurekv --set secretStore.azure.vaultUrl=https://v.vault.azure.net \
  --set kek.azurekv.key=https://v.vault.azure.net/keys/new --set kek.azurekv.signingKey=https://v.vault.azure.net/keys/news)"
envOnce "ACR and Key Vault" "$out" WARDYN_AZURE_TENANT_ID tenant-1
envOnce "ACR and Key Vault" "$out" WARDYN_AZURE_CLIENT_ID client-1
ok "ACR and Key Vault render the tenant and client id once each"

if err="$(render --set imageAdmission.azureWorkloadIdentity=true 2>&1)"; then
  die "the switch without a tenant and client id rendered"
fi
grep -q 'imageAdmission.azureWorkloadIdentity needs secretStore.azure.tenantId' <<<"$err" || die "the refusal does not name the missing settings: $err"
ok "the switch without a tenant and client id refuses to render"

out="$(render)"
if grep -q 'azure.workload.identity\|name: WARDYN_AZURE_TENANT_ID$' <<<"$out"; then die "the default render has a workload identity"; fi
ok "the default render has no workload identity"
