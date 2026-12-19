package edgenode

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// stateFile is the edge's state in the data directory: who it is, how it
// signs in to the core and the ticket key, nothing else (no title, no
// user data). Its content is never logged.
const stateFile = "edge.json"

// state is edge.json in memory. The credential and the ticket key are
// vault.Keys, so both stay two pointers from anything that prints
// (section 18.11); the credential is, like a key, 32 random bytes.
type state struct {
	edgeID    string
	coreURL   string
	objectURL string
	// credential is the one the core knows as current. pending is a new
	// one the core answered and has not seen used yet: it is on disk before
	// any call presents it, and becomes current once a call with it is
	// accepted.
	credential vault.Key
	pending    vault.Key
	hasPending bool
	ticketKey  vault.Key
	// rotatedAt is when the credential was last replaced (or enrolled);
	// rotatingSince is set, and saved, before a rotation is sent, so a
	// restart finishes one that was cut short.
	rotatedAt     int64
	rotatingSince int64
	// purgeSeq is the last hot-cache purge counter applied.
	purgeSeq int64
}

// stateHead is everything in edge.json but the two secrets.
type stateHead struct {
	EdgeID        string `json:"edge_id"`
	CoreURL       string `json:"core_url"`
	ObjectURL     string `json:"object_url"`
	RotatedAt     int64  `json:"rotated_at"`
	RotatingSince int64  `json:"rotating_since"`
	PurgeSeq      int64  `json:"purge_seq"`
}

// keyField decodes a base64url secret straight into a vault.Key, so the
// decoded bytes never sit in a string.
type keyField struct {
	k  vault.Key
	ok bool
}

func (f *keyField) UnmarshalJSON(b []byte) error {
	if len(b) != 2+base64.RawURLEncoding.EncodedLen(vault.KeySize) || b[0] != '"' || b[len(b)-1] != '"' {
		return errors.New("want base64url of 32 bytes")
	}
	var raw [vault.KeySize]byte
	defer clear(raw[:])
	if n, err := base64.RawURLEncoding.Decode(raw[:], b[1:len(b)-1]); err != nil || n != vault.KeySize {
		return errors.New("want base64url of 32 bytes")
	}
	k, err := vault.KeyFromBytes(raw[:])
	if err != nil {
		return err
	}
	f.k, f.ok = k, true
	return nil
}

// stateJSON is edge.json as read.
type stateJSON struct {
	stateHead
	Credential keyField `json:"credential"`
	Pending    keyField `json:"pending_credential"`
	TicketKey  keyField `json:"ticket_key"`
}

var errNoState = errors.New("edgenode: not enrolled yet")

// loadState reads edge.json from the data directory; errNoState when there
// is none.
func loadState(root *os.Root) (state, error) {
	b, err := root.ReadFile(stateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, errNoState
	}
	if err != nil {
		return state{}, fmt.Errorf("edgenode: reading %s: %w", stateFile, unwrapPath(err))
	}
	defer clear(b)
	var j stateJSON
	// The decoder's error can quote the file; it is dropped.
	if json.Unmarshal(b, &j) != nil || j.EdgeID == "" || !j.Credential.ok || !j.TicketKey.ok {
		return state{}, fmt.Errorf("edgenode: %s in %s is not a valid state file; remove it and enrol the edge again", stateFile, envDataDir)
	}
	return state{
		edgeID: j.EdgeID, coreURL: j.CoreURL, objectURL: j.ObjectURL, credential: j.Credential.k, pending: j.Pending.k, hasPending: j.Pending.ok, ticketKey: j.TicketKey.k,
		rotatedAt: j.RotatedAt, rotatingSince: j.RotatingSince, purgeSeq: j.PurgeSeq,
	}, nil
}

// saveState writes edge.json atomically (writeAtomic).
func saveState(root *os.Root, st state) error {
	head, err := json.Marshal(stateHead{st.edgeID, st.coreURL, st.objectURL, st.rotatedAt, st.rotatingSince, st.purgeSeq})
	if err != nil {
		return fmt.Errorf("edgenode: state: %w", err)
	}
	var b bytes.Buffer
	b.Grow(len(head) + 192) // one allocation: no stale copy of a secret is left behind
	defer func() { clear(b.Bytes()[:b.Cap()]) }()
	b.Write(head[:len(head)-1])
	b.WriteString(`,"credential":"`)
	if err := st.credential.WriteBase64URL(&b); err != nil {
		return fmt.Errorf("edgenode: state: %w", err)
	}
	if st.hasPending {
		b.WriteString(`","pending_credential":"`)
		if err := st.pending.WriteBase64URL(&b); err != nil {
			return fmt.Errorf("edgenode: state: %w", err)
		}
	}
	b.WriteString(`","ticket_key":"`)
	if err := st.ticketKey.WriteBase64URL(&b); err != nil {
		return fmt.Errorf("edgenode: state: %w", err)
	}
	b.WriteString("\"}\n")
	return writeAtomic(root, stateFile, b.Bytes())
}

// writeAtomic writes a file of the data directory atomically: a
// temporary file, synced, renamed over the old one, and the directory
// synced, so a crash leaves the old content or the new, never a mix.
// Mode 0600 whatever the umask.
func writeAtomic(root *os.Root, name string, b []byte) (err error) {
	tmp := name + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	defer func() {
		if err != nil {
			f.Close()
			_ = root.Remove(tmp)
		}
	}()
	if err = f.Chmod(0o600); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	if _, err = f.Write(b); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	if err = root.Rename(tmp, name); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	d, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("edgenode: writing %s: %w", name, unwrapPath(err))
	}
	return nil
}
