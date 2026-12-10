{{- /* The pod spec of a blob backup job. <script> is "backup" or "restore-test".
     rclone reads its two remotes from RCLONE_CONFIG_* variables: SRC is the
     primary bucket (SeaweedFS, verified against the internal CA), DST the
     off-site bucket. Object names are never printed. */ -}}
{{- define "stalwart.blobJobPod" -}}
{{- $root := .root -}}
{{- $b := $root.Values.blobBackup -}}
{{- $s3 := $root.Values.config.s3 -}}
restartPolicy: Never
automountServiceAccountToken: false
enableServiceLinks: false
securityContext:
  runAsNonRoot: true
  runAsUser: 65534
  runAsGroup: 65534
  seccompProfile:
    type: RuntimeDefault
containers:
  - name: rclone
    image: {{ include "stalwart.image" $b.image | quote }}
    imagePullPolicy: {{ $root.Values.image.pullPolicy }}
    securityContext:
      {{- include "stalwart.containerSecurityContext" $root | nindent 6 }}
      runAsNonRoot: true
    command: ["/bin/sh", "-ec"]
    args:
      - |
        src="src:{{ $s3.bucket }}"
        dst="dst:{{ $b.destination.bucket }}/{{ $b.destination.prefix }}"
        {{- if eq .script "backup" }}
        # Blobs are write-once: only recent objects can be new. --max-age keeps
        # a run cheap; the weekly restore test checks the whole bucket.
        rclone copy "$src" "$dst" --max-age 6h --no-traverse --transfers 8 --checksum --stats-one-line --stats 0 -v
        {{- else }}
        # 1. Completeness: every object older than an hour exists off-site
        #    with the same size.
        rclone check "$src" "$dst" --one-way --size-only --min-age 1h --stats-one-line --stats 0
        # 2. Restore a random sample from the copy and compare it byte for
        #    byte with the primary.
        rclone lsf "$src" -R --files-only --min-age 1h | shuf -n {{ $b.restoreTestSample }} >/tmp/sample.txt
        test -s /tmp/sample.txt || { echo "no objects to sample"; exit 0; }
        rclone check "$src" "$dst" --files-from /tmp/sample.txt --download --one-way --stats-one-line --stats 0
        {{- end }}
    env:
      - {name: HOME, value: /tmp}
      # The internal CA in addition to the system roots (the off-site store
      # has a public certificate; SeaweedFS the internal CA's).
      - {name: SSL_CERT_DIR, value: /etc/concord/ca}
      - {name: RCLONE_CONFIG_SRC_TYPE, value: s3}
      - {name: RCLONE_CONFIG_SRC_PROVIDER, value: Other}
      - {name: RCLONE_CONFIG_SRC_ENDPOINT, value: {{ $s3.endpoint | quote }}}
      - {name: RCLONE_CONFIG_SRC_REGION, value: {{ $s3.region | quote }}}
      - {name: RCLONE_CONFIG_SRC_FORCE_PATH_STYLE, value: "true"}
      - {name: RCLONE_CONFIG_DST_TYPE, value: s3}
      - {name: RCLONE_CONFIG_DST_PROVIDER, value: Other}
      - {name: RCLONE_CONFIG_DST_ENDPOINT, value: {{ $b.destination.endpoint | quote }}}
      - {name: RCLONE_CONFIG_DST_REGION, value: {{ $b.destination.region | quote }}}
      - {name: RCLONE_CONFIG_DST_NO_CHECK_BUCKET, value: "true"}
    envFrom:
      - secretRef:
          name: {{ $b.secretName }}
    resources:
      {{- toYaml $b.resources | nindent 6 }}
    volumeMounts:
      - {name: tmp, mountPath: /tmp}
      - {name: internal-ca, mountPath: /etc/concord/ca, readOnly: true}
volumes:
  - name: tmp
    emptyDir:
      sizeLimit: 1Gi
  - name: internal-ca
    configMap:
      name: concord-internal-ca
{{- end -}}
