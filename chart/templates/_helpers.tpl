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
there. No secrets rule by design (§7.1: the Operator never reads Secrets). */}}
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
{{- if .Values.adapters.kagent.enabled }}
- apiGroups: ["api.kagent.dev"]
  resources: ["agents", "agenttemplates", "modelconfigs", "remotemcpservers", "harnesses", "egresspolicies"]
  verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
{{- end }}
{{- end -}}
