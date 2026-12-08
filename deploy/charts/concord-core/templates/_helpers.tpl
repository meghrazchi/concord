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
