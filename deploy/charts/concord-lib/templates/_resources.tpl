{{- define "concord-lib.service" -}}
{{- $w := .w -}}
{{- $svc := $w.service | default dict -}}
apiVersion: v1
kind: Service
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
  {{- with $svc.annotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
spec:
  type: {{ $svc.type | default "ClusterIP" }}
  {{- if and (has ($svc.type | default "ClusterIP") (list "LoadBalancer" "NodePort")) $svc.externalTrafficPolicy }}
  # Local keeps the client's source address, which per-IP limits need.
  externalTrafficPolicy: {{ $svc.externalTrafficPolicy }}
  {{- end }}
  selector:
    {{- include "concord-lib.selectorLabels" . | nindent 4 }}
  ports:
    {{- range $w.ports }}
    - name: {{ .name }}
      port: {{ .port }}
      targetPort: {{ .name }}
      protocol: TCP
      {{- if and .nodePort (has ($svc.type | default "ClusterIP") (list "LoadBalancer" "NodePort")) }}
      nodePort: {{ .nodePort }}
      {{- end }}
    {{- end }}
{{- end -}}

{{- define "concord-lib.serviceAccount" -}}
apiVersion: v1
kind: ServiceAccount
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
  {{- with (.w.serviceAccount | default dict).annotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
automountServiceAccountToken: false
{{- end -}}

{{- define "concord-lib.pdb" -}}
{{- $pdb := .w.podDisruptionBudget -}}
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  {{- if hasKey $pdb "minAvailable" }}
  minAvailable: {{ $pdb.minAvailable }}
  {{- else }}
  maxUnavailable: {{ $pdb.maxUnavailable | default 1 }}
  {{- end }}
  # Pods that never became ready may always be evicted, so a broken
  # rollout does not block node drains.
  unhealthyPodEvictionPolicy: AlwaysAllow
  selector:
    matchLabels:
      {{- include "concord-lib.selectorLabels" . | nindent 6 }}
{{- end -}}

{{- define "concord-lib.hpa" -}}
{{- $a := .w.autoscaling -}}
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  scaleTargetRef:
    apiVersion: {{ include "concord-lib.workloadAPIVersion" . }}
    kind: {{ include "concord-lib.workloadKind" . }}
    name: {{ .name }}
  minReplicas: {{ $a.minReplicas }}
  maxReplicas: {{ $a.maxReplicas }}
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: {{ $a.targetCPUUtilizationPercentage }}
  behavior:
    scaleDown:
      stabilizationWindowSeconds: 300
      policies:
        - type: Pods
          value: 1
          periodSeconds: 60
{{- end -}}

{{- /* KEDA: scale a queue consumer on its backlog (NATS JetStream pending
     messages, read from VictoriaMetrics) and on CPU. */}}
{{- define "concord-lib.scaledObject" -}}
{{- $k := .w.keda -}}
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  scaleTargetRef:
    apiVersion: {{ include "concord-lib.workloadAPIVersion" . }}
    kind: {{ include "concord-lib.workloadKind" . }}
    name: {{ .name }}
  minReplicaCount: {{ $k.minReplicas }}
  maxReplicaCount: {{ $k.maxReplicas }}
  pollingInterval: 15
  cooldownPeriod: 300
  advanced:
    horizontalPodAutoscalerConfig:
      behavior:
        scaleDown:
          stabilizationWindowSeconds: 300
          policies:
            - type: Pods
              value: 1
              periodSeconds: 60
  triggers:
    - type: prometheus
      name: backlog
      metadata:
        serverAddress: {{ $k.prometheus.serverAddress | quote }}
        query: {{ $k.prometheus.query | quote }}
        threshold: {{ $k.prometheus.threshold | toString | quote }}
        # A metrics outage must not scale the consumers down to the minimum.
        ignoreNullValues: "false"
    - type: cpu
      metricType: Utilization
      metadata:
        value: {{ $k.targetCPUUtilizationPercentage | toString | quote }}
{{- end -}}

{{- /* One NetworkPolicy peer: {app, namespace, labels, cidr, except}. */}}
{{- define "concord-lib.peer" -}}
{{- if .cidr -}}
- ipBlock:
    cidr: {{ .cidr | quote }}
    {{- with .except }}
    except:
      {{- range . }}
      - {{ . | quote }}
      {{- end }}
    {{- end }}
{{- else -}}
{{- $labels := .labels | default dict -}}
{{- if .app }}{{ $labels = merge (dict "app.kubernetes.io/name" .app) $labels }}{{ end -}}
{{- if not (or $labels .namespace) }}{{ fail "networkPolicy peer needs app, labels, namespace or cidr" }}{{ end -}}
{{- $sel := dict -}}
{{- with .namespace }}{{ $_ := set $sel "namespaceSelector" (dict "matchLabels" (dict "kubernetes.io/metadata.name" .)) }}{{ end -}}
{{- with $labels }}{{ $_ := set $sel "podSelector" (dict "matchLabels" .) }}{{ end -}}
{{- list $sel | toYaml -}}
{{- end -}}
{{- end -}}

{{- /* Default-deny NetworkPolicy of the workload: only the listed peers may
     reach its public ports, only the monitoring namespace its admin port,
     and it may reach only DNS and the listed destinations. */}}
{{- define "concord-lib.networkPolicy" -}}
{{- $w := .w -}}
{{- $np := $w.networkPolicy -}}
{{- $root := .root -}}
{{- /* Istio ambient (ztunnel) carries pod-to-pod traffic in HBONE tunnels
     to port 15008 of the destination pod, so in-cluster rules allow it too. */ -}}
{{- $ambient := ne ($np.ambient | toString) "false" -}}
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  podSelector:
    matchLabels:
      {{- include "concord-lib.selectorLabels" . | nindent 6 }}
  policyTypes: [Ingress, Egress]
  ingress:
    {{- /* Fail closed: an empty "from" would allow every source. */}}
    {{- $from := concat ($np.ingressFrom | default list) ($np.extraIngressFrom | default list) }}
    {{- if and $from $w.ports }}
    - from:
        {{- range $from }}
        {{- include "concord-lib.peer" . | nindent 8 }}
        {{- end }}
      ports:
        {{- range $w.ports }}
        - port: {{ .containerPort }}
          protocol: TCP
        {{- end }}
        {{- if $ambient }}
        - port: 15008
          protocol: TCP
        {{- end }}
    {{- end }}
    {{- if $ambient }}
    # Istio ambient: kubelet probes arrive SNATed from this link-local
    # address (istio-cni), not from the node.
    - from:
        - ipBlock:
            cidr: 169.254.7.127/32
      ports:
        - port: {{ $root.Values.adminPort }}
          protocol: TCP
    {{- end }}
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: {{ $np.monitoringNamespace | default "monitoring" | quote }}
      ports:
        - port: {{ $root.Values.adminPort }}
          protocol: TCP
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: {{ $np.dnsNamespace | default "kube-system" | quote }}
          podSelector:
            matchLabels:
              k8s-app: kube-dns
      ports:
        - port: 53
          protocol: UDP
        - port: 53
          protocol: TCP
    {{- range (concat ($np.egressTo | default list) ($np.extraEgressTo | default list)) }}
    {{- $ports := .ports | default list }}
    {{- if and $ambient (not .cidr) $ports }}{{ $ports = append $ports 15008 }}{{ end }}
    - to:
        {{- include "concord-lib.peer" . | nindent 8 }}
      {{- with $ports }}
      ports:
        {{- range . }}
        {{- /* A bare number is a TCP port; {port, protocol} names another one (DNS is UDP). */}}
        {{- if kindIs "map" . }}
        - port: {{ .port }}
          protocol: {{ .protocol | default "TCP" }}
        {{- else }}
        - port: {{ . }}
          protocol: TCP
        {{- end }}
        {{- end }}
      {{- end }}
    {{- end }}
{{- end -}}

{{- /* Istio AuthorizationPolicy (enforced by ztunnel at L4): only the
     listed workload identities (SPIFFE, by ServiceAccount) reach the public
     ports; the admin port stays open to scrapers. Defense in depth on top of
     the NetworkPolicy and the core's own per-RPC token checks. */}}
{{- define "concord-lib.authorizationPolicy" -}}
{{- $ap := .w.authorizationPolicy -}}
{{- $root := .root -}}
apiVersion: security.istio.io/v1
kind: AuthorizationPolicy
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  selector:
    matchLabels:
      {{- include "concord-lib.selectorLabels" . | nindent 6 }}
  action: ALLOW
  rules:
    - from:
        - source:
            principals:
              {{- range $ap.allowedServiceAccounts }}
              - {{ printf "%s/ns/%s/sa/%s" ($ap.trustDomain | default "cluster.local") (.namespace | default $root.Release.Namespace) .name | quote }}
              {{- end }}
      to:
        - operation:
            ports:
              {{- range .w.ports }}
              - {{ .containerPort | toString | quote }}
              {{- end }}
    - to:
        - operation:
            ports: [{{ $root.Values.adminPort | toString | quote }}]
{{- end -}}

{{- /* One ExternalSecret per Secret the workload reads, synced from the
     OpenBao ClusterSecretStore. Values never live in Git. */}}
{{- define "concord-lib.externalSecrets" -}}
{{- $es := .w.externalSecrets -}}
{{- $ctx := . -}}
{{- range $secretName, $s := $es.secrets }}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: {{ $secretName }}
  labels:
    {{- include "concord-lib.labels" $ctx | nindent 4 }}
spec:
  refreshInterval: {{ $s.refreshInterval | default $es.refreshInterval | default "1h" | quote }}
  secretStoreRef:
    kind: {{ $es.secretStoreRef.kind }}
    name: {{ $es.secretStoreRef.name }}
  target:
    name: {{ $secretName }}
    creationPolicy: Owner
    deletionPolicy: Retain
    {{- with $s.template }}
    template:
      engineVersion: v2
      {{- toYaml . | nindent 6 }}
    {{- end }}
  data:
    {{- range $key, $property := $s.keys }}
    - secretKey: {{ $key }}
      remoteRef:
        key: {{ $s.remoteKey | quote }}
        property: {{ $property | quote }}
    {{- end }}
{{- end }}
{{- end -}}

{{- /* Name of the TLS Secret (and Certificate) of one host. */}}
{{- define "concord-lib.tlsSecret" -}}
{{- $n := printf "%s-tls-%s" .name (.host | replace "." "-") -}}
{{- if gt (len $n) 63 -}}
{{- $n = printf "%s-%s" ($n | trunc 52 | trimSuffix "-") (sha256sum .host | trunc 10) -}}
{{- end -}}
{{- $n -}}
{{- end -}}

{{- /* Public routes of a workload: an Ingress (TLS on every host), one
     cert-manager Certificate per host, so a host whose DNS is wrong fails
     alone, and a Traefik middleware with the per-client rate limit and
     request body cap. .rules is a JSON list of {host, paths}. */}}
{{- define "concord-lib.ingress" -}}
{{- $ing := .w.ingress -}}
{{- $ctx := . -}}
{{- $rules := fromJsonArray .rules -}}
{{- if not $rules -}}
{{- fail (printf "%s: ingress.enabled needs at least one host" .name) -}}
{{- end -}}
{{- $limits := $ing.limits | default dict -}}
{{- $annotations := dict -}}
{{- if eq ($ing.className | default "") "traefik" -}}
{{- $_ := set $annotations "traefik.ingress.kubernetes.io/router.entrypoints" "websecure" -}}
{{- $_ := set $annotations "traefik.ingress.kubernetes.io/router.tls" "true" -}}
{{- if $limits.enabled -}}
{{- $_ := set $annotations "traefik.ingress.kubernetes.io/router.middlewares" (printf "%s-%s-limits@kubernetescrd" .root.Release.Namespace .name) -}}
{{- end -}}
{{- end -}}
{{- range $k, $v := ($ing.annotations | default dict) }}{{ $_ := set $annotations $k $v }}{{ end -}}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
  {{- with $annotations }}
  annotations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
spec:
  {{- with $ing.className }}
  ingressClassName: {{ . | quote }}
  {{- end }}
  tls:
    {{- range $rules }}
    - hosts: [{{ .host | quote }}]
      secretName: {{ include "concord-lib.tlsSecret" (dict "name" $ctx.name "host" .host) }}
    {{- end }}
  rules:
    {{- range $rules }}
    - host: {{ .host | quote }}
      http:
        paths:
          {{- range .paths }}
          - path: {{ . | quote }}
            pathType: Prefix
            backend:
              service:
                name: {{ $ctx.name }}
                port:
                  name: {{ $ing.servicePort | default "http" }}
          {{- end }}
    {{- end }}
{{- if (($ing.certificate | default dict).enabled) }}
{{- range $rules }}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ include "concord-lib.tlsSecret" (dict "name" $ctx.name "host" .host) }}
  labels:
    {{- include "concord-lib.labels" $ctx | nindent 4 }}
spec:
  secretName: {{ include "concord-lib.tlsSecret" (dict "name" $ctx.name "host" .host) }}
  dnsNames:
    - {{ .host | quote }}
  privateKey:
    algorithm: ECDSA
    size: 256
    rotationPolicy: Always
  renewBefore: 720h
  issuerRef:
    {{- toYaml $ing.certificate.issuerRef | nindent 4 }}
{{- end }}
{{- end }}
{{- if and $limits.enabled (eq ($ing.className | default "") "traefik") }}
---
# Per-client limits at the ingress: the client address is the TCP peer
# after the PROXY protocol header of the load balancer.
apiVersion: traefik.io/v1alpha1
kind: Middleware
metadata:
  name: {{ .name }}-limits
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
spec:
  rateLimit:
    average: {{ $limits.average }}
    burst: {{ $limits.burst }}
    period: {{ $limits.period | default "1s" }}
  {{- with $limits.maxRequestBodyBytes }}
  buffering:
    maxRequestBodyBytes: {{ . | int64 }}
    memRequestBodyBytes: {{ min (. | int64) 1048576 }}
  {{- end }}
{{- end }}
{{- end -}}

{{- /* Every resource of one workload. */}}
{{- define "concord-lib.component" -}}
{{- $w := .w }}
---
{{ include "concord-lib.workload" . }}
{{- if $w.ports }}
---
{{ include "concord-lib.service" . }}
{{- end }}
---
{{ include "concord-lib.serviceAccount" . }}
---
{{ include "concord-lib.pdb" . }}
{{- if and $w.autoscaling $w.autoscaling.enabled }}
---
{{ include "concord-lib.hpa" . }}
{{- end }}
{{- if and $w.keda $w.keda.enabled }}
---
{{ include "concord-lib.scaledObject" . }}
{{- end }}
{{- if and $w.networkPolicy $w.networkPolicy.enabled }}
---
{{ include "concord-lib.networkPolicy" . }}
{{- end }}
{{- if and $w.authorizationPolicy $w.authorizationPolicy.enabled }}
---
{{ include "concord-lib.authorizationPolicy" . }}
{{- end }}
{{- if and $w.externalSecrets $w.externalSecrets.enabled }}
{{ include "concord-lib.externalSecrets" . }}
{{- end }}
{{- if and $w.ingress $w.ingress.enabled }}
---
{{ include "concord-lib.ingress" . }}
{{- end }}
{{- end -}}
