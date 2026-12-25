{{- define "tgo.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "tgo.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 50 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 50 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 50 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/* Name of objects outside the namespace of the release: it carries that namespace, so that two releases never share one. */}}
{{- define "tgo.clusterName" -}}
{{- printf "%s.%s" (include "tgo.fullname" .) .Release.Namespace }}
{{- end }}

{{- define "tgo.selectorLabels" -}}
app.kubernetes.io/name: {{ include "tgo.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: operator
{{- end }}

{{- define "tgo.chartLabels" -}}
{{ include "tgo.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/part-of: topology-gateway-operator
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* merge keeps the first value of a key: user labels never replace the ones of the chart. */}}
{{- define "tgo.labels" -}}
{{- merge (include "tgo.chartLabels" . | fromYaml) .Values.commonLabels | toYaml }}
{{- end }}

{{- define "tgo.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "tgo.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- required "serviceAccount.name is required when serviceAccount.create is false" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/* repository:tag or repository@digest. Input: dict "image" and "root". */}}
{{- define "tgo.image" -}}
{{- if .image.digest }}
{{- printf "%s@%s" .image.repository .image.digest }}
{{- else }}
{{- printf "%s:%s" .image.repository (default .root.Chart.AppVersion .image.tag) }}
{{- end }}
{{- end }}

{{- define "tgo.webhookService" -}}
{{ include "tgo.fullname" . }}-webhook
{{- end }}

{{- define "tgo.webhookSecret" -}}
{{- if .Values.webhook.certManager.enabled }}
{{- include "tgo.fullname" . }}-webhook-tls
{{- else }}
{{- required "webhook.existingSecret is required when webhook.certManager.enabled is false" .Values.webhook.existingSecret }}
{{- end }}
{{- end }}
