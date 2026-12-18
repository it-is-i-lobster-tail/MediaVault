// Package render tests the Helm chart in core/deploy/chart/mediavault without a
// cluster: it lints and renders the chart for the default, GPU and full
// values, compares each render with its golden file, validates it with
// kubeconform, and asserts the security properties on the rendered objects.
//
// helm, yq and kubeconform run in the mediavault-k8s-tools image (built from
// deploy/test/k8s-tools: `docker build -t mediavault-k8s-tools
// deploy/test/k8s-tools`) with the repository mounted read-only and no
// network; when that image is missing, Helm 4 and yq on PATH are used
// instead (kubeconform too, if present). Without either the tests skip; CI
// job `chart` runs them in the image. Regenerate the goldens with
// `go test ./deploy/test/render -update`.
package render

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

var update = flag.Bool("update", false, "rewrite the golden renders")

const (
	toolsImage = "mediavault-k8s-tools"
	chartDir   = "core/deploy/chart/mediavault"
	valuesDir  = "video/deploy/test/render/testdata"
	release    = "cm"
	namespace  = "media"
	k8sVersion = "1.37.4"
)

// toolbox runs shell commands with helm, yq and maybe kubeconform, with the
// working directory at the repository root.
type toolbox struct {
	docker      bool
	root        string // repository root on the host
	kubeconform bool
}

func newToolbox(t *testing.T) *toolbox {
	t.Helper()
	if testing.Short() {
		t.Skip("environment: -short")
	}
	_, file, _, _ := runtime.Caller(0)
	root, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("docker"); err == nil {
		if exec.Command("docker", "image", "inspect", toolsImage).Run() == nil {
			return &toolbox{docker: true, root: root, kubeconform: true}
		}
	}
	_, herr := exec.LookPath("helm")
	_, yerr := exec.LookPath("yq")
	if herr == nil && yerr == nil {
		// The goldens are Helm 4's renders; another major version (the
		// Helm 3 on CI runners) is the wrong tool, not a failing chart.
		if v, err := exec.Command("helm", "version", "--short").Output(); err != nil || !strings.HasPrefix(string(v), "v4.") {
			t.Skipf("environment: helm on PATH is %q, the goldens need Helm 4 (or the %s image)", strings.TrimSpace(string(v)), toolsImage)
		}
		_, kerr := exec.LookPath("kubeconform")
		return &toolbox{root: root, kubeconform: kerr == nil}
	}
	t.Skipf("environment: neither the %s image nor helm and yq on PATH", toolsImage)
	return nil
}

// sh runs script with POSIX sh in the tool environment. Scripts are built
// from the constants in this file only.
func (tb *toolbox) sh(script string) (stdout, stderr string, err error) {
	var cmd *exec.Cmd
	if tb.docker {
		cmd = exec.Command("docker", "run", "--rm", "--network", "none",
			"-v", tb.root+":/work:ro", "-w", "/work", toolsImage, "sh", "-c", script)
	} else {
		cmd = exec.Command("sh", "-c", script)
		cmd.Dir = tb.root
	}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

func templateCmd(values string, set ...string) string {
	args := []string{"helm", "template", release, chartDir, "--namespace", namespace}
	if values != "" {
		args = append(args, "-f", valuesDir+"/"+values+".values.yaml")
	}
	for _, s := range withProxy(set) {
		if j, ok := strings.CutPrefix(s, "json:"); ok {
			args = append(args, "--set-json", j)
		} else {
			args = append(args, "--set", s)
		}
	}
	for i, a := range args {
		args[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
	}
	return strings.Join(args, " ")
}

// obj is one rendered Kubernetes object.
type obj = map[string]any

type render struct {
	yaml string
	objs []obj
}

func (r render) find(kind, name string) obj {
	for _, o := range r.objs {
		if o["kind"] == kind && str(o, "metadata", "name") == name {
			return o
		}
	}
	return nil
}

func (r render) all(kind string) []obj {
	var out []obj
	for _, o := range r.objs {
		if o["kind"] == kind {
			out = append(out, o)
		}
	}
	return out
}

func (tb *toolbox) render(t *testing.T, values string, set ...string) render {
	t.Helper()
	out, stderr, err := tb.sh(templateCmd(values, set...))
	if err != nil {
		t.Fatalf("helm template %s %v: %v\n%s", values, set, err, stderr)
	}
	js, stderr, err := tb.sh(templateCmd(values, set...) + " | yq -o=json -I=0 'select(. != null)' -")
	if err != nil {
		t.Fatalf("yq: %v\n%s", err, stderr)
	}
	var r render
	r.yaml = out
	dec := json.NewDecoder(strings.NewReader(js))
	for dec.More() {
		var o obj
		if err := dec.Decode(&o); err != nil {
			t.Fatalf("decode rendered JSON: %v", err)
		}
		r.objs = append(r.objs, o)
	}
	if len(r.objs) == 0 {
		t.Fatal("rendered nothing")
	}
	return r
}

// get walks maps and lists ("0", "1", ... index lists).
func get(v any, path ...string) any {
	for _, p := range path {
		switch x := v.(type) {
		case map[string]any:
			v = x[p]
		case []any:
			var i int
			if _, err := fmt.Sscan(p, &i); err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

func str(v any, path ...string) string {
	s, _ := get(v, path...).(string)
	return s
}

func list(v any, path ...string) []any {
	l, _ := get(v, path...).([]any)
	return l
}

func mapOf(v any, path ...string) map[string]any {
	m, _ := get(v, path...).(map[string]any)
	return m
}

var scenarios = []string{"default", "gpu", "full", "postgres"}

func TestLintAndGolden(t *testing.T) {
	tb := newToolbox(t)
	for _, name := range scenarios {
		t.Run(name, func(t *testing.T) {
			vf := valuesDir + "/" + name + ".values.yaml"
			if out, stderr, err := tb.sh("helm lint --strict '" + chartDir + "' -f '" + vf + "'"); err != nil {
				t.Fatalf("helm lint: %v\n%s%s", err, out, stderr)
			}
			r := tb.render(t, name)
			golden := filepath.Join("testdata", name+".golden.yaml")
			if *update {
				if err := os.WriteFile(golden, []byte(r.yaml), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if string(want) != r.yaml {
				t.Errorf("render differs from %s (run with -update after checking the change):\n%s", golden, firstDiff(string(want), r.yaml))
			}
			if !tb.kubeconform {
				t.Log("kubeconform not available: schema validation skipped")
				return
			}
			kc := templateCmd(name) + " | kubeconform -strict -summary -kubernetes-version " + k8sVersion
			if tb.docker {
				kc += " -schema-location '/schemas/{{ .NormalizedKubernetesVersion }}-standalone{{ .StrictSuffix }}/{{ .ResourceKind }}{{ .KindSuffix }}.json'"
			}
			if out, stderr, err := tb.sh(kc + " -"); err != nil {
				t.Fatalf("kubeconform: %v\n%s%s", err, out, stderr)
			}
		})
	}
}

func firstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < max(len(al), len(bl)); i++ {
		var x, y string
		if i < len(al) {
			x = al[i]
		}
		if i < len(bl) {
			y = bl[i]
		}
		if x != y {
			return fmt.Sprintf("line %d:\n- %s\n+ %s", i+1, x, y)
		}
	}
	return "(no line differs)"
}

// podSpecs returns every pod spec in the render, by owner.
func podSpecs(r render) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, o := range r.objs {
		name := fmt.Sprintf("%s/%s", o["kind"], str(o, "metadata", "name"))
		var spec map[string]any
		switch o["kind"] {
		case "Deployment", "StatefulSet", "DaemonSet", "Job":
			spec = mapOf(o, "spec", "template", "spec")
		case "CronJob":
			spec = mapOf(o, "spec", "jobTemplate", "spec", "template", "spec")
		case "Pod":
			spec = mapOf(o, "spec")
		default:
			continue
		}
		out[name] = spec
	}
	return out
}

// The volume types the restricted Pod Security Standard allows.
var restrictedVolumes = []string{"configMap", "csi", "downwardAPI", "emptyDir", "ephemeral", "persistentVolumeClaim", "projected", "secret"}

// secretish names an environment variable or ConfigMap key that would carry
// a secret value; *_FILE (a path) is the allowed form.
var secretish = regexp.MustCompile(`(?i)(SECRET|PASSWORD|PASSWD|TOKEN|CREDENTIAL|PRIVATE|(^|_)KEY($|_))`)

func TestSecurity(t *testing.T) {
	tb := newToolbox(t)
	for _, name := range scenarios {
		t.Run(name, func(t *testing.T) {
			r := tb.render(t, name)
			checkPods(t, r)
			checkNoSecretValues(t, r)
			checkNetwork(t, r)
			for _, o := range r.objs {
				switch o["kind"] {
				case "Secret", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
					t.Errorf("chart renders a %s (%s)", o["kind"], str(o, "metadata", "name"))
				}
			}
			for _, sa := range r.all("ServiceAccount") {
				if get(sa, "automountServiceAccountToken") != false {
					t.Errorf("ServiceAccount %s mounts its token", str(sa, "metadata", "name"))
				}
			}
		})
	}
}

func checkPods(t *testing.T, r render) {
	t.Helper()
	specs := podSpecs(r)
	if len(specs) < 2 {
		t.Fatalf("want at least the server and worker pods, got %d", len(specs))
	}
	for owner, spec := range specs {
		bad := func(format string, a ...any) { t.Errorf("%s: %s", owner, fmt.Sprintf(format, a...)) }
		if get(spec, "automountServiceAccountToken") != false {
			bad("automountServiceAccountToken is not false")
		}
		if str(spec, "serviceAccountName") == "" || str(spec, "serviceAccountName") == "default" {
			bad("uses the default service account")
		}
		if get(spec, "enableServiceLinks") != false {
			bad("enableServiceLinks is not false (service env vars would collide with MEDIAVAULT_*)")
		}
		for _, k := range []string{"hostNetwork", "hostPID", "hostIPC", "hostUsers"} {
			if get(spec, k) == true {
				bad("%s is true", k)
			}
		}
		psc := mapOf(spec, "securityContext")
		if get(psc, "runAsNonRoot") != true || get(psc, "runAsUser") != float64(65532) || get(psc, "runAsGroup") != float64(65532) {
			bad("pod securityContext is not runAsNonRoot 65532:65532: %v", psc)
		}
		if str(psc, "seccompProfile", "type") != "RuntimeDefault" {
			bad("pod seccompProfile is not RuntimeDefault")
		}
		for _, v := range list(spec, "volumes") {
			vm, _ := v.(map[string]any)
			for k := range vm {
				if k != "name" && !slices.Contains(restrictedVolumes, k) {
					bad("volume %s is of type %s, not allowed under restricted PSS", vm["name"], k)
				}
			}
		}
		containers := append(list(spec, "containers"), list(spec, "initContainers")...)
		if len(containers) == 0 {
			bad("no containers")
		}
		for _, c := range containers {
			cn := str(c, "name")
			sc := mapOf(c, "securityContext")
			if get(sc, "allowPrivilegeEscalation") != false {
				bad("container %s: allowPrivilegeEscalation is not false", cn)
			}
			if get(sc, "readOnlyRootFilesystem") != true {
				bad("container %s: root filesystem is writable", cn)
			}
			if get(sc, "privileged") == true {
				bad("container %s: privileged", cn)
			}
			if get(sc, "runAsNonRoot") == false || get(sc, "runAsUser") == float64(0) {
				bad("container %s: may run as root", cn)
			}
			if t := str(sc, "seccompProfile", "type"); t != "" && t != "RuntimeDefault" && t != "Localhost" {
				bad("container %s: seccompProfile %s", cn, t)
			}
			if !slices.Contains(list(sc, "capabilities", "drop"), any("ALL")) {
				bad("container %s: capabilities do not drop ALL", cn)
			}
			if add := list(sc, "capabilities", "add"); len(add) > 0 {
				bad("container %s: adds capabilities %v", cn, add)
			}
			for _, p := range list(c, "ports") {
				if get(p, "hostPort") != nil {
					bad("container %s: hostPort", cn)
				}
			}
			if get(c, "resources", "limits", "memory") == nil {
				bad("container %s: no memory limit", cn)
			}
			hasGoMem := false
			for _, e := range list(c, "env") {
				if str(e, "name") == "GOMEMLIMIT" {
					hasGoMem = true
				}
			}
			// The front door is HAProxy, not a Go program.
			if !hasGoMem && cn != "frontdoor" {
				bad("container %s: no GOMEMLIMIT", cn)
			}
		}
	}
}

func checkNoSecretValues(t *testing.T, r render) {
	t.Helper()
	for _, cm := range r.all("ConfigMap") {
		for k, v := range mapOf(cm, "data") {
			s, _ := v.(string)
			if strings.HasSuffix(k, "_FILE") {
				if s != "" && !strings.HasPrefix(s, "/run/secrets/") {
					t.Errorf("ConfigMap %s: %s=%q is not a mounted secret path", str(cm, "metadata", "name"), k, s)
				}
				continue
			}
			if secretish.MatchString(k) {
				t.Errorf("ConfigMap %s: key %s looks like a secret value", str(cm, "metadata", "name"), k)
			}
		}
	}
	for owner, spec := range podSpecs(r) {
		for _, c := range list(spec, "containers") {
			for _, e := range list(c, "env") {
				n := str(e, "name")
				if get(e, "valueFrom", "secretKeyRef") != nil {
					t.Errorf("%s: env %s comes from a Secret as a value; mount it as a file", owner, n)
				}
				if secretish.MatchString(n) && !strings.HasSuffix(n, "_FILE") {
					t.Errorf("%s: env %s looks like a secret value", owner, n)
				}
			}
			for _, ef := range list(c, "envFrom") {
				if get(ef, "secretRef") != nil {
					t.Errorf("%s: envFrom a Secret", owner)
				}
			}
		}
	}
}

func checkNetwork(t *testing.T, r render) {
	t.Helper()
	server := release + "-mediavault"
	worker := server + "-media"
	deny := r.find("NetworkPolicy", server+"-default-deny")
	if deny == nil {
		t.Fatal("no default-deny NetworkPolicy")
	}
	if sel := mapOf(deny, "spec", "podSelector", "matchLabels"); sel["app.kubernetes.io/instance"] != release || len(sel) != 2 {
		t.Errorf("default-deny does not select exactly the release's pods: %v", sel)
	}
	if get(deny, "spec", "ingress") != nil || get(deny, "spec", "egress") != nil || len(list(deny, "spec", "policyTypes")) != 2 {
		t.Errorf("default-deny is not deny-all: %v", get(deny, "spec"))
	}

	wp := r.find("NetworkPolicy", worker)
	if wp == nil {
		t.Fatal("no worker NetworkPolicy")
	}
	if !slices.Contains(list(wp, "spec", "policyTypes"), any("Egress")) {
		t.Error("worker policy does not restrict egress")
	}
	if eg := list(wp, "spec", "egress"); len(eg) != 0 {
		t.Errorf("worker policy allows egress: %v", eg)
	}
	in := list(wp, "spec", "ingress")
	if len(in) != 1 {
		t.Fatalf("worker policy: want one ingress rule, got %v", in)
	}
	from := list(in[0], "from")
	if len(from) != 1 || get(from[0], "namespaceSelector") != nil || get(from[0], "ipBlock") != nil ||
		str(from[0], "podSelector", "matchLabels", "app.kubernetes.io/component") != "server" {
		t.Errorf("worker accepts more than the server's pods: %v", from)
	}
	if ports := list(in[0], "ports"); len(ports) != 1 || get(ports[0], "port") != "worker" {
		t.Errorf("worker ingress is not the worker port only: %v", ports)
	}

	sp := r.find("NetworkPolicy", server)
	if sp == nil {
		t.Fatal("no server NetworkPolicy")
	}
	for i, rule := range list(sp, "spec", "egress") {
		if len(list(rule, "to")) == 0 || len(list(rule, "ports")) == 0 {
			t.Errorf("server egress rule %d allows any destination or port: %v", i, rule)
		}
		for _, to := range list(rule, "to") {
			if c := str(to, "ipBlock", "cidr"); c == "0.0.0.0/0" || c == "::/0" {
				t.Errorf("server egress rule %d allows the whole internet", i)
			}
		}
	}
	for i, rule := range list(sp, "spec", "ingress") {
		if len(list(rule, "from")) == 0 {
			t.Errorf("server ingress rule %d accepts anyone", i)
		}
	}
	// Every pod of the release is covered by the default deny.
	for owner := range podSpecs(r) {
		o := ownerObj(r, owner)
		labels := mapOf(o, "spec", "template", "metadata", "labels")
		if o["kind"] == "CronJob" {
			labels = mapOf(o, "spec", "jobTemplate", "spec", "template", "metadata", "labels")
		}
		for k, v := range mapOf(deny, "spec", "podSelector", "matchLabels") {
			if labels[k] != v {
				t.Errorf("%s: pod labels %v escape the default-deny policy", owner, labels)
			}
		}
	}
}

func ownerObj(r render, owner string) obj {
	kind, name, _ := strings.Cut(owner, "/")
	return r.find(kind, name)
}

// containerEnv merges a container's ConfigMap envFrom and env.
func containerEnv(r render, c any) map[string]string {
	env := map[string]string{}
	for _, ef := range list(c, "envFrom") {
		if cm := r.find("ConfigMap", str(ef, "configMapRef", "name")); cm != nil {
			for k, v := range mapOf(cm, "data") {
				env[k], _ = v.(string)
			}
		}
	}
	for _, e := range list(c, "env") {
		env[str(e, "name")] = str(e, "value")
	}
	return env
}

func TestWiring(t *testing.T) {
	tb := newToolbox(t)
	server := release + "-mediavault"
	worker := server + "-media"
	for _, name := range scenarios {
		t.Run(name, func(t *testing.T) {
			r := tb.render(t, name)
			sd, wd := r.find("Deployment", server), r.find("Deployment", worker)
			if sd == nil || wd == nil {
				t.Fatal("missing server or worker Deployment")
			}
			if get(sd, "spec", "replicas") != float64(1) || str(sd, "spec", "strategy", "type") != "Recreate" {
				t.Error("server is not one replica with Recreate")
			}
			sc := list(sd, "spec", "template", "spec", "containers")[0]
			wc := list(wd, "spec", "template", "spec", "containers")[0]
			senv, wenv := containerEnv(r, sc), containerEnv(r, wc)
			if senv["MEDIAVAULT_MEDIA_ROOTS"] == "" || senv["MEDIAVAULT_MEDIA_ROOTS"] != wenv["MEDIAVAULT_MEDIA_ROOTS"] {
				t.Errorf("media roots differ: server %q, worker %q", senv["MEDIAVAULT_MEDIA_ROOTS"], wenv["MEDIAVAULT_MEDIA_ROOTS"])
			}
			mounts := func(c any) map[string]string {
				m := map[string]string{}
				for _, vm := range list(c, "volumeMounts") {
					if strings.HasPrefix(str(vm, "name"), "media-") {
						if get(vm, "readOnly") != true {
							t.Errorf("media mount %s is writable", str(vm, "mountPath"))
						}
						m[str(vm, "name")] = str(vm, "mountPath")
					}
				}
				return m
			}
			sm, wm := mounts(sc), mounts(wc)
			if fmt.Sprint(sm) != fmt.Sprint(wm) || len(sm) == 0 {
				t.Errorf("media mounts differ: server %v, worker %v", sm, wm)
			}
			for _, root := range strings.Split(senv["MEDIAVAULT_MEDIA_ROOTS"], ",") {
				_, path, _ := strings.Cut(root, "=")
				if !slices.Contains(mapValues(sm), path) {
					t.Errorf("root %s is not mounted", root)
				}
			}
			if !strings.HasPrefix(senv["MEDIAVAULT_MEDIA_URL"], "http://"+worker+"."+namespace+".svc:") {
				t.Errorf("MEDIAVAULT_MEDIA_URL = %q", senv["MEDIAVAULT_MEDIA_URL"])
			}
			for _, probe := range []string{"startupProbe", "livenessProbe", "readinessProbe"} {
				if p := str(sc, probe, "httpGet", "path"); p != "/api/v1/healthz" {
					t.Errorf("server %s path %q", probe, p)
				}
				if p := str(wc, probe, "httpGet", "path"); p != "/healthz" {
					t.Errorf("worker %s path %q", probe, p)
				}
			}
			for _, v := range list(wd, "spec", "template", "spec", "volumes") {
				if get(v, "secret") != nil {
					t.Errorf("the worker mounts a secret")
				}
			}
			ws := mapOf(wd, "spec", "template", "spec")
			gpu := get(wc, "resources", "limits", "nvidia.com/gpu")
			switch name {
			case "default":
				if wenv["MEDIAVAULT_MEDIA_HWACCEL"] != "none" || get(ws, "runtimeClassName") != nil || gpu != nil {
					t.Errorf("no-GPU worker: hwaccel %q, runtimeClass %v, gpu %v", wenv["MEDIAVAULT_MEDIA_HWACCEL"], get(ws, "runtimeClassName"), gpu)
				}
				if _, ok := wenv["NVIDIA_DRIVER_CAPABILITIES"]; ok {
					t.Error("no-GPU worker sets NVIDIA_DRIVER_CAPABILITIES")
				}
				if r.find("CronJob", server+"-backup") != nil {
					t.Error("backup is on by default")
				}
			case "gpu":
				if wenv["MEDIAVAULT_MEDIA_HWACCEL"] != "nvidia" || str(ws, "runtimeClassName") != "nvidia" || gpu != float64(1) ||
					wenv["NVIDIA_DRIVER_CAPABILITIES"] != "compute,video,utility" || wenv["MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES"] != "3" ||
					wenv["MEDIAVAULT_MEDIA_NVENC_PRESET"] != "p5" || str(ws, "nodeSelector", "nvidia.com/gpu.present") != "true" ||
					len(list(ws, "tolerations")) != 1 || get(wd, "spec", "strategy", "rollingUpdate", "maxSurge") != float64(0) {
					t.Errorf("GPU worker wiring: env %v, spec %v", wenv, ws)
				}
			case "full":
				checkFull(t, r, senv, wenv, sd, wd)
			}
		})
	}
}

func mapValues(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func checkFull(t *testing.T, r render, senv, wenv map[string]string, sd, wd obj) {
	t.Helper()
	server := release + "-mediavault"
	want := map[string]string{
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE":        "/run/secrets/mediavault/oidc/oidc-client-secret",
		"MEDIAVAULT_URL_SIGNING_KEY_FILE":           "/run/secrets/mediavault/url-signing/url-signing-key",
		"MEDIAVAULT_TRUSTED_PROXIES":                "10.244.0.0/16,192.168.10.5,127.0.0.1",
		"MEDIAVAULT_PUBLIC_URL":                     "https://media.example.com",
		"SSL_CERT_DIR":                              "/etc/mediavault/ca",
		"MEDIAVAULT_AUTH_KEY_FILE":                  "/run/secrets/mediavault/auth/auth-key",
		"MEDIAVAULT_SMTP_ADDR":                      "smtp.example.com:465",
		"MEDIAVAULT_SMTP_FROM":                      "MediaVault <media@example.com>",
		"MEDIAVAULT_SMTP_USERNAME":                  "media@example.com",
		"MEDIAVAULT_SMTP_PASSWORD_FILE":             "/run/secrets/mediavault/smtp/smtp-password",
		"MEDIAVAULT_SMTP_TLS":                       "tls",
		"MEDIAVAULT_SMTP_CA_FILE":                   "/run/secrets/mediavault/smtp-ca/ca.crt",
		"MEDIAVAULT_APPLE_APP_IDS":                  "ABCDE12345.com.example.cuemark,ABCDE12345.com.example.cuemark.tv",
		"MEDIAVAULT_VIDEO_WATCH":                    "poll",
		"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL":      "2m30s",
		"MEDIAVAULT_VIDEO_WATCH_QUIET":              "45s",
		"MEDIAVAULT_VIDEO_WATCH_MAX_DIRS":           "10000000",
		"MEDIAVAULT_VIDEO_SCAN_INTERVAL":            "12h",
		"MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE":       "72h",
		"MEDIAVAULT_VIDEO_DOWNLOADS":                "true",
		"MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS":         "low,highest",
		"MEDIAVAULT_VIDEO_DOWNLOADS_LOSSY_HDR":      "false",
		"MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE": "50",
		"MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME":       "336h",
	}
	for k, v := range want {
		if senv[k] != v {
			t.Errorf("server %s = %q, want %q", k, senv[k], v)
		}
	}
	wantW := map[string]string{
		"MEDIAVAULT_MEDIA_MAX_CONCURRENT":          "3",
		"MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES":       "2147483648",
		"MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES": "8589934592",
		"MEDIAVAULT_MEDIA_HWACCEL":                 "auto",
		"MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS":       "4",
		"GOMEMLIMIT":                               "11596411699",
	}
	for k, v := range wantW {
		if wenv[k] != v {
			t.Errorf("worker %s = %q, want %q", k, wenv[k], v)
		}
	}
	sc := list(sd, "spec", "template", "spec", "containers")[0]
	mounted := map[string]bool{}
	for _, vm := range list(sc, "volumeMounts") {
		mounted[str(vm, "mountPath")] = true
	}
	for _, f := range []string{senv["MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"], senv["MEDIAVAULT_URL_SIGNING_KEY_FILE"],
		senv["MEDIAVAULT_AUTH_KEY_FILE"], senv["MEDIAVAULT_SMTP_PASSWORD_FILE"], senv["MEDIAVAULT_SMTP_CA_FILE"]} {
		if !mounted[filepath.Dir(f)] {
			t.Errorf("%s is not on a mounted volume", f)
		}
	}
	if img := str(sc, "image"); !strings.Contains(img, "@sha256:") {
		t.Errorf("server image %q is not by digest", img)
	}
	// NFS and hostPath roots become a static PV + PVC; the pods keep PVCs.
	if pvs := r.all("PersistentVolume"); len(pvs) != 2 {
		t.Errorf("want 2 static PVs (nfs, hostPath), got %d", len(pvs))
	}
	// The backup job runs beside the server pod and mounts the same data claim.
	cj := r.find("CronJob", server+"-backup")
	if cj == nil {
		t.Fatal("no backup CronJob")
	}
	js := mapOf(cj, "spec", "jobTemplate", "spec", "template", "spec")
	terms := list(js, "affinity", "podAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
	if len(terms) != 1 || str(terms[0], "topologyKey") != "kubernetes.io/hostname" ||
		fmt.Sprint(mapOf(terms[0], "labelSelector", "matchLabels")) != fmt.Sprint(mapOf(sd, "spec", "selector", "matchLabels")) {
		t.Errorf("backup is not pinned to the server pod's node: %v", terms)
	}
	claim := func(spec map[string]any) string {
		for _, v := range list(spec, "volumes") {
			if str(v, "name") == "data" {
				return str(v, "persistentVolumeClaim", "claimName")
			}
		}
		return ""
	}
	if c := claim(mapOf(sd, "spec", "template", "spec")); c == "" || c != claim(js) {
		t.Errorf("backup data claim %q, server %q", claim(js), c)
	}
	for _, v := range list(js, "volumes") {
		if get(v, "secret") != nil {
			t.Errorf("the backup job mounts secret %s; it reads none", str(v, "name"))
		}
	}
	bc := list(js, "containers")[0]
	if args := fmt.Sprint(list(bc, "args")); args != "[backup --out /backup --keep 14]" {
		t.Errorf("backup args %s", args)
	}
	if str(js, "restartPolicy") != "Never" || str(cj, "spec", "concurrencyPolicy") != "Forbid" {
		t.Error("backup job may run twice at once")
	}
	if wd != nil && get(wd, "spec", "replicas") != float64(2) {
		t.Error("worker replicas not taken from values")
	}
	if ing := r.find("Ingress", server); ing == nil || str(ing, "spec", "tls", "0", "secretName") != "media-tls" {
		t.Error("ingress with TLS missing")
	}
	// The relay's egress: its CIDR on its ports, as the values give them.
	if !hasEgress(r, "198.51.100.25/32", 465) {
		t.Error("no egress rule to the SMTP relay on port 465")
	}
	// The API under a prefix, the app list at the host's root.
	if got := ingressPaths(r); fmt.Sprint(got) != "[/mediavault /.well-known/apple-app-site-association]" {
		t.Errorf("ingress paths %v", got)
	}
}

// hasEgress reports whether the server's policy lets it reach cidr on port.
func hasEgress(r render, cidr string, port int) bool {
	sp := r.find("NetworkPolicy", release+"-mediavault")
	for _, rule := range list(sp, "spec", "egress") {
		toOK, portOK := false, false
		for _, to := range list(rule, "to") {
			toOK = toOK || str(to, "ipBlock", "cidr") == cidr
		}
		for _, p := range list(rule, "ports") {
			portOK = portOK || get(p, "port") == float64(port)
		}
		if toOK && portOK {
			return true
		}
	}
	return false
}

// ingressPaths lists the server Ingress's paths, in order.
func ingressPaths(r render) []string {
	var out []string
	for _, p := range list(r.find("Ingress", release+"-mediavault"), "spec", "rules", "0", "http", "paths") {
		if str(p, "backend", "service", "name") != release+"-mediavault" || str(p, "backend", "service", "port", "name") != "http" {
			continue
		}
		out = append(out, str(p, "path"))
	}
	return out
}

func TestRequiredValues(t *testing.T) {
	tb := newToolbox(t)
	oidc := []string{"server.oidc.issuer=https://id.example.com"}
	smtp := []string{"server.smtp.addr=relay.example.com:587"}
	// Clipped, so each case's append below gets its own copy.
	smtpOK := slices.Clip([]string{smtp[0], "server.smtp.from=m@example.com", "networkPolicy.smtp.cidrs={198.51.100.0/24}"})
	cases := []struct {
		name   string
		values string
		set    []string
		want   string
	}{
		{"no media roots", "", nil, "media.roots: at least one media root is required"},
		{"issuer without client id", "default", oidc, "server.oidc.clientID: required when server.oidc.issuer is set"},
		{"issuer without public url", "default", append(oidc, "server.oidc.clientID=c"), "server.publicURL: required when server.oidc.issuer is set"},
		{"issuer without egress", "default", append(oidc, "server.oidc.clientID=c", "server.publicURL=https://m.example.com"), "networkPolicy.oidc.cidrs:"},
		{"root without source", "default", []string{"media.roots[1].name=tv"}, "media.roots[1] (tv): set exactly one of existingClaim, nfs or hostPath"},
		{"root with two sources", "default", []string{"media.roots[0].hostPath.path=/x"}, "media.roots[0] (films): set exactly one"},
		{"duplicate root", "default", []string{"media.roots[1].name=films", "media.roots[1].existingClaim=b"}, `root "films" is given twice`},
		{"bad root name", "default", []string{"media.roots[0].name=Films"}, "/media/roots/0/name"},
		{"ingress without host", "default", []string{"ingress.enabled=true"}, "ingress.host: required when ingress.enabled is true"},
		{"scratch below HLS minimum", "default", []string{"worker.scratch.sizeLimit=50Mi"}, "below the worker's minimum of 64Mi"},
		{"HLS total over scratch", "default", []string{"worker.config.hlsTotalScratchBytes=30Gi"}, "exceeds worker.scratch.sizeLimit"},
		{"unreadable memory limit", "default", []string{"server.resources.limits.memory=1.5Gi"}, `server.resources.limits.memory: cannot read "1.5Gi" as a size`},
		{"typo in a value", "default", []string{"worker.gpu.enable=true"}, "additional properties 'enable' not allowed"},
		{"bad preset", "default", []string{"worker.config.nvencPreset=p9"}, "/worker/config/nvencPreset"},
		{"unknown GPU vendor", "default", []string{"worker.gpu.vendor=apple"}, "/worker/gpu/vendor"},
		{"videotoolbox in a cluster", "default", []string{"worker.config.hwaccel=videotoolbox"}, "/worker/config/hwaccel"},
		{"vaapi on NVIDIA", "default", []string{"json:worker.gpu.enabled=true", "worker.config.hwaccel=vaapi"}, "worker.config.hwaccel: vaapi is for worker.gpu.vendor intel or amd"},
		{"nvidia on Intel", "default", []string{"json:worker.gpu.enabled=true", "worker.gpu.vendor=intel", "worker.config.hwaccel=nvidia"}, "worker.config.hwaccel: nvidia needs an NVIDIA GPU, but worker.gpu.vendor is intel"},
		{"VA-API device not a render node", "default", []string{"worker.config.vaapiDevice=/dev/dri/card0"}, "/worker/config/vaapiDevice"},
		{"render group not a number", "default", []string{`json:worker.gpu.supplementalGroups=["render"]`}, "/worker/gpu/supplementalGroups/0"},
		{"render group root", "default", []string{`json:worker.gpu.supplementalGroups=[0]`}, "/worker/gpu/supplementalGroups/0"},
		// Downloads.
		{"download lifetime too short", "default", []string{"server.downloads.lifetime=30m"}, `server.downloads.lifetime: "30m": want 1h to 8760h`},
		{"download lifetime too long", "default", []string{"server.downloads.lifetime=9000h"}, "want 1h to 8760h"},
		{"unknown download level", "default", []string{"server.downloads.levels={ultra}"}, "/server/downloads/levels/0"},
		{"download limit zero", "default", []string{"server.downloads.maxPerDevice=0"}, "/server/downloads/maxPerDevice"},
		{"download jobs over the bound", "default", []string{"worker.config.maxDownloadJobs=2000"}, "/worker/config/maxDownloadJobs"},
		{"download encodes over the bound", "default", []string{"json:worker.config.maxDownloadEncodes=17"}, "/worker/config/maxDownloadEncodes"},
		{"download preset unknown", "default", []string{"worker.config.downloadX265Preset=placebo"}, "/worker/config/downloadX265Preset"},
		{"download CRF over 51", "default", []string{"json:worker.config.downloadCRFLow=52"}, "/worker/config/downloadCRFLow"},
		{"download max rate too low", "default", []string{"json:worker.config.downloadMaxRateHigh=999999"}, "/worker/config/downloadMaxRateHigh"},
		// --set types 300000000 as an integer, which the schema's range
		// refuses; a string passes the schema's digits-only pattern and the
		// template refuses its value.
		{"download max rate integer too high", "default", []string{"worker.config.downloadMaxRateMedium=300000000"}, "/worker/config/downloadMaxRateMedium"},
		{"download max rate string too high", "default", []string{`json:worker.config.downloadMaxRateMedium="300000000"`}, "worker.config.downloadMaxRateMedium: 300000000 is not bits per second"},
		{"download cache under 64Mi", "default", []string{"worker.config.downloadCacheBytes=1Mi"}, "worker.config.downloadCacheBytes: 0 or at least 64Mi"},
		{"download cache over scratch", "default", []string{"worker.config.downloadCacheBytes=10Gi"}, "worker.config.downloadCacheBytes: 10737418240 bytes with hlsTotalScratchBytes"},
		{"plain http public url", "default", []string{"server.publicURL=http://media.example.com"}, "/server/publicURL"},
		{"short digest", "default", []string{"worker.image.digest=sha256:abc"}, "/worker/image/digest"},
		// Phase 6: email sign-in, the auth key, the app list, the watcher.
		{"smtp without from", "default", smtp[:1], "server.smtp.from: required when server.smtp.addr is set"},
		{"smtp from not an address", "default", append(smtp, "server.smtp.from=nobody"), `server.smtp.from: "nobody" is not an email address`},
		{"smtp from with a newline", "default", append(smtp[:1], `json:server.smtp.from="a@b.example\nBcc: x@y.example"`), "/server/smtp/from"},
		{"smtp user without password", "default", append(smtpOK, "server.smtp.username=u"), "server.smtp.username and server.smtp.password.existingSecret go together"},
		{"smtp password without user", "default", append(smtpOK, "server.smtp.password.existingSecret=s"), "go together"},
		{"smtp without egress", "default", append(smtp, "server.smtp.from=m@example.com"), "networkPolicy.smtp.cidrs: the server may reach nothing"},
		{"smtp port not allowed", "default", []string{"server.smtp.addr=relay.example.com:2525", "server.smtp.from=m@example.com", "networkPolicy.smtp.cidrs={198.51.100.0/24}"}, "networkPolicy.smtp.ports: the relay's port 2525"},
		{"smtp addr without port", "default", []string{"server.smtp.addr=relay.example.com"}, "/server/smtp/addr"},
		{"smtp plain text", "default", append(smtpOK, "server.smtp.tls=none"), "/server/smtp/tls"},
		{"smtp from without addr", "default", []string{"server.smtp.from=m@example.com"}, "server.smtp.from: set without server.smtp.addr"},
		{"smtp user without addr", "default", []string{"server.smtp.username=u"}, "server.smtp.username: set without server.smtp.addr"},
		{"smtp ca without addr", "default", []string{"server.smtp.caBundle.configMap=ca"}, "server.smtp.caBundle.configMap: set without server.smtp.addr"},
		{"smtp block null", "default", []string{"json:server.smtp=null"}, "smtp"},
		{"smtp password null", "default", []string{"json:server.smtp.password=null"}, "password"},
		{"auth key null", "default", []string{"json:server.authKey=null"}, "authKey"},
		{"auth key without key name", "default", []string{"server.authKey.existingSecret=a", "server.authKey.key="}, "/server/authKey/key"},
		{"apple id lower-case team", "default", []string{"server.appleAppIds={abcde12345.com.example.app}"}, "/server/appleAppIds/0"},
		{"apple id without bundle", "default", []string{"server.appleAppIds={ABCDE12345.app}"}, "/server/appleAppIds/0"},
		{"watch mode", "default", []string{"server.watch.mode=inotify"}, "/server/watch/mode"},
		{"watch block null", "default", []string{"json:server.watch=null"}, "watch"},
		{"poll interval not a duration", "default", []string{"server.watch.pollInterval=60"}, "/server/watch/pollInterval"},
		{"poll interval below 1s", "default", []string{"server.watch.pollInterval=999ms"}, `server.watch.pollInterval: "999ms" is below the server's minimum of 1s`},
		{"poll interval 0", "default", []string{"server.watch.pollInterval=0"}, "below the server's minimum of 1s"},
		{"quiet over 1h", "default", []string{"server.watch.quiet=1h0m1s"}, `server.watch.quiet: "1h0m1s" is over the server's maximum of 1h`},
		{"quiet negative", "default", []string{"server.watch.quiet=-1s"}, "/server/watch/quiet"},
		{"scan interval below 1m", "default", []string{"server.scanInterval=59s"}, `server.scanInterval: "59s": want 0 (off) or at least 1m`},
		{"scan interval overflows", "default", []string{"server.scanInterval=3000000h"}, "too long a duration"},
		{"missing grace over 30 days", "default", []string{"server.scanMissingGrace=721h"}, `server.scanMissingGrace: "721h" is over the server's maximum of 720h`},
		{"max dirs over the cap", "default", []string{"server.watch.maxDirs=10000001"}, "/server/watch/maxDirs"},
		{"max dirs negative", "default", []string{"server.watch.maxDirs=-1"}, "/server/watch/maxDirs"},
		// External Postgres.
		{"postgres without secret", "default", []string{"database.type=postgres", "networkPolicy.postgres.cidrs={10.0.0.5/32}"}, "database.postgres.url.existingSecret: required when database.type is postgres"},
		{"postgres without egress", "default", []string{"database.type=postgres", "database.postgres.url.existingSecret=pg"}, "networkPolicy.postgres: the server may reach nothing"},
		{"postgres backup without egress", "default", []string{"database.type=postgres", "database.postgres.url.existingSecret=pg", "backup.enabled=true",
			`json:networkPolicy.extraEgress=[{"to":[{"ipBlock":{"cidr":"10.0.0.0/8"}}],"ports":[{"port":5432}]}]`}, "networkPolicy.postgres: the backup job may reach nothing"},
		{"postgres secret with sqlite", "default", []string{"database.postgres.url.existingSecret=pg"}, "database.postgres.url.existingSecret: set without database.type postgres"},
		{"unknown database", "default", []string{"database.type=mysql"}, "/database/type"},
		{"postgres cidr not a cidr", "default", []string{"database.type=postgres", "database.postgres.url.existingSecret=pg", "networkPolicy.postgres.cidrs={db.example.com}"}, "/networkPolicy/postgres/cidrs/0"},
		{"database null", "default", []string{"json:database=null"}, "database"},
		{"pqc unknown", "default", []string{"database.postgres.pqc=always"}, "/database/postgres/pqc"},
		{"pqc require with sqlite", "default", []string{"database.postgres.pqc=require"}, "database.postgres.pqc: require without database.type postgres"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, stderr, err := tb.sh(templateCmd(c.values, c.set...))
			if err == nil {
				t.Fatalf("render succeeded; want an error containing %q", c.want)
			}
			if !strings.Contains(stderr, c.want) {
				t.Errorf("error does not contain %q:\n%s", c.want, stderr)
			}
		})
	}
}

// TestPostgresValues: with database.type postgres the server and the backup
// job read the URL from the mounted Secret, the server reaches the database
// by its policy, and the backup job reaches DNS and the database only.
func TestPostgresValues(t *testing.T) {
	tb := newToolbox(t)
	r := tb.render(t, "postgres")
	server := release + "-mediavault"
	env := serverEnv(t, r)
	if env["MEDIAVAULT_DATABASE"] != "postgres" || env["MEDIAVAULT_POSTGRES_URL_FILE"] != "/run/secrets/mediavault/postgres/postgres-url" || env["MEDIAVAULT_POSTGRES_PQC"] != "require" {
		t.Errorf("server database env %q, %q, %q", env["MEDIAVAULT_DATABASE"], env["MEDIAVAULT_POSTGRES_URL_FILE"], env["MEDIAVAULT_POSTGRES_PQC"])
	}
	secretAt := func(spec map[string]any, c any) string {
		for _, v := range list(spec, "volumes") {
			if str(v, "name") != "postgres-url" {
				continue
			}
			if str(v, "secret", "secretName") != "mediavault-postgres" || str(v, "secret", "items", "0", "key") != "url" ||
				str(v, "secret", "items", "0", "path") != "postgres-url" {
				t.Errorf("postgres-url volume %v", v)
			}
			for _, m := range list(c, "volumeMounts") {
				if str(m, "name") == "postgres-url" && get(m, "readOnly") == true {
					return str(m, "mountPath")
				}
			}
		}
		return ""
	}
	ss := mapOf(r.find("Deployment", server), "spec", "template", "spec")
	if at := secretAt(ss, list(ss, "containers")[0]); at != "/run/secrets/mediavault/postgres" {
		t.Errorf("server mounts the URL at %q", at)
	}
	cj := r.find("CronJob", server+"-backup")
	js := mapOf(cj, "spec", "jobTemplate", "spec", "template", "spec")
	bc := list(js, "containers")[0]
	if at := secretAt(js, bc); at != "/run/secrets/mediavault/postgres" {
		t.Errorf("backup job mounts the URL at %q", at)
	}
	if e := containerEnv(r, bc); e["MEDIAVAULT_DATABASE"] != "postgres" {
		t.Errorf("backup job database %q", e["MEDIAVAULT_DATABASE"])
	}
	if !hasEgress(r, "10.20.0.15/32", 5432) {
		t.Error("no server egress rule to the database")
	}
	bp := r.find("NetworkPolicy", server+"-backup")
	if bp == nil {
		t.Fatal("no backup NetworkPolicy")
	}
	if in := get(bp, "spec", "ingress"); in == nil || len(list(bp, "spec", "ingress")) != 0 {
		t.Errorf("backup policy ingress %v", in)
	}
	eg := list(bp, "spec", "egress")
	if len(eg) != 2 {
		t.Fatalf("backup policy: want DNS and the database, got %v", eg)
	}
	db := eg[1]
	if str(db, "to", "0", "ipBlock", "cidr") != "10.20.0.15/32" || str(db, "to", "1", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name") != "db" ||
		fmt.Sprint(list(db, "ports")) != "[map[port:5432 protocol:TCP]]" {
		t.Errorf("backup policy database rule %v", db)
	}
	if str(bp, "spec", "podSelector", "matchLabels", "app.kubernetes.io/component") != "backup" {
		t.Errorf("backup policy selects %v", mapOf(bp, "spec", "podSelector", "matchLabels"))
	}
	// SQLite (the default) renders no database URL and no backup policy.
	d := tb.render(t, "default", "backup.enabled=true")
	if e := serverEnv(t, d); e["MEDIAVAULT_DATABASE"] != "sqlite" || e["MEDIAVAULT_POSTGRES_URL_FILE"] != "" || e["MEDIAVAULT_POSTGRES_PQC"] != "" {
		t.Errorf("default database env %q, %q", e["MEDIAVAULT_DATABASE"], e["MEDIAVAULT_POSTGRES_URL_FILE"])
	}
	if d.find("NetworkPolicy", server+"-backup") != nil {
		t.Error("a SQLite install renders a backup NetworkPolicy")
	}
}

// serverEnv is the server container's environment in a render.
func serverEnv(t *testing.T, r render) map[string]string {
	t.Helper()
	sd := r.find("Deployment", release+"-mediavault")
	if sd == nil {
		t.Fatal("no server Deployment")
	}
	return containerEnv(r, list(sd, "spec", "template", "spec", "containers")[0])
}

// TestSignInAndWatchValues: the phase 6 values render as the server reads
// them, the SMTP egress follows the relay, and the Ingress routes the
// apple-app-site-association path only when a prefix would miss it.
func TestSignInAndWatchValues(t *testing.T) {
	tb := newToolbox(t)
	relay := []string{"server.smtp.addr=relay.example.com:587", "server.smtp.from=m@example.com"}

	t.Run("smtp egress", func(t *testing.T) {
		r := tb.render(t, "default", append(relay, "networkPolicy.smtp.cidrs={198.51.100.7/32}")...)
		if !hasEgress(r, "198.51.100.7/32", 587) {
			t.Error("no egress rule to the relay")
		}
		env := serverEnv(t, r)
		if env["MEDIAVAULT_SMTP_ADDR"] != "relay.example.com:587" || env["MEDIAVAULT_SMTP_FROM"] != "m@example.com" ||
			env["MEDIAVAULT_SMTP_PASSWORD_FILE"] != "" || env["MEDIAVAULT_SMTP_CA_FILE"] != "" || env["MEDIAVAULT_SMTP_TLS"] != "" {
			t.Errorf("smtp env %v", env)
		}
	})
	t.Run("smtp through extraEgress", func(t *testing.T) {
		tb.render(t, "default", append(relay,
			`json:networkPolicy.extraEgress=[{"to":[{"ipBlock":{"cidr":"10.0.0.0/8"}}],"ports":[{"port":587}]}]`)...)
	})
	t.Run("smtp without the server's policy", func(t *testing.T) {
		r := tb.render(t, "default", append(relay, "networkPolicy.enabled=false")...)
		if r.find("NetworkPolicy", release+"-mediavault") != nil {
			t.Error("server policy rendered with networkPolicy.enabled=false")
		}
	})
	t.Run("defaults and zeros", func(t *testing.T) {
		env := serverEnv(t, tb.render(t, "default", "server.watch.quiet=0", "server.scanInterval=0", "server.watch.maxDirs=0", "server.scanMissingGrace=0",
			"server.watch.mode=off", "server.watch.pollInterval=1s"))
		for k, v := range map[string]string{"MEDIAVAULT_VIDEO_WATCH_QUIET": "0", "MEDIAVAULT_VIDEO_SCAN_INTERVAL": "0", "MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE": "0", "MEDIAVAULT_VIDEO_WATCH_MAX_DIRS": "0",
			"MEDIAVAULT_VIDEO_WATCH": "off", "MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "1s", "MEDIAVAULT_AUTH_KEY_FILE": "", "MEDIAVAULT_APPLE_APP_IDS": ""} {
			if env[k] != v {
				t.Errorf("%s = %q, want %q", k, env[k], v)
			}
		}
	})
	t.Run("null leaves", func(t *testing.T) {
		for _, p := range []string{"server.smtp.addr", "server.smtp.from", "server.smtp.tls", "server.appleAppIds", "server.watch.mode",
			"server.watch.pollInterval", "server.watch.quiet", "server.watch.maxDirs", "server.scanInterval", "server.scanMissingGrace"} {
			r := tb.render(t, "default", "json:"+p+"=null")
			for _, bad := range []string{"<nil>", "<no value>", "%!"} {
				if strings.Contains(r.yaml, bad) {
					t.Errorf("%s=null renders %q", p, bad)
				}
			}
		}
	})
	t.Run("ingress", func(t *testing.T) {
		ing := []string{"ingress.enabled=true", "ingress.host=m.example.com"}
		apps := "server.appleAppIds={ABCDE12345.com.example.app}"
		for _, c := range []struct {
			set  []string
			want string
		}{
			{ing, "[/]"},
			{append(ing, apps), "[/]"},
			{append(ing, apps, "ingress.pathType=ImplementationSpecific"), "[/]"},
			{append(ing, apps, "ingress.pathType=Exact"), "[/ /.well-known/apple-app-site-association]"},
			{append(ing, apps, "ingress.path=/media"), "[/media /.well-known/apple-app-site-association]"},
			{append(ing, "ingress.path=/media"), "[/media]"},
		} {
			if got := fmt.Sprint(ingressPaths(tb.render(t, "default", c.set...))); got != c.want {
				t.Errorf("%v: paths %s, want %s", c.set, got, c.want)
			}
		}
	})
}

// TestServerAcceptsRenderedConfig: the server's configuration loader takes
// what each scenario renders, with the mounted files stood in for, so a
// value the chart lets through does not crash-loop the pod.
func TestServerAcceptsRenderedConfig(t *testing.T) {
	tb := newToolbox(t)
	for _, name := range scenarios {
		t.Run(name, func(t *testing.T) {
			env := serverEnv(t, tb.render(t, name))
			dir := t.TempDir()
			for k, v := range env {
				if !strings.HasPrefix(v, "/run/secrets/mediavault/") {
					continue
				}
				f := filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(v, "/run/secrets/mediavault/"), "/", "_"))
				if err := os.WriteFile(f, []byte(strings.Repeat("k", 48)+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				env[k] = f
			}
			env["MEDIAVAULT_DATA_DIR"] = filepath.Join(dir, "data")
			if _, err := config.LoadServer(func(k string) string { return env[k] }); err != nil {
				t.Errorf("the server refuses the %s render's configuration: %v", name, err)
			}
		})
	}
}
