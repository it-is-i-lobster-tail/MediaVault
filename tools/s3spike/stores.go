package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// store is what the spike exercises; one implementation per client.
type store interface {
	name() string
	put(ctx context.Context, key string, b []byte) error
	head(ctx context.Context, key string) (int64, error)
	get(ctx context.Context, key string, off, n int64) (io.ReadCloser, error)
	del(ctx context.Context, key string) error
	list(ctx context.Context, prefix, cont string, max int) ([]string, string, error)
	create(ctx context.Context, key string) (string, error)
	presignPart(ctx context.Context, key, upload string, part int, exp time.Duration) (string, error)
	uploadPart(ctx context.Context, key, upload string, part int, b []byte) (string, error)
	complete(ctx context.Context, key, upload string, parts []objectstore.Part) error
	abort(ctx context.Context, key, upload string) error
	listParts(ctx context.Context, key, upload string) (int, error)
	listUploads(ctx context.Context, prefix string) ([]string, error)
	lifecycle(ctx context.Context, days int) error
}

type lightStore struct {
	c      *objectstore.Client
	bucket string
}

func newLight(cfg objectstore.Config, bucket string) (*lightStore, error) {
	c, err := objectstore.New(cfg)
	return &lightStore{c, bucket}, err
}

func (s *lightStore) name() string { return "light" }
func (s *lightStore) put(ctx context.Context, k string, b []byte) error {
	_, err := s.c.PutObject(ctx, s.bucket, k, b, "application/octet-stream")
	return err
}
func (s *lightStore) head(ctx context.Context, k string) (int64, error) {
	i, err := s.c.HeadObject(ctx, s.bucket, k)
	return i.Size, err
}
func (s *lightStore) get(ctx context.Context, k string, off, n int64) (io.ReadCloser, error) {
	return s.c.GetObject(ctx, s.bucket, k, off, n)
}
func (s *lightStore) del(ctx context.Context, k string) error {
	return s.c.DeleteObject(ctx, s.bucket, k)
}
func (s *lightStore) list(ctx context.Context, p, cont string, max int) ([]string, string, error) {
	pg, err := s.c.ListObjects(ctx, s.bucket, p, cont, max)
	var keys []string
	for _, o := range pg.Objects {
		keys = append(keys, o.Key)
	}
	return keys, pg.Next, err
}
func (s *lightStore) create(ctx context.Context, k string) (string, error) {
	return s.c.CreateMultipartUpload(ctx, s.bucket, k, "application/octet-stream")
}
func (s *lightStore) presignPart(_ context.Context, k, u string, p int, exp time.Duration) (string, error) {
	return s.c.PresignUploadPart(s.bucket, k, u, p, exp)
}
func (s *lightStore) uploadPart(ctx context.Context, k, u string, p int, b []byte) (string, error) {
	return s.c.UploadPart(ctx, s.bucket, k, u, p, bytes.NewReader(b), int64(len(b)))
}
func (s *lightStore) complete(ctx context.Context, k, u string, parts []objectstore.Part) error {
	_, err := s.c.CompleteMultipartUpload(ctx, s.bucket, k, u, parts)
	return err
}
func (s *lightStore) abort(ctx context.Context, k, u string) error {
	return s.c.AbortMultipartUpload(ctx, s.bucket, k, u)
}
func (s *lightStore) listParts(ctx context.Context, k, u string) (int, error) {
	p, err := s.c.ListParts(ctx, s.bucket, k, u)
	return len(p), err
}
func (s *lightStore) listUploads(ctx context.Context, p string) ([]string, error) {
	us, err := s.c.ListMultipartUploads(ctx, s.bucket, p)
	var ids []string
	for _, u := range us {
		ids = append(ids, u.UploadID)
	}
	return ids, err
}
func (s *lightStore) lifecycle(ctx context.Context, days int) error {
	return s.c.SetAbortIncompleteUploads(ctx, s.bucket, days)
}

type sdkStore struct {
	c      *s3.Client
	pc     *s3.PresignClient
	bucket string
	label  string
}

// newSDK builds the client by hand rather than with config.LoadDefaultConfig,
// which would read ~/.aws, environment variables and instance metadata.
func newSDK(endpoint, region, ak, sk, bucket string, hc *http.Client, checksums string) *sdkStore {
	cfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(ak, sk, ""),
		HTTPClient:  hc,
	}
	label := "sdk"
	if checksums == "required" {
		cfg.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		cfg.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		label = "sdk-checksums-when-required"
	} else {
		label = "sdk-default-checksums"
	}
	c := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
	return &sdkStore{c: c, pc: s3.NewPresignClient(c), bucket: bucket, label: label}
}

func (s *sdkStore) name() string { return s.label }
func (s *sdkStore) b() *string   { return aws.String(s.bucket) }
func (s *sdkStore) put(ctx context.Context, k string, b []byte) error {
	_, err := s.c.PutObject(ctx, &s3.PutObjectInput{Bucket: s.b(), Key: &k, Body: bytes.NewReader(b), ContentType: aws.String("application/octet-stream")})
	return err
}
func (s *sdkStore) head(ctx context.Context, k string) (int64, error) {
	o, err := s.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: s.b(), Key: &k})
	if err != nil {
		return 0, err
	}
	return aws.ToInt64(o.ContentLength), nil
}
func (s *sdkStore) get(ctx context.Context, k string, off, n int64) (io.ReadCloser, error) {
	in := &s3.GetObjectInput{Bucket: s.b(), Key: &k}
	if n > 0 {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", off, off+n-1))
	}
	o, err := s.c.GetObject(ctx, in)
	if err != nil {
		return nil, err
	}
	return o.Body, nil
}
func (s *sdkStore) del(ctx context.Context, k string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: s.b(), Key: &k})
	return err
}
func (s *sdkStore) list(ctx context.Context, p, cont string, max int) ([]string, string, error) {
	in := &s3.ListObjectsV2Input{Bucket: s.b(), Prefix: &p, MaxKeys: aws.Int32(int32(max))}
	if cont != "" {
		in.ContinuationToken = &cont
	}
	o, err := s.c.ListObjectsV2(ctx, in)
	if err != nil {
		return nil, "", err
	}
	var keys []string
	for _, c := range o.Contents {
		keys = append(keys, aws.ToString(c.Key))
	}
	next := ""
	if aws.ToBool(o.IsTruncated) {
		next = aws.ToString(o.NextContinuationToken)
	}
	return keys, next, nil
}
func (s *sdkStore) create(ctx context.Context, k string) (string, error) {
	o, err := s.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: s.b(), Key: &k, ContentType: aws.String("application/octet-stream")})
	if err != nil {
		return "", err
	}
	return aws.ToString(o.UploadId), nil
}
func (s *sdkStore) presignPart(ctx context.Context, k, u string, p int, exp time.Duration) (string, error) {
	r, err := s.pc.PresignUploadPart(ctx, &s3.UploadPartInput{Bucket: s.b(), Key: &k, UploadId: &u, PartNumber: aws.Int32(int32(p))},
		func(o *s3.PresignOptions) { o.Expires = exp })
	if err != nil {
		return "", err
	}
	if len(r.SignedHeader) > 1 {
		// Anything beyond Host must be sent by the uploader too; record it.
		return r.URL, &signedHeadersNote{r.SignedHeader}
	}
	return r.URL, nil
}
func (s *sdkStore) uploadPart(ctx context.Context, k, u string, p int, b []byte) (string, error) {
	o, err := s.c.UploadPart(ctx, &s3.UploadPartInput{Bucket: s.b(), Key: &k, UploadId: &u, PartNumber: aws.Int32(int32(p)), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))})
	if err != nil {
		return "", err
	}
	return aws.ToString(o.ETag), nil
}
func (s *sdkStore) complete(ctx context.Context, k, u string, parts []objectstore.Part) error {
	var cp []types.CompletedPart
	for _, p := range parts {
		cp = append(cp, types.CompletedPart{PartNumber: aws.Int32(int32(p.PartNumber)), ETag: aws.String(p.ETag)})
	}
	_, err := s.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: s.b(), Key: &k, UploadId: &u, MultipartUpload: &types.CompletedMultipartUpload{Parts: cp}})
	return err
}
func (s *sdkStore) abort(ctx context.Context, k, u string) error {
	_, err := s.c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: s.b(), Key: &k, UploadId: &u})
	return err
}
func (s *sdkStore) listParts(ctx context.Context, k, u string) (int, error) {
	o, err := s.c.ListParts(ctx, &s3.ListPartsInput{Bucket: s.b(), Key: &k, UploadId: &u})
	if err != nil {
		return 0, err
	}
	return len(o.Parts), nil
}
func (s *sdkStore) listUploads(ctx context.Context, p string) ([]string, error) {
	o, err := s.c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: s.b(), Prefix: &p})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, u := range o.Uploads {
		ids = append(ids, aws.ToString(u.UploadId))
	}
	return ids, nil
}
func (s *sdkStore) lifecycle(ctx context.Context, days int) error {
	_, err := s.c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: s.b(),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID:                             aws.String("abort-incomplete-uploads"),
			Status:                         types.ExpirationStatusEnabled,
			Filter:                         &types.LifecycleRuleFilter{Prefix: aws.String("")},
			AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(int32(days))},
		}}},
	})
	return err
}

// signedHeadersNote reports a presigned URL that signs more than Host.
type signedHeadersNote struct{ h http.Header }

func (n *signedHeadersNote) Error() string { return fmt.Sprintf("presigned URL also signs %v", n.h) }

// putPresigned is the app's side: a plain PUT of the bytes to the URL.
func putPresigned(ctx context.Context, hc *http.Client, rawURL string, extra http.Header, b []byte) (string, error) {
	if _, err := url.Parse(rawURL); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	for k, v := range extra {
		if k != "Host" {
			req.Header[k] = v
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("presigned PUT: %d %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	return resp.Header.Get("ETag"), nil
}
