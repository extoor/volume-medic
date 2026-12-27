{{- define "vm.labels" -}}
app.kubernetes.io/name: volume-medic
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}
{{- define "vm.meta" -}}
name: volume-medic
labels: {{- include "vm.labels" . | nindent 2 }}
{{- end }}
{{- define "vm.subjects" -}}
subjects:
  - {kind: ServiceAccount, name: volume-medic, namespace: {{ .Release.Namespace }}}
{{- end }}
