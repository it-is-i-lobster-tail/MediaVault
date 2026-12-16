{{/* Names: kept short so CronJob (52) and label (63) limits hold. */}}
{{- define "neptone.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 40 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default "neptone" .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 40 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 40 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "neptone.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | quote }}
app.kubernetes.io/name: neptone
app.kubernetes.io/instance: {{ .Release.Name | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
app.kubernetes.io/part-of: neptone
{{- end -}}

{{/* (dict "root" $ "component" "api") */}}
{{- define "neptone.selector" -}}
app.kubernetes.io/name: neptone
app.kubernetes.io/instance: {{ .root.Release.Name | quote }}
app.kubernetes.io/component: {{ .component | quote }}
{{- end -}}

{{- define "neptone.componentLabels" -}}
{{ include "neptone.labels" .root }}
app.kubernetes.io/component: {{ .component | quote }}
{{- end -}}

{{/* (dict "root" $ "image" .Values.images.api "name" "api") */}}
{{- define "neptone.image" -}}
{{- $i := .image -}}
{{- if not $i.repository -}}
{{- fail (printf "images.%s.repository is required" .name) -}}
{{- end -}}
{{- if $i.digest -}}
{{- printf "%s@%s" $i.repository $i.digest -}}
{{- else if and $i.tag .root.Values.images.allowTagOnly -}}
{{- printf "%s:%s" $i.repository $i.tag -}}
{{- else -}}
{{- fail (printf "images.%s.digest is required (sha256:...); tags alone are accepted only with images.allowTagOnly for throwaway clusters" .name) -}}
{{- end -}}
{{- end -}}

{{- define "neptone.pullSecrets" -}}
{{- with .Values.images.pullSecrets }}
imagePullSecrets:
{{- range . }}
  - name: {{ . | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Pod-level hardening shared by every workload. */}}
{{- define "neptone.podSecurity" -}}
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  fsGroup: 65532
  fsGroupChangePolicy: OnRootMismatch
  seccompProfile:
    type: RuntimeDefault
automountServiceAccountToken: false
enableServiceLinks: false
hostNetwork: false
hostPID: false
hostIPC: false
{{- end -}}

{{- define "neptone.containerSecurity" -}}
securityContext:
  privileged: false
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  capabilities:
    drop: ["ALL"]
  seccompProfile:
    type: RuntimeDefault
{{- end -}}

{{/* Service meshes would add a sidecar and a second TLS layer; refuse them. */}}
{{- define "neptone.noSidecars" -}}
sidecar.istio.io/inject: "false"
linkerd.io/inject: "disabled"
consul.hashicorp.com/connect-inject: "false"
{{- end -}}

{{/* Claim name of a persistence entry: (dict "root" $ "key" "state") */}}
{{- define "neptone.claimName" -}}
{{- $p := index .root.Values.persistence .key -}}
{{- if $p.existingClaim -}}
{{- $p.existingClaim -}}
{{- else -}}
{{- printf "%s-%s" (include "neptone.fullname" .root) (.key | kebabcase) -}}
{{- end -}}
{{- end -}}

{{/* volumes: entry for a persistence key: (dict "root" $ "key" "state" "name" "state" "readOnly" false) */}}
{{- define "neptone.pvcVolume" -}}
- name: {{ .name }}
  persistentVolumeClaim:
    claimName: {{ include "neptone.claimName" . | quote }}
    {{- if .readOnly }}
    readOnly: true
    {{- end }}
{{- end -}}

{{/* Library root volume source: (dict "name" "lib-0" "src" $root) */}}
{{- define "neptone.libraryVolume" -}}
- name: {{ .name }}
  {{- if .src.existingClaim }}
  persistentVolumeClaim:
    claimName: {{ .src.existingClaim.claimName | quote }}
    readOnly: true
  {{- else if .src.nfs }}
  nfs:
    server: {{ .src.nfs.server | quote }}
    path: {{ .src.nfs.path | quote }}
    readOnly: true
  {{- else if .src.hostPath }}
  hostPath:
    path: {{ .src.hostPath.path | quote }}
    type: Directory
  {{- end }}
{{- end -}}

{{- define "neptone.libraryMount" -}}
- name: {{ .name }}
  mountPath: {{ .src.mountPath | quote }}
  readOnly: true
  {{- if and .src.existingClaim .src.existingClaim.subPath }}
  subPath: {{ .src.existingClaim.subPath | quote }}
  {{- end }}
{{- end -}}

{{/* All library volumes / mounts (API and scan job). */}}
{{- define "neptone.libraryVolumes" -}}
{{- range $i, $l := .Values.libraries }}
{{ include "neptone.libraryVolume" (dict "name" (printf "lib-%d" $i) "src" $l.root) }}
{{- if $l.musicRoot }}
{{ include "neptone.libraryVolume" (dict "name" (printf "lib-%d-music" $i) "src" $l.musicRoot) }}
{{- end }}
{{- end }}
{{- end -}}

{{- define "neptone.libraryMounts" -}}
{{- range $i, $l := .Values.libraries }}
{{ include "neptone.libraryMount" (dict "name" (printf "lib-%d" $i) "src" $l.root) }}
{{- if $l.musicRoot }}
{{ include "neptone.libraryMount" (dict "name" (printf "lib-%d-music" $i) "src" $l.musicRoot) }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Binary-suffix quantity (schema-limited to <int>(Ki|Mi|Gi|Ti|Pi)) in bytes, as an int64 string. */}}
{{- define "neptone.bytes" -}}
{{- $q := toString . -}}
{{- $units := dict "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 "Pi" 1125899906842624 -}}
{{- $suffix := regexFind "(Ki|Mi|Gi|Ti|Pi)$" $q -}}
{{- if not $suffix -}}{{- fail (printf "size %q must use a binary suffix (Ki, Mi, Gi, Ti, Pi)" $q) -}}{{- end -}}
{{- $n := trimSuffix $suffix $q | int64 -}}
{{- mul $n (index $units $suffix) -}}
{{- end -}}

{{- define "neptone.hasLibraries" -}}
{{- if .Values.libraries }}true{{ end -}}
{{- end -}}
{{- define "neptone.podcastsOn" -}}
{{- if .Values.podcasts.enabled }}true{{ end -}}
{{- end -}}
{{- define "neptone.collectorOn" -}}
{{- if and .Values.podcasts.enabled .Values.podcasts.collector.enabled }}true{{ end -}}
{{- end -}}
{{- define "neptone.consoleOn" -}}
{{- if and .Values.console.enabled (not .Values.bootstrap.enabled) }}true{{ end -}}
{{- end -}}
{{- define "neptone.serving" -}}
{{- if not .Values.bootstrap.enabled }}true{{ end -}}
{{- end -}}

{{/* Required node co-location with the API pod for job pods. */}}
{{- define "neptone.jobScheduling" -}}
{{- with .Values.jobs.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with .Values.jobs.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- if .Values.jobs.colocateWithApi }}
affinity:
  podAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      - topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            {{- include "neptone.selector" (dict "root" . "component" "api") | nindent 12 }}
{{- end }}
{{- end -}}

{{/* CronJob spec head shared by scan / podcast jobs: (dict "root" $ "cfg" .Values.scan) */}}
{{- define "neptone.cronHead" -}}
schedule: {{ .cfg.schedule | quote }}
timeZone: {{ .cfg.timeZone | quote }}
suspend: {{ .cfg.suspend }}
concurrencyPolicy: Forbid
startingDeadlineSeconds: 300
successfulJobsHistoryLimit: {{ .root.Values.jobs.successfulJobsHistoryLimit }}
failedJobsHistoryLimit: {{ .root.Values.jobs.failedJobsHistoryLimit }}
{{- end -}}

{{- define "neptone.resources" -}}
resources:
  requests:
    {{- toYaml .requests | nindent 4 }}
  limits:
    {{- toYaml .limits | nindent 4 }}
{{- end -}}

{{/* Persistence keys in use, as a JSON list. */}}
{{- define "neptone.volumeKeys" -}}
{{- $keys := list "backups" -}}
{{- if not .Values.postgresql.enabled -}}{{- $keys = prepend $keys "state" -}}{{- end -}}
{{- if .Values.libraries -}}{{- $keys = append $keys "exchange" -}}{{- end -}}
{{- if and .Values.transcode.enabled (eq .Values.persistence.transcodeCache.type "pvc") -}}{{- $keys = append $keys "transcodeCache" -}}{{- end -}}
{{- if .Values.podcasts.enabled -}}{{- $keys = concat $keys (list "podcastStaging" "podcastReports" "podcastStore") -}}{{- end -}}
{{- if and .Values.podcasts.enabled .Values.podcasts.collector.enabled -}}{{- $keys = concat $keys (list "podcastRequests" "collectorState") -}}{{- end -}}
{{- $keys | toJson -}}
{{- end -}}

{{/* PostgreSQL owns persistence. Local process state must never be shared. */}}
{{- define "neptone.stateVolumes" -}}
{{- if .Values.postgresql.enabled }}
- name: state
  emptyDir:
    sizeLimit: {{ .Values.persistence.state.size | quote }}
- name: db-certs
  secret:
    secretName: {{ .Values.postgresql.clientSecret | quote }}
    defaultMode: 0440
    items:
      - {key: ca.crt, path: ca.crt}
      - {key: client.crt, path: client.crt}
      - {key: client.key, path: client.key}
{{- else }}
{{- include "neptone.pvcVolume" (dict "root" . "key" "state" "name" "state") }}
{{- end }}
{{- end -}}
