package server

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// deltaKeys are store keys of bytes 0x80 and above, which no other
// test's needles use.
var deltaKeys = [2][]byte{
	{0x83, 0x94, 0xa5, 0xb6, 0xc7, 0xd8, 0xe9, 0xfa, 0x8b, 0x9c, 0xad, 0xbe},
	{0xf3, 0xe2, 0xd1, 0xc0, 0xb9, 0xa8, 0x97, 0x86, 0xf5, 0xe4, 0xd3, 0xc2, 0xb1},
}

// TestCheckStoreNeverPrintsTheKeys: whatever the store answers, the
// error CheckStore returns and what it logs hold no window of either
// key, in any form secrettest knows; the settings print none either.
func TestCheckStoreNeverPrintsTheKeys(t *testing.T) {
	for _, code := range []string{"SignatureDoesNotMatch", "InvalidAccessKeyId", "AccessDenied", "InternalError"} {
		srv := refusingS3(t, 403, code, time.Time{})
		c := config.Store{Kind: config.StoreS3, Endpoint: srv.URL, Region: "garage", Bucket: "bucket-xyz",
			AccessKey: config.NewSecret(string(deltaKeys[0])), SecretKey: config.NewSecret(string(deltaKeys[1]))}
		st, err := OpenStore(c)
		if err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		err = CheckStore(context.Background(), c, st, slog.New(slog.NewJSONHandler(&logs, nil)))
		if err == nil {
			t.Fatal("check passed")
		}
		secrettest.NeverPrinted(t, "CheckStore error "+code, err, deltaKeys[0], deltaKeys[1])
		secrettest.NeverPrinted(t, "store settings", c, deltaKeys[0], deltaKeys[1])
		if herr := objectstore.Check(context.Background(), st); herr != nil {
			secrettest.NeverPrinted(t, "Check error "+code, herr, deltaKeys[0], deltaKeys[1])
		}
		if bytes.Contains(logs.Bytes(), deltaKeys[0][:4]) || bytes.Contains(logs.Bytes(), deltaKeys[1][:4]) {
			t.Errorf("%s: the log holds a key", code)
		}
	}
}
