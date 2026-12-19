package audiocore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Idempotency-Key support for state-changing listener routes (see
// docs/api-conventions.md): records are scoped to the account and the key,
// kept for IdempotencyRetention, and hold the request fingerprint and the
// final response. Replays return the stored response with
// "Idempotent-Replayed: true"; a different request under the same key is 422,
// a request still running is 409. 5xx, 401, 403, 408 and 429 are not stored.
// WriteCreation commits new object identities and their replay records together.
// Revision-guarded updates and naturally idempotent operations can record
// their result after the handler returns.

const IdempotencyRetention = 45 * 24 * time.Hour

// An in-progress record older than this is treated as abandoned.
const idempotencyStale = time.Minute

var idempotencyKey = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// A reservation belongs to one particular attempt. An abandoned attempt
// must not overwrite or release a later attempt that reclaimed the key.
type reservation struct {
	account, key, fingerprint string
	created                   int64
	// modules are the modules the response holds something of (Touch).
	modules *[]string
}

func (a reservation) save(ctx context.Context, tx *sql.Tx, r *recorder) error {
	var modules string
	if a.modules != nil {
		modules = strings.Join(*a.modules, ",")
	}
	res, err := tx.ExecContext(ctx, "UPDATE idempotency SET status=?,etag=?,location=?,content_type=?,body=COALESCE(?,x''),modules=? WHERE account_id=? AND key=? AND fingerprint=? AND created_ns=? AND status=0",
		r.status, r.header.Get("ETag"), r.header.Get("Location"), r.header.Get("Content-Type"), r.body.Bytes(), modules, a.account, a.key, a.fingerprint, a.created)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("idempotency reservation lost")
	}
	return nil
}

type recorder struct {
	reservation reservation
	committed   bool
	durable     bool
	header      http.Header
	status      int
	body        bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = 200
	}
	return r.body.Write(b)
}

// WriteCreation buffers a JSON response until the object, change feed and
// (when present) replay receipt have all committed. On rollback the caller
// can still send an error without leaking a success header or body.
func (a *App) WriteCreation(ctx context.Context, w http.ResponseWriter, module, objectID string, create func(*sql.Tx, http.ResponseWriter) error) error {
	parent, keyed := w.(*recorder)
	resp := &recorder{header: http.Header{}}
	err := a.Write(ctx, func(tx *sql.Tx) error {
		if err := create(tx, resp); err != nil {
			return err
		}
		if resp.status != http.StatusCreated || resp.body.Len() == 0 {
			return errors.New("missing creation response")
		}
		if keyed {
			if resp.body.Len() > 4<<20 {
				return errors.New("creation receipt too large")
			}
			if parent.durable {
				r := parent.reservation
				if _, err := tx.ExecContext(ctx, "INSERT INTO creation_keys(account_id,key,fingerprint,module,object_id) VALUES(?,?,?,?,?)", r.account, r.key, r.fingerprint, module, objectID); err != nil {
					return err
				}
			}
			return parent.reservation.save(ctx, tx, resp)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if keyed {
		parent.committed = true
	}
	for k, v := range resp.header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.status)
	_, _ = w.Write(resp.body.Bytes())
	return nil
}

func canonicalBody(b []byte) []byte {
	var v any
	if len(bytes.TrimSpace(b)) == 0 || json.Unmarshal(b, &v) != nil {
		return b
	}
	c, _ := json.Marshal(v) // object keys are sorted
	return c
}

func fingerprint(r *http.Request, body []byte) string {
	q := r.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, part := range []string{r.Method, r.Pattern, r.URL.Path} {
		h.Write([]byte(part + "\n"))
	}
	for _, k := range keys {
		h.Write([]byte(k + "=" + strings.Join(q[k], ",") + "\n"))
	}
	h.Write([]byte(r.Header.Get("If-Match") + "\n" + r.Header.Get("If-None-Match") + "\n"))
	h.Write(canonicalBody(body))
	return hex.EncodeToString(h.Sum(nil))
}

func storable(status int) bool {
	return status >= 200 && status < 500 && status != 401 && status != 403 && status != 408 && status != 429
}

// Idempotent wraps a state-changing handler with Idempotency-Key handling.
// Requests without the header run unchanged.
func (a *App) Idempotent(h Handler) Handler { return a.idempotent(h, false, nil) }

// DurableCreate retains only the mapping to the object. Replay rebuilds its
// current representation with current authorization, even if the 45-day
// response has expired. Missing objects never authorize a second create.
func (a *App) DurableCreate(h Handler) Handler { return a.idempotent(h, true, nil) }

type touchedKey struct{}

// touch records, for an Idempotency-Key request, that its response holds
// something of module m, so that a replay answers it only to a request m
// serves (through the edge, not while its service is off there).
func touch(ctx context.Context, m Module) {
	if t, ok := ctx.Value(touchedKey{}).(*[]string); ok && !slices.Contains(*t, m.Name()) {
		*t = append(*t, m.Name())
	}
}

// TouchDownloadKind is touch for the module that expands download kind:
// the downloads module calls it for every download a request answers with.
func (a *App) TouchDownloadKind(ctx context.Context, kind string) {
	for _, m := range a.modules {
		if x, ok := m.(DownloadExpander); ok && slices.Contains(x.DownloadKinds(), kind) {
			touch(ctx, m)
		}
	}
}

// servesAll reports whether every named module that is enabled serves the
// request of ctx.
func (a *App) servesAll(ctx context.Context, names string) bool {
	for _, m := range a.modules {
		if enabled(m) && !serves(ctx, m) && slices.Contains(strings.Split(names, ","), m.Name()) {
			return false
		}
	}
	return true
}

type creationReader interface {
	ReplayCreation(context.Context, *sql.Tx, http.ResponseWriter, Principal, string) error
}

// CheckedReplay reauthorizes a successful response before returning its
// stored body. The handler still runs only once for an idempotency key.
func (a *App) CheckedReplay(h Handler, check func(context.Context, Principal, []byte) error) Handler {
	return a.idempotent(h, false, check)
}
func (a *App) idempotent(h Handler, durable bool, check func(context.Context, Principal, []byte) error) Handler {
	return func(w http.ResponseWriter, r *http.Request, p Principal) error {
		key := r.Header.Get("Idempotency-Key")
		if key == "" && !durable && len(r.Header.Values("Idempotency-Key")) == 0 {
			return h(w, r, p)
		}
		if !idempotencyKey.MatchString(key) || len(r.Header.Values("Idempotency-Key")) != 1 {
			return ErrInvalid
		}
		limit := BodyLimitOf(r)
		body, e := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
		if e != nil || len(body) > limit {
			return ErrInvalid
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		fp := fingerprint(r, body)
		ctx := r.Context()
		now := time.Now()
		var stored *recorder
		e = a.Write(ctx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, "DELETE FROM idempotency WHERE created_ns<?", now.Add(-IdempotencyRetention).UnixNano()); e != nil {
				return e
			}
			var owner, seen, objectID string
			err := tx.QueryRowContext(ctx, "SELECT fingerprint,module,object_id FROM creation_keys WHERE account_id=? AND key=?", p.AccountID, key).Scan(&seen, &owner, &objectID)
			if err == nil {
				if !durable || seen != fp {
					return Problem{422, "idempotency_key_reused"}
				}
				if err := Alive(ctx, tx, p); err != nil {
					return err
				}
				for _, mod := range a.modules {
					if mod.Name() != owner || !serves(ctx, mod) {
						continue
					}
					reader, ok := mod.(creationReader)
					if !ok {
						return ErrNotFound
					}
					stored = &recorder{header: http.Header{}}
					err := reader.ReplayCreation(ctx, tx, stored, p, objectID)
					if errors.Is(err, sql.ErrNoRows) {
						return Problem{410, "creation_deleted"}
					}
					return err
				}
				return ErrNotFound
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			var f, etag, loc, ct, modules string
			var status int
			var created int64
			var b []byte
			e := tx.QueryRowContext(ctx, "SELECT fingerprint,status,etag,location,content_type,body,created_ns,modules FROM idempotency WHERE account_id=? AND key=?", p.AccountID, key).
				Scan(&f, &status, &etag, &loc, &ct, &b, &created, &modules)
			switch {
			case errors.Is(e, sql.ErrNoRows):
			case e != nil:
				return e
			case f != fp:
				return Problem{422, "idempotency_key_reused"}
			case status != 0 && !a.servesAll(ctx, modules):
				// As for an item the request cannot see.
				return ErrNotFound
			case status == 0 && now.Sub(time.Unix(0, created)) < idempotencyStale:
				w.Header().Set("Retry-After", "1")
				return Problem{409, "idempotency_in_progress"}
			case status != 0:
				stored = &recorder{header: http.Header{}, status: status}
				for k, v := range map[string]string{"ETag": etag, "Location": loc, "Content-Type": ct} {
					if v != "" {
						stored.header.Set(k, v)
					}
				}
				stored.body.Write(b)
				return nil
			}
			_, e = tx.ExecContext(ctx, `INSERT INTO idempotency(account_id,key,fingerprint,status,etag,location,content_type,body,created_ns) VALUES(?,?,?,0,'','','',x'',?) ON CONFLICT(account_id,key) DO UPDATE SET fingerprint=excluded.fingerprint,status=0,created_ns=excluded.created_ns`, p.AccountID, key, fp, now.UnixNano())
			return e
		})
		if e != nil {
			return e
		}
		if stored != nil {
			if check != nil && stored.status >= 200 && stored.status < 300 {
				if err := check(ctx, p, stored.body.Bytes()); err != nil {
					return err
				}
			}
			for k, v := range stored.header {
				w.Header()[k] = v
			}
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(stored.status)
			_, _ = w.Write(stored.body.Bytes())
			return nil
		}
		touched := &[]string{}
		r = r.WithContext(context.WithValue(ctx, touchedKey{}, touched))
		rec := &recorder{durable: durable, header: http.Header{}, reservation: reservation{p.AccountID, key, fp, now.UnixNano(), touched}}
		rec.header.Set("X-Request-ID", w.Header().Get("X-Request-ID"))
		if e = h(rec, r, p); e != nil {
			WriteError(rec, e)
		}
		if rec.status == 0 {
			rec.status = 200
		}
		if !rec.committed {
			bg := context.WithoutCancel(ctx)
			e = a.Write(bg, func(tx *sql.Tx) error {
				if storable(rec.status) && rec.body.Len() <= 4<<20 {
					return rec.reservation.save(bg, tx, rec)
				}
				_, err := tx.ExecContext(bg, "DELETE FROM idempotency WHERE account_id=? AND key=? AND status=0 AND fingerprint=? AND created_ns=?", p.AccountID, key, fp, now.UnixNano())
				return err
			})
			if e != nil {
				a.Log.Warn("idempotency_record_failed")
			}
		}
		for k, v := range rec.header {
			if k != "X-Request-Id" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body.Bytes())
		return nil
	}
}
