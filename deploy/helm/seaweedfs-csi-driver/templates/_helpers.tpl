{{- define "seaweedfs-csi-driver.name" -}}
{{- .Values.nameOverride | default .Release.Name | trunc 52 | trimSuffix "-" -}}
{{- end -}}

{{- define "seaweedfs-csi-driver.namespace" -}}
{{- .Values.namespaceOverride | default .Release.Namespace | default "default" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
The sidecar serves /healthz on the Pod network. Attach the probe to the
driver so kubelet restarts the driver when the CSI Probe RPC fails.
*/}}
{{- define "seaweedfs-csi-driver.driver-liveness-probe" -}}
livenessProbe:
  httpGet:
    path: /healthz
    port: 9808
  {{- with .failureThreshold }}
  failureThreshold: {{ . }}
  {{- end }}
  {{- with .initialDelaySeconds }}
  initialDelaySeconds: {{ . }}
  {{- end }}
  {{- with .timeoutSeconds }}
  timeoutSeconds: {{ . }}
  {{- end }}
  {{- with .periodSeconds }}
  periodSeconds: {{ . }}
  {{- end }}
{{- end -}}

{{/*
Init container that puts the weed of the mount service image on the node: it
copies /usr/bin/weed to <socketDir>/bin/weed-<first 16 hex digits of its
sha256> and points the link <socketDir>/bin/weed at that file. The mount
service starts weed from the link, and when the link changes it moves its
mounts to the new weed through the weed handover. The weed the link named
before is kept for a mount service that resolved the link just before it
changed; older weeds are removed, and a weed mount that runs one keeps it
until it exits.
The node plugin pods publish the weed of their image ("publish" true). A mount
service pod stages its weed only when no complete weed is staged: it is not
replaced on an upgrade, so when it starts again, after a node restart for
example, its image can be older than the node plugin's.
It runs with the security context of the mount service, which writes to the
same host directory.
Takes (dict "root" $ "socketDir" <mount socket dir> "publish" <bool>).
*/}}
{{- define "seaweedfs-csi-driver.stage-weed-init-container" -}}
- name: stage-weed
  image: {{ .root.Values.mountService.image }}:{{ .root.Values.mountService.tag | default .root.Chart.AppVersion }}
  imagePullPolicy: {{ .root.Values.imagePullPolicy }}
  securityContext: {{ toYaml .root.Values.mountService.securityContext | nindent 4 }}
  env:
    - name: SOCKET_DIR
      value: {{ .socketDir | quote }}
    - name: PUBLISH
      value: {{ .publish | quote }}
  command:
    - /bin/sh
    - -c
    - |
      set -eu
      dir="$SOCKET_DIR/bin"
      mkdir -p "$dir"
      # The node plugin and the mount service pods of a node may run this at
      # the same time; one waits for the other.
      exec 9>"$dir/.lock"
      flock 9
      # Nobody else writes here while the lock is held: a temporary file is
      # left by a run that was killed.
      find "$dir" -maxdepth 1 -name '.*.tmp' ! -type d -exec rm -f {} +
      # A staged weed is complete if its sha256 is the one its name starts.
      if [ "$PUBLISH" != true ] && staged=$(readlink "$dir/weed") && [ -f "$dir/$staged" ] &&
        [ "weed-$(sha256sum "$dir/$staged" | cut -c1-16)" = "$staged" ]; then
        echo "weed mounts on this node start $dir/$staged, staged by the node plugin"
        exit 0
      fi
      tmp="$dir/.weed.tmp"
      sum=$(sha256sum /usr/bin/weed | cut -d' ' -f1)
      weed=weed-$(echo "$sum" | cut -c1-16)
      if ! echo "$sum  $dir/$weed" | sha256sum -c >/dev/null 2>&1; then
        cp /usr/bin/weed "$tmp"
        chmod 0755 "$tmp"
        mv -f "$tmp" "$dir/$weed"
      fi
      prev=$(readlink "$dir/weed" 2>/dev/null || true)
      ln -s "$weed" "$tmp"
      mv -f "$tmp" "$dir/weed"
      for f in "$dir"/weed-*; do
        [ "$f" = "$dir/$weed" ] || [ "$f" = "$dir/$prev" ] || rm -f "$f"
      done
      echo "weed mounts on this node start $dir/$weed"
  volumeMounts:
    - name: mount-socket-dir
      mountPath: {{ .socketDir }}
{{- end -}}

{{/*
Whether a valid security.toml source is configured.
*/}}
{{- define "seaweedfs-csi-driver.security-enabled" -}}
{{- if .Values.security.enabled -}}
{{- if not (or .Values.security.existingSecret .Values.security.existingConfigMap (and .Values.security.create .Values.security.content)) -}}
{{- fail "security.enabled is true but no source configured. Set one of: security.existingSecret, security.existingConfigMap, or security.create with security.content." -}}
{{- end -}}
true
{{- end -}}
{{- end -}}

{{/*
Security volume definition.
Produces a volume entry sourcing security.toml from the appropriate Secret or ConfigMap.
*/}}
{{- define "seaweedfs-csi-driver.security-volume" -}}
{{- if include "seaweedfs-csi-driver.security-enabled" . -}}
- name: security-config
{{- if .Values.security.existingSecret }}
  secret:
    secretName: {{ .Values.security.existingSecret }}
{{- else if .Values.security.existingConfigMap }}
  configMap:
    name: {{ .Values.security.existingConfigMap }}
{{- else if eq .Values.security.type "secret" }}
  secret:
    secretName: {{ template "seaweedfs-csi-driver.name" . }}-security-config
{{- else if eq .Values.security.type "configmap" }}
  configMap:
    name: {{ template "seaweedfs-csi-driver.name" . }}-security-config
{{- else }}
{{- fail (printf "security.type must be \"secret\" or \"configmap\", got: %s" .Values.security.type) -}}
{{- end }}
{{- end }}
{{- end -}}

{{/*
Security volumeMount definition.
Mounts security.toml to /etc/seaweedfs/security.toml.
*/}}
{{- define "seaweedfs-csi-driver.security-volumemount" -}}
{{- if include "seaweedfs-csi-driver.security-enabled" . -}}
- name: security-config
  mountPath: /etc/seaweedfs/security.toml
  subPath: security.toml
  readOnly: true
{{- end }}
{{- end -}}
