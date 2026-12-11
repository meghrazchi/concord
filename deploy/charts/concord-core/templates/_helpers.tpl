{{- define "concord-core.egressEnv" -}}
- name: CONCORD_EGRESS_INVENTORY_FILE
  value: /etc/concord/egress/egress-inventory.json
{{- end -}}

{{- define "concord-core.egressVolume" -}}
- name: egress-inventory
  configMap:
    name: {{ .Chart.Name }}-egress
    defaultMode: 0444
{{- end -}}

{{- define "concord-core.egressMount" -}}
- name: egress-inventory
  mountPath: /etc/concord/egress
  readOnly: true
{{- end -}}

{{- /* The service account token the transit key manager presents to OpenBao's
     Kubernetes auth (CONCORD_KEYS_TRANSIT_JWT_PATH, docs/OPERATIONS.md "Key
     encryption keys"): bound to the openbao audience, rotated by the kubelet. */ -}}
{{- define "concord-core.openbaoTokenVolume" -}}
- name: openbao-token
  projected:
    defaultMode: 0440
    sources:
      - serviceAccountToken:
          audience: openbao
          expirationSeconds: 3600
          path: token
{{- end -}}

{{- /* Workload identity (CONCORD_WORKLOAD_IDENTITY=enforce): where the adapters
     run and the cluster's trust domain (the one the AuthorizationPolicy
     names), so the core builds the SPIFFE IDs it allows. */ -}}
{{- define "concord-core.workloadIdentityEnv" -}}
- name: CONCORD_WORKLOAD_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
- name: CONCORD_WORKLOAD_TRUST_DOMAIN
  value: {{ .Values.authorizationPolicy.trustDomain | default "cluster.local" | quote }}
{{- end -}}

{{- /* The core's own credentials for the API server, which publishes the
     signing keys of the service account tokens: its token (default API
     audience) and the cluster CA (the kube-root-ca.crt ConfigMap every
     namespace has). The adapters' tokens are a different, audience-bound
     token (concord-lib's workload-token volume). */ -}}
{{- define "concord-core.kubeAPIVolume" -}}
- name: kube-api-access
  projected:
    defaultMode: 0440
    sources:
      - serviceAccountToken:
          expirationSeconds: 3600
          path: token
      - configMap:
          name: kube-root-ca.crt
          items:
            - key: ca.crt
              path: ca.crt
{{- end -}}

{{- define "concord-core.kubeAPIMount" -}}
- name: kube-api-access
  mountPath: /var/run/secrets/concord/kube-api
  readOnly: true
{{- end -}}

{{- define "concord-core.openbaoTokenMount" -}}
- name: openbao-token
  mountPath: /var/run/secrets/openbao
  readOnly: true
{{- end -}}
