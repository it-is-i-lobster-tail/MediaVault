{{/*
Cross-field rules the JSON schema cannot express. Each failure names the
values key to fix. The binary validates its configuration again at start
(audio/core/config.go); these checks fail the render instead of a pod.
*/}}
{{- define "neptone.validate" -}}
{{- $v := .Values -}}
{{- if has .Release.Namespace (list "default" "kube-system" "kube-public" "kube-node-lease") -}}
{{- fail "install Neptone into its own dedicated namespace (not default or kube-*)" -}}
{{- end -}}
{{- if not $v.serverName -}}{{- fail "serverName is required" -}}{{- end -}}

{{/* ---- images (resolve now so a missing digest fails early) ---- */}}
{{- $_ := include "neptone.image" (dict "root" . "image" $v.images.api "name" "api") -}}

{{/* ---- secrets ---- */}}
{{- if not $v.tls.serverSecret -}}{{- fail "tls.serverSecret is required (keys cert.pem, key.pem)" -}}{{- end -}}
{{- if not $v.tls.trustSecret -}}{{- fail "tls.trustSecret is required (keys server-ca.pem, listener-ca.pem, operator-ca.pem)" -}}{{- end -}}
{{- $apiSecrets := compact (list $v.tls.serverSecret $v.tls.trustSecret $v.tls.issuingSecret) -}}
{{- if $v.bootstrap.enabled -}}
{{- if not $v.bootstrap.secretName -}}{{- fail "bootstrap.enabled needs bootstrap.secretName (key bootstrap.json)" -}}{{- end -}}
{{- if has $v.bootstrap.secretName $apiSecrets -}}{{- fail "bootstrap.secretName must be its own Secret, not a TLS Secret" -}}{{- end -}}
{{- end -}}

{{/* ---- external PostgreSQL ---- */}}
{{- $db := $v.postgresql -}}
{{- if $db.enabled -}}
{{- if not (and (ge (len $db.host) 2) $db.clientSecret $db.destinations) -}}{{- fail "postgresql.enabled requires host, clientSecret and destinations" -}}{{- end -}}
{{- if or (has $db.clientSecret $apiSecrets) (has $db.clientSecret (list $v.bootstrap.secretName $v.console.oidcSecret $v.console.bootstrapSecret $v.console.tls.webSecret $v.console.tls.apiClientSecret)) -}}
{{- fail "postgresql.clientSecret must be its own Secret" -}}
{{- end -}}
{{- $apiSecrets = append $apiSecrets $db.clientSecret -}}
{{- if $v.persistence.state.existingClaim -}}{{- fail "postgresql uses per-pod scratch, remove persistence.state.existingClaim" -}}{{- end -}}
{{- end -}}

{{/* ---- NeptoneD API topology ---- */}}
{{- $replicas := int $v.api.replicas -}}
{{- if eq $v.api.mode "standalone" -}}
{{- if ne $replicas 1 -}}{{- fail "standalone requires api.replicas=1" -}}{{- end -}}
{{- else -}}
{{- if not $db.enabled -}}{{- fail "NeptoneD HA requires postgresql.enabled" -}}{{- end -}}
{{- if and (eq $v.api.mode "standby") (ne $replicas 2) -}}{{- fail "standby requires api.replicas=2" -}}{{- end -}}
{{- if and (eq $v.api.mode "active-active") (lt $replicas 2) -}}{{- fail "active-active requires api.replicas >= 2" -}}{{- end -}}
{{- if $v.api.affinity -}}{{- fail "NeptoneD HA supplies mandatory api.affinity" -}}{{- end -}}
{{- if and $v.transcode.enabled (ne $v.persistence.transcodeCache.type "emptyDir") -}}
{{- fail "NeptoneD HA requires emptyDir for the transcode cache" -}}
{{- end -}}
{{- range $v.libraries -}}
{{- if or .root.hostPath (and .musicRoot .musicRoot.hostPath) -}}{{- fail "NeptoneD HA requires shared media, not hostPath" -}}{{- end -}}
{{- end -}}
{{- range $key := include "neptone.volumeKeys" . | fromJsonArray -}}
{{- if and (ne $key "collectorState") (not (has "ReadWriteMany" (index $v.persistence $key).accessModes)) -}}
{{- fail (printf "NeptoneD HA requires ReadWriteMany on persistence.%s" $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* ---- enrollment ---- */}}
{{- $e := $v.api.enrollment -}}
{{- if $e.enabled -}}
{{- if or (not $e.enrollAddress) (not $e.apiAddress) -}}
{{- fail "api.enrollment.enabled needs api.enrollment.enrollAddress and api.enrollment.apiAddress (host:port phones dial)" -}}
{{- end -}}
{{- if eq (int $e.port) (int $v.api.port) -}}{{- fail "api.enrollment.port must differ from api.port" -}}{{- end -}}
{{- if not $v.tls.issuingSecret -}}{{- fail "api.enrollment.enabled needs tls.issuingSecret (issuing-ca.pem, issuing-key.pem)" -}}{{- end -}}
{{- end -}}

{{/* ---- libraries ---- */}}
{{- $ids := list -}}
{{- $roots := list -}}
{{- range $v.libraries -}}
{{- if has .id $ids -}}{{- fail (printf "libraries: duplicate id %q" .id) -}}{{- end -}}
{{- $ids = append $ids .id -}}
{{- if and .musicRoot (eq (default "audiobook" .kind) "music") -}}
{{- fail (printf "libraries[%s]: a music library cannot add a musicRoot (only audiobook libraries can)" .id) -}}
{{- end -}}
{{- $mine := list .root.mountPath -}}
{{- if .musicRoot -}}{{- $mine = append $mine .musicRoot.mountPath -}}{{- end -}}
{{- range $r := $mine -}}
{{- range $prev := $roots -}}
{{- if or (eq $prev $r) (hasPrefix (printf "%s/" $prev) $r) (hasPrefix (printf "%s/" $r) $prev) -}}
{{- fail (printf "library mount paths %s and %s overlap; every root needs its own non-nested path" $prev $r) -}}
{{- end -}}
{{- end -}}
{{- $roots = append $roots $r -}}
{{- end -}}
{{- end -}}
{{- $all := $ids -}}
{{- if $v.podcasts.enabled -}}
{{- range $v.podcasts.libraries -}}
{{- if has . $all -}}{{- fail (printf "podcasts.libraries: %q is already a library id" .) -}}{{- end -}}
{{- $all = append $all . -}}
{{- end -}}
{{- end -}}
{{- if not $all -}}{{- fail "configure at least one library (libraries) or podcast library (podcasts.libraries)" -}}{{- end -}}
{{- if gt (len $all) 32 -}}{{- fail "at most 32 libraries (scanned and podcast-only) are supported" -}}{{- end -}}
{{- if $v.libraries -}}
{{- $_ := include "neptone.image" (dict "root" . "image" $v.images.indexer "name" "indexer") -}}
{{- end -}}

{{/* ---- podcasts ---- */}}
{{- if $v.podcasts.enabled -}}
{{- $p := $v.podcasts -}}
{{- if not $p.sources -}}{{- fail "podcasts.enabled needs at least one podcasts.sources entry" -}}{{- end -}}
{{- $sids := list -}}
{{- $used := list -}}
{{- range $p.sources -}}
{{- if has .id $sids -}}{{- fail (printf "podcasts.sources: duplicate id %q" .id) -}}{{- end -}}
{{- if not (has .library $all) -}}{{- fail (printf "podcasts.sources[%s].library %q is not a configured library" .id .library) -}}{{- end -}}
{{- if not (trim .title) -}}{{- fail (printf "podcasts.sources[%s].title is blank" .id) -}}{{- end -}}
{{- $sids = append $sids .id -}}
{{- $used = append $used .library -}}
{{- end -}}
{{- range $p.libraries -}}
{{- if not (has . $used) -}}{{- fail (printf "podcasts.libraries: %q has no source" .) -}}{{- end -}}
{{- end -}}
{{- $_ := include "neptone.image" (dict "root" . "image" $v.images.podcastIndexer "name" "podcastIndexer") -}}
{{- if $p.collector.enabled -}}
{{- $_ := include "neptone.image" (dict "root" . "image" $v.images.podcastCollector "name" "podcastCollector") -}}
{{- if not $p.collector.registrySecret -}}{{- fail "podcasts.collector.enabled needs podcasts.collector.registrySecret (key podcast-origins.json)" -}}{{- end -}}
{{- $cs := concat $apiSecrets (list $p.collector.registrySecret) -}}
{{- if has $p.collector.registrySecret $apiSecrets -}}{{- fail "podcasts.collector.registrySecret must not be an API TLS Secret" -}}{{- end -}}
{{- $oids := list -}}
{{- range $p.collector.origins -}}
{{- if or (has .id $oids) (has .secretName $cs) -}}{{- fail "podcasts.collector.origins: ids and Secrets must be unique and separate from the API and registry Secrets" -}}{{- end -}}
{{- $oids = append $oids .id -}}
{{- $cs = append $cs .secretName -}}
{{- end -}}
{{- end -}}
{{- else if $v.podcasts.collector.enabled -}}
{{- fail "podcasts.collector.enabled requires podcasts.enabled" -}}
{{- end -}}

{{/* ---- administration ---- */}}
{{- if or (eq (int $v.admin.service.port) (int $v.api.port)) (and $e.enabled (eq (int $v.admin.service.port) (int $e.port))) -}}
{{- fail "admin.service.port must differ from api.port and enrollment.port" -}}
{{- end -}}
{{- range $name := list "admin" "console" -}}
{{- $plane := index $v $name -}}
{{- $route := and (eq $name "console") $v.gateway.enabled $v.gateway.console.parentRefs -}}
{{- $external := or $route (ne $plane.service.type "ClusterIP") -}}
{{- if eq $plane.profile "private" -}}
{{- if $external -}}{{- fail (printf "%s.profile private requires ClusterIP and no gateway route" $name) -}}{{- end -}}
{{- range $plane.allowedSources -}}
{{- if .cidr -}}{{- fail (printf "%s.profile private allows only pod or namespace selectors" $name) -}}{{- end -}}
{{- end -}}
{{- else -}}
{{- if not (and $external $plane.allowedSources) -}}{{- fail (printf "%s.profile public needs external exposure and explicit allowedSources" $name) -}}{{- end -}}
{{- range $plane.allowedSources -}}
{{- if and .cidr (hasSuffix "/0" .cidr) -}}{{- fail (printf "%s.allowedSources cannot allow the entire internet" $name) -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* ---- console ---- */}}
{{- if $v.console.enabled -}}
{{- $c := $v.console -}}
{{- if not $c.name -}}{{- fail "console.enabled needs console.name (DNS name on the browser certificate)" -}}{{- end -}}
{{- if or (not $c.tls.webSecret) (not $c.tls.apiClientSecret) -}}
{{- fail "console.enabled needs console.tls.webSecret (tls.crt, tls.key) and console.tls.apiClientSecret (cert.pem, key.pem)" -}}
{{- end -}}
{{- if and (eq $c.profile "public") (not $c.oidcSecret) -}}{{- fail "console.profile public requires console.oidcSecret" -}}{{- end -}}
{{- if $c.oidcSecret -}}
{{- if or $c.bootstrapSecret (has $c.oidcSecret (concat $apiSecrets (list $c.tls.webSecret $c.tls.apiClientSecret))) -}}{{- fail "console.oidcSecret requires a separate Secret and no bootstrapSecret" -}}{{- end -}}
{{- if or (not $c.oidcDestinations) (gt (len $c.origins) 1) -}}{{- fail "console.oidcSecret needs oidcDestinations and a single origin" -}}{{- end -}}
{{- else if not $c.bootstrapSecret -}}{{- fail "console.enabled needs console.bootstrapSecret or console.oidcSecret" -}}{{- end -}}
{{- if has $c.bootstrapSecret (concat $apiSecrets (list $c.tls.webSecret $c.tls.apiClientSecret)) -}}
{{- fail "console.bootstrapSecret must be its own Secret" -}}
{{- end -}}
{{- if has $c.tls.apiClientSecret $apiSecrets -}}{{- fail "console.tls.apiClientSecret must not be an API TLS Secret" -}}{{- end -}}
{{- $_ := include "neptone.image" (dict "root" . "image" $v.images.console "name" "console") -}}
{{- $idle := include "neptone.seconds" $c.idleTimeout | int -}}
{{- $abs := include "neptone.seconds" $c.absoluteTimeout | int -}}
{{- if or (lt $idle 10) (gt $idle 86400) (lt $abs $idle) (gt $abs 86400) -}}
{{- fail "console timeouts: idleTimeout 10s..24h, absoluteTimeout between idleTimeout and 24h" -}}
{{- end -}}
{{- end -}}

{{/* ---- transcode cache ---- */}}
{{- if $v.transcode.enabled -}}
{{- $size := include "neptone.bytes" $v.persistence.transcodeCache.size | int64 -}}
{{- $cap := include "neptone.cacheMaxBytes" . | int64 -}}
{{- if or (lt $cap 1048576) (gt $cap 1125899906842624) -}}
{{- fail (printf "transcode cache cap %d bytes is outside 1 MiB..1 PiB" $cap) -}}
{{- end -}}
{{- if gt (mul $cap 10) (mul $size 9) -}}
{{- fail (printf "transcode.cacheMaxBytes (%d) must leave 10%% of persistence.transcodeCache.size (%s) free for in-flight encodes" $cap $v.persistence.transcodeCache.size) -}}
{{- end -}}
{{- end -}}

{{/* ---- storage: no volume may double as another ---- */}}
{{- $keys := include "neptone.volumeKeys" . | fromJsonArray -}}
{{- $claims := list -}}
{{- range $keys -}}
{{- $n := include "neptone.claimName" (dict "root" $ "key" .) -}}
{{- if has $n $claims -}}{{- fail (printf "persistence.%s uses claim %q, which another volume already uses; state, backups, exchange, transcode cache and podcast volumes must be separate" . $n) -}}{{- end -}}
{{- $claims = append $claims $n -}}
{{- end -}}
{{- range $v.libraries -}}
{{- range $src := compact (list .root .musicRoot) -}}
{{- if and $src.existingClaim (has $src.existingClaim.claimName $claims) -}}
{{- fail (printf "library claim %q is also a service volume; media must be on its own read-only claim" $src.existingClaim.claimName) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $k := list "exchange" "podcastStaging" "podcastReports" "podcastRequests" -}}
{{- if and (has $k $keys) (has "ReadWriteOncePod" (index $v.persistence $k).accessModes) -}}
{{- fail (printf "persistence.%s is mounted by the API and a job at the same time; ReadWriteOncePod cannot work" $k) -}}
{{- end -}}
{{- end -}}

{{/* ---- exposure ---- */}}
{{- if and $v.gateway.enabled (not (or $v.gateway.api.parentRefs $v.gateway.enrollment.parentRefs $v.gateway.console.parentRefs)) -}}
{{- fail "gateway.enabled needs parentRefs for at least one of gateway.api, gateway.enrollment, gateway.console" -}}
{{- end -}}
{{- end -}}

{{/* Go duration (h/m/s units only) in whole seconds. */}}
{{- define "neptone.seconds" -}}
{{- $s := toString . -}}
{{- if not (regexMatch "^([0-9]+h)?([0-9]+m)?([0-9]+s)?$" $s) -}}{{- fail (printf "duration %q: use h, m and s units, e.g. 15m or 8h" $s) -}}{{- end -}}
{{- $h := regexFind "[0-9]+h" $s | trimSuffix "h" | default "0" | int -}}
{{- $m := regexFind "[0-9]+m" $s | trimSuffix "m" | default "0" | int -}}
{{- $sec := regexFind "[0-9]+s" $s | trimSuffix "s" | default "0" | int -}}
{{- add (mul $h 3600) (mul $m 60) $sec -}}
{{- end -}}
