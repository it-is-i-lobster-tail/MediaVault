package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

// Error codes in a worker error body.
const (
	// CodeBadRequest: the request itself is invalid (a MediaVault bug).
	CodeBadRequest = "bad_request"
	// CodeMethodNotAllowed: a known route was called with the wrong HTTP
	// method (a MediaVault bug). Sent with status 405 and an Allow header.
	CodeMethodNotAllowed = "method_not_allowed"
	// CodeNotFound: the root, the file or the requested picture does not exist.
	CodeNotFound = "not_found"
	// CodeUnsupported: the file is not a format the worker accepts, or is
	// out of bounds (for example absurd picture dimensions).
	CodeUnsupported = "unsupported"
	// CodeFailed: ffprobe/ffmpeg could not process the file.
	CodeFailed = "failed"
	// CodeTimeout: the job exceeded its time limit.
	CodeTimeout = "timeout"
	// CodeBusy: the worker is at its concurrency cap, or the request was
	// cancelled before the job ran; retry later. Never a file verdict.
	CodeBusy = "busy"
	// CodeInternal: the worker itself is broken (scratch dir, binaries).
	CodeInternal = "internal"
	// CodeUnavailable is set by the client, never sent by the worker: the
	// response was not a worker error body (proxy error page, wrong service).
	CodeUnavailable = "unavailable"
	// CodeTooLarge is set by the client, never sent by the worker: the
	// worker's answer about this file was larger than the client accepts.
	// It is a verdict on the file (IsFileError), not on the worker.
	CodeTooLarge = "response_too_large"
	// CodeProtocol is set by the client, never sent by the worker: the
	// worker answered something the protocol does not allow (a redirect,
	// a reply that does not match the request, a malformed result). The
	// worker is broken or hostile; it is not a verdict on the file.
	CodeProtocol = "protocol_error"
)

// maxErrorMessage bounds the worker error message the client keeps: it
// ends up in scan reports and logs.
const maxErrorMessage = 512

// maxErrorCode bounds the error code the client keeps.
const maxErrorCode = 64

// ErrorBody is the JSON body of every non-2xx worker response.
type ErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error is a worker error response.
type Error struct {
	// Status is the HTTP status code.
	Status  int
	Code    string
	Message string
}

// Error leaves Message out: the worker's message can quote the file's
// path, and an error ends up in log lines. Who needs it reads the field.
func (e *Error) Error() string {
	return fmt.Sprintf("media worker: %s (%d)", e.Code, e.Status)
}

// IsFileError reports whether err is the worker's verdict on the file
// itself (missing, unsupported, broken, too slow to process). The scanner
// records such errors in the scan report and carries on; any other error
// (transport failure, busy, internal, bad request) means the worker could
// not give a verdict and the call should be retried or the scan aborted.
func IsFileError(err error) bool {
	var we *Error
	if !errors.As(err, &we) {
		return false
	}
	switch we.Code {
	case CodeNotFound, CodeUnsupported, CodeFailed, CodeTimeout, CodeTooLarge:
		return true
	}
	return false
}

// IsProtocolError reports whether err says the worker's answer broke the
// protocol (see CodeProtocol).
func IsProtocolError(err error) bool {
	var we *Error
	return errors.As(err, &we) && we.Code == CodeProtocol
}

func protocolError(status int, path, msg string) *Error {
	return &Error{Status: status, Code: CodeProtocol, Message: path + ": " + msg}
}

// truncUTF8 cuts s to at most n bytes without splitting a character.
func truncUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// IsBusy reports whether the worker refused the job because it is at its
// concurrency cap.
func IsBusy(err error) bool {
	var we *Error
	return errors.As(err, &we) && we.Code == CodeBusy
}

// Response size caps. Image responses carry up to four base64 JPEGs.
const (
	maxProbeResponse  = 8 << 20
	maxImageResponse  = 96 << 20
	maxHealthResponse = 64 << 10
	maxErrorResponse  = 64 << 10
)

// Client calls a media worker.
type Client struct {
	base string
	hc   *http.Client
}

// NewClient returns a client for the worker at baseURL (for example
// "http://mediavault-media:8081"). A nil hc uses http.DefaultTransport; callers
// should bound requests with ctx rather than hc.Timeout, since image jobs
// may legitimately take a while.
//
// The client never follows redirects, whatever hc's CheckRedirect says: the
// worker is the only host MediaVault talks to for media, so a redirect (which a
// worker parsing hostile media must never be able to send MediaVault to
// another host with) is a protocol error.
func NewClient(baseURL string, hc *http.Client) *Client {
	var own http.Client
	if hc != nil {
		own = *hc
	}
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{base: strings.TrimRight(baseURL, "/"), hc: &own}
}

// Probe describes a media file.
func (c *Client) Probe(ctx context.Context, req ProbeRequest) (*ProbeResult, error) {
	var res ProbeResult
	if err := c.do(ctx, http.MethodPost, PathProbe, req, &res, maxProbeResponse); err != nil {
		return nil, err
	}
	return &res, nil
}

// Image renders JPEGs of an image file, an embedded cover or a video frame.
func (c *Client) Image(ctx context.Context, req ImageRequest) (*ImageResult, error) {
	var res ImageResult
	if err := c.do(ctx, http.MethodPost, PathImage, req, &res, maxImageResponse); err != nil {
		return nil, err
	}
	return &res, nil
}

// Health reports the worker's tool versions and configured root names.
func (c *Client) Health(ctx context.Context) (*HealthInfo, error) {
	var res HealthInfo
	if err := c.do(ctx, http.MethodGet, PathHealth, nil, &res, maxHealthResponse); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) do(ctx context.Context, method, path string, in, out any, limit int64) error {
	resp, err := c.send(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("media worker %s: read response: %w", path, err)
	}
	if int64(len(raw)) > limit && path == PathHealth {
		return fmt.Errorf("media worker %s: response larger than %d bytes", path, limit)
	}
	if int64(len(raw)) > limit {
		// A probe or image answer is about one file: an oversized one is that
		// file's problem, so the caller reports it and carries on.
		return &Error{Status: resp.StatusCode, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s response larger than %d bytes", path, limit)}
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("media worker %s: decode response: %w", path, err)
	}
	return nil
}

// send makes one request with in (if not nil) as its JSON body. A 2xx
// response is returned for the caller to read and close; any other status
// becomes an *Error.
func (c *Client) send(ctx context.Context, method, path string, in any) (*http.Response, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("media worker %s: encode request: %w", path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, fmt.Errorf("media worker %s: %w", path, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("media worker %s: %w", path, err)
	}
	if resp.StatusCode/100 == 3 {
		resp.Body.Close()
		return nil, protocolError(resp.StatusCode, path, "the worker answered with a redirect")
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorResponse))
		var eb ErrorBody
		if json.Unmarshal(raw, &eb) != nil || eb.Code == "" {
			return nil, &Error{Status: resp.StatusCode, Code: CodeUnavailable,
				Message: fmt.Sprintf("unexpected %d response from %s", resp.StatusCode, path)}
		}
		return nil, &Error{Status: resp.StatusCode,
			Code:    truncUTF8(eb.Code, maxErrorCode),
			Message: truncUTF8(eb.Message, maxErrorMessage)}
	}
	return resp, nil
}
