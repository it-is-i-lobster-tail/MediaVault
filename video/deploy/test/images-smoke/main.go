// Command images-smoke is the test-only driver of deploy/test/images-smoke.sh
// and deploy/test/kind.sh: it runs the fake OIDC issuer of the e2e suite,
// plays the user's browser, and drives the MediaVault and mediavault-media images
// through the real mediavaultctl (the one shipped in the MediaVault image).
// Never shipped.
//
// Without a subcommand it is the docker smoke: it shares the MediaVault
// container's network namespace, so the issuer, MediaVault and mediavaultctl's
// loopback callback all live on 127.0.0.1. The subcommands serve the
// cluster test (cluster.go, netcheck.go):
//
//	images-smoke cluster ...   the smoke against an installed chart
//	images-smoke issuer ...    the fake issuer behind TLS, as a pod
//	images-smoke gencert ...   a CA and the issuer's certificate
//	images-smoke probe ...     network reachability checks
//	images-smoke listen ADDR   an HTTP server answering 200
//	images-smoke ls DIR        list a directory
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
)

// adminSubject is the OIDC subject the script pre-links to an admin with
// `mediavault user create`.
const adminSubject = "smoke-admin"

func main() {
	if len(os.Args) > 1 {
		if cmd, ok := subcommands[os.Args[1]]; ok {
			if err := cmd(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "images-smoke %s: FAIL: %v\n", os.Args[1], err)
				os.Exit(1)
			}
			return
		}
	}
	shared := flag.String("shared", "/shared", "directory shared with the script: issuer-url and oidc-secret are written here")
	server := flag.String("server", "http://127.0.0.1:8080", "MediaVault base URL")
	ctl := flag.String("ctl", "mediavaultctl", "mediavaultctl binary")
	wait := flag.Duration("wait", 2*time.Minute, "how long to wait for MediaVault")
	flag.Parse()
	if err := run(*shared, *server, *ctl, *wait); err != nil {
		fmt.Fprintln(os.Stderr, "images-smoke: FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("images-smoke: PASS")
}

func run(shared, server, ctlBin string, wait time.Duration) error {
	is := oidctest.New()
	defer is.Close()
	is.ClientSecret = "smoke-" + fmt.Sprint(time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(shared, "oidc-secret"), []byte(is.ClientSecret+"\n"), 0o600); err != nil {
		return err
	}
	// Written last and renamed into place: the script starts MediaVault once
	// it sees this file.
	tmp := filepath.Join(shared, ".issuer-url")
	if err := os.WriteFile(tmp, []byte(is.URL+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(shared, "issuer-url")); err != nil {
		return err
	}
	logf("issuer at %s; waiting for MediaVault at %s", is.URL, server)
	if err := waitHealthy(server+"/api/v1/healthz", wait); err != nil {
		return err
	}

	home, err := os.MkdirTemp("", "smoke-home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	c := &ctl{bin: ctlBin, env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "cfg"), "MEDIAVAULT_CTL_SERVER=" + server}}

	authorize := func(u string) (*url.URL, error) {
		is.SetIdentity(map[string]any{"sub": adminSubject, "name": "Smoke Admin"})
		return is.Authorize(u)
	}
	if err := c.login(authorize, http.DefaultClient); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	var me struct {
		IsAdmin bool `json:"is_admin"`
	}
	if err := c.json(&me, "whoami"); err != nil {
		return err
	}
	if !me.IsAdmin {
		return errors.New("the pre-created user is not an admin")
	}

	libIDs, err := c.createLibraries()
	if err != nil {
		return err
	}
	if err := c.scanAll(true); err != nil {
		return err
	}
	return c.browseAndPlay(libIDs["Codecs"])
}

// smokeLibraries are the libraries every smoke creates over the fixtures.
var smokeLibraries = []struct{ name, folder string }{{"Codecs", "fx:codecs"}, {"Movies", "fx:movies"}}

// createLibraries creates smokeLibraries and returns their IDs by name.
func (c *ctl) createLibraries() (map[string]string, error) {
	libIDs := map[string]string{}
	for _, l := range smokeLibraries {
		var lib struct {
			ID string `json:"id"`
		}
		if err := c.json(&lib, "admin", "libraries", "create", "--name", l.name, "--kind", "movies", "--folder", l.folder); err != nil {
			return nil, err
		}
		libIDs[l.name] = lib.ID
	}
	return libIDs, nil
}

// scanAll scans each library (probes, keyframes and artwork from the
// worker) and fails on report entries other than the broken fixtures'. A
// first scan must add files and items; a rescan of unchanged files adds
// nothing but must still see them.
func (c *ctl) scanAll(first bool) error {
	for _, l := range smokeLibraries {
		var s struct {
			ID         string `json:"id"`
			State      string `json:"state"`
			FilesSeen  int    `json:"files_seen"`
			FilesAdded int    `json:"files_added"`
			ItemsAdded int    `json:"items_added"`
			Error      string `json:"error"`
		}
		start := time.Now()
		if err := c.json(&s, "admin", "scan", "start", "--wait", "--interval", "500ms", l.name); err != nil {
			return err
		}
		logf("scan %s: state=%s seen=%d added=%d items+%d in %s", l.name, s.State, s.FilesSeen, s.FilesAdded, s.ItemsAdded, time.Since(start).Round(time.Second))
		if s.State != "done" || s.FilesSeen == 0 || (first && (s.FilesAdded == 0 || s.ItemsAdded == 0)) {
			return fmt.Errorf("scan %s: %+v", l.name, s)
		}
		// A probe, keyframe or artwork failure is a report entry; on these
		// fixtures only the deliberately broken files may have one.
		out, err := c.run("--json", "admin", "scan", "entries", "--all", s.ID)
		if err != nil {
			return err
		}
		if err := checkEntries(l.name, out); err != nil {
			return fmt.Errorf("scan %s: %w", l.name, err)
		}
	}
	return nil
}

// browseAndPlay checks browsing, that the Codecs library yields direct,
// HLS copy and software transcode sessions, and plays everything.
func (c *ctl) browseAndPlay(codecsID string) error {
	// Browse, item details and every artwork ref (JPEGs the worker made).
	if out, err := c.run("check", "browse"); err != nil {
		return fmt.Errorf("check browse: %w\n%s", err, out)
	}

	// The decisions: at least one direct play, one HLS copy and one
	// software transcode, else the flows below would not cover them.
	modes, err := c.modes(codecsID, "h264-1080")
	if err != nil {
		return err
	}
	logf("h264-1080 decisions over Codecs: %v", modes)
	for _, m := range []string{"direct", "hls/copy", "hls/transcode/software"} {
		if modes[m] == 0 {
			return fmt.Errorf("no %s session among the Codecs items", m)
		}
	}

	// Every playable item with three profiles: direct play bytes, HLS copy
	// and transcode playlists, init and media segments (probed with the
	// tooling image's ffprobe), audio conversions, subtitles.
	start := time.Now()
	out, err := c.runTimeout(20*time.Minute, "check", "playback", "--profiles", "iphone,h264-1080,limited")
	logf("check playback (%s):\n%s", time.Since(start).Round(time.Second), tailLines(out, 40))
	if err != nil {
		return fmt.Errorf("check playback: %w", err)
	}
	return nil
}

// brokenOnPurpose are fixtures made to fail their probe.
var brokenOnPurpose = []string{"Corrupt Text", "Truncated", "Zero Bytes"}

// checkEntries prints a scan's report and fails on warning or error
// entries about files other than brokenOnPurpose.
func checkEntries(lib, out string) error {
	var r struct {
		Items []struct {
			Code     string `json:"code"`
			Severity string `json:"severity"`
			RelPath  string `json:"rel_path"`
			Message  string `json:"message"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		return fmt.Errorf("scan entries: %w", err)
	}
	var bad []string
	for _, e := range r.Items {
		logf("scan %s entry: %s %s %s: %s", lib, e.Severity, e.Code, e.RelPath, e.Message)
		if e.Severity == "info" || slices.ContainsFunc(brokenOnPurpose, func(b string) bool { return strings.Contains(e.RelPath, b) }) {
			continue
		}
		bad = append(bad, e.Code+" "+e.RelPath)
	}
	if len(bad) > 0 {
		return fmt.Errorf("report entries: %s", strings.Join(bad, "; "))
	}
	return nil
}

// modes plays every item of a library once with a profile and counts the
// decisions as mode/delivery/encoder.
func (c *ctl) modes(libID, profile string) (map[string]int, error) {
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := c.json(&page, "items", "--library", libID, "--all", "--limit", "200"); err != nil {
		return nil, err
	}
	n := map[string]int{}
	for _, it := range page.Items {
		out, err := c.run("--json", "play", "--device-profile", profile, it.ID)
		if err != nil {
			n["unplayable"]++
			continue
		}
		var ps struct {
			ID    string `json:"id"`
			Mode  string `json:"mode"`
			Video struct {
				Delivery string `json:"delivery"`
				Encoder  string `json:"encoder"`
			} `json:"video"`
		}
		if err := json.Unmarshal([]byte(out), &ps); err != nil {
			return nil, fmt.Errorf("play %s: %w", it.ID, err)
		}
		k := ps.Mode
		if ps.Mode == "hls" {
			k += "/" + ps.Video.Delivery
			if ps.Video.Delivery == "transcode" {
				// Releases before NVENC name no encoder: software.
				k += "/" + cmp.Or(ps.Video.Encoder, "software")
			}
		}
		n[k]++
		if _, err := c.run("stop", ps.ID); err != nil {
			return nil, err
		}
	}
	return n, nil
}

type ctl struct {
	bin string
	env []string
}

func (c *ctl) run(args ...string) (string, error) { return c.runTimeout(2*time.Minute, args...) }

func (c *ctl) runTimeout(d time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin, args...)
	cmd.Env = c.env
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		return o.String(), fmt.Errorf("mediavaultctl %s: %w\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, tailLines(o.String(), 60), tailLines(e.String(), 20))
	}
	return o.String(), nil
}

func (c *ctl) json(v any, args ...string) error {
	out, err := c.run(append([]string{"--json"}, args...)...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("mediavaultctl %s: %w: %s", strings.Join(args, " "), err, oneLine(out, 400))
	}
	return nil
}

var urlRE = regexp.MustCompile(`https?://\S+`)

// noRedirect returns a copy of c that does not follow redirects, so the
// browser steps see each one.
func noRedirect(c *http.Client) *http.Client {
	return &http.Client{
		Transport:     c.Transport,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// login runs `mediavaultctl login --no-browser` and plays the browser for the
// URL it prints: issuer authorize (authorize returns where the issuer
// redirects), MediaVault's callback, the CLI's loopback (through browser).
func (c *ctl) login(authorize func(string) (*url.URL, error), browser *http.Client) error {
	cmd := exec.Command(c.bin, "login", "--no-browser", "--device-name", "images smoke", "--timeout", "60s")
	cmd.Env = c.env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var errText bytes.Buffer
	urlc := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(io.TeeReader(stderr, &errText))
		for sc.Scan() {
			if u := urlRE.FindString(sc.Text()); u != "" {
				select {
				case urlc <- u:
				default:
				}
			}
		}
	}()
	var authURL string
	select {
	case authURL = <-urlc:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		return errors.New("no sign-in URL printed")
	}
	cb, err := authorize(authURL)
	if err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	if err := browse(browser, cb.String()); err != nil {
		_ = cmd.Process.Kill()
		return err
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("%w: %s", err, tailLines(errText.String(), 10))
	}
	return nil
}

// browse follows MediaVault's callback (a redirect to the CLI's loopback
// page) and then loads that page, as the user's browser would.
func browse(browser *http.Client, callback string) error {
	nr := noRedirect(browser)
	resp, err := nr.Get(callback)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return fmt.Errorf("MediaVault callback: %s", resp.Status)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		return err
	}
	r2, err := nr.Get(loc.String())
	if err != nil {
		return err
	}
	io.Copy(io.Discard, r2.Body)
	return r2.Body.Close()
}

func waitHealthy(u string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		resp, err := http.Get(u)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("MediaVault not healthy at %s after %s (last: %v)", u, d, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func logf(format string, a ...any) {
	fmt.Printf("images-smoke: "+format+"\n", a...)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

func tailLines(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(l) > n {
		l = append([]string{"..."}, l[len(l)-n:]...)
	}
	return strings.Join(l, "\n")
}
