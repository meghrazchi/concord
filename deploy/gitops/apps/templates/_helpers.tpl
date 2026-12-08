{{- define "concord-apps.labels" -}}
app.kubernetes.io/part-of: concord
app.kubernetes.io/managed-by: argocd
concord.io/env: {{ .Values.environment | quote }}
{{- end -}}

{{- define "concord-apps.syncPolicy" -}}
syncPolicy:
  automated:
    prune: true
    selfHeal: true
  syncOptions:
    - CreateNamespace=true
    - ServerSideApply=true
    - PruneLast=true
  retry:
    limit: 5
    backoff:
      duration: 30s
      factor: 2
      maxDuration: 10m
{{- end -}}

{{- define "concord-apps.validate" -}}
{{- $v := .Values -}}
{{- if not (has $v.environment (list "dev" "staging" "prod")) -}}
{{- fail "environment must be dev, staging or prod" -}}
{{- end -}}
{{- range $name, $on := $v.enabled -}}
{{- if not (or (hasKey $v.platform $name) (hasKey $v.manifests $name) (hasKey $v.concord $name)) -}}
{{- fail (printf "enabled.%s names no entry of platform, manifests or concord" $name) -}}
{{- end -}}
{{- end -}}
{{- if $v.oauth.enabled -}}
{{- if not (and $v.hosts.console $v.hosts.mcp) -}}
{{- fail "oauth.enabled needs hosts.console (the issuer) and hosts.mcp (the resource)" -}}
{{- end -}}
{{- if not (and (get $v.enabled "concord-api") (get $v.enabled "concord-mcp")) -}}
{{- fail "oauth.enabled needs concord-api and concord-mcp enabled" -}}
{{- end -}}
{{- end -}}
{{- end -}}
