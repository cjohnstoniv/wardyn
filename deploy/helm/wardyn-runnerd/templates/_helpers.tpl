{{- define "runnerd.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "runnerd.fullname" -}}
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

{{- define "runnerd.selectorLabels" -}}
app.kubernetes.io/name: {{ include "runnerd.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: runnerd
{{- end -}}

{{- define "runnerd.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "runnerd.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/part-of: wardyn
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/* Cluster-scoped objects have one global name, so it carries the release namespace. */}}
{{- define "runnerd.clusterName" -}}
{{- printf "%s-%s" .Release.Namespace (include "runnerd.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* runnerd and its proxy are pinned to one version. */}}
{{- define "runnerd.tag" -}}
{{- .Values.image.tag | default .Chart.AppVersion -}}
{{- end -}}

{{/* Every namespace runs are placed in, the default (runsNamespace) first, as a JSON list. */}}
{{- define "runnerd.runsNamespaces" -}}
{{- toJson (prepend (.Values.extraRunsNamespaces | default list) .Values.runsNamespace) -}}
{{- end -}}

{{/*
runnerd.drives is "true" when runs on this runner may mount a drive (drives.enabled), else empty. One predicate
for the Deployment's WARDYN_RUNNERD_DRIVES and the runs Role's persistentvolumeclaims get rule, so the two never
disagree. A release whose values predate the drives block, or a null block or key, keeps drives off. A value that
is not a YAML boolean is refused, as the control-plane chart refuses its own: a quoted "false" is a non-empty
string, and a truthiness test would turn the feature and its Role rule on.
*/}}
{{- define "runnerd.drives" -}}
{{- $d := .Values.drives -}}
{{- if and (not (kindIs "invalid" $d)) (not (kindIs "map" $d)) -}}
{{- fail (printf "wardyn-runnerd: drives must be a map holding enabled, got %v (%s)." $d (kindOf $d)) -}}
{{- end -}}
{{- $d = $d | default dict -}}
{{- if and (hasKey $d "enabled") (not (kindIs "invalid" $d.enabled)) (not (kindIs "bool" $d.enabled)) -}}
{{- fail (printf "wardyn-runnerd: drives.enabled must be true or false, got %v (%s). Write it unquoted, and use --set, not --set-string." $d.enabled (kindOf $d.enabled)) -}}
{{- end -}}
{{- if and (hasKey $d "enabled") (kindIs "bool" $d.enabled) $d.enabled }}true{{ end -}}
{{- end -}}

{{- define "runnerd.validate" -}}
{{- if not .Values.org -}}
{{- fail "wardyn-runnerd: org is required (the organisation's public HTTPS URL)." -}}
{{- end -}}
{{- if not .Values.runsNamespace -}}
{{- fail "wardyn-runnerd: runsNamespace is required: a pre-existing namespace dedicated to this runner's runs." -}}
{{- end -}}
{{- if eq .Values.runsNamespace .Release.Namespace -}}
{{- fail "wardyn-runnerd: runsNamespace must not be the release namespace: a run pod there could name runnerd's ServiceAccount." -}}
{{- end -}}
{{- $runs := include "runnerd.runsNamespaces" . | fromJsonArray -}}
{{- range $i, $ns := $runs -}}
{{- if not (and $ns (kindIs "string" $ns)) -}}
{{- fail (printf "wardyn-runnerd: extraRunsNamespaces entry %v is not a namespace name." $ns) -}}
{{- end -}}
{{- if eq $ns $.Release.Namespace -}}
{{- fail (printf "wardyn-runnerd: runs namespace %q must not be the release namespace: a run pod there could name runnerd's ServiceAccount." $ns) -}}
{{- end -}}
{{- end -}}
{{- if ne (len $runs) (len (uniq $runs)) -}}
{{- fail (printf "wardyn-runnerd: runsNamespace and extraRunsNamespaces must be unique, got %s." (join ", " $runs)) -}}
{{- end -}}
{{- $workloads := .Values.workloads.namespaces | default list -}}
{{- range $ns := $workloads -}}
{{- if not (and $ns (kindIs "string" $ns)) -}}
{{- fail (printf "wardyn-runnerd: workloads.namespaces entry %v is not a namespace name." $ns) -}}
{{- end -}}
{{- end -}}
{{- if ne (len $workloads) (len (uniq $workloads)) -}}
{{- fail (printf "wardyn-runnerd: workloads.namespaces must be unique, got %s." (join ", " $workloads)) -}}
{{- end -}}
{{- if not (has .Values.sandbox.arch (list "amd64" "arm64")) -}}
{{- fail "wardyn-runnerd: sandbox.arch must be amd64 or arm64; a mixed cluster installs one release per arch." -}}
{{- end -}}
{{- if not .Values.registration.existingSecret -}}
{{- fail "wardyn-runnerd: registration.existingSecret is required: a Secret holding the registration token under the key \"token\"." -}}
{{- end -}}
{{- range $key := list "allowUnenforcedNetPol" "ackAmbientDefaultDeny" -}}
{{- if hasKey ($.Values.k8s | default dict) $key -}}
{{- fail (printf "wardyn-runnerd: k8s.%s is refused: runnerd boots only on an enforced NetworkPolicy canary verdict. Use a runs namespace no platform default-deny covers." $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}
