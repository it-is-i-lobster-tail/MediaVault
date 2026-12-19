package edgenode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// rotateEvery is how old a credential may get; checkEvery is how often
// the edge looks, and retries a rotation that failed.
const (
	rotateEvery = 24 * time.Hour
	checkEvery  = time.Minute
	// staleUploads is the age of an unfinished cold upload that a start
	// aborts: older than any put still running.
	staleUploads = 24 * time.Hour
)

// Main is `mediavault edge`: it exits 2 on a settings problem (one line
// per problem, each naming its variable) and 1 on any other failure.
func Main(args, environ []string, version string, stderr io.Writer) int {
	const prog = "mediavault edge"
	if len(args) > 0 {
		fmt.Fprintf(stderr, "%s: takes no arguments; configuration comes from MEDIAVAULT_* environment variables\n", prog)
		return 2
	}
	s, err := LoadSettings(environ)
	if err != nil {
		for _, e := range flatten(err) {
			fmt.Fprintf(stderr, "%s: %s\n", prog, strings.ReplaceAll(e.Error(), "\n", " "))
		}
		return 2
	}
	opts := &slog.HandlerOptions{Level: s.LogLevel}
	var log *slog.Logger
	if s.LogText {
		log = slog.New(slog.NewTextHandler(stderr, opts))
	} else {
		log = slog.New(slog.NewJSONHandler(stderr, opts))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := Run(ctx, s, version, log); err != nil {
		var se *SettingError
		if errors.As(err, &se) {
			fmt.Fprintf(stderr, "%s: %v\n", prog, se)
			return 2
		}
		fmt.Fprintf(stderr, "%s: %v\n", prog, err)
		return 1
	}
	return 0
}

func flatten(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, flatten(e)...)
		}
		return out
	}
	return []error{err}
}

// node is a running edge.
type node struct {
	s    Settings
	log  *slog.Logger
	now  func() time.Time
	link *edgegen.Client
	// objects is the link for object bodies (newLinkClient).
	objects *edgegen.Client
	root    *os.Root // the data directory

	// mu serialises every use of the credential with its rotation, so no
	// call presents a credential that is being replaced: link calls hold
	// it shared for their whole length, a rotation exclusively.
	mu sync.RWMutex
	st state

	tiers   tiers
	version string

	// pmu guards sy, the policy sync's state.
	pmu sync.Mutex
	sy  synced
	// reportEvery is the report interval (0: reportEvery); reportNow asks
	// for a report at once.
	reportEvery time.Duration
	reportNow   chan struct{}
	refusedOnce sync.Once
	// served and indexes add the object server's and the search indexes'
	// counts to the report once they exist.
	served  tierCounter
	indexes indexReporter

	// imu guards inv, the inventory sync's state; inventoryNow asks for a
	// pull at once.
	imu          sync.Mutex
	inv          inventory
	inventoryNow chan struct{}
}

// Run starts the edge and serves its health endpoint on MEDIAVAULT_LISTEN
// until ctx ends, rotating the credential daily, syncing the policy and
// the held objects and reporting every minute.
func Run(ctx context.Context, s Settings, version string, log *slog.Logger) error {
	n, err := start(ctx, s, version, log, time.Now)
	if err != nil {
		return err
	}
	defer n.close()
	ln, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return &SettingError{Var: envListen, Msg: err.Error()}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})
	hs := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("edge listening", "addr", ln.Addr().String(), "edge_id", n.st.edgeID)

	bg, stopBg := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { n.syncPolicy(bg) })
	wg.Go(func() { n.sendReports(bg) })
	wg.Go(func() { n.syncInventory(bg) })
	defer wg.Wait() // before the tiers close
	defer stopBg()

	var result error
	t := time.NewTicker(checkEvery)
	defer t.Stop()
loop:
	for {
		if err := n.rotateIfDue(ctx); err != nil {
			if errors.Is(err, errRevoked) {
				result = err
				break
			}
			if ctx.Err() == nil {
				log.Warn("credential rotation failed; retrying", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			break loop
		case err := <-serveErr:
			result = fmt.Errorf("serve: %w", err)
			break loop
		case <-t.C:
		}
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = hs.Shutdown(shut)
	return result
}

// start opens the data directory, enrols on the first start or reads
// edge.json, opens the hot cache and the cold store, and applies the last
// policy (policy.json; every service off without one).
func start(ctx context.Context, s Settings, version string, log *slog.Logger, now func() time.Time) (*node, error) {
	if err := os.MkdirAll(s.DataDir, 0o700); err != nil {
		return nil, &SettingError{Var: envDataDir, Msg: unwrapPath(err).Error()}
	}
	// Whatever the umask, and whoever made it.
	if err := os.Chmod(s.DataDir, 0o700); err != nil {
		return nil, &SettingError{Var: envDataDir, Msg: unwrapPath(err).Error()}
	}
	root, err := os.OpenRoot(s.DataDir)
	if err != nil {
		return nil, &SettingError{Var: envDataDir, Msg: unwrapPath(err).Error()}
	}
	link, objects, err := newLinkClient(s)
	if err != nil {
		root.Close()
		return nil, err
	}
	n := &node{s: s, log: log, now: now, link: link, objects: objects, root: root, version: version,
		reportNow: make(chan struct{}, 1), inventoryNow: make(chan struct{}, 1)}
	if err := n.loadOrEnrol(ctx, version); err != nil {
		root.Close()
		return nil, err
	}
	cold, err := openColdStore(ctx, s.Cold, now, log)
	if err != nil {
		root.Close()
		return nil, err
	}
	if n.tiers, err = openTiers(ctx, s, cold, n.st.purgeSeq); err != nil {
		root.Close()
		return nil, err
	}
	if err := n.loadPolicy(ctx); err != nil {
		n.close()
		return nil, err
	}
	return n, nil
}

func (n *node) close() {
	n.tiers.close()
	n.root.Close()
}

func (n *node) loadOrEnrol(ctx context.Context, version string) error {
	st, err := loadState(n.root)
	switch {
	case err == nil:
		if st.coreURL != n.s.CoreURL {
			return &SettingError{Var: envCoreURL, Msg: "differs from the core the edge enrolled with (edge.json); remove edge.json and enrol again to change it"}
		}
		n.st = st
		if n.s.CodeFile != "" {
			n.log.Info("the edge is enrolled: the enrolment code is not used", "edge_id", st.edgeID)
		}
		if st.rotatingSince != 0 || st.hasPending {
			n.log.Info("a credential rotation was cut short; finishing it", "edge_id", st.edgeID)
		}
		return nil
	case !errors.Is(err, errNoState):
		return err
	}
	if n.s.CodeFile == "" {
		return &SettingError{Var: envCodeFile, Msg: "required for the first start (there is no edge.json in " + envDataDir + ")"}
	}
	code, err := readSmallFile(n.s.CodeFile)
	if err != nil {
		return &SettingError{Var: envCodeFile, Msg: err.Error()}
	}
	defer clear(code)
	st, err = enrol(ctx, n.link, bytes.TrimSpace(code), version, n.s.CoreURL, n.now())
	if err != nil {
		return err
	}
	if err := saveState(n.root, st); err != nil {
		return fmt.Errorf("%w; the enrolment code is used up: make a new one", err)
	}
	n.st = st
	n.log.Info("edge enrolled", "edge_id", st.edgeID)
	return nil
}

// bearerOf adds credential k to a link request; the caller holds n.mu.
func (n *node) bearerOf(k vault.Key) edgegen.RequestEditorFn {
	return func(_ context.Context, req *http.Request) error {
		var b strings.Builder
		b.WriteString("Bearer ")
		if err := k.WriteBase64URL(&b); err != nil {
			return err
		}
		req.Header.Set("Authorization", b.String())
		return nil
	}
}

func (n *node) rotateIfDue(ctx context.Context) error {
	n.mu.Lock()
	due := n.st.hasPending || n.st.rotatingSince != 0 || n.now().Sub(time.UnixMilli(n.st.rotatedAt)) >= rotateEvery
	n.mu.Unlock()
	if !due {
		return nil
	}
	return n.rotate(ctx)
}

// rotate replaces the credential in the core's two steps. The core
// answers a new credential as pending and keeps the current one valid
// until a call presents the pending one, so: mark the rotation on disk,
// ask with the current credential, save the answer as pending before
// anything presents it, promote it with one call, then save it as
// current. A lost answer or a crash before the pending one is saved
// costs nothing: the next try asks again with the current credential. A
// pending one left by a crash is tried first; refused (the core replaced
// it), the edge falls back to the current one and asks again.
func (n *node) rotate(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.st.hasPending {
		done, err := n.promote(ctx)
		if done || err != nil {
			return err
		}
	}
	if n.st.rotatingSince == 0 {
		next := n.st
		next.rotatingSince = n.now().UnixMilli()
		if err := n.save(next); err != nil {
			return err
		}
	}
	resp, err := n.link.RotateEdgeCredential(ctx, n.bearerOf(n.st.credential))
	if err != nil {
		return fmt.Errorf("edgenode: rotating the credential: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return errRevoked
	default:
		return fmt.Errorf("edgenode: rotating the credential: the core answered %s", resp.Status)
	}
	var a credentialJSON
	if err := readAnswer(resp, &a); err != nil {
		return err
	}
	if !a.Credential.ok {
		return errors.New("edgenode: the core's credential answer is not what the link expects")
	}
	next := n.st
	next.pending, next.hasPending = a.Credential.k, true
	if err := n.save(next); err != nil {
		return err // the current credential still works: the next try asks again
	}
	done, err := n.promote(ctx)
	if err == nil && !done {
		err = errors.New("edgenode: the core refused the new credential; rotating again later")
	}
	return err
}

// promote presents the pending credential once and, when the core takes
// it, saves it as current. done is false when the core refused it (it was
// replaced by a later rotation); the pending one is then dropped. The
// call is the policy read without waiting: the cheapest authenticated
// link call, and the core promotes at its gate whatever the route
// answers.
func (n *node) promote(ctx context.Context) (done bool, err error) {
	wait := int32(0)
	resp, err := n.link.GetEdgePolicy(ctx, &edgegen.GetEdgePolicyParams{WaitMs: &wait}, n.bearerOf(n.st.pending))
	if err != nil {
		return false, fmt.Errorf("edgenode: using the new credential: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
	resp.Body.Close()
	next := n.st
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		next.pending, next.hasPending = vault.Key{}, false
		return false, n.save(next)
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// Not an answer from the gate: keep the pending one and try again.
		return false, fmt.Errorf("edgenode: using the new credential: the core answered %s", resp.Status)
	}
	next.credential, next.pending, next.hasPending = n.st.pending, vault.Key{}, false
	next.rotatedAt, next.rotatingSince = n.now().UnixMilli(), 0
	if err := n.save(next); err != nil {
		// The pending one is on disk and now current at the core: a
		// restart promotes it again, which the core accepts.
		return false, err
	}
	n.log.Info("edge credential rotated", "edge_id", next.edgeID)
	return true, nil
}

// save writes next and makes it the state in memory; the caller holds
// n.mu.
func (n *node) save(next state) error {
	if err := saveState(n.root, next); err != nil {
		return err
	}
	n.st = next
	return nil
}

// openColdStore builds the cold store from its settings and, for the
// edge's bucket, aborts unfinished uploads a crash left behind.
func openColdStore(ctx context.Context, c ColdSettings, now func() time.Time, log *slog.Logger) (objectstore.Store, error) {
	if c.Dir != "" {
		st, err := objectstore.NewFS(c.Dir)
		if err != nil {
			return nil, &SettingError{Var: envStoreDir, Msg: unwrapPath(err).Error()}
		}
		return st, nil
	}
	st, err := objectstore.NewS3(c.Client, c.Bucket, "")
	if err != nil {
		return nil, &SettingError{Var: envS3Bucket, Msg: err.Error()}
	}
	n, err := c.Client.AbortStaleUploads(ctx, c.Bucket, "", now().Add(-staleUploads))
	if err != nil {
		return nil, fmt.Errorf("edgenode: cold store: aborting stale uploads: %w", err)
	}
	if n > 0 {
		log.Info("aborted unfinished cold store uploads", "count", n)
	}
	return st, nil
}
