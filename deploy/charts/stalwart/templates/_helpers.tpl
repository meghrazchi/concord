{{- define "stalwart.labels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: concord
{{- end -}}

{{- define "stalwart.selectorLabels" -}}
app.kubernetes.io/name: {{ .Values.fullname }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /* image <image values>: by digest when set, else by tag. */ -}}
{{- define "stalwart.image" -}}
{{- if .digest -}}
{{ .repository }}@{{ .digest }}
{{- else -}}
{{ .repository }}:{{ .tag }}
{{- end -}}
{{- end -}}

{{- define "stalwart.containerSecurityContext" -}}
allowPrivilegeEscalation: false
privileged: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- /* The in-cluster names of the management Service. */ -}}
{{- define "stalwart.managementDNSNames" -}}
- {{ .Values.fullname }}
- {{ .Values.fullname }}.{{ .Release.Namespace }}.svc
- {{ .Values.fullname }}.{{ .Release.Namespace }}.svc.cluster.local
{{- end -}}

{{- define "stalwart.validate" -}}
{{- $r := .Values.relay -}}
{{- if not $r.clientIdentity -}}
{{- fail "stalwart: relay.clientIdentity is required (the SPIFFE ID in the relay client certificate; the app-of-apps sets it, and concord-smtp's relay.allowedClients must list the same value)" -}}
{{- end -}}
{{- if not (hasPrefix "spiffe://" $r.clientIdentity) -}}
{{- fail "stalwart: relay.clientIdentity must be a spiffe:// URI" -}}
{{- end -}}
{{- if not .Values.config.hostname -}}
{{- fail "stalwart: config.hostname is required (the MX name in the banner and EHLO)" -}}
{{- end -}}
{{- if and .Values.publicTls.enabled (not .Values.publicTls.dnsNames) -}}
{{- fail "stalwart: publicTls.enabled needs publicTls.dnsNames (the MX, IMAP and POP3 host names)" -}}
{{- end -}}
{{- if and .Values.blobBackup.enabled (not .Values.blobBackup.destination.bucket) -}}
{{- fail "stalwart: blobBackup.enabled needs blobBackup.destination.bucket (the off-site bucket)" -}}
{{- end -}}
{{- end -}}
