// Package objectstore is MediaVault's S3 client: the handful of calls the
// ingest inbox needs (multipart uploads, presigned part URLs, reads,
// listing, deletes, one lifecycle rule), path-style, standard library only.
// It is written for S3-compatible stores such as Garage and keeps to the
// calls every one of them implements.
package objectstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// maxXMLBody bounds every XML answer read into memory; a store that sends
// more is broken or hostile.
const maxXMLBody = 4 << 20

// Config names a store and the key used on it.
type Config struct {
	// Endpoint is the store's base URL, e.g. https://s3.example.org:8443.
	// Buckets are addressed path-style below it.
	Endpoint string
	// Region is the store's region name (Garage's s3_region).
	Region    string
	AccessKey string
	SecretKey string
	// HTTPClient carries the TLS settings. It must not follow redirects;
	// nil means a client with sane timeouts that does not.
	HTTPClient *http.Client
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Client talks to one store. It is safe for concurrent use.
type Client struct {
	base *url.URL
	sig  signer
	hc   *http.Client
	now  func() time.Time
}

// New checks cfg and returns a client.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("objectstore: endpoint %q is not an http(s) base URL", cfg.Endpoint)
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if cfg.Region == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("objectstore: region, access key and secret key are required")
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 0}
	}
	// A redirect would carry our Authorization header to wherever the
	// store points; S3 never needs one when addressed path-style.
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Client{base: u, sig: signer{cfg.AccessKey, cfg.SecretKey, cfg.Region}, hc: &c, now: now}, nil
}

// Error is a store's error answer.
type Error struct {
	Status    int
	Code      string
	Message   string
	RequestID string
}

func (e *Error) Error() string {
	return fmt.Sprintf("objectstore: %d %s: %s", e.Status, e.Code, e.Message)
}

// IsNotFound reports whether err is a missing bucket, key or upload.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == http.StatusNotFound || e.Code == "NoSuchKey" || e.Code == "NoSuchUpload" || e.Code == "NoSuchBucket")
}

var bucketRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

func checkName(bucket, key string) error {
	if !bucketRE.MatchString(bucket) {
		return fmt.Errorf("objectstore: bad bucket name %q", bucket)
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

// do signs and sends a request; a status outside 2xx (and the 200 with an
// error body that CompleteMultipartUpload may send) becomes *Error.
func (c *Client) do(ctx context.Context, method string, u *url.URL, hdr http.Header, body io.Reader, size int64, payloadHash string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("objectstore: %s: %w", method, err)
	}
	if body != nil {
		req.ContentLength = size
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	c.sig.signHeaders(req, payloadHash, c.now())
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("objectstore: %s %s: %w", method, u.Path, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

func readError(resp *http.Response) error {
	e := &Error{Status: resp.StatusCode, Code: http.StatusText(resp.StatusCode)}
	var x struct {
		Code      string
		Message   string
		RequestID string `xml:"RequestId"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxXMLBody))
	if xml.Unmarshal(b, &x) == nil && x.Code != "" {
		e.Code, e.Message, e.RequestID = x.Code, x.Message, x.RequestID
	}
	return e
}

func decodeXML(resp *http.Response, v any) error {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxXMLBody+1))
	if err != nil {
		return fmt.Errorf("objectstore: reading answer: %w", err)
	}
	if len(b) > maxXMLBody {
		return errors.New("objectstore: answer too large")
	}
	if bytes.Contains(b[:min(len(b), 256)], []byte("<Error>")) {
		return readError(&http.Response{StatusCode: resp.StatusCode, Body: io.NopCloser(bytes.NewReader(b))})
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return fmt.Errorf("objectstore: bad answer: %w", err)
	}
	return nil
}

// PutObject stores a small object in one request (its body is hashed and
// signed). Use a multipart upload for media.
func (c *Client) PutObject(ctx context.Context, bucket, key string, body []byte, contentType string) (etag string, err error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	resp, err := c.do(ctx, http.MethodPut, c.objectURL(bucket, key, nil), h, bytes.NewReader(body), int64(len(body)), hashOf(body))
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	return resp.Header.Get("ETag"), nil
}

// ObjectInfo is what HeadObject tells.
type ObjectInfo struct {
	Size         int64
	ETag         string
	ContentType  string
	LastModified time.Time
}

// HeadObject returns an object's size and ETag.
func (c *Client) HeadObject(ctx context.Context, bucket, key string) (ObjectInfo, error) {
	if err := checkName(bucket, key); err != nil {
		return ObjectInfo{}, err
	}
	resp, err := c.do(ctx, http.MethodHead, c.objectURL(bucket, key, nil), nil, nil, 0, emptyHash)
	if err != nil {
		return ObjectInfo{}, err
	}
	resp.Body.Close()
	lm, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return ObjectInfo{Size: resp.ContentLength, ETag: resp.Header.Get("ETag"), ContentType: resp.Header.Get("Content-Type"), LastModified: lm}, nil
}

// GetObject reads length bytes from offset (length < 0: to the end). The
// caller closes the body.
func (c *Client) GetObject(ctx context.Context, bucket, key string, offset, length int64) (io.ReadCloser, error) {
	if err := checkName(bucket, key); err != nil {
		return nil, err
	}
	h := http.Header{}
	switch {
	case length > 0:
		h.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	case offset > 0:
		h.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := c.do(ctx, http.MethodGet, c.objectURL(bucket, key, nil), h, nil, 0, emptyHash)
	if err != nil {
		return nil, err
	}
	if h.Get("Range") != "" && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("objectstore: range ignored (status %d)", resp.StatusCode)
	}
	return resp.Body, nil
}

// DeleteObject removes an object; a missing one is not an error (S3 says
// 204 either way).
func (c *Client) DeleteObject(ctx context.Context, bucket, key string) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodDelete, c.objectURL(bucket, key, nil), nil, nil, 0, emptyHash)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// CreateMultipartUpload starts an upload and returns its id.
func (c *Client) CreateMultipartUpload(ctx context.Context, bucket, key, contentType string) (string, error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	resp, err := c.do(ctx, http.MethodPost, c.objectURL(bucket, key, url.Values{"uploads": {""}}), h, nil, 0, emptyHash)
	if err != nil {
		return "", err
	}
	var x struct{ UploadId string }
	if err := decodeXML(resp, &x); err != nil {
		return "", err
	}
	if x.UploadId == "" {
		return "", errors.New("objectstore: no upload id in answer")
	}
	return x.UploadId, nil
}

func partQuery(uploadID string, part int) url.Values {
	return url.Values{"partNumber": {strconv.Itoa(part)}, "uploadId": {uploadID}}
}

func checkPart(uploadID string, part int) error {
	if uploadID == "" || part < 1 || part > 10000 {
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

// UploadPart sends one part from the server itself (the body is streamed
// and not hashed first).
func (c *Client) UploadPart(ctx context.Context, bucket, key, uploadID string, part int, body io.Reader, size int64) (etag string, err error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	if err := checkPart(uploadID, part); err != nil {
		return "", err
	}
	resp, err := c.do(ctx, http.MethodPut, c.objectURL(bucket, key, partQuery(uploadID, part)), nil, body, size, unsignedPayload)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	return resp.Header.Get("ETag"), nil
}

// Part is one uploaded part.
type Part struct {
	PartNumber int
	ETag       string
	Size       int64 `xml:",omitempty"`
}

// CompleteMultipartUpload joins the parts, in order, into the object.
func (c *Client) CompleteMultipartUpload(ctx context.Context, bucket, key, uploadID string, parts []Part) (etag string, err error) {
	if err := checkName(bucket, key); err != nil {
		return "", err
	}
	if uploadID == "" || len(parts) == 0 {
		return "", errors.New("objectstore: upload id and parts are required")
	}
	type xpart struct {
		PartNumber int
		ETag       string
	}
	body := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []xpart  `xml:"Part"`
	}{}
	for i, p := range parts {
		if p.PartNumber <= 0 || (i > 0 && p.PartNumber <= parts[i-1].PartNumber) {
			return "", errors.New("objectstore: parts must be in ascending order")
		}
		body.Parts = append(body.Parts, xpart{p.PartNumber, p.ETag})
	}
	b, err := xml.Marshal(body)
	if err != nil {
		return "", err
	}
	h := http.Header{"Content-Type": {"application/xml"}}
	resp, err := c.do(ctx, http.MethodPost, c.objectURL(bucket, key, url.Values{"uploadId": {uploadID}}), h, bytes.NewReader(b), int64(len(b)), hashOf(b))
	if err != nil {
		return "", err
	}
	var x struct{ ETag string }
	if err := decodeXML(resp, &x); err != nil {
		return "", err
	}
	return x.ETag, nil
}

// AbortMultipartUpload drops an upload and its parts.
func (c *Client) AbortMultipartUpload(ctx context.Context, bucket, key, uploadID string) error {
	if err := checkName(bucket, key); err != nil {
		return err
	}
	if uploadID == "" {
		return errors.New("objectstore: upload id is required")
	}
	resp, err := c.do(ctx, http.MethodDelete, c.objectURL(bucket, key, url.Values{"uploadId": {uploadID}}), nil, nil, 0, emptyHash)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ListParts returns every part uploaded so far, following pages.
func (c *Client) ListParts(ctx context.Context, bucket, key, uploadID string) ([]Part, error) {
	if err := checkName(bucket, key); err != nil {
		return nil, err
	}
	var out []Part
	marker := ""
	for range 10001 {
		q := url.Values{"uploadId": {uploadID}}
		if marker != "" {
			q.Set("part-number-marker", marker)
		}
		resp, err := c.do(ctx, http.MethodGet, c.objectURL(bucket, key, q), nil, nil, 0, emptyHash)
		if err != nil {
			return nil, err
		}
		var x struct {
			IsTruncated          bool
			NextPartNumberMarker string
			Parts                []Part `xml:"Part"`
		}
		if err := decodeXML(resp, &x); err != nil {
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

// ListMultipartUploads lists unfinished uploads under prefix (one page of
// up to 1000; the sweep runs again rather than holding a cursor).
func (c *Client) ListMultipartUploads(ctx context.Context, bucket, prefix string) ([]Upload, error) {
	if !bucketRE.MatchString(bucket) {
		return nil, fmt.Errorf("objectstore: bad bucket name %q", bucket)
	}
	q := url.Values{"uploads": {""}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	resp, err := c.do(ctx, http.MethodGet, c.objectURL(bucket, "", q), nil, nil, 0, emptyHash)
	if err != nil {
		return nil, err
	}
	var x struct {
		Uploads []Upload `xml:"Upload"`
	}
	if err := decodeXML(resp, &x); err != nil {
		return nil, err
	}
	return x.Uploads, nil
}

// Object is one entry of a listing.
type Object struct {
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
}

// ListPage is one page of ListObjectsV2.
type ListPage struct {
	Objects []Object
	// Next continues the listing; empty on the last page.
	Next string
}

// ListObjects lists keys under prefix, one page at a time.
func (c *Client) ListObjects(ctx context.Context, bucket, prefix, cont string, max int) (ListPage, error) {
	if !bucketRE.MatchString(bucket) {
		return ListPage{}, fmt.Errorf("objectstore: bad bucket name %q", bucket)
	}
	q := url.Values{"list-type": {"2"}}
	if prefix != "" {
		q.Set("prefix", prefix)
	}
	if cont != "" {
		q.Set("continuation-token", cont)
	}
	if max > 0 {
		q.Set("max-keys", strconv.Itoa(max))
	}
	resp, err := c.do(ctx, http.MethodGet, c.objectURL(bucket, "", q), nil, nil, 0, emptyHash)
	if err != nil {
		return ListPage{}, err
	}
	var x struct {
		IsTruncated           bool
		NextContinuationToken string
		Contents              []Object
	}
	if err := decodeXML(resp, &x); err != nil {
		return ListPage{}, err
	}
	p := ListPage{Objects: x.Contents}
	if x.IsTruncated {
		if x.NextContinuationToken == "" || x.NextContinuationToken == cont {
			return ListPage{}, errors.New("objectstore: truncated listing without a new token")
		}
		p.Next = x.NextContinuationToken
	}
	return p, nil
}

// SetAbortIncompleteUploads sets the bucket's one lifecycle rule: drop
// multipart uploads not completed within days. It replaces any other
// lifecycle configuration on the bucket.
func (c *Client) SetAbortIncompleteUploads(ctx context.Context, bucket string, days int) error {
	if !bucketRE.MatchString(bucket) || days < 1 {
		return errors.New("objectstore: bucket and a positive number of days are required")
	}
	b := []byte(`<LifecycleConfiguration><Rule><ID>abort-incomplete-uploads</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter>` +
		`<AbortIncompleteMultipartUpload><DaysAfterInitiation>` + strconv.Itoa(days) +
		`</DaysAfterInitiation></AbortIncompleteMultipartUpload></Rule></LifecycleConfiguration>`)
	// S3 insists on a body checksum for this call; MD5 is the one every
	// store accepts. It guards against corruption, not an attacker.
	sum := md5.Sum(b)
	h := http.Header{"Content-Type": {"application/xml"}, "Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}}
	resp, err := c.do(ctx, http.MethodPut, c.objectURL(bucket, "", url.Values{"lifecycle": {""}}), h, bytes.NewReader(b), int64(len(b)), hashOf(b))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
