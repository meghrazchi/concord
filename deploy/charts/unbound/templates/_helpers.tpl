{{- define "unbound.labels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: concord
{{- end -}}

{{- define "unbound.selectorLabels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "unbound.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag }}
{{- end -}}
{{- end -}}

{{- define "unbound.validate" -}}
{{- if not .Values.accessControl -}}
{{- fail "unbound: accessControl needs at least one CIDR (the clients that may query; everything else is refused)" -}}
{{- end -}}
{{- range .Values.accessControl -}}
{{- if has . (list "0.0.0.0/0" "::/0") -}}
{{- fail "unbound: accessControl must not open the resolver to everyone (an open resolver is an amplification vector)" -}}
{{- end -}}
{{- end -}}
{{- end -}}
