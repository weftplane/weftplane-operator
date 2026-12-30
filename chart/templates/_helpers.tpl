{{/* Expands the chart name. */}}
{{- define "weftplane-operator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* Expands the fully qualified app name. */}}
{{- define "weftplane-operator.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- printf "%s" $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{/* Common labels. */}}
{{- define "weftplane-operator.labels" -}}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
app.kubernetes.io/name: {{ include "weftplane-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: weftplane
{{- end }}

{{/* Selector labels. */}}
{{- define "weftplane-operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "weftplane-operator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Expands the service account name. */}}
{{- define "weftplane-operator.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "weftplane-operator.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* Per-namespace rule set — §7.1 rows 1-5, all namespaced
(the kagent row renders only when the adapter is enabled). Consumed by
rbac-namespaced.yaml; the release namespace additionally gets lease verbs
there. The only secrets rule is the write-only §7.5 gateway lease grant
(create/update/patch, never get/list/watch) when gatewayLease.enabled. */}}
{{- define "weftplane-operator.namespacedRules" -}}
- apiGroups: ["agents.weftplane.io"]
  resources: ["agentreleases", "mcpartifacts"]
  verbs: ["get", "list", "watch", "update", "patch"]
- apiGroups: ["agents.weftplane.io"]
  resources: ["agentreleases/status", "mcpartifacts/status"]
  verbs: ["get", "update", "patch"]
- apiGroups: ["agents.weftplane.io"]
  resources: ["agentdefinitions", "agentskills", "agentprompts"]
  verbs: ["get", "list", "watch", "update", "patch"]
- apiGroups: ["agents.weftplane.io"]
  resources: ["agentdefinitions/status", "agentskills/status", "agentprompts/status"]
  verbs: ["get", "update", "patch"]
- apiGroups: ["agents.weftplane.io"]
  resources: ["agentpolicies", "agentfleets", "agentworkflows"]
  verbs: ["get", "list", "watch"]
- apiGroups: ["apps"]
  resources: ["deployments"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
- apiGroups: [""]
  resources: ["services", "configmaps"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
- apiGroups: ["events.k8s.io"]
  resources: ["events"]
  verbs: ["create", "patch", "update"]
- apiGroups: [""]
  resources: ["events"]
  verbs: ["create", "patch", "update"]
- apiGroups: [""]
  resources: ["serviceaccounts"]
  verbs: ["get"]
{{- if .Values.gatewayLease.enabled }}
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["create", "update", "patch"]
{{- end }}
{{- if .Values.adapters.kagent.enabled }}
- apiGroups: ["api.kagent.dev"]
  resources: ["agents", "agenttemplates", "modelconfigs", "remotemcpservers", "harnesses", "egresspolicies"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
{{- end }}
{{- end -}}

{{/* Validated networkPolicy.apiserverPodPorts as a comma-separated list of
integer ports in 1..65535. Accepts a YAML/JSON list, empty []/{}, bracket JSON
strings, brace/CSV strings, and a scalar int/string as one port; rejects null,
non-empty maps, non-numeric, fractional, negative, and out-of-range values at
render time. */}}
{{- define "weftplane-operator.apiserverPodPorts" -}}
{{- $raw := .Values.networkPolicy.apiserverPodPorts -}}
{{- $items := list -}}
{{- if eq (kindOf $raw) "invalid" -}}
{{- fail "networkPolicy.apiserverPodPorts must not be null" -}}
{{- else if kindIs "slice" $raw -}}
{{- $items = $raw -}}
{{- else if kindIs "map" $raw -}}
{{- if gt (len $raw) 0 -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: map must be empty, got %d entries" (len $raw)) -}}
{{- end -}}
{{- else if kindIs "string" $raw -}}
{{- $s := trim $raw -}}
{{- if or (eq $s "") (eq $s "[]") (eq $s "{}") -}}
{{- /* explicit opt-out */ -}}
{{- else if hasPrefix "[" $s -}}
{{- if not (hasSuffix "]" $s) -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: malformed JSON list %q" $raw) -}}
{{- end -}}
{{- $inner := trim (trimSuffix "]" (trimPrefix "[" $s)) -}}
{{- if ne $inner "" -}}
{{- if not (regexMatch "^[0-9]+([[:space:]]*,[[:space:]]*[0-9]+)*$" $inner) -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: malformed JSON list %q" $raw) -}}
{{- end -}}
{{- $items = splitList "," $inner -}}
{{- end -}}
{{- else if and (hasPrefix "{" $s) (hasSuffix "}" $s) -}}
{{- $inner := trim (trimSuffix "}" (trimPrefix "{" $s)) -}}
{{- if ne $inner "" -}}
{{- $items = splitList "," $inner -}}
{{- end -}}
{{- else -}}
{{- $items = splitList "," $s -}}
{{- end -}}
{{- else if or (kindIs "int" $raw) (kindIs "int8" $raw) (kindIs "int16" $raw) (kindIs "int32" $raw) (kindIs "int64" $raw) (kindIs "uint" $raw) (kindIs "uint8" $raw) (kindIs "uint16" $raw) (kindIs "uint32" $raw) (kindIs "uint64" $raw) (kindIs "float32" $raw) (kindIs "float64" $raw) -}}
{{- $items = list $raw -}}
{{- else -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: unsupported value type %s" (kindOf $raw)) -}}
{{- end -}}
{{- $out := list -}}
{{- range $item := $items -}}
{{- $skip := false -}}
{{- $f := 0.0 -}}
{{- if kindIs "string" $item -}}
{{- $v := trim $item -}}
{{- if eq $v "" -}}
{{- $skip = true -}}
{{- else -}}
{{- if not (regexMatch "^[0-9]+$" $v) -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: invalid port %q (must be an integer 1..65535)" $v) -}}
{{- end -}}
{{- $f = float64 $v -}}
{{- end -}}
{{- else if or (kindIs "int" $item) (kindIs "int8" $item) (kindIs "int16" $item) (kindIs "int32" $item) (kindIs "int64" $item) (kindIs "uint" $item) (kindIs "uint8" $item) (kindIs "uint16" $item) (kindIs "uint32" $item) (kindIs "uint64" $item) (kindIs "float32" $item) (kindIs "float64" $item) -}}
{{- $f = float64 $item -}}
{{- else -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: port must be an integer 1..65535, got %s (%v)" (kindOf $item) $item) -}}
{{- end -}}
{{- if not $skip -}}
{{- if ne $f (floor $f) -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: port must be an integer 1..65535, got %v" $item) -}}
{{- end -}}
{{- if or (lt $f 1.0) (gt $f 65535.0) -}}
{{- fail (printf "networkPolicy.apiserverPodPorts: port must be between 1 and 65535, got %v" $item) -}}
{{- end -}}
{{- $out = append $out (toString (int $f)) -}}
{{- end -}}
{{- end -}}
{{- join "," $out -}}
{{- end -}}
