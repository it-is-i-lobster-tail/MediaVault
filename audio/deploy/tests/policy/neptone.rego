# Policy pass over one rendered release (conftest --combine: input is a list
# of {path, contents}). deny = must never ship; warn = allowed, flagged.
package main

import rego.v1

docs := [d | some f in input; d := f.contents; d != null]

workload_kinds := {"Deployment", "StatefulSet", "Job", "DaemonSet", "ReplicaSet"}

# Pod templates with the owning document.
pods contains {"doc": d, "spec": d.spec.template.spec, "labels": object.get(d.spec.template.metadata, "labels", {})} if {
	some d in docs
	workload_kinds[d.kind]
}

pods contains {"doc": d, "spec": d.spec.jobTemplate.spec.template.spec, "labels": object.get(d.spec.jobTemplate.spec.template.metadata, "labels", {})} if {
	some d in docs
	d.kind == "CronJob"
}

containers contains {"pod": p, "c": c} if {
	some p in pods
	some c in array.concat(object.get(p.spec, "containers", []), object.get(p.spec, "initContainers", []))
}

name(p) := sprintf("%s/%s", [p.doc.kind, p.doc.metadata.name])

# ---- pod hardening ---------------------------------------------------------
deny contains msg if {
	some p in pods
	not p.spec.securityContext.runAsNonRoot
	msg := sprintf("%s: pod must set runAsNonRoot", [name(p)])
}

deny contains msg if {
	some p in pods
	p.spec.securityContext.runAsUser != 65532
	msg := sprintf("%s: pod must run as 65532", [name(p)])
}

deny contains msg if {
	some p in pods
	p.spec.securityContext.seccompProfile.type != "RuntimeDefault"
	msg := sprintf("%s: seccomp must be RuntimeDefault", [name(p)])
}

deny contains msg if {
	some p in pods
	p.spec.automountServiceAccountToken != false
	msg := sprintf("%s: service account token must not be mounted", [name(p)])
}

deny contains msg if {
	some p in pods
	some k in ["hostNetwork", "hostPID", "hostIPC"]
	object.get(p.spec, k, false) == true
	msg := sprintf("%s: %s is forbidden", [name(p), k])
}

deny contains msg if {
	some x in containers
	s := object.get(x.c, "securityContext", {})
	not s.readOnlyRootFilesystem == true
	msg := sprintf("%s/%s: root filesystem must be read-only", [name(x.pod), x.c.name])
}

deny contains msg if {
	some x in containers
	s := object.get(x.c, "securityContext", {})
	not s.allowPrivilegeEscalation == false
	msg := sprintf("%s/%s: allowPrivilegeEscalation must be false", [name(x.pod), x.c.name])
}

deny contains msg if {
	some x in containers
	object.get(object.get(x.c, "securityContext", {}), "privileged", false) == true
	msg := sprintf("%s/%s: privileged is forbidden", [name(x.pod), x.c.name])
}

deny contains msg if {
	some x in containers
	not "ALL" in object.get(object.get(object.get(x.c, "securityContext", {}), "capabilities", {}), "drop", [])
	msg := sprintf("%s/%s: capabilities must drop ALL", [name(x.pod), x.c.name])
}

deny contains msg if {
	some x in containers
	count(object.get(object.get(object.get(x.c, "securityContext", {}), "capabilities", {}), "add", [])) > 0
	msg := sprintf("%s/%s: no capability may be added", [name(x.pod), x.c.name])
}

# ---- images ----------------------------------------------------------------
deny contains msg if {
	some x in containers
	not regex.match(`@sha256:[a-f0-9]{64}$`, x.c.image)
	not data.allow_tag_images
	msg := sprintf("%s/%s: image %s is not pinned by digest", [name(x.pod), x.c.name, x.c.image])
}

deny contains msg if {
	some x in containers
	regex.match(`:(latest|stable|edge|main|master)(@|$)`, x.c.image)
	msg := sprintf("%s/%s: floating tag in %s", [name(x.pod), x.c.name, x.c.image])
}

# ---- resources -------------------------------------------------------------
deny contains msg if {
	some x in containers
	some kind in ["requests", "limits"]
	some r in ["cpu", "memory", "ephemeral-storage"]
	not x.c.resources[kind][r]
	msg := sprintf("%s/%s: resources.%s.%s must be set", [name(x.pod), x.c.name, kind, r])
}

deny contains msg if {
	some p in pods
	some v in object.get(p.spec, "volumes", [])
	v.emptyDir
	not v.emptyDir.sizeLimit
	msg := sprintf("%s: emptyDir %s needs a sizeLimit", [name(p), v.name])
}

# ---- volumes ---------------------------------------------------------------
warn contains msg if {
	some p in pods
	some v in object.get(p.spec, "volumes", [])
	v.hostPath
	msg := sprintf("%s: hostPath volume %s (not allowed under Restricted Pod Security)", [name(p), v.name])
}

deny contains msg if {
	some x in containers
	some m in object.get(x.c, "volumeMounts", [])
	some v in x.pod.spec.volumes
	v.name == m.name
	v.hostPath
	not m.readOnly == true
	msg := sprintf("%s/%s: hostPath %s must be mounted read-only", [name(x.pod), x.c.name, m.name])
}

# Secret-backed mounts must not use subPath: the kubelet never updates a
# subPath file, which would silently stop certificate rotation.
deny contains msg if {
	some x in containers
	some m in object.get(x.c, "volumeMounts", [])
	m.subPath
	some v in x.pod.spec.volumes
	v.name == m.name
	secret_backed(v)
	msg := sprintf("%s/%s: secret volume %s mounted with subPath", [name(x.pod), x.c.name, m.name])
}

secret_backed(v) if v.secret
secret_backed(v) if v.projected

# Only the API, console and collector may see Secrets.
deny contains msg if {
	some p in pods
	not p.labels["app.kubernetes.io/component"] in {"api", "console", "podcast-collector", "init"}
	some v in object.get(p.spec, "volumes", [])
	secret_backed(v)
	msg := sprintf("%s: %s must not mount Secrets", [name(p), p.labels["app.kubernetes.io/component"]])
}

# ---- single writer ---------------------------------------------------------
api_workloads := [d |
	some d in docs
	workload_kinds[d.kind]
	d.kind != "Job"
	d.spec.template.metadata.labels["app.kubernetes.io/component"] == "api"
]

serving if {
	some d in docs
	d.kind == "Service"
	endswith(d.metadata.name, "-api")
}

deny contains "serving release must render exactly one API workload" if {
	serving
	count(api_workloads) != 1
}

deny contains msg if {
	some d in api_workloads
	d.kind != "StatefulSet"
	msg := sprintf("%s: the API must be a StatefulSet", [d.metadata.name])
}

# Only an explicit NeptoneD HA config can justify a second pod.
database := db if {
	some cm in docs
	cm.kind == "ConfigMap"
	endswith(cm.metadata.name, "-api-config")
	db := json.unmarshal(cm.data["config.json"]).storage
	db.engine == "postgresql"
}

valid_ha_mode(d) if {
	d.spec.replicas == 2
	database.standby == true
	object.get(database, "active_active", false) == false
	d.spec.updateStrategy.type == "OnDelete"
	d.spec.template.spec.containers[0].startupProbe.exec.command == ["/usr/local/bin/neptone-api", "probe", "liveness"]
}

valid_ha_mode(d) if {
	d.spec.replicas >= 2
	database.active_active == true
	database.standby == false
	d.spec.updateStrategy.type == "RollingUpdate"
	d.spec.template.spec.containers[0].startupProbe.exec.command == ["/usr/local/bin/neptone-api", "probe", "readiness"]
}

default eviction_budget := 0

eviction_budget := 1 if {
	database.active_active == true
}

valid_ha(d) if {
	some budget in docs
	budget.kind == "PodDisruptionBudget"
	budget.spec.selector == d.spec.selector
	budget.spec.maxUnavailable == eviction_budget
	valid_ha_mode(d)
	d.spec.podManagementPolicy == "Parallel"
	pod := d.spec.template.spec
	some v in pod.volumes
	v.name == "state"
	v.emptyDir
	every cache in [vol | some vol in pod.volumes; vol.name == "transcode-cache"] {
		cache.emptyDir
	}
	pod.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution[_].topologyKey == "kubernetes.io/hostname"
	c := pod.containers[0]
	c.readinessProbe.exec.command == ["/usr/local/bin/neptone-api", "probe", "readiness"]
}

requires_ha(d) if { d.spec.replicas != 1 }
requires_ha(_) if { database.standby == true }
requires_ha(_) if { database.active_active == true }

deny contains msg if {
	some d in api_workloads
	requires_ha(d)
	not valid_ha(d)
	msg := sprintf("%s: the API must have exactly one replica unless using NeptoneD HA", [d.metadata.name])
}

deny contains msg if {
	some d in docs
	d.kind == "HorizontalPodAutoscaler"
	msg := sprintf("%s: autoscaling a single writer is forbidden", [d.metadata.name])
}

deny contains msg if {
	some d in docs
	d.kind == "PodDisruptionBudget"
	object.get(d.spec, "minAvailable", 0) != 0
	msg := sprintf("%s: use maxUnavailable: %d", [d.metadata.name, eviction_budget])
}

# ---- exposure --------------------------------------------------------------
deny contains msg if {
	some d in docs
	d.kind == "Service"
	d.spec.type == "LoadBalancer"
	object.get(object.get(d.metadata, "annotations", {}), "neptone/load-balancer", "") != "requested"
	msg := sprintf("%s: LoadBalancer Service not requested in values", [d.metadata.name])
}

deny contains msg if {
	some d in docs
	d.kind in {"Ingress", "HTTPRoute", "GRPCRoute"}
	msg := sprintf("%s %s: TLS must never be terminated in front of Neptone", [d.kind, d.metadata.name])
}

deny contains msg if {
	some p in pods
	some c in p.spec.containers
	some probe in ["readinessProbe", "livenessProbe", "startupProbe"]
	pr := object.get(c, probe, {})
	some k in ["httpGet", "tcpSocket", "grpc"]
	pr[k]
	msg := sprintf("%s/%s: %s must be exec (no plaintext health port)", [name(p), c.name, probe])
}

# ---- network policy coverage ----------------------------------------------
policies := [d | some d in docs; d.kind == "NetworkPolicy"]

selects(np, labels) if {
	sel := object.get(np.spec.podSelector, "matchLabels", {})
	count(sel) > 0
	every k, v in sel {
		labels[k] == v
	}
}

deny contains msg if {
	some p in pods
	not some_policy(p.labels)
	msg := sprintf("%s: no workload NetworkPolicy selects this pod", [name(p)])
}

some_policy(labels) if {
	some np in policies
	selects(np, labels)
}

deny contains msg if {
	some np in policies
	not "Egress" in np.spec.policyTypes
	msg := sprintf("%s: every policy must also restrict egress", [np.metadata.name])
}

db_destination(np, rule, peer) if {
	np.spec.podSelector.matchLabels["app.kubernetes.io/component"] in {"api", "init"}
	rule.ports == [{"protocol": "TCP", "port": database.port}]
	net.cidr_is_valid(peer.ipBlock.cidr)
	regex.match(`^([0-9.]+/32|[0-9a-fA-F:]+/128)$`, peer.ipBlock.cidr)
}

# Console OIDC may reach individual provider addresses over HTTPS only.
oidc_destination(np, rule, peer) if {
	np.spec.podSelector.matchLabels["app.kubernetes.io/component"] == "console"
	rule.ports == [{"protocol": "TCP", "port": 443}]
	net.cidr_is_valid(peer.ipBlock.cidr)
	regex.match(`^([0-9.]+/32|[0-9a-fA-F:]+/128)$`, peer.ipBlock.cidr)
}

deny contains msg if {
	some np in policies
	some rule in object.get(np.spec, "egress", [])
	some peer in object.get(rule, "to", [{}])
	peer.ipBlock
	np.spec.podSelector.matchLabels["app.kubernetes.io/component"] != "podcast-collector"
	not db_destination(np, rule, peer)
	not oidc_destination(np, rule, peer)
	msg := sprintf("%s: only the collector, console OIDC and PostgreSQL may have ipBlock egress", [np.metadata.name])
}

deny contains msg if {
	some np in policies
	some rule in object.get(np.spec, "egress", [])
	not rule.to
	msg := sprintf("%s: egress rule without destination allows everything", [np.metadata.name])
}

deny contains msg if {
	some np in policies
	some rule in object.get(np.spec, "ingress", [])
	not rule.from
	msg := sprintf("%s: ingress rule without sources allows everything", [np.metadata.name])
}

deny contains msg if {
	some np in policies
	np.spec.podSelector.matchLabels["app.kubernetes.io/component"] == "podcast-collector"
	some rule in np.spec.egress
	some peer in rule.to
	peer.ipBlock.cidr in {"0.0.0.0/0", "::/0"}
	some blocked in ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "127.0.0.0/8", "fc00::/7", "fe80::/10"]
	is_v4(blocked) == is_v4(peer.ipBlock.cidr)
	not blocked in object.get(peer.ipBlock, "except", [])
	msg := sprintf("%s: internet egress must exclude %s", [np.metadata.name, blocked])
}

deny contains msg if {
	some np in policies
	np.spec.podSelector.matchLabels["app.kubernetes.io/component"] == "podcast-collector"
	some rule in np.spec.egress
	some peer in rule.to
	peer.ipBlock.cidr in {"0.0.0.0/0", "::/0"}
	some port in rule.ports
	not port.port == 443
	port.port < 1024
	msg := sprintf("%s: internet egress to privileged port %v", [np.metadata.name, port.port])
}

is_v4(c) := contains(c, ".")

deny contains msg if {
	some np in policies
	some rule in object.get(np.spec, "ingress", [])
	not rule.ports
	msg := sprintf("%s: ingress must name exact ports", [np.metadata.name])
}
