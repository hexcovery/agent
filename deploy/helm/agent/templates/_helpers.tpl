{{/*
Expand the name of the chart.
*/}}
{{- define "hexcovery-agent.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "hexcovery-agent.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "hexcovery-agent.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "hexcovery-agent.labels" -}}
helm.sh/chart: {{ include "hexcovery-agent.chart" . }}
{{ include "hexcovery-agent.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "hexcovery-agent.healthPort" -}}
{{- .Values.healthPort | default 5317 -}}
{{- end }}

{{/*
What Kubernetes asks both pods. Restarting loses the data held in memory, so
/live fails only for an agent that is stuck, and has to for a minute and a half.
*/}}
{{- define "hexcovery-agent.probes" -}}
livenessProbe:
  httpGet:
    path: /live
    port: {{ include "hexcovery-agent.healthPort" . }}
  initialDelaySeconds: 30
  periodSeconds: 15
  timeoutSeconds: 5
  failureThreshold: 6
readinessProbe:
  httpGet:
    path: /ready
    port: {{ include "hexcovery-agent.healthPort" . }}
  periodSeconds: 5
  timeoutSeconds: 5
{{- end }}

{{/*
Selector labels
*/}}
{{- define "hexcovery-agent.selectorLabels" -}}
app.kubernetes.io/name: {{ include "hexcovery-agent.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Service account of the DaemonSet (node role).
*/}}
{{- define "hexcovery-agent.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "hexcovery-agent.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
Secret holding the API key: an operator-managed one (server.existingSecret)
or the one this chart renders from server.apiKey.
*/}}
{{- define "hexcovery-agent.secretName" -}}
{{- default (include "hexcovery-agent.fullname" .) .Values.server.existingSecret }}
{{- end }}

{{- define "hexcovery-agent.secretKey" -}}
{{- default "api-key" .Values.server.existingSecretKey }}
{{- end }}

{{/*
Service account of the cluster agent Deployment.
*/}}
{{- define "hexcovery-agent.clusterServiceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (printf "%s-cluster" (include "hexcovery-agent.fullname" .)) .Values.clusterAgent.serviceAccountName }}
{{- else }}
{{- default "default" .Values.clusterAgent.serviceAccountName }}
{{- end }}
{{- end }}

{{/*
Whether the DaemonSet tails container logs, the one thing it needs root for.
"true" or empty.
*/}}
{{- define "hexcovery-agent.containerLogsEnabled" -}}
{{- if and .Values.logs.enabled .Values.logs.containerLogs.enabled }}true{{ end }}
{{- end }}

{{/*
Keys added after the first releases are read through these, with their
defaults: `helm upgrade --reuse-values` from an older release carries none of
them, and `default` cannot express a boolean whose default is true.
"true" or empty.
*/}}
{{- define "hexcovery-agent.hostMetricsEnabled" -}}
{{- $hm := .Values.hostMetrics | default dict }}
{{- if or (not (hasKey $hm "enabled")) $hm.enabled }}true{{ end }}
{{- end }}

{{- define "hexcovery-agent.kubeletTLSVerify" -}}
{{- $k := .Values.kubelet | default dict }}
{{- if hasKey $k "tlsVerify" }}{{ $k.tlsVerify }}{{ else }}true{{ end }}
{{- end }}

{{- define "hexcovery-agent.kubeletPort" -}}
{{- (.Values.kubelet | default dict).port | default 10250 }}
{{- end }}
