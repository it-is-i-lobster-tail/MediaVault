{{/* Names */}}
{{- define "mediavault.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "mediavault.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 50 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 50 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "mediavault.workerName" -}}{{ include "mediavault.fullname" . }}-media{{- end -}}
{{- /* A CronJob name may be 52 characters (its Jobs append 11). */ -}}
{{- define "mediavault.backupName" -}}{{ include "mediavault.fullname" . | trunc 45 | trimSuffix "-" }}-backup{{- end -}}
{{- define "mediavault.dataClaim" -}}{{ .Values.persistence.data.existingClaim | default (printf "%s-data" (include "mediavault.fullname" .)) }}{{- end -}}
{{- define "mediavault.backupClaim" -}}{{ .Values.backup.claim.existingClaim | default (printf "%s-backup" (include "mediavault.fullname" .)) }}{{- end -}}

{{/* Labels. Call with (dict "ctx" $ "component" "server"). */}}
{{- define "mediavault.selectorLabels" -}}
app.kubernetes.io/name: {{ include "mediavault.name" .ctx | quote }}
app.kubernetes.io/instance: {{ .ctx.Release.Name | quote }}
app.kubernetes.io/component: {{ .component | quote }}
{{- end -}}

{{/* The labels the chart sets itself; commonLabels and podLabels may not. */}}
{{- define "mediavault.reservedLabels" -}}
app.kubernetes.io/name app.kubernetes.io/instance app.kubernetes.io/component app.kubernetes.io/part-of app.kubernetes.io/version app.kubernetes.io/managed-by helm.sh/chart
{{- end -}}

{{- define "mediavault.labels" -}}
{{ include "mediavault.selectorLabels" . }}
app.kubernetes.io/part-of: mediavault
app.kubernetes.io/version: {{ .ctx.Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .ctx.Release.Service | quote }}
helm.sh/chart: {{ printf "%s-%s" .ctx.Chart.Name .ctx.Chart.Version | replace "+" "_" | quote }}
{{- with .ctx.Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/* Every pod of the release, for the default-deny policy. */}}
{{- define "mediavault.releaseSelector" -}}
app.kubernetes.io/name: {{ include "mediavault.name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{/* Pod annotations every workload's pods carry (rolloutToken). */}}
{{- define "mediavault.rolloutAnnotation" -}}
{{- with .Values.rolloutToken -}}
mediavault/rollout-token: {{ toString . | quote }}
{{- end -}}
{{- end -}}

{{/* Image reference: repository@digest when a digest is given, else :tag. */}}
{{- define "mediavault.image" -}}
{{- $img := .image -}}
{{- $repo := toString $img.repository -}}
{{- if or (contains "@" $repo) (contains ":" (regexReplaceAll "^[^/]*/" $repo "")) -}}
{{- fail (printf "%s.repository: %q carries a tag or digest; give the repository alone and use %s.tag or %s.digest" .path $repo .path .path) -}}
{{- end -}}
{{- if $img.digest -}}
{{- if not (regexMatch "^sha256:[0-9a-f]{64}$" $img.digest) -}}
{{- fail (printf "%s.digest: %q is not a sha256:<64 hex> digest" .path $img.digest) -}}
{{- end -}}
{{- printf "%s@%s" $img.repository $img.digest -}}
{{- else -}}
{{- printf "%s:%s" $img.repository (toString ($img.tag | default .ctx.Chart.AppVersion)) -}}
{{- end -}}
{{- end -}}

{{/*
Bytes of a Kubernetes quantity: plain bytes or a whole number with Ki, Mi,
Gi, Ti, k, M, G or T. Call with (dict "v" value "path" "worker.x").
*/}}
{{- define "mediavault.bytes" -}}
{{- $v := .v -}}
{{- if kindIs "float64" $v -}}{{- $v = printf "%.0f" $v -}}{{- end -}}
{{- $q := toString $v -}}
{{- $units := dict "" 1 "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 "k" 1000 "M" 1000000 "G" 1000000000 "T" 1000000000000 -}}
{{- if not (regexMatch "^(0|[1-9][0-9]*)(Ki|Mi|Gi|Ti|k|M|G|T)?$" $q) -}}
{{- fail (printf "%s: cannot read %q as a size; use bytes or a whole number with Ki, Mi, Gi, Ti, k, M, G or T" .path $q) -}}
{{- end -}}
{{- $n := regexFind "^[0-9]+" $q -}}
{{- $unit := get $units (trimPrefix $n $q) | int64 -}}
{{- /* int64 holds 19 digits; refuse what would not fit before multiplying. */ -}}
{{- if or (gt (len $n) 19) (and (eq (len $n) 19) (gt $n "9223372036854775807")) (gt (int64 $n) (div 9223372036854775807 $unit)) -}}
{{- fail (printf "%s: %q is too large" .path $q) -}}
{{- end -}}
{{- mul (int64 $n) $unit -}}
{{- end -}}

{{/* floor(n * num / 10) for n up to the int64 maximum without overflow. */}}
{{- define "mediavault.tenths" -}}
{{- $n := .n | int64 -}}
{{- add (mul (div $n 10) .num) (div (mul (mod $n 10) .num) 10) -}}
{{- end -}}

{{/*
Millicores of a CPU quantity (2, "1.5", "500m"). Call with (dict "v" value
"path" "worker.resources.limits.cpu").
*/}}
{{- define "mediavault.millicores" -}}
{{- $q := toString .v -}}
{{- if regexMatch "^[0-9]+m$" $q -}}
{{- trimSuffix "m" $q | int64 -}}
{{- else if regexMatch "^[0-9]+(\\.[0-9]+)?$" $q -}}
{{- mulf (float64 $q) 1000 | floor | int64 -}}
{{- else -}}
{{- fail (printf "%s: cannot read %q as a CPU quantity" .path $q) -}}
{{- end -}}
{{- end -}}

{{/*
GOMEMLIMIT env entry at 90% of a resources block's memory limit; nothing
without a limit. A limit of 0 or "" is refused (Go would collect
continuously; the apiserver refuses ""), as is one that overflows int64. Call with (dict "resources" r
"path" "server").
*/}}
{{- define "mediavault.gomemlimit" -}}
{{- $lim := dig "limits" "memory" nil (.resources | default dict) -}}
{{- if not (kindIs "invalid" $lim) -}}
{{- $path := printf "%s.resources.limits.memory" .path -}}
{{- $b := include "mediavault.bytes" (dict "v" $lim "path" $path) | int64 -}}
{{- if lt $b 1 -}}
{{- fail (printf "%s: %q is no limit Go can use (GOMEMLIMIT=0 collects continuously); remove the limit (null) instead" $path (toString $lim)) -}}
{{- end -}}
- name: GOMEMLIMIT
  value: {{ include "mediavault.tenths" (dict "n" $b "num" 9) | quote }}
{{- end -}}
{{- end -}}

{{/*
The server's GOMEMLIMIT: server.goMemLimit when set (its heap ceiling,
which is not derived from the memory limit: the limit also has to hold the
page cache of the files the server reads), never above limits.memory;
otherwise 90% of the limit like every other container.
*/}}
{{- define "mediavault.serverGomemlimit" -}}
{{- $s := .Values.server -}}
{{- $g := include "mediavault.str" $s.goMemLimit -}}
{{- if eq $g "" -}}
{{- include "mediavault.gomemlimit" (dict "resources" $s.resources "path" "server") -}}
{{- else -}}
{{- $b := include "mediavault.bytes" (dict "v" $s.goMemLimit "path" "server.goMemLimit") | int64 -}}
{{- if lt $b 1 -}}
{{- fail (printf "server.goMemLimit: %q is no limit Go can use (GOMEMLIMIT=0 collects continuously); leave it empty to derive it from limits.memory" $g) -}}
{{- end -}}
{{- $lim := dig "limits" "memory" nil ($s.resources | default dict) -}}
{{- if not (kindIs "invalid" $lim) -}}
{{- $l := include "mediavault.bytes" (dict "v" $lim "path" "server.resources.limits.memory") | int64 -}}
{{- if gt $b $l -}}
{{- fail (printf "server.goMemLimit (%s) is above server.resources.limits.memory (%s): the heap ceiling must fit in the container's limit, which also holds the page cache" $g (toString $lim)) -}}
{{- end -}}
{{- end -}}
- name: GOMEMLIMIT
  value: {{ $b | toString | quote }}
{{- end -}}
{{- end -}}

{{/* MEDIAVAULT_MEDIA_ROOTS, the same for the server and the worker. */}}
{{- define "mediavault.mediaRoots" -}}
{{- $parts := list -}}
{{- range .Values.media.roots -}}
{{- $parts = append $parts (printf "%s=%s" .name (include "mediavault.mediaPath" (dict "ctx" $ "root" .))) -}}
{{- end -}}
{{- join "," $parts -}}
{{- end -}}

{{/* Where a media root is mounted. Call with (dict "ctx" $ "root" .). */}}
{{- define "mediavault.mediaPath" -}}
{{- printf "%s/%s" (trimSuffix "/" (toString .ctx.Values.media.mountBase)) .root.name -}}
{{- end -}}

{{/*
The claim a media root is mounted from. A generated name is
<fullname>-media-<name>; when _ had to become - or the name had to be
shortened, 8 hex digits of the root name's SHA-256 are appended, so two
roots never share a claim. Call with (dict "ctx" $ "root" .).
*/}}
{{- define "mediavault.mediaClaim" -}}
{{- if .root.existingClaim -}}
{{- toString .root.existingClaim -}}
{{- else -}}
{{- $name := toString .root.name -}}
{{- $clean := replace "_" "-" $name -}}
{{- $full := printf "%s-media-%s" (include "mediavault.fullname" .ctx) $clean -}}
{{- if and (eq $clean $name) (le (len $full) 63) -}}
{{- $full -}}
{{- else -}}
{{- printf "%s-%s" ($full | trunc 54 | trimSuffix "-") (sha256sum $name | trunc 8) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Media volumes and read-only mounts, identical in both pods. */}}
{{- define "mediavault.mediaVolumes" -}}
{{- range $i, $r := .Values.media.roots }}
- name: media-{{ $i }}
  persistentVolumeClaim:
    claimName: {{ include "mediavault.mediaClaim" (dict "ctx" $ "root" $r) | quote }}
    readOnly: true
{{- end -}}
{{- end -}}

{{- define "mediavault.mediaMounts" -}}
{{- range $i, $r := .Values.media.roots }}
- name: media-{{ $i }}
  mountPath: {{ include "mediavault.mediaPath" (dict "ctx" $ "root" $r) | quote }}
  readOnly: true
  {{- with $r.subPath }}
  subPath: {{ toString . | quote }}
  {{- end }}
{{- end -}}
{{- end -}}

{{/* Fixed paths inside the server pod. */}}
{{- define "mediavault.dataMount" -}}/data{{- end -}}
{{- define "mediavault.dataDir" -}}/data/mediavault{{- end -}}
{{- define "mediavault.secretsDir" -}}/run/secrets/mediavault{{- end -}}
{{- define "mediavault.caDir" -}}/etc/mediavault/ca{{- end -}}
{{- define "mediavault.backupMount" -}}/backup{{- end -}}
{{/* Paths no media mount may be, contain or sit under. */}}
{{- define "mediavault.reservedPaths" -}}
/data /scratch /tmp /backup /run/secrets/mediavault /etc/mediavault /proc /sys /dev /etc /usr /bin /sbin /lib /lib64 /run /var/run
{{- end -}}

{{/* Secret and CA volumes/mounts/env of the server (shared with the backup job). */}}
{{- define "mediavault.serverSecretVolumes" -}}
{{- $s := .Values.server -}}
{{- if $s.oidc.clientSecret.existingSecret }}
- name: oidc-client-secret
  secret:
    secretName: {{ $s.oidc.clientSecret.existingSecret | toString | quote }}
    defaultMode: 0440
    items:
      - key: {{ $s.oidc.clientSecret.key | toString | quote }}
        path: oidc-client-secret
{{- end }}
{{- if $s.urlSigningKey.existingSecret }}
- name: url-signing-key
  secret:
    secretName: {{ $s.urlSigningKey.existingSecret | toString | quote }}
    defaultMode: 0440
    items:
      - key: {{ $s.urlSigningKey.key | toString | quote }}
        path: url-signing-key
{{- end }}
{{- if $s.authKey.existingSecret }}
- name: auth-key
  secret:
    secretName: {{ $s.authKey.existingSecret | toString | quote }}
    defaultMode: 0440
    items:
      - key: {{ $s.authKey.key | toString | quote }}
        path: auth-key
{{- end }}
{{- include "mediavault.postgresVolume" . }}
{{- if $s.smtp.password.existingSecret }}
- name: smtp-password
  secret:
    secretName: {{ $s.smtp.password.existingSecret | toString | quote }}
    defaultMode: 0440
    items:
      - key: {{ $s.smtp.password.key | toString | quote }}
        path: smtp-password
{{- end }}
{{- if $s.caBundle.configMap }}
- name: ca-bundle
  configMap:
    name: {{ $s.caBundle.configMap | toString | quote }}
    defaultMode: 0444
    items:
      - key: {{ $s.caBundle.key | toString | quote }}
        path: ca.crt
{{- end }}
{{- if $s.smtp.caBundle.configMap }}
- name: smtp-ca-bundle
  configMap:
    name: {{ $s.smtp.caBundle.configMap | toString | quote }}
    defaultMode: 0444
    items:
      - key: {{ $s.smtp.caBundle.key | toString | quote }}
        path: ca.crt
{{- end }}
{{- end -}}

{{- define "mediavault.serverSecretMounts" -}}
{{- $s := .Values.server -}}
{{- if $s.oidc.clientSecret.existingSecret }}
- name: oidc-client-secret
  mountPath: {{ include "mediavault.secretsDir" . }}/oidc
  readOnly: true
{{- end }}
{{- if $s.urlSigningKey.existingSecret }}
- name: url-signing-key
  mountPath: {{ include "mediavault.secretsDir" . }}/url-signing
  readOnly: true
{{- end }}
{{- if $s.authKey.existingSecret }}
- name: auth-key
  mountPath: {{ include "mediavault.secretsDir" . }}/auth
  readOnly: true
{{- end }}
{{- include "mediavault.postgresMount" . }}
{{- if $s.smtp.password.existingSecret }}
- name: smtp-password
  mountPath: {{ include "mediavault.secretsDir" . }}/smtp
  readOnly: true
{{- end }}
{{- if $s.caBundle.configMap }}
- name: ca-bundle
  mountPath: {{ include "mediavault.caDir" . }}
  readOnly: true
{{- end }}
{{- /* Not a secret, but MEDIAVAULT_SMTP_CA_FILE is a _FILE like the others. */}}
{{- if $s.smtp.caBundle.configMap }}
- name: smtp-ca-bundle
  mountPath: {{ include "mediavault.secretsDir" . }}/smtp-ca
  readOnly: true
{{- end }}
{{- end -}}

{{/*
The Postgres connection URL (database.type postgres), for the server and
the backup job alike: MEDIAVAULT_POSTGRES_URL_FILE in the shared ConfigMap
names this path.
*/}}
{{- define "mediavault.postgresVolume" -}}
{{- if eq (toString .Values.database.type) "postgres" }}
- name: postgres-url
  secret:
    secretName: {{ .Values.database.postgres.url.existingSecret | toString | quote }}
    defaultMode: 0440
    items:
      - key: {{ .Values.database.postgres.url.key | toString | quote }}
        path: postgres-url
{{- end }}
{{- end -}}
{{- define "mediavault.postgresMount" -}}
{{- if eq (toString .Values.database.type) "postgres" }}
- name: postgres-url
  mountPath: {{ include "mediavault.secretsDir" . }}/postgres
  readOnly: true
{{- end }}
{{- end -}}

{{/*
Egress rules shared by the server's and the backup job's policies: cluster
DNS, and the Postgres server when database.type is postgres.
*/}}
{{- define "mediavault.dnsEgress" -}}
{{- $np := .Values.networkPolicy -}}
- to:
    - namespaceSelector:
        {{- toYaml ($np.dns.namespaceSelector | default dict) | nindent 8 }}
      podSelector:
        {{- toYaml ($np.dns.podSelector | default dict) | nindent 8 }}
    {{- range $np.dns.ipBlocks }}
    - ipBlock:
        cidr: {{ toString . | quote }}
    {{- end }}
  ports:
    - port: {{ int $np.dns.port }}
      protocol: UDP
    - port: {{ int $np.dns.port }}
      protocol: TCP
{{- end -}}
{{- define "mediavault.postgresEgress" -}}
{{- $p := .Values.networkPolicy.postgres -}}
{{- if and (eq (toString .Values.database.type) "postgres") (or $p.cidrs $p.peers) }}
# postgres
- to:
    {{- range $p.cidrs }}
    - ipBlock:
        cidr: {{ toString . | quote }}
    {{- end }}
    {{- with $p.peers }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  ports:
    {{- range $p.ports }}
    - port: {{ int . }}
      protocol: TCP
    {{- end }}
{{- end }}
{{- end -}}

{{/* Hardened container securityContext, the same for every container. */}}
{{- define "mediavault.containerSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
privileged: false
capabilities:
  drop:
    - ALL
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/*
IP address and CIDR checks matching the server's (netip) parsing; fails
the render or renders nothing. Call with (dict "v" value "path" "x[0]"
"min4" 0 "min6" 0 "bare" false): bare allows an address without /bits,
min4/min6 are the shortest prefixes accepted.
*/}}
{{- define "mediavault.checkIP" -}}
{{- $v := toString .v -}}
{{- $parts := splitList "/" $v -}}
{{- $what := ternary "an IP address or CIDR" "a CIDR (address/bits)" (eq .bare true) -}}
{{- if or (gt (len $parts) 2) (and (eq (len $parts) 1) (ne .bare true)) -}}
{{- fail (printf "%s: %q is not %s" .path $v $what) -}}
{{- end -}}
{{- $addr := index $parts 0 -}}
{{- $oct := "(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])" -}}
{{- $is4 := regexMatch (printf "^%s(\\.%s){3}$" $oct $oct) $addr -}}
{{- $mapped := false -}}
{{- if not $is4 -}}
{{- if ne (include "mediavault.isIPv6" $addr) "true" -}}
{{- fail (printf "%s: %q is not %s" .path $v $what) -}}
{{- end -}}
{{- $mapped = regexMatch (printf "^::[fF]{4}:(%s(\\.%s){3}|[0-9a-fA-F]{1,4}:[0-9a-fA-F]{1,4})$" $oct $oct) $addr -}}
{{- end -}}
{{- $max := ternary 32 128 $is4 -}}
{{- $bits := $max -}}
{{- if eq (len $parts) 2 -}}
{{- $b := index $parts 1 -}}
{{- if not (regexMatch "^(0|[1-9][0-9]{0,2})$" $b) -}}
{{- fail (printf "%s: %q has no valid prefix length" .path $v) -}}
{{- end -}}
{{- $bits = int $b -}}
{{- if gt $bits $max -}}
{{- fail (printf "%s: %q: the prefix length is at most %d" .path $v $max) -}}
{{- end -}}
{{- end -}}
{{- $min := int (ternary .min4 .min6 $is4) -}}
{{- if and $mapped (ge $bits 96) -}}{{- $min = add (int .min4) 96 | int -}}{{- end -}}
{{- if lt $bits $min -}}
{{- fail (printf "%s: %q is too wide (the server wants at least /%d for IPv4, /%d for IPv6)" .path $v (int .min4) (int .min6)) -}}
{{- end -}}
{{- end -}}

{{/* "true" when the argument is an IPv6 address as netip parses it (no zone). */}}
{{- define "mediavault.isIPv6" -}}
{{- $a := toString . -}}
{{- $ok := and (regexMatch "^[0-9a-fA-F:.]+$" $a) (contains ":" $a) (not (contains ":::" $a)) -}}
{{- $halves := splitList "::" $a -}}
{{- if gt (len $halves) 2 -}}{{- $ok = false -}}{{- end -}}
{{- $groups := 0 -}}
{{- $oct := "(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])" -}}
{{- if $ok -}}
{{- range $hi, $h := $halves -}}
{{- if ne $h "" -}}
{{- $els := splitList ":" $h -}}
{{- range $ei, $e := $els -}}
{{- $isLast := and (eq $hi (sub (len $halves) 1)) (eq $ei (sub (len $els) 1)) -}}
{{- if and $isLast (contains "." $e) -}}
{{- if regexMatch (printf "^%s(\\.%s){3}$" $oct $oct) $e -}}{{- $groups = add $groups 2 -}}{{- else -}}{{- $ok = false -}}{{- end -}}
{{- else if regexMatch "^[0-9a-fA-F]{1,4}$" $e -}}
{{- $groups = add $groups 1 -}}
{{- else -}}
{{- $ok = false -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq (len $halves) 2 -}}
{{- if gt (int $groups) 7 -}}{{- $ok = false -}}{{- end -}}
{{- else if ne (int $groups) 8 -}}
{{- $ok = false -}}
{{- end -}}
{{- end -}}
{{- $ok -}}
{{- end -}}

{{/* A value as text, with null (a deleted default) as "" rather than "<nil>". */}}
{{- define "mediavault.str" -}}
{{- if not (kindIs "invalid" .) -}}{{- toString . -}}{{- end -}}
{{- end -}}

{{/* A whole number as text: null is "", and a YAML number is printed in full
(toString would print a large float64 as 1e+07). */}}
{{- define "mediavault.int" -}}
{{- if kindIs "float64" . -}}{{- printf "%.0f" . -}}{{- else if not (kindIs "invalid" .) -}}{{- toString . -}}{{- end -}}
{{- end -}}

{{/*
A Go duration (time.ParseDuration: 1h30m, 90s, 0.5s, 0) in seconds, as a
float. Fails the render for text the server would refuse. Call with (dict
"v" value "path" "server.watch.quiet").
*/}}
{{- define "mediavault.durationSeconds" -}}
{{- $d := include "mediavault.int" .v -}}
{{- if not (regexMatch "^(0|(([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+)$" $d) -}}
{{- fail (printf "%s: cannot read %q as a duration; use a Go duration such as 30s, 10m, 1h30m or 0" .path $d) -}}
{{- end -}}
{{- $units := dict "ns" 0.000000001 "us" 0.000001 "µs" 0.000001 "μs" 0.000001 "ms" 0.001 "s" 1.0 "m" 60.0 "h" 3600.0 -}}
{{- $sum := 0.0 -}}
{{- range $p := regexFindAll "([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)" $d -1 -}}
{{- $n := regexFind "^[0-9.]+" $p -}}
{{- $sum = addf $sum (mulf (float64 $n) (get $units (trimPrefix $n $p))) -}}
{{- end -}}
{{- /* time.ParseDuration refuses more than about 292 years. */ -}}
{{- if gt $sum 9000000000.0 -}}
{{- fail (printf "%s: %q is too long a duration" .path $d) -}}
{{- end -}}
{{- $sum -}}
{{- end -}}
