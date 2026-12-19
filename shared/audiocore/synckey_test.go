package audiocore

import (
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestSyncCursorKeyFromKeyFile: a cursor sealed under a key file's
// sync-cursor key opens under the same file read again (a restart), not
// under another file (another server line), and Open refuses no key.
func TestSyncCursorKeyFromKeyFile(t *testing.T) {
	key := func(file []byte) vault.Key {
		kr, e := vault.ParseKeyFile(file)
		if e != nil {
			t.Fatal(e)
		}
		k, e := kr.SyncCursorKey()
		if e != nil {
			t.Fatal(e)
		}
		return k
	}
	file := vault.GenerateKeyFile()
	cur := (&App{syncKey: key(file)}).sealSyncCursor("acct", []byte(`{"v":1}`))
	if p, ok := (&App{syncKey: key(file)}).openSyncCursor("acct", cur); !ok || string(p) != `{"v":1}` {
		t.Fatalf("cursor after a restart: %q %v", p, ok)
	}
	if _, ok := (&App{syncKey: key(vault.GenerateKeyFile())}).openSyncCursor("acct", cur); ok {
		t.Fatal("cursor opened under another server secret")
	}
	if _, e := Open(Config{StateDir: t.TempDir()}, nil, nil, logging.Discard()); e == nil {
		t.Fatal("opened without a sync cursor key")
	}
}
