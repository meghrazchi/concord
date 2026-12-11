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

{{- define "concord-core.openbaoTokenMount" -}}
- name: openbao-token
  mountPath: /var/run/secrets/openbao
  readOnly: true
{{- end -}}
