#!/usr/bin/env bash
# Copyright 2025 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
#
# test-helm-env-once.sh — wardynd's container env must carry each name once. `helm upgrade` patches a Deployment's env
# by name, and an upgrade that takes one of two same-named entries away deletes the name outright; with the Recreate
# strategy the new pod then starts without it. Asserts:
#   - every literal chart entry between `env:` and extraEnv tests $eff right above it (the one check on template text:
#     it keeps an entry added later from rendering beside an env or extraEnv entry of its name);
#   - one entry, with the value of the entry the chart rendered last when it rendered both, for: a chart setting plus
#     extraEnv, a key-service setting plus extraEnv, env plus extraEnv, extraEnv twice, k8s runner names in env and
#     extraEnv, and the metrics listener in extraEnv;
#   - the all-on render repeats no name, and an unrelated extraEnv entry adds exactly itself to the default env;
#   - the probes' scheme is HTTPS exactly when WARDYN_TLS_CERT and WARDYN_TLS_KEY are both set by a value or a valueFrom;
#   - the last extraEnv entry of WARDYN_TLS_CERT or WARDYN_TLS_KEY is refused when its valueFrom is optional; an earlier
#     entry of the name, which the pod never gets, is not;
#   - when BASE is a git rev, the default and all-on renders are byte-identical to that commit's chart.
# `make helm-lint` runs it. Needs helm and yq (mikefarah v4).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=lib/common.sh
source "$ROOT/scripts/lib/common.sh"
cd "$ROOT"

CHART=deploy/helm/wardyn
ALLON="$CHART/ci/all-on-values.yaml"
BASAL=(--set auth.adminToken.secretRef.name=wardyn-auth --set secrets.ageKeyFromSecret=true)

# The entries after extraEnv live in wardyn.envAfterExtra, below `ports:`, so they are outside this range.
# shellcheck disable=SC2016
awk '
/^          env:$/ { on = 1; next }
/^          ports:$/ { on = 0 }
!on { next }
/^            - name: [A-Z0-9_]+$/ {
  n = $3; ok = 0
  for (i = NR - 1; i in L && (L[i] ~ /^ *\{\{/ || L[i] ~ /^ *#/); i--) if (index(L[i], "hasKey $eff \"" n "\"")) ok = 1
  if (!ok) { print FILENAME ":" NR ": " n; bad = 1 }
}
{ L[NR] = $0 }
END { exit bad }' "$CHART/templates/deployment.yaml" >&2 \
  || die "a chart env entry above does not test \$eff: an env or extraEnv entry of its name would render beside it"
echo "ok  every chart env entry before extraEnv tests \$eff"

command -v helm >/dev/null || die "helm not installed: this test cannot run, and a skip proves nothing"
command -v yq >/dev/null || die "yq not installed: this test cannot run, and a skip proves nothing"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
ok() { echo "ok  $1"; }
render() { helm template r "$CHART" "$@"; }
# yq prints a blank line for each document a select drops; keep only real output.
y() { yq -N "$@" | sed '/^$/d'; }
names() { y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[].name' "$1"; }
value() { y "select(.kind == \"Deployment\") | .spec.template.spec.containers[0].env[] | select(.name == \"$2\") | .value" "$1"; }
once() { # <label> <render file> <name> <wanted value>
  local n
  n="$(names "$2" | grep -cx "$3" || true)"
  [[ "$n" == 1 ]] || die "$1: $3 renders $n times, want once"
  [[ "$(value "$2" "$3")" == "$4" ]] || die "$1: $3 is $(value "$2" "$3"), want $4"
  ok "$1"
}

render "${BASAL[@]}" --set 'extraEnv[0].name=WARDYN_RECORDING_STORE' --set 'extraEnv[0].value=pg' >"$TMP/setting.out"
once "persistence's WARDYN_RECORDING_STORE plus an extraEnv one: the extraEnv value" "$TMP/setting.out" WARDYN_RECORDING_STORE pg

render "${BASAL[@]}" --set kek.required=true --set 'extraEnv[0].name=WARDYN_KEK_REQUIRED' --set-string 'extraEnv[0].value=false' >"$TMP/kek.out"
once "kek.required plus an extraEnv WARDYN_KEK_REQUIRED: the extraEnv value" "$TMP/kek.out" WARDYN_KEK_REQUIRED false

render "${BASAL[@]}" --set-string env.WARDYN_HOST_MAX_LOAD1=50 --set 'extraEnv[0].name=WARDYN_HOST_MAX_LOAD1' --set-string 'extraEnv[0].value=100' >"$TMP/env.out"
once "env plus extraEnv of one name: the extraEnv value" "$TMP/env.out" WARDYN_HOST_MAX_LOAD1 100

render "${BASAL[@]}" --set 'extraEnv[0].name=WARDYN_ENV_ONCE' --set 'extraEnv[0].value=a' --set 'extraEnv[1].name=WARDYN_ENV_ONCE' --set 'extraEnv[1].value=b' >"$TMP/twice.out"
once "extraEnv naming one variable twice: the last entry" "$TMP/twice.out" WARDYN_ENV_ONCE b

render "${BASAL[@]}" --set metrics.listener.enabled=true --set 'extraEnv[0].name=WARDYN_METRICS_LISTEN' --set-string 'extraEnv[0].value=:1' >"$TMP/metrics.out"
once "metrics.listener plus an extraEnv WARDYN_METRICS_LISTEN: the chart value" "$TMP/metrics.out" WARDYN_METRICS_LISTEN :9464

# A values file, not --set: --set on extraEnv would replace the all-on file's own extraEnv list.
render -f "$ALLON" >"$TMP/allon.out"
[[ -z "$(names "$TMP/allon.out" | sort | uniq -d)" ]] || die "the all-on render repeats an env name: $(names "$TMP/allon.out" | sort | uniq -d | tr '\n' ' ')"
ok "all-on render: no repeated env name"
cat >"$TMP/k8s.yaml" <<'EOF'
env:
  WARDYN_K8S_NAMESPACE: from-env
extraEnv:
  - name: WARDYN_OIDC_CLIENT_SECRET
    valueFrom:
      secretKeyRef:
        name: wardyn-oidc
        key: client-secret
  - name: WARDYN_RUNNER
    value: docker
EOF
render -f "$ALLON" -f "$TMP/k8s.yaml" >"$TMP/k8s.out"
once "k8s.enabled plus an extraEnv WARDYN_RUNNER: the chart value" "$TMP/k8s.out" WARDYN_RUNNER k8s
once "k8s.enabled plus an env WARDYN_K8S_NAMESPACE: the chart value" "$TMP/k8s.out" WARDYN_K8S_NAMESPACE "$(value "$TMP/allon.out" WARDYN_K8S_NAMESPACE)"

# The previous key pair is off by default and, when set, renders each of its three variables once.
AZ=("${BASAL[@]}" --set kek.provider=azurekv --set secretStore.azure.vaultUrl=https://v.vault.azure.net --set secretStore.azure.tenantId=t
  --set secretStore.azure.clientId=c --set kek.azurekv.key=https://v.vault.azure.net/keys/new --set kek.azurekv.signingKey=https://v.vault.azure.net/keys/news)
render "${AZ[@]}" >"$TMP/azoff.out"
[[ -z "$(names "$TMP/azoff.out" | grep -x 'WARDYN_AZURE_.*_PREVIOUS' || true)" ]] || die "a previous-pair variable renders by default"
ok "previous key pair: off by default"
render "${AZ[@]}" --set kek.azurekv.keyPrevious=https://v.vault.azure.net/keys/old --set kek.azurekv.signingKeyPrevious=https://v.vault.azure.net/keys/olds \
  --set secretStore.azure.clientIdPrevious=p >"$TMP/azprev.out"
once "previous key pair: wrapping key" "$TMP/azprev.out" WARDYN_AZURE_KEK_KEY_PREVIOUS https://v.vault.azure.net/keys/old
once "previous key pair: signing key" "$TMP/azprev.out" WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS https://v.vault.azure.net/keys/olds
once "previous key pair: client id" "$TMP/azprev.out" WARDYN_AZURE_CLIENT_ID_PREVIOUS p
refuses() { # <label> <message fragment> <helm args>
  local label=$1 want=$2 out
  shift 2
  if out="$(render "$@" 2>&1)"; then die "$label: the render was not refused"; fi
  grep -qF -- "$want" <<<"$out" || die "$label: refused, but not with \"$want\": $(head -c 300 <<<"$out")"
  ok "$label: refused"
}
refuses "previous wrapping key without its signing key" "keyPrevious and kek.azurekv.signingKeyPrevious are set together" "${AZ[@]}" --set kek.azurekv.keyPrevious=https://v.vault.azure.net/keys/old
refuses "previous client id without a previous pair" "clientIdPrevious needs" "${AZ[@]}" --set secretStore.azure.clientIdPrevious=p
refuses "previous pair equal to the current pair" "name the current pair" "${AZ[@]}" --set kek.azurekv.keyPrevious=https://V.vault.azure.net/keys/NEW --set kek.azurekv.signingKeyPrevious=https://v.vault.azure.net/keys/news

render "${BASAL[@]}" >"$TMP/default.out"
render "${BASAL[@]}" --set 'extraEnv[0].name=WARDYN_ENV_ONCE_PROBE' --set 'extraEnv[0].value=x' >"$TMP/probe.out"
[[ "$(names "$TMP/probe.out")" == "$(names "$TMP/default.out")"$'\n'WARDYN_ENV_ONCE_PROBE ]] \
  || die "an unrelated extraEnv entry changed the rest of the default env, or did not render last"
ok "an unrelated extraEnv entry adds only itself"

# High availability: WARDYN_PEER_URL is built from a variable of the chart's own, WARDYN_POD_IP_PEER, which must be
# declared before the URL: Kubernetes expands $(VAR) only from an earlier entry. A POD_IP an operator sets in env or
# extraEnv renders elsewhere in the list and must not be what the URL waits on. An explicit WARDYN_PEER_URL wins.
HA=("${BASAL[@]}" --set ha.enabled=true --set replicas=2 --set env.WARDYN_RECORDING_STORE=pg --set k8s.enabled=true
  --set k8s.proxyImage=example/wardyn-proxy:test --set serviceAccount.automount=true --set k8s.runtimeClasses.CC2=gvisor
  --set k8s.allowRunsInReleaseNamespace=true)
peer_declared_first() { # <label> <render file>: every $(VAR) in WARDYN_PEER_URL is one earlier entry, with a value or a source
  local label="$1" f="$2" url ref at ref_at n
  url="$(value "$f" WARDYN_PEER_URL)"
  [[ "$url" =~ ^https://\$\(([A-Z0-9_]+)\):[0-9]+$ ]] || die "$label: WARDYN_PEER_URL is $url, want https://\$(VAR):<port>"
  ref="${BASH_REMATCH[1]}"
  at="$(names "$f" | grep -nx WARDYN_PEER_URL | cut -d: -f1)"
  n="$(names "$f" | grep -cx "$ref" || true)"
  [[ "$n" == 1 ]] || die "$label: $ref renders $n times, want once"
  ref_at="$(names "$f" | grep -nx "$ref" | cut -d: -f1)"
  (( ref_at < at )) || die "$label: WARDYN_PEER_URL is entry $at but $ref, which it expands, is entry $ref_at: Kubernetes expands only an earlier entry"
  [[ "$(y "select(.kind == \"Deployment\") | .spec.template.spec.containers[0].env[] | select(.name == \"$ref\") | (.value // .valueFrom.fieldRef.fieldPath)" "$f")" != "" ]] \
    || die "$label: $ref has neither a value nor a source"
  ok "$label: WARDYN_PEER_URL ($at) expands $ref declared at $ref_at"
}
render "${HA[@]}" >"$TMP/ha.out"
peer_declared_first "ha default" "$TMP/ha.out"
[[ "$(y 'select(.kind == "Deployment") | .spec.template.spec.containers[0].env[] | select(.name == "WARDYN_POD_IP_PEER") | .valueFrom.fieldRef.fieldPath' "$TMP/ha.out")" == status.podIP ]] \
  || die "ha default: WARDYN_POD_IP_PEER is not the downward API's status.podIP"
render "${HA[@]}" --set-string env.POD_IP=10.9.9.9 >"$TMP/ha-env.out"
peer_declared_first "ha with env POD_IP" "$TMP/ha-env.out"
once "ha with env POD_IP: the operator's entry is kept" "$TMP/ha-env.out" POD_IP 10.9.9.9
render "${HA[@]}" --set 'extraEnv[0].name=POD_IP' --set-string 'extraEnv[0].value=10.9.9.9' >"$TMP/ha-extra.out"
peer_declared_first "ha with extraEnv POD_IP" "$TMP/ha-extra.out"
once "ha with extraEnv POD_IP: the operator's entry is kept" "$TMP/ha-extra.out" POD_IP 10.9.9.9
render "${HA[@]}" --set-string env.WARDYN_PEER_URL=https://peer.example:9443 >"$TMP/ha-url-env.out"
once "ha with env WARDYN_PEER_URL: the explicit URL" "$TMP/ha-url-env.out" WARDYN_PEER_URL https://peer.example:9443
render "${HA[@]}" --set 'extraEnv[0].name=WARDYN_PEER_URL' --set-string 'extraEnv[0].value=https://peer.example:9443' >"$TMP/ha-url-extra.out"
once "ha with extraEnv WARDYN_PEER_URL: the explicit URL" "$TMP/ha-url-extra.out" WARDYN_PEER_URL https://peer.example:9443
for f in ha-url-env ha-url-extra; do
  [[ -z "$(names "$TMP/$f.out" | grep -x WARDYN_POD_IP_PEER || true)" ]] || die "$f: an explicit WARDYN_PEER_URL still renders WARDYN_POD_IP_PEER"
done
# WARDYN_POD_IP_PEER is the chart's own name while the chart generates the URL: an operator entry of it would render
# after the URL, so it is refused with a pointer to WARDYN_PEER_URL; with an explicit URL the chart generates nothing and
# the operator's entry is kept, once.
for src in "env:--set-string env.WARDYN_POD_IP_PEER=10.9.9.9" "extraEnv:--set extraEnv[0].name=WARDYN_POD_IP_PEER --set-string extraEnv[0].value=10.9.9.9"; do
  label="${src%%:*}"; read -r -a extra <<<"${src#*:}"
  if render "${HA[@]}" "${extra[@]}" >/dev/null 2>"$TMP/pip.err"; then die "ha with $label WARDYN_POD_IP_PEER and a generated URL renders"; fi
  grep -q "WARDYN_POD_IP_PEER is the chart's own variable" "$TMP/pip.err" && grep -q "set WARDYN_PEER_URL yourself" "$TMP/pip.err" \
    || die "ha with $label WARDYN_POD_IP_PEER: refused for another reason: $(cat "$TMP/pip.err")"
  ok "ha with $label WARDYN_POD_IP_PEER and a generated URL: refused"
  render "${HA[@]}" "${extra[@]}" --set-string env.WARDYN_PEER_URL=https://peer.example:9443 >"$TMP/pip.out" \
    || die "ha with $label WARDYN_POD_IP_PEER and an explicit WARDYN_PEER_URL does not render"
  once "ha with $label WARDYN_POD_IP_PEER and an explicit URL: the URL" "$TMP/pip.out" WARDYN_PEER_URL https://peer.example:9443
  once "ha with $label WARDYN_POD_IP_PEER and an explicit URL: the operator's entry" "$TMP/pip.out" WARDYN_POD_IP_PEER 10.9.9.9
done
render "${BASAL[@]}" >"$TMP/solo.out"
[[ -z "$(names "$TMP/solo.out" | grep -xE 'WARDYN_PEER_URL|WARDYN_POD_IP_PEER' || true)" ]] || die "the default render, without ha.enabled, carries a peer variable"
ok "no peer variable without ha.enabled"

# The probes follow the public listener: HTTPS when env or extraEnv sets both WARDYN_TLS_CERT and WARDYN_TLS_KEY by a
# non-empty value or a valueFrom, the default scheme otherwise (one alone, emptied, name only, behind a terminating
# ingress, or neither).
probe_schemes() { # <render file>: the liveness, readiness and startup scheme, "-" where none is set
  y 'select(.kind == "Deployment") | .spec.template.spec.containers[0] | [.livenessProbe.httpGet.scheme // "-", .readinessProbe.httpGet.scheme // "-", .startupProbe.httpGet.scheme // "-"] | join(" ")' "$1"
}
tls_cert=(--set-string env.WARDYN_TLS_CERT=/certs/tls.crt)
tls_key=(--set-string env.WARDYN_TLS_KEY=/certs/tls.key)
for c in "default:none:- - -" "both in env:both:HTTPS HTTPS HTTPS" "cert only:cert:- - -" "key only:key:- - -" \
         "terminated ingress:term:- - -" "cert in extraEnv:extra:HTTPS HTTPS HTTPS" "key emptied by extraEnv:empty:- - -" \
         "key name only in extraEnv:nameonly:- - -" "key from a secret in extraEnv:secret:HTTPS HTTPS HTTPS"; do
  IFS=: read -r label which want <<<"$c"
  args=("${BASAL[@]}")
  case "$which" in
    none) ;;
    both) args+=("${tls_cert[@]}" "${tls_key[@]}") ;;
    cert) args+=("${tls_cert[@]}") ;;
    key) args+=("${tls_key[@]}") ;;
    term) args+=(--set-string env.WARDYN_TLS_TERMINATED=true) ;;
    extra) args+=("${tls_key[@]}" --set 'extraEnv[0].name=WARDYN_TLS_CERT' --set 'extraEnv[0].value=/certs/tls.crt') ;;
    empty) args+=("${tls_cert[@]}" "${tls_key[@]}" --set 'extraEnv[0].name=WARDYN_TLS_KEY' --set-string 'extraEnv[0].value=') ;;
    nameonly) args+=("${tls_cert[@]}" "${tls_key[@]}" --set 'extraEnv[0].name=WARDYN_TLS_KEY') ;;
    secret) args+=("${tls_cert[@]}" --set 'extraEnv[0].name=WARDYN_TLS_KEY' --set 'extraEnv[0].valueFrom.secretKeyRef.name=wardyn-tls' --set 'extraEnv[0].valueFrom.secretKeyRef.key=key-path') ;;
  esac
  render "${args[@]}" >"$TMP/probe.out"
  [[ "$(probe_schemes "$TMP/probe.out")" == "$want" ]] || die "probe schemes ($label) are $(probe_schemes "$TMP/probe.out"), want $want"
  ok "probe schemes, $label: $want"
done

# An optional reference on the entry that wins for a TLS name is refused: a missing key leaves the variable empty in the
# pod while the probes render HTTPS. An earlier entry the last one replaces never reaches the pod, so it is not checked.
for ref in secretKeyRef configMapKeyRef; do
  opt() { # <index> [name]
    printf '%s\n' --set "extraEnv[$1].name=${2:-WARDYN_TLS_KEY}" --set "extraEnv[$1].valueFrom.$ref.name=wardyn-tls" \
      --set "extraEnv[$1].valueFrom.$ref.key=key-path" --set "extraEnv[$1].valueFrom.$ref.optional=true"
  }
  req() { printf '%s\n' --set "extraEnv[$1].name=WARDYN_TLS_KEY" --set "extraEnv[$1].valueFrom.$ref.name=wardyn-tls" \
      --set "extraEnv[$1].valueFrom.$ref.key=key-path"; }
  lit() { printf '%s\n' --set "extraEnv[$1].name=WARDYN_TLS_KEY" --set "extraEnv[$1].value=/certs/tls.key"; }
  for c in "optional alone:opt 0" "required then optional:req 0 opt 1" "literal then optional:lit 0 opt 1"; do
    label=${c%%:*}; read -r -a steps <<<"${c#*:}"
    args=("${BASAL[@]}" "${tls_cert[@]}")
    for ((j = 0; j < ${#steps[@]}; j += 2)); do
      mapfile -t part < <("${steps[j]}" "${steps[j + 1]}")
      args+=("${part[@]}")
    done
    if render "${args[@]}" >/dev/null 2>"$TMP/opt.err"; then die "an optional $ref on the winning WARDYN_TLS_KEY entry ($label) renders"; fi
    grep -q "takes its value from an optional reference" "$TMP/opt.err" \
      || die "the optional $ref refusal ($label) does not name the reason: $(cat "$TMP/opt.err")"
    ok "optional $ref refused, $label"
  done
  for c in "optional then required:WARDYN_TLS_KEY:req:HTTPS HTTPS HTTPS" "optional then literal:WARDYN_TLS_KEY:lit:HTTPS HTTPS HTTPS" \
           "optional other name:WARDYN_EXAMPLE_OPTIONAL::- - -"; do
    IFS=: read -r label name later want <<<"$c"
    args=("${BASAL[@]}" "${tls_cert[@]}")
    mapfile -t part < <(opt 0 "$name"); args+=("${part[@]}")
    if [[ -n "$later" ]]; then mapfile -t part < <("$later" 1); args+=("${part[@]}"); fi
    render "${args[@]}" >"$TMP/probe.out" || die "$ref, $label: a replaced or unrelated optional entry no longer renders"
    [[ "$(probe_schemes "$TMP/probe.out")" == "$want" ]] || die "probe schemes ($ref, $label) are $(probe_schemes "$TMP/probe.out"), want $want"
    ok "optional $ref, $label: $want"
  done
done

# Byte-identity to the commit before this change, when the caller names one.
if [[ -n "${BASE:-}" ]]; then
  mkdir -p "$TMP/base"
  git archive "$BASE" "$CHART" | tar -x -C "$TMP/base"
  for args in "${BASAL[*]}" "-f $ALLON"; do
    # shellcheck disable=SC2086
    helm template r "$TMP/base/$CHART" $args >"$TMP/base.out"
    # shellcheck disable=SC2086
    helm template r "$CHART" $args >"$TMP/head.out"
    cmp -s "$TMP/base.out" "$TMP/head.out" || { diff "$TMP/base.out" "$TMP/head.out" | head -20 >&2; die "render differs from $BASE under: $args"; }
  done
  ok "default and all-on renders are byte-identical to $BASE"
else
  echo "note: BASE not set, byte-identity to a base commit not checked (BASE=<rev> bash $0)"
fi
