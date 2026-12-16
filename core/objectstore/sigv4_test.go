package objectstore

import (
	"net/http"
	"net/url"
	"testing"
	"time"
)

// The examples in AWS's "Authenticating Requests (AWS Signature Version
// 4)" guide for S3, with their published signatures.
var (
	awsExampleSigner = signer{accessKey: "AKIAIOSFODNN7EXAMPLE", secretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", region: "us-east-1"}
	awsExampleTime   = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
)

func TestSignHeadersAWSExampleGetObject(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	awsExampleSigner.signHeaders(req, emptyHash, awsExampleTime)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestPresignAWSExample(t *testing.T) {
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	got := awsExampleSigner.presign(http.MethodGet, u, 86400*time.Second, awsExampleTime)
	pu, err := url.Parse(got)
	if err != nil || pu.Query().Get("X-Amz-Signature") != "aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404" {
		t.Fatalf("presigned URL %s", got)
	}
}

func TestURIEncode(t *testing.T) {
	for in, want := range map[string]string{
		"a b/c":     "a%20b/c",
		"é~._-":     "%C3%A9~._-",
		"x+y=z&?#*": "x%2By%3Dz%26%3F%23%2A",
	} {
		if got := uriEncode(in, false); got != want {
			t.Errorf("uriEncode(%q) = %q, want %q", in, got, want)
		}
	}
	if got := uriEncode("a/b", true); got != "a%2Fb" {
		t.Errorf("slash encoded = %q", got)
	}
}

func TestObjectURLKeepsKeyBytes(t *testing.T) {
	c, err := New(Config{Endpoint: "https://s3.test:8443/", Region: "garage", AccessKey: "k", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	u := c.objectURL("inbox", "a b/ü+?.mkv", url.Values{"uploadId": {"x y"}})
	if got, want := u.String(), "https://s3.test:8443/inbox/a%20b/%C3%BC%2B%3F.mkv?uploadId=x%20y"; got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
	if got := canonicalURI(u); got != "/inbox/a%20b/%C3%BC%2B%3F.mkv" {
		t.Fatalf("canonical URI %s", got)
	}
}

func TestNewRefusesBadEndpoints(t *testing.T) {
	for _, ep := range []string{"", "ftp://x", "https://u:p@x", "https://x/?a=b", "x"} {
		if _, err := New(Config{Endpoint: ep, Region: "r", AccessKey: "k", SecretKey: "s"}); err == nil {
			t.Errorf("endpoint %q accepted", ep)
		}
	}
}

func TestNamesChecked(t *testing.T) {
	c, _ := New(Config{Endpoint: "https://s3.test", Region: "r", AccessKey: "k", SecretKey: "s"})
	for _, tc := range []struct{ bucket, key string }{
		{"Inbox", "k"}, {"inbox", ""}, {"inbox", "a\nb"}, {"inbox", string([]byte{0xff})}, {"in/box", "k"},
	} {
		if _, err := c.PresignGetObject(tc.bucket, tc.key, time.Minute); err == nil {
			t.Errorf("%q %q accepted", tc.bucket, tc.key)
		}
	}
	if _, err := c.PresignUploadPart("inbox", "k", "u", 10001, time.Minute); err == nil {
		t.Error("part 10001 accepted")
	}
	if _, err := c.PresignGetObject("inbox", "k", 8*24*time.Hour); err == nil {
		t.Error("8-day expiry accepted")
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	c, _ := New(Config{Endpoint: "https://s3.test", Region: "r", AccessKey: "k", SecretKey: "s"})
	if c.hc.CheckRedirect == nil {
		t.Fatal("client follows redirects")
	}
}
