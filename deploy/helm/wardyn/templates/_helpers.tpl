{{/*
Template helpers for the Wardyn chart.

Finding: the chart shipped with Chart.yaml/values.yaml/README.md but NO
templates/, so `helm install wardyn ./deploy/helm/wardyn` rendered zero objects
despite the README calling it "the ONE blessed Kubernetes deployment path".
These helpers give every rendered object a stable name and a consistent label
set so the Deployment selector, Service selector, ServiceAccount reference,
Secret reference, and NetworkPolicy podSelector all agree.
*/}}

{{/* Base name, truncated to the 63-char DNS-1123 limit. */}}
{{- define "wardyn.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Fully-qualified app name. If the release name already contains the chart name
we avoid doubling it (the standard Helm convention), then truncate to 63 chars.
*/}}
{{- define "wardyn.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Chart name + version, used for the helm.sh/chart label. */}}
{{- define "wardyn.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Selector labels: the minimal, immutable set the Deployment selector uses. */}}
{{- define "wardyn.selectorLabels" -}}
app.kubernetes.io/name: {{ include "wardyn.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Full label set applied to every object's metadata. */}}
{{- define "wardyn.labels" -}}
helm.sh/chart: {{ include "wardyn.chart" . }}
{{ include "wardyn.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/component: control-plane
app.kubernetes.io/part-of: wardyn
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* ServiceAccount name to use (created one, or an externally-supplied one). */}}
{{- define "wardyn.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "wardyn.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
Name of the Secret that holds the Postgres DSN (and optionally the age key).
When postgres.dsn.secretRef.name is set the operator manages that Secret
externally; otherwise the chart creates one named "<fullname>-secrets" from the
inline (demo-grade) values.
*/}}
{{- define "wardyn.secretName" -}}
{{- if .Values.postgres.dsn.secretRef.name -}}
{{- .Values.postgres.dsn.secretRef.name -}}
{{- else -}}
{{- printf "%s-secrets" (include "wardyn.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
Name of the Secret that holds the admin bearer token. Deliberately SEPARATE
from wardyn.secretName: the DSN defaults to an external Secret, so sharing the
name would emit a secretKeyRef for an "admin-token" key the operator's Postgres
Secret does not carry — CreateContainerConfigError. The two credentials pick
their mode independently.
*/}}
{{- define "wardyn.authSecretName" -}}
{{- if .Values.auth.adminToken.secretRef.name -}}
{{- .Values.auth.adminToken.secretRef.name -}}
{{- else -}}
{{- printf "%s-auth" (include "wardyn.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
wardyn.envValue — the EFFECTIVE value of one WARDYN_* variable as the pod will
see it, from either injection path: {"ctx": $, "name": "WARDYN_X"}. Returns ""
when the variable is unset OR set to an empty/whitespace-only string, and the
literal "<valueFrom>" for an extraEnv entry sourced from a Secret/ConfigMap/
fieldRef (the chart cannot read that value, and must not treat "cannot see it"
as "not set").

Presence was the wrong test. `hasKey` counted an EMPTY WARDYN_ADMIN_TOKEN or
WARDYN_OIDC_ISSUER as auth, so the chart rendered exactly the 401s-everything
control plane its refusal exists to prevent — an empty token is not a token,
and internal/api/http.go's adminAuth reads it as unconfigured. extraEnv wins
over env when both name the same variable, matching the order deployment.yaml
appends them in.

A secret setting's <name>_FILE twin (cmd/wardynd resolveSecretFiles — a path
wardynd reads the value from) counts as the variable being set, returned as the
literal "<file>": the value exists, in a file a Vault Agent, CSI or your own
volume delivers, and every refusal that asks "is WARDYN_ADMIN_TOKEN wired?"
must hear yes. No non-secret name this is called with has a _FILE twin.
Naming BOTH forms is a render failure, because wardynd refuses to boot on it
(resolveSecretFiles) — the pod would apply cleanly and crash-loop.
*/}}
{{- define "wardyn.envValue" -}}
{{- $ctx := .ctx -}}
{{- $name := .name -}}
{{- $env := $ctx.Values.env | default dict -}}
{{- $v := "" -}}
{{- $file := "" -}}
{{- if hasKey $env $name -}}{{- $v = get $env $name | toString | trim -}}{{- end -}}
{{- if hasKey $env (printf "%s_FILE" $name) -}}{{- $file = get $env (printf "%s_FILE" $name) | toString | trim -}}{{- end -}}
{{- range $ctx.Values.extraEnv | default list -}}
{{- if eq (.name | default "") $name -}}
{{- if .valueFrom -}}{{- $v = "<valueFrom>" -}}{{- else -}}{{- $v = .value | default "" | toString | trim -}}{{- end -}}
{{- end -}}
{{- if eq (.name | default "") (printf "%s_FILE" $name) -}}
{{- if .valueFrom -}}{{- $file = "<valueFrom>" -}}{{- else -}}{{- $file = .value | default "" | toString | trim -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- if and $v $file -}}
{{- fail (printf "wardyn: %s and %s_FILE are both set in env/extraEnv — pick one. wardynd refuses to boot with both forms of a secret set, so this would apply cleanly and then crash-loop." $name $name) -}}
{{- end -}}
{{- if $file -}}{{- $v = "<file>" -}}{{- end -}}
{{- $v -}}
{{- end -}}

{{/*
wardyn.basePath — WARDYN_BASE_PATH as the container gets it, for the probes and
the ServiceMonitor: an extraEnv entry (rendered last, so it wins), else an env
entry, even an empty one, else basePath (deployment.yaml adds WARDYN_BASE_PATH
from basePath only when neither env nor extraEnv names it). Presence counts, unlike
wardyn.envValue: an empty WARDYN_BASE_PATH serves at the root even with basePath
set. deployment.yaml refuses an extraEnv entry that sets it through valueFrom.
*/}}
{{- define "wardyn.basePath" -}}
{{- $env := .Values.env | default dict -}}
{{- $p := .Values.basePath | default "" | toString -}}
{{- if hasKey $env "WARDYN_BASE_PATH" -}}{{- $p = get $env "WARDYN_BASE_PATH" | toString -}}{{- end -}}
{{- range .Values.extraEnv | default list -}}
{{- if eq (.name | default "") "WARDYN_BASE_PATH" -}}{{- $p = .value | default "" | toString -}}{{- end -}}
{{- end -}}
{{- $p -}}
{{- end -}}

{{/*
wardyn.nativeTLS — "true" when wardynd serves TLS on its public listener, which it does when WARDYN_TLS_CERT and
WARDYN_TLS_KEY are both non-empty; the probes and the ServiceMonitor then use HTTPS, since a plaintext request is
answered 400. $tlsEff is env, then extraEnv (last wins), with an entry set only by a non-empty value or a valueFrom: a
name-only extraEnv entry is an empty variable in the pod and reads as unset. Behind a terminating ingress
(WARDYN_TLS_TERMINATED) the listener stays plain HTTP.
*/}}
{{- define "wardyn.nativeTLS" -}}
{{- $tlsEff := dict -}}
{{- range $k, $v := .Values.env }}{{ $_ := set $tlsEff $k (toString $v) }}{{ end -}}
{{- range .Values.extraEnv }}{{ if hasKey . "valueFrom" }}{{ $_ := set $tlsEff (.name | toString) "<valueFrom>" }}{{ else }}{{ $_ := set $tlsEff (.name | toString) (toString (.value | default "")) }}{{ end }}{{ end -}}
{{- if and (get $tlsEff "WARDYN_TLS_CERT") (get $tlsEff "WARDYN_TLS_KEY") -}}true{{- end -}}
{{- end -}}

{{/*
Non-empty when SOME authentication is wired. Without one, internal/api/http.go
adminAuth 401s every API route ("admin token not configured; public API
disabled") while /healthz keeps reporting Ready — a pod that looks healthy and
serves nothing. templates/secret.yaml turns that into a render-time failure.
Every escape hatch counts: the chart's two adminToken modes, and an
operator-supplied token/issuer in .Values.env or .Values.extraEnv — each read
through wardyn.envValue, so an EMPTY one no longer counts.

"Counts as configured" is NOT "is a good idea": a .Values.env WARDYN_ADMIN_TOKEN
renders the bearer that gates the whole public API as a plaintext literal in the
Deployment object. It stays accepted (removing an escape hatch operators depend
on is its own outage), but templates/secret.yaml no longer recommends it in the
refusal message, and refuses it OUTRIGHT when it is named alongside
auth.adminToken.* — where it would silently win on last-defined-wins.
*/}}
{{- define "wardyn.authConfigured" -}}
{{- $token := include "wardyn.envValue" (dict "ctx" . "name" "WARDYN_ADMIN_TOKEN") -}}
{{- $issuer := include "wardyn.envValue" (dict "ctx" . "name" "WARDYN_OIDC_ISSUER") -}}
{{- if or .Values.auth.adminToken.secretRef.name .Values.auth.adminToken.value $token $issuer }}true{{ end -}}
{{- end -}}

{{/*
"true" when WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST is set to something wardynd
reads as true. internal/cliutil.FlagBool accepts 1/true/yes/on
(case-insensitive) and EXITS on anything else, so matching that exact set is
what keeps this render check and the boot check agreeing.
*/}}
{{- define "wardyn.allowNoOperatorList" -}}
{{- $v := include "wardyn.envValue" (dict "ctx" . "name" "WARDYN_ALLOW_OIDC_NO_OPERATOR_LIST") | lower -}}
{{- if has $v (list "1" "true" "yes" "on" "<valuefrom>") }}true{{ end -}}
{{- end -}}

{{/*
"true" when the UI-sandbox gateway may run on one shared origin:
uiSandbox.acceptSharedOrigin, or WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN set in env/extraEnv to something
wardynd reads as true (the same set as wardyn.allowNoOperatorList).
*/}}
{{- define "wardyn.allowUISharedOrigin" -}}
{{- $v := include "wardyn.envValue" (dict "ctx" . "name" "WARDYN_ALLOW_UI_SANDBOX_SHARED_ORIGIN") | lower -}}
{{- if or (($.Values.uiSandbox | default dict).acceptSharedOrigin) (has $v (list "1" "true" "yes" "on" "<valuefrom>")) }}true{{ end -}}
{{- end -}}

{{/*
Refuse at render when an optional port collides with the console's HTTP port.
wardynd refuses to BOOT when uiSandbox.port equals service.port (the separate
browser origin is the control — cmd/wardynd/main.go validateUISandboxConfig),
and a Service carrying the same port number twice is rejected by the API server
anyway. Both are failures that only show up after apply — as a crash-loop or a
rejected object — so say it at render, like every other guard in this chart.
*/}}
{{- define "wardyn.assertPorts" -}}
{{- $http := int .Values.service.port -}}
{{- $ssh := .Values.ssh | default dict -}}
{{- $ui := .Values.uiSandbox | default dict -}}
{{- $internal := int (.Values.service.internalPort | default 8443) -}}
{{- if or (eq $internal $http) (and $ssh.enabled (eq $internal (int ($ssh.port | default 2222)))) (and $ui.enabled (eq $internal (int ($ui.port | default 8081)))) -}}
{{- fail (printf "wardyn: service.internalPort %d collides with another wardynd port (service.port, ssh.port or uiSandbox.port). It is the proxy-facing TLS listener and needs its own number." $internal) -}}
{{- end -}}
{{- if and $ssh.enabled (eq (int ($ssh.port | default 2222)) $http) -}}
{{- fail (printf "wardyn: ssh.port and service.port are both %d — the SSH gateway and the console cannot share one port. Give ssh.port its own number." $http) -}}
{{- end -}}
{{- if and $ui.enabled (eq (int ($ui.port | default 8081)) $http) -}}
{{- fail (printf "wardyn: uiSandbox.port and service.port are both %d — wardynd refuses to boot when they are equal, because the sandbox's own pages must land on a DIFFERENT browser origin than the console. Give uiSandbox.port its own number." $http) -}}
{{- end -}}
{{- $ml := (.Values.metrics | default dict).listener | default dict -}}
{{- if $ml.enabled -}}
{{- $mp := int ($ml.port | default 9464) -}}
{{- if or (eq $mp $http) (eq $mp $internal) (and $ssh.enabled (eq $mp (int ($ssh.port | default 2222)))) (and $ui.enabled (eq $mp (int ($ui.port | default 8081)))) -}}
{{- fail (printf "wardyn: metrics.listener.port %d collides with another wardynd port (service.port, service.internalPort, ssh.port or uiSandbox.port). The metrics listener serves /metrics with no credential, and wardynd refuses to boot when it shares an address with an authenticated listener. Give metrics.listener.port its own number." $mp) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
wardyn.vaultProjectedToken: "true" when the pod needs the dedicated Vault
service-account token volume (a Vault address with Kubernetes auth). Nil-safe
for a values map that predates secretStore (--reuse-values).
*/}}
{{- define "wardyn.vaultProjectedToken" -}}
{{- $vault := (.Values.secretStore | default dict).vault | default dict -}}
{{- if and $vault.addr (eq $vault.auth "kubernetes") -}}true{{- end -}}
{{- end -}}

{{/*
wardyn.azureConsumer: "true" when anything in the release reaches Azure Key
Vault: a store URL, the Key Vault KEK, or any kek.domains entry of kind azurekv.
They all share the one Entra identity under secretStore.azure, so this single
predicate gates its environment, its render refusal and its workload-identity
wiring. Nil-safe for a values map that predates secretStore.azure, kek.azurekv
or kek.domains (--reuse-values).
*/}}
{{- define "wardyn.azureConsumer" -}}
{{- $azure := (.Values.secretStore | default dict).azure | default dict -}}
{{- $azkek := (.Values.kek | default dict).azurekv | default dict -}}
{{- $domain := false -}}
{{- range $name, $d := ((.Values.kek | default dict).domains | default dict) -}}
{{- if and (kindIs "map" $d) (hasKey $d "azurekv") -}}{{- $domain = true -}}{{- end -}}
{{- end -}}
{{- if or $azure.vaultUrl $azkek.key $domain -}}true{{- end -}}
{{- end -}}

{{/*
wardyn.azureWorkloadIdentity: "true" when wardynd gets an Entra token through
AKS workload identity: for Key Vault (an Azure consumer with auth
workload-identity), or for the proxy image proof's Azure Container Registry
reads (imageAdmission.azureWorkloadIdentity), with or without Key Vault. The
pod label and service-account annotation the webhook keys on. The ACR switch
needs secretStore.azure.tenantId and clientId.
*/}}
{{- define "wardyn.azureWorkloadIdentity" -}}
{{- $azure := (.Values.secretStore | default dict).azure | default dict -}}
{{- $acr := (.Values.imageAdmission | default dict).azureWorkloadIdentity -}}
{{- if and $acr (not (and $azure.tenantId $azure.clientId)) -}}
{{- fail "wardyn: imageAdmission.azureWorkloadIdentity needs secretStore.azure.tenantId and secretStore.azure.clientId, the identity's tenant and client id" -}}
{{- end -}}
{{- if or $acr (and (include "wardyn.azureConsumer" .) (eq ($azure.auth | default "workload-identity") "workload-identity")) -}}true{{- end -}}
{{- end -}}

{{/*
wardyn.runService is "true" when each run on the server's cluster gets its own Service (k8s.runService.enabled,
default true; a release whose values predate the key keeps it on).
*/}}
{{- define "wardyn.runService" -}}
{{- $rs := .Values.k8s.runService | default dict -}}
{{- if and (hasKey $rs "enabled") (not (kindIs "invalid" $rs.enabled)) (not (kindIs "bool" $rs.enabled)) -}}
{{- fail (printf "wardyn: k8s.runService.enabled must be true or false, got %v (%s). Write it unquoted, and use --set, not --set-string." $rs.enabled (kindOf $rs.enabled)) -}}
{{- end -}}
{{- if or (not (hasKey $rs "enabled")) (kindIs "invalid" $rs.enabled) $rs.enabled }}true{{ end -}}
{{- end -}}

{{/*
wardyn.mcpOwnSandbox is "true" when MCP servers that start from a command may run, each in a sandbox of its own
(WARDYN_MCP_OWN_SANDBOX): k8s.mcpOwnSandbox.enabled, default false as in wardynd, or an env or extraEnv entry of that
name that is on or that the chart cannot read: a valueFrom, or a value holding a $(VAR) reference, which the kubelet
expands at pod start. The last extraEnv entry wins, as in the pod.
*/}}
{{- define "wardyn.mcpOwnSandbox" -}}
{{- $m := .Values.k8s.mcpOwnSandbox | default dict -}}
{{- if and (hasKey $m "enabled") (not (kindIs "invalid" $m.enabled)) (not (kindIs "bool" $m.enabled)) -}}
{{- fail (printf "wardyn: k8s.mcpOwnSandbox.enabled must be true or false, got %v (%s). Write it unquoted, and use --set, not --set-string." $m.enabled (kindOf $m.enabled)) -}}
{{- end -}}
{{- $name := "WARDYN_MCP_OWN_SANDBOX" -}}
{{- $v := "" -}}
{{- $env := .Values.env | default dict -}}
{{- if hasKey $env $name }}{{ $v = get $env $name | toString }}{{ end -}}
{{- range .Values.extraEnv | default list -}}
{{- if eq (.name | default "" | toString) $name -}}
{{- if .valueFrom }}{{ $v = "<valueFrom>" }}{{ else }}{{ $v = .value | default "" | toString }}{{ end -}}
{{- end -}}
{{- end -}}
{{- if contains "$(" $v }}{{ $v = "<valueFrom>" }}{{ end -}}
{{- if or (and (kindIs "bool" $m.enabled) $m.enabled) (has ($v | trim | lower) (list "1" "true" "yes" "on" "<valuefrom>")) }}true{{ end -}}
{{- end -}}

{{/*
wardyn.serviceWrites is "true" when wardynd writes Services and their EndpointSlices in the runs namespace: each run's
own Service (wardyn.runService), or the Services of MCP servers in their own sandbox (wardyn.mcpOwnSandbox), which
wardynd makes whatever the run Service setting. The Role's services and endpointslices rules and the two admission
policies that hold them follow it.
*/}}
{{- define "wardyn.serviceWrites" -}}
{{- if or (include "wardyn.runService" .) (include "wardyn.mcpOwnSandbox" .) }}true{{ end -}}
{{- end -}}

{{/*
wardyn.runServicePolicies is "true" when the chart renders the run Service admission policies: k8s.enabled, Service
writes on (wardyn.serviceWrites), and k8s.admissionPolicies.create, which follows k8s.rbac.create unless set.
*/}}
{{- define "wardyn.runServicePolicies" -}}
{{- $rbac := .Values.k8s.rbac | default dict -}}
{{- $create := or (not (hasKey $rbac "create")) $rbac.create -}}
{{- $ap := .Values.k8s.admissionPolicies | default dict -}}
{{- if and (hasKey $ap "create") (not (kindIs "invalid" $ap.create)) (not (kindIs "bool" $ap.create)) -}}
{{- fail (printf "wardyn: k8s.admissionPolicies.create must be true or false, got %v (%s). Write it unquoted, and use --set, not --set-string." $ap.create (kindOf $ap.create)) -}}
{{- end -}}
{{- if kindIs "bool" $ap.create }}{{ $create = $ap.create }}{{ end -}}
{{- if and .Values.k8s.enabled (include "wardyn.serviceWrites" .) $create }}true{{ end -}}
{{- end -}}

{{/*
wardyn.startAfterReadback is "true" when runs start only after the proxy has confirmed the run's policy
(WARDYN_START_AFTER_READBACK) and so may need `pods: patch` to release a held pod: an env or extraEnv entry that is
exactly `on`, or that the chart cannot read: a valueFrom, or a value holding a $(VAR) reference, which the kubelet
expands at pod start. wardynd takes only `on` and `off`, so nothing else counts. The last extraEnv entry wins, as in
the pod.
*/}}
{{- define "wardyn.startAfterReadback" -}}
{{- $name := "WARDYN_START_AFTER_READBACK" -}}
{{- $v := "" -}}
{{- $env := .Values.env | default dict -}}
{{- if hasKey $env $name }}{{ $v = get $env $name | toString }}{{ end -}}
{{- range .Values.extraEnv | default list -}}
{{- if eq (.name | default "" | toString) $name -}}
{{- if .valueFrom }}{{ $v = "<valueFrom>" }}{{ else }}{{ $v = .value | default "" | toString }}{{ end -}}
{{- end -}}
{{- end -}}
{{- if contains "$(" $v }}{{ $v = "<valueFrom>" }}{{ end -}}
{{- if or (eq $v "on") (eq $v "<valueFrom>") }}true{{ end -}}
{{- end -}}

{{/*
Name of a CLUSTER-SCOPED object (ValidatingAdmissionPolicy, its binding, PriorityClass, the RuntimeClass read ClusterRole and
its binding): "<namespace>-<fullname>-<hash>-<suffix>", where <hash> is the first 8 characters of the SHA-256 of
"<namespace>/<fullname>". Call it as: include "wardyn.clusterName" (dict "ctx" . "suffix" "sandbox-pod-gate"). A cluster-scoped
object has one global name, and wardyn.fullname is built from the release name alone, so two releases of the same name in two
namespaces would render the same name (rbac.yaml's runtimeclasses ClusterRole carries the namespace for the same reason). A
"-" can occur in a namespace and in a release name, so "<namespace>-<fullname>" alone cannot tell namespace "a-b" with release
"c" from namespace "a" with release "b-c"; the hash is taken over the two parts joined by "/", which neither can contain, so
different pairs never share an input. Names are held to 63 characters: the readable "<namespace>-<fullname>" part is cut to
what is left after the hash and the suffix. The suffix is always kept whole (scripts and CI select the objects by it).
*/}}
{{- define "wardyn.clusterName" -}}
{{- $base := printf "%s-%s" .ctx.Release.Namespace (include "wardyn.fullname" .ctx) -}}
{{- $hash := printf "%s/%s" .ctx.Release.Namespace (include "wardyn.fullname" .ctx) | sha256sum | trunc 8 -}}
{{- $room := int (sub 53 (len .suffix)) -}}
{{- printf "%s-%s-%s" ($base | trunc $room | trimSuffix "-") $hash .suffix -}}
{{- end -}}

{{/*
Prefix of the four adoption admission policies and bindings: "<namespace>-<fullname>" cut to 32 characters, "-" and the same
8-character hash of "<namespace>/<fullname>" that wardyn.clusterName uses, so that "<prefix>-adoption-<name>" is
cluster-unique. wardynd builds those names as WARDYN_K8S_ADOPTION_POLICY_PREFIX + "-adoption-pod-create"
and so on (internal/runner/k8s/adoption.go), so every name must be the same prefix plus its suffix: the longest suffix
("-adoption-pod-released") then stays within 63 characters. deployment.yaml renders this value into the env, and rbac.yaml's
resourceNames and pod-adoption-policy.yaml use it.
*/}}
{{- define "wardyn.adoptionPolicyPrefix" -}}
{{- $base := printf "%s-%s" .Release.Namespace (include "wardyn.fullname" .) -}}
{{- $hash := printf "%s/%s" .Release.Namespace (include "wardyn.fullname" .) | sha256sum | trunc 8 -}}
{{- printf "%s-%s" ($base | trunc 32 | trimSuffix "-") $hash -}}
{{- end -}}
