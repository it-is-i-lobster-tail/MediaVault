package render

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// x5Result is one helm template run.
type x5Result struct {
	err  string // helm's stderr when it failed
	text string // the rendered YAML
	render
}

const x5Roots = `media.roots=[{"name":"films","existingClaim":"films"}]`

// x5Run renders the chart with the one default root and the given
// settings. A setting is "path=value" (a string), or "json:path=json".
//
// A run that enables the Ingress gets a trusted proxy too, unless it says
// something about server.trustedProxies or server.allowUntrustedProxy
// itself: the chart refuses an Ingress without one (TestP6IngressNeedsTrustedProxies).
func x5Run(t *testing.T, tb *toolbox, rel string, settings ...string) x5Result {
	t.Helper()
	settings = withProxy(settings)
	args := []string{"helm", "template", rel, chartDir, "--namespace", namespace, "--set-json", x5Roots}
	for _, s := range settings {
		if j, ok := strings.CutPrefix(s, "json:"); ok {
			args = append(args, "--set-json", j)
		} else {
			args = append(args, "--set-string", s)
		}
	}
	for i, a := range args {
		args[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	script := strings.Join(args, " ") + ` > /tmp/x5.yaml 2>/tmp/x5.err || { cat /tmp/x5.err >&2; exit 1; }; cat /tmp/x5.yaml; echo '#X5-JSON'; yq -o=json -I=0 'select(. != null)' /tmp/x5.yaml`
	stdout, stderr, err := tb.sh(script)
	if err != nil {
		return x5Result{err: strings.TrimSpace(stderr)}
	}
	text, js, _ := strings.Cut(stdout, "#X5-JSON\n")
	r := x5Result{text: text}
	r.yaml = text
	dec := json.NewDecoder(strings.NewReader(js))
	for dec.More() {
		var o obj
		if err := dec.Decode(&o); err != nil {
			t.Fatalf("decode: %v", err)
		}
		r.objs = append(r.objs, o)
	}
	return r
}

func x5Env(c any) map[string]string {
	m := map[string]string{}
	for _, e := range list(c, "env") {
		m[str(e, "name")] = str(e, "value")
	}
	return m
}

func x5Config(r render, name string) map[string]any {
	cm := r.find("ConfigMap", name)
	return mapOf(cm, "data")
}

func x5PodSpecs(r render) map[string]obj {
	out := map[string]obj{}
	for _, o := range r.objs {
		switch o["kind"] {
		case "Deployment":
			out[str(o, "metadata", "name")] = mapOf(o, "spec", "template")
		case "CronJob":
			out[str(o, "metadata", "name")] = mapOf(o, "spec", "jobTemplate", "spec", "template")
		}
	}
	return out
}

func x5Labels(v any, path ...string) map[string]string {
	out := map[string]string{}
	for k, val := range mapOf(v, path...) {
		out[k], _ = val.(string)
	}
	return out
}

func x5Subset(sel, labels map[string]string) bool {
	for k, v := range sel {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func x5Dup(r render) []string {
	seen := map[string]bool{}
	var d []string
	for _, o := range r.objs {
		k := fmt.Sprint(o["kind"], "/", str(o, "metadata", "namespace"), "/", str(o, "metadata", "name"))
		if seen[k] {
			d = append(d, k)
		}
		seen[k] = true
	}
	return d
}

// x5Scenarios are value sets that together switch on every optional part.
var x5Scenarios = map[string][]string{
	"default": nil,
	"gpu":     {"json:worker.gpu.enabled=true", "json:worker.replicas=3", "json:worker.gpu.count=2", "json:worker.gpu.allowMultipleReplicas=true"},
	"backup":  {"json:backup.enabled=true", "persistence.data.existingClaim=mydata", "backup.claim.existingClaim=mybackup"},
	"secrets": {"server.oidc.issuer=https://id.example.com", "server.oidc.clientID=c", "server.publicURL=https://m.example.com",
		"json:networkPolicy.oidc.cidrs=[\"203.0.113.0/24\"]", "server.oidc.clientSecret.existingSecret=oidc", "server.urlSigningKey.existingSecret=urlkey",
		"server.caBundle.configMap=ca"},
	"pv roots": {`json:media.roots=[{"name":"a","nfs":{"server":"nas","path":"/a"}},{"name":"b","hostPath":{"path":"/b"},"subPath":"x"},{"name":"c","existingClaim":"cc"}]`, "json:media.allowHostPath=true"},
	"ingress":  {"json:ingress.enabled=true", "ingress.host=m.example.com", "ingress.tlsSecret=tls"},
	"everything": {"json:worker.gpu.enabled=true", "json:backup.enabled=true", "json:ingress.enabled=true", "ingress.host=h.example.com",
		"server.oidc.issuer=https://id.example.com", "server.oidc.clientID=c", "server.publicURL=https://m.example.com",
		"json:networkPolicy.oidc.cidrs=[\"203.0.113.0/24\"]", "server.urlSigningKey.existingSecret=k", "server.caBundle.configMap=ca",
		`json:media.roots=[{"name":"a","nfs":{"server":"nas","path":"/a"}},{"name":"films","existingClaim":"f"}]`,
		`json:networkPolicy.extraEgress=[{}]`, `json:networkPolicy.extraIngressFrom=[{}]`},
}

// Every object in a render is unique by kind, namespace and name, and the
// cluster-scoped PersistentVolumes by name.
func TestX5NamesUnique(t *testing.T) {
	tb := newToolbox(t)
	for name, set := range x5Scenarios {
		t.Run(name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", set...)
			if r.err != "" {
				t.Fatal(r.err)
			}
			if d := x5Dup(r.render); len(d) > 0 {
				t.Errorf("duplicate objects: %v", d)
			}
		})
	}
}

// Roots whose names differ must never end up with one claim or PV.
func TestX5RootClaimsDistinct(t *testing.T) {
	tb := newToolbox(t)
	long := strings.Repeat("abcdefghij", 5)
	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"underscore and dash", []string{`json:media.roots=[{"name":"a_b","nfs":{"server":"x","path":"/p"}},{"name":"a-b","nfs":{"server":"x","path":"/q"}}]`}},
		{"long release name", []string{"fullnameOverride=" + long, `json:media.roots=[{"name":"films-uhd-a","nfs":{"server":"x","path":"/p"}},{"name":"films-uhd-b","nfs":{"server":"x","path":"/q"}}]`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", tc.set...)
			if r.err != "" {
				if !strings.Contains(r.err, "media.roots") {
					t.Errorf("refused without naming media.roots: %s", r.err)
				}
				return
			}
			if d := x5Dup(r.render); len(d) > 0 {
				t.Errorf("two roots rendered as the same objects: %v", d)
			}
			claims := map[string]string{}
			for _, o := range r.all("PersistentVolumeClaim") {
				if v := str(o, "spec", "volumeName"); v != "" { // not the data claim
					claims[str(o, "metadata", "name")] = v
				}
			}
			if len(claims) != 2 {
				t.Errorf("%d distinct claims for two roots", len(claims))
			}
		})
	}
}

// A label set by an operator must not displace the labels policies and
// selectors are built on.
func TestX5ReservedLabels(t *testing.T) {
	tb := newToolbox(t)
	for _, tc := range []struct{ name, set string }{
		{"worker pod labels", "worker.podLabels.app\\.kubernetes\\.io/component=server"},
		{"server pod labels", "server.podLabels.app\\.kubernetes\\.io/component=media"},
		{"worker instance", "worker.podLabels.app\\.kubernetes\\.io/instance=other"},
		{"common labels", "commonLabels.app\\.kubernetes\\.io/component=server"},
		{"common name", "commonLabels.app\\.kubernetes\\.io/name=other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", tc.set)
			if r.err != "" {
				return // refused: fine
			}
			for name, pod := range x5PodSpecs(r.render) {
				want := "server"
				switch {
				case strings.HasSuffix(name, "-media"):
					want = "media"
				}
				labels := x5Labels(pod, "metadata", "labels")
				if labels["app.kubernetes.io/component"] != want {
					t.Errorf("%s pod is labelled component=%s, want %s: the NetworkPolicies of the other component now apply to it", name, labels["app.kubernetes.io/component"], want)
				}
			}
			for _, o := range r.all("Deployment") {
				sel := x5Labels(o, "spec", "selector", "matchLabels")
				pod := x5Labels(o, "spec", "template", "metadata", "labels")
				if !x5Subset(sel, pod) {
					t.Errorf("%s: selector %v does not match its pods %v", str(o, "metadata", "name"), sel, pod)
				}
			}
		})
	}
}

// null in a user's values (which Helm uses to delete a default) must not
// turn into text in the manifests.
func TestX5NullValues(t *testing.T) {
	tb := newToolbox(t)
	paths := []string{
		"worker.config.maxConcurrent", "worker.config.maxInteractive", "worker.config.maxHLSJobs", "worker.config.hlsScratchBytes",
		"worker.config.hlsTotalScratchBytes", "worker.config.maxTranscodes", "worker.config.x264Preset", "worker.config.hwaccel",
		"worker.config.maxGPUTranscodes", "worker.config.nvencPreset", "worker.config.ffmpeg", "worker.config.ffprobe",
		"worker.config.maxDownloadEncodes", "worker.config.downloadX265Preset", "worker.config.downloadCRFHigh",
		"worker.config.downloadMaxRateLow", "worker.config.downloadCacheBytes",
		"server.publicURL", "server.serverName", "server.logLevel", "server.logFormat", "server.trustedProxies",
		"server.oidc.issuer", "server.oidc.clientID", "server.oidc.scopes", "server.oidc.redirects", "server.oidc.adminGroup",
		"server.oidc.groupsClaim", "server.oidc.autoProvision", "server.oidc.clientSecret", "server.urlSigningKey", "server.caBundle",
		"worker.scratch.medium", "worker.scratch.sizeLimit", "worker.resources", "server.resources", "worker.gpu", "worker.nodeSelector",
		"server.tolerations", "networkPolicy.extraEgress", "networkPolicy.extraIngressFrom", "networkPolicy.oidc.cidrs", "networkPolicy.smtp",
		"networkPolicy.dns", "networkPolicy.ingressController", "ingress.annotations", "ingress.className", "backup.timeZone",
		"persistence.data.storageClass", "imagePullSecrets", "commonLabels", "server.service.annotations", "server.image.tag", "worker.image.tag",
		"server.podLabels", "server.priorityClassName", "worker.replicas", "worker.port", "server.port", "media.mountBase",
	}
	for _, p := range paths {
		t.Run(p, func(t *testing.T) {
			r := x5Run(t, tb, "cm", "json:"+p+"=null", "json:backup.enabled=true", "json:ingress.enabled=true", "ingress.host=h.example.com")
			if r.err != "" {
				if strings.Contains(r.err, "nil pointer") || strings.Contains(r.err, "<nil>") || strings.Contains(r.err, "interface conversion") {
					t.Errorf("template crash: %.300s", r.err)
				}
				return
			}
			for _, bad := range []string{"<nil>", "<no value>", "%!"} {
				if strings.Contains(r.text, bad) {
					i := strings.Index(r.text, bad)
					t.Errorf("rendered %q: ...%s", bad, strings.ReplaceAll(r.text[max(0, i-80):min(len(r.text), i+40)], "\n", "\\n"))
				}
			}
		})
	}
}

// Ranges the binaries enforce at start-up must be refused at render, not
// by a crash-looping pod.
func TestX5SchemaMatchesBinaryRanges(t *testing.T) {
	tb := newToolbox(t)
	for _, tc := range []struct {
		name string
		set  []string
	}{
		{"max interactive 65", []string{"json:worker.config.maxInteractive=65"}},
		{"max hls jobs 1025", []string{"json:worker.config.maxHLSJobs=1025"}},
		{"max transcodes 65", []string{"json:worker.config.maxTranscodes=65"}},
		{"max gpu transcodes 17", []string{"json:worker.gpu.enabled=true", "json:worker.config.maxGPUTranscodes=17"}},
		{"trusted proxy 0.0.0.0/0", []string{`json:server.trustedProxies=["0.0.0.0/0"]`}},
		{"trusted proxy /4", []string{`json:server.trustedProxies=["10.0.0.0/4"]`}},
		{"trusted proxy name", []string{`json:server.trustedProxies=["ingress"]`}},
		{"log level", []string{"server.logLevel=trace"}},
		{"cidr /33", []string{`json:networkPolicy.oidc.cidrs=["10.0.0.0/33"]`}},
		{"cidr octet 300", []string{`json:networkPolicy.oidc.cidrs=["300.1.1.1/8"]`}},
		{"cidr v6 /129", []string{`json:networkPolicy.smtp.cidrs=["fd00::/129"]`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", tc.set...)
			if r.err == "" {
				t.Fatal("accepted; the binary or the apiserver refuses it later")
			}
		})
	}
}

func x5Expect(q string) (*big.Int, bool) {
	m := regexp.MustCompile(`^(0|[1-9][0-9]*)(Ki|Mi|Gi|Ti|k|M|G|T)?$`).FindStringSubmatch(q)
	if m == nil {
		return nil, false
	}
	mult := map[string]int64{"": 1, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12}[m[2]]
	n, _ := new(big.Int).SetString(m[1], 10)
	return n.Mul(n, big.NewInt(mult)), true
}

func TestX5GOMEMLIMIT(t *testing.T) {
	tb := newToolbox(t)
	for _, q := range []string{"2Gi", "1G", "512Mi", "1500Mi", "1073741824", "1Ti", "3G", "100M", "64Ki", "8Gi", "1500m", "1.5Gi", "0", "9999999999T", "9223372036854775807", "-1", "1e9", "2 Gi", "Gi", "", "1E"} {
		t.Run(q, func(t *testing.T) {
			// An empty server.goMemLimit derives the server's from its limit too.
			r := x5Run(t, tb, "cm", "worker.resources.limits.memory="+q, "server.resources.limits.memory="+q, "server.goMemLimit=")
			exp, valid := x5Expect(q)
			if valid && exp.Sign() > 0 {
				exp.Mul(exp, big.NewInt(9)).Div(exp, big.NewInt(10))
			}
			if r.err != "" {
				if valid && q != "0" && exp.IsInt64() && exp.Sign() > 0 && q != "9999999999T" {
					t.Fatalf("refused a good quantity: %s", r.err)
				}
				if !strings.Contains(r.err, "memory") {
					t.Errorf("refusal does not name the value: %.300s", r.err)
				}
				return
			}
			for _, name := range []string{"cm-mediavault", "cm-mediavault-media"} {
				dep := r.find("Deployment", name)
				c := get(dep, "spec", "template", "spec", "containers", "0")
				got, has := x5Env(c)["GOMEMLIMIT"]
				switch {
				case q == "" || q == "0":
					if has && got == "0" {
						t.Errorf("%s: GOMEMLIMIT=0 would make Go collect continuously", name)
					}
				case !valid:
					t.Errorf("%s accepted %q", name, q)
				case !has:
					t.Errorf("%s: no GOMEMLIMIT", name)
				case got != exp.String():
					t.Errorf("%s: GOMEMLIMIT %s, want %s", name, got, exp)
				}
			}
		})
	}
}

func TestX5ScratchCaps(t *testing.T) {
	tb := newToolbox(t)
	const mi = int64(1 << 20)
	for _, tc := range []struct {
		scratch    string
		cpu        string
		wantTotal  int64 // 0: refused
		wantPerJob int64
		wantConc   string
	}{
		{"20Gi", "4", 17179869184, 4294967296, "2"},
		{"1G", "500m", 800000000, 800000000, "1"},
		{"80Mi", "6500m", 64 * mi, 64 * mi, "3"},
		{"79Mi", "", 0, 0, ""},
		{"6Gi", "2.5", 6442450944 * 8 / 10, 4294967296, "1"},
		{"5Ti", "16", 5 * (1 << 40) / 10 * 8, 4294967296, "8"},
		{"100000000000", "8000m", 80000000000, 4294967296, "4"},
		{"0", "", 0, 0, ""},
		{"9999999Ti", "", 0, 0, ""},
		{"20Gi", "0", 17179869184, 4294967296, "1"},
	} {
		t.Run(tc.scratch+"/"+tc.cpu, func(t *testing.T) {
			set := []string{"worker.scratch.sizeLimit=" + tc.scratch}
			if tc.cpu != "" {
				set = append(set, "worker.resources.limits.cpu="+tc.cpu)
			}
			r := x5Run(t, tb, "cm", set...)
			if tc.wantTotal == 0 {
				if r.err == "" {
					t.Fatal("accepted")
				}
				return
			}
			if r.err != "" {
				t.Fatal(r.err)
			}
			d := x5Config(r.render, "cm-mediavault-media")
			if d["MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES"] != strconv.FormatInt(tc.wantTotal, 10) ||
				d["MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES"] != strconv.FormatInt(tc.wantPerJob, 10) ||
				(tc.wantConc != "" && d["MEDIAVAULT_MEDIA_MAX_CONCURRENT"] != tc.wantConc) {
				t.Errorf("total %v per job %v concurrent %v; want %d %d %s", d["MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES"], d["MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES"], d["MEDIAVAULT_MEDIA_MAX_CONCURRENT"], tc.wantTotal, tc.wantPerJob, tc.wantConc)
			}
		})
	}
	// A scratch in memory counts against the memory limit: a scratch cap
	// far above the limit is an evicted pod.
	r := x5Run(t, tb, "cm", "worker.scratch.medium=Memory", "worker.scratch.sizeLimit=20Gi", "worker.resources.limits.memory=1Gi")
	if r.err == "" {
		t.Log("a 20Gi memory-backed scratch with a 1Gi memory limit is accepted")
	}
}

var x5AllowedVolumes = []string{"name", "configMap", "csi", "downwardAPI", "emptyDir", "ephemeral", "persistentVolumeClaim", "projected", "secret"}

// x5Restricted checks one pod template against the restricted Pod
// Security Standard's rules.
func x5Restricted(t *testing.T, who string, pod obj) {
	t.Helper()
	spec := mapOf(pod, "spec")
	for _, f := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if spec[f] == true {
			t.Errorf("%s: %s", who, f)
		}
	}
	if spec["automountServiceAccountToken"] != false {
		t.Errorf("%s: service account token is mounted", who)
	}
	if mapOf(spec, "securityContext", "seccompProfile")["type"] != "RuntimeDefault" && mapOf(spec, "securityContext", "seccompProfile")["type"] != "Localhost" {
		t.Errorf("%s: pod seccomp %v", who, spec["securityContext"])
	}
	if get(spec, "securityContext", "runAsNonRoot") != true {
		t.Errorf("%s: pod runAsNonRoot", who)
	}
	if u := get(spec, "securityContext", "runAsUser"); u == float64(0) {
		t.Errorf("%s: pod runs as root", who)
	}
	if len(list(spec, "securityContext", "sysctls")) > 0 {
		t.Errorf("%s: sysctls", who)
	}
	for _, v := range list(spec, "volumes") {
		for k := range v.(map[string]any) {
			if !slices.Contains(x5AllowedVolumes, k) {
				t.Errorf("%s: volume type %s is not allowed by restricted", who, k)
			}
		}
	}
	names := map[string]bool{}
	for _, v := range list(spec, "volumes") {
		n := str(v, "name")
		if names[n] {
			t.Errorf("%s: volume name %s twice", who, n)
		}
		names[n] = true
	}
	for _, kind := range []string{"containers", "initContainers"} {
		for _, c := range list(spec, kind) {
			sc := mapOf(c, "securityContext")
			cn := who + "/" + str(c, "name")
			if sc["allowPrivilegeEscalation"] != false {
				t.Errorf("%s: allowPrivilegeEscalation %v", cn, sc["allowPrivilegeEscalation"])
			}
			if sc["privileged"] == true {
				t.Errorf("%s: privileged", cn)
			}
			if sc["runAsNonRoot"] == false || sc["runAsUser"] == float64(0) {
				t.Errorf("%s: root", cn)
			}
			if !slices.Equal(anyStrings(list(sc, "capabilities", "drop")), []string{"ALL"}) || len(list(sc, "capabilities", "add")) > 0 {
				t.Errorf("%s: capabilities %v", cn, sc["capabilities"])
			}
			if sp := mapOf(sc, "seccompProfile"); sp != nil && sp["type"] == "Unconfined" {
				t.Errorf("%s: seccomp unconfined", cn)
			}
			if sc["procMount"] != nil && sc["procMount"] != "Default" {
				t.Errorf("%s: procMount", cn)
			}
			for _, p := range list(c, "ports") {
				if hp := get(p, "hostPort"); hp != nil && hp != float64(0) {
					t.Errorf("%s: hostPort", cn)
				}
			}
			mounts := map[string]bool{}
			for _, m := range list(c, "volumeMounts") {
				if !names[str(m, "name")] {
					t.Errorf("%s: mounts unknown volume %s", cn, str(m, "name"))
				}
				p := str(m, "mountPath")
				if mounts[p] {
					t.Errorf("%s: two mounts at %s", cn, p)
				}
				mounts[p] = true
			}
		}
	}
	for _, v := range list(spec, "volumes") {
		if mapOf(v, "persistentVolumeClaim") == nil {
			continue
		}
	}
}

func anyStrings(l []any) []string {
	var out []string
	for _, v := range l {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func TestX5RestrictedPSSEveryCombination(t *testing.T) {
	tb := newToolbox(t)
	combos := map[string][]string{}
	for k, v := range x5Scenarios {
		combos[k] = v
	}
	combos["gpu+memory scratch"] = []string{"json:worker.gpu.enabled=true", "worker.scratch.medium=Memory", "worker.scratch.sizeLimit=2Gi", "worker.config.hwaccel=none"}
	combos["pull secrets, labels, annotations"] = []string{`json:imagePullSecrets=[{"name":"a"}]`, `json:commonLabels={"x":"y"}`, `json:server.podAnnotations={"a":"b"}`, `json:worker.nodeSelector={"k":"v"}`,
		`json:worker.tolerations=[{"operator":"Exists"}]`, "server.priorityClassName=high", `json:server.affinity={}`}
	combos["digests"] = []string{"server.image.digest=sha256:" + strings.Repeat("a", 64), "worker.image.digest=sha256:" + strings.Repeat("b", 64), "server.image.tag=zzz"}
	combos["network policy off"] = []string{"json:networkPolicy.enabled=false"}
	var roots []string
	for i := range 40 {
		roots = append(roots, fmt.Sprintf(`{"name":"r%d","existingClaim":"c%d"}`, i, i))
	}
	combos["many roots"] = []string{"json:media.roots=[" + strings.Join(roots, ",") + "]", "json:backup.enabled=true"}
	for name, set := range combos {
		t.Run(name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", set...)
			if r.err != "" {
				t.Fatal(r.err)
			}
			pods := x5PodSpecs(r.render)
			if len(pods) < 2 {
				t.Fatalf("%d pod templates", len(pods))
			}
			for n, p := range pods {
				x5Restricted(t, n, p)
			}
			for _, o := range r.objs {
				if o["kind"] == "Deployment" && get(o, "spec", "replicas") == nil {
					t.Errorf("no replicas on %s", str(o, "metadata", "name"))
				}
			}
			// The server stays single-writer.
			srv := r.find("Deployment", "cm-mediavault")
			if get(srv, "spec", "replicas") != float64(1) || str(srv, "spec", "strategy", "type") != "Recreate" {
				t.Errorf("server: replicas %v strategy %v", get(srv, "spec", "replicas"), str(srv, "spec", "strategy", "type"))
			}
		})
	}
}

// A policy applies to a pod when its podSelector matches the pod's labels.
func x5Policies(r render, labels map[string]string) []obj {
	var out []obj
	for _, np := range r.all("NetworkPolicy") {
		sel := x5Labels(np, "spec", "podSelector", "matchLabels")
		if x5Subset(sel, labels) {
			out = append(out, np)
		}
	}
	return out
}

func TestX5WorkerStaysIsolated(t *testing.T) {
	tb := newToolbox(t)
	extra := map[string][]string{
		"open egress":      {`json:networkPolicy.extraEgress=[{}]`, `json:networkPolicy.extraIngressFrom=[{}]`},
		"anywhere":         {`json:networkPolicy.extraEgress=[{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}]}]`, `json:networkPolicy.extraIngressFrom=[{"ipBlock":{"cidr":"0.0.0.0/0"}}]`},
		"all selectors":    {`json:networkPolicy.extraEgress=[{"to":[{"podSelector":{}}]}]`, `json:networkPolicy.extraIngressFrom=[{"podSelector":{}}]`, `json:networkPolicy.ingressController={"podSelector":{}}`},
		"empty controller": {`json:networkPolicy.ingressController={}`},
		"dns everywhere":   {`json:networkPolicy.dns={"namespaceSelector":{},"podSelector":{},"port":53}`},
		"gpu":              {"json:worker.gpu.enabled=true"},
		"worker labels":    {`json:worker.podLabels={"role":"x"}`, `json:commonLabels={"a":"b"}`},
	}
	for name, set := range extra {
		t.Run(name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", set...)
			if r.err != "" {
				return
			}
			pods := x5PodSpecs(r.render)
			wl := x5Labels(pods["cm-mediavault-media"], "metadata", "labels")
			sl := x5Labels(pods["cm-mediavault"], "metadata", "labels")
			pols := x5Policies(r.render, wl)
			if len(pols) < 2 {
				t.Fatalf("%d policies select the worker", len(pols))
			}
			for _, np := range pols {
				for _, rule := range list(np, "spec", "egress") {
					t.Errorf("policy %s grants the worker egress: %v", str(np, "metadata", "name"), rule)
				}
				types := anyStrings(list(np, "spec", "policyTypes"))
				if !slices.Contains(types, "Egress") || !slices.Contains(types, "Ingress") {
					t.Errorf("policy %s types %v", str(np, "metadata", "name"), types)
				}
				for _, rule := range list(np, "spec", "ingress") {
					froms := list(rule, "from")
					if len(froms) == 0 {
						t.Errorf("policy %s lets everyone reach the worker: %v", str(np, "metadata", "name"), rule)
					}
					for _, f := range froms {
						sel := x5Labels(f, "podSelector", "matchLabels")
						if mapOf(f, "ipBlock") != nil || mapOf(f, "namespaceSelector") != nil || len(sel) == 0 || !x5Subset(sel, sl) || x5Subset(sel, wl) {
							t.Errorf("policy %s lets %v reach the worker", str(np, "metadata", "name"), f)
						}
					}
				}
			}
			// The backup job has no network either.
			if r.find("CronJob", "cm-mediavault-backup") != nil {
				bl := x5Labels(mapOf(r.find("CronJob", "cm-mediavault-backup"), "spec", "jobTemplate", "spec", "template"), "metadata", "labels")
				for _, np := range x5Policies(r.render, bl) {
					if len(list(np, "spec", "egress")) > 0 || len(list(np, "spec", "ingress")) > 0 {
						t.Errorf("backup job is allowed traffic by %s", str(np, "metadata", "name"))
					}
				}
			}
		})
	}
}

func TestX5SelectorsConsistent(t *testing.T) {
	tb := newToolbox(t)
	for _, vars := range []struct {
		rel  string
		set  []string
		full string
	}{
		{"cm", x5Scenarios["everything"], "cm-mediavault"},
		{"media-server", []string{"json:backup.enabled=true"}, "media-server-mediavault"},
		{"x", []string{"nameOverride=foo", "json:backup.enabled=true"}, "x-foo"},
		{"cm", []string{"fullnameOverride=custom", "json:backup.enabled=true", "json:ingress.enabled=true", "ingress.host=a.b"}, "custom"},
		{"a-very-long-release-name-for-testing-truncation", []string{"json:backup.enabled=true", "json:ingress.enabled=true", "ingress.host=a.b"}, ""},
	} {
		t.Run(vars.rel+"/"+strings.Join(vars.set[:min(1, len(vars.set))], ""), func(t *testing.T) {
			r := x5Run(t, tb, vars.rel, vars.set...)
			if r.err != "" {
				t.Fatal(r.err)
			}
			var serverPod, workerPod, backupPod obj
			for n, p := range x5PodSpecs(r.render) {
				switch {
				case strings.HasSuffix(n, "-backup"):
					backupPod = p
				case strings.HasSuffix(n, "-media"):
					workerPod = p
				default:
					serverPod = p
				}
			}
			sl, wl := x5Labels(serverPod, "metadata", "labels"), x5Labels(workerPod, "metadata", "labels")
			for _, o := range r.all("Deployment") {
				if !x5Subset(x5Labels(o, "spec", "selector", "matchLabels"), x5Labels(o, "spec", "template", "metadata", "labels")) {
					t.Errorf("deployment %s selector does not match its pods", str(o, "metadata", "name"))
				}
			}
			ports := func(pod obj) map[string]bool {
				m := map[string]bool{}
				for _, c := range list(pod, "spec", "containers") {
					for _, p := range list(c, "ports") {
						m[str(p, "name")] = true
					}
				}
				return m
			}
			for _, s := range r.all("Service") {
				sel := x5Labels(s, "spec", "selector")
				var pod obj
				var pl map[string]string
				switch {
				case x5Subset(sel, sl) && !x5Subset(sel, wl):
					pod, pl = serverPod, sl
				case x5Subset(sel, wl) && !x5Subset(sel, sl):
					pod, pl = workerPod, wl
				default:
					t.Errorf("service %s selector %v is ambiguous or matches nothing", str(s, "metadata", "name"), sel)
					continue
				}
				_ = pl
				for _, p := range list(s, "spec", "ports") {
					if tp, ok := get(p, "targetPort").(string); ok && !ports(pod)[tp] {
						t.Errorf("service %s targets port %s the pod does not have", str(s, "metadata", "name"), tp)
					}
				}
			}
			for _, np := range r.all("NetworkPolicy") {
				for _, rule := range list(np, "spec", "egress") {
					for _, to := range list(rule, "to") {
						if sel := x5Labels(to, "podSelector", "matchLabels"); len(sel) > 0 && mapOf(to, "namespaceSelector") == nil && !x5Subset(sel, wl) {
							t.Errorf("egress peer %v of %s does not select the worker", sel, str(np, "metadata", "name"))
						}
					}
				}
				for _, rule := range list(np, "spec", "ingress") {
					for _, p := range list(rule, "ports") {
						if pn, ok := get(p, "port").(string); ok && !ports(workerPod)[pn] && !ports(serverPod)[pn] {
							t.Errorf("policy %s names port %s no pod has", str(np, "metadata", "name"), pn)
						}
					}
				}
			}
			if backupPod != nil {
				terms := list(backupPod, "spec", "affinity", "podAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
				if len(terms) != 1 {
					t.Fatalf("backup affinity terms: %d", len(terms))
				}
				sel := x5Labels(terms[0], "labelSelector", "matchLabels")
				if !x5Subset(sel, sl) || x5Subset(sel, wl) {
					t.Errorf("backup affinity %v does not pick the server pod alone", sel)
				}
			}
			for _, ing := range r.all("Ingress") {
				svc := str(ing, "spec", "rules", "0", "http", "paths", "0", "backend", "service", "name")
				if r.find("Service", svc) == nil {
					t.Errorf("ingress backend %s does not exist", svc)
				}
			}
			// Names stay within what Kubernetes accepts.
			for _, o := range r.objs {
				if n := str(o, "metadata", "name"); len(n) > 253 || (o["kind"] != "PersistentVolume" && len(n) > 63 && o["kind"] != "CronJob") {
					t.Errorf("%s name %q is %d long", o["kind"], n, len(n))
				}
				if o["kind"] == "CronJob" && len(str(o, "metadata", "name")) > 52 {
					t.Errorf("cronjob name %q is longer than 52", str(o, "metadata", "name"))
				}
			}
		})
	}
}

func TestX5NoSecretMaterial(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", x5Scenarios["everything"]...)
	if r.err != "" {
		t.Fatal(r.err)
	}
	if len(r.all("Secret")) > 0 {
		t.Error("the chart renders a Secret")
	}
	secretish := regexp.MustCompile(`(?i)(SECRET|PASSWORD|TOKEN|KEY|CREDENTIAL)`)
	for _, o := range r.all("ConfigMap") {
		for k, v := range mapOf(o, "data") {
			s, _ := v.(string)
			if secretish.MatchString(k) && !strings.HasSuffix(k, "_FILE") && s != "" {
				t.Errorf("configmap %s: %s=%q", str(o, "metadata", "name"), k, s)
			}
			if strings.HasSuffix(k, "_FILE") && s != "" && !strings.HasPrefix(s, "/run/secrets/") {
				t.Errorf("%s is %q, not a mounted secret file", k, s)
			}
			if strings.Contains(s, "@") && strings.Contains(s, "://") {
				t.Errorf("%s holds credentials-looking URL %q", k, s)
			}
		}
	}
	for n, pod := range x5PodSpecs(r.render) {
		for _, c := range list(pod, "spec", "containers") {
			for _, e := range list(c, "env") {
				if mapOf(e, "valueFrom") != nil {
					t.Errorf("%s: env %s from a reference", n, str(e, "name"))
				}
				if secretish.MatchString(str(e, "name")) && !strings.HasSuffix(str(e, "name"), "_FILE") && !strings.HasPrefix(str(e, "name"), "NVIDIA") {
					t.Errorf("%s: env %s=%s", n, str(e, "name"), str(e, "value"))
				}
			}
		}
		// The backup job mounts no secret.
		if strings.HasSuffix(n, "-backup") {
			for _, v := range list(pod, "spec", "volumes") {
				if mapOf(v, "secret") != nil {
					t.Errorf("backup job mounts a secret")
				}
			}
		}
	}
	// Values that look like credentials are refused by the schema.
	for _, set := range []string{"server.oidc.issuer=https://user:pw@id.example.com", "server.publicURL=https://user:pw@m.example.com"} {
		if r := x5Run(t, tb, "cm", set, "server.oidc.clientID=c", "server.publicURL=https://m.example.com", `json:networkPolicy.oidc.cidrs=["10.0.0.0/8"]`, set); r.err == "" {
			t.Errorf("%s accepted", set)
		}
	}
}

func TestX5GPU(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", "json:worker.gpu.enabled=true", "json:worker.replicas=3", "json:worker.gpu.count=2", "json:worker.gpu.allowMultipleReplicas=true",
		"json:worker.gpu.nodeSelector={\"gpu\":\"yes\"}", "json:worker.nodeSelector={\"gpu\":\"override\",\"os\":\"linux\"}",
		`json:worker.gpu.tolerations=[{"key":"nvidia.com/gpu","operator":"Exists"}]`, `json:worker.tolerations=[{"key":"x","operator":"Exists"}]`,
		"worker.config.maxGPUTranscodes=4", "worker.config.nvencPreset=p4", "worker.resources.limits.memory=2Gi")
	if r.err != "" {
		t.Fatal(r.err)
	}
	w := r.find("Deployment", "cm-mediavault-media")
	if get(w, "spec", "replicas") != float64(3) {
		t.Errorf("replicas %v", get(w, "spec", "replicas"))
	}
	pod := mapOf(w, "spec", "template", "spec")
	if str(pod, "runtimeClassName") != "nvidia" {
		t.Errorf("runtime class %q", str(pod, "runtimeClassName"))
	}
	c := get(pod, "containers", "0")
	if get(c, "resources", "limits", "nvidia.com/gpu") != float64(2) {
		t.Errorf("gpu limit %v", get(c, "resources", "limits"))
	}
	if get(c, "resources", "requests", "nvidia.com/gpu") != nil && get(c, "resources", "requests", "nvidia.com/gpu") != float64(2) {
		t.Errorf("gpu request %v differs from the limit", get(c, "resources", "requests"))
	}
	env := x5Env(c)
	if env["NVIDIA_DRIVER_CAPABILITIES"] != "compute,video,utility" || env["GOMEMLIMIT"] != "1932735283" {
		t.Errorf("env %v", env)
	}
	cfg := x5Config(r.render, "cm-mediavault-media")
	if cfg["MEDIAVAULT_MEDIA_HWACCEL"] != "nvidia" || cfg["MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES"] != "4" || cfg["MEDIAVAULT_MEDIA_NVENC_PRESET"] != "p4" {
		t.Errorf("config %v", cfg)
	}
	ns := x5Labels(pod, "nodeSelector")
	if ns["gpu"] == "" || ns["os"] != "linux" || len(ns) != 2 {
		t.Errorf("node selector %v", ns)
	}
	if len(list(pod, "tolerations")) != 2 {
		t.Errorf("tolerations %v", pod["tolerations"])
	}
	if str(w, "spec", "strategy", "rollingUpdate", "maxSurge") != "" && get(w, "spec", "strategy", "rollingUpdate", "maxSurge") != float64(0) {
		t.Errorf("surge %v", get(w, "spec", "strategy"))
	}
	// Off: nothing of the above, whatever the other GPU values say.
	r = x5Run(t, tb, "cm", "worker.config.maxGPUTranscodes=4", "worker.config.nvencPreset=p4", "json:worker.gpu.nodeSelector={\"gpu\":\"yes\"}",
		`json:worker.gpu.tolerations=[{"operator":"Exists"}]`, "json:worker.gpu.count=2")
	if r.err != "" {
		t.Fatal(r.err)
	}
	pod = mapOf(r.find("Deployment", "cm-mediavault-media"), "spec", "template", "spec")
	c = get(pod, "containers", "0")
	cfg = x5Config(r.render, "cm-mediavault-media")
	if pod["runtimeClassName"] != nil || get(c, "resources", "limits", "nvidia.com/gpu") != nil || x5Env(c)["NVIDIA_DRIVER_CAPABILITIES"] != "" ||
		cfg["MEDIAVAULT_MEDIA_HWACCEL"] != "none" || cfg["MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES"] != "" || cfg["MEDIAVAULT_MEDIA_NVENC_PRESET"] != "" ||
		len(x5Labels(pod, "nodeSelector")) != 0 || len(list(pod, "tolerations")) != 0 {
		t.Errorf("GPU settings leaked with gpu.enabled=false: %v %v", cfg, pod)
	}
	// The server never asks for a GPU or the runtime.
	srv := mapOf(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec")
	if srv["runtimeClassName"] != nil {
		t.Error("server runtime class")
	}
}

// TestX5GPUVendors: an Intel or AMD GPU is requested through its vendor's
// device plugin (or the resource named), with VA-API, the render node and
// the render group, and none of NVIDIA's runtime wiring; the pod stays
// within the restricted standard (supplementalGroups is allowed there).
func TestX5GPUVendors(t *testing.T) {
	tb := newToolbox(t)
	for _, c := range []struct {
		vendor, resource string
		set              []string
	}{
		{"intel", "gpu.intel.com/i915", nil},
		{"intel", "gpu.intel.com/xe", []string{"worker.gpu.resourceName=gpu.intel.com/xe"}},
		{"amd", "amd.com/gpu", nil},
	} {
		t.Run(c.vendor+" "+c.resource, func(t *testing.T) {
			set := append([]string{"json:worker.gpu.enabled=true", "worker.gpu.vendor=" + c.vendor, "json:worker.gpu.supplementalGroups=[992]",
				"worker.config.vaapiDevice=/dev/dri/renderD129", "worker.config.nvencPreset=p7", "worker.config.maxGPUTranscodes=5"}, c.set...)
			r := x5Run(t, tb, "cm", set...)
			if r.err != "" {
				t.Fatal(r.err)
			}
			pod := mapOf(r.find("Deployment", "cm-mediavault-media"), "spec", "template", "spec")
			ctr := get(pod, "containers", "0")
			if get(ctr, "resources", "limits", c.resource) != float64(1) || get(ctr, "resources", "limits", "nvidia.com/gpu") != nil {
				t.Errorf("limits %v", get(ctr, "resources", "limits"))
			}
			if pod["runtimeClassName"] != nil || x5Env(ctr)["NVIDIA_DRIVER_CAPABILITIES"] != "" {
				t.Errorf("NVIDIA runtime wiring on %s: %v", c.vendor, pod)
			}
			if g := list(pod, "securityContext", "supplementalGroups"); len(g) != 1 || g[0] != float64(992) {
				t.Errorf("supplemental groups %v", g)
			}
			cfg := x5Config(r.render, "cm-mediavault-media")
			if cfg["MEDIAVAULT_MEDIA_HWACCEL"] != "vaapi" || cfg["MEDIAVAULT_MEDIA_VAAPI_DEVICE"] != "/dev/dri/renderD129" ||
				cfg["MEDIAVAULT_MEDIA_NVENC_PRESET"] != "" || cfg["MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES"] != "5" {
				t.Errorf("config %v", cfg)
			}
		})
	}
	// NVIDIA ignores the VA-API values; and no GPU, no groups.
	for _, set := range [][]string{
		{"json:worker.gpu.enabled=true", "json:worker.gpu.supplementalGroups=[992]", "worker.config.vaapiDevice=/dev/dri/renderD129"},
		{"worker.gpu.vendor=intel", "json:worker.gpu.supplementalGroups=[992]", "worker.config.vaapiDevice=/dev/dri/renderD129"},
	} {
		r := x5Run(t, tb, "cm", set...)
		if r.err != "" {
			t.Fatal(r.err)
		}
		pod := mapOf(r.find("Deployment", "cm-mediavault-media"), "spec", "template", "spec")
		cfg := x5Config(r.render, "cm-mediavault-media")
		if get(pod, "securityContext", "supplementalGroups") != nil || cfg["MEDIAVAULT_MEDIA_VAAPI_DEVICE"] != "" {
			t.Errorf("%v: VA-API values leaked: %v %v", set, cfg, pod["securityContext"])
		}
	}
}

func TestX5ManyRootsAndMounts(t *testing.T) {
	tb := newToolbox(t)
	var roots, want []string
	for i := range 60 {
		n := fmt.Sprintf("root-%02d", i)
		roots = append(roots, fmt.Sprintf(`{"name":"%s","existingClaim":"claim%d"}`, n, i%7))
		want = append(want, n+"=/mnt/m/"+n)
	}
	r := x5Run(t, tb, "cm", "json:media.roots=["+strings.Join(roots, ",")+"]", "media.mountBase=/mnt/m")
	if r.err != "" {
		t.Fatal(r.err)
	}
	for _, cm := range []string{"cm-mediavault", "cm-mediavault-media"} {
		d := x5Config(r.render, cm)
		got, _ := d["MEDIAVAULT_MEDIA_ROOTS"].(string)
		if got != strings.Join(want, ",") {
			t.Errorf("%s roots %.200s", cm, got)
		}
	}
	pods := x5PodSpecs(r.render)
	for _, n := range []string{"cm-mediavault", "cm-mediavault-media"} {
		mounts := map[string]bool{}
		for _, m := range list(pods[n], "spec", "containers", "0", "volumeMounts") {
			if strings.HasPrefix(str(m, "mountPath"), "/mnt/m/") {
				mounts[str(m, "mountPath")] = m.(map[string]any)["readOnly"] == true
			}
		}
		if len(mounts) != 60 {
			t.Errorf("%s: %d media mounts", n, len(mounts))
		}
		for p, ro := range mounts {
			if !ro {
				t.Errorf("%s: %s is writable", n, p)
			}
		}
		x5Restricted(t, n, pods[n])
	}
	if len(r.all("PersistentVolume"))+len(r.all("PersistentVolumeClaim")) != 1 { // the data claim only
		t.Errorf("claims rendered for existing claims: %d", len(r.all("PersistentVolumeClaim")))
	}
}

// A media mount may not sit on the data directory, the scratch directory
// or any other mount of the pod.
func TestX5MediaMountsDoNotShadowTheChartsOwn(t *testing.T) {
	tb := newToolbox(t)
	for _, tc := range []struct{ base, root string }{
		{"/data", "mediavault"}, {"/scratch", "mediavault-media"}, {"/tmp", "x"}, {"/data", "films"}, {"/run/secrets/mediavault", "oidc"},
		{"/etc/mediavault", "ca"}, {"/data/mediavault", "films"},
	} {
		t.Run(tc.base+"/"+tc.root, func(t *testing.T) {
			r := x5Run(t, tb, "cm", "media.mountBase="+tc.base, fmt.Sprintf(`json:media.roots=[{"name":"%s","existingClaim":"c"}]`, tc.root),
				"server.oidc.clientSecret.existingSecret=s", "server.caBundle.configMap=ca")
			if r.err != "" {
				return
			}
			for n, pod := range x5PodSpecs(r.render) {
				var paths []string
				for _, m := range list(pod, "spec", "containers", "0", "volumeMounts") {
					paths = append(paths, str(m, "mountPath"))
				}
				env := map[string]string{}
				if cm := x5Config(r.render, n); cm != nil {
					for k, v := range cm {
						env[k], _ = v.(string)
					}
				}
				for _, v := range []string{env["MEDIAVAULT_DATA_DIR"], env["MEDIAVAULT_MEDIA_SCRATCH"] + "/mediavault-media"} {
					for _, p := range paths {
						if v != "" && v != "/mediavault-media" && strings.HasPrefix(p, tc.base) && (p == v || strings.HasPrefix(v, p+"/")) && p != "/data" && p != "/scratch" {
							t.Errorf("%s: the media mount %s hides %s", n, p, v)
						}
					}
				}
			}
		})
	}
}

func TestX5Digests(t *testing.T) {
	tb := newToolbox(t)
	dig := "sha256:" + strings.Repeat("c", 64)
	r := x5Run(t, tb, "cm", "server.image.digest="+dig, "server.image.tag=ignored", "worker.image.digest="+dig, "worker.image.tag=ignored")
	if r.err != "" {
		t.Fatal(r.err)
	}
	for _, n := range []string{"cm-mediavault", "cm-mediavault-media"} {
		img := str(get(r.find("Deployment", n), "spec", "template", "spec", "containers", "0"), "image")
		if !strings.HasSuffix(img, "@"+dig) || strings.Contains(img, "ignored") || strings.Count(img, ":") != 1 {
			t.Errorf("%s image %q", n, img)
		}
	}
	for _, bad := range []string{"sha256:" + strings.Repeat("C", 64), "sha256:abc", "sha512:" + strings.Repeat("c", 64), strings.Repeat("c", 64), " " + dig, dig + "\n"} {
		if r := x5Run(t, tb, "cm", "server.image.digest="+bad); r.err == "" {
			t.Errorf("digest %q accepted", bad)
		}
	}
	// A repository that already carries a tag or digest next to a digest.
	r = x5Run(t, tb, "cm", "server.image.repository=repo@"+dig, "server.image.digest="+dig)
	if r.err == "" {
		img := str(get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec", "containers", "0"), "image")
		if strings.Count(img, "@") > 1 {
			t.Errorf("image %q has two digests", img)
		}
	}
	// With neither, the chart's appVersion; the backup job uses the server's image.
	r = x5Run(t, tb, "cm", "json:backup.enabled=true", "server.image.digest="+dig)
	b := str(get(r.find("CronJob", "cm-mediavault-backup"), "spec", "jobTemplate", "spec", "template", "spec", "containers", "0"), "image")
	if !strings.HasSuffix(b, "@"+dig) {
		t.Errorf("backup image %q", b)
	}
}

func TestX5Ingress(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", "json:ingress.enabled=true", "ingress.host=m.example.com")
	if r.err != "" {
		t.Fatal(r.err)
	}
	ing := r.all("Ingress")[0]
	if get(ing, "spec", "tls") != nil || get(ing, "spec", "ingressClassName") != nil {
		t.Errorf("tls or class without values: %v", ing["spec"])
	}
	r = x5Run(t, tb, "cm", "json:ingress.enabled=true", "ingress.host=m.example.com", "ingress.tlsSecret=m-tls", "ingress.className=nginx", "ingress.path=/media", "ingress.pathType=Exact")
	ing = r.all("Ingress")[0]
	if str(ing, "spec", "tls", "0", "secretName") != "m-tls" || str(ing, "spec", "tls", "0", "hosts", "0") != "m.example.com" ||
		str(ing, "spec", "rules", "0", "http", "paths", "0", "path") != "/media" || str(ing, "spec", "rules", "0", "http", "paths", "0", "pathType") != "Exact" {
		t.Errorf("ingress %v", ing["spec"])
	}
	if x5Run(t, tb, "cm", "json:ingress.enabled=true").err == "" {
		t.Error("an ingress without a host")
	}
	r = x5Run(t, tb, "cm", "ingress.host=m.example.com")
	if len(r.all("Ingress")) != 0 {
		t.Error("ingress rendered while disabled")
	}
	for _, host := range []string{"https://m.example.com", "m.example.com/path", "a b", "M.EXAMPLE.COM", "m.example.com:8443", "-bad.example.com", "a..b", "x\ny"} {
		if r := x5Run(t, tb, "cm", "json:ingress.enabled=true", "ingress.host="+host); r.err == "" {
			t.Errorf("host %q accepted; the apiserver refuses it at install", host)
		}
	}
	// Values YAML would read as something else must reach the manifest as
	// the strings they are.
	for _, tc := range []struct{ key, val, path string }{
		{"ingress.path", "/a #b", "path"}, {"ingress.className", "true", "ingressClassName"}, {"ingress.tlsSecret", "123", "secretName"},
		{"ingress.tlsSecret", "no", "secretName"}, {"ingress.className", "null", "ingressClassName"},
	} {
		r := x5Run(t, tb, "cm", "json:ingress.enabled=true", "ingress.host=h.example.com", tc.key+"="+tc.val)
		if r.err != "" {
			continue
		}
		var found string
		for _, line := range strings.Split(r.text, "\n") {
			if strings.Contains(line, tc.path+":") && !strings.Contains(line, "healthz") {
				found = line
			}
		}
		if got := r.all("Ingress"); len(got) == 1 {
			var v any
			switch tc.path {
			case "path":
				v = get(got[0], "spec", "rules", "0", "http", "paths", "0", "path")
			case "ingressClassName":
				v = get(got[0], "spec", "ingressClassName")
			default:
				v = get(got[0], "spec", "tls", "0", "secretName")
			}
			if v != tc.val {
				t.Errorf("%s=%q reaches the Ingress as %#v (line %q)", tc.key, tc.val, v, strings.TrimSpace(found))
			}
		}
	}
}

// Names and paths the operator gives are strings in the manifests, whatever
// YAML would make of them.
func TestX5StringsStayStrings(t *testing.T) {
	tb := newToolbox(t)
	for _, tc := range []struct {
		name string
		set  []string
		want func(r render) any
		val  string
	}{
		{"data claim", []string{"persistence.data.existingClaim=true"}, func(r render) any {
			return get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec", "volumes", "0", "persistentVolumeClaim", "claimName")
		}, "true"},
		{"media claim", []string{`json:media.roots=[{"name":"films","existingClaim":"123"}]`}, func(r render) any {
			return get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec", "volumes", "2", "persistentVolumeClaim", "claimName")
		}, "123"},
		{"sub path", []string{`json:media.roots=[{"name":"films","existingClaim":"c","subPath":"no"}]`}, func(r render) any {
			return get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec", "containers", "0", "volumeMounts", "2", "subPath")
		}, "no"},
		{"nfs path", []string{`json:media.roots=[{"name":"films","nfs":{"server":"nas","path":"/a #b"}}]`}, func(r render) any {
			return get(r.all("PersistentVolume")[0], "spec", "nfs", "path")
		}, "/a #b"},
		{"release", nil, nil, ""},
	} {
		if tc.want == nil {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			r := x5Run(t, tb, "cm", tc.set...)
			if r.err != "" {
				return
			}
			if got := tc.want(r.render); got != tc.val {
				t.Errorf("rendered as %#v, want the string %q", got, tc.val)
			}
		})
	}
	for _, rel := range []string{"123", "true", "1e3"} {
		t.Run("release "+rel, func(t *testing.T) {
			r := x5Run(t, tb, rel)
			if r.err != "" {
				return
			}
			for _, o := range r.all("Deployment") {
				for k, v := range mapOf(o, "metadata", "labels") {
					if _, ok := v.(string); !ok {
						t.Errorf("label %s is %#v, not a string", k, v)
					}
				}
			}
		})
	}
}

func TestX5BackupJob(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", "json:backup.enabled=true")
	if r.err != "" {
		t.Fatal(r.err)
	}
	if len(r.all("PersistentVolumeClaim")) != 2 {
		t.Errorf("claims: %d (data and backup)", len(r.all("PersistentVolumeClaim")))
	}
	cj := r.find("CronJob", "cm-mediavault-backup")
	c := get(cj, "spec", "jobTemplate", "spec", "template", "spec", "containers", "0")
	args := anyStrings(list(c, "args"))
	if !slices.Equal(args, []string{"backup", "--out", "/backup", "--keep", "7"}) {
		t.Errorf("args %v", args)
	}
	// An existing backup claim creates none; the data claim existing too.
	r = x5Run(t, tb, "cm", "json:backup.enabled=true", "backup.claim.existingClaim=bk", "persistence.data.existingClaim=dd", "json:backup.keep=30")
	if n := len(r.all("PersistentVolumeClaim")); n != 0 {
		t.Errorf("%d claims created for existing ones", n)
	}
	pod := x5PodSpecs(r.render)["cm-mediavault-backup"]
	claims := map[string]bool{}
	for _, v := range list(pod, "spec", "volumes") {
		claims[str(v, "persistentVolumeClaim", "claimName")] = true
	}
	if !claims["bk"] || !claims["dd"] {
		t.Errorf("claims %v", claims)
	}
	// And the server uses the same data claim the backup does.
	sp := x5PodSpecs(r.render)["cm-mediavault"]
	if str(get(sp, "spec", "volumes", "0"), "persistentVolumeClaim", "claimName") != "dd" {
		t.Error("server and backup disagree on the data claim")
	}
	// The data directory the backup reads is the one the server writes.
	d := x5Config(r.render, "cm-mediavault")
	var mount string
	for _, m := range list(get(sp, "spec", "containers", "0"), "volumeMounts") {
		if str(m, "name") == "data" {
			mount = str(m, "mountPath")
		}
	}
	for _, m := range list(get(pod, "spec", "containers", "0"), "volumeMounts") {
		if str(m, "name") == "data" && str(m, "mountPath") != mount {
			t.Errorf("backup mounts data at %s, server at %s", str(m, "mountPath"), mount)
		}
	}
	if dd, _ := d["MEDIAVAULT_DATA_DIR"].(string); !strings.HasPrefix(dd, mount+"/") && dd != mount {
		t.Errorf("data dir %s outside the data mount %s", dd, mount)
	}
	for _, bad := range []string{"0", "-1", "abc", "7.5", ""} {
		if r := x5Run(t, tb, "cm", "json:backup.enabled=true", "backup.keep="+bad); r.err == "" && bad != "7.5" {
			t.Errorf("keep %q accepted", bad)
		}
	}
	if r := x5Run(t, tb, "cm", "json:backup.enabled=true", "backup.schedule=not a schedule"); r.err == "" {
		t.Log("a nonsense schedule is accepted at render (the apiserver refuses it at install)")
	}
	// Disabled: nothing of the backup.
	r = x5Run(t, tb, "cm", "json:backup.keep=5")
	if len(r.all("CronJob")) != 0 || len(r.all("PersistentVolumeClaim")) != 1 {
		t.Errorf("backup objects while disabled")
	}
}

func TestX5SchemaStrictness(t *testing.T) {
	tb := newToolbox(t)
	for _, tc := range []struct{ name, set, want string }{
		{"unknown top-level", "json:serverr={}", "serverr"},
		{"typo", `json:server.trustedProxy=["10.0.0.0/8"]`, "trustedProxy"},
		{"replicas as text", "worker.replicas=2", "replicas"},
		{"negative replicas", "json:worker.replicas=-1", "replicas"},
		{"port 0", "json:server.port=0", "port"},
		{"port 70000", "json:worker.port=70000", "port"},
		{"empty data size", "persistence.data.size=", "size"},
		{"bad pull policy", "server.image.pullPolicy=Sometimes", "pullPolicy"},
		{"service type", "server.service.type=ExternalName", "type"},
		{"hwaccel", "worker.config.hwaccel=cuda", "hwaccel"},
		{"preset", "worker.config.x264Preset=ultra", "x264Preset"},
		{"gpu count text", "json:worker.gpu.count=two", "count"},
		{"scratch medium", "worker.scratch.medium=Disk", "medium"},
		{"mount base", "media.mountBase=media", "mountBase"},
		{"mount base slash", "media.mountBase=/", "mountBase"},
		{"mount base dotdot", "media.mountBase=/a/../etc", ""},
		{"root name upper", `json:media.roots=[{"name":"Films","existingClaim":"c"}]`, "name"},
		{"root name equals", `json:media.roots=[{"name":"a=b","existingClaim":"c"}]`, "name"},
		{"root name comma", `json:media.roots=[{"name":"a,b","existingClaim":"c"}]`, "name"},
		{"root name empty", `json:media.roots=[{"name":"","existingClaim":"c"}]`, "name"},
		{"root name long", `json:media.roots=[{"name":"` + strings.Repeat("a", 33) + `","existingClaim":"c"}]`, "name"},
		{"root name dot", `json:media.roots=[{"name":"..","existingClaim":"c"}]`, "name"},
		{"duplicate roots", `json:media.roots=[{"name":"a","existingClaim":"c"},{"name":"a","existingClaim":"d"}]`, "twice"},
		{"two sources", `json:media.roots=[{"name":"a","existingClaim":"c","hostPath":{"path":"/x"}}]`, "exactly one"},
		{"no source", `json:media.roots=[{"name":"a"}]`, "exactly one"},
		{"hostPath relative", `json:media.roots=[{"name":"a","hostPath":{"path":"x"}}]`, "path"},
		{"nfs no path", `json:media.roots=[{"name":"a","nfs":{"server":"x"}}]`, "path"},
		{"subpath absolute", `json:media.roots=[{"name":"a","existingClaim":"c","subPath":"/etc"}]`, "subPath"},
		{"oidc without public url", "server.oidc.issuer=https://id.example.com", "publicURL"},
		{"oidc http issuer", "server.oidc.issuer=http://id.example.com", "issuer"},
		{"public url http", "server.publicURL=http://example.com", "publicURL"},
		{"public url trailing slash", "server.publicURL=https://example.com/", "publicURL"},
		{"redirect with comma", `json:server.oidc.redirects=["a:b,c:d"]`, "redirects"},
		{"scope with space", `json:server.oidc.scopes=["a b"]`, "scopes"},
		{"auto provision", "server.oidc.autoProvision=maybe", "autoProvision"},
		{"ingress path", "ingress.path=nope", "path"},
		{"claim access mode", `json:persistence.data.accessModes=["ReadWriteSometimes"]`, "accessModes"},
		{"empty access modes", `json:persistence.data.accessModes=[]`, "accessModes"},
		{"quantity decimal", "worker.scratch.sizeLimit=1.5Gi", "sizeLimit"},
		{"quantity milli", "worker.scratch.sizeLimit=100m", "sizeLimit"},
		{"termination negative", "json:server.terminationGracePeriodSeconds=-1", "terminationGracePeriodSeconds"},
		{"extra egress object", `json:networkPolicy.extraEgress={"a":1}`, "extraEgress"},
		{"ports empty", `json:networkPolicy.oidc.ports=[]`, "ports"},
		{"dns port", "json:networkPolicy.dns.port=0", "port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := []string{tc.set}
			if tc.set == "worker.replicas=2" {
				set = []string{"worker.replicas=two"}
			}
			if tc.name == "oidc without public url" {
				set = append(set, "server.oidc.clientID=c")
			}
			r := x5Run(t, tb, "cm", set...)
			if r.err == "" {
				t.Fatal("accepted")
			}
			if tc.want != "" && !strings.Contains(r.err, tc.want) {
				t.Errorf("message does not name %q: %.300s", tc.want, r.err)
			}
			if strings.Contains(r.err, "nil pointer") || strings.Contains(r.err, "<nil>") {
				t.Errorf("template crash: %.300s", r.err)
			}
			if strings.Count(strings.TrimSpace(r.err), "\n") > 12 {
				t.Errorf("message is %d lines", strings.Count(r.err, "\n"))
			}
		})
	}
}

// Every scenario above, and a few odd names, is valid for the Kubernetes
// schemas.
func TestX5KubeconformScenarios(t *testing.T) {
	tb := newToolbox(t)
	if !tb.kubeconform {
		t.Skip("environment: no kubeconform")
	}
	cases := map[string]struct {
		rel string
		set []string
	}{}
	for n, s := range x5Scenarios {
		cases[n] = struct {
			rel string
			set []string
		}{"cm", s}
	}
	cases["numeric release"] = struct {
		rel string
		set []string
	}{"123", nil}
	cases["numeric claim"] = struct {
		rel string
		set []string
	}{"cm", []string{`json:media.roots=[{"name":"films","existingClaim":"123"}]`, "persistence.data.existingClaim=true"}}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			args := []string{"helm", "template", c.rel, chartDir, "--namespace", namespace, "--set-json", x5Roots}
			for _, s := range c.set {
				if j, ok := strings.CutPrefix(s, "json:"); ok {
					args = append(args, "--set-json", j)
				} else {
					args = append(args, "--set-string", s)
				}
			}
			for i, a := range args {
				args[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
			}
			kc := strings.Join(args, " ") + " | kubeconform -strict -summary -kubernetes-version " + k8sVersion
			if tb.docker {
				kc += " -schema-location '/schemas/{{ .NormalizedKubernetesVersion }}-standalone{{ .StrictSuffix }}/{{ .ResourceKind }}{{ .KindSuffix }}.json'"
			}
			if out, stderr, err := tb.sh(kc + " -"); err != nil {
				t.Errorf("kubeconform: %v\n%.600s%.300s", err, out, stderr)
			}
		})
	}
}

// withProxy adds a trusted proxy to settings that enable the Ingress and
// say nothing about proxies (see x5Run).
func withProxy(settings []string) []string {
	ingress := false
	for _, s := range settings {
		if strings.Contains(s, "server.trustedProxies") || strings.Contains(s, "server.allowUntrustedProxy") {
			return settings
		}
		ingress = ingress || s == "json:ingress.enabled=true" || s == "ingress.enabled=true"
	}
	if !ingress {
		return settings
	}
	return append(slices.Clone(settings), `json:server.trustedProxies=["10.244.0.0/16"]`)
}

// The server's heap ceiling is its own value, not a share of the memory
// limit (which also holds the page cache), and never above that limit.
func TestServerGoMemLimit(t *testing.T) {
	tb := newToolbox(t)
	serverEnv := func(r x5Result) map[string]string {
		return x5Env(get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec", "containers", "0"))
	}
	r := x5Run(t, tb, "cm")
	if r.err != "" {
		t.Fatal(r.err)
	}
	if got := serverEnv(r)["GOMEMLIMIT"]; got != "2147483648" {
		t.Errorf("default GOMEMLIMIT %q, want 2Gi in bytes", got)
	}
	r = x5Run(t, tb, "cm", "server.goMemLimit=3Gi", "server.resources.limits.memory=16Gi")
	if r.err != "" {
		t.Fatal(r.err)
	}
	if got := serverEnv(r)["GOMEMLIMIT"]; got != "3221225472" {
		t.Errorf("GOMEMLIMIT %q, want 3Gi in bytes whatever the limit", got)
	}
	r = x5Run(t, tb, "cm", "server.goMemLimit=3Gi", "json:server.resources.limits.memory=null")
	if r.err != "" {
		t.Fatal(r.err)
	}
	if got := serverEnv(r)["GOMEMLIMIT"]; got != "3221225472" {
		t.Errorf("GOMEMLIMIT %q without a memory limit, want 3Gi in bytes", got)
	}
	for _, bad := range [][]string{
		{"server.goMemLimit=4Gi", "server.resources.limits.memory=2Gi"},
		{"server.goMemLimit=0"},
		{"server.goMemLimit=lots"},
	} {
		if r := x5Run(t, tb, "cm", bad...); r.err == "" || !strings.Contains(r.err, "goMemLimit") {
			t.Errorf("%v: want a refusal naming server.goMemLimit, got %.200q", bad, r.err)
		}
	}
}

// The front door is a second container of the server's pod with its own
// Service; the server then trusts the pod's loopback and nothing more.
func TestFrontDoor(t *testing.T) {
	tb := newToolbox(t)
	if r := x5Run(t, tb, "cm", "json:frontdoor.enabled=true"); r.err == "" || !strings.Contains(r.err, "frontdoor.tls.existingSecret") {
		t.Errorf("front door without a certificate Secret: want a refusal naming it, got %.200q", r.err)
	}
	r := x5Run(t, tb, "cm", "json:frontdoor.enabled=true", "frontdoor.tls.existingSecret=fd-tls")
	if r.err != "" {
		t.Fatal(r.err)
	}
	spec := get(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec")
	fd := get(spec, "containers", "1")
	if str(fd, "name") != "frontdoor" {
		t.Fatalf("second container is %q, want frontdoor", str(fd, "name"))
	}
	env := x5Env(fd)
	if env["MV_SERVER_ADDR"] != "127.0.0.1:8080" || env["MV_FRONTDOOR_CERT"] != "/tls/bundle.pem" {
		t.Errorf("front door environment: %v", env)
	}
	svc := r.find("Service", "cm-mediavault-frontdoor")
	if str(get(svc, "spec"), "type") != "LoadBalancer" || str(get(svc, "spec"), "externalTrafficPolicy") != "Local" {
		t.Errorf("front door Service: %v", get(svc, "spec"))
	}
	if !strings.Contains(r.text, `MEDIAVAULT_TRUSTED_PROXIES: "127.0.0.1"`) {
		t.Error("the server does not trust the front door's loopback address")
	}
	if !strings.Contains(r.text, "port: https") {
		t.Error("no network policy rule for the front door's port")
	}
	// Off: no container, no Service, no trusted loopback.
	r = x5Run(t, tb, "cm")
	if r.err != "" {
		t.Fatal(r.err)
	}
	if strings.Contains(r.text, "frontdoor") || strings.Contains(r.text, "127.0.0.1") {
		t.Error("front door parts rendered with frontdoor.enabled false")
	}
}

// The worker's scratch can be a claim (fast storage) instead of the
// node's emptyDir.
func TestWorkerScratchClaim(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", "worker.scratch.existingClaim=fast-scratch")
	if r.err != "" {
		t.Fatal(r.err)
	}
	found := false
	for _, v := range list(get(r.find("Deployment", "cm-mediavault-media"), "spec", "template", "spec"), "volumes") {
		if str(v, "name") == "scratch" {
			found = str(get(v, "persistentVolumeClaim"), "claimName") == "fast-scratch" && get(v, "emptyDir") == nil
		}
	}
	if !found {
		t.Error("the scratch volume is not the named claim")
	}
	if r := x5Run(t, tb, "cm", "worker.scratch.existingClaim=fast-scratch", "worker.scratch.medium=Memory"); r.err == "" || !strings.Contains(r.err, "worker.scratch.medium") {
		t.Errorf("claim with a Memory medium: want a refusal, got %.200q", r.err)
	}
}

// A private CA and extra host names reach the backup job as well as the
// server: both open the same database and read the same SSL_CERT_DIR.
func TestBackupSharesServerTrustAndHosts(t *testing.T) {
	tb := newToolbox(t)
	r := x5Run(t, tb, "cm", "json:backup.enabled=true", "server.caBundle.configMap=private-ca",
		`json:server.hostAliases=[{"ip":"192.0.2.10","hostnames":["sso.home.arpa"]}]`)
	if r.err != "" {
		t.Fatal(r.err)
	}
	pods := map[string]map[string]any{
		"server": mapOf(r.find("Deployment", "cm-mediavault"), "spec", "template", "spec"),
		"backup": mapOf(r.find("CronJob", "cm-mediavault-backup"), "spec", "jobTemplate", "spec", "template", "spec"),
	}
	for name, pod := range pods {
		if pod == nil {
			t.Fatalf("no %s pod", name)
		}
		if got := str(get(pod, "hostAliases", "0"), "ip"); got != "192.0.2.10" {
			t.Errorf("%s: host alias ip %q", name, got)
		}
		vol := false
		for _, v := range list(pod, "volumes") {
			if str(v, "name") == "ca-bundle" && str(get(v, "configMap"), "name") == "private-ca" {
				vol = true
			}
		}
		mounted := false
		for _, m := range list(get(pod, "containers", "0"), "volumeMounts") {
			if str(m, "name") == "ca-bundle" && str(m, "mountPath") == "/etc/mediavault/ca" {
				mounted = true
			}
		}
		if !vol || !mounted {
			t.Errorf("%s: CA bundle volume %v, mounted %v", name, vol, mounted)
		}
	}
	if w := mapOf(r.find("Deployment", "cm-mediavault-media"), "spec", "template", "spec"); w["hostAliases"] != nil {
		t.Error("the worker has host aliases; it makes no outbound connection")
	}
	if r := x5Run(t, tb, "cm", `json:server.hostAliases=[{"ip":"192.0.2.10"}]`); r.err == "" {
		t.Error("a host alias without names: want a schema refusal")
	}
}

func TestFrontDoorNodePort(t *testing.T) {
	tb := newToolbox(t)
	base := []string{"json:frontdoor.enabled=true", "frontdoor.tls.existingSecret=fd-tls"}
	port := func(set ...string) any {
		r := x5Run(t, tb, "cm", append(base, set...)...)
		if r.err != "" {
			t.Fatal(r.err)
		}
		return get(r.find("Service", "cm-mediavault-frontdoor"), "spec", "ports", "0", "nodePort")
	}
	if got := port(); got != nil {
		t.Errorf("default node port %v, want none", got)
	}
	if got := port("frontdoor.service.type=NodePort", "json:frontdoor.service.nodePort=30443"); fmt.Sprint(got) != "30443" {
		t.Errorf("node port %v, want 30443", got)
	}
	if got := port("frontdoor.service.type=ClusterIP", "json:frontdoor.service.nodePort=30443"); got != nil {
		t.Errorf("ClusterIP service has node port %v", got)
	}
}
