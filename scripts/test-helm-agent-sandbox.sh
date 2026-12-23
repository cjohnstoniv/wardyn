#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-helm-agent-sandbox.sh — the agent-sandbox backend's switch (k8s.agentSandbox.enabled, #3863)
# must be OFF by default and cost nothing off. Asserts on rendered output, not on the templates' text:
#   - off (key absent, null, false, the 0.8.5 reuse-values file) renders the same bytes as one another, with no
#     agents.x-k8s.io rule, no pods patch, no CRD, no WARDYN_K8S_AGENT_SANDBOX and no admissionregistration object but
#     the two keep policies and their bindings, which render with k8s.enabled;
#   - when BASE is a git rev (the commit before the key existed), the k8s-off renders (defaults and the 0.8.5
#     reuse-values file) are byte-identical to that commit's chart under the same values. A k8s.enabled render is not:
#     it now carries the per-run Service rules and the keep policies;
#   - on renders exactly: pods patch, a sandboxes create/get/list/delete rule, the env, and a
#     ValidatingAdmissionPolicy + binding that selects the controller identity and requires the gate, a Sandbox owner and an empty nodeName;
#   - on with k8s.agentSandbox.template adds only get on that one sandboxtemplate and WARDYN_K8S_AGENT_SANDBOX_TEMPLATE;
#     the template without the backend is refused;
#   - every k8s.enabled render grants the per-run Service rules (services create/get/delete, endpointslices
#     create/get/update/deletecollection) whatever the backend;
#   - keep off (k8s.agentSandbox.keep absent, null, false) renders the same bytes as on without it; keep on adds only
#     WARDYN_K8S_AGENT_SANDBOX_KEEP, and the rest of the render is on's, document for document; keep on without the backend is refused;
#   - keep with k8s.runService.enabled=false is refused, set by the value or by WARDYN_K8S_AGENT_SANDBOX_KEEP in env or extraEnv
#     (padded, upper case, a valueFrom and a non-boolean included), with or without the backend value; off spellings render;
#   - keep's two ValidatingAdmissionPolicies and two bindings, <fullname>-keep-service (Services only) and
#     <fullname>-keep-endpoints (EndpointSlices only), selected on wardynd's identity and bounding create, update and
#     delete, render with k8s.enabled whatever the backend; a k8s.enabled=false render has none;
#   - a k8s.enabled render for Kubernetes below 1.30 is refused; a k8s-off render for it is not;
#   - on without k8s.enabled, or with an unenforced-NetworkPolicy or ambient-default-deny override (value, env, extraEnv or valueFrom), is refused;
#   - k8s.admissionPolicies.create follows k8s.rbac.create unless set: rbac.create=false renders no policy, either
#     explicit value overrides it, and the 1.30 refusal applies only when the policies render;
#   - k8s.runService.enabled=false with MCP own-sandbox off renders no policy and no services or endpointslices rule,
#     whatever admissionPolicies.create says, and sets WARDYN_K8S_RUN_SERVICE=off; the defaults set it on;
#   - with MCP own-sandbox on (k8s.mcpOwnSandbox.enabled, or WARDYN_MCP_OWN_SANDBOX on, a valueFrom, or a $(VAR)
#     reference in env or extraEnv)
#     the two Service rules and both policies render whatever k8s.runService.enabled says; both off renders neither;
#     the value writes WARDYN_MCP_OWN_SANDBOX=true over env and extraEnv, and off it writes nothing;
#   - the chart's WARDYN_K8S_RUN_SERVICE is the only one in the container, over an env or extraEnv entry of that name;
#   - a k8s.admissionPolicies.create or k8s.runService.enabled that is not a boolean or null (a string) is refused;
#   - the backend's pod policies keep their own 1.30 refusal when the run Service policies do not render, and with
#     both families off a 1.29 render carries no admission object.
#   - pods patch also renders with WARDYN_START_AFTER_READBACK exactly `on` in env or extraEnv (the last extraEnv entry
#     wins), or unreadable (a valueFrom, or a $(VAR) reference); `off`, unset, empty and any other spelling render none;
# `make helm-lint` runs it. Needs helm and yq (mikefarah v4).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/common.sh
source "$ROOT/scripts/lib/common.sh"
cd "$ROOT"

CHART=deploy/helm/wardyn
ALLON="$CHART/ci/all-on-values.yaml"
REUSE="$CHART/ci/reuse-values/v0.8.5.yaml"
BASAL=(--set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true)
command -v helm >/dev/null || die "helm not installed: this test cannot run, and a skip proves nothing"
command -v yq >/dev/null || die "yq not installed: this test cannot run, and a skip proves nothing"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
ok() { echo "ok  $1"; }
render() { helm template r "$CHART" "$@"; }
# yq prints a blank line for each document a select drops; keep only real output.
y() { yq -N "$@" | sed '/^$/d'; }
refused() { # <label> <message pattern> <helm args...>
  local label="$1" pat="$2"
  shift 2
  if render "$@" >"$TMP/o" 2>"$TMP/e"; then die "$label: rendered, want a refusal"; fi
  grep -q -- "$pat" "$TMP/e" || { cat "$TMP/e" >&2; die "$label: refused with the wrong message (want: $pat)"; }
  ok "$label"
}
# Every marker the backend may add: none may appear in an off render.
absent() { # <label> <render file>
  local f="$2"
  y 'select(((.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") and (.metadata.name | test("-keep-(service|endpoints)$"))) | not)' "$f" >"$TMP/absent-f"
  if grep -qE 'agents\.x-k8s\.io|WARDYN_K8S_AGENT_SANDBOX|admissionregistration|ValidatingAdmissionPolic|CustomResourceDefinition|sandboxes' "$TMP/absent-f"; then
    grep -nE 'agents\.x-k8s\.io|WARDYN_K8S_AGENT_SANDBOX|admissionregistration|ValidatingAdmissionPolic|CustomResourceDefinition|sandboxes' "$TMP/absent-f" >&2
    die "$1: an off render carries an agent-sandbox marker"
  fi
  [[ "$(y 'select(.kind == "Role") | .rules[] | select(.resources[0] == "pods") | .verbs | contains(["patch"])' "$f" | sort -u | tr '\n' ' ')" != *true* ]] \
    || die "$1: an off render grants patch on pods"
}

# The chart gates on k8s.enabled, so the all-on values file is the render that has the Role and Deployment env.
render -f "$ALLON" >"$TMP/key-absent.out"
render -f "$ALLON" --set k8s.agentSandbox.enabled=false >"$TMP/false.out"
render -f "$ALLON" --set k8s.agentSandbox=null >"$TMP/null.out"
cmp -s "$TMP/key-absent.out" "$TMP/false.out" || die "enabled=false renders differently from the default"
cmp -s "$TMP/key-absent.out" "$TMP/null.out" || die "an explicit null renders differently from the default (--reuse-values from a release without the key)"
grep -qx 'kind: Role' "$TMP/key-absent.out" && grep -q 'WARDYN_K8S_READ_NODES\|name: WARDYN_RUNNER' "$TMP/key-absent.out" \
  || die "the all-on render has no k8s Role or env: the absence checks below would pass on nothing"
absent "default k8s-on render" "$TMP/key-absent.out"
ok "off (absent, false, null): identical renders, no marker, no pods patch"

# k8s on: the per-run Service rules, on every k8s.enabled render whatever the backend.
k8srole='select(.kind == "Role" and (.metadata.name | test("k8s-runner$")))'
[[ "$(y -o=json -I=0 "$k8srole | .rules[] | select(.resources[0] == \"services\")" "$TMP/key-absent.out")" == '{"apiGroups":[""],"resources":["services"],"verbs":["create","get","delete"]}' ]] \
  || die "k8s on: the runner Role has no, or a wider, services rule"
[[ "$(y -o=json -I=0 "$k8srole | .rules[] | select(.apiGroups[0] == \"discovery.k8s.io\")" "$TMP/key-absent.out")" == '{"apiGroups":["discovery.k8s.io"],"resources":["endpointslices"],"verbs":["create","get","update","deletecollection"]}' ]] \
  || die "k8s on: the runner Role has no, or a wider, endpointslices rule"
# Every rule that names any of these resources or groups, in any position or with a wildcard: exactly the two above.
# yq's == takes "*" as a glob that equals every string, so the wildcard is matched by test("^[*]$").
[[ "$(y "$k8srole | [.rules[] | select((.resources | any_c(. == \"services\" or . == \"endpointslices\" or . == \"endpoints\" or test(\"^[*]$\"))) or (.apiGroups | any_c(. == \"discovery.k8s.io\" or test(\"^[*]$\"))))] | length" "$TMP/key-absent.out" | grep -vx 0 || true)" == 2 ]] \
  || die "k8s on: a rule other than those two names services, endpointslices, endpoints, discovery.k8s.io or a wildcard"
ok "k8s on: the per-run Service rules, exactly"

render -f "$REUSE" "${BASAL[@]}" >"$TMP/reuse.out"
absent "0.8.5 reuse-values render" "$TMP/reuse.out"
ok "off under the 0.8.5 reuse-values file: no marker"

# Byte-identity to the commit before the key existed, when the caller names one: k8s-off renders only, since every
# k8s.enabled render now adds the per-run Service rules and the keep policies.
if [[ -n "${BASE:-}" ]]; then
  mkdir -p "$TMP/base"
  git archive "$BASE" "$CHART" | tar -x -C "$TMP/base"
  for args in "-f $REUSE ${BASAL[*]}" "${BASAL[*]}"; do
    # shellcheck disable=SC2086
    helm template r "$TMP/base/$CHART" $args >"$TMP/base.out"
    # shellcheck disable=SC2086
    helm template r "$CHART" $args >"$TMP/head.out"
    cmp -s "$TMP/base.out" "$TMP/head.out" || { diff "$TMP/base.out" "$TMP/head.out" | head -20 >&2; die "off render differs from $BASE under: $args"; }
  done
  ok "k8s-off render is byte-identical to $BASE (0.8.5 reuse-values, defaults)"
else
  echo "note: BASE not set, byte-identity to a base commit not checked (BASE=<rev> bash $0)"
fi

# On: exactly the backend's additions.
render -f "$ALLON" --set k8s.agentSandbox.enabled=true >"$TMP/on.out"
role='select(.kind == "Role" and (.metadata.name | test("k8s-runner$")))'
[[ "$(y "$role | .rules[] | select(.resources[0] == \"pods\" and (.apiGroups[0] == \"\")) | .verbs | join(\",\")" "$TMP/on.out" | head -1)" == "create,get,list,watch,delete,deletecollection,patch" ]] \
  || die "on: the runner Role's pods rule is not the base verbs plus patch"
[[ "$(y -o=json -I=0 "$role | .rules[] | select(.apiGroups[0] == \"agents.x-k8s.io\")" "$TMP/on.out")" == '{"apiGroups":["agents.x-k8s.io"],"resources":["sandboxes"],"verbs":["create","get","list","delete"]}' ]] \
  || die "on: the runner Role has no, or a wider, agents.x-k8s.io sandboxes rule"
[[ "$(y "$role | [.rules[] | select(.apiGroups[0] == \"agents.x-k8s.io\")] | length" "$TMP/on.out" | grep -vx 0 || true)" == 1 ]] || die "on: not exactly one agents.x-k8s.io rule"
[[ "$(y 'select(.kind == "ClusterRole") | .rules[] | select(.apiGroups[0] == "agents.x-k8s.io") | .resources[0]' "$TMP/on.out")" == "" ]] \
  || die "on: the ClusterRole grants agents.x-k8s.io"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_AGENT_SANDBOX") | .value' "$TMP/on.out")" == "true" ]] \
  || die "on: the Deployment lacks WARDYN_K8S_AGENT_SANDBOX=true"
[[ "$(grep -c 'kind: CustomResourceDefinition' "$TMP/on.out")" == 0 ]] || die "on: the chart installs a CRD"
ok "on: pods patch, one sandboxes rule (create,get,list,delete), WARDYN_K8S_AGENT_SANDBOX=true, no CRD"

# A template adds get on that one SandboxTemplate and its env; no other extensions rule.
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.template=platform >"$TMP/tmpl.out"
[[ "$(y -o=json -I=0 "$role | [.rules[] | select(.apiGroups[0] == \"extensions.agents.x-k8s.io\")]" "$TMP/tmpl.out" | grep -vx '\[\]' || true)" == '[{"apiGroups":["extensions.agents.x-k8s.io"],"resources":["sandboxtemplates"],"resourceNames":["platform"],"verbs":["get"]}]' ]] \
  || die "template: the runner Role has no, or a wider, sandboxtemplates rule"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_AGENT_SANDBOX_TEMPLATE") | .value' "$TMP/tmpl.out")" == "platform" ]] \
  || die "template: the Deployment lacks WARDYN_K8S_AGENT_SANDBOX_TEMPLATE=platform"
grep -q sandboxtemplates "$TMP/on.out" && die "on without a template: a sandboxtemplates rule rendered"
ok "template: get on the one sandboxtemplate, WARDYN_K8S_AGENT_SANDBOX_TEMPLATE set"

# Keep: off renders the same bytes as on without the key; on adds only its two rules and its env.
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.keep.enabled=false >"$TMP/keep-false.out"
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.keep=null >"$TMP/keep-null.out"
cmp -s "$TMP/on.out" "$TMP/keep-false.out" || die "keep.enabled=false renders differently from keep absent"
cmp -s "$TMP/on.out" "$TMP/keep-null.out" || die "an explicit keep null renders differently from keep absent"
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.keep.enabled=true >"$TMP/keep.out"
# map, not [...]: yq's collect yields [] for every document the select drops, and keep renders more documents.
svcrules="$role | .rules | map(select(.resources[0] == \"services\" or .apiGroups[0] == \"discovery.k8s.io\"))"
[[ "$(y -o=json -I=0 "$svcrules" "$TMP/keep.out")" == "$(y -o=json -I=0 "$svcrules" "$TMP/key-absent.out")" ]] \
  || die "keep: the per-run Service rules differ from the k8s-on render's"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_AGENT_SANDBOX_KEEP") | .value' "$TMP/keep.out")" == "true" ]] \
  || die "keep: the Deployment lacks WARDYN_K8S_AGENT_SANDBOX_KEEP=true"
grep -q 'WARDYN_K8S_AGENT_SANDBOX_KEEP' "$TMP/on.out" && die "on without keep: a keep marker rendered"
# Whole documents: keep.out less its env is on.out, so nothing else changed.
y 'del(.spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_AGENT_SANDBOX_KEEP"))' "$TMP/keep.out" >"$TMP/keep-less.out"
y '.' "$TMP/on.out" >"$TMP/on-whole.out"
diff "$TMP/on-whole.out" "$TMP/keep-less.out" >"$TMP/keep-diff" || { cat "$TMP/keep-diff" >&2; die "keep: the render differs from on in more than its env"; }
ok "keep: off (absent, false, null) renders the same bytes; on adds only WARDYN_K8S_AGENT_SANDBOX_KEEP"

# Keep's two admission policies render with k8s.enabled: one per kind, each selected on wardynd's identity, Deny on the runs namespace.
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and (.metadata.name | test("keep-"))) | .metadata.name' "$TMP/key-absent.out" | sort | tr '\n' ' ')" == "default-r-wardyn-d27981bd-keep-endpoints default-r-wardyn-d27981bd-keep-service " ]] \
  || die "keep: not exactly the policies default-r-wardyn-d27981bd-keep-service and default-r-wardyn-d27981bd-keep-endpoints"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicyBinding" and (.metadata.name | test("keep-"))) | .metadata.name' "$TMP/key-absent.out" | sort | tr '\n' ' ')" == "default-r-wardyn-d27981bd-keep-endpoints default-r-wardyn-d27981bd-keep-service " ]] \
  || die "keep: not exactly the bindings default-r-wardyn-d27981bd-keep-service and default-r-wardyn-d27981bd-keep-endpoints"
for n in keep-service keep-endpoints; do
  [[ "$(y "select(.kind == \"ValidatingAdmissionPolicy\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\") | .spec.matchConditions[0].expression" "$TMP/key-absent.out")" == "request.userInfo.username == 'system:serviceaccount:default:wardyn-byo'" ]] \
    || die "keep: the $n match condition is not wardynd's authenticated identity"
  [[ "$(y "select(.kind == \"ValidatingAdmissionPolicyBinding\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\") | .spec.policyName + \" \" + (.spec.validationActions | join(\",\"))" "$TMP/key-absent.out")" == "default-r-wardyn-d27981bd-$n Deny" ]] \
    || die "keep: the $n binding is not Deny for its policy"
done
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-keep-service") | .spec.matchConstraints.resourceRules[] | .resources | join(",")' "$TMP/key-absent.out")" == "services" ]] \
  || die "keep: the keep-service policy does not match services only"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-keep-endpoints") | .spec.matchConstraints.resourceRules[] | .resources | join(",")' "$TMP/key-absent.out")" == "endpointslices" ]] \
  || die "keep: the keep-endpoints policy does not match endpointslices only"
# The whole-document compare above leaves these four documents out, so each is read field by field here: its
# apiVersion, the number of keys at each level, and every value but the common labels.
for n in keep-service keep-endpoints; do
  case "$n" in
    keep-service)
      rule='{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE","UPDATE","DELETE"],"resources":["services"]}'
      expr="request.operation == 'DELETE' ? oldObject.metadata.name.startsWith('wardyn-proxy-svc-') : (object.metadata.name.startsWith('wardyn-proxy-svc-') && object.spec.type == 'ClusterIP' && (!has(object.spec.selector) || size(object.spec.selector) == 0) && (!has(object.spec.externalIPs) || size(object.spec.externalIPs) == 0))"
      msg="wardynd may make, change or delete only a run's own ClusterIP Service, with no selector and no external IPs" ;;
    keep-endpoints)
      rule='{"apiGroups":["discovery.k8s.io"],"apiVersions":["v1"],"operations":["CREATE","UPDATE","DELETE"],"resources":["endpointslices"]}'
      expr="(request.operation == 'CREATE' || (has(oldObject.metadata.labels) && 'kubernetes.io/service-name' in oldObject.metadata.labels && oldObject.metadata.labels['kubernetes.io/service-name'].startsWith('wardyn-proxy-svc-'))) && (request.operation == 'DELETE' || (has(object.metadata.labels) && 'kubernetes.io/service-name' in object.metadata.labels && object.metadata.labels['kubernetes.io/service-name'].startsWith('wardyn-proxy-svc-')))"
      msg="wardynd may write or delete EndpointSlices only for a run's own Service" ;;
  esac
  kp="select(.kind == \"ValidatingAdmissionPolicy\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\")"
  kb="select(.kind == \"ValidatingAdmissionPolicyBinding\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\")"
  [[ "$(y "$kp | [.apiVersion, (. | length), (.metadata | length), .spec.failurePolicy, (.spec | length), (.spec.matchConstraints | length), (.spec.matchConstraints.resourceRules | length), (.spec.matchConditions | length), (.spec.matchConditions[0] | length), .spec.matchConditions[0].name, (.spec.validations | length), (.spec.validations[0] | length)] | join(\",\")" "$TMP/key-absent.out")" == "admissionregistration.k8s.io/v1,4,2,Fail,4,1,1,1,2,requested-by-wardynd,1,2" ]] \
    || die "keep: the $n policy is not v1, fail-closed, with exactly one resource rule, one match condition and one validation"
  [[ "$(y -o=json -I=0 "$kp | .spec.matchConstraints.resourceRules[0]" "$TMP/key-absent.out")" == "$rule" ]] \
    || die "keep: the $n policy's resource rule is not exactly v1 CREATE, UPDATE and DELETE on its one resource"
  [[ "$(y "$kp | .spec.validations[0].expression" "$TMP/key-absent.out")" == "$expr" ]] || die "keep: the $n validation is not the expected expression"
  [[ "$(y "$kp | .spec.validations[0].message" "$TMP/key-absent.out")" == "$msg" ]] || die "keep: the $n validation message changed"
  [[ "$(y "$kb | [.apiVersion, (. | length), (.metadata | length)] | join(\",\")" "$TMP/key-absent.out")" == "admissionregistration.k8s.io/v1,4,2" ]] \
    || die "keep: the $n binding is not v1 with only a name and labels"
  [[ "$(y -o=json -I=0 "$kb | .spec" "$TMP/key-absent.out")" == "{\"policyName\":\"default-r-wardyn-d27981bd-$n\",\"validationActions\":[\"Deny\"],\"matchResources\":{\"namespaceSelector\":{\"matchLabels\":{\"kubernetes.io/metadata.name\":\"wardyn-runs\"}}}}" ]] \
    || die "keep: the $n binding is not exactly Deny for its policy on the runs namespace"
done
keepdocs='select((.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") and (.metadata.name | test("-keep-(service|endpoints)$")))'
y "$keepdocs" "$TMP/key-absent.out" >"$TMP/keepdocs-k8s"
for f in on keep-false keep-null keep; do
  y "$keepdocs" "$TMP/$f.out" | diff "$TMP/keepdocs-k8s" - >/dev/null || die "keep policies differ between the k8s-on render and $f"
done
render "${BASAL[@]}" >"$TMP/k8s-off.out"
if grep -q 'keep-service\|keep-endpoints' "$TMP/k8s-off.out"; then die "keep policy rendered with k8s.enabled=false"; fi
ok "keep: two policies and two bindings, one kind each, on wardynd's identity, bounding deletes; the same whatever the backend; none with k8s off"

# The render-time refusal: the keep policies need Kubernetes 1.30 (a k8s-off render is never refused).
refused "k8s on for Kubernetes 1.29" "needs Kubernetes 1.30 or later" -f "$ALLON" --kube-version 1.29.0
render -f "$ALLON" --kube-version 1.30.0 >"$TMP/k130.out" || die "k8s on for Kubernetes 1.30: refused, want a render"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and (.metadata.name | test("-keep-(service|endpoints)$"))) | .metadata.name' "$TMP/k130.out" | sort | tr '\n' ' ')" == "default-r-wardyn-d27981bd-keep-endpoints default-r-wardyn-d27981bd-keep-service " ]] \
  || die "k8s on for Kubernetes 1.30: not both keep policies"
render "${BASAL[@]}" --kube-version 1.29.0 >/dev/null || die "k8s off for Kubernetes 1.29: refused, want a render"
ok "k8s on: refused below Kubernetes 1.30, renders both policies at 1.30; k8s off renders at 1.29"

# Nothing else changed: the added lines are the rule, the verb, the env and the two policy objects.
diff "$TMP/key-absent.out" "$TMP/on.out" | grep '^<' | grep -v 'verbs: \["create", "get", "list", "watch", "delete", "deletecollection"\]' \
  | grep -v -e '^< *$' -e '^< # Source:' >"$TMP/removed" || true
[[ ! -s "$TMP/removed" ]] || { cat "$TMP/removed" >&2; die "on: the backend removed or changed lines other than the pods verbs"; }
ok "on: the diff to off only adds lines (apart from the pods verb list)"

# The policy: present only when on. This test reads the rendered CEL as text; it cannot evaluate it. The
# decisions it must reach (kind job cases) are listed in the comment block below.
#   admitted: controller identity, gate + Sandbox owner + empty nodeName
#   denied:   controller identity, gate and owner reference both removed by a hook
#   denied:   controller identity, gate kept, spec.nodeName set
#   denied:   controller identity, owner kept, gate removed
#   not selected: any other identity (wardynd's proxy and canary pods, kubectl), whatever the pod holds
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and (.metadata.name | test("-keep-(service|endpoints)$") | not)) | .metadata.name' "$TMP/on.out" | sort | tr '\n' ' ')" == "default-r-wardyn-d27981bd-sandbox-pod-gate default-r-wardyn-d27981bd-sandbox-pod-ungate " ]] \
  || die "on: no ValidatingAdmissionPolicy default-r-wardyn-d27981bd-sandbox-pod-gate"
vap='select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-sandbox-pod-gate")'
[[ "$(y "$vap | .spec.failurePolicy" "$TMP/on.out")" == "Fail" ]] || die "on: the policy does not fail closed"
[[ "$(y "$vap | .spec.matchConstraints.resourceRules[0] | [.apiGroups[0], .apiVersions[0], .operations[0], .resources[0]] | join(\",\")" "$TMP/on.out")" == ",v1,CREATE,pods" ]] \
  || die "on: the policy does not match pod CREATE only"
# Selection: the authenticated requester alone. A pod field in a match condition is one a hook can remove.
[[ "$(y "$vap | .spec.matchConditions | length" "$TMP/on.out")" == 1 ]] || die "on: not exactly one match condition"
[[ "$(y "$vap | .spec.matchConditions[0].expression" "$TMP/on.out")" == "request.userInfo.username == 'system:serviceaccount:agent-sandbox-system:agent-sandbox-controller'" ]] \
  || die "on: the match condition is not the controller's authenticated identity alone"
conds="$(y "$vap | .spec.matchConditions[].expression" "$TMP/on.out")"
[[ "$conds" != *object.* ]] || die "on: a match condition reads the pod, which an admission hook can rewrite"
# Validation: each field a hook could remove, checked after mutation.
[[ "$(y "$vap | .spec.validations | length" "$TMP/on.out")" == 3 ]] || die "on: not exactly three validations"
[[ "$(y "$vap | .spec.validations[0].expression" "$TMP/on.out")" == "has(object.spec.schedulingGates) && object.spec.schedulingGates.exists(g, g.name == 'wardyn.dev/verify')" ]] \
  || die "on: validation 0 is not the wardyn.dev/verify gate"
[[ "$(y "$vap | .spec.validations[1].expression" "$TMP/on.out")" == "has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, o.kind == 'Sandbox' && o.apiVersion.startsWith('agents.x-k8s.io/'))" ]] \
  || die "on: validation 1 is not the Sandbox owner reference"
[[ "$(y "$vap | .spec.validations[2].expression" "$TMP/on.out")" == "!has(object.spec.nodeName) || object.spec.nodeName == ''" ]] \
  || die "on: validation 2 is not an empty nodeName"
bind='select(.kind == "ValidatingAdmissionPolicyBinding" and .spec.policyName == "default-r-wardyn-d27981bd-sandbox-pod-gate")'
[[ "$(y "$bind | .spec.policyName + \" \" + .spec.validationActions[0] + \" \" + .spec.matchResources.namespaceSelector.matchLabels[\"kubernetes.io/metadata.name\"]" "$TMP/on.out")" == "default-r-wardyn-d27981bd-sandbox-pod-gate Deny wardyn-runs" ]] \
  || die "on: the binding is not Deny on the runs namespace for the policy"
ok "on: policy selects on the controller identity alone; gate, Sandbox owner and empty nodeName are validations; Deny, runs namespace"

# The ungate policy (UPDATE). Rendered CEL text only. The decisions the kind job must reach:
#   admitted: wardynd's identity removes the gate, nothing else in the write changed
#   denied:   wardynd's identity removes the gate and the same write changes a label (wardyn.component)
#   denied:   wardynd's identity removes the gate and the same write changes a container or init container image
#   denied:   wardynd's identity removes the gate and the same write changes spec.nodeSelector, spec.affinity or an annotation
#   denied:   wardynd's identity removes the gate and the same write sets spec.nodeName, changes tolerations,
#             activeDeadlineSeconds or owner references, or adds an ephemeral container
#   denied:   any other identity (the controller's included) removes the gate
#   denied:   the gate removed from a pod with no Sandbox owner
#   not selected: an UPDATE of a pod whose stored object holds no wardyn.dev/verify gate
un='select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-sandbox-pod-ungate")'
[[ "$(y "$un | .spec.failurePolicy" "$TMP/on.out")" == "Fail" ]] || die "on: the ungate policy does not fail closed"
[[ "$(y "$un | .spec.matchConstraints.resourceRules[0] | [.operations[0], .resources[0], (.operations | length), (.resources | length)] | join(\",\")" "$TMP/on.out")" == "UPDATE,pods,1,1" ]] \
  || die "on: the ungate policy does not match pod UPDATE (main resource) only"
[[ "$(y "$un | .spec.matchConditions | length" "$TMP/on.out")" == 1 ]] || die "on: not exactly one ungate match condition"
[[ "$(y "$un | .spec.matchConditions[0].expression" "$TMP/on.out")" == "has(oldObject.spec.schedulingGates) && oldObject.spec.schedulingGates.exists(g, g.name == 'wardyn.dev/verify')" ]] \
  || die "on: the ungate policy does not select on the STORED pod holding the gate (oldObject alone)"
[[ "$(y "$un | .spec.validations | length" "$TMP/on.out")" == 3 ]] || die "on: not exactly three ungate validations"
[[ "$(y "$un | .spec.validations[0].expression" "$TMP/on.out")" == "variables.gateHeld || request.userInfo.username == 'system:serviceaccount:default:wardyn-byo'" ]] \
  || die "on: a gate removal is not restricted to wardynd's own identity"
[[ "$(y "$un | .spec.validations[1].expression" "$TMP/on.out")" == "variables.gateHeld || (has(oldObject.metadata.ownerReferences) && oldObject.metadata.ownerReferences.exists(o, o.kind == 'Sandbox' && o.apiVersion.startsWith('agents.x-k8s.io/')))" ]] \
  || die "on: a gate removal from a pod with no Sandbox owner is not denied"
[[ "$(y "$un | .spec.validations[2].expression" "$TMP/on.out")" == "variables.gateHeld || variables.unchanged" ]] \
  || die "on: a gate removal is not held to variables.unchanged"
[[ "$(y "$un | .spec.variables[0].expression" "$TMP/on.out")" == "has(object.spec.schedulingGates) && object.spec.schedulingGates.exists(g, g.name == 'wardyn.dev/verify')" ]] \
  || die "on: variables.gateHeld is not the gate on the new object"
unchanged="$(y "$un | .spec.variables[1].expression" "$TMP/on.out")"
for tok in 'oldObject.metadata.labels == object.metadata.labels' 'oldObject.metadata.ownerReferences == object.metadata.ownerReferences' \
  'oldObject.spec.containers.map(c, c.image) == object.spec.containers.map(c, c.image)' \
  'oldObject.spec.initContainers.map(c, c.image) == object.spec.initContainers.map(c, c.image)' \
  'oldObject.spec.tolerations == object.spec.tolerations' 'oldObject.spec.nodeSelector == object.spec.nodeSelector' \
  'oldObject.spec.affinity == object.spec.affinity' 'oldObject.metadata.annotations == object.metadata.annotations' 'oldObject.spec.activeDeadlineSeconds == object.spec.activeDeadlineSeconds' \
  "object.spec.nodeName == ''" 'size(object.spec.ephemeralContainers) == 0'; do
  [[ "$unchanged" == *"$tok"* ]] || die "on: variables.unchanged does not compare: $tok"
done
[[ "$(y "$un | .spec.variables | length" "$TMP/on.out")" == 2 ]] || die "on: the ungate policy has other variables than gateHeld and unchanged"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicyBinding" and .spec.policyName == "default-r-wardyn-d27981bd-sandbox-pod-ungate") | .spec.validationActions[0] + " " + .spec.matchResources.namespaceSelector.matchLabels["kubernetes.io/metadata.name"]' "$TMP/on.out")" == "Deny wardyn-runs" ]] \
  || die "on: the ungate binding is not Deny on the runs namespace"
[[ "$(grep -c '^kind: ValidatingAdmissionPolic' "$TMP/on.out")" == 8 ]] || die "on: not exactly the backend's two policies and two bindings plus keep's"
ok "on: ungate policy selects on the stored gate; only wardynd removes it; labels, annotations, owners, images, tolerations, nodeSelector, affinity, deadline, node, ephemeral containers unchanged"

# The controller identity is a value, and may not be wardynd's own ServiceAccount.
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.controller.namespace=as-sys --set k8s.agentSandbox.controller.serviceAccount=ctl >"$TMP/ctl.out"
[[ "$(y "$vap | .spec.matchConditions[0].expression" "$TMP/ctl.out")" == "request.userInfo.username == 'system:serviceaccount:as-sys:ctl'" ]] \
  || die "on: controller.namespace and .serviceAccount do not reach the match condition"
ok "on: the controller identity values reach the match condition"
refused "controller identity is wardynd's own ServiceAccount" "is wardynd's own ServiceAccount" -f "$ALLON" --set k8s.agentSandbox.enabled=true \
  --set k8s.agentSandbox.controller.namespace=default --set k8s.agentSandbox.controller.serviceAccount=wardyn-byo -n default
refused "controller identity with a quote in it" "must be Kubernetes names" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set "k8s.agentSandbox.controller.serviceAccount=x' || true || '"
refused "keep without the backend" "k8s.agentSandbox.keep.enabled needs k8s.agentSandbox.enabled=true" -f "$ALLON" --set k8s.agentSandbox.keep.enabled=true
refused "template without the backend" "k8s.agentSandbox.template needs k8s.agentSandbox.enabled=true" -f "$ALLON" --set k8s.agentSandbox.template=platform

# Keep needs the run Service: wardynd refuses to start with keep on and the run Service off. The chart's own
# WARDYN_K8S_RUN_SERVICE is written last, so only k8s.runService.enabled decides the Service, and keep can be turned on by
# the value, or by WARDYN_K8S_AGENT_SANDBOX_KEEP in env or extraEnv, with or without the backend value (all-on's extraEnv[0] is taken).
refused "keep value with the run Service off" "k8s.agentSandbox.keep.enabled needs k8s.runService.enabled=true" -f "$ALLON" \
  --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.keep.enabled=true --set k8s.runService.enabled=false
KEEPENV=WARDYN_K8S_AGENT_SANDBOX_KEEP
KEEPON="WARDYN_K8S_AGENT_SANDBOX_KEEP is on in env or extraEnv"
refused "keep in extraEnv with the run Service off" "$KEEPON" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false \
  --set "extraEnv[1].name=$KEEPENV" --set-string 'extraEnv[1].value=true'
refused "keep in env with the run Service off" "$KEEPON" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false \
  --set-string "env.$KEEPENV=true"
refused "keep in env with the run Service off, backend by env only" "$KEEPON" -f "$ALLON" --set k8s.runService.enabled=false \
  --set-string "env.$KEEPENV=true" --set-string env.WARDYN_K8S_AGENT_SANDBOX=true
refused "keep in extraEnv, padded and upper case, with the run Service off" "$KEEPON" -f "$ALLON" --set k8s.runService.enabled=false \
  --set "extraEnv[1].name=$KEEPENV" --set-string 'extraEnv[1].value= TRUE '
refused "keep in extraEnv valueFrom with the run Service off" "set through extraEnv valueFrom" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false \
  --set "extraEnv[1].name=$KEEPENV" --set 'extraEnv[1].valueFrom.configMapKeyRef.name=cm' --set 'extraEnv[1].valueFrom.configMapKeyRef.key=k'
refused "keep in extraEnv that is no boolean, run Service off" "which wardynd refuses to start with" -f "$ALLON" --set k8s.runService.enabled=false \
  --set "extraEnv[1].name=$KEEPENV" --set-string 'extraEnv[1].value=banana'
for v in 0 off ' off' ' False '; do
  render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false \
    --set "extraEnv[1].name=$KEEPENV" --set-string "extraEnv[1].value=$v" >/dev/null \
    || die "keep in extraEnv set to '$v' with the run Service off: refused, want a render"
done
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false --set-string "env.$KEEPENV= off" >/dev/null \
  || die "keep in env set to ' off' with the run Service off: refused, want a render"
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.agentSandbox.keep.enabled=true >/dev/null \
  || die "keep on with the run Service on: refused, want a render"
ok "keep with the run Service off is refused whether set by value, env or extraEnv (padded, valueFrom, not a boolean); off spellings render"

# A second render in the release namespace (no runsNamespace) binds that namespace.
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runsNamespace= --set k8s.allowRunsInReleaseNamespace=true -n relns >"$TMP/rel.out"
[[ "$(y "select(.kind == \"ValidatingAdmissionPolicyBinding\" and .spec.policyName == \"relns-r-wardyn-5d07841b-sandbox-pod-gate\") | .spec.matchResources.namespaceSelector.matchLabels[\"kubernetes.io/metadata.name\"]" "$TMP/rel.out")" == "relns" ]] \
  || die "on: with no runsNamespace the binding is not the release namespace"
ok "on: no runsNamespace binds the release namespace"

# Every policy and binding is cluster-scoped, so two releases of one name in two namespaces must render disjoint names, and a
# long namespace or release must still render names of at most 63 characters that end in the same suffix and differ per release.
clnames() { y 'select(.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") | .metadata.name' "$1" | sort -u; }
render -f "$ALLON" --set k8s.agentSandbox.enabled=true -n team-a >"$TMP/ns-a.out"
render -f "$ALLON" --set k8s.agentSandbox.enabled=true -n team-b >"$TMP/ns-b.out"
[[ "$(clnames "$TMP/ns-a.out" | wc -l)" == 4 ]] || die "cluster names: team-a does not render the four names (a binding is named for its policy)"
[[ -z "$(comm -12 <(clnames "$TMP/ns-a.out") <(clnames "$TMP/ns-b.out"))" ]] || die "cluster names: two namespaces render a policy or binding name in common"
[[ "$(clnames "$TMP/ns-a.out" | grep -cx 'team-a-r-wardyn-124794cf-sandbox-pod-gate')" == 1 ]] || die "cluster names: not <namespace>-<fullname>-<hash>-<suffix>"
LONGNS=a-very-long-namespace-name-for-a-team-that-keeps-going
render -f "$ALLON" --set k8s.agentSandbox.enabled=true -n "$LONGNS" >"$TMP/ns-long.out"
helm template r-with-a-second-fairly-long-name "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true -n "$LONGNS" >"$TMP/ns-long2.out"
[[ -z "$(clnames "$TMP/ns-long.out" | awk 'length($0) > 63')" ]] || die "cluster names: a name is over 63 characters"
[[ -z "$(comm -12 <(clnames "$TMP/ns-long.out") <(clnames "$TMP/ns-long2.out"))" ]] || die "cluster names: two long releases render a name in common"
for n in sandbox-pod-gate sandbox-pod-ungate keep-service keep-endpoints; do
  [[ "$(clnames "$TMP/ns-long.out" | grep -c -- "-$n$")" == 1 ]] || die "cluster names: a long name lost its -$n suffix"
done
ok "cluster-scoped names: disjoint across namespaces, at most 63 characters and still suffixed when long"
# A "-" can sit in a namespace or a release name: namespace a-b with release c and namespace a with release b-c both read
# "a-b-c-wardyn", so only the hash of "<namespace>/<fullname>" tells their names apart.
helm template c "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true -n a-b >"$TMP/ns-ab.out"
helm template b-c "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true -n a >"$TMP/ns-ba.out"
[[ "$(clnames "$TMP/ns-ab.out" | wc -l)" == 4 && "$(clnames "$TMP/ns-ba.out" | wc -l)" == 4 ]] || die "cluster names: a hyphenated namespace or release does not render four names"
[[ -z "$(comm -12 <(clnames "$TMP/ns-ab.out") <(clnames "$TMP/ns-ba.out"))" ]] || die "cluster names: namespace a-b with release c shares a name with namespace a and release b-c"
# The same for the pair (team-a, wardyn) and (team, a-wardyn), whose fullnames are "wardyn" and "a-wardyn": both read "team-a-wardyn".
helm template wardyn "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true -n team-a >"$TMP/ns-ta.out"
helm template a-wardyn "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true -n team >"$TMP/ns-tb.out"
[[ "$(clnames "$TMP/ns-ta.out" | wc -l)" == 4 && "$(clnames "$TMP/ns-tb.out" | wc -l)" == 4 ]] || die "cluster names: (team-a, wardyn) or (team, a-wardyn) does not render four names"
[[ -z "$(comm -12 <(clnames "$TMP/ns-ta.out") <(clnames "$TMP/ns-tb.out"))" ]] || die "cluster names: (team-a, wardyn) shares a name with (team, a-wardyn)"
ok "cluster-scoped names: a hyphen in the namespace or the release does not make two releases share a name"

# Refusals, each by its message.
refused "on without k8s.enabled" "k8s.agentSandbox.enabled needs k8s.enabled=true" "${BASAL[@]}" --set k8s.agentSandbox.enabled=true
refused "on with k8s.allowUnenforcedNetPol" "refused with the NetworkPolicy override" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.allowUnenforcedNetPol=true
refused "on with env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL" "refused with the NetworkPolicy override" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set-string env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1
refused "on with extraEnv WARDYN_K8S_ALLOW_UNENFORCED_NETPOL" "refused with the NetworkPolicy override" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set 'extraEnv[0].name=WARDYN_K8S_ALLOW_UNENFORCED_NETPOL' --set-string 'extraEnv[0].value=true'
refused "on with the override from a valueFrom configMapKeyRef" "set through extraEnv valueFrom" -f "$ALLON" --set k8s.agentSandbox.enabled=true \
  --set 'extraEnv[0].name=WARDYN_K8S_ALLOW_UNENFORCED_NETPOL' --set 'extraEnv[0].valueFrom.configMapKeyRef.name=cm' --set 'extraEnv[0].valueFrom.configMapKeyRef.key=k'
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set 'extraEnv[0].name=SOMETHING_ELSE' --set 'extraEnv[0].valueFrom.configMapKeyRef.name=cm' --set 'extraEnv[0].valueFrom.configMapKeyRef.key=k' >/dev/null \
  || die "a valueFrom on an unrelated variable refused an otherwise valid on render"
refused "on with k8s.ackAmbientDefaultDeny" "refused with the NetworkPolicy override k8s.ackAmbientDefaultDeny" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.ackAmbientDefaultDeny=true
refused "on with env.WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY" "refused with the NetworkPolicy override k8s.ackAmbientDefaultDeny" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set-string env.WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1
refused "on with the ack override from a valueFrom configMapKeyRef" "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY is set through extraEnv valueFrom" -f "$ALLON" --set k8s.agentSandbox.enabled=true \
  --set 'extraEnv[0].name=WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY' --set 'extraEnv[0].valueFrom.configMapKeyRef.name=cm' --set 'extraEnv[0].valueFrom.configMapKeyRef.key=k'
render -f "$ALLON" --set k8s.agentSandbox.enabled=true --set-string env.WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=0 >/dev/null \
  || die "an explicit false override refused an otherwise valid on render"
ok "an explicit false override is not refused"
helm lint "$CHART" -f "$ALLON" --set k8s.agentSandbox.enabled=true >/dev/null
ok "helm lint with the backend on"

# The run Service switch (k8s.runService.enabled) and who owns its policies (k8s.admissionPolicies.create, which
# follows k8s.rbac.create unless set).
keepvaps() { y 'select((.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") and (.metadata.name | test("-keep-(service|endpoints)$"))) | .kind + " " + .metadata.name' "$1" | sort | tr '\n' ' '; }
bothvaps="ValidatingAdmissionPolicy default-r-wardyn-d27981bd-keep-endpoints ValidatingAdmissionPolicy default-r-wardyn-d27981bd-keep-service ValidatingAdmissionPolicyBinding default-r-wardyn-d27981bd-keep-endpoints ValidatingAdmissionPolicyBinding default-r-wardyn-d27981bd-keep-service "
svcrulecount() { y "$k8srole | [.rules[] | select((.resources | any_c(. == \"services\" or . == \"endpointslices\")))] | length" "$1" | grep -vx 0 || true; }
runsvcenv() { y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_RUN_SERVICE") | .value' "$1"; }
[[ "$(keepvaps "$TMP/key-absent.out")" == "$bothvaps" ]] || die "defaults: not both run Service policies and both bindings"
[[ "$(runsvcenv "$TMP/key-absent.out")" == "on" ]] || die "defaults: WARDYN_K8S_RUN_SERVICE is not on"
for args in "--set k8s.runService.enabled=true" "--set k8s.runService=null" "--set k8s.admissionPolicies.create=true" "--set k8s.admissionPolicies=null"; do
  # shellcheck disable=SC2086
  render -f "$ALLON" $args >"$TMP/rs-default.out"
  cmp -s "$TMP/key-absent.out" "$TMP/rs-default.out" || die "$args renders differently from the defaults"
done
ok "run Service defaults: both policies and bindings, the Service rules, WARDYN_K8S_RUN_SERVICE=on; explicit defaults and null render the same bytes"

# An upgrade with --reuse-values from a release whose chart had no runService key keeps that chart's defaults, so a
# null enabled survives coalescing: a chart copy without the key stands in for them. It must still mean on.
mkdir -p "$TMP/nokey"
cp -r "$CHART" "$TMP/nokey/"
yq -i 'del(.k8s.runService)' "$TMP/nokey/wardyn/values.yaml"
helm template r "$TMP/nokey/wardyn" -f "$ALLON" --set k8s.rbac.create=false --set k8s.admissionPolicies.create=true \
  --set k8s.runService.enabled=null >"$TMP/nokey.out"
[[ "$(runsvcenv "$TMP/nokey.out")" == "on" ]] || die "null enabled with no chart default: WARDYN_K8S_RUN_SERVICE is not on"
[[ "$(keepvaps "$TMP/nokey.out")" == "$bothvaps" ]] || die "null enabled with no chart default: not both run Service policies and both bindings"
ok "null runService.enabled with no chart default (rc.4 --reuse-values): Service on, both policies and bindings"

render -f "$ALLON" --set k8s.rbac.create=false >"$TMP/norbac.out"
[[ -z "$(keepvaps "$TMP/norbac.out")" ]] || die "rbac.create=false: a run Service policy rendered"
grep -q 'kind: ValidatingAdmissionPolicy' "$TMP/norbac.out" && die "rbac.create=false: a ValidatingAdmissionPolicy rendered"
grep -qE '^kind: (Role|RoleBinding|ClusterRole|ClusterRoleBinding)$' "$TMP/norbac.out" && die "rbac.create=false: RBAC rendered"
render -f "$ALLON" --set k8s.rbac.create=false --kube-version 1.29.0 >/dev/null || die "rbac.create=false for Kubernetes 1.29: refused, want a render"
# An unchanged rc.4 values file with rbac.create=false drops the policies that rc.4 rendered, with the Service still on,
# so the upgrade note must tell that install to set admissionPolicies.create=true first.
[[ "$(runsvcenv "$TMP/norbac.out")" == "on" ]] || die "rbac.create=false: the run Service is off, want it on by default"
grep -q 'set `k8s.admissionPolicies.create=true` before its first upgrade to this release' docs/releases/0.11.md \
  || die "docs/releases/0.11.md no longer tells an rc.4 install with rbac.create=false to set admissionPolicies.create=true before upgrading"
ok "rbac.create=false: no ValidatingAdmissionPolicy, no RBAC, no Kubernetes 1.30 refusal; the upgrade note says to set admissionPolicies.create=true"

render -f "$ALLON" --set k8s.admissionPolicies.create=false >"$TMP/nopol.out"
[[ -z "$(keepvaps "$TMP/nopol.out")" ]] || die "admissionPolicies.create=false with rbac.create=true: a run Service policy rendered"
[[ "$(svcrulecount "$TMP/nopol.out")" == 2 ]] || die "admissionPolicies.create=false: the Service rules are gone, want them kept"
render -f "$ALLON" --set k8s.admissionPolicies.create=false --kube-version 1.29.0 >/dev/null || die "admissionPolicies.create=false for Kubernetes 1.29: refused, want a render"
ok "admissionPolicies.create=false with rbac.create=true: no policy, the Service rules stay, no 1.30 refusal"

render -f "$ALLON" --set k8s.rbac.create=false --set k8s.admissionPolicies.create=true >"$TMP/polnorbac.out"
[[ "$(keepvaps "$TMP/polnorbac.out")" == "$bothvaps" ]] || die "admissionPolicies.create=true with rbac.create=false: not both policies and both bindings"
refused "admissionPolicies.create=true with rbac.create=false for Kubernetes 1.29" "needs Kubernetes 1.30 or later" -f "$ALLON" --set k8s.rbac.create=false --set k8s.admissionPolicies.create=true --kube-version 1.29.0
ok "admissionPolicies.create=true with rbac.create=false: both policies and bindings, refused below 1.30"

for ap in "" "--set k8s.admissionPolicies.create=true" "--set k8s.admissionPolicies.create=false"; do
  # shellcheck disable=SC2086
  render -f "$ALLON" --set k8s.runService.enabled=false $ap >"$TMP/rsoff.out"
  [[ -z "$(keepvaps "$TMP/rsoff.out")" ]] || die "runService.enabled=false $ap: a run Service policy rendered"
  [[ -z "$(svcrulecount "$TMP/rsoff.out")" ]] || die "runService.enabled=false $ap: a services or endpointslices rule rendered"
  grep -q 'endpointslices' "$TMP/rsoff.out" && die "runService.enabled=false $ap: endpointslices named in the render"
  [[ "$(runsvcenv "$TMP/rsoff.out")" == "off" ]] || die "runService.enabled=false $ap: no WARDYN_K8S_RUN_SERVICE=off"
  # shellcheck disable=SC2086
  render -f "$ALLON" --set k8s.runService.enabled=false $ap --kube-version 1.29.0 >/dev/null || die "runService.enabled=false $ap for Kubernetes 1.29: refused, want a render"
done
render -f "$ALLON" --set k8s.runService.enabled=false --set k8s.rbac.create=false --set k8s.admissionPolicies.create=true >"$TMP/rsoff-norbac.out"
[[ -z "$(keepvaps "$TMP/rsoff-norbac.out")" ]] || die "runService.enabled=false with rbac.create=false and admissionPolicies.create=true: a run Service policy rendered"
ok "runService.enabled=false (any admissionPolicies.create): no policy, no Service rules, WARDYN_K8S_RUN_SERVICE=off, no 1.30 refusal"

# MCP servers in their own sandbox get a Service and an EndpointSlice whatever the run Service setting, so the Service
# rules and both policies follow k8s.runService.enabled or MCP own-sandbox (k8s.mcpOwnSandbox.enabled, or
# WARDYN_MCP_OWN_SANDBOX on in env or extraEnv, or set there through valueFrom or a $(VAR) reference the kubelet expands).
# extraEnv[1]: the all-on values file already holds extraEnv[0], and --set merges into it.
mcpall() { y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_MCP_OWN_SANDBOX") | .value' "$1" | tr '\n' ' '; }
svcrules() { y -o=json -I=0 "$k8srole | .rules[] | select((.resources | any_c(. == \"services\" or . == \"endpointslices\")))" "$1"; }
svcrules "$TMP/key-absent.out" >"$TMP/svcrules-default"
[[ -z "$(mcpall "$TMP/key-absent.out")" ]] || die "defaults: WARDYN_MCP_OWN_SANDBOX rendered, want none (off, as in wardynd)"
for args in "--set k8s.mcpOwnSandbox.enabled=true" "--set-string env.WARDYN_MCP_OWN_SANDBOX=on" \
  "--set extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX --set-string extraEnv[1].value=true" \
  "--set extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX --set extraEnv[1].valueFrom.configMapKeyRef.name=cm --set extraEnv[1].valueFrom.configMapKeyRef.key=k" \
  "--set-string env.WARDYN_MCP_OWN_SANDBOX=\$(OTHER_VAR)" \
  "--set extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX --set-string extraEnv[1].value=\$(OTHER_VAR)"; do
  for ap in "" "--set k8s.rbac.create=false --set k8s.admissionPolicies.create=true"; do
    # shellcheck disable=SC2086
    render -f "$ALLON" --set k8s.runService.enabled=false $args $ap >"$TMP/mcp.out"
    [[ "$(keepvaps "$TMP/mcp.out")" == "$bothvaps" ]] || die "runService off, $args $ap: not both Service policies and both bindings"
    [[ "$(runsvcenv "$TMP/mcp.out")" == "off" ]] || die "runService off, $args $ap: WARDYN_K8S_RUN_SERVICE is not off"
    if [[ -z "$ap" ]]; then
      svcrules "$TMP/mcp.out" | cmp -s - "$TMP/svcrules-default" || die "runService off, $args: the Service rules are not the defaults' two"
    fi
  done
  # shellcheck disable=SC2086
  refused "runService off, $args, Kubernetes 1.29" "needs Kubernetes 1.30 or later" -f "$ALLON" --set k8s.runService.enabled=false $args --kube-version 1.29.0
done
render -f "$ALLON" --set k8s.runService.enabled=false --set k8s.mcpOwnSandbox.enabled=true \
  --set 'extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX' --set-string 'extraEnv[1].value=off' >"$TMP/mcp-value.out"
[[ "$(mcpall "$TMP/mcp-value.out")" == "true " ]] || die "mcpOwnSandbox.enabled=true over extraEnv off: want one entry true, got: $(mcpall "$TMP/mcp-value.out")"
render -f "$ALLON" --set k8s.runService.enabled=false --set 'extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX' --set-string 'extraEnv[1].value=true' >"$TMP/mcp-lit.out"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_MCP_OWN_SANDBOX") | .value + " " + (has("valueFrom") | tostring)' "$TMP/mcp-lit.out")" == "true false" ]] \
  || die "extraEnv WARDYN_MCP_OWN_SANDBOX=true: not one literal entry with no valueFrom"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_OIDC_CLIENT_SECRET") | has("valueFrom")' "$TMP/mcp-lit.out")" == "true" ]] \
  || die "extraEnv[1]: the all-on values file's extraEnv[0] was overwritten"
render -f "$ALLON" --set k8s.runService.enabled=false --set-string env.WARDYN_MCP_OWN_SANDBOX=on >"$TMP/mcp-env.out"
[[ "$(mcpall "$TMP/mcp-env.out")" == "on " ]] || die "env WARDYN_MCP_OWN_SANDBOX=on with the value off: want the env entry alone, got: $(mcpall "$TMP/mcp-env.out")"
ok "runService off with MCP own-sandbox on (value, env, extraEnv, valueFrom): both policies and bindings, the two Service rules, refused below 1.30"

render -f "$ALLON" --set k8s.runService.enabled=false --set k8s.mcpOwnSandbox.enabled=true --set k8s.admissionPolicies.create=false >"$TMP/mcp-nopol.out"
[[ -z "$(keepvaps "$TMP/mcp-nopol.out")" ]] || die "runService off, MCP own-sandbox on, admissionPolicies.create=false: a Service policy rendered"
[[ "$(svcrulecount "$TMP/mcp-nopol.out")" == 2 ]] || die "runService off, MCP own-sandbox on, admissionPolicies.create=false: the Service rules are gone, want them kept"
ok "runService off with MCP own-sandbox on and admissionPolicies.create=false: the Service rules, no policy"

for args in "--set k8s.mcpOwnSandbox.enabled=false" "--set k8s.mcpOwnSandbox=null" "--set-string env.WARDYN_MCP_OWN_SANDBOX=off" \
  "--set extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX --set-string extraEnv[1].value=false" \
  "--set extraEnv[1].name=WARDYN_MCP_OWN_SANDBOX --set-string extraEnv[1].value=off"; do
  # shellcheck disable=SC2086
  render -f "$ALLON" --set k8s.runService.enabled=false $args >"$TMP/mcp-off.out"
  [[ -z "$(keepvaps "$TMP/mcp-off.out")" ]] || die "runService off, $args: a Service policy rendered"
  [[ -z "$(svcrulecount "$TMP/mcp-off.out")" ]] || die "runService off, $args: a services or endpointslices rule rendered"
  [[ "$(mcpall "$TMP/mcp-off.out")" != "true " ]] || die "runService off, $args: the chart wrote WARDYN_MCP_OWN_SANDBOX=true"
done
ok "runService off and MCP own-sandbox off: no policy, no Service rules"

render -f "$ALLON" --set k8s.mcpOwnSandbox.enabled=true >"$TMP/mcp-rson.out"
[[ "$(keepvaps "$TMP/mcp-rson.out")" == "$bothvaps" ]] || die "runService on, MCP own-sandbox on: not both Service policies and both bindings"
svcrules "$TMP/mcp-rson.out" | cmp -s - "$TMP/svcrules-default" || die "runService on, MCP own-sandbox on: the Service rules are not the defaults' two"
[[ "$(runsvcenv "$TMP/mcp-rson.out")" == "on" ]] || die "runService on, MCP own-sandbox on: WARDYN_K8S_RUN_SERVICE is not on"
[[ "$(mcpall "$TMP/mcp-rson.out")" == "true " ]] || die "runService on, MCP own-sandbox on: want one WARDYN_MCP_OWN_SANDBOX=true"
render -f "$ALLON" --set k8s.mcpOwnSandbox=null >"$TMP/mcp-null.out"
cmp -s "$TMP/key-absent.out" "$TMP/mcp-null.out" || die "mcpOwnSandbox=null renders differently from the defaults"
refused "mcpOwnSandbox.enabled as the string true" "k8s.mcpOwnSandbox.enabled must be true or false, got true (string)" -f "$ALLON" --set-string k8s.mcpOwnSandbox.enabled=true
ok "runService on: both policies and the Service rules as before, with MCP own-sandbox on or off; a string value is refused"

# A string for either switch is refused, not read as a default or as truthy; null still takes the default.
refused "admissionPolicies.create as the string true" "k8s.admissionPolicies.create must be true or false, got true (string)" -f "$ALLON" --set k8s.rbac.create=false --set-string k8s.admissionPolicies.create=true
refused "runService.enabled as the string false" "k8s.runService.enabled must be true or false, got false (string)" -f "$ALLON" --set-string k8s.runService.enabled=false
render -f "$ALLON" --set k8s.admissionPolicies.create=null --set k8s.runService.enabled=null >"$TMP/nulls.out" || die "null switches: refused, want a render"
cmp -s "$TMP/key-absent.out" "$TMP/nulls.out" || die "null switches render differently from the defaults"
ok "a string for admissionPolicies.create or runService.enabled is refused; null takes the default"

# The chart's WARDYN_K8S_RUN_SERVICE replaces an env or extraEnv entry of the same name, whichever way the Service goes.
runsvcall() { y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_K8S_RUN_SERVICE") | .value' "$1" | tr '\n' ' '; }
for rs in true false; do
  want=on; [[ $rs == false ]] && want=off
  render -f "$ALLON" --set k8s.runService.enabled=$rs --set-string env.WARDYN_K8S_RUN_SERVICE=off >"$TMP/rsenv.out"
  [[ "$(runsvcall "$TMP/rsenv.out")" == "$want " ]] || die "runService.enabled=$rs with env WARDYN_K8S_RUN_SERVICE=off: want one entry $want, got: $(runsvcall "$TMP/rsenv.out")"
  render -f "$ALLON" --set k8s.runService.enabled=$rs --set 'extraEnv[0].name=WARDYN_K8S_RUN_SERVICE' --set-string 'extraEnv[0].value=off' >"$TMP/rsxe.out"
  [[ "$(runsvcall "$TMP/rsxe.out")" == "$want " ]] || die "runService.enabled=$rs with extraEnv WARDYN_K8S_RUN_SERVICE=off: want one entry $want, got: $(runsvcall "$TMP/rsxe.out")"
done
ok "WARDYN_K8S_RUN_SERVICE is rendered once, from k8s.runService.enabled, over an env or extraEnv entry"

# The agent-sandbox pod policies keep their own Kubernetes 1.30 check when the run Service policies do not render.
refused "backend on, run Service off, Kubernetes 1.29" "k8s.agentSandbox.enabled needs Kubernetes 1.30 or later" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.runService.enabled=false --kube-version 1.29.0
refused "backend on, admissionPolicies.create=false, Kubernetes 1.29" "k8s.agentSandbox.enabled needs Kubernetes 1.30 or later" -f "$ALLON" --set k8s.agentSandbox.enabled=true --set k8s.admissionPolicies.create=false --kube-version 1.29.0
render -f "$ALLON" --set k8s.rbac.create=false --set k8s.runService.enabled=false --kube-version 1.29.0 >"$TMP/both-off.out" \
  || die "rbac.create=false, run Service off, backend off, Kubernetes 1.29: refused, want a render"
grep -q 'admissionregistration' "$TMP/both-off.out" && die "rbac.create=false, run Service off, backend off: an admission object rendered"
ok "backend on below 1.30 is refused without the run Service policies; with both off nothing admission renders at 1.29"

# helm template does not render NOTES, so read the source, as test-helm-runnerd.sh does.
grep -A4 'not (include "wardyn.runServicePolicies" .)' "$CHART/templates/NOTES.txt" | grep 'The platform team must apply equivalent policies' >/dev/null \
  || die "NOTES no longer name the equivalent policies when the Service is on and the chart does not render them"
grep -A9 'not (include "wardyn.runServicePolicies" .)' "$CHART/templates/NOTES.txt" | grep 'give all four objects names other than the chart' >/dev/null \
  || die "NOTES no longer tell an existing release to give the platform team's policies their own names"
ok "NOTES: the platform team applies equivalent policies under its own names when the chart does not render them"

# extraEnv[0] is the all-on file's own OIDC entry, so these cases use index 1.
# WARDYN_START_AFTER_READBACK: pods patch renders only for `on` or a value the chart cannot read.
podsverbs() { y "$role | .rules[] | select(.resources[0] == \"pods\" and (.apiGroups[0] == \"\")) | .verbs | join(\",\")" "$1" | head -1; }
readback() { # <label> <want: patch|none> <helm args...>
  local label="$1" want="$2" got
  shift 2
  render -f "$ALLON" "$@" >"$TMP/rb.out" || die "readback $label: refused, want a render"
  got=none; [[ "$(podsverbs "$TMP/rb.out")" == *,patch ]] && got=patch
  [[ "$got" == "$want" ]] || die "readback $label: pods patch is $got, want $want"
}
readback "unset" none
readback "env on" patch --set-string env.WARDYN_START_AFTER_READBACK=on
readback "env off" none --set-string env.WARDYN_START_AFTER_READBACK=off
readback "env empty" none --set-string env.WARDYN_START_AFTER_READBACK=
readback "env true" none --set-string env.WARDYN_START_AFTER_READBACK=true
readback "env 1" none --set-string env.WARDYN_START_AFTER_READBACK=1
readback "env yes" none --set-string env.WARDYN_START_AFTER_READBACK=yes
readback "env ON" none --set-string env.WARDYN_START_AFTER_READBACK=ON
readback "env padded" none --set-string 'env.WARDYN_START_AFTER_READBACK= on '
readback "extraEnv on" patch --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set-string 'extraEnv[1].value=on'
readback "extraEnv off" none --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set-string 'extraEnv[1].value=off'
readback "extraEnv valueFrom" patch --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set 'extraEnv[1].valueFrom.configMapKeyRef.name=c' --set 'extraEnv[1].valueFrom.configMapKeyRef.key=k'
readback 'extraEnv $(VAR) reference' patch --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set-string 'extraEnv[1].value=$(MODE)'
readback "extraEnv last wins, on then off" none --set-string env.WARDYN_START_AFTER_READBACK=on --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set-string 'extraEnv[1].value=off'
readback "extraEnv last wins, off then on" patch --set-string env.WARDYN_START_AFTER_READBACK=off --set 'extraEnv[1].name=WARDYN_START_AFTER_READBACK' --set-string 'extraEnv[1].value=on'
readback "another name" none --set 'extraEnv[1].name=WARDYN_OTHER' --set-string 'extraEnv[1].value=on'
readback "agent-sandbox on, readback off" patch --set k8s.agentSandbox.enabled=true --set-string env.WARDYN_START_AFTER_READBACK=off
ok "WARDYN_START_AFTER_READBACK: pods patch for exactly on or an unreadable value, in env or extraEnv (last wins); none otherwise"
