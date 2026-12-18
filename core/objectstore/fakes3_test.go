package objectstore

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testSecret stands in for config.Secret.
type testSecret string

func (s testSecret) Reveal() string { return string(s) }
func (testSecret) String() string   { return "[redacted]" }
func (testSecret) GoString() string { return "[redacted]" }

// The rest of config.Secret's redaction, so a Config holding testSecrets
// prints like one holding config.Secrets.
func (testSecret) Format(f fmt.State, _ rune)   { io.WriteString(f, "[redacted]") }
func (testSecret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (testSecret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }

const (
	fakeAccessKey = "GKfakeaccesskey0123456789"
	fakeSecretKey = "fakesecretkey0123456789abcdef"
	fakeRegion    = "garage"
	fakeBucket    = "mediavault-test"
)

// fakeS3 is an in-process S3 store with just the calls this package
// makes. It checks every request's SigV4 signature, payload hash and
// SHA-256 checksum the way a real store would, and lets a test answer
// any request itself through hook.
type fakeS3 struct {
	t   *testing.T
	srv *httptest.Server
	sig signer

	mu       sync.Mutex
	objects  map[string][]byte
	uploads  map[string]*fakeUpload
	nextID   int
	requests int
	// uploadsPage is the page size of upload listings.
	uploadsPage int
	// lifecycle is the bucket's last lifecycle configuration.
	lifecycle []byte
	// hook, when set, sees every correctly signed request first and
	// answers it by returning true.
	hook func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

type fakeUpload struct {
	key         string
	checksummed bool
	parts       map[int][]byte
	initiated   time.Time
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{
		t:           t,
		sig:         signer{creds: newCreds(fakeAccessKey, fakeSecretKey), region: fakeRegion},
		objects:     map[string][]byte{},
		uploads:     map[string]*fakeUpload{},
		uploadsPage: 1000,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// client returns a client of f with small parts and fast retries.
func (f *fakeS3) client(t *testing.T) *Client {
	t.Helper()
	c, err := New(Config{
		Endpoint: f.srv.URL, Region: fakeRegion,
		AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey),
		RequestTimeout: 5 * time.Second, IdleTimeout: 300 * time.Millisecond, StreamTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.minPart, c.unknownPart = 1024, 1024
	c.retry.base, c.retry.max = time.Millisecond, 5*time.Millisecond
	return c
}

func (f *fakeS3) setHook(h func(w http.ResponseWriter, r *http.Request, body []byte) bool) {
	f.mu.Lock()
	f.hook = h
	f.mu.Unlock()
}

func (f *fakeS3) pendingUploads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func s3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message><RequestId>fake</RequestId></Error>", code, msg)
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return
	}
	if code, msg := f.verify(r, body); code != "" {
		s3Error(w, http.StatusForbidden, code, msg)
		return
	}
	if sum := r.Header.Get("X-Amz-Checksum-Sha256"); sum != "" && sum != checksum(body) {
		s3Error(w, http.StatusBadRequest, "BadDigest", "checksum mismatch")
		return
	}
	f.mu.Lock()
	f.requests++
	hook := f.hook
	f.mu.Unlock()
	if hook != nil && hook(w, r, body) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != fakeBucket {
		s3Error(w, http.StatusNotFound, "NoSuchBucket", "no such bucket")
		return
	}
	q := r.URL.Query()
	switch {
	case key == "" && r.Method == http.MethodGet && q.Get("list-type") == "2":
		f.listObjects(w, q)
	case key == "" && r.Method == http.MethodGet && q.Has("uploads"):
		f.listUploads(w, q)
	case key == "" && r.Method == http.MethodPut && q.Has("lifecycle"):
		f.lifecycle = body
	case key == "":
		s3Error(w, http.StatusNotImplemented, "NotImplemented", "bucket call")
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.nextID++
		id := fmt.Sprintf("upload-%04d", f.nextID)
		f.uploads[id] = &fakeUpload{key: key, checksummed: r.Header.Get("X-Amz-Checksum-Algorithm") == "SHA256", parts: map[int][]byte{}, initiated: time.Now()}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", bucket, key, id)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		u := f.uploads[q.Get("uploadId")]
		n, err := strconv.Atoi(q.Get("partNumber"))
		if u == nil || u.key != key || err != nil {
			s3Error(w, http.StatusNotFound, "NoSuchUpload", "no such upload")
			return
		}
		if u.checksummed && r.Header.Get("X-Amz-Checksum-Sha256") == "" {
			s3Error(w, http.StatusBadRequest, "InvalidRequest", "checksum required")
			return
		}
		u.parts[n] = body
		w.Header().Set("ETag", etagOf(body))
		w.Header().Set("X-Amz-Checksum-Sha256", checksum(body))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.complete(w, q.Get("uploadId"), key, body)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		if u := f.uploads[q.Get("uploadId")]; u == nil || u.key != key {
			s3Error(w, http.StatusNotFound, "NoSuchUpload", "no such upload")
			return
		}
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.objects[key] = body
		w.Header().Set("ETag", etagOf(body))
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		f.get(w, r, key)
	default:
		s3Error(w, http.StatusNotImplemented, "NotImplemented", "call")
	}
}

func etagOf(b []byte) string {
	sum := md5.Sum(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// verify checks the request's signature from what arrived on the wire,
// as a store does, and returns an S3 error code when it fails.
func (f *fakeS3) verify(r *http.Request, body []byte) (code, msg string) {
	auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), algorithm+" ")
	if !ok {
		return "AccessDenied", "not signed"
	}
	fields := map[string]string{}
	for p := range strings.SplitSeq(auth, ", ") {
		k, v, _ := strings.Cut(p, "=")
		fields[k] = v
	}
	cred := strings.Split(fields["Credential"], "/")
	if len(cred) != 5 || cred[0] != fakeAccessKey || cred[2] != fakeRegion || cred[3] != service || cred[4] != "aws4_request" {
		return "InvalidAccessKeyId", "unknown key " + cred[0]
	}
	date, err := time.Parse(amzDate, r.Header.Get("X-Amz-Date"))
	if err != nil || cred[1] != date.Format(amzDay) || time.Since(date).Abs() > 15*time.Minute {
		return "RequestTimeTooSkewed", "bad date"
	}
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload != hashOf(body) {
		return "XAmzContentSHA256Mismatch", "payload hash"
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	for k := range r.Header {
		lk := strings.ToLower(k)
		if (strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type") && !slices.Contains(signed, lk) {
			return "AccessDenied", lk + " not signed"
		}
	}
	var hb strings.Builder
	for _, h := range signed {
		v := r.Header.Get(h)
		if h == "host" {
			v = r.Host
		}
		hb.WriteString(h + ":" + strings.TrimSpace(v) + "\n")
	}
	rawPath, _, _ := strings.Cut(r.RequestURI, "?")
	path, err := url.PathUnescape(rawPath)
	if err != nil {
		return "AccessDenied", "bad path"
	}
	creq := strings.Join([]string{r.Method, uriEncode(path, false), canonicalQuery(r.URL.Query()), hb.String(), fields["SignedHeaders"], payload}, "\n")
	if want := f.sig.signature(date, strings.Join(cred[1:], "/"), creq); want != fields["Signature"] {
		return "SignatureDoesNotMatch", "signature"
	}
	return "", ""
}

func (f *fakeS3) complete(w http.ResponseWriter, id, key string, body []byte) {
	u := f.uploads[id]
	if u == nil || u.key != key {
		s3Error(w, http.StatusNotFound, "NoSuchUpload", "no such upload")
		return
	}
	var x struct {
		Parts []struct {
			PartNumber     int
			ETag           string
			ChecksumSHA256 string
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &x); err != nil || len(x.Parts) == 0 {
		s3Error(w, http.StatusBadRequest, "MalformedXML", "parts")
		return
	}
	var obj []byte
	for i, p := range x.Parts {
		b, ok := u.parts[p.PartNumber]
		if !ok || p.ETag != etagOf(b) || (i > 0 && p.PartNumber <= x.Parts[i-1].PartNumber) {
			s3Error(w, http.StatusBadRequest, "InvalidPart", "part")
			return
		}
		if u.checksummed && p.ChecksumSHA256 != checksum(b) {
			s3Error(w, http.StatusBadRequest, "InvalidPart", "part checksum")
			return
		}
		obj = append(obj, b...)
	}
	f.objects[key] = obj
	delete(f.uploads, id)
	fmt.Fprintf(w, "<CompleteMultipartUploadResult><Key>%s</Key><ETag>\"x-%d\"</ETag></CompleteMultipartUploadResult>", key, len(x.Parts))
}

func (f *fakeS3) get(w http.ResponseWriter, r *http.Request, key string) {
	obj, ok := f.objects[key]
	if !ok {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s3Error(w, http.StatusNotFound, "NoSuchKey", "no such key")
		return
	}
	w.Header().Set("ETag", etagOf(obj))
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	rng := r.Header.Get("Range")
	if rng == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(obj)))
		if r.Method == http.MethodGet {
			w.Write(obj)
		}
		return
	}
	spec, _ := strings.CutPrefix(rng, "bytes=")
	first, last, _ := strings.Cut(spec, "-")
	a, err := strconv.ParseInt(first, 10, 64)
	size := int64(len(obj))
	if err != nil || a >= size {
		s3Error(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "range")
		return
	}
	b := size - 1
	if last != "" {
		if b2, err := strconv.ParseInt(last, 10, 64); err == nil && b2 < b {
			b = b2
		}
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, size))
	w.Header().Set("Content-Length", strconv.FormatInt(b-a+1, 10))
	w.WriteHeader(http.StatusPartialContent)
	w.Write(obj[a : b+1])
}

func (f *fakeS3) listObjects(w http.ResponseWriter, q url.Values) {
	prefix, after := q.Get("prefix"), q.Get("start-after")
	max, err := strconv.Atoi(q.Get("max-keys"))
	if err != nil || max < 1 {
		max = 1000
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	trunc := len(keys) > max
	if trunc {
		keys = keys[:max]
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "<ListBucketResult><IsTruncated>%t</IsTruncated><KeyCount>%d</KeyCount>", trunc, len(keys))
	for _, k := range keys {
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-12-18T10:00:00.000Z</LastModified></Contents>", k, len(f.objects[k]))
	}
	b.WriteString("</ListBucketResult>")
	w.Write(b.Bytes())
}

func (f *fakeS3) listUploads(w http.ResponseWriter, q url.Values) {
	type entry struct{ key, id string }
	var all []entry
	for id, u := range f.uploads {
		if strings.HasPrefix(u.key, q.Get("prefix")) {
			all = append(all, entry{u.key, id})
		}
	}
	slices.SortFunc(all, func(a, b entry) int { return strings.Compare(a.key+"\x00"+a.id, b.key+"\x00"+b.id) })
	km, im := q.Get("key-marker"), q.Get("upload-id-marker")
	var page []entry
	for _, e := range all {
		if km != "" && (e.key < km || (e.key == km && e.id <= im)) {
			continue
		}
		page = append(page, e)
	}
	trunc := len(page) > f.uploadsPage
	if trunc {
		page = page[:f.uploadsPage]
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "<ListMultipartUploadsResult><IsTruncated>%t</IsTruncated>", trunc)
	if trunc {
		last := page[len(page)-1]
		fmt.Fprintf(&b, "<NextKeyMarker>%s</NextKeyMarker><NextUploadIdMarker>%s</NextUploadIdMarker>", last.key, last.id)
	}
	for _, e := range page {
		fmt.Fprintf(&b, "<Upload><Key>%s</Key><UploadId>%s</UploadId><Initiated>%s</Initiated></Upload>",
			e.key, e.id, f.uploads[e.id].initiated.UTC().Format(time.RFC3339Nano))
	}
	b.WriteString("</ListMultipartUploadsResult>")
	w.Write(b.Bytes())
}
