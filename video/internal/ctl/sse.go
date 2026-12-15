package ctl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
)

// Limits of the event-stream reader. The server's events are small JSON
// objects; anything near these sizes is a broken or hostile server.
const (
	sseMaxLine = 64 << 10
	sseMaxData = 1 << 20
	// sseMaxIdle bounds what one Next call reads without dispatching an
	// event (comments, empty events, unknown fields). The server's pings
	// are a few bytes every few seconds; this is years of them.
	sseMaxIdle = 16 << 20
)

// sseEvent is one dispatched server-sent event.
type sseEvent struct {
	ID, Type string
	Data     []byte
}

// sseReader parses text/event-stream (the WHATWG EventSource format) from a
// response body: fields `event`, `data`, `id`, `retry`; comment lines
// starting with ':'; lines ended by CRLF, LF or CR.
type sseReader struct {
	sc *bufio.Scanner
	// Retry is the last `retry:` value seen (ms), Comments the number of
	// comment lines (pings) seen.
	Retry    int
	Comments int
	lastID   string
}

func newSSEReader(r io.Reader) *sseReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), sseMaxLine)
	sc.Split(scanSSELines)
	return &sseReader{sc: sc}
}

// ctxReader ends reads once ctx is done. It complements closing the
// underlying body on cancellation (which unblocks a read in progress): a
// body that always has data ready would otherwise never notice.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

var errSSETooBig = errors.New("event stream: event data over the size limit")

// Next returns the next event. At the end of the stream it returns io.EOF;
// an event cut off by the end is dropped, as EventSource does.
func (r *sseReader) Next() (sseEvent, error) {
	var (
		typ     string
		data    bytes.Buffer
		hasData bool
		read    int
	)
	for r.sc.Scan() {
		line := r.sc.Bytes()
		if read += len(line) + 1; read > sseMaxIdle {
			return sseEvent{}, fmt.Errorf("event stream: %d bytes without an event", sseMaxIdle)
		}
		if len(line) == 0 {
			if !hasData {
				typ = ""
				continue
			}
			if typ == "" {
				typ = "message"
			}
			return sseEvent{ID: r.lastID, Type: typ, Data: bytes.Clone(data.Bytes())}, nil
		}
		if line[0] == ':' {
			r.Comments++
			continue
		}
		name, value := line, []byte(nil)
		if i := bytes.IndexByte(line, ':'); i >= 0 {
			name, value = line[:i], line[i+1:]
			value = bytes.TrimPrefix(value, []byte(" "))
		}
		switch string(name) {
		case "event":
			typ = string(value)
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			if data.Len()+len(value) > sseMaxData {
				return sseEvent{}, errSSETooBig
			}
			data.Write(value)
			hasData = true
		case "id":
			if !bytes.ContainsRune(value, 0) {
				r.lastID = string(value)
			}
		case "retry":
			n := 0
			ok := len(value) > 0 && len(value) < 10
			for _, c := range value {
				if c < '0' || c > '9' {
					ok = false
					break
				}
				n = n*10 + int(c-'0')
			}
			if ok {
				r.Retry = n
			}
		}
	}
	if err := r.sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return sseEvent{}, fmt.Errorf("event stream: line over %d bytes", sseMaxLine)
		}
		return sseEvent{}, err
	}
	return sseEvent{}, io.EOF
}

// scanSSELines splits on CRLF, LF or a lone CR. A CR at the end of the
// buffer waits for more data, so a CRLF split across reads is one break.
func scanSSELines(data []byte, atEOF bool) (int, []byte, error) {
	for i, c := range data {
		switch c {
		case '\n':
			return i + 1, data[:i], nil
		case '\r':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if atEOF {
				return i + 1, data[:i], nil
			}
			return 0, nil, nil
		}
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
