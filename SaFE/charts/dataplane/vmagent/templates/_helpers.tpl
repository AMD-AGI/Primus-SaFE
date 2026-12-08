{{/* The ServiceAccount the VMAgent runs as. */}}
{{- define "vmagent.serviceAccountName" -}}
{{- .Values.vmagent.rbac.serviceAccountName | default (printf "vmagent-%s-scrape" .Values.vmagent.name) -}}
{{- end }}
