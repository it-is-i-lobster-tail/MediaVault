// Package objectstore is where MediaVault keeps its objects: one Store
// interface with a filesystem adapter (FS) and an S3 adapter (S3) over this
// package's own S3 client. The client is path-style SigV4 over the
// standard library, written for Garage and keeping to the calls every
// S3-compatible store implements.
package objectstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxXMLBody bounds every XML answer read into memory; a store that sends
// more is broken or hostile.
const maxXMLBody = 4 << 20

const (
	defaultRequestTimeout = 30 * time.Second
	defaultIdleTimeout    = 30 * time.Second
	defaultStreamTimeout  = time.Hour

	mib = 1 << 20
	// A part's size: at least minPartSize (S3 refuses parts under 5 MiB
	// but the last), large enough that a known size fits in maxParts, and
	// unknownPartSize when the size is unknown (640 GB in 10,000 parts).
	minPartSize     = 16 * mib
	unknownPartSize = 64 * mib
	maxPartSize     = 5 << 30
	maxObjectSize   = 5 << 40
	maxParts        = 10000
	// partsFor leaves headroom under S3's 10,000 parts.
	partsFor = 9000
)

// Secret is a credential as the configuration holds it: config.Secret
// (read from a _FILE, printed as "[redacted]") satisfies it. core cannot
// import the products' config package, so the client takes the interface.
type Secret interface{ Reveal() string }

// Config names a store and the key used on it.
type Config struct {
	// Endpoint is the store's base URL, e.g. http://garage:3900. Buckets
	// are addressed path-style below it.
	Endpoint string
	// Region is the store's region name (Garage's s3_region).
	Region    string
	AccessKey Secret
	SecretKey Secret
	// RequestTimeout bounds one attempt of a call that moves no object
	// bytes (head, list, delete, multipart bookkeeping), and the wait for
	// any answer's headers. Zero means 30 s.
	RequestTimeout time.Duration
	// IdleTimeout ends an object upload or download that makes no progress
	// for this long. Zero means 30 s.
	IdleTimeout time.Duration
	// StreamTimeout bounds one object download (open to close) and one
	// attempt at an upload request. Zero means 1 h.
	StreamTimeout time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Client talks to one store. It is safe for concurrent use.
type Client struct {
	base    *url.URL
	sig     signer
	tr      *http.Transport
	now     func() time.Time
	reqTO   time.Duration
	idleTO  time.Duration
	totalTO time.Duration
	retry   retryPolicy
	// Part sizes, variables so tests can exercise multipart with small
	// objects.
	minPart, unknownPart int64
}

// New checks cfg and returns a client.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("objectstore: the endpoint is not an http(s) base URL without credentials or query")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if cfg.Region == "" || cfg.AccessKey == nil || cfg.SecretKey == nil || cfg.AccessKey.Reveal() == "" || cfg.SecretKey.Reveal() == "" {
		return nil, errors.New("objectstore: region, access key and secret key are required")
	}
	c := &Client{
		base:        u,
		sig:         signer{creds: newCreds(cfg.AccessKey.Reveal(), cfg.SecretKey.Reveal()), region: cfg.Region},
		now:         cfg.Now,
		reqTO:       orDefault(cfg.RequestTimeout, defaultRequestTimeout),
		idleTO:      orDefault(cfg.IdleTimeout, defaultIdleTimeout),
		totalTO:     orDefault(cfg.StreamTimeout, defaultStreamTimeout),
		retry:       retryPolicy{attempts: 4, base: 200 * time.Millisecond, max: 5 * time.Second},
		minPart:     minPartSize,
		unknownPart: unknownPartSize,
	}
	if c.now == nil {
		c.now = time.Now
	}
	c.tr = &http.Transport{
		// The store is a fixed peer: no proxy from the environment.
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: c.reqTO,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
		ForceAttemptHTTP2:     true,
		// Transparent gzip would make Content-Length and Content-Range
		// describe bytes the reader never sees.
		DisableCompression: true,
	}
	return c, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Error is a store's error answer. Its text fields come from the store
// and are cleaned before they are kept: the credentials, an Authorization
// value and any Signature= or Credential= value are replaced by
// "[redacted]", control, format and line-separator characters by spaces
// (a store cannot forge a log line), and each field is cut to a fixed
// length: Code 64 bytes, Message 256, RequestID 128.
type Error struct {
	Status    int
	Code      string
	Message   string
	RequestID string
	// missing marks an answer that says the key or upload does not exist
	// (see readError); only such an Error matches ErrNotFound.
	missing bool
	// date is the answer's Date header, zero when absent: the store's
	// clock, for telling an operator how far theirs is off.
	date time.Time
}

const (
	maxCodeLen      = 64
	maxMessageLen   = 256
	maxRequestIDLen = 128
)

func (e *Error) Error() string {
	return fmt.Sprintf("objectstore: %d %s: %s", e.Status, e.Code, e.Message)
}

// Is lets callers test a store answer against ErrNotFound and
// ErrInvalidRange. A missing bucket (NoSuchBucket, or a 404 to an object
// DELETE, which S3 answers 204 for a missing key) is a configuration
// error: it matches neither and is not retryable. A 404 without a body to
// a HEAD cannot say which is missing and matches ErrNotFound; the store's
// start-up check is what catches a missing bucket.
func (e *Error) Is(target error) bool {
	switch target {
	case ErrNotFound:
		return e.missing
	case ErrInvalidRange:
		return e.Status == http.StatusRequestedRangeNotSatisfiable || e.Code == "InvalidRange"
	}
	return false
}

// IsNotFound reports whether err is a missing key or upload.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// errTimeout is the cause given to an attempt that ran out of time or
// stalled, so Retryable can tell it from the caller's cancellation.
var errTimeout = errors.New("objectstore: the store did not answer in time")

// Retryable reports whether a call that failed with err may succeed if
// sent again: connection failures, timeouts, 5xx answers and throttling.
// Whether a call may be sent again at all is the caller's question.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var e *Error
	if errors.As(err, &e) {
		switch e.Code {
		case "SlowDown", "Throttling", "ThrottlingException", "RequestTimeout", "InternalError", "ServiceUnavailable":
			return true
		}
		return e.Status == http.StatusTooManyRequests || (e.Status >= 500 && e.Status != http.StatusNotImplemented)
	}
	if errors.Is(err, errTimeout) {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// ValidBucket reports whether name is a bucket name the client accepts.
func ValidBucket(name string) bool { return bucketRE.MatchString(name) }

func checkBucket(bucket string) error {
	if !ValidBucket(bucket) {
		return fmt.Errorf("objectstore: bad bucket name %q", bucket)
	}
	return nil
}

func checkName(bucket, key string) error {
	if err := checkBucket(bucket); err != nil {
		return err
	}
	if key == "" || len(key) > 1024 || !utf8.ValidString(key) {
		return errors.New("objectstore: key must be 1 to 1024 bytes of UTF-8")
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return errors.New("objectstore: key holds a control character")
		}
	}
	return nil
}

func (c *Client) objectURL(bucket, key string, q url.Values) *url.URL {
	u := *c.base
	u.Path = c.base.Path + "/" + bucket
	if key != "" {
		u.Path += "/" + key
	}
	u.RawPath = uriEncode(u.Path, false)
	u.RawQuery = canonicalQuery(q)
	return &u
}

// request is one call. Its body is a byte slice so every attempt can send
// it again: a body that cannot be replayed is never retried, so none is
// accepted.
type request struct {
	method      string
	bucket, key string
	query       url.Values
	header      http.Header
	body        []byte
	// stream marks a download whose body the caller reads at its own pace.
	stream bool
}

// exchange is one attempt's answer and the context bounding it.
type exchange struct {
	resp   *http.Response
	ctx    context.Context
	cancel context.CancelCauseFunc
	dog    *watchdog
	bodies *sync.WaitGroup // the request bodies handed to the transport
}

// close ends the attempt and returns only once the transport has closed
// every request body it was given (see attempt), so the caller may reuse
// the bytes.
func (x *exchange) close() {
	x.resp.Body.Close()
	x.cancel(nil)
	x.bodies.Wait()
	x.dog.stop()
}

// wrap names a timeout as such when the attempt's own deadline or
// watchdog ended it.
func (x *exchange) wrap(err error) error {
	return timedOut(x.ctx, err)
}

func timedOut(ctx context.Context, err error) error {
	if err != nil && context.Cause(ctx) == errTimeout && !errors.Is(err, errTimeout) {
		return fmt.Errorf("%w: %w", errTimeout, err)
	}
	return err
}

// attempt sends r once. A status outside 2xx becomes *Error.
func (c *Client) attempt(ctx context.Context, r request) (*exchange, error) {
	limit := c.reqTO
	if r.stream || len(r.body) > mib {
		limit = c.totalTO
	}
	actx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(limit, func() { cancel(errTimeout) })
	dog := &watchdog{d: c.idleTO, fire: func() { cancel(errTimeout) }, deadline: timer}
	// http.RoundTripper's contract: the transport closes the request body,
	// on every path, but may do so in its own goroutine after RoundTrip
	// returns, and a caller reusing the body must wait for that Close. The
	// body's bytes are the caller's part buffer, refilled as soon as this
	// call returns (a store may answer before it has read the whole body),
	// so the attempt waits for every body it handed over, whatever the
	// outcome. The wait ends: the transport always closes, and cancelling
	// the attempt first makes a blocked write fail.
	bodies := &sync.WaitGroup{}
	handed := false
	fail := func(err error) (*exchange, error) {
		cancel(nil)
		if handed {
			bodies.Wait()
		}
		dog.stop()
		return nil, err
	}
	u := c.objectURL(r.bucket, r.key, r.query)
	var body io.Reader
	newBody := func() *uploadBody {
		bodies.Add(1)
		return &uploadBody{r: bytes.NewReader(r.body), dog: dog, closed: bodies.Done}
	}
	if r.body != nil {
		body = newBody()
		// Wrote the request: from here ResponseHeaderTimeout governs.
		actx = httptrace.WithClientTrace(actx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { dog.idle() }})
		dog.arm()
	}
	req, err := http.NewRequestWithContext(actx, r.method, u.String(), body)
	if err != nil {
		if r.body != nil {
			bodies.Done() // never handed over
		}
		return fail(fmt.Errorf("objectstore: %s: %w", r.method, err))
	}
	if r.body != nil {
		handed = true
		req.ContentLength = int64(len(r.body))
		req.GetBody = func() (io.ReadCloser, error) { return newBody(), nil }
	}
	for k, v := range r.header {
		req.Header[k] = v
	}
	payload := emptyHash
	if r.body != nil {
		payload = hashOf(r.body)
	}
	c.sig.signHeaders(req, payload, c.now())
	// The transport, not http.Client, so no redirect is ever followed: a
	// 3xx is a non-2xx answer and becomes a non-retryable *Error below. A
	// redirect would carry the Authorization header wherever the store
	// points, and S3 never needs one when addressed path-style. (http.Client
	// would also copy the body through GetBody to follow a 307 or 308 and
	// never send or close that copy, so the wait for every body would never
	// end.)
	resp, err := c.tr.RoundTrip(req)
	if err != nil {
		return fail(timedOut(actx, fmt.Errorf("objectstore: %s %s: %w", r.method, u.Path, err)))
	}
	x := &exchange{resp: resp, ctx: actx, cancel: cancel, dog: dog, bodies: bodies}
	if resp.StatusCode/100 != 2 {
		err := c.readError(resp, r)
		x.close()
		return nil, err
	}
	return x, nil
}

// send runs r, retrying as the policy allows, and hands each answer to
// handle (nil: discard it) within the attempt's deadline.
func (c *Client) send(ctx context.Context, r request, handle func(*http.Response) error) error {
	return c.retry.do(ctx, func() error {
		x, err := c.attempt(ctx, r)
		if err != nil {
			return err
		}
		defer x.close()
		if handle == nil {
			_, err = io.Copy(io.Discard, io.LimitReader(x.resp.Body, maxXMLBody))
			return x.wrap(err)
		}
		return x.wrap(handle(x.resp))
	})
}

// watchdog cancels an attempt that makes no progress for d. The overall
// deadline timer stops with it.
type watchdog struct {
	d        time.Duration
	fire     func()
	t        *time.Timer
	deadline *time.Timer
}

func (w *watchdog) arm() {
	if w.t == nil {
		w.t = time.AfterFunc(w.d, w.fire)
		return
	}
	w.t.Reset(w.d)
}

func (w *watchdog) idle() {
	if w.t != nil {
		w.t.Stop()
	}
}

func (w *watchdog) stop() {
	w.idle()
	w.deadline.Stop()
}

// uploadBody re-arms the watchdog on every read the transport makes: a
// store that stops taking bytes leaves the transport blocked in a write,
// no read comes, and the attempt ends.
type uploadBody struct {
	r      *bytes.Reader
	dog    *watchdog
	once   sync.Once
	closed func()
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.dog.arm()
	return n, err
}

// Close tells the attempt that the transport is done with the bytes.
func (b *uploadBody) Close() error {
	b.once.Do(b.closed)
	return nil
}

// downloadBody arms the watchdog only while a read waits for the store,
// so a slow consumer is not taken for a stalled store, and checks that
// exactly the announced bytes arrive.
type downloadBody struct {
	x      *exchange
	remain int64
}

func (b *downloadBody) Read(p []byte) (int, error) {
	if b.remain == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.remain {
		p = p[:b.remain]
	}
	b.x.dog.arm()
	n, err := b.x.resp.Body.Read(p)
	b.x.dog.idle()
	b.remain -= int64(n)
	switch {
	case err == io.EOF && b.remain > 0:
		err = fmt.Errorf("objectstore: object body ended %d bytes short: %w", b.remain, io.ErrUnexpectedEOF)
	case err == nil && b.remain == 0:
		err = io.EOF
	case err != nil && err != io.EOF:
		err = b.x.wrap(err)
	}
	return n, err
}

func (b *downloadBody) Close() error {
	b.x.close()
	return nil
}

// readError turns an answer outside 2xx into *Error. r is the request it
// answers: whether the answer means a missing key depends on the call.
func (c *Client) readError(resp *http.Response, r request) error {
	e := &Error{Status: resp.StatusCode, Code: http.StatusText(resp.StatusCode)}
	if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		e.date = d
	}
	var x struct {
		Code      string
		Message   string
		RequestID string `xml:"RequestId"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxXMLBody))
	bodiless := true
	if xml.Unmarshal(b, &x) == nil && x.Code != "" {
		bodiless = false
		e.Code, e.Message, e.RequestID = c.clean(x.Code, maxCodeLen), c.clean(x.Message, maxMessageLen), c.clean(x.RequestID, maxRequestIDLen)
	}
	objectDelete := r.method == http.MethodDelete && r.key != "" && !r.query.Has("uploadId")
	e.missing = !objectDelete && (e.Code == "NoSuchKey" || e.Code == "NoSuchUpload" ||
		(bodiless && e.Status == http.StatusNotFound && r.method == http.MethodHead))
	return e
}

var (
	authValueRE = regexp.MustCompile(`AWS4-HMAC-SHA256[^<>]*`)
	signedRE    = regexp.MustCompile(`(?i)(signature|credential)=[^\s,&;"'<>]*`)
)

// clean makes text the store wrote fit to keep in an error (see Error).
// Some stores quote the access key or the request's Authorization header
// in a message; both are secrets here.
func (c *Client) clean(s string, maxLen int) string {
	s = strings.ToValidUTF8(s, "?")
	for _, k := range []string{c.sig.creds.c.accessKey, c.sig.creds.c.secretKey} {
		s = strings.ReplaceAll(s, k, "[redacted]")
	}
	s = authValueRE.ReplaceAllString(s, "[redacted]")
	s = signedRE.ReplaceAllString(s, "${1}=[redacted]")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
	if len(s) > maxLen {
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

func (c *Client) decodeXML(resp *http.Response, v any) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxXMLBody+1))
	if err != nil {
		return fmt.Errorf("objectstore: reading answer: %w", err)
	}
	if len(b) > maxXMLBody {
		return errors.New("objectstore: answer too large")
	}
	// CompleteMultipartUpload may answer 200 with an error body. Only
	// calls that are not object DELETEs read XML, so the request's details
	// do not change how such an answer is classified.
	if bytes.Contains(b[:min(len(b), 256)], []byte("<Error>")) {
		return c.readError(&http.Response{StatusCode: resp.StatusCode, Body: io.NopCloser(bytes.NewReader(b))}, request{})
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("objectstore: bad answer: %w", err)
	}
	return nil
}

// checksum is S3's x-amz-checksum-sha256 value: the store checks it and
// refuses a body that does not match.
func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// putObject stores body in one request.
func (c *Client) putObject(ctx context.Context, bucket, key string, body []byte) error {
	h := http.Header{"X-Amz-Checksum-Sha256": {checksum(body)}}
	return c.send(ctx, request{method: http.MethodPut, bucket: bucket, key: key, header: h, body: nonNil(body)}, nil)
}

// nonNil keeps an empty body a body: a PUT of zero bytes still sends
// Content-Length: 0.
func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// PutStream stores what r yields under key: size is the exact length, or
// -1 when unknown. Up to one part it is a single PUT, else a multipart
// upload; either way every request carries the SHA-256 of its body, which
// the store verifies. A reader that fails, ends early or runs past size
// fails the call, and so does a source whose SHA-384 is not sha384 (when
// given; ErrDigestMismatch, known only once every byte is read): the
// single PUT is then never sent, or the multipart upload is aborted
// instead of completed, so the store never shows a partial or wrong object
// under key. At most one part is held in memory, and a source of unknown
// size costs only what it holds, up to a part.
//
// Every PutStream hashes what it reads with SHA-384, whether or not
// sha384 is given. When the store drops the upload before confirming it
// (the answer to Complete was lost and the retry meets NoSuchUpload, or
// another put of the key completed first), PutStream reads the key back
// and succeeds only if the key holds exactly the bytes this put read
// (same size, same SHA-384); otherwise it fails with an error saying the
// outcome is unknown. It never succeeds on a guess, and never returns an
// error matching ErrNotFound.
func (c *Client) PutStream(ctx context.Context, bucket, key string, r io.Reader, size int64, sha384 []byte) error {
	err := c.putStream(ctx, bucket, key, r, size, sha384)
	if errors.Is(err, ErrNotFound) {
		// "Not found" would read as an answer about the key; here it can
		// only be an upload the store dropped.
		return fmt.Errorf("objectstore: put %s: %v", key, err)
	}
	return err
}

func (c *Client) putStream(ctx context.Context, bucket, key string, r io.Reader, size int64, sha384 []byte) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	r, dig, err := newDigester(r, sha384)
	if err != nil {
		return err
	}
	part, err := c.partSize(size)
	if err != nil {
		return err
	}
	first := part
	var buf []byte
	if size >= 0 {
		first = min(size, part)
		buf = make([]byte, 0, first)
	}
	buf, eof, err := readPart(r, buf, first, size >= 0 && size <= part)
	if err != nil {
		return err
	}
	if size >= 0 && int64(len(buf)) < first {
		return fmt.Errorf("objectstore: reader ended after %d of %d bytes: %w", len(buf), size, io.ErrUnexpectedEOF)
	}
	if eof {
		if err := dig.check(); err != nil {
			return err
		}
		return c.putObject(ctx, bucket, key, buf)
	}
	return c.putMultipart(ctx, bucket, key, r, dig, size, part, buf)
}

// readPart reads up to want bytes into buf, reusing its capacity and
// growing it as data arrives, so a short source costs only what it
// holds; eof reports that r ended. With probe set, a full part is followed
// by one more read, and any byte there is an error: the source is longer
// than its size.
func readPart(r io.Reader, buf []byte, want int64, probe bool) (out []byte, eof bool, err error) {
	buf = buf[:0]
	for int64(len(buf)) < want {
		if len(buf) == cap(buf) {
			grown := make([]byte, len(buf), min(want, max(2*int64(cap(buf)), 64<<10)))
			copy(grown, buf)
			buf = grown
		}
		m, err := r.Read(buf[len(buf):min(int64(cap(buf)), want)])
		buf = buf[:len(buf)+m]
		if err == io.EOF {
			return buf, true, nil
		}
		if err != nil {
			return buf, false, fmt.Errorf("objectstore: reading the source: %w", err)
		}
	}
	if !probe {
		return buf, false, nil
	}
	var one [1]byte
	for {
		m, err := r.Read(one[:])
		if m > 0 {
			return buf, false, errors.New("objectstore: the source is longer than its size")
		}
		if err == io.EOF {
			return buf, true, nil
		}
		if err != nil {
			return buf, false, fmt.Errorf("objectstore: reading the source: %w", err)
		}
	}
}

func (c *Client) partSize(size int64) (int64, error) {
	if size < -1 {
		return 0, errors.New("objectstore: size must be -1 (unknown) or at least 0")
	}
	if size < 0 {
		return c.unknownPart, nil
	}
	if size > maxObjectSize {
		return 0, errors.New("objectstore: object larger than S3's 5 TiB")
	}
	p := max(c.minPart, (size+partsFor-1)/partsFor)
	if p > c.minPart {
		p = (p + mib - 1) / mib * mib
	}
	if p > maxPartSize {
		return 0, errors.New("objectstore: object too large for a multipart upload")
	}
	return p, nil
}

func (c *Client) putMultipart(ctx context.Context, bucket, key string, r io.Reader, dig *digester, size, partSize int64, buf []byte) (err error) {
	id, err := c.createMultipart(ctx, bucket, key, true)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// The caller's context may be what ended the upload; the abort
			// still has to reach the store.
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.reqTO*2)
			defer cancel()
			if aerr := c.AbortMultipartUpload(actx, bucket, key, id); aerr != nil {
				err = errors.Join(err, fmt.Errorf("objectstore: aborting the upload: %w", aerr))
			}
		}
	}()
	var parts []Part
	total := int64(0)
	// dropped: the store no longer knows the upload. The rest of the
	// source is still read, to learn its size and digest for settle.
	dropped := false
	last := false
	for num := 1; ; num++ {
		if num > maxParts {
			return errors.New("objectstore: the source needs more than 10,000 parts")
		}
		if !dropped {
			p, err := c.uploadPart(ctx, bucket, key, id, num, buf)
			switch {
			case IsNotFound(err):
				dropped = true
			case err != nil:
				return err
			default:
				parts = append(parts, p)
			}
		}
		total += int64(len(buf))
		if size >= 0 && total == size {
			if _, _, err := readPart(r, buf, 0, true); err != nil {
				return err
			}
			break
		}
		if last {
			break
		}
		want := partSize
		if size >= 0 {
			want = min(partSize, size-total)
		}
		buf, last, err = readPart(r, buf, want, false)
		if err != nil {
			return err
		}
		if size >= 0 && int64(len(buf)) < want {
			return fmt.Errorf("objectstore: reader ended after %d of %d bytes: %w", total+int64(len(buf)), size, io.ErrUnexpectedEOF)
		}
		if len(buf) == 0 {
			// The source ended on a part boundary.
			break
		}
	}
	if err := dig.check(); err != nil {
		return err
	}
	if !dropped {
		err := c.CompleteMultipartUpload(ctx, bucket, key, id, parts)
		if !IsNotFound(err) {
			return err
		}
	}
	return c.settle(ctx, bucket, key, total, dig)
}

// errOutcomeUnknown is a put whose upload the store dropped before
// confirming it, while the key does not hold this put's bytes (another
// put of the key may have won, or the read-back failed). It is not
// retryable: the caller decides.
var errOutcomeUnknown = errors.New("objectstore: the store dropped the upload before confirming it and the key does not hold this put's bytes: the outcome of the put is unknown")

// settle decides a put whose upload the store no longer knows, by reading
// the key back. It is rare (a lost answer, or competing puts of one key),
// so a full read is acceptable.
func (c *Client) settle(ctx context.Context, bucket, key string, size int64, dig *digester) error {
	rc, got, err := c.GetObject(ctx, bucket, key, 0, -1)
	if err != nil {
		// %v, not %w: a missing key must not surface as ErrNotFound.
		return fmt.Errorf("%w (reading the key back: %v)", errOutcomeUnknown, err)
	}
	defer rc.Close()
	if got != size {
		return errOutcomeUnknown
	}
	h := sha512.New384()
	if _, err := io.Copy(h, rc); err != nil {
		return fmt.Errorf("%w (reading the key back: %v)", errOutcomeUnknown, err)
	}
	if subtle.ConstantTimeCompare(h.Sum(nil), dig.read()) != 1 {
		return errOutcomeUnknown
	}
	return nil
}

func (c *Client) uploadPart(ctx context.Context, bucket, key, uploadID string, num int, body []byte) (Part, error) {
	sum := checksum(body)
	h := http.Header{"X-Amz-Checksum-Sha256": {sum}}
	var etag string
	err := c.send(ctx, request{method: http.MethodPut, bucket: bucket, key: key, query: partQuery(uploadID, num), header: h, body: nonNil(body)},
		func(resp *http.Response) error {
			etag = resp.Header.Get("ETag")
			if etag == "" {
				return errors.New("objectstore: part answer without an ETag")
			}
			if got := resp.Header.Get("X-Amz-Checksum-Sha256"); got != "" && got != sum {
				return errors.New("objectstore: the store recorded another checksum for the part")
			}
			return nil
		})
	return Part{PartNumber: num, ETag: etag, ChecksumSHA256: sum}, err
}

// ObjectInfo is what HeadObject tells. There is no ETag: a multipart
// object's ETag is not a hash of its bytes, so it must not be used as one.
type ObjectInfo struct {
	Size         int64
	LastModified time.Time
}

// HeadObject returns an object's size.
func (c *Client) HeadObject(ctx context.Context, bucket, key string) (ObjectInfo, error) {
	if err := checkName(bucket, key); err != nil {
		return ObjectInfo{}, err
	}
	var info ObjectInfo
	err := c.send(ctx, request{method: http.MethodHead, bucket: bucket, key: key}, func(resp *http.Response) error {
		if resp.ContentLength < 0 {
			return errors.New("objectstore: HEAD answer without a length")
		}
		lm, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
		info = ObjectInfo{Size: resp.ContentLength, LastModified: lm}
		return nil
	})
	return info, err
}

// GetObject reads n bytes from off (n == -1: to the end; a range past the
// end is cut there). It returns the body, which the caller closes, and
// the whole object's size. The answer must cover exactly the asked range:
// a store that ignores the Range, answers another one or sends fewer
// bytes than it announced fails the call or the read. A range that does
// not start inside the object is an *Error matching ErrInvalidRange.
func (c *Client) GetObject(ctx context.Context, bucket, key string, off, n int64) (io.ReadCloser, int64, error) {
	if err := checkName(bucket, key); err != nil {
		return nil, 0, err
	}
	if err := checkRange(off, n); err != nil {
		return nil, 0, err
	}
	if n > 0 && n > math.MaxInt64-off {
		n = -1
	}
	ranged := off != 0 || n != -1
	h := http.Header{}
	switch {
	case n > 0:
		h.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	case ranged:
		h.Set("Range", fmt.Sprintf("bytes=%d-", off))
	}
	var body io.ReadCloser
	var size int64
	err := c.retry.do(ctx, func() error {
		x, err := c.attempt(ctx, request{method: http.MethodGet, bucket: bucket, key: key, header: h, stream: true})
		if err != nil {
			return err
		}
		var length int64
		size, length, err = checkAnswer(x.resp, ranged, off, n)
		if err != nil {
			x.close()
			return err
		}
		body = &downloadBody{x: x, remain: length}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return body, size, nil
}

// checkAnswer returns the object's size and the body's length after
// checking that the answer is the one asked for.
func checkAnswer(resp *http.Response, ranged bool, off, n int64) (size, length int64, err error) {
	if !ranged {
		if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 {
			return 0, 0, fmt.Errorf("objectstore: GET answered %d with length %d", resp.StatusCode, resp.ContentLength)
		}
		return resp.ContentLength, resp.ContentLength, nil
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, 0, fmt.Errorf("objectstore: the store ignored the range (status %d)", resp.StatusCode)
	}
	a, b, t, ok := parseContentRange(resp.Header.Get("Content-Range"))
	end := t - 1
	if n > 0 {
		end = min(end, off+n-1)
	}
	if !ok || a != off || b != end || off >= t {
		cr := resp.Header.Get("Content-Range")
		return 0, 0, fmt.Errorf("objectstore: asked for bytes from %d (length %d), the store answered %q", off, n, cr[:min(len(cr), 64)])
	}
	length = b - a + 1
	if resp.ContentLength >= 0 && resp.ContentLength != length {
		return 0, 0, fmt.Errorf("objectstore: Content-Range covers %d bytes, Content-Length says %d", length, resp.ContentLength)
	}
	return t, length, nil
}

// parseContentRange reads "bytes a-b/t" with a complete length.
func parseContentRange(s string) (a, b, t int64, ok bool) {
	rest, ok := strings.CutPrefix(s, "bytes ")
	if !ok {
		return 0, 0, 0, false
	}
	rng, total, ok1 := strings.Cut(rest, "/")
	first, last, ok2 := strings.Cut(rng, "-")
	if !ok1 || !ok2 {
		return 0, 0, 0, false
	}
	var errs [3]error
	a, errs[0] = strconv.ParseInt(first, 10, 64)
	b, errs[1] = strconv.ParseInt(last, 10, 64)
	t, errs[2] = strconv.ParseInt(total, 10, 64)
	if errors.Join(errs[:]...) != nil || a < 0 || b < a || t <= b {
		return 0, 0, 0, false
	}
	return a, b, t, true
}

// DeleteObject removes an object; a missing one is not an error, a
// missing bucket is.
func (c *Client) DeleteObject(ctx context.Context, bucket, key string) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	// S3 answers 204 for a missing key; a 404 here is a missing bucket,
	// and that is an error.
	return c.send(ctx, request{method: http.MethodDelete, bucket: bucket, key: key}, nil)
}

// CreateMultipartUpload starts an upload whose parts others send through
// presigned URLs, and returns its id.
func (c *Client) CreateMultipartUpload(ctx context.Context, bucket, key string) (string, error) {
	return c.createMultipart(ctx, bucket, key, false)
}

// createMultipart starts an upload. checksummed uploads require a SHA-256
// with every part, which presigned part URLs cannot carry.
func (c *Client) createMultipart(ctx context.Context, bucket, key string, checksummed bool) (string, error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	h := http.Header{}
	if checksummed {
		h.Set("X-Amz-Checksum-Algorithm", "SHA256")
	}
	var id string
	// A retried create may leave an unused upload behind; the stale
	// upload sweep and the bucket's lifecycle rule remove it.
	err := c.send(ctx, request{method: http.MethodPost, bucket: bucket, key: key, query: url.Values{"uploads": {""}}, header: h}, func(resp *http.Response) error {
		var x struct{ UploadId string }
		if err := c.decodeXML(resp, &x); err != nil {
			return err
		}
		if x.UploadId == "" {
			return errors.New("objectstore: no upload id in answer")
		}
		id = x.UploadId
		return nil
	})
	return id, err
}

func partQuery(uploadID string, part int) url.Values {
	return url.Values{"partNumber": {strconv.Itoa(part)}, "uploadId": {uploadID}}
}

func checkPart(uploadID string, part int) error {
	if uploadID == "" || part < 1 || part > maxParts {
		return errors.New("objectstore: upload id and a part number from 1 to 10000 are required")
	}
	return nil
}

// PresignUploadPart returns a URL that lets its holder PUT one part, and
// nothing else, until it expires (at most 7 days).
func (c *Client) PresignUploadPart(bucket, key, uploadID string, part int, expires time.Duration) (string, error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	if err := checkPart(uploadID, part); err != nil {
		return "", err
	}
	if expires <= 0 || expires > maxPresign {
		return "", errors.New("objectstore: expiry must be within 7 days")
	}
	return c.sig.presign(http.MethodPut, c.objectURL(bucket, key, partQuery(uploadID, part)), expires, c.now()), nil
}

// PresignGetObject returns a URL to read one object until it expires.
func (c *Client) PresignGetObject(bucket, key string, expires time.Duration) (string, error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	if expires <= 0 || expires > maxPresign {
		return "", errors.New("objectstore: expiry must be within 7 days")
	}
	return c.sig.presign(http.MethodGet, c.objectURL(bucket, key, nil), expires, c.now()), nil
}

// Part is one uploaded part.
type Part struct {
	PartNumber     int
	ETag           string
	ChecksumSHA256 string `xml:",omitempty"`
	Size           int64  `xml:",omitempty"`
}

// CompleteMultipartUpload joins the parts, in order, into the object.
func (c *Client) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []Part) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	if uploadID == "" || len(parts) == 0 {
		return errors.New("objectstore: upload id and parts are required")
	}
	type xpart struct {
		PartNumber     int
		ETag           string
		ChecksumSHA256 string `xml:",omitempty"`
	}
	body := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []xpart  `xml:"Part"`
	}{}
	for i, p := range parts {
		if p.PartNumber <= 0 || (i > 0 && p.PartNumber <= parts[i-1].PartNumber) {
			return errors.New("objectstore: parts must be in ascending order")
		}
		body.Parts = append(body.Parts, xpart{p.PartNumber, p.ETag, p.ChecksumSHA256})
	}
	b, err := xml.Marshal(body)
	if err != nil {
		return err
	}
	h := http.Header{"Content-Type": {"application/xml"}}
	return c.send(ctx, request{method: http.MethodPost, bucket: bucket, key: key, query: url.Values{"uploadId": {uploadID}}, header: h, body: b},
		func(resp *http.Response) error {
			var x struct{ Key string }
			return c.decodeXML(resp, &x)
		})
}

// AbortMultipartUpload drops an upload and its parts; an upload already
// gone is not an error.
func (c *Client) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	if uploadID == "" {
		return errors.New("objectstore: upload id is required")
	}
	err := c.send(ctx, request{method: http.MethodDelete, bucket: bucket, key: key, query: url.Values{"uploadId": {uploadID}}}, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// ListParts returns every part uploaded so far, following pages.
func (c *Client) ListParts(ctx context.Context, bucket, key, uploadID string) ([]Part, error) {
	if err := checkName(bucket, key); err != nil {
		return nil, err
	}
	var out []Part
	marker := ""
	for range maxParts + 1 {
		q := url.Values{"uploadId": {uploadID}}
		if marker != "" {
			q.Set("part-number-marker", marker)
		}
		var x struct {
			IsTruncated          bool
			NextPartNumberMarker string
			Parts                []Part `xml:"Part"`
		}
		if err := c.send(ctx, request{method: http.MethodGet, bucket: bucket, key: key, query: q}, func(resp *http.Response) error {
			return c.decodeXML(resp, &x)
		}); err != nil {
			return nil, err
		}
		out = append(out, x.Parts...)
		if !x.IsTruncated || x.NextPartNumberMarker == "" || x.NextPartNumberMarker == marker {
			return out, nil
		}
		marker = x.NextPartNumberMarker
	}
	return nil, errors.New("objectstore: part listing does not end")
}

// Upload is an unfinished multipart upload.
type Upload struct {
	Key       string
	UploadID  string `xml:"UploadId"`
	Initiated time.Time
}

// maxUploadPages bounds a listing of unfinished uploads (a million).
const maxUploadPages = 1000

// ListMultipartUploads lists the unfinished uploads under prefix,
// following pages.
func (c *Client) ListMultipartUploads(ctx context.Context, bucket, prefix string) ([]Upload, error) {
	if err := checkBucket(bucket); err != nil {
		return nil, err
	}
	var out []Upload
	keyMarker, idMarker := "", ""
	for range maxUploadPages {
		q := url.Values{"uploads": {""}}
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("upload-id-marker", idMarker)
		}
		var x struct {
			IsTruncated        bool
			NextKeyMarker      string
			NextUploadIdMarker string
			Uploads            []Upload `xml:"Upload"`
		}
		if err := c.send(ctx, request{method: http.MethodGet, bucket: bucket, query: q}, func(resp *http.Response) error {
			return c.decodeXML(resp, &x)
		}); err != nil {
			return nil, err
		}
		out = append(out, x.Uploads...)
		if !x.IsTruncated {
			return out, nil
		}
		if x.NextKeyMarker == "" || (x.NextKeyMarker == keyMarker && x.NextUploadIdMarker == idMarker) {
			return nil, errors.New("objectstore: truncated upload listing without a new marker")
		}
		keyMarker, idMarker = x.NextKeyMarker, x.NextUploadIdMarker
	}
	return nil, errors.New("objectstore: upload listing does not end")
}

// AbortStaleUploads aborts the unfinished uploads under prefix started
// before cutoff and returns how many it aborted.
func (c *Client) AbortStaleUploads(ctx context.Context, bucket, prefix string, cutoff time.Time) (int, error) {
	ups, err := c.ListMultipartUploads(ctx, bucket, prefix)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, u := range ups {
		if !u.Initiated.Before(cutoff) {
			continue
		}
		if err := c.AbortMultipartUpload(ctx, bucket, u.Key, u.UploadID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Object is one entry of a listing.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// ListObjects returns up to max (1 to 1000) keys under prefix that sort
// after startAfter, and whether more follow. The next page starts after
// the last key returned (ListObjectsV2's start-after), so a listing can
// be resumed from any key.
func (c *Client) ListObjects(ctx context.Context, bucket, prefix, startAfter string, max int) (objs []Object, more bool, err error) {
	if err := checkBucket(bucket); err != nil {
		return nil, false, err
	}
	if max < 1 || max > maxListLimit {
		max = maxListLimit
	}
	q := url.Values{"list-type": {"2"}, "max-keys": {strconv.Itoa(max)}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if startAfter != "" {
		q.Set("start-after", startAfter)
	}
	var x struct {
		IsTruncated bool
		Contents    []Object
	}
	if err := c.send(ctx, request{method: http.MethodGet, bucket: bucket, query: q}, func(resp *http.Response) error {
		return c.decodeXML(resp, &x)
	}); err != nil {
		return nil, false, err
	}
	// A page that is out of order, outside the prefix or longer than asked
	// would make a caller skip or repeat keys, or never finish.
	last := startAfter
	for _, o := range x.Contents {
		if o.Key <= last || !strings.HasPrefix(o.Key, prefix) || o.Size < 0 {
			return nil, false, errors.New("objectstore: the store's listing is out of order, outside the prefix or has a negative size")
		}
		last = o.Key
	}
	if len(x.Contents) > max || (x.IsTruncated && len(x.Contents) == 0) {
		return nil, false, errors.New("objectstore: the store's listing page is malformed")
	}
	return x.Contents, x.IsTruncated, nil
}

// SetAbortIncompleteUploads sets the bucket's one lifecycle rule: drop
// multipart uploads not completed within days. It replaces any other
// lifecycle configuration on the bucket.
func (c *Client) SetAbortIncompleteUploads(ctx context.Context, bucket string, days int) error {
	if checkBucket(bucket) != nil || days < 1 {
		return errors.New("objectstore: bucket and a positive number of days are required")
	}
	b := []byte(`<LifecycleConfiguration><Rule><ID>abort-incomplete-uploads</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter>` +
		`<AbortIncompleteMultipartUpload><DaysAfterInitiation>` + strconv.Itoa(days) +
		`</DaysAfterInitiation></AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>`)
	// S3 insists on a body checksum for this call; MD5 is the one every
	// store accepts. It guards against corruption, not an attacker.
	sum := md5.Sum(b)
	h := http.Header{"Content-Type": {"application/xml"}, "Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}}
	return c.send(ctx, request{method: http.MethodPut, bucket: bucket, query: url.Values{"lifecycle": {""}}, header: h, body: b}, nil)
}

// retryPolicy retries a call that failed with a Retryable error, waiting
// a random time up to an exponentially growing bound between attempts
// ("full jitter"), so many clients throttled together do not return
// together.
type retryPolicy struct {
	attempts  int
	base, max time.Duration
}

func (p retryPolicy) do(ctx context.Context, call func() error) error {
	var err error
	for i := 0; ; i++ {
		if i > 0 {
			bound := min(p.max, p.base<<min(i-1, 16))
			t := time.NewTimer(rand.N(bound) + 1)
			select {
			case <-ctx.Done():
				t.Stop()
				return errors.Join(err, ctx.Err())
			case <-t.C:
			}
		}
		err = call()
		if err == nil || i+1 >= p.attempts || ctx.Err() != nil || !Retryable(err) {
			return err
		}
	}
}
