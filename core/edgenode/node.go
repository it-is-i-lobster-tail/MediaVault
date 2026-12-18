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
	root *os.Root // the data directory

	// mu serialises every use of the credential with its rotation, so no
	// call presents a credential that is being replaced.
	mu sync.Mutex
	st state

	tiers tiers
}

// Run starts the edge and serves its health endpoint on MEDIAVAULT_LISTEN
// until ctx ends, rotating the credential daily.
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
// edge.json, and opens the hot cache and the cold store.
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
	link, err := newLinkClient(s)
	if err != nil {
		root.Close()
		return nil, err
	}
	n := &node{s: s, log: log, now: now, link: link, root: root}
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
		if st.rotatingSince != 0 {
			n.log.Warn("a credential rotation was cut short; if the core completed it, the core revokes this edge at its next call and it must be enrolled again",
				"edge_id", st.edgeID, "rotating_since", st.rotatingSince)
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

// bearer adds the current credential; the caller holds n.mu.
func (n *node) bearer(_ context.Context, req *http.Request) error {
	var b strings.Builder
	b.WriteString("Bearer ")
	if err := n.st.credential.WriteBase64URL(&b); err != nil {
		return err
	}
	req.Header.Set("Authorization", b.String())
	return nil
}

func (n *node) rotateIfDue(ctx context.Context) error {
	n.mu.Lock()
	due := n.st.rotatingSince != 0 || n.now().Sub(time.UnixMilli(n.st.rotatedAt)) >= rotateEvery
	n.mu.Unlock()
	if !due {
		return nil
	}
	return n.rotate(ctx)
}

// rotate replaces the credential. The core makes the new one and from
// then on revokes the edge if the old one comes back, so the new one is
// on disk before anything presents it, and the old one stays in use (and
// on disk, with the rotation marked) until then. The one case this cannot
// cover is an answer lost after the core committed: the edge then holds
// only the old credential and is revoked at its next call.
func (n *node) rotate(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.st.rotatingSince == 0 {
		next := n.st
		next.rotatingSince = n.now().UnixMilli()
		if err := saveState(n.root, next); err != nil {
			return err
		}
		n.st = next
	}
	resp, err := n.link.RotateEdgeCredential(ctx, n.bearer)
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
	next.credential, next.rotatedAt, next.rotatingSince = a.Credential.k, n.now().UnixMilli(), 0
	if err := saveState(n.root, next); err != nil {
		// The new credential is not on disk and the old one is revoked:
		// a restart could not sign in, so stop now and say why.
		return fmt.Errorf("%w: %w", errRevoked, err)
	}
	n.st = next
	n.log.Info("edge credential rotated", "edge_id", next.edgeID)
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
