#!/usr/bin/env python3
"""Offline chart tests. No Kubernetes cluster or context is contacted.

Layers, all over the scenario matrix below:
  lint        helm lint --strict
  render      helm template (cached in audio/deploy/tests/.out/<scenario>.yaml)
  kubeconform strict schemas, Kubernetes 1.30 and 1.37, plus the TLSRoute CRD
  policy      conftest with audio/deploy/tests/policy (and a self-test that the
              policy catches violations)
  contract    structural assertions in Python
  golden      compose configs vs rendered configs; per-scenario snapshots in
              audio/deploy/tests/golden (UPDATE_GOLDEN=1 rewrites them)
  binaries    the real neptone-api / neptone-indexer / neptone-console
              validate the rendered configuration (built from this tree)
  negative    template fail guards and values.schema.json rejections

Tools come from audio/deploy/tests/tools.sh (pinned, checksum-verified).
"""
import copy
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

import yaml

import check_standby

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent.parent  # the MediaVault root (the Go module)
CHART = HERE.parent / "helm" / "neptone"
VALUES = HERE / "values"
GOLDEN = HERE / "golden"
OUT = HERE / ".out"
COMPOSE = HERE.parent / "compose" / "config"
NS = "neptone-test"
RELEASE = "nt"
K8S_VERSIONS = ("1.30.0", "1.37.0")


def tools():
    out = subprocess.run([str(HERE / "tools.sh")], check=True, capture_output=True, text=True).stdout
    return Path(out.strip().splitlines()[-1])


BIN = tools()
HELM, KUBECONFORM, CONFTEST = (str(BIN / n) for n in ("helm", "kubeconform", "conftest"))
SCHEMAS = HERE / ".tools" / "schemas"

# scenario -> values files layered over base.yaml
SCENARIOS = {
    "minimal": ["minimal"],
    "compose": ["compose"],
    "full": ["full"],
    "console-on": ["minimal", "console-on"],
    "console-off": ["compose"],
    "podcasts-offline": ["minimal", "podcasts-offline"],
    "podcasts-online": ["minimal", "podcasts-online"],
    "music-only": ["music-only"],
    "enrollment-off": ["enrollment-off"],
    "existing-claims": ["minimal", "existing-claims"],
    "storage-classes": ["minimal", "storage-classes"],
    "hostpath": ["minimal", "hostpath"],
    "bootstrap": ["compose", "bootstrap"],
    "postgresql": ["minimal", "postgresql"],
    "standby": ["minimal", "postgresql", "standby"],
    "active-active": ["minimal", "postgresql", "active-active"],
    "active-active-init": ["minimal", "postgresql", "active-active", "bootstrap"],
    "postgresql-init": ["minimal", "postgresql", "standby", "bootstrap"],
}


def value_args(names):
    args = ["-f", str(VALUES / "base.yaml")]
    for n in names:
        args += ["-f", str(VALUES / f"{n}.yaml")]
    return args


def helm_template(names, *extra, namespace=NS, release=RELEASE):
    return subprocess.run(
        [HELM, "template", release, str(CHART), "--namespace", namespace, "--kube-version", "1.30.0", *value_args(names), *extra],
        capture_output=True, text=True, check=False,
    )


_cache = {}


def render(scenario):
    if scenario not in _cache:
        r = helm_template(SCENARIOS[scenario])
        if r.returncode:
            raise AssertionError(f"{scenario}: helm template failed:\n{r.stderr}")
        OUT.mkdir(exist_ok=True)
        (OUT / f"{scenario}.yaml").write_text(r.stdout)
        _cache[scenario] = [d for d in yaml.safe_load_all(r.stdout) if d]
    return _cache[scenario]


def find(docs, kind, suffix=None):
    return [d for d in docs if d["kind"] == kind and (suffix is None or d["metadata"]["name"].endswith(suffix))]


def one(docs, kind, suffix=None):
    m = find(docs, kind, suffix)
    assert len(m) == 1, (kind, suffix, [d["metadata"]["name"] for d in m])
    return m[0]


def pod_templates(docs):
    for d in docs:
        if d["kind"] in ("Deployment", "StatefulSet", "Job"):
            yield d, d["spec"]["template"]
        elif d["kind"] == "CronJob":
            yield d, d["spec"]["jobTemplate"]["spec"]["template"]


def mounts(container):
    return {m["mountPath"]: (m["name"], m.get("readOnly", False)) for m in container.get("volumeMounts", [])}


def config_maps(docs):
    """{(configmap name minus release prefix, key): parsed JSON}"""
    out = {}
    for cm in find(docs, "ConfigMap"):
        short = cm["metadata"]["name"].removeprefix(f"{RELEASE}-neptone-")
        for k, v in cm["data"].items():
            out[(short, k)] = json.loads(v)
    return out


class Lint(unittest.TestCase):
    def test_helm_lint_strict(self):
        for s, names in SCENARIOS.items():
            with self.subTest(scenario=s):
                r = subprocess.run([HELM, "lint", "--strict", str(CHART), "--namespace", NS, "--kube-version", "1.30.0", *value_args(names)],
                                   capture_output=True, text=True)
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)


class Kubeconform(unittest.TestCase):
    def test_all_scenarios_validate_strictly(self):
        files = []
        for s in SCENARIOS:
            render(s)
            files.append(str(OUT / f"{s}.yaml"))
        for v in K8S_VERSIONS:
            with self.subTest(kubernetes=v):
                r = subprocess.run([
                    KUBECONFORM, "-strict", "-summary", "-output", "text", "-kubernetes-version", v,
                    "-schema-location", str(SCHEMAS) + "/{{ .NormalizedKubernetesVersion }}-standalone{{ .StrictSuffix }}/{{ .ResourceKind }}{{ .KindSuffix }}.json",
                    "-schema-location", str(SCHEMAS) + "/crds/{{ .Group }}/{{ .ResourceKind }}_{{ .ResourceAPIVersion }}.json",
                    *files], capture_output=True, text=True)
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
                self.assertIn("Invalid: 0, Errors: 0, Skipped: 0", r.stdout)


def conftest(path, data=None):
    args = [CONFTEST, "test", "--combine", "--no-color", "--policy", str(HERE / "policy"), str(path)]
    if data:
        args += ["--data", str(data)]
    return subprocess.run(args, capture_output=True, text=True)


class Policy(unittest.TestCase):
    def test_policy_passes_every_scenario(self):
        for s in SCENARIOS:
            render(s)
            with self.subTest(scenario=s):
                r = conftest(OUT / f"{s}.yaml")
                self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
                if s == "hostpath":
                    self.assertIn("hostPath volume", r.stdout)

    def test_ha_policy_rejects_unsafe_changes(self):
        with tempfile.TemporaryDirectory() as tmp:
            for scenario in ("standby", "active-active"):
                for mutation in ("invalid count", "shared state", "early readiness", "wide egress", "wrong DB port", "missing mode",
                                 "shared cache", "unsafe eviction"):
                    with self.subTest(scenario=scenario, mutation=mutation):
                        docs = copy.deepcopy(render(scenario))
                        sts = one(docs, "StatefulSet")["spec"]
                        pod = sts["template"]["spec"]
                        rule = one(docs, "NetworkPolicy", "-api")["spec"]["egress"][0]
                        if mutation == "invalid count":
                            sts["replicas"] = 3 if scenario == "standby" else 1
                        elif mutation == "shared state":
                            next(v for v in pod["volumes"] if v["name"] == "state").pop("emptyDir")
                        elif mutation == "shared cache":
                            next(v for v in pod["volumes"] if v["name"] == "transcode-cache").pop("emptyDir")
                        elif mutation == "unsafe eviction":
                            one(docs, "PodDisruptionBudget")["spec"]["maxUnavailable"] = 2
                        elif mutation == "early readiness":
                            pod["containers"][0]["readinessProbe"]["exec"]["command"][-1] = "liveness"
                        elif mutation == "wide egress":
                            rule["to"][0]["ipBlock"]["cidr"] = "0.0.0.0/0"
                        elif mutation == "wrong DB port":
                            rule["ports"][0]["port"] = 443
                        else:
                            cm = one(docs, "ConfigMap", "-api-config")["data"]
                            cfg = json.loads(cm["config.json"])
                            cfg["storage"]["standby" if scenario == "standby" else "active_active"] = False
                            cm["config.json"] = json.dumps(cfg)
                        path = Path(tmp) / "ha.yaml"
                        path.write_text(yaml.safe_dump_all(docs))
                        self.assertNotEqual(conftest(path).returncode, 0)

    def test_policy_catches_violations(self):
        base = render("full")

        def mutate(fn):
            docs = copy.deepcopy(base)
            fn(docs)
            return docs

        def api(docs):
            return one(docs, "StatefulSet")

        def first_container(docs):
            return api(docs)["spec"]["template"]["spec"]["containers"][0]

        cases = {
            "exactly one replica": lambda d: api(d)["spec"].update(replicas=2),
            "not pinned by digest": lambda d: first_container(d).update(image="registry.example.net/neptone/api:latest"),
            "root filesystem must be read-only": lambda d: first_container(d)["securityContext"].update(readOnlyRootFilesystem=False),
            "must run as 65532": lambda d: api(d)["spec"]["template"]["spec"]["securityContext"].update(runAsUser=0),
            "resources.limits.cpu must be set": lambda d: first_container(d)["resources"].pop("limits"),
            "hostNetwork is forbidden": lambda d: api(d)["spec"]["template"]["spec"].update(hostNetwork=True),
            "token must not be mounted": lambda d: api(d)["spec"]["template"]["spec"].update(automountServiceAccountToken=True),
            "must be exec": lambda d: first_container(d).update(readinessProbe={"httpGet": {"port": 8080, "path": "/"}}),
            "no workload NetworkPolicy selects": lambda d: d.remove(one(d, "NetworkPolicy", "-api")),
            "exactly one API workload": lambda d: d.append(copy.deepcopy(api(d)) | {"kind": "Deployment"}),
            "LoadBalancer Service not requested": lambda d: one(d, "Service", "-api")["metadata"]["annotations"].pop("neptone/load-balancer"),
            "never be terminated": lambda d: d.append({"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": {"name": "x"}, "spec": {}}),
            "internet egress must exclude": lambda d: one(d, "NetworkPolicy", "-podcast-collector")["spec"]["egress"][1]["to"][0]["ipBlock"].update(**{"except": []}),
            "only the collector, console OIDC": lambda d: one(d, "NetworkPolicy", "-console")["spec"]["egress"][2]["to"][0]["ipBlock"].update(cidr="0.0.0.0/0"),
            "only the collector, console OIDC and PostgreSQL may have ipBlock egress": lambda d: one(d, "NetworkPolicy", "-api")["spec"].update(egress=[{"to": [{"ipBlock": {"cidr": "0.0.0.0/0"}}]}]),
            "must not mount Secrets": lambda d: one(d, "CronJob", "-scan")["spec"]["jobTemplate"]["spec"]["template"]["spec"]["volumes"].append({"name": "s", "secret": {"secretName": "x"}}),
            "mounted with subPath": lambda d: first_container(d)["volumeMounts"][1].update(subPath="cert.pem"),
            "needs a sizeLimit": lambda d: api(d)["spec"]["template"]["spec"]["volumes"].append({"name": "e", "emptyDir": {}}),
            "capabilities must drop ALL": lambda d: first_container(d)["securityContext"]["capabilities"].update(drop=[]),
            "egress rule without destination": lambda d: one(d, "NetworkPolicy", "-console")["spec"]["egress"].append({"ports": [{"port": 443}]}),
            "use maxUnavailable: 0": lambda d: one(d, "PodDisruptionBudget")["spec"].update(minAvailable=1),
        }
        with tempfile.TemporaryDirectory() as tmp:
            for why, fn in cases.items():
                with self.subTest(violation=why):
                    p = Path(tmp) / "m.yaml"
                    p.write_text(yaml.safe_dump_all(mutate(fn)))
                    r = conftest(p)
                    self.assertNotEqual(r.returncode, 0, f"policy accepted: {why}\n{r.stdout}")
                    self.assertIn(why, r.stdout)


class Contract(unittest.TestCase):
    def check_pod(self, owner, tpl):
        spec = tpl["spec"]
        name = owner["metadata"]["name"]
        self.assertIs(spec["automountServiceAccountToken"], False, name)
        self.assertIs(spec["enableServiceLinks"], False, name)
        psc = spec["securityContext"]
        self.assertEqual((psc["runAsUser"], psc["runAsGroup"], psc["fsGroup"]), (65532, 65532, 65532), name)
        self.assertEqual(psc["seccompProfile"], {"type": "RuntimeDefault"})
        self.assertEqual(tpl["metadata"]["annotations"]["sidecar.istio.io/inject"], "false")
        self.assertEqual(len(spec["containers"]), 1, name)
        c = spec["containers"][0]
        self.assertRegex(c["image"], r"@sha256:[0-9a-f]{64}$")
        self.assertTrue(c["command"][0].startswith("/usr/local/bin/neptone-"))
        sc = c["securityContext"]
        self.assertEqual(sc["capabilities"], {"drop": ["ALL"]})
        self.assertTrue(sc["readOnlyRootFilesystem"] and not sc["allowPrivilegeEscalation"] and not sc["privileged"])
        declared = {v["name"] for v in spec["volumes"]}
        used = {m["name"] for m in c.get("volumeMounts", [])}
        self.assertEqual(declared, used, f"{name}: volumes declared but unused or missing")
        return spec, c

    def test_every_pod_is_hardened(self):
        for s in SCENARIOS:
            for owner, tpl in pod_templates(render(s)):
                with self.subTest(scenario=s, workload=owner["metadata"]["name"]):
                    self.check_pod(owner, tpl)

    def test_api_single_writer_listeners_and_probes(self):
        docs = render("compose")
        sts = one(docs, "StatefulSet")
        self.assertEqual(sts["spec"]["replicas"], 1)
        self.assertEqual(sts["spec"]["updateStrategy"], {"type": "RollingUpdate"})
        self.assertEqual(sts["spec"]["podManagementPolicy"], "OrderedReady")
        self.assertFalse(find(docs, "Deployment"), "console is off in compose")
        spec, c = self.check_pod(sts, sts["spec"]["template"])
        self.assertEqual(c["args"], ["serve-admin"])
        self.assertEqual([(p["name"], p["containerPort"]) for p in c["ports"]], [("api", 8443), ("admin", 8446), ("enroll", 8444)])
        for probe, mode in (("startupProbe", "readiness"), ("readinessProbe", "readiness"), ("livenessProbe", "liveness")):
            self.assertEqual(c[probe]["exec"]["command"], ["/usr/local/bin/neptone-api", "probe", mode])
        env = {e["name"]: e.get("value", e.get("valueFrom")) for e in c["env"]}
        self.assertEqual(env["NEPTONE_ADMIN_BIND_PORT"], "8446")
        self.assertEqual(env["NEPTONE_ADMIN_BIND_IP"]["fieldRef"]["fieldPath"], "status.podIP")
        self.assertEqual(env["NEPTONE_CONFIG"], "/etc/neptone/config/config.json")
        m = mounts(c)
        expect_rw = {"/var/lib/neptone/state", "/var/lib/neptone/backup", "/var/run/neptone", "/var/cache/neptone/transcode", "/var/lib/neptone/podcast-store"}
        for path, (_, ro) in m.items():
            self.assertEqual(not ro, path in expect_rw, path)
        for path in ("/media/music-main", "/media/books-main", "/media/mixed", "/media/mixed-music", "/var/lib/neptone/exchange", "/srv/podcasts/staging", "/srv/podcasts/reports", "/etc/neptone/tls"):
            self.assertIn(path, m)
        run = next(v for v in spec["volumes"] if v["name"] == "run")
        self.assertEqual(run["emptyDir"]["medium"], "Memory")
        tls = next(v for v in spec["volumes"] if v["name"] == "tls")["projected"]
        files = {i["path"] for s in tls["sources"] for i in s["secret"]["items"]}
        self.assertEqual(files, {"cert.pem", "key.pem", "server-ca.pem", "listener-ca.pem", "operator-ca.pem", "issuing-ca.pem", "issuing-key.pem"})
        self.assertNotIn("client-ca.pem", files)
        ann = sts["spec"]["template"]["metadata"]["annotations"]
        self.assertIn("checksum/config", ann)
        self.assertFalse([k for k in ann if "tls" in k or "secret" in k], "TLS is hot-reloaded; no checksum")

    def test_postgresql_storage_and_fencing(self):
        for name in ("postgresql", "standby", "postgresql-init", "active-active", "active-active-init"):
            with self.subTest(scenario=name):
                docs = render(name)
                init = name.endswith("-init")
                standby = name == "standby"
                active_active = name == "active-active"
                ha = standby or active_active
                owner = one(docs, "Job" if init else "StatefulSet")
                pod, c = self.check_pod(owner, owner["spec"]["template"])
                volumes = {v["name"]: v for v in pod["volumes"]}
                self.assertIn("emptyDir", volumes["state"])
                self.assertFalse(find(docs, "PersistentVolumeClaim", "-state"))
                self.assertEqual(mounts(c)["/db-certs"], ("db-certs", True))
                db = volumes["db-certs"]["secret"]
                self.assertEqual(db["defaultMode"], 0o440)
                self.assertEqual(db["secretName"], "neptone-db-credentials")
                self.assertEqual({i["path"] for i in db["items"]}, {"ca.crt", "client.crt", "client.key"})
                cfg = config_maps(docs)[("api-config", "init.json" if init else "config.json")]
                self.assertEqual(cfg["storage"]["standby"], standby)
                if active_active:
                    self.assertIs(cfg["storage"]["active_active"], True)
                else:
                    self.assertNotIn("active_active", cfg["storage"])
                self.assertEqual(cfg["storage"]["engine"], "postgresql")
                self.assertNotIn("neptone-db-credentials", str(cfg))
                np = one(docs, "NetworkPolicy", "-init" if init else "-api")["spec"]
                db_rule, dns = np["egress"]
                self.assertEqual(db_rule["ports"], [{"protocol": "TCP", "port": 5432}])
                self.assertEqual(db_rule["to"], [{"ipBlock": {"cidr": ip}} for ip in ("192.0.2.7/32", "2001:db8::7/128")])
                self.assertEqual({p["port"] for p in dns["ports"]}, {53})
                if init:
                    self.assertFalse(find(docs, "StatefulSet"))
                    self.assertNotIn("ingress", np)
                    continue
                sts = owner["spec"]
                self.assertEqual(sts["replicas"], 2 if ha else 1)
                self.assertEqual(sts["podManagementPolicy"], "Parallel" if ha else "OrderedReady")
                self.assertEqual(sts["updateStrategy"]["type"], "OnDelete" if standby else "RollingUpdate")
                self.assertEqual(c["startupProbe"]["exec"]["command"][-1], "liveness" if standby else "readiness")
                self.assertEqual(c["readinessProbe"]["exec"]["command"][-1], "readiness")
                if ha:
                    self.assertIn("emptyDir", volumes["transcode-cache"])
                    self.assertIn("podAntiAffinity", pod["affinity"])
                    self.assertEqual(one(docs, "PodDisruptionBudget")["spec"]["maxUnavailable"], 1 if active_active else 0)
                    self.assertFalse(any(s["spec"].get("publishNotReadyAddresses") for s in find(docs, "Service")))

    def test_active_standby_routing_snapshots(self):
        docs = copy.deepcopy(render("standby"))
        sts = one(docs, "StatefulSet")
        name = sts["metadata"]["name"]
        sts["metadata"].update(uid="sts", generation=3)
        sts["status"] = dict(observedGeneration=3, readyReplicas=1, updateRevision="r3")

        def snapshot(active, standby):
            items = [sts]
            for uid in (active, standby):
                items.append(dict(kind="Pod", metadata=dict(uid=uid, ownerReferences=[dict(uid="sts", controller=True)],
                                  labels={"controller-revision-hash": "r3"}), spec=dict(nodeName="node-" + uid),
                                  status=dict(phase="Running", conditions=[dict(type="Ready", status=str(uid == active))],
                                              containerStatuses=[dict(name="api", started=True, state={"running": {}})])))
            for svc in find(docs, "Service"):
                items.append(svc)
                items.append(dict(kind="EndpointSlice", metadata=dict(labels={"kubernetes.io/service-name": svc["metadata"]["name"]}),
                                  endpoints=[dict(targetRef=dict(uid=active), conditions=dict(ready=True)),
                                             dict(targetRef=dict(uid=standby), conditions=dict(ready=False))]))
            for item in items:
                item["metadata"]["namespace"] = NS
            return dict(items=items)

        before, after = snapshot("a", "b"), snapshot("b", "c")
        self.assertEqual(check_standby.check(after, name, before), ("b", "c"))
        with self.assertRaisesRegex(ValueError, "did not take over"):
            check_standby.check(before, name, before)
        after["items"][2]["status"]["conditions"][0]["status"] = "True"
        with self.assertRaisesRegex(ValueError, "one Ready pod"):
            check_standby.check(after, name)
        after = snapshot("b", "c")
        after["items"][-1]["endpoints"][1]["conditions"]["ready"] = True
        with self.assertRaisesRegex(ValueError, "route exclusively"):
            check_standby.check(after, name)

        sts["spec"] = one(render("active-active"), "StatefulSet")["spec"]
        sts["status"]["readyReplicas"] = 2
        both = snapshot("a", "b")
        both["items"][2]["status"]["conditions"][0]["status"] = "True"
        for item in both["items"]:
            if item["kind"] == "EndpointSlice":
                item["endpoints"][1]["conditions"]["ready"] = True
        self.assertEqual(check_standby.inspect(both, name, active_active=True), ("a", "b"))
        both["items"][-1]["endpoints"].pop()
        with self.assertRaisesRegex(ValueError, "route exclusively"):
            check_standby.inspect(both, name, active_active=True)

        scaled = copy.deepcopy(both)
        scaled["items"][0]["spec"]["replicas"] = 4
        scaled["items"][0]["status"]["readyReplicas"] = 4
        for uid in ("c", "d"):
            pod = copy.deepcopy(scaled["items"][1])
            pod["metadata"]["uid"] = uid
            pod["spec"]["nodeName"] = "node-" + uid
            scaled["items"].append(pod)
        for item in list(scaled["items"]):
            if item["kind"] == "EndpointSlice":
                item["endpoints"] = [dict(targetRef=dict(uid=u), conditions=dict(ready=True)) for u in "ab"]
                extra = copy.deepcopy(item)
                extra["endpoints"] = [dict(targetRef=dict(uid=u), conditions=dict(ready=True)) for u in "cd"]
                scaled["items"].append(extra)
        self.assertEqual(check_standby.inspect(scaled, name, active_active=True), tuple("abcd"))
        scaled["items"][-1]["endpoints"].pop()
        with self.assertRaisesRegex(ValueError, "route exclusively"):
            check_standby.inspect(scaled, name, active_active=True)

    def test_horizontal_scaling(self):
        r = helm_template(SCENARIOS["active-active"], "--set", "api.replicas=4")
        self.assertEqual(r.returncode, 0, r.stderr)
        docs = [d for d in yaml.safe_load_all(r.stdout) if d]
        spec = one(docs, "StatefulSet")["spec"]
        self.assertEqual(spec["template"]["spec"]["containers"][0]["name"], "api")
        self.assertEqual(one(docs, "ConfigMap", "-api-config")["data"],
                         one(render("active-active"), "ConfigMap", "-api-config")["data"])
        self.assertEqual(spec, dict(one(render("active-active"), "StatefulSet")["spec"], replicas=4))
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "scaled.yaml"
            path.write_text(r.stdout)
            result = conftest(path)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_services_are_separate_and_plain_tcp(self):
        docs = render("compose")
        api, enroll = one(docs, "Service", "-api"), one(docs, "Service", "-enroll")
        self.assertEqual(api["spec"]["ports"], [{"name": "api", "protocol": "TCP", "port": 8443, "targetPort": "api"}])
        self.assertEqual(enroll["spec"]["ports"], [{"name": "enroll", "protocol": "TCP", "port": 8444, "targetPort": "enroll"}])
        for svc in (api, enroll):
            self.assertEqual(svc["spec"]["type"], "ClusterIP")
            self.assertNotIn("externalTrafficPolicy", svc["spec"])
        self.assertEqual(one(docs, "Service", "-headless")["spec"]["clusterIP"], "None")
        full = render("full")
        for suffix in ("-api", "-enroll"):
            svc = one(full, "Service", suffix)
            self.assertEqual(svc["spec"]["type"], "LoadBalancer")
            self.assertEqual(svc["spec"]["externalTrafficPolicy"], "Local")
        self.assertFalse(find(render("enrollment-off"), "Service", "-enroll"))
        self.assertEqual(one(full, "Service", "-admin")["spec"]["ports"][0]["nodePort"], 30446)
        private = render("console-on")
        for suffix in ("-admin", "-console"):
            self.assertEqual(one(private, "Service", suffix)["spec"]["type"], "ClusterIP")
        self.assertEqual(one(private, "Service", "-admin")["spec"]["ports"][0]["targetPort"], "admin")
        self.assertFalse(find(private, "TLSRoute"))
        rules = one(private, "NetworkPolicy", "-api")["spec"]["ingress"]
        admin = next(r for r in rules if r["ports"][0]["port"] == 8446)
        self.assertEqual(len(admin["from"]), 1)
        self.assertEqual(admin["from"][0]["podSelector"]["matchLabels"]["app.kubernetes.io/component"], "console")

    def test_network_policies(self):
        docs = render("full")
        nps = {d["metadata"]["name"].removeprefix(f"{RELEASE}-neptone-"): d["spec"] for d in find(docs, "NetworkPolicy")}
        self.assertEqual(set(nps), {"default-deny", "api", "console", "scan", "podcast-indexer", "podcast-collector"})
        self.assertEqual(nps["default-deny"], {"podSelector": {}, "policyTypes": ["Ingress", "Egress"]})
        for isolated in ("scan", "podcast-indexer"):
            self.assertNotIn("ingress", nps[isolated])
            self.assertNotIn("egress", nps[isolated])
        api = nps["api"]
        self.assertNotIn("egress", api, "the API needs no egress")
        self.assertEqual([r["ports"] for r in api["ingress"]], [[{"protocol": "TCP", "port": 8443}], [{"protocol": "TCP", "port": 8446}], [{"protocol": "TCP", "port": 8444}]])
        console_peer = {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "neptone", "app.kubernetes.io/instance": RELEASE, "app.kubernetes.io/component": "console"}}}
        self.assertNotIn(console_peer, api["ingress"][0]["from"])
        self.assertEqual(api["ingress"][1]["from"], [{"ipBlock": {"cidr": "198.51.100.42/32"}}, console_peer])
        self.assertNotIn(console_peer, api["ingress"][2]["from"], "console never needs enrollment")
        con = nps["console"]
        self.assertEqual(con["egress"][0]["ports"], [{"protocol": "TCP", "port": 8446}])
        self.assertEqual(con["egress"][2], {"to": [{"ipBlock": {"cidr": "203.0.113.7/32"}}], "ports": [{"protocol": "TCP", "port": 443}]})
        self.assertEqual(con["egress"][0]["to"][0]["podSelector"]["matchLabels"]["app.kubernetes.io/component"], "api")
        self.assertEqual({p["port"] for p in con["egress"][1]["ports"]}, {53})
        col = nps["podcast-collector"]
        self.assertNotIn("ingress", col)
        internet = col["egress"][1]
        self.assertEqual([p["port"] for p in internet["ports"]], [443, 8443])
        v4 = internet["to"][0]["ipBlock"]
        self.assertEqual(v4["cidr"], "0.0.0.0/0")
        for blocked in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "100.64.0.0/10", "127.0.0.0/8"):
            self.assertIn(blocked, v4["except"])
        self.assertIn("fc00::/7", internet["to"][1]["ipBlock"]["except"])
        online = {d["metadata"]["name"]: d["spec"] for d in find(render("podcasts-online"), "NetworkPolicy")}
        col = online[f"{RELEASE}-neptone-podcast-collector"]
        self.assertEqual(len(col["egress"][1]["to"]), 1, "ipv6 disabled")
        self.assertIn("100.100.0.0/16", col["egress"][1]["to"][0]["ipBlock"]["except"])
        self.assertEqual(col["egress"][2], {"to": [{"ipBlock": {"cidr": "10.20.30.40/32"}}], "ports": [{"protocol": "TCP", "port": 443}]})
        api_min = one(render("minimal"), "NetworkPolicy", "-api")["spec"]
        self.assertEqual(len(api_min["ingress"]), 1, "enrollment off: only the main port")

    def test_jobs_are_offline_and_colocated(self):
        docs = render("compose")
        scan = one(docs, "CronJob", "-scan")
        self.assertEqual(scan["spec"]["concurrencyPolicy"], "Forbid")
        spec = scan["spec"]["jobTemplate"]["spec"]["template"]["spec"]
        self.assertEqual(spec["restartPolicy"], "Never")
        self.assertEqual(spec["affinity"]["podAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"][0]["topologyKey"], "kubernetes.io/hostname")
        c = spec["containers"][0]
        self.assertNotIn("ports", c)
        m = mounts(c)
        self.assertEqual(m["/var/lib/neptone/exchange"], ("exchange", False))
        self.assertTrue(all(ro for p, (_, ro) in m.items() if p.startswith("/media/")))
        pidx = one(docs, "CronJob", "-pindex")["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]
        self.assertEqual(pidx["args"], ["-staging", "/srv/podcasts/staging", "-reports", "/srv/podcasts/reports", "-ffprobe", "/usr/bin/ffprobe"])
        self.assertFalse(find(docs, "CronJob", "-pcollect"))
        self.assertEqual(len(one(render("existing-claims"), "CronJob", "-scan")["spec"]["jobTemplate"]["spec"]["template"]["spec"].get("affinity", {})), 0)
        for s in SCENARIOS:
            for cj in find(render(s), "CronJob"):
                self.assertLessEqual(len(cj["metadata"]["name"]), 52)

    def test_collector_mounts(self):
        docs = render("podcasts-online")
        spec = one(docs, "CronJob", "-pcollect")["spec"]["jobTemplate"]["spec"]["template"]["spec"]
        c = spec["containers"][0]
        self.assertEqual(c["args"], ["-registry", "/config/podcast-origins.json", "-staging", "/staging", "-state", "/collector-state", "-requests", "/requests"])
        self.assertEqual(mounts(c), {
            "/config": ("registry", True), "/staging": ("podcast-staging", False), "/collector-state": ("collector-state", False),
            "/requests": ("podcast-requests", True), "/tmp": ("tmp", False), "/credentials/edge": ("origin-edge", True)})
        pidx = one(docs, "CronJob", "-pindex")["spec"]["jobTemplate"]["spec"]["template"]["spec"]["containers"][0]
        self.assertEqual(pidx["args"][-2:], ["-requests", "/srv/podcasts/requests"])
        api = one(docs, "StatefulSet")["spec"]["template"]["spec"]["containers"][0]
        self.assertEqual(mounts(api)["/srv/podcasts/requests"], ("podcast-requests", False))

    def test_console(self):
        docs = render("console-on")
        d = one(docs, "Deployment")
        self.assertEqual((d["spec"]["replicas"], d["spec"]["strategy"]["type"]), (1, "Recreate"))
        spec, c = self.check_pod(d, d["spec"]["template"])
        env = {e["name"]: e["value"] for e in c["env"]}
        self.assertEqual(env["NEPTONE_CONSOLE_API"], f"{RELEASE}-neptone-admin.{NS}.svc:8446")
        self.assertEqual(env["NEPTONE_CONSOLE_API_NAME"], "neptone.example.net")
        self.assertEqual(env["NEPTONE_CONSOLE_ORIGIN"], "https://console.example.net,https://console.example.net:8445")
        self.assertEqual(env["NEPTONE_CONSOLE_LISTEN"], ":8445")
        self.assertEqual(c["readinessProbe"]["exec"]["command"], ["/usr/local/bin/neptone-console", "probe"])
        tls = next(v for v in spec["volumes"] if v["name"] == "tls")["projected"]
        files = {i["path"] for s in tls["sources"] for i in s["secret"]["items"]}
        self.assertEqual(files, {"web-cert.pem", "web-key.pem", "web-ca.pem", "api-cert.pem", "api-key.pem", "operator-ca.pem", "server-ca.pem"})
        secret = next(v for v in spec["volumes"] if v["name"] == "secret")["secret"]
        self.assertEqual(secret["defaultMode"], 0o440, "not world-readable")
        full_env = {e["name"]: e["value"] for e in one(render("full"), "Deployment")["spec"]["template"]["spec"]["containers"][0]["env"]}
        self.assertNotIn("NEPTONE_CONSOLE_SECRET", full_env)
        self.assertTrue(full_env["NEPTONE_CONSOLE_OIDC_CONFIG"].endswith("/oidc.json"))
        self.assertTrue(full_env["SSL_CERT_FILE"].endswith("/ca.pem"))
        self.assertNotIn("bootstrap-secret", str(one(render("full"), "Deployment")))
        self.assertEqual(full_env["NEPTONE_CONSOLE_ORIGIN"], "https://console.example.net")
        for s in ("minimal", "compose", "console-off"):
            self.assertFalse(find(render(s), "Deployment"), f"console must be off by default ({s})")

    def test_persistence_flavours(self):
        def claims(s):
            return {d["metadata"]["name"].removeprefix(f"{RELEASE}-neptone-"): d for d in find(render(s), "PersistentVolumeClaim")}
        self.assertEqual(set(claims("minimal")), {"state", "backups", "exchange"})
        self.assertEqual(set(claims("compose")), {"state", "backups", "exchange", "transcode-cache", "podcast-staging", "podcast-reports", "podcast-store"})
        self.assertEqual(set(claims("podcasts-offline")), {"state", "backups", "podcast-staging", "podcast-reports", "podcast-store"})
        self.assertEqual(set(claims("podcasts-online")) - set(claims("minimal")), {"podcast-staging", "podcast-reports", "podcast-store", "podcast-requests", "collector-state"})
        self.assertEqual(claims("existing-claims"), {})
        for pvc in claims("compose").values():
            self.assertEqual(pvc["metadata"]["annotations"]["helm.sh/resource-policy"], "keep")
        self.assertEqual(claims("minimal")["state"]["spec"]["accessModes"], ["ReadWriteOncePod"])
        sc = claims("storage-classes")
        self.assertEqual(sc["state"]["spec"]["storageClassName"], "ceph-rwop")
        self.assertEqual(sc["state"]["metadata"]["annotations"]["backup.example.net/policy"], "daily")
        self.assertEqual(sc["backups"]["spec"]["storageClassName"], "")
        self.assertEqual(sc["transcode-cache"]["spec"]["resources"]["requests"]["storage"], "200Gi")
        self.assertNotIn("storageClassName", claims("minimal")["state"]["spec"])
        music = one(render("music-only"), "StatefulSet")["spec"]["template"]["spec"]["volumes"]
        self.assertEqual(next(v for v in music if v["name"] == "transcode-cache")["emptyDir"], {"sizeLimit": "4Gi"})
        self.assertEqual(next(v for v in music if v["name"] == "lib-0")["nfs"], {"server": "nas.example.net", "path": "/export/music", "readOnly": True})
        host = one(render("hostpath"), "StatefulSet")["spec"]["template"]["spec"]["volumes"]
        self.assertEqual(next(v for v in host if v["name"] == "lib-1-music")["hostPath"], {"path": "/srv/media/family-music", "type": "Directory"})
        compose = one(render("compose"), "StatefulSet")["spec"]["template"]["spec"]
        sub = {m["mountPath"]: m.get("subPath") for m in compose["containers"][0]["volumeMounts"]}
        self.assertEqual(sub["/media/mixed-music"], "mixed-music")

    def test_bootstrap_phase(self):
        docs = render("bootstrap")
        self.assertEqual({d["kind"] for d in docs}, {"ConfigMap", "Job", "NetworkPolicy", "PersistentVolumeClaim", "ServiceAccount"})
        job = one(docs, "Job")
        self.assertEqual(job["spec"]["backoffLimit"], 0)
        spec, c = self.check_pod(job, job["spec"]["template"])
        self.assertEqual(c["args"], ["init"])
        self.assertNotIn("ports", c)
        self.assertFalse([v for v in spec["volumes"] if v["name"] == "tls"], "init never sees the TLS key")
        boot = next(v for v in spec["volumes"] if v["name"] == "bootstrap")["secret"]
        self.assertEqual(boot["items"], [{"key": "bootstrap.json", "path": "bootstrap.json"}])
        cfg = next(v for v in spec["volumes"] if v["name"] == "config")["configMap"]
        self.assertEqual(cfg["items"], [{"key": "init.json", "path": "config.json"}])
        # The same claims as the serving phase, so state carries over.
        serving = {d["metadata"]["name"] for d in find(render("compose"), "PersistentVolumeClaim")}
        self.assertLessEqual({d["metadata"]["name"] for d in find(docs, "PersistentVolumeClaim")}, serving)
        self.assertNotIn("neptone-bootstrap", (OUT / "compose.yaml").read_text())

    def test_tlsroutes_are_passthrough_only(self):
        docs = render("full")
        routes = find(docs, "TLSRoute")
        self.assertEqual({r["metadata"]["name"].removeprefix(f"{RELEASE}-neptone-") for r in routes}, {"api", "enroll", "console"})
        by = {r["metadata"]["name"].removeprefix(f"{RELEASE}-neptone-"): r["spec"] for r in routes}
        self.assertEqual(by["api"]["hostnames"], ["neptone.example.net"])
        self.assertEqual(by["enroll"]["rules"][0]["backendRefs"], [{"name": f"{RELEASE}-neptone-enroll", "port": 8444}])
        self.assertEqual(by["console"]["hostnames"], ["console.example.net"])
        self.assertFalse([d for d in docs if d["kind"] in ("Ingress", "HTTPRoute")])

    def test_long_release_names(self):
        r = helm_template(SCENARIOS["full"], release="a" * 53)
        self.assertEqual(r.returncode, 0, r.stderr)
        for d in yaml.safe_load_all(r.stdout):
            if d:
                self.assertLessEqual(len(d["metadata"]["name"]), 52 if d["kind"] == "CronJob" else 63, d["metadata"]["name"])


class Golden(unittest.TestCase):
    def test_compose_configs_match_compose_files(self):
        cfg = config_maps(render("compose"))
        api = json.loads((COMPOSE / "api.json").read_text())
        # The one deliberate difference: compose binds 0.0.0.0, the chart all
        # addresses (dual-stack clusters).
        self.assertEqual(api.pop("listen"), "0.0.0.0:8443")
        rendered = cfg[("api-config", "config.json")]
        self.assertEqual(rendered.pop("listen"), ":8443")
        self.assertEqual(rendered, api)
        self.assertEqual(cfg[("scan-config", "config.json")], json.loads((COMPOSE / "indexer.json").read_text()))
        init = json.loads((COMPOSE / "init.json").read_text())
        init.pop("listen")
        rendered = config_maps(render("bootstrap"))[("api-config", "init.json")]
        rendered.pop("listen")
        self.assertEqual(rendered, init)

    def test_rendered_configs_match_snapshots(self):
        update = os.environ.get("UPDATE_GOLDEN") == "1"
        seen = set()
        for s in SCENARIOS:
            for (cm, key), data in config_maps(render(s)).items():
                path = GOLDEN / s / f"{cm}.{key}"
                seen.add(path)
                text = json.dumps(data, indent=2, sort_keys=True) + "\n"
                if update:
                    path.parent.mkdir(parents=True, exist_ok=True)
                    path.write_text(text)
                    continue
                with self.subTest(snapshot=str(path.relative_to(HERE))):
                    self.assertTrue(path.exists(), "missing snapshot; run UPDATE_GOLDEN=1 make chart-test")
                    self.assertEqual(text, path.read_text())
        stale = set(GOLDEN.rglob("*.json")) - seen
        if update:
            for p in stale:
                p.unlink()
        else:
            self.assertFalse(stale, f"stale snapshots: {sorted(map(str, stale))}")


@unittest.skipIf(shutil.which("go") is None and not os.environ.get("NEPTONE_CHART_REQUIRE_BINARIES"), "go not installed; binary config validation skipped")
class Binaries(unittest.TestCase):
    """The real binaries validate what the chart renders.

    There is no dedicated check/validate subcommand. Every neptone-api
    subcommand loads and fully validates NEPTONE_CONFIG first (it exits with
    "could not load validated config" otherwise), so `probe liveness` against
    a config with no running server tells the two apart: a valid config fails
    later with "probe marker unavailable or stale". neptone-indexer exits 2
    for configuration errors and 1 for scan failures. neptone-console checks
    its timeouts and origins before it touches certificates.
    """

    @classmethod
    def setUpClass(cls):
        cls.bin = OUT / "bin"
        cls.bin.mkdir(parents=True, exist_ok=True)
        env = dict(os.environ, CGO_ENABLED="0", GOFLAGS="-buildvcs=false")
        subprocess.run(["go", "build", "-trimpath", "-o", str(cls.bin) + "/", "./audio/cmd/neptone-api", "./audio/cmd/neptone-indexer", "./audio/cmd/neptone-console"],
                       cwd=REPO, env=env, check=True)
        cls.tmp = Path(tempfile.mkdtemp(prefix="neptone-chart-"))

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def api_reason(self, config):
        p = self.tmp / "api.json"
        p.write_text(json.dumps(config))
        r = subprocess.run([str(self.bin / "neptone-api"), "probe", "liveness"], env={"NEPTONE_CONFIG": str(p), "PATH": "/usr/bin:/bin"},
                           capture_output=True, text=True, cwd=self.tmp, timeout=30)
        self.assertNotEqual(r.returncode, 0)
        return [json.loads(line).get("reason") for line in r.stderr.splitlines() if line.startswith("{")]

    def test_api_accepts_every_rendered_config(self):
        for s in SCENARIOS:
            for (cm, key), cfg in config_maps(render(s)).items():
                if cm != "api-config":
                    continue
                with self.subTest(scenario=s, key=key):
                    self.assertEqual(self.api_reason(cfg), ["probe marker unavailable or stale"])

    def test_admin_command_rejects_missing_or_public_bind(self):
        cfg = config_maps(render("compose"))[("api-config", "config.json")]
        config = self.tmp / "admin.json"
        config.write_text(json.dumps(cfg))
        args = one(render("compose"), "StatefulSet")["spec"]["template"]["spec"]["containers"][0]["args"]
        for settings, expected in [
            ({}, "NEPTONE_ADMIN_BIND_PORT"),
            ({"NEPTONE_ADMIN_BIND_PORT": "8446", "NEPTONE_ADMIN_BIND_IP": "0.0.0.0"}, "NEPTONE_ADMIN_BIND_IP"),
        ]:
            r = subprocess.run([str(self.bin / "neptone-api"), *args],
                               env={"NEPTONE_CONFIG": str(config), **settings}, capture_output=True, text=True, timeout=10)
            self.assertNotEqual(r.returncode, 0)
            self.assertIn(expected, r.stderr)

    def test_api_validation_discriminates(self):
        cfg = config_maps(render("compose"))[("api-config", "config.json")]
        for why, broken in (
            ("unknown key", cfg | {"surprise": 1}),
            ("cache overlaps state", cfg | {"transcode": cfg["transcode"] | {"cache_dir": "/var/lib/neptone/state/cache"}}),
            ("enrollment address", cfg | {"enrollment": cfg["enrollment"] | {"enroll_address": "bad address"}}),
        ):
            with self.subTest(why=why):
                self.assertEqual(self.api_reason(broken), ["could not load validated config"])

    def test_indexer_accepts_every_rendered_config(self):
        for s in SCENARIOS:
            cfg = config_maps(render(s)).get(("scan-config", "config.json"))
            if cfg is None:
                continue
            with self.subTest(scenario=s):
                p = self.tmp / "indexer.json"
                p.write_text(json.dumps(cfg))
                r = subprocess.run([str(self.bin / "neptone-indexer")], env={"NEPTONE_CONFIG": str(p)}, capture_output=True, text=True, cwd=self.tmp, timeout=60)
                self.assertEqual(r.returncode, 1, f"want scan failure (no media here), got config error?\n{r.stderr}")
                self.assertIn("scan failed", r.stderr)
        p = self.tmp / "indexer.json"
        p.write_text(json.dumps({"libraries": {"x": "/media/x"}, "library_kinds": {"x": "video"}, "exchange_dir": "/e"}))
        r = subprocess.run([str(self.bin / "neptone-indexer")], env={"NEPTONE_CONFIG": str(p)}, capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 2, r.stderr)

    def test_console_accepts_rendered_settings(self):
        for s in SCENARIOS:
            for d in find(render(s), "Deployment"):
                c = d["spec"]["template"]["spec"]["containers"][0]
                env = {e["name"]: e["value"] for e in c["env"]}
                # Deployment-specific file locations point at a scratch dir
                # with a valid secret, so serve reaches the certificate step.
                secret = self.tmp / "bootstrap-secret"
                secret.write_bytes(os.urandom(32).hex().encode())
                secret.chmod(0o600)
                env["NEPTONE_CONSOLE_DIR"] = str(self.tmp / "console")
                if "NEPTONE_CONSOLE_SECRET" in env:
                    env["NEPTONE_CONSOLE_SECRET"] = str(secret)
                else:
                    env["NEPTONE_CONSOLE_OIDC_CONFIG"] = str(self.tmp / "missing-oidc.json")
                with self.subTest(scenario=s):
                    r = subprocess.run([str(self.bin / "neptone-console"), "serve"], env=env, capture_output=True, text=True, timeout=30)
                    self.assertNotEqual(r.returncode, 0)
                    self.assertNotIn("timeouts", r.stderr)
                    self.assertNotIn("origin must be", r.stderr)
                    self.assertIn("neptone-console:", r.stderr)
        r = subprocess.run([str(self.bin / "neptone-console"), "serve"], env={"NEPTONE_CONSOLE_IDLE_TIMEOUT": "9h", "NEPTONE_CONSOLE_ABSOLUTE_TIMEOUT": "8h"},
                           capture_output=True, text=True, timeout=30)
        self.assertIn("timeouts", r.stderr)


class Negative(unittest.TestCase):
    def rejects(self, names, args, needle):
        r = helm_template(names, *args)
        self.assertNotEqual(r.returncode, 0, f"rendered although it should fail: {args}")
        self.assertIn(needle, r.stderr, r.stderr[-800:])

    def test_fail_guards(self):
        M, C, F = ["minimal"], ["compose"], ["full"]
        cases = [
            (M, ["--set", "api.replicas=3"], "standalone requires api.replicas=1"),
            (SCENARIOS["standby"], ["--set", "api.replicas=3"], "standby requires api.replicas=2"),
            (M, ["--set", "api.mode=active-active,api.replicas=2"], "requires postgresql.enabled"),
            (SCENARIOS["active-active"], ["--set", "api.replicas=1"], "active-active requires api.replicas >= 2"),
            (SCENARIOS["postgresql"], ["--set", "api.mode=active-active,api.replicas=2"], "requires ReadWriteMany"),
            (SCENARIOS["active-active"], ["--set", "persistence.transcodeCache.type=pvc"], "requires emptyDir"),
            (SCENARIOS["active-active"] + ["hostpath"], [], "requires shared media"),
            (M, ["--set", "api.mode=standby,api.replicas=2"], "requires postgresql.enabled"),
            (M, ["--set", "postgresql.enabled=true"], "requires host, clientSecret and destinations"),
            (SCENARIOS["postgresql"], ["--set", "postgresql.clientSecret=neptone-trust"], "must be its own Secret"),
            (SCENARIOS["postgresql"], ["--set", "api.mode=standby,api.replicas=2"], "requires ReadWriteMany"),
            (SCENARIOS["standby"], ["--set", "persistence.transcodeCache.type=pvc"], "requires emptyDir"),
            (SCENARIOS["standby"], ["--set", "persistence.state.existingClaim=old"], "per-pod scratch"),
            (SCENARIOS["standby"], ["--set", "api.affinity.extra=value"], "mandatory api.affinity"),
            (SCENARIOS["standby"] + ["hostpath"], [], "requires shared media"),
            (C, ["--set", "admin.service.port=8444"], "admin.service.port must differ"),
            (M, ["--set", "admin.service.type=LoadBalancer"], "private requires ClusterIP"),
            (M, ["--set", "admin.allowedSources[0].cidr=0.0.0.0/0"], "private allows only"),
            (M, ["--set", "console.service.type=NodePort"], "private requires ClusterIP"),
            (F, ["--set", "console.profile=private"], "private requires ClusterIP"),
            (F, ["--set", "console.oidcSecret="], "public requires console.oidcSecret"),
            (F, ["--set", "console.bootstrapSecret=test"], "no bootstrapSecret"),
            (F, ["--set-json", "console.oidcDestinations=[]"], "needs oidcDestinations"),
            (F, ["--set-json", "admin.allowedSources=[]"], "explicit allowedSources"),
            (F, ["--set", "admin.allowedSources[0].cidr=::/0"], "cannot allow the entire internet"),
            (M, ["--set", "serverName="], "serverName is required"),
            (M, ["--set", "images.api.digest="], "images.api.digest is required"),
            (M, ["--set", "images.api.digest=", "--set", "images.api.tag=v1"], "images.api.digest is required"),
            (M, ["--set", "tls.serverSecret="], "tls.serverSecret is required"),
            (C, ["--set", "api.enrollment.enrollAddress="], "needs api.enrollment.enrollAddress"),
            (C, ["--set", "tls.issuingSecret="], "needs tls.issuingSecret"),
            (C, ["--set", "api.enrollment.port=8443"], "must differ from api.port"),
            (M, ["--set", "console.enabled=true", "--set", "console.name=c.example.net", "--set", "console.tls.webSecret=w", "--set", "console.tls.apiClientSecret=a"], "needs console.bootstrapSecret"),
            (M, ["--set", "console.enabled=true"], "needs console.name"),
            (M, ["-f", str(VALUES / "console-on.yaml"), "--set", "console.bootstrapSecret=neptone-trust"], "console.bootstrapSecret must be its own Secret"),
            (M, ["-f", str(VALUES / "console-on.yaml"), "--set", "console.idleTimeout=9h", "--set", "console.absoluteTimeout=8h"], "console timeouts"),
            (M, ["--set", "transcode.enabled=true", "--set", "transcode.cacheMaxBytes=1000"], "outside 1 MiB..1 PiB"),
            (M, ["--set", "transcode.enabled=true", "--set", "persistence.transcodeCache.size=1Gi", "--set", "transcode.cacheMaxBytes=1073741824"], "must leave 10%"),
            (C, ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}}},{"id":"b","root":{"mountPath":"/media/a/b","hostPath":{"path":"/b"}}}]'], "overlap"),
            (C, ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}}},{"id":"a","root":{"mountPath":"/media/b","hostPath":{"path":"/b"}}}]'], "duplicate id"),
            (C, ["--set-json", 'libraries=[{"id":"a","kind":"music","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}},"musicRoot":{"mountPath":"/media/b","hostPath":{"path":"/b"}}}]'], "cannot add a musicRoot"),
            (C, ["--set-json", 'libraries=[{"id":"podcasts","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}}}]'], "already a library id"),
            (M, ["--set-json", "libraries=[]"], "configure at least one library"),
            (C, ["--set-json", 'podcasts.sources=[{"id":"s","library":"nope","title":"S"}]'], "is not a configured library"),
            (C, ["--set-json", 'podcasts.sources=[{"id":"s","library":"podcasts","title":"   "}]'], "title is blank"),
            (C, ["--set-json", 'podcasts.sources=[{"id":"s","library":"books-main","title":"S"}]'], "has no source"),
            (C, ["--set-json", "podcasts.sources=[]"], "at least one podcasts.sources"),
            (M, ["--set", "podcasts.collector.enabled=true"], "requires podcasts.enabled"),
            (C, ["--set", "podcasts.collector.enabled=true"], "needs podcasts.collector.registrySecret"),
            (C, ["--set", "podcasts.collector.enabled=true", "--set", "podcasts.collector.registrySecret=neptone-server-tls"], "must not be an API TLS Secret"),
            (C, ["--set", "persistence.backups.existingClaim=shared", "--set", "persistence.state.existingClaim=shared"], "another volume already uses"),
            (C, ["--set", "persistence.transcodeCache.existingClaim=nt-neptone-state"], "another volume already uses"),
            (M, ["--set-json", 'libraries=[{"id":"b","root":{"mountPath":"/media/b","existingClaim":{"claimName":"nt-neptone-state"}}}]'], "media must be on its own"),
            (M, ["--set-json", 'persistence.exchange.accessModes=["ReadWriteOncePod"]'], "ReadWriteOncePod cannot work"),
            (C, ["--set", "bootstrap.enabled=true"], "needs bootstrap.secretName"),
            (C, ["--set", "bootstrap.enabled=true", "--set", "bootstrap.secretName=neptone-issuing"], "must be its own Secret"),
            (F, ["--set", "console.service.type=NodePort", "--set-json", "gateway.api.parentRefs=[]", "--set-json", "gateway.enrollment.parentRefs=[]", "--set-json", "gateway.console.parentRefs=[]"], "gateway.enabled needs parentRefs"),
        ]
        for names, args, needle in cases:
            with self.subTest(args=" ".join(args)[:90]):
                self.rejects(names, args, needle)
        for ns in ("default", "kube-system"):
            r = helm_template(["minimal"], namespace=ns)
            self.assertIn("dedicated namespace", r.stderr)

    def test_schema_rejections(self):
        M = ["minimal"]
        cases = [
            ["--set", "postgresql.destinations[0]=10.0.0.0/8"],
            ["--set", "postgresql.password=forbidden"],
            ["--set", "postgresql.user=_invalid"],
            ["--set", "postgresql.readers=33"],
            ["--set", "postgresql.activeReplicas=1"],
            ["--set", "replicaCount=2"],
            ["--set", "api.replicas=0"],
            ["--set", "api.mode=invalid"],
            ["--set", "postgresql.activeActive=true"],
            ["--set", "images.api.tag=latest"],
            ["--set", "images.api.digest=sha256:abc"],
            ["--set", "images.api.digest=md5:" + "a" * 32],
            ["--set", "serverName=bad_name!"],
            ["--set", "api.port=0"],
            ["--set", "api.backupIntervalSeconds=30"],
            ["--set", "api.enrollment.enrollAddress=no-port"],
            ["--set", "api.enrollment.codeTTLSeconds=5"],
            ["--set", "api.service.type=ExternalName"],
            ["--set", "persistence.state.size=10GB"],
            ["--set", "persistence.state.size=10G"],
            ["--set-json", 'persistence.state.accessModes=["ReadWriteAlways"]'],
            ["--set", "persistence.transcodeCache.type=hostPath"],
            ["--set", "transcode.codec=mp3"],
            ["--set", "transcode.workers=1000"],
            ["--set-json", 'libraries=[{"id":"Bad_ID","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}}}]'],
            ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/srv/a","hostPath":{"path":"/a"}}}]'],
            ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/media/../etc","hostPath":{"path":"/a"}}}]'],
            ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/media/a"}}]'],
            ["--set-json", 'libraries=[{"id":"a","root":{"mountPath":"/media/a","hostPath":{"path":"/a"},"nfs":{"server":"n","path":"/x"}}}]'],
            ["--set-json", 'libraries=[{"id":"a","kind":"video","root":{"mountPath":"/media/a","hostPath":{"path":"/a"}}}]'],
            ["--set-json", 'api.allowedSources=[{"cidr":"10.0.0.0/33"}]'],
            ["--set-json", 'api.allowedSources=[{"cidr":"10.0.0.0/8","namespaceSelector":{"a":"b"}}]'],
            ["--set-json", 'api.allowedSources=[{"namespaceSelector":{}}]'],
            ["--set-json", "api.allowedSources=[{}]"],
            ["--set", "podcasts.maxBytes=1024"],
            ["--set-json", "podcasts.collector.allowPorts=[80]"],
            ["--set-json", 'podcasts.collector.privateDestinations=[{"cidr":"10.0.0.0/8","port":443}]'],
            ["--set", "console.idleTimeout=15 minutes"],
            ["--set", "console.service.type=LoadBalancers"],
            ["--set", "gateway.apiVersion=networking.k8s.io/v1"],
            ["--set", "networkPolicy.dns=null"],
            ["--set", "scan.schedule=daily"],
            ["--set", "persistence.state.existingClaim=Bad Claim"],
        ]
        for args in cases:
            with self.subTest(args=" ".join(args)[:90]):
                self.rejects(M, args, "schema")


if __name__ == "__main__":
    unittest.main()
