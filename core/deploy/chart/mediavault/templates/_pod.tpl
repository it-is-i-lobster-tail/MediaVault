{{/*
The hardened pod spec every workload of the chart uses: non-root 65532,
RuntimeDefault seccomp, no service-account token, no service links, and the
caller's containers (each with mediavault.containerSecurityContext) and
volumes. Kept in one template so it can move to a shared library chart.

Call with (dict "ctx" $ "p" (dict
  "serviceAccountName" ... "containers" <yaml string> "volumes" <yaml string>
  "nodeSelector" {} "tolerations" [] "affinity" {} "runtimeClassName" ""
  "supplementalGroups" [] "priorityClassName" "" "restartPolicy" ""
  "terminationGracePeriodSeconds" n))
*/}}
{{- define "mediavault.podSpec" -}}
{{- $p := .p -}}
serviceAccountName: {{ $p.serviceAccountName | quote }}
automountServiceAccountToken: false
enableServiceLinks: false
{{- with $p.runtimeClassName }}
runtimeClassName: {{ toString . | quote }}
{{- end }}
{{- with $p.priorityClassName }}
priorityClassName: {{ toString . | quote }}
{{- end }}
{{- with $p.restartPolicy }}
restartPolicy: {{ . | quote }}
{{- end }}
{{- if hasKey $p "terminationGracePeriodSeconds" }}
terminationGracePeriodSeconds: {{ int $p.terminationGracePeriodSeconds }}
{{- end }}
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  fsGroup: 65532
  fsGroupChangePolicy: OnRootMismatch
  {{- with $p.supplementalGroups }}
  supplementalGroups:
    {{- range . }}
    - {{ int64 . }}
    {{- end }}
  {{- end }}
  seccompProfile:
    type: RuntimeDefault
{{- with .ctx.Values.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $p.hostAliases }}
hostAliases:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $p.nodeSelector }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $p.tolerations }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $p.affinity }}
affinity:
  {{- toYaml . | nindent 2 }}
{{- end }}
containers:
  {{- $p.containers | nindent 2 }}
volumes:
  {{- $p.volumes | nindent 2 }}
{{- end -}}
