{{- define "doppel.labels" -}}
app.kubernetes.io/name: doppel
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "doppel.secret" -}}
{{ .Values.existingSecret | default (printf "%s-token" .Release.Name) }}
{{- end }}

{{- define "doppel.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag }}
{{- end }}

{{- define "doppel.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities: {drop: [ALL]}
{{- end }}

{{/* Go sees the node's CPUs, not the container's limit. With 64 threads and 2
     CPUs, Linux would stop the whole process for most of every 100 ms. */}}
{{- define "doppel.goProcs" -}}
- name: GOMAXPROCS
  valueFrom: {resourceFieldRef: {resource: limits.cpu}}
{{- end }}
