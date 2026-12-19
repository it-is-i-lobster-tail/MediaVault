package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestAccessWiring: the access service Start builds makes a library's
// key row and k/ object at create, and a delete through it retires the
// library's blobs, so that after the grace the sweeps leave no b/ or k/
// object of it, while another library keeps its own.
func TestAccessWiring(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	fs, err := objectstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	kfPath := testKeyFile(t)
	kf, err := os.ReadFile(kfPath)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := vault.ParseKeyFile(kf)
	if err != nil {
		t.Fatal(err)
	}
	keys := librarykeys.New(d, kr, fs)
	blobSvc := blobs.New(d, keys, fs, nil)
	const grace = time.Hour
	acc := newAccess(d, keys, blobSvc, grace)

	authSvc, err := auth.New(d, auth.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := authSvc.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Admin", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	actor := access.Actor{UserID: admin.ID, IsAdmin: true}
	create := func(name, kind string) string {
		t.Helper()
		l, err := acc.CreateLibrary(ctx, actor, access.LibraryInput{Name: name, Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_keys WHERE library_id = ?`, l.ID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("key rows of a new library: %d %v", n, err)
		}
		if _, err := fs.Head(ctx, "k/"+l.ID+"/1"); err != nil {
			t.Fatalf("k/ object of a new library: %v", err)
		}
		return l.ID
	}
	lib, other := create("Films", "movies"), create("Songs", "music")

	publish := func(l string, commit bool) blobs.Blob {
		t.Helper()
		b, err := blobSvc.Publish(ctx, blobs.PublishRequest{LibraryID: l, Kind: blobs.Original, Size: 3, Reader: bytes.NewReader([]byte("abc"))})
		if err != nil {
			t.Fatal(err)
		}
		if commit {
			if err := db.Tx(ctx, d, func(tx *sql.Tx) error { return blobSvc.Commit(ctx, tx, b.ID, l) }); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	committed, staging, kept := publish(lib, true), publish(lib, false), publish(other, true)

	if err := acc.DeleteLibrary(ctx, actor, lib); err != nil {
		t.Fatal(err)
	}
	for _, b := range []blobs.Blob{committed, staging} {
		got, err := blobSvc.Get(ctx, b.ID)
		if err != nil || got.State != blobs.Retired {
			t.Fatalf("a deleted library's blob: %+v %v", got, err)
		}
		if _, err := blobSvc.Open(ctx, b.ID); !errors.Is(err, blobs.ErrNotFound) {
			t.Fatalf("open of a deleted library's blob: %v", err)
		}
	}

	now := time.Now()
	if c, err := blobSvc.Sweep(ctx, now.Add(grace/2)); err != nil || c.Deleted != 0 {
		t.Fatalf("inside the grace: %+v %v", c, err)
	}
	if c, err := blobSvc.Sweep(ctx, now.Add(2*grace)); err != nil || c.Deleted != 2 {
		t.Fatalf("after the grace: %+v %v", c, err)
	}
	if c, err := blobSvc.SweepStrays(ctx, now); err != nil || c.Keys != 1 {
		t.Fatalf("stray pass: %+v %v", c, err)
	}
	list := func(prefix string) []string {
		t.Helper()
		es, _, err := fs.List(ctx, prefix, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			out = append(out, e.Key)
		}
		return out
	}
	if got := list("b/"); len(got) != 1 || got[0] != blobs.Key(kept.ID) {
		t.Fatalf("b/ holds %q, want only the other library's blob", got)
	}
	if got := list("k/"); len(got) != 1 || got[0] != "k/"+other+"/1" {
		t.Fatalf("k/ holds %q, want only the other library's key", got)
	}
}
