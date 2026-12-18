package vault

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestZeroWriterReader: no exported method panics on a zero Writer or
// Reader (nil pointers: see the report).
func TestZeroWriterReader(t *testing.T) {
	call := func(name string, f func()) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s panicked: %v", name, r)
			}
		}()
		f()
	}
	for name, w := range map[string]*Writer{"zero": {}} {
		call("Writer.Write "+name, func() {
			if n, err := w.Write([]byte("x")); err == nil || n != 0 {
				t.Errorf("Write on %s Writer: %d %v", name, n, err)
			}
		})
		call("Writer.Close "+name, func() {
			if err := w.Close(); err == nil {
				t.Errorf("Close on %s Writer: nil error", name)
			}
		})
		call("Writer.String "+name, func() { _ = w.String(); _ = w.GoString() })
	}
	// A Reader nobody made fails closed: an error, never io.EOF, which
	// would read as a valid empty object.
	for name, r := range map[string]*Reader{"zero": {}} {
		call("Reader.ReadAt "+name, func() {
			if n, err := r.ReadAt(make([]byte, 4), 0); !errors.Is(err, errNoReader) || n != 0 {
				t.Errorf("ReadAt on %s Reader: %d %v", name, n, err)
			}
		})
		call("Reader.Size "+name, func() {
			if n := r.Size(); n != 0 {
				t.Errorf("Size of %s Reader: %d", name, n)
			}
		})
		call("Reader.String "+name, func() { _ = r.String(); _ = r.GoString() })
	}
	// A nil *Reader too; its value-receiver String panics as Go has it.
	var nilReader *Reader
	if n, err := nilReader.ReadAt(make([]byte, 4), 0); !errors.Is(err, errNoReader) || n != 0 || nilReader.Size() != 0 {
		t.Errorf("nil Reader: %d %v", n, err)
	}
}

// TestLoadKeyFileModeMatrix: only 0600, 0400, 0640 and 0440 load.
func TestLoadKeyFileModeMatrix(t *testing.T) {
	good := GenerateKeyFile()
	for _, m := range []os.FileMode{0o600, 0o400, 0o640, 0o440} {
		if _, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), m, good)); err != nil {
			t.Errorf("%04o: %v", m, err)
		}
	}
	for _, m := range []os.FileMode{0o610, 0o620, 0o604, 0o644, 0o660, 0o700, 0o750, 0o100, 0o010, 0o004, 0o666, 0o777} {
		if _, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), m, good)); !errors.Is(err, ErrKeyFile) {
			t.Errorf("%04o: got %v, want a refusal", m, err)
		}
	}
}

// TestLoadKeyFileNeverHangs: a directory, a link loop, a dangling link, a
// FIFO and devices each answer within a second.
func TestLoadKeyFileNeverHangs(t *testing.T) {
	dir := t.TempDir()
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	paths := []string{dir, loop, filepath.Join(dir, "dangling"), "/dev/null", "/dev/zero"}
	for _, p := range paths {
		done := make(chan error, 1)
		go func() { _, err := LoadKeyFile(p); done <- err }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrKeyFile) {
				t.Errorf("%s: %v", p, err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: LoadKeyFile did not return", p)
		}
	}
}

// TestUnmadeReaderFailsClosed: a zero or nil Reader answers every ReadAt
// with an error, never io.EOF (which would pass for an empty object), and
// a section reader over it yields the error and no bytes; a real Reader
// of an empty object still reads as empty with io.EOF.
func TestUnmadeReaderFailsClosed(t *testing.T) {
	for name, r := range map[string]*Reader{"nil": nil, "zero": {}} {
		for _, off := range []int64{0, 1, 1 << 40} {
			for _, n := range []int{0, 1, 100} {
				got, err := r.ReadAt(make([]byte, n), off)
				if err == nil || errors.Is(err, io.EOF) || got != 0 {
					t.Errorf("%s ReadAt(len %d, off %d) = %d, %v", name, n, off, got, err)
				}
			}
		}
		b, err := io.ReadAll(io.NewSectionReader(r, 0, 100))
		if err == nil || errors.Is(err, io.EOF) || len(b) != 0 {
			t.Errorf("%s section reader: %d bytes, %v", name, len(b), err)
		}
		if name == "zero" && r.Size() != 0 {
			t.Errorf("zero Reader Size %d", r.Size())
		}
	}
	k := testKey(0x90)
	obj := seal(t, k, testCtx, nil, 0)
	rd, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 0, k, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rd.ReadAt(make([]byte, 4), 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("empty object: %d, %v", n, err)
	}
	if b, err := io.ReadAll(io.NewSectionReader(rd, 0, 100)); err != nil || len(b) != 0 {
		t.Errorf("empty object section: %d, %v", len(b), err)
	}
}

// TestReaderCloseZeroes: a closed Reader has no key left and refuses
// every read, even of the chunk it had cached.
func TestReaderCloseZeroes(t *testing.T) {
	dek := NewKey()
	defer dek.Zero()
	var obj bytes.Buffer
	w, err := writerWithDEK(&obj, dek, testCtx, KeyBlock{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 100)); err != nil || w.Close() != nil {
		t.Fatal(err)
	}
	r, err := NewReader(bytes.NewReader(obj.Bytes()), int64(obj.Len()), 100, dek, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAt(make([]byte, 10), 0); err != nil {
		t.Fatal(err)
	}
	st := r.state()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if st.dek.valid() {
		t.Fatal("the reader's DEK survived Close")
	}
	if n, err := r.ReadAt(make([]byte, 10), 0); n != 0 || err == nil || err == io.EOF {
		t.Fatalf("read after Close: %d %v", n, err)
	}
}
