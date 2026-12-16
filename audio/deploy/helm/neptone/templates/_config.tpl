{{/*
Configuration files, rendered into exactly the JSON the binaries read
(audio/core/config.go; audio/cmd/neptone-indexer). Container paths are the
compose stack's (audio/deploy/compose/config/*.json), so a values file describing
the compose settings renders equal JSON objects (only the main listener's bind
host differs: compose binds 0.0.0.0, the chart all addresses); the chart
tests compare them.
*/}}

{{- define "neptone.paths" -}}
{{- dict
  "state" "/var/lib/neptone/state"
  "backup" "/var/lib/neptone/backup"
  "exchange" "/var/lib/neptone/exchange"
  "tls" "/etc/neptone/tls"
  "run" "/var/run/neptone"
  "config" "/etc/neptone/config"
  "bootstrap" "/etc/neptone/bootstrap"
  "cache" "/var/cache/neptone/transcode"
  "staging" "/srv/podcasts/staging"
  "reports" "/srv/podcasts/reports"
  "requests" "/srv/podcasts/requests"
  "store" "/var/lib/neptone/podcast-store"
  "ffmpeg" "/usr/bin/ffmpeg"
  "ffprobe" "/usr/bin/ffprobe"
  | toJson -}}
{{- end -}}

{{/* libraries / library_kinds / library_roots maps of the scanned libraries. */}}
{{- define "neptone.libraryMaps" -}}
{{- $libs := dict -}}
{{- $kinds := dict -}}
{{- $roots := dict -}}
{{- range .Values.libraries -}}
{{- $_ := set $libs .id .root.mountPath -}}
{{- if eq (default "audiobook" .kind) "music" -}}
{{- $_ := set $kinds .id "music" -}}
{{- end -}}
{{- if .musicRoot -}}
{{- $_ := set $roots .id (dict "music" .musicRoot.mountPath) -}}
{{- end -}}
{{- end -}}
{{- dict "libraries" $libs "library_kinds" $kinds "library_roots" $roots | toJson -}}
{{- end -}}

{{/* The API configuration as a dict (JSON); (dict "root" $ "init" bool) */}}
{{- define "neptone.apiConfigJSON" -}}
{{- $v := .root.Values -}}
{{- $p := include "neptone.paths" .root | fromJson -}}
{{- $m := include "neptone.libraryMaps" .root | fromJson -}}
{{- $libraries := $m.libraries -}}
{{- if $v.podcasts.enabled -}}
{{- range $v.podcasts.libraries -}}
{{- $_ := set $libraries . "" -}}
{{- end -}}
{{- end -}}
{{- $c := dict
  "listen" (printf ":%d" (int $v.api.port))
  "server_name" $v.serverName
  "state_dir" $p.state
  "backup_dir" $p.backup
  "exchange_dir" (ternary $p.exchange "" (not (empty $v.libraries)))
  "tls_dir" $p.tls
  "scratch_dir" $p.run
  "libraries" $libraries
  "ffmpeg" $p.ffmpeg
  "backup_interval_seconds" (int $v.api.backupIntervalSeconds)
-}}
{{- if $v.postgresql.enabled -}}
{{- $db := $v.postgresql -}}
{{- $_ := set $c "storage" (dict
  "engine" "postgresql" "host" $db.host "port" (int $db.port)
  "database" $db.database "user" $db.user "readers" (int $db.readers)
  "root_ca" "/db-certs/ca.crt" "certificate" "/db-certs/client.crt" "key" "/db-certs/client.key"
  "standby" (and (eq $v.api.mode "standby") (not .init))) -}}
{{- if and (eq $v.api.mode "active-active") (not .init) -}}
{{- $_ := set $c.storage "active_active" true -}}
{{- end -}}
{{- end -}}
{{- if $m.library_kinds -}}{{- $_ := set $c "library_kinds" $m.library_kinds -}}{{- end -}}
{{- if $m.library_roots -}}{{- $_ := set $c "library_roots" $m.library_roots -}}{{- end -}}
{{- if $v.api.maxConnections -}}{{- $_ := set $c "max_connections" (int $v.api.maxConnections) -}}{{- end -}}
{{- if $v.api.maxNewConnectionsPerSecond -}}{{- $_ := set $c "max_new_connections_per_second" (int $v.api.maxNewConnectionsPerSecond) -}}{{- end -}}
{{- if and $v.transcode.enabled (not .init) -}}
{{- $t := $v.transcode -}}
{{- $tc := dict
  "cache_dir" $p.cache
  "cache_max_bytes" (include "neptone.cacheMaxBytes" .root | int64)
  "ffmpeg" $p.ffmpeg
  "ffprobe" $p.ffprobe
  "codec" $t.codec
  "lossless" $t.lossless
-}}
{{- if $t.workers -}}{{- $_ := set $tc "workers" (int $t.workers) -}}{{- end -}}
{{- if $t.liveStreams -}}{{- $_ := set $tc "live_streams" (int $t.liveStreams) -}}{{- end -}}
{{- if $t.maxQueuedPerAccount -}}{{- $_ := set $tc "max_queued_per_account" (int $t.maxQueuedPerAccount) -}}{{- end -}}
{{- if $t.maxRunningPerAccount -}}{{- $_ := set $tc "max_running_per_account" (int $t.maxRunningPerAccount) -}}{{- end -}}
{{- if $t.jobTimeoutFactor -}}{{- $_ := set $tc "job_timeout_factor" $t.jobTimeoutFactor -}}{{- end -}}
{{- if $t.uncachedOriginalOnly -}}{{- $_ := set $tc "uncached_original_only" true -}}{{- end -}}
{{- $_ := set $c "transcode" $tc -}}
{{- end -}}
{{- with $v.api.enrollment -}}
{{- if .enabled -}}
{{- $e := dict
  "listen" (printf ":%d" (int .port))
  "enroll_address" .enrollAddress
  "api_address" .apiAddress
  "code_ttl_seconds" (int .codeTTLSeconds)
  "leaf_validity_days" (int .leafValidityDays)
-}}
{{- if ne (int .renewalGraceHours) 24 -}}{{- $_ := set $e "renewal_grace_hours" (int .renewalGraceHours) -}}{{- end -}}
{{- if ne (int .maxFailures) 5 -}}{{- $_ := set $e "max_failures" (int .maxFailures) -}}{{- end -}}
{{- if ne (int .perIPPerMinute) 10 -}}{{- $_ := set $e "per_ip_per_minute" (int .perIPPerMinute) -}}{{- end -}}
{{- if ne (int .ipFailureLimit) 20 -}}{{- $_ := set $e "ip_failure_limit" (int .ipFailureLimit) -}}{{- end -}}
{{- $_ := set $c "enrollment" $e -}}
{{- end -}}
{{- end -}}
{{- if $v.podcasts.enabled -}}
{{- $online := $v.podcasts.collector.enabled -}}
{{- $sources := list -}}
{{- range $v.podcasts.sources -}}
{{- $s := dict "id" .id "library" .library "title" .title -}}
{{- if $online -}}{{- $_ := set $s "online" true -}}{{- end -}}
{{- $sources = append $sources $s -}}
{{- end -}}
{{- $pc := dict "staging" $p.staging "reports" $p.reports "store" $p.store "maxBytes" (int64 $v.podcasts.maxBytes) "sources" $sources -}}
{{- if $online -}}{{- $_ := set $pc "requests" $p.requests -}}{{- end -}}
{{- $_ := set $c "podcasts" $pc -}}
{{- end -}}
{{- if .init -}}
{{- $_ := set $c "bootstrap_file" (printf "%s/bootstrap.json" $p.bootstrap) -}}
{{- end -}}
{{- $c | toJson -}}
{{- end -}}

{{/* The indexer's members of the shared configuration (compose indexer.json). */}}
{{- define "neptone.indexerConfigJSON" -}}
{{- $p := include "neptone.paths" . | fromJson -}}
{{- $m := include "neptone.libraryMaps" . | fromJson -}}
{{- $c := dict "libraries" $m.libraries "exchange_dir" $p.exchange -}}
{{- if $m.library_kinds -}}{{- $_ := set $c "library_kinds" $m.library_kinds -}}{{- end -}}
{{- if $m.library_roots -}}{{- $_ := set $c "library_roots" $m.library_roots -}}{{- end -}}
{{- $c | toJson -}}
{{- end -}}

{{/* Effective transcode cache cap in bytes. */}}
{{- define "neptone.cacheMaxBytes" -}}
{{- $size := include "neptone.bytes" .Values.persistence.transcodeCache.size | int64 -}}
{{- if .Values.transcode.cacheMaxBytes -}}
{{- .Values.transcode.cacheMaxBytes | int64 -}}
{{- else -}}
{{- div (mul $size 9) 10 -}}
{{- end -}}
{{- end -}}
