{{- /*
Shared helpers of the Concord service charts.

Every template here takes a context dict:
  root       the chart's top-level context ($)
  w          the workload's values (.Values for the main workload,
             .Values.edge for the edge role of concord-api)
  name       resource name and app.kubernetes.io/name of the workload
  component  app.kubernetes.io/component ("" for none)
Optional keys, rendered YAML strings built by the service chart:
  extraEnv, extraVolumes, extraVolumeMounts, podAnnotations (a JSON map)
*/}}

{{- define "concord-lib.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- with .component }}
app.kubernetes.io/component: {{ . }}
{{- end }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
app.kubernetes.io/part-of: concord
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | quote }}
{{- end -}}

{{- define "concord-lib.selectorLabels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{- /* Image reference: by digest when set (Kyverno requires digests in the
     concord namespace), otherwise by tag for local charts tests. */}}
{{- define "concord-lib.image" -}}
{{- $img := .root.Values.image -}}
{{- if $img.digest -}}
{{ $img.repository }}@{{ $img.digest }}
{{- else -}}
{{ $img.repository }}:{{ $img.tag | default .root.Chart.AppVersion }}
{{- end -}}
{{- end -}}

{{- /* Whether the workload is scaled by an HPA or KEDA (then the workload
     itself carries no replica count). */}}
{{- define "concord-lib.autoscaled" -}}
{{- $w := .w -}}
{{- if or (and $w.autoscaling $w.autoscaling.enabled) (and $w.keda $w.keda.enabled) -}}true{{- end -}}
{{- end -}}

{{- /* The fewest pods the workload runs: the HPA or KEDA minimum, else the
     replica count. */}}
{{- define "concord-lib.minReplicas" -}}
{{- $w := .w -}}
{{- if and $w.autoscaling $w.autoscaling.enabled -}}
{{ $w.autoscaling.minReplicas }}
{{- else if and $w.keda $w.keda.enabled -}}
{{ $w.keda.minReplicas }}
{{- else -}}
{{ $w.replicaCount }}
{{- end -}}
{{- end -}}

{{- /* Kind and apiVersion of the workload (for HPA and KEDA targets). */}}
{{- define "concord-lib.workloadKind" -}}
{{- if and .w.rollout .w.rollout.enabled -}}Rollout{{- else -}}Deployment{{- end -}}
{{- end -}}

{{- define "concord-lib.workloadAPIVersion" -}}
{{- if and .w.rollout .w.rollout.enabled -}}argoproj.io/v1alpha1{{- else -}}apps/v1{{- end -}}
{{- end -}}

{{- /* Seconds of a Go duration written as <n>s, <n>m or <n>m<n>s; empty when
     the value has another form. */}}
{{- define "concord-lib.durationSeconds" -}}
{{- $v := toString . -}}
{{- if regexMatch "^[0-9]+s$" $v -}}
{{ trimSuffix "s" $v | int }}
{{- else if regexMatch "^[0-9]+m$" $v -}}
{{ mul (trimSuffix "m" $v | int) 60 }}
{{- else if regexMatch "^[0-9]+m[0-9]+s$" $v -}}
{{- $parts := regexSplit "m" (trimSuffix "s" $v) -1 -}}
{{ add (mul (index $parts 0 | int) 60) (index $parts 1 | int) }}
{{- end -}}
{{- end -}}

{{- /* GOMEMLIMIT at 90% of the memory limit (docs/DEPLOYMENT.md), so the Go
     garbage collector works harder before the kernel's OOM killer acts.
     Limits in Mi or Gi; any other form falls back to the whole limit. */}}
{{- define "concord-lib.gomemlimit" -}}
{{- $lim := toString .w.resources.limits.memory -}}
{{- if regexMatch "^[0-9]+Mi$" $lim -}}
value: {{ printf "%dMiB" (div (mul (trimSuffix "Mi" $lim | int) 90) 100) | quote }}
{{- else if regexMatch "^[0-9]+Gi$" $lim -}}
value: {{ printf "%dMiB" (div (mul (trimSuffix "Gi" $lim | int) 1024 90) 100) | quote }}
{{- else -}}
valueFrom:
  resourceFieldRef:
    containerName: {{ .name }}
    resource: limits.memory
    divisor: "1"
{{- end -}}
{{- end -}}

{{- /* Checks shared by every workload; they fail the render, so a broken
     combination never reaches a cluster. */}}
{{- define "concord-lib.validate" -}}
{{- $w := .w -}}
{{- $name := .name -}}
{{- if and $w.autoscaling $w.autoscaling.enabled $w.keda $w.keda.enabled -}}
{{- fail (printf "%s: enable autoscaling (HPA) or keda, not both" $name) -}}
{{- end -}}
{{- /* A workload that calls the Mail Core presents a projected service
     account token (workloadToken); the production core refuses calls
     without one. A token must outlive the kubelet's rotation (at least 10
     minutes) and be minted for the core only. */ -}}
{{- if hasKey $w "workloadToken" -}}
{{- $token := $w.workloadToken | default dict -}}
{{- if and (not $token.enabled) (eq (toString ($w.env.CONCORD_ENV | default "")) "prod") -}}
{{- fail (printf "%s: workloadToken.enabled must be true when CONCORD_ENV=prod (the core enforces workload identity)" $name) -}}
{{- end -}}
{{- if lt (int ($token.expirationSeconds | default 600)) 600 -}}
{{- fail (printf "%s: workloadToken.expirationSeconds must be at least 600 (the kubelet refuses less)" $name) -}}
{{- end -}}
{{- if ne ($token.audience | default "concord-core") "concord-core" -}}
{{- fail (printf "%s: workloadToken.audience must be concord-core" $name) -}}
{{- end -}}
{{- end -}}
{{- /* Secrets never travel as plain values. */ -}}
{{- range $k, $v := $w.env -}}
{{- if regexMatch "_(TOKEN|SECRET|SECRETS|SECRET_PREVIOUS|PASSWORD|KEY|KEKS|DATABASE_URL)$|^CONCORD_VALKEY_URL$|^AWS_SECRET_ACCESS_KEY$" $k -}}
{{- fail (printf "%s: %s is a secret: set it through secretEnv (External Secrets), never env" $name $k) -}}
{{- end -}}
{{- end -}}
{{- /* Every secretEnv reference names a Secret this chart materialises from
     OpenBao (or one listed as created by another controller), and a key of it. */ -}}
{{- $es := $w.externalSecrets | default dict -}}
{{- if $es.enabled -}}
{{- range $k, $ref := $w.secretEnv -}}
{{- $s := get ($es.secrets | default dict) $ref.secretName -}}
{{- if $s -}}
{{- if not (hasKey ($s.keys | default dict) $ref.key) -}}
{{- fail (printf "%s: secretEnv %s uses key %q, which externalSecrets.secrets.%s.keys does not define" $name $k $ref.key $ref.secretName) -}}
{{- end -}}
{{- else if not (has $ref.secretName ($es.existing | default list)) -}}
{{- fail (printf "%s: secretEnv %s names Secret %q, which neither externalSecrets.secrets nor externalSecrets.existing defines" $name $k $ref.secretName) -}}
{{- end -}}
{{- end -}}
{{- range $w.secretFiles -}}
{{- if not (or (hasKey ($es.secrets | default dict) .secretName) (has .secretName ($es.existing | default list))) -}}
{{- fail (printf "%s: secretFiles %s names Secret %q, which neither externalSecrets.secrets nor externalSecrets.existing defines" $name .name .secretName) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* A singleton is exactly one pod: nothing may scale it or run a
     second copy beside it during a rollout. */ -}}
{{- if $w.singleton -}}
{{- if ne (int $w.replicaCount) 1 -}}
{{- fail (printf "%s: a singleton runs exactly one replica (replicaCount %d)" $name (int $w.replicaCount)) -}}
{{- end -}}
{{- if or (and $w.autoscaling $w.autoscaling.enabled) (and $w.keda $w.keda.enabled) (and $w.rollout $w.rollout.enabled) -}}
{{- fail (printf "%s: a singleton cannot autoscale or roll out as a canary (both run a second pod)" $name) -}}
{{- end -}}
{{- end -}}
{{- /* Production runs at least two replicas of everything (three of the
     core), so one lost node or zone never takes a service down. A
     singleton is the one exception: its work tolerates a restart, and its
     own alert covers a longer stop. */ -}}
{{- if and (eq (toString ($w.env.CONCORD_ENV | default "")) "prod") (not $w.singleton) -}}
{{- $floor := $w.minProdReplicas | default 2 | int -}}
{{- if lt (include "concord-lib.minReplicas" . | int) $floor -}}
{{- fail (printf "%s: production needs at least %d replicas (replicaCount, or the autoscaler's minimum)" $name $floor) -}}
{{- end -}}
{{- end -}}
{{- /* A PodDisruptionBudget that allows no disruption blocks node drains
     and cluster upgrades for good. */ -}}
{{- $pdb := $w.podDisruptionBudget | default dict -}}
{{- $min := include "concord-lib.minReplicas" . | int -}}
{{- if and (hasKey $pdb "minAvailable") (not (kindIs "string" $pdb.minAvailable)) -}}
{{- if ge (int $pdb.minAvailable) $min -}}
{{- fail (printf "%s: podDisruptionBudget.minAvailable (%d) must be below the minimum replica count (%d), or no pod may ever be evicted" $name (int $pdb.minAvailable) $min) -}}
{{- end -}}
{{- end -}}
{{- /* Kubernetes kills the pod terminationGracePeriodSeconds after it
     starts terminating; preStop, the drain delay and the shutdown budget of
     the binary must fit inside, or in-flight work is cut off. */ -}}
{{- $drain := include "concord-lib.durationSeconds" ($w.env.CONCORD_SHUTDOWN_DRAIN_DELAY | default "5s") -}}
{{- $budget := include "concord-lib.durationSeconds" ($w.env.CONCORD_SHUTDOWN_TIMEOUT | default "30s") -}}
{{- if and $drain $budget -}}
{{- $need := add ($w.preStopSleepSeconds | default 0 | int) ($drain | int) ($budget | int) -}}
{{- if le (int $w.terminationGracePeriodSeconds) (int $need) -}}
{{- fail (printf "%s: terminationGracePeriodSeconds (%d) must exceed preStopSleepSeconds + CONCORD_SHUTDOWN_DRAIN_DELAY + CONCORD_SHUTDOWN_TIMEOUT (%d s)" $name (int $w.terminationGracePeriodSeconds) (int $need)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
