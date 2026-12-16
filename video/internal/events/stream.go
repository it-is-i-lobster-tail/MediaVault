package events

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Stream defaults.
const (
	DefaultPing         = 20 * time.Second
	DefaultRetry        = 5 * time.Second
	DefaultWriteTimeout = 30 * time.Second
)

// StreamOptions tune Stream. Zero values mean the defaults.
type StreamOptions struct {
	// Ping is the interval of `: ping` comment lines, which keep proxies
	// from closing an idle connection and let a dead client be noticed.
	Ping time.Duration
	// Retry is the reconnection delay announced in the `retry:` field.
	Retry time.Duration
	// WriteTimeout bounds each write. The server's whole-response write
	// deadline is replaced by this rolling one, so a stream may stay open
	// indefinitely while a client that stops reading is still dropped.
	WriteTimeout time.Duration
}

// Stream writes sub's events to w as text/event-stream until ctx (the
// request's context) ends, the subscriber ends (after its last event), or
// a write fails. It closes sub before returning. The returned error is nil
// when the subscriber ended or the client went away, else the write error.
// It writes the status line itself, so nothing may have been written to w.
func Stream(ctx context.Context, w http.ResponseWriter, sub *Subscriber, o StreamOptions) error {
	defer sub.Close()
	if o.Ping <= 0 {
		o.Ping = DefaultPing
	}
	if o.Retry <= 0 {
		o.Retry = DefaultRetry
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	rc := http.NewResponseController(w)
	write := func(b []byte) error {
		// Not every ResponseWriter supports deadlines (a test recorder
		// does not); the stream works without them.
		if err := rc.SetWriteDeadline(time.Now().Add(o.WriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		return nil
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	// Tells nginx-style proxies not to buffer the stream.
	h.Set("X-Accel-Buffering", "no")
	h.Del("Content-Length")
	w.WriteHeader(http.StatusOK)
	if err := write([]byte("retry: " + strconv.FormatInt(o.Retry.Milliseconds(), 10) + "\n\n")); err != nil {
		return quiet(ctx, err)
	}

	ping := time.NewTicker(o.Ping)
	defer ping.Stop()
	buf := make([]byte, 0, 512)
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-sub.Events():
			if !ok {
				return nil
			}
			buf = appendEvent(buf[:0], ev)
			if err := write(buf); err != nil {
				return quiet(ctx, err)
			}
		case <-ping.C:
			if err := write([]byte(": ping\n\n")); err != nil {
				return quiet(ctx, err)
			}
		}
	}
}

// appendEvent formats one event. Type and Data hold no newline (types are
// constants, data is compact JSON), so each is one field line.
func appendEvent(b []byte, ev Event) []byte {
	b = append(b, "id: "...)
	b = strconv.AppendUint(b, ev.ID, 10)
	b = append(b, "\nevent: "...)
	b = append(b, ev.Type...)
	b = append(b, "\ndata: "...)
	b = append(b, ev.Data...)
	return append(b, "\n\n"...)
}

// quiet drops a write error caused by the client going away.
func quiet(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}
