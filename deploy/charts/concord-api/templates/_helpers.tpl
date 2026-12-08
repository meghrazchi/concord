{{- define "concord.name" -}}
{{- .Chart.Name -}}
{{- end -}}

{{- define "concord.labels" -}}
app.kubernetes.io/name: {{ include "concord.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: concord
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}

{{- define "concord.selectorLabels" -}}
app.kubernetes.io/name: {{ include "concord.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "concord.image" -}}
{{- if .Values.image.digest -}}
{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}
{{- end -}}

{{- /* Edge role (concord-api --role=edge): its own Deployment, Service,
     ServiceAccount, HPA, PDB and NetworkPolicy, rendered when edge.enabled. */}}
{{- define "concord.edge.name" -}}
{{- printf "%s-edge" .Chart.Name -}}
{{- end -}}

{{- define "concord.edge.labels" -}}
app.kubernetes.io/name: {{ include "concord.edge.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: edge
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: concord
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}

{{- define "concord.edge.selectorLabels" -}}
app.kubernetes.io/name: {{ include "concord.edge.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- /* All public hosts of the edge: the unsubscribe host, then every
     mta-sts.<domain> host. */}}
{{- define "concord.edge.hosts" -}}
{{- $hosts := list -}}
{{- with .Values.edge.hosts.unsubscribe }}{{ $hosts = append $hosts . }}{{ end -}}
{{- range .Values.edge.hosts.mtaSTS }}{{ $hosts = append $hosts . }}{{ end -}}
{{- toJson $hosts -}}
{{- end -}}

{{- /* Secret name of the certificate of one host. */}}
{{- define "concord.edge.tlsSecret" -}}
{{- $n := printf "%s-tls-%s" (include "concord.edge.name" .root) (.host | replace "." "-") -}}
{{- if gt (len $n) 63 -}}
{{- $n = printf "%s-%s" ($n | trunc 52 | trimSuffix "-") (sha256sum .host | trunc 10) -}}
{{- end -}}
{{- $n -}}
{{- end -}}
