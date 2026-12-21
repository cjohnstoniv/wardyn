#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-helm-pod-adoption.sh — k8s.adoption.namespaces names the namespaces whose pods Wardyn holds at admission. It
# must cost nothing while empty and render the whole set when set. Asserts on rendered output:
#   - the default render (key absent, empty list, null) carries no -adoption- object, no k8s-adoption Role, no
#     WARDYN_K8S_ADOPTION_* env and no namespaces rule in the ClusterRole;
#   - with namespaces [team-a] the four policies and four bindings render (-adoption-pod-create, -pod-ungate,
#     -pod-released, -netpol), each binding selects team-a on kubernetes.io/metadata.name with Deny, and a Role and a
#     RoleBinding named <fullname>-k8s-adoption render in team-a with no exec, attach, Secrets, Services or Events;
#   - the ClusterRole carries `get` on namespaces with the governed list as resourceNames, even with
#     k8s.readNamespaceLabels off, and `get` on the policies and bindings by their four names;
#   - WARDYN_K8S_ADOPTION_NAMESPACES (comma-joined) and WARDYN_K8S_ADOPTION_POLICY_PREFIX render once each, over an env
#     or extraEnv entry of the same name;
#   - the first message of -adoption-pod-create equals the Go constant msgAdoptionCreateRefused once
#     internal/runner/k8s/adoption.go exists, and the literal below until then;
#   - -adoption-pod-released matches the pod subresources and has no policy-level match condition, so the ephemeral
#     container and resize refusals hold for a held pod too; it freezes labels whole, annotations under wardyn.dev/, and the
#     network attachment annotation prefixes the verifier refuses (internal/runner/k8s/adoption_verify.go);
#   - each refusal names its fix: not a DNS-1123 label, a duplicate, the runs namespace, the release namespace,
#     Kubernetes 1.29, k8s.rbac.create=false.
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
# The first validation message of -adoption-pod-create; the Go side is msgAdoptionCreateRefused.
MSG='a pod created in a Wardyn governed namespace must carry the wardyn.dev/adopt scheduling gate'
GOFILE=internal/runner/k8s/adoption.go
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
# Every marker the feature may add: none may appear in an off render.
absent() { # <label> <render file>
  if grep -qE -- '-adoption-|k8s-adoption|WARDYN_K8S_ADOPTION' "$2"; then
    grep -nE -- '-adoption-|k8s-adoption|WARDYN_K8S_ADOPTION' "$2" >&2
    die "$1: an off render carries an adoption marker"
  fi
  [[ "$(y 'select(.kind == "ClusterRole") | .rules[] | select(.resourceNames != null and .resources[0] == "namespaces") | .resourceNames[]' "$2")" != *team-a* ]] \
    || die "$1: the ClusterRole names a governed namespace"
}

# The all-on values file is the render that has the Role, ClusterRole and Deployment env.
render -f "$ALLON" >"$TMP/default.out"
# --set-json, not --set '{}': current helm reads '{}' as a list holding one empty string.
render -f "$ALLON" --set-json 'k8s.adoption.namespaces=[]' >"$TMP/empty.out"
render -f "$ALLON" --set k8s.adoption=null >"$TMP/null.out"
cmp -s "$TMP/default.out" "$TMP/empty.out" || die "an empty list renders differently from the default"
cmp -s "$TMP/default.out" "$TMP/null.out" || die "an explicit null renders differently from the default (--reuse-values from a release without the key)"
grep -qx 'kind: Role' "$TMP/default.out" && grep -q 'name: WARDYN_RUNNER' "$TMP/default.out" \
  || die "the all-on render has no k8s Role or env: the absence checks would pass on nothing"
absent "default k8s-on render" "$TMP/default.out"
render -f "$REUSE" "${BASAL[@]}" >"$TMP/reuse.out"
absent "0.8.5 reuse-values render" "$TMP/reuse.out"
ok "off (absent, empty, null, 0.8.5 reuse-values): no adoption object, Role, env or ClusterRole rule"

# On, one namespace.
ON=(-f "$ALLON" --set k8s.adoption.namespaces='{team-a}' --kube-version 1.31.0 --api-versions admissionregistration.k8s.io/v1)
render "${ON[@]}" >"$TMP/on.out"
want="default-r-wardyn-d27981bd-adoption-netpol default-r-wardyn-d27981bd-adoption-pod-create default-r-wardyn-d27981bd-adoption-pod-released default-r-wardyn-d27981bd-adoption-pod-ungate "
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and (.metadata.name | test("-adoption-"))) | .metadata.name' "$TMP/on.out" | sort | tr '\n' ' ')" == "$want" ]] \
  || die "on: not exactly the four policies $want"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicyBinding" and (.metadata.name | test("-adoption-"))) | .metadata.name' "$TMP/on.out" | sort | tr '\n' ' ')" == "$want" ]] \
  || die "on: not exactly the four bindings $want"
for n in adoption-netpol adoption-pod-create adoption-pod-released adoption-pod-ungate; do
  b="select(.kind == \"ValidatingAdmissionPolicyBinding\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\")"
  [[ "$(y "$b | .spec.policyName + \" \" + (.spec.validationActions | join(\",\"))" "$TMP/on.out")" == "default-r-wardyn-d27981bd-$n Deny" ]] \
    || die "on: the $n binding is not Deny for its policy"
  [[ "$(y "$b | .spec.matchResources.namespaceSelector.matchExpressions[0] | .key + \" \" + .operator + \" \" + (.values | join(\",\"))" "$TMP/on.out")" == "kubernetes.io/metadata.name In team-a" ]] \
    || die "on: the $n binding does not select team-a by kubernetes.io/metadata.name"
  [[ "$(y "select(.kind == \"ValidatingAdmissionPolicy\" and .metadata.name == \"default-r-wardyn-d27981bd-$n\") | .spec.failurePolicy" "$TMP/on.out")" == Fail ]] \
    || die "on: the $n policy is not failurePolicy Fail"
done
ok "on: four policies (failurePolicy Fail) and four Deny bindings on team-a"

# The Role and RoleBinding in team-a.
role='select(.kind == "Role" and .metadata.name == "r-wardyn-k8s-adoption")'
[[ "$(y "$role | .metadata.namespace" "$TMP/on.out")" == team-a ]] || die "on: the k8s-adoption Role is not in team-a"
[[ "$(y "select(.kind == \"RoleBinding\" and .metadata.name == \"r-wardyn-k8s-adoption\") | .metadata.namespace + \" \" + .roleRef.name + \" \" + .subjects[0].name" "$TMP/on.out")" == "team-a r-wardyn-k8s-adoption wardyn-byo" ]] \
  || die "on: the k8s-adoption RoleBinding is not team-a, bound to the Role, for wardynd's ServiceAccount"
[[ "$(y -o=json -I=0 "$role | .rules" "$TMP/on.out")" == '[{"apiGroups":[""],"resources":["pods"],"verbs":["get","list","watch","create","patch","delete","deletecollection"]},{"apiGroups":[""],"resources":["configmaps"],"verbs":["get","list","create","delete","deletecollection"]},{"apiGroups":["networking.k8s.io"],"resources":["networkpolicies"],"verbs":["get","list","create","delete","deletecollection"]},{"apiGroups":["cilium.io"],"resources":["ciliumnetworkpolicies"],"verbs":["list"]},{"apiGroups":["crd.projectcalico.org"],"resources":["networkpolicies"],"verbs":["list"]}]' ]] \
  || die "on: the k8s-adoption Role's rules are not exactly pods, configmaps, networkpolicies and list on the Cilium and Calico kinds"
[[ "$(y "$role | [.rules[] | .resources[] | select(. == \"pods/exec\" or . == \"pods/attach\" or . == \"secrets\" or . == \"services\" or . == \"events\" or test(\"^[*]$\"))] | length" "$TMP/on.out" | grep -vx 0 || true)" == "" ]] \
  || die "on: the k8s-adoption Role grants exec, attach, Secrets, Services, Events or a wildcard"
ok "on: Role and RoleBinding in team-a, pods/configmaps/networkpolicies and list on the Cilium and Calico kinds only"

# The ClusterRole.
cr='select(.kind == "ClusterRole") | .rules[]'
[[ "$(y -o=json -I=0 "$cr | select(.resources[0] == \"namespaces\")" "$TMP/on.out")" == '{"apiGroups":[""],"resources":["namespaces"],"resourceNames":["team-a"],"verbs":["get"]}' ]] \
  || die "on: the ClusterRole has no, or a wider, namespaces rule for team-a (k8s.readNamespaceLabels is off in this render)"
[[ "$(y -o=json -I=0 "$cr | select(.apiGroups[0] == \"admissionregistration.k8s.io\")" "$TMP/on.out")" == '{"apiGroups":["admissionregistration.k8s.io"],"resources":["validatingadmissionpolicies","validatingadmissionpolicybindings"],"resourceNames":["default-r-wardyn-d27981bd-adoption-pod-create","default-r-wardyn-d27981bd-adoption-pod-ungate","default-r-wardyn-d27981bd-adoption-pod-released","default-r-wardyn-d27981bd-adoption-netpol"],"verbs":["get"]}' ]] \
  || die "on: the ClusterRole has no, or a wider, rule for the four policies and bindings"
render "${ON[@]}" --set k8s.readNamespaceLabels=true >"$TMP/on-labels.out"
[[ "$(y "$cr | select(.resources[0] == \"namespaces\") | .resourceNames | join(\",\")" "$TMP/on-labels.out" | sort | tr '\n' ' ')" == "team-a wardyn-runs " ]] \
  || die "on with readNamespaceLabels: the namespaces rules are not exactly the governed list and the runs namespace"
render "${ON[@]}" --set k8s.adoption.namespaces='{team-a,team-b}' >"$TMP/on2.out"
[[ "$(y "$cr | select(.resources[0] == \"namespaces\") | .resourceNames | join(\",\")" "$TMP/on2.out")" == "team-a,team-b" ]] \
  || die "on with two namespaces: the ClusterRole list is not team-a,team-b"
[[ "$(y 'select(.kind == "Role" and .metadata.name == "r-wardyn-k8s-adoption") | .metadata.namespace' "$TMP/on2.out" | sort | tr '\n' ' ')" == "team-a team-b " ]] \
  || die "on with two namespaces: not one Role in each"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicyBinding" and .metadata.name == "default-r-wardyn-d27981bd-adoption-netpol") | .spec.matchResources.namespaceSelector.matchExpressions[0].values | join(",")' "$TMP/on2.out")" == "team-a,team-b" ]] \
  || die "on with two namespaces: the binding does not name both"
ok "on: the ClusterRole carries the governed list (readNamespaceLabels off and on) and the four policy names"

# The env, once each, over an env or extraEnv entry of the same name.
envv() { y "select(.kind == \"Deployment\") | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
envn() { y "select(.kind == \"Deployment\") | .spec.template.spec.containers[0].env[].name" "$1" | grep -cx "$2" || true; }
render "${ON[@]}" --set k8s.adoption.namespaces='{team-a,team-b}' --set env.WARDYN_K8S_ADOPTION_NAMESPACES=other \
  --set 'extraEnv[1].name=WARDYN_K8S_ADOPTION_POLICY_PREFIX' --set 'extraEnv[1].value=other' >"$TMP/env.out"
for f in "$TMP/on.out" "$TMP/env.out"; do
  [[ "$(envn "$f" WARDYN_K8S_ADOPTION_NAMESPACES)" == 1 ]] || die "env: WARDYN_K8S_ADOPTION_NAMESPACES does not render once"
  [[ "$(envn "$f" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" == 1 ]] || die "env: WARDYN_K8S_ADOPTION_POLICY_PREFIX does not render once"
  [[ "$(envv "$f" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" == default-r-wardyn-d27981bd ]] || die "env: the policy prefix is not <namespace>-<fullname>-<hash>, default-r-wardyn-d27981bd"
done
[[ "$(envv "$TMP/on.out" WARDYN_K8S_ADOPTION_NAMESPACES)" == team-a ]] || die "env: WARDYN_K8S_ADOPTION_NAMESPACES is not team-a"
[[ "$(envv "$TMP/env.out" WARDYN_K8S_ADOPTION_NAMESPACES)" == team-a,team-b ]] || die "env: the chart's list does not win over an env entry, comma-joined"
ok "env: both names render once, the chart's value over env and extraEnv, namespaces comma-joined"

# The first message of the create policy.
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-adoption-pod-create") | .spec.validations[0].message' "$TMP/on.out")" == "$MSG" ]] \
  || die "the first message of -adoption-pod-create is not the expected sentence"
if [[ -f "$GOFILE" ]]; then
  grep -qF -- "$MSG" "$GOFILE" || die "$GOFILE does not carry the first message of -adoption-pod-create byte for byte"
  ok "the first message of -adoption-pod-create equals the Go constant in $GOFILE"
else
  ok "the first message of -adoption-pod-create equals the expected sentence ($GOFILE is not in this tree)"
fi

# The subresource refusals hold for every pod, held or released.
pol='select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-adoption-pod-released")'
[[ "$(y "$pol | .spec.matchConstraints.resourceRules[0].resources | join(\",\")" "$TMP/on.out")" == "pods,pods/status,pods/ephemeralcontainers,pods/resize" ]] \
  || die "released: the policy does not match pods, pods/status, pods/ephemeralcontainers and pods/resize"
# Labels are frozen whole; annotations only under wardyn.dev/, so a network plugin's pod-start patch is not refused.
[[ "$(y "$pol | .spec.validations[2].expression" "$TMP/on.out")" == "!variables.released || (has(oldObject.metadata.labels) == has(object.metadata.labels) && (!has(object.metadata.labels) || oldObject.metadata.labels == object.metadata.labels))" ]] \
  || die "released: the labels are not frozen whole after release"
ann="$(y "$pol | .spec.validations[3].expression" "$TMP/on.out")"
[[ "$ann" == '!variables.released || (('* && "$ann" == *"filter(k, k.startsWith('wardyn.dev/'))"* && "$ann" != *"metadata.annotations == "* ]] \
  || die "released: the annotation freeze is not limited to keys under wardyn.dev/"
[[ "$(grep -o "startsWith('wardyn.dev/')" <<<"$ann" | wc -l)" == 2 ]] \
  || die "released: the annotation freeze does not check both the removed or changed keys and the added keys"
# The network attachment annotations are frozen after release too, so Multus cannot be handed a secondary network in the
# window between the gate's removal and the pod's network setup. The prefixes below are the ones in
# adoptionNetworkAnnotationPrefixes in internal/runner/k8s/adoption_verify.go (on the verifier's branch until the join).
net="$(y "$pol | .spec.validations[4].expression" "$TMP/on.out")"
for prefix in 'k8s.v1.cni.cncf.io/' 'v1.multus-cni.io/'; do
  [[ "$net" == *"k.startsWith('$prefix')"* ]] || die "released: the network attachment freeze does not cover $prefix"
done
[[ "$net" == *"'k8s.v1.cni.cncf.io/network-status', 'k8s.v1.cni.cncf.io/networks-status'"* ]] \
  || die "released: the network attachment freeze does not leave Multus's own status keys open"
VERIFY=internal/runner/k8s/adoption_verify.go
if [[ -f "$VERIFY" ]]; then
  grep -qF -- 'adoptionNetworkAnnotationPrefixes = []string{"k8s.v1.cni.cncf.io/", "v1.multus-cni.io/"}' "$VERIFY" \
    || die "$VERIFY: the network attachment prefixes differ from the ones the chart freezes"
  ok "released: the network attachment prefixes equal the verifier's list in $VERIFY"
else
  ok "released: the network attachment prefixes are the expected pair ($VERIFY is not in this tree)"
fi
[[ "$(y "$pol | .spec.matchConditions | length" "$TMP/on.out")" == 0 ]] \
  || die "released: the policy has a match condition, so the subresource refusals would not hold on a held pod"
[[ "$(y "$pol | .spec.validations[0].expression + \" | \" + .spec.validations[1].expression" "$TMP/on.out")" == "!has(request.subResource) || request.subResource != 'ephemeralcontainers' | !has(request.subResource) || request.subResource != 'resize'" ]] \
  || die "released: the first two validations are not the ephemeralcontainers and resize refusals, with no gate test"
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-adoption-netpol") | .spec.matchConstraints.resourceRules | map(.apiGroups[0] + "/" + .resources[0]) | join(",")' "$TMP/on.out")" == "networking.k8s.io/networkpolicies,cilium.io/ciliumnetworkpolicies,crd.projectcalico.org/networkpolicies" ]] \
  || die "netpol: the policy does not match NetworkPolicy, CiliumNetworkPolicy and the Calico CRD policy"
ok "released and netpol policies match what they must, with no gate match condition on the subresource refusals"

# The create policy exempts only wardynd's own canary.
[[ "$(y 'select(.kind == "ValidatingAdmissionPolicy" and .metadata.name == "default-r-wardyn-d27981bd-adoption-pod-create") | .spec.matchConditions[0].name + " " + .spec.matchConditions[0].expression' "$TMP/on.out")" == "not-wardynd-canary !(request.userInfo.username == 'system:serviceaccount:default:wardyn-byo' && has(object.metadata.labels) && 'wardyn.component' in object.metadata.labels && object.metadata.labels['wardyn.component'] == 'canary')" ]] \
  || die "create: the match condition is not the wardynd canary exemption"
ok "create: the canary exemption is wardynd's identity and the canary label only"

# The policies and bindings are cluster-scoped: two releases of one name in two namespaces render disjoint names, the Deployment
# env and the ClusterRole's resourceNames follow, and a long namespace still keeps every name within 63 characters with the one
# prefix wardynd builds them from.
adoptnames() { y 'select((.kind == "ValidatingAdmissionPolicy" or .kind == "ValidatingAdmissionPolicyBinding") and (.metadata.name | test("-adoption-"))) | .metadata.name' "$1" | sort -u; }
render "${ON[@]}" -n team-x >"$TMP/ns-x.out"
render "${ON[@]}" -n team-y >"$TMP/ns-y.out"
[[ "$(adoptnames "$TMP/ns-x.out" | wc -l)" == 4 ]] || die "cluster names: team-x does not render the four adoption names"
[[ -z "$(comm -12 <(adoptnames "$TMP/ns-x.out") <(adoptnames "$TMP/ns-y.out"))" ]] || die "cluster names: two namespaces render an adoption policy name in common"
[[ "$(envv "$TMP/ns-x.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" == team-x-r-wardyn-aff7e1b7 ]] || die "cluster names: the env prefix does not carry the namespace"
[[ "$(y -o=json -I=0 'select(.kind == "ClusterRole") | .rules[] | select(.apiGroups[0] == "admissionregistration.k8s.io") | .resourceNames' "$TMP/ns-x.out")" == '["team-x-r-wardyn-aff7e1b7-adoption-pod-create","team-x-r-wardyn-aff7e1b7-adoption-pod-ungate","team-x-r-wardyn-aff7e1b7-adoption-pod-released","team-x-r-wardyn-aff7e1b7-adoption-netpol"]' ]] \
  || die "cluster names: the ClusterRole's resourceNames do not follow the namespaced names"
render "${ON[@]}" -n a-very-long-namespace-name-for-a-team-that-keeps-going >"$TMP/ns-long.out"
[[ -z "$(adoptnames "$TMP/ns-long.out" | awk 'length($0) > 63')" ]] || die "cluster names: an adoption name is over 63 characters"
LONGPFX="$(envv "$TMP/ns-long.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)"
[[ "$(adoptnames "$TMP/ns-long.out" | grep -c -- "^${LONGPFX}-adoption-")" == 4 ]] || die "cluster names: a long name is not the env prefix plus its suffix"
ok "adoption names: disjoint across namespaces, the env prefix and resourceNames follow, long names fit in 63 characters"
# Namespace a-b with release c and namespace a with release b-c both read "a-b-c-wardyn"; the hash tells them apart.
helm template c "$CHART" "${ON[@]}" -n a-b >"$TMP/ns-ab.out"
helm template b-c "$CHART" "${ON[@]}" -n a >"$TMP/ns-ba.out"
[[ "$(envv "$TMP/ns-ab.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" != "$(envv "$TMP/ns-ba.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" ]] || die "cluster names: a hyphenated namespace or release renders the same adoption prefix as another pair"
[[ -z "$(comm -12 <(adoptnames "$TMP/ns-ab.out") <(adoptnames "$TMP/ns-ba.out"))" ]] || die "cluster names: namespace a-b with release c shares an adoption name with namespace a and release b-c"
# The same for (team-a, wardyn) and (team, a-wardyn): both read "team-a-wardyn".
helm template wardyn "$CHART" "${ON[@]}" --set k8s.adoption.namespaces='{gov}' -n team-a >"$TMP/ns-ta.out"
helm template a-wardyn "$CHART" "${ON[@]}" -n team >"$TMP/ns-tb.out"
[[ "$(envv "$TMP/ns-ta.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" != "$(envv "$TMP/ns-tb.out" WARDYN_K8S_ADOPTION_POLICY_PREFIX)" ]] || die "cluster names: (team-a, wardyn) renders the same adoption prefix as (team, a-wardyn)"
[[ -z "$(comm -12 <(adoptnames "$TMP/ns-ta.out") <(adoptnames "$TMP/ns-tb.out"))" ]] || die "cluster names: (team-a, wardyn) shares an adoption name with (team, a-wardyn)"
ok "adoption names: a hyphen in the namespace or the release does not make two releases share a name"

# Refusals.
refused "not a DNS label" "is not a namespace name" "${ON[@]}" --set k8s.adoption.namespaces='{Team_A}'
refused "a duplicate" "more than once" "${ON[@]}" --set k8s.adoption.namespaces='{team-a,team-a}'
refused "the runs namespace" "names the runs namespace" "${ON[@]}" --set k8s.adoption.namespaces='{wardyn-runs}'
refused "the release namespace" "names the release namespace" "${ON[@]}" --set k8s.adoption.namespaces='{default}'
refused "Kubernetes 1.29" "k8s.adoption.namespaces needs Kubernetes 1.30" -f "$ALLON" --set k8s.admissionPolicies.create=false --set k8s.adoption.namespaces='{team-a}' --kube-version 1.29.0 --api-versions admissionregistration.k8s.io/v1
refused "rbac.create=false" "needs k8s.rbac.create=true" "${ON[@]}" --set k8s.rbac.create=false
# Off renders do not refuse on 1.29, and with k8s off the list is inert.
render -f "$ALLON" --set k8s.admissionPolicies.create=false --kube-version 1.29.0 >/dev/null || die "an empty list for Kubernetes 1.29: refused, want a render"
render "${BASAL[@]}" --set k8s.adoption.namespaces='{team-a}' >"$TMP/k8soff.out" || die "k8s off with a list: refused, want a render"
absent "k8s off with a list" "$TMP/k8soff.out"
ok "no refusal while the list is empty or k8s is off"
