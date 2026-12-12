{{- define "kumomta.labels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: concord
{{- end -}}

{{- define "kumomta.selectorLabels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /* image <image values>: by digest when set, else by tag. */ -}}
{{- define "kumomta.image" -}}
{{- if .digest -}}
{{ .repository }}@{{ .digest }}
{{- else -}}
{{ .repository }}:{{ .tag }}
{{- end -}}
{{- end -}}

{{- /* The in-cluster names of the injection Service (the certificate's SANs). */ -}}
{{- define "kumomta.dnsNames" -}}
- {{ .Values.fullname }}
- {{ .Values.fullname }}.{{ .Release.Namespace }}
- {{ .Values.fullname }}.{{ .Release.Namespace }}.svc
- {{ .Values.fullname }}.{{ .Release.Namespace }}.svc.cluster.local
{{- end -}}

{{- define "kumomta.validate" -}}
{{- if not .Values.hook.url -}}
{{- fail "kumomta: hook.url is required (concord-worker's log hook: without it delivery results are lost)" -}}
{{- end -}}
{{- if and .Values.egress.byNode (not .Values.persistence.storageClassName) -}}
{{- fail "kumomta: persistence.storageClassName is required with egress.byNode (the spool belongs on a local-disk class, never the cluster default, which may be network storage: docs/DEPLOYMENT.md section 7)" -}}
{{- end -}}
{{- range .Values.resolver.servers -}}
{{- if not (regexMatch "^[0-9.]+:[0-9]+$" .) -}}
{{- fail (printf "kumomta: resolver.servers entry %q must be IP:port (KumoMTA takes an address, not a name)" .) -}}
{{- end -}}
{{- end -}}
{{- end -}}
