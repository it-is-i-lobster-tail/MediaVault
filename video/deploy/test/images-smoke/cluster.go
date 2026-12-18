package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"
)

var subcommands = map[string]func([]string) error{
	"cluster": clusterCmd,
	"issuer":  issuerCmd,
	"gencert": gencertCmd,
	"probe":   probeCmd,
	"listen":  listenCmd,
	"ls":      lsCmd,
}

// stateMarker starts the line the cluster smoke prints with what must
// survive an upgrade; kind.sh hands it back with -expect.
const stateMarker = "kind-smoke-state: "

// clusterState is what the first cluster smoke leaves behind and an
// upgraded release must still have.
type clusterState struct {
	UserID    string            `json:"user_id"`
	Libraries map[string]string `json:"libraries"`
	// PlayedItem was marked played by a progress report at 90% or more:
	// the fixtures are under 30 s, so no resume position is ever kept,
	// and the progress that persists is the played state and play count.
	PlayedItem string `json:"played_item"`
	PlayCount  int    `json:"play_count"`
	FavItem    string `json:"favourite_item"`
}

// clusterCmd is the smoke against an installed chart, run in a pod. MediaVault's
// public URL is http://127.0.0.1:8080 (plain http is accepted only on
// loopback), so the pod forwards that port to the MediaVault Service, as a
// port-forward would for a person's browser and CLI. Without -expect it
// signs in, claims the setup code, creates and scans the libraries, plays,
// records user data and prints the state; with -expect it signs in again
// and checks the same user, libraries and user data are there before
// rescanning and playing.
func clusterCmd(args []string) error {
	fs := flag.NewFlagSet("cluster", flag.ContinueOnError)
	server := fs.String("server", "", "MediaVault Service address, host:port (required)")
	listen := fs.String("listen", "127.0.0.1:8080", "local address of the public URL, forwarded to -server")
	caFile := fs.String("ca", "", "PEM CA the issuer's certificate chains to (required)")
	setupCode := fs.String("setup-code", "", "the setup code MediaVault logged (first run)")
	expect := fs.String("expect", "", "the state a previous run printed (later runs)")
	ctlBin := fs.String("ctl", "mediavaultctl", "mediavaultctl binary")
	wait := fs.Duration("wait", 2*time.Minute, "how long to wait for MediaVault")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *server == "" || *caFile == "" || (*setupCode == "") == (*expect == "") {
		return errors.New("usage: cluster -server HOST:PORT -ca FILE (-setup-code CODE | -expect STATE)")
	}
	pem, err := os.ReadFile(*caFile)
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return fmt.Errorf("%s: no certificate", *caFile)
	}
	browser := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	go forward(ln, *server)
	base := "http://" + *listen
	logf("forwarding %s to %s; waiting for MediaVault", base, *server)
	if err := waitHealthy(base+"/api/v1/healthz", *wait); err != nil {
		return err
	}

	home, err := os.MkdirTemp("", "smoke-home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	c := &ctl{bin: *ctlBin, env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "cfg"), "MEDIAVAULT_CTL_SERVER=" + base}}
	if out, err := c.run("server"); err == nil {
		logf("server: %s", oneLine(out, 200))
	}

	// The issuer signs in its default identity; the same subject every run.
	authorize := func(u string) (*url.URL, error) {
		resp, err := noRedirect(browser).Get(u)
		if err != nil {
			return nil, err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			return nil, fmt.Errorf("issuer authorize: %s", resp.Status)
		}
		return url.Parse(resp.Header.Get("Location"))
	}
	if err := c.login(authorize, browser); err != nil {
		return fmt.Errorf("login: %w", err)
	}
	var me struct {
		ID      string `json:"id"`
		IsAdmin bool   `json:"is_admin"`
	}
	if *expect != "" {
		return clusterVerify(c, *expect)
	}

	if err := c.json(&me, "whoami"); err != nil {
		return err
	}
	if me.IsAdmin {
		return errors.New("a new user is admin before claiming the setup code")
	}
	if _, err := c.run("setup", "claim", *setupCode); err != nil {
		return fmt.Errorf("setup claim: %w", err)
	}
	if err := c.json(&me, "whoami"); err != nil {
		return err
	}
	if !me.IsAdmin {
		return errors.New("not an admin after claiming the setup code")
	}
	logf("signed in as %s and claimed admin with the setup code", me.ID)
	if err := c.printSchema(); err != nil {
		return err
	}
	if _, err := c.run("admin", "users", "set-libraries", "--all", me.ID); err != nil {
		return err
	}
	libIDs, err := c.createLibraries()
	if err != nil {
		return err
	}
	if err := c.scanAll(true); err != nil {
		return err
	}
	if err := c.browseAndPlay(libIDs["Codecs"]); err != nil {
		return err
	}

	// User data set after the playback checks, which leave their own.
	st := clusterState{UserID: me.ID, Libraries: libIDs}
	if st.PlayedItem, err = c.itemByTitle(libIDs["Movies"], "Surround Sound"); err != nil {
		return err
	}
	if st.FavItem, err = c.itemByTitle(libIDs["Movies"], "Big Buck Bunny"); err != nil {
		return err
	}
	var ud userData
	if err := c.json(&ud, "progress", "--item", st.PlayedItem, "13500"); err != nil {
		return err
	}
	if !ud.Played || ud.PlayCount < 1 {
		return fmt.Errorf("progress at 13.5 s of 14 s: %+v, want played", ud)
	}
	st.PlayCount = ud.PlayCount
	if _, err := c.run("favourite", st.FavItem); err != nil {
		return err
	}
	b, _ := json.Marshal(st)
	fmt.Println(stateMarker + string(b))
	return nil
}

// schemaMarker starts the line with the database's schema version, so
// kind.sh can tell whether the upgrade ran a migration.
const schemaMarker = "kind-smoke-schema: "

// printSchema prints the server's schema version (admin status).
func (c *ctl) printSchema() error {
	var st struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := c.json(&st, "admin", "status"); err != nil {
		return fmt.Errorf("admin status: %w", err)
	}
	fmt.Printf("%s%d\n", schemaMarker, st.SchemaVersion)
	return nil
}

// clusterVerify checks a previous run's state, then rescans and plays.
func clusterVerify(c *ctl, expect string) error {
	var want clusterState
	if err := json.Unmarshal([]byte(expect), &want); err != nil {
		return fmt.Errorf("-expect: %w", err)
	}
	var me struct {
		ID      string `json:"id"`
		IsAdmin bool   `json:"is_admin"`
	}
	if err := c.json(&me, "whoami"); err != nil {
		return err
	}
	if me.ID != want.UserID || !me.IsAdmin {
		return fmt.Errorf("signed in as %s (admin %v), want the admin %s", me.ID, me.IsAdmin, want.UserID)
	}
	if err := c.printSchema(); err != nil {
		return err
	}
	var libs struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if err := c.json(&libs, "admin", "libraries", "list", "--all"); err != nil {
		return err
	}
	got := map[string]string{}
	for _, l := range libs.Items {
		got[l.Name] = l.ID
	}
	if !maps.Equal(got, want.Libraries) {
		return fmt.Errorf("libraries %v, want %v", got, want.Libraries)
	}
	var played, fav struct {
		UserData userData `json:"user_data"`
	}
	if err := c.json(&played, "item", want.PlayedItem); err != nil {
		return err
	}
	if !played.UserData.Played || played.UserData.PlayCount != want.PlayCount {
		return fmt.Errorf("item %s: %+v, want played with play count %d", want.PlayedItem, played.UserData, want.PlayCount)
	}
	if err := c.json(&fav, "item", want.FavItem); err != nil {
		return err
	}
	if !fav.UserData.Favourite {
		return fmt.Errorf("item %s: %+v, want favourite", want.FavItem, fav.UserData)
	}
	logf("same user %s (admin), libraries %v, played item (count %d) and favourite kept", me.ID, slices.Sorted(maps.Keys(got)), want.PlayCount)
	if err := c.scanAll(false); err != nil {
		return err
	}
	return c.browseAndPlay(want.Libraries["Codecs"])
}

type userData struct {
	Played     bool  `json:"played"`
	PlayCount  int   `json:"play_count"`
	Favourite  bool  `json:"favourite"`
	PositionMS int64 `json:"position_ms"`
}

// itemByTitle finds the one item of a library with this title.
func (c *ctl) itemByTitle(libID, title string) (string, error) {
	var page struct {
		Items []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"items"`
	}
	if err := c.json(&page, "items", "--library", libID, "--all", "--limit", "200"); err != nil {
		return "", err
	}
	for _, it := range page.Items {
		if it.Title == title {
			return it.ID, nil
		}
	}
	return "", fmt.Errorf("no item %q in library %s", title, libID)
}

// forward copies each connection on ln to and from target.
func forward(ln net.Listener, target string) {
	for {
		in, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer in.Close()
			out, err := net.DialTimeout("tcp", target, 10*time.Second)
			if err != nil {
				logf("forward: %v", err)
				return
			}
			defer out.Close()
			done := make(chan struct{}, 2)
			go func() { io.Copy(out, in); done <- struct{}{} }()
			go func() { io.Copy(in, out); done <- struct{}{} }()
			<-done
		}()
	}
}
