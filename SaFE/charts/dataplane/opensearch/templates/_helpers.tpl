{{/* The Secret with the admin user's username and password. */}}
{{- define "opensearch.adminSecretName" -}}
{{- .Values.opensearch.adminSecretName | default (printf "%s-admin-password" .Values.opensearch.name) -}}
{{- end }}
