package objectstore

import (
	"context"
	"io"
	"strings"
)

// S3 is a Store in one bucket of an S3 store, under an optional key
// prefix.
type S3 struct {
	c      *Client
	bucket string
	prefix string
	ready  *readiness
}

var _ Store = (*S3)(nil)

// NewS3 returns the Store for bucket; every key is stored under prefix
// ("" or a path ending in '/').
func NewS3(c *Client, bucket, prefix string) (*S3, error) {
	if err := checkBucket(bucket); err != nil {
		return nil, err
	}
	if prefix != "" && (!strings.HasSuffix(prefix, "/") || !validPrefix(prefix)) {
		return nil, ErrInvalidKey
	}
	return &S3{c: c, bucket: bucket, prefix: prefix, ready: &readiness{}}, nil
}

// Put streams r to the store (see Client.PutStream).
func (s *S3) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error {
	if !validKey(key) {
		return ErrInvalidKey
	}
	return s.c.PutStream(ctx, s.bucket, s.prefix+key, r, size, sha384)
}

// Get reads a range of key.
func (s *S3) Get(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	if !validKey(key) {
		return nil, ErrInvalidKey
	}
	body, _, err := s.c.GetObject(ctx, s.bucket, s.prefix+key, off, n)
	return body, err
}

// Head returns key's size.
func (s *S3) Head(ctx context.Context, key string) (int64, error) {
	if !validKey(key) {
		return 0, ErrInvalidKey
	}
	info, err := s.c.HeadObject(ctx, s.bucket, s.prefix+key)
	return info.Size, err
}

// Delete removes key.
func (s *S3) Delete(ctx context.Context, key string) error {
	if !validKey(key) {
		return ErrInvalidKey
	}
	return s.c.DeleteObject(ctx, s.bucket, s.prefix+key)
}

// List lists one page of keys.
func (s *S3) List(ctx context.Context, prefix, after string, limit int) ([]Entry, string, error) {
	limit, err := checkList(prefix, after, limit)
	if err != nil {
		return nil, "", err
	}
	startAfter := ""
	if after != "" {
		startAfter = s.prefix + after
	}
	objs, more, err := s.c.ListObjects(ctx, s.bucket, s.prefix+prefix, startAfter, limit)
	if err != nil {
		return nil, "", err
	}
	out := make([]Entry, len(objs))
	for i, o := range objs {
		out[i] = Entry{Key: strings.TrimPrefix(o.Key, s.prefix), Size: o.Size, Modified: o.LastModified}
	}
	next := ""
	if more && len(out) > 0 {
		next = out[len(out)-1].Key
	}
	return out, next, nil
}
