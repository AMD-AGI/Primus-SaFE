{{/*
Expand the name of the chart.
*/}}
{{- define "dataplane-api.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "dataplane-api.fullname" -}}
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
{{- define "dataplane-api.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "dataplane-api.labels" -}}
helm.sh/chart: {{ include "dataplane-api.chart" . }}
{{ include "dataplane-api.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "dataplane-api.selectorLabels" -}}
app.kubernetes.io/name: {{ include "dataplane-api.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app: {{ include "dataplane-api.name" . }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "dataplane-api.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "dataplane-api.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
The Service name, which callers put in the service proxy path.
*/}}
{{- define "dataplane-api.serviceName" -}}
{{- .Values.service.name | default (include "dataplane-api.fullname" .) }}
{{- end }}

{{/*
The Service of the Prometheus routes alone.
*/}}
{{- define "dataplane-api.prometheusServiceName" -}}
{{- .Values.service.prometheus.name | default (printf "%s-prometheus" (include "dataplane-api.fullname" .)) }}
{{- end }}

{{/*
The Secret (username, password) dataplane-api signs in to OpenSearch with: the generated one of the chart's own
user, or the existing one.
*/}}
{{- define "dataplane-api.opensearchSecret" -}}
{{- if .Values.opensearch.user.create }}
{{- printf "%s-opensearch" (include "dataplane-api.fullname" .) }}
{{- else if .Values.opensearch.existingSecret }}
{{- .Values.opensearch.existingSecret }}
{{- else if .Values.opensearch.url }}
{{- fail "opensearch.user.create is false and opensearch.existingSecret is empty: dataplane-api would sign in to OpenSearch with no credentials" }}
{{- end }}
{{- end }}
