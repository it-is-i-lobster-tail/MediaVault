package console

import (
	"crypto/mldsa"
	"crypto/x509"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// mldsaLeaf issues an ML-DSA-65 server leaf for name under the lab's server root.
func mldsaLeaf(t *testing.T, lab *tlstest.Lab, name string) (*mldsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	must(t, err)
	c, err := transport.SignLeaf(lab.ServerRoot, lab.ServerRootKey, k.Public(), true, name, time.Hour)
	must(t, err)
	return k, c
}

type mapFS map[string]string

func (m mapFS) Open(name string) (fs.File, error) {
	f := fstest.MapFS{}
	for k, v := range m {
		f[k] = &fstest.MapFile{Data: []byte(v)}
	}
	return f.Open(name)
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }
func newGet(p string) *http.Request           { return httptest.NewRequest("GET", p, nil) }
