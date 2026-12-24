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
{{- /* Stalwart needs the services around it, and the nodes subnet its
     hostNetwork pods are matched by. */ -}}
{{- if get $v.enabled "stalwart" -}}
{{- range $need := list "concord-inbox" "concord-smtp" "concord-core" "stalwart-db" -}}
{{- if not (get $v.enabled $need) -}}
{{- fail (printf "enabled.stalwart needs %s enabled too" $need) -}}
{{- end -}}
{{- end -}}
{{- if not ($v.network | default dict).nodesSubnet -}}
{{- fail "enabled.stalwart needs network.nodesSubnet (the mail nodes' subnet: the relay's allowed peers and the reconciler's route)" -}}
{{- end -}}
{{- end -}}
{{- /* KumoMTA needs its injector, its log hook's receiver and its resolver,
     and the addresses those are matched by. */ -}}
{{- if get $v.enabled "kumomta" -}}
{{- range $need := list "concord-core" "concord-worker" "unbound" -}}
{{- if not (get $v.enabled $need) -}}
{{- fail (printf "enabled.kumomta needs %s enabled too" $need) -}}
{{- end -}}
{{- end -}}
{{- if not ($v.network | default dict).nodesSubnet -}}
{{- fail "enabled.kumomta needs network.nodesSubnet (the mail nodes' subnet: the core's and the worker's peers)" -}}
{{- end -}}
{{- end -}}
{{- /* Unbound's clients are matched by address, and its Service address is
     the one the resolver settings of the core and KumoMTA are derived from. */ -}}
{{- if get $v.enabled "unbound" -}}
{{- $net := $v.network | default dict -}}
{{- range $need := list "podCIDR" "nodesSubnet" "serviceCIDR" "resolverClusterIP" -}}
{{- if not (get $net $need) -}}
{{- fail (printf "enabled.unbound needs network.%s" $need) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* The console file server is routed by host. */ -}}
{{- if and (get $v.enabled "concord-console") (not $v.hosts.console) -}}
{{- fail "enabled.concord-console needs hosts.console (the Ingress of the web console)" -}}
{{- end -}}
{{- /* The inbox adapter without Stalwart has nothing to reconcile. */ -}}
{{- if and (get $v.enabled "concord-inbox") (not (get $v.enabled "stalwart")) -}}
{{- fail "enabled.concord-inbox needs stalwart enabled too (the reconciler has nothing to reconcile without it)" -}}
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

{{- /* Values of a platform chart derived from apps.yaml (valuesObject wins
     over its value files): Traefik trusts the PROXY header from exactly the
     ingress load balancer's private address. */}}
{{- define "concord-apps.platformValues" -}}
{{- $net := .root.Values.network | default dict -}}
{{- $lbs := $net.loadBalancers | default dict -}}
{{- if and (eq .name "traefik") $lbs.ingress -}}
{{- $pp := dict "proxyProtocol" (dict "trustedIPs" (list (printf "%s/32" $lbs.ingress))) -}}
{{- toYaml (dict "ports" (dict "web" $pp "websecure" $pp)) -}}
{{- end -}}
{{- end -}}
