{{- /*
concord-lib.workload renders the workload: an Argo Rollouts canary when
rollout.enabled (docs/DEPLOYMENT.md §6), a Deployment otherwise. A
singleton (one pod that must never overlap a second, such as a control
loop that two copies would race) is one replica replaced with Recreate.
*/}}
{{- define "concord-lib.workload" -}}
{{- include "concord-lib.validate" . -}}
{{- $w := .w -}}
{{- $rollout := and $w.rollout $w.rollout.enabled -}}
apiVersion: {{ include "concord-lib.workloadAPIVersion" . }}
kind: {{ include "concord-lib.workloadKind" . }}
metadata:
  name: {{ .name }}
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
  {{- if $w.singleton }}
  annotations:
    # Exactly one pod by design (scripts/launch-check.sh accepts it).
    concord.io/singleton: "true"
  {{- end }}
spec:
  {{- if not (include "concord-lib.autoscaled" .) }}
  replicas: {{ $w.replicaCount }}
  {{- end }}
  revisionHistoryLimit: 5
  selector:
    matchLabels:
      {{- include "concord-lib.selectorLabels" . | nindent 6 }}
  {{- if $w.singleton }}
  # Singleton: the old pod is gone before the new one starts.
  strategy:
    type: Recreate
  {{- else if $rollout }}
  strategy:
    canary:
      # One extra pod at a time and never fewer ready pods than wanted.
      maxSurge: 1
      maxUnavailable: 0
      steps:
        {{- include "concord-lib.canarySteps" . | nindent 8 }}
  {{- else }}
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1
  {{- end }}
  template:
    {{- include "concord-lib.podTemplate" . | nindent 4 }}
{{- end -}}

{{- /* Canary steps: 5% → analysis → 25% → pause → analysis → 100%. The
     analysis runs against the canary pods only (their pod-template hash). */}}
{{- define "concord-lib.canarySteps" -}}
{{- $w := .w -}}
{{- $a := $w.rollout.analysis | default dict -}}
- setWeight: 5
{{- if $a.enabled }}
- analysis:
    templates:
      - templateName: slo-error-rate
        clusterScope: true
      - templateName: slo-latency-p99
        clusterScope: true
    args:
      {{- include "concord-lib.analysisArgs" . | nindent 6 }}
{{- else }}
- pause:
    duration: {{ $w.rollout.pauseAfterFirstStep | default "2m" }}
{{- end }}
- setWeight: 25
- pause:
    duration: {{ $w.rollout.pause | default "10m" }}
{{- if $a.enabled }}
- analysis:
    templates:
      - templateName: slo-error-rate
        clusterScope: true
    args:
      {{- include "concord-lib.analysisArgs" . | nindent 6 }}
{{- end }}
- setWeight: 100
{{- end -}}

{{- define "concord-lib.analysisArgs" -}}
{{- $a := .w.rollout.analysis -}}
- name: namespace
  value: {{ .root.Release.Namespace | quote }}
- name: pod-prefix
  value: {{ .name | quote }}
- name: canary-hash
  valueFrom:
    podTemplateHashValue: Latest
- name: requests-metric
  value: {{ $a.requestsMetric | quote }}
- name: request-filter
  value: {{ include "concord-lib.matchers" $a.requestFilter | quote }}
- name: error-matcher
  value: {{ $a.errorMatcher | quote }}
- name: latency-metric
  value: {{ $a.latencyMetric | quote }}
- name: latency-filter
  value: {{ include "concord-lib.matchers" $a.latencyFilter | quote }}
- name: max-error-rate
  value: {{ $a.maxErrorRate | toString | quote }}
- name: max-p99
  value: {{ $a.maxP99 | toString | quote }}
{{- end -}}

{{- /* Extra PromQL label matchers, appended to a selector: empty, or
     ",a=\"b\",c!~\"d\"". */}}
{{- define "concord-lib.matchers" -}}
{{- with . }},{{ . }}{{ end -}}
{{- end -}}

{{- define "concord-lib.podTemplate" -}}
{{- $w := .w -}}
{{- $root := .root -}}
{{- $annotations := dict -}}
{{- range $k, $v := ($w.podAnnotations | default dict) }}{{ $_ := set $annotations $k $v }}{{ end -}}
{{- with .podAnnotations }}{{ range $k, $v := (fromJson .) }}{{ $_ := set $annotations $k $v }}{{ end }}{{ end -}}
{{- with $root.Values.secretsRevision }}
{{- /* Secrets reach the pods as environment variables, which a running
     process never re-reads: bumping secretsRevision in Git rolls the pods
     after a rotation in OpenBao (docs/OPERATIONS.md). */ -}}
{{- $_ := set $annotations "concord.io/secrets-revision" (toString .) -}}
{{- end -}}
{{- $_ := set $annotations "prometheus.io/scrape" "true" -}}
{{- $_ := set $annotations "prometheus.io/port" (toString $root.Values.adminPort) -}}
{{- $_ := set $annotations "prometheus.io/path" "/metrics" -}}
metadata:
  labels:
    {{- include "concord-lib.labels" . | nindent 4 }}
    {{- with $w.podLabels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  annotations:
    {{- toYaml $annotations | nindent 4 }}
spec:
  serviceAccountName: {{ .name }}
  automountServiceAccountToken: false
  enableServiceLinks: false
  terminationGracePeriodSeconds: {{ $w.terminationGracePeriodSeconds }}
  {{- with $w.priorityClassName }}
  priorityClassName: {{ . | quote }}
  {{- end }}
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  {{- with $root.Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- $spread := $w.topologySpread | default dict }}
  {{- $hashKey := ternary "rollouts-pod-template-hash" "pod-template-hash" (and $w.rollout $w.rollout.enabled | default false) }}
  # Spread across zones (Hetzner locations) and nodes; soft by default so a
  # lost zone never leaves pods Pending (docs/DEPLOYMENT.md §7).
  topologySpreadConstraints:
    - maxSkew: 1
      topologyKey: topology.kubernetes.io/zone
      whenUnsatisfiable: {{ $spread.zone | default "ScheduleAnyway" }}
      labelSelector:
        matchLabels:
          {{- include "concord-lib.selectorLabels" . | nindent 10 }}
      matchLabelKeys: [{{ $hashKey }}]
    - maxSkew: 1
      topologyKey: kubernetes.io/hostname
      whenUnsatisfiable: {{ $spread.hostname | default "ScheduleAnyway" }}
      labelSelector:
        matchLabels:
          {{- include "concord-lib.selectorLabels" . | nindent 10 }}
      matchLabelKeys: [{{ $hashKey }}]
  affinity:
    {{- if $w.affinity }}
    {{- toYaml $w.affinity | nindent 4 }}
    {{- else }}
    # Never two replicas on one node when another node can take them.
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          podAffinityTerm:
            topologyKey: kubernetes.io/hostname
            labelSelector:
              matchLabels:
                {{- include "concord-lib.selectorLabels" . | nindent 16 }}
    {{- end }}
  {{- with ($w.nodeSelector | default $root.Values.nodeSelector) }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with ($w.tolerations | default $root.Values.tolerations) }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  containers:
    - name: {{ .name }}
      image: {{ include "concord-lib.image" . | quote }}
      imagePullPolicy: {{ $root.Values.image.pullPolicy }}
      {{- with $w.args }}
      args:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext:
        allowPrivilegeEscalation: false
        privileged: false
        readOnlyRootFilesystem: true
        runAsNonRoot: true
        capabilities:
          drop: ["ALL"]
        seccompProfile:
          type: RuntimeDefault
      ports:
        {{- range $w.ports }}
        - name: {{ .name }}
          containerPort: {{ .containerPort }}
          protocol: TCP
        {{- end }}
        - name: admin
          containerPort: {{ $root.Values.adminPort }}
          protocol: TCP
      env:
        - name: GOMEMLIMIT
          {{- include "concord-lib.gomemlimit" . | nindent 10 }}
        {{- range $k, $v := $w.env }}
        - name: {{ $k }}
          value: {{ $v | toString | quote }}
        {{- end }}
        {{- if $root.Values.trustInternalCA }}
        # The internal CA (trust-manager's concord-internal-ca ConfigMap)
        # next to the image's public roots: TLS to the data stores is
        # verified, and public endpoints still are.
        - name: SSL_CERT_DIR
          value: /etc/ssl/certs:/etc/concord/ca
        {{- end }}
        {{- if include "concord-lib.workloadTokenEnabled" $w }}
        # The projected token this workload presents to the Mail Core
        # (internal/platform/workload, ADR-022 addendum).
        - name: CONCORD_WORKLOAD_TOKEN_FILE
          value: {{ printf "%s/token" (include "concord-lib.workloadTokenPath" $w) | quote }}
        {{- end }}
        {{- with .extraEnv }}
        {{- . | nindent 8 }}
        {{- end }}
        {{- range $k, $ref := $w.secretEnv }}
        - name: {{ $k }}
          valueFrom:
            secretKeyRef:
              name: {{ $ref.secretName }}
              key: {{ $ref.key }}
        {{- end }}
      {{- with $w.preStopSleepSeconds }}
      # Keep serving while endpoint removal reaches every proxy; the binary
      # then fails /readyz, drains and exits (graceful shutdown contract).
      lifecycle:
        preStop:
          sleep:
            seconds: {{ . }}
      {{- end }}
      startupProbe:
        httpGet:
          path: /livez
          port: admin
        periodSeconds: 2
        failureThreshold: 30
      livenessProbe:
        httpGet:
          path: /livez
          port: admin
        periodSeconds: 10
        timeoutSeconds: 2
        failureThreshold: 3
      readinessProbe:
        httpGet:
          path: /readyz
          port: admin
        periodSeconds: 5
        timeoutSeconds: 2
        failureThreshold: 2
      resources:
        {{- toYaml $w.resources | nindent 8 }}
      volumeMounts:
        - name: tmp
          mountPath: /tmp
        {{- if $root.Values.trustInternalCA }}
        - name: internal-ca
          mountPath: /etc/concord/ca
          readOnly: true
        {{- end }}
        {{- range $w.secretFiles }}
        - name: {{ .name }}
          mountPath: {{ .mountPath }}
          readOnly: true
        {{- end }}
        {{- if include "concord-lib.workloadTokenEnabled" $w }}
        - name: workload-token
          mountPath: {{ include "concord-lib.workloadTokenPath" $w | quote }}
          readOnly: true
        {{- end }}
        {{- with .extraVolumeMounts }}
        {{- . | nindent 8 }}
        {{- end }}
  volumes:
    - name: tmp
      emptyDir:
        sizeLimit: 64Mi
    {{- if $root.Values.trustInternalCA }}
    - name: internal-ca
      configMap:
        name: concord-internal-ca
        defaultMode: 0444
    {{- end }}
    {{- range $w.secretFiles }}
    - name: {{ .name }}
      secret:
        secretName: {{ .secretName | quote }}
        defaultMode: 0440
    {{- end }}
    {{- if include "concord-lib.workloadTokenEnabled" $w }}
    # The service account token the Mail Core verifies to learn which
    # workload calls it: audience concord-core, rotated by the kubelet. The
    # pods do not mount the default token (automountServiceAccountToken is
    # false).
    - name: workload-token
      projected:
        defaultMode: 0440
        sources:
          - serviceAccountToken:
              audience: {{ $w.workloadToken.audience | default "concord-core" | quote }}
              expirationSeconds: {{ $w.workloadToken.expirationSeconds | default 600 }}
              path: token
    {{- end }}
    {{- with .extraVolumes }}
    {{- . | nindent 4 }}
    {{- end }}
{{- end -}}

{{- /* Whether the workload presents a projected service account token to the
     Mail Core (a workload that calls the core), and where it is mounted. */}}
{{- define "concord-lib.workloadTokenEnabled" -}}
{{- if and .workloadToken .workloadToken.enabled }}true{{ end -}}
{{- end -}}

{{- define "concord-lib.workloadTokenPath" -}}
{{- .workloadToken.mountPath | default "/var/run/secrets/concord/workload" -}}
{{- end -}}
