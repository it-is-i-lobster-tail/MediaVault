package edgenode

import (
	"errors"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// goodEnv is a complete S3 configuration with its key files.
func goodEnv(t *testing.T) (env []string, access, secretKey string) {
	t.Helper()
	dir := t.TempDir()
	access, secretKey = "GK7Q9ZW3XJ58VB2NM4", "Zq8Wv3Jx9Lk2Pm5Rt7Yb4Nc6Hd1Fg0Q"
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return []string{
		"PATH=/bin",
		"MEDIAVAULT_EDGE_CORE_URL=https://media.example",
		"MEDIAVAULT_EDGE_CORE_ADDR=10.0.0.1:443",
		"MEDIAVAULT_DATA_DIR=" + filepath.Join(dir, "data"),
		"MEDIAVAULT_EDGE_HOT_DIR=" + filepath.Join(dir, "hot"),
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=1000000",
		"MEDIAVAULT_S3_ENDPOINT=http://garage:3900",
		"MEDIAVAULT_S3_REGION=garage",
		"MEDIAVAULT_S3_BUCKET=edge-cold",
		"MEDIAVAULT_S3_ACCESS_KEY_FILE=" + write("access", access),
		"MEDIAVAULT_S3_SECRET_KEY_FILE=" + write("secret", secretKey),
	}, access, secretKey
}

func settingVars(err error) []string {
	var out []string
	for _, e := range flatten(err) {
		var se *SettingError
		if errors.As(e, &se) {
			out = append(out, se.Var)
		} else {
			out = append(out, "?"+e.Error())
		}
	}
	return out
}

func TestSettingsGood(t *testing.T) {
	env, _, _ := goodEnv(t)
	s, err := LoadSettings(env)
	if err != nil {
		t.Fatal(err)
	}
	if s.CoreName != "media.example" || s.CoreURL != "https://media.example" || s.Cold.Client == nil || s.Cold.Bucket != "edge-cold" || s.Listen != ":8080" {
		t.Fatalf("%+v", s)
	}
}

// TestSettingsRefuseOriginSecrets: a key file, a Postgres URL or any other
// setting of the core stops the edge, each named, all at once.
func TestSettingsRefuseOriginSecrets(t *testing.T) {
	env, _, _ := goodEnv(t)
	others := []string{
		"MEDIAVAULT_KEY_FILE", "MEDIAVAULT_POSTGRES_URL_FILE", "MEDIAVAULT_POSTGRES_URL", "MEDIAVAULT_DATABASE",
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE", "MEDIAVAULT_SMTP_PASSWORD_FILE", "MEDIAVAULT_URL_SIGNING_KEY_FILE",
		"MEDIAVAULT_AUTH_KEY_FILE", "MEDIAVAULT_MEDIA_ROOTS",
	}
	for _, k := range others {
		env = append(env, k+"=/run/secrets/x")
	}
	_, err := LoadSettings(env)
	got := strings.Join(settingVars(err), " ")
	for _, k := range others {
		if !strings.Contains(got, k) {
			t.Errorf("%s not refused: %s", k, got)
		}
	}
	// An empty value is unset, as in the core's settings.
	env2, _, _ := goodEnv(t)
	if _, err := LoadSettings(append(env2, "MEDIAVAULT_KEY_FILE=")); err != nil {
		t.Fatal(err)
	}
}

// TestSettingsEveryProblemAtOnce: one error per variable, all reported.
func TestSettingsEveryProblemAtOnce(t *testing.T) {
	_, err := LoadSettings([]string{
		"MEDIAVAULT_EDGE_CORE_URL=http://media.example/path",
		"MEDIAVAULT_EDGE_CORE_ADDR=nohost",
		"MEDIAVAULT_EDGE_HOT_DIR=relative",
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=-1",
		"MEDIAVAULT_LISTEN=:http",
		"MEDIAVAULT_LOG_LEVEL=loud",
		"MEDIAVAULT_TRUSTED_PROXIES=nonsense",
	})
	want := []string{
		"MEDIAVAULT_EDGE_CORE_URL", "MEDIAVAULT_EDGE_CORE_ADDR", "MEDIAVAULT_DATA_DIR", "MEDIAVAULT_EDGE_HOT_DIR",
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES", "MEDIAVAULT_S3_ENDPOINT", "MEDIAVAULT_S3_REGION", "MEDIAVAULT_S3_BUCKET",
		"MEDIAVAULT_S3_ACCESS_KEY_FILE", "MEDIAVAULT_S3_SECRET_KEY_FILE", "MEDIAVAULT_LISTEN", "MEDIAVAULT_TRUSTED_PROXIES",
		"MEDIAVAULT_LOG_LEVEL",
	}
	got := settingVars(err)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	// The hot directory's error says why a volume root is refused.
	_, err = LoadSettings(nil)
	if !strings.Contains(err.Error(), "lost+found") {
		t.Fatal("the hot directory's message does not explain a directory of its own")
	}
}

// TestSettingsDirsApart: the data, hot and cold directories never nest.
func TestSettingsDirsApart(t *testing.T) {
	env, _, _ := goodEnv(t)
	data := filepath.Join(t.TempDir(), "data")
	env = append(env, "MEDIAVAULT_DATA_DIR="+data, "MEDIAVAULT_EDGE_HOT_DIR="+filepath.Join(data, "hot"))
	if _, err := LoadSettings(env); err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_EDGE_HOT_DIR") {
		t.Fatalf("nested directories accepted: %v", err)
	}
}

func TestSettingsNeverPrinted(t *testing.T) {
	env, access, secretKey := goodEnv(t)
	s, err := LoadSettings(env)
	if err != nil {
		t.Fatal(err)
	}
	secrettest.NeverPrinted(t, "settings", s, []byte(access), []byte(secretKey))
	secrettest.NeverPrinted(t, "secret", newSecret(secretKey), []byte(secretKey))
}

// allowedImports are the only packages of this module the edge mode may
// use: it never links the account directory, the database or a product.
var allowedImports = map[string]bool{
	"github.com/it-is-i-lobster-tail/mediavault/core/edge":             true,
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore":      true,
	"github.com/it-is-i-lobster-tail/mediavault/core/vault":            true,
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen": true,
	// The one logger every binary writes with (standard library only).
	"github.com/it-is-i-lobster-tail/mediavault/core/logging": true,
}

// TestImports reads the imports of every non-test file of this package
// and, through them, of every package of this module it builds with:
// standard library and the allowed packages (and what they bring) only,
// never core/auth, core/db, core/access or a product. It reads sources,
// not the go command, so it runs wherever the tests do.
func TestImports(t *testing.T) {
	const module = "github.com/it-is-i-lobster-tail/mediavault/"
	fset := token.NewFileSet()
	imports := func(dir string) []string {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		var out []string
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, im := range af.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				out = append(out, p)
			}
		}
		if len(files) == 0 {
			t.Fatalf("no Go files in %s", dir)
		}
		return out
	}
	for _, p := range imports(".") {
		if first, _, _ := strings.Cut(p, "/"); strings.Contains(first, ".") && !allowedImports[p] {
			t.Errorf("edgenode imports %s", p)
		}
	}
	seen := map[string]bool{}
	queue := []string{module + "core/edgenode"}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		rest, ok := strings.CutPrefix(p, module)
		if !ok || seen[p] {
			continue
		}
		seen[p] = true
		if !allowedImports[p] && rest != "core/edgenode" {
			t.Errorf("the edge mode builds with %s", p)
			continue
		}
		queue = append(queue, imports(filepath.Join("..", "..", filepath.FromSlash(rest)))...)
	}
	if len(seen) < 2 {
		t.Fatal("the walk found no package of the module")
	}
}
