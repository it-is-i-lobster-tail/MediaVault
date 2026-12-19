// Package events is the in-memory hub behind the server-sent event stream
// (GET /api/v1/events). Publishers hand it a user and a payload; every open
// stream of that user gets the event. Nothing is persisted and nothing is
// replayed: a client that reconnects gets a fresh `hello` and refetches.
//
// Publishing never blocks and starts no goroutine. Each subscriber has a
// bounded buffer; a subscriber that falls behind is dropped with a final
// `error` event (`overflow`) so that the client reconnects instead of
// silently missing events.
package events

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// Event types, as sent in the stream's `event:` field (EventType in the spec).
const (
	TypeHello            = "hello"
	TypeUserDataChanged  = "user_data.changed"
	TypePlaybackStarted  = "playback.started"
	TypePlaybackProgress = "playback.progress"
	TypePlaybackStopped  = "playback.stopped"
	TypeLibraryChanged   = "library.changed"
	TypeAccessChanged    = "access.changed"
	TypeSessionRevoked   = "session.revoked"
	TypeDownloadChanged  = "download.changed"
	TypeError            = "error"
)

// ErrorOverflow is the code of the `error` event sent to a subscriber that
// was dropped because its buffer was full.
const ErrorOverflow = "overflow"

// DefaultBuffer is the per-subscriber buffer when Options.Buffer is zero.
const DefaultBuffer = 64

// Event is one server-sent event. ID increases across the whole hub, so the
// ids a subscriber sees increase too.
type Event struct {
	ID   uint64
	Type string
	// Data is the JSON payload, on one line (json.Marshal never emits a
	// raw newline), ready for an SSE `data:` field.
	Data json.RawMessage
}

// Reason says why a subscriber ended.
type Reason int

// Reasons a subscriber ends.
const (
	ReasonOpen     Reason = iota // not ended
	ReasonClosed                 // the consumer called Close
	ReasonOverflow               // the buffer was full; got an `error` event
	ReasonReplaced               // the same device subscribed again
	ReasonRevoked                // the auth session or user ended; got `session.revoked`
	ReasonShutdown               // the hub shut down
)

func (r Reason) String() string {
	switch r {
	case ReasonOpen:
		return "open"
	case ReasonClosed:
		return "closed"
	case ReasonOverflow:
		return "overflow"
	case ReasonReplaced:
		return "replaced"
	case ReasonRevoked:
		return "revoked"
	case ReasonShutdown:
		return "shutdown"
	}
	return fmt.Sprintf("Reason(%d)", int(r))
}

// Options configure a Hub.
type Options struct {
	// Buffer is how many undelivered events a subscriber may have before it
	// is dropped (default DefaultBuffer).
	Buffer int
	// Now is the clock for `hello` (default time.Now).
	Now func() time.Time
}

// Hub fans events out to subscribers. The zero value is not usable; use New.
type Hub struct {
	buffer int
	now    func() time.Time

	// mu guards everything below and every send on and close of a
	// subscriber's channel, so a send never races a close and a full
	// channel is seen consistently.
	mu        sync.Mutex
	nextID    uint64
	byUser    map[string]map[*Subscriber]struct{}
	bySession map[string]map[*Subscriber]struct{}
	byDevice  map[string]*Subscriber
	shutdown  bool
}

// New returns a Hub.
func New(o Options) *Hub {
	if o.Buffer <= 0 {
		o.Buffer = DefaultBuffer
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Hub{
		buffer:    o.Buffer,
		now:       o.Now,
		byUser:    map[string]map[*Subscriber]struct{}{},
		bySession: map[string]map[*Subscriber]struct{}{},
		byDevice:  map[string]*Subscriber{},
	}
}

// Subscriber is one open stream. Read Events until it is closed; the last
// event before the close may be `session.revoked` or `error`.
type Subscriber struct {
	hub                         *Hub
	userID, sessionID, deviceID string

	// ch has one slot more than the hub's buffer: the subscriber counts as
	// full at Buffer queued events, which keeps a slot free for the final
	// `error` or `session.revoked` event.
	ch     chan Event
	done   chan struct{}
	reason Reason // guarded by hub.mu
}

// UserID, SessionID and DeviceID are what the subscriber was opened with.
func (s *Subscriber) UserID() string    { return s.userID }
func (s *Subscriber) SessionID() string { return s.sessionID }
func (s *Subscriber) DeviceID() string  { return s.deviceID }

// Events delivers the subscriber's events. It is closed when the subscriber
// ends; events queued before the end are still delivered first.
func (s *Subscriber) Events() <-chan Event { return s.ch }

// Done is closed when the subscriber ends (at the same moment Events is
// closed, possibly with events still queued).
func (s *Subscriber) Done() <-chan struct{} { return s.done }

// Reason reports why the subscriber ended, or ReasonOpen.
func (s *Subscriber) Reason() Reason {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	return s.reason
}

// Close ends the subscriber. It is safe to call more than once and
// concurrently with anything else.
func (s *Subscriber) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.endLocked(s, ReasonClosed, nil)
}

type helloData struct {
	ServerTime int64 `json:"server_time"`
}

type errorData struct {
	Code string `json:"code"`
}

// Subscribe opens a stream for a user's device under an auth session. Its
// first event is `hello`. A device has one stream: an older stream of the
// same device ends (ReasonReplaced). An empty deviceID is never replaced.
// After Shutdown the returned subscriber is already ended.
func (h *Hub) Subscribe(userID, authSessionID, deviceID string) *Subscriber {
	s := &Subscriber{
		hub: h, userID: userID, sessionID: authSessionID, deviceID: deviceID,
		ch: make(chan Event, h.buffer+1), done: make(chan struct{}),
	}
	hello, _ := json.Marshal(helloData{ServerTime: h.now().UnixMilli()})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shutdown {
		h.endLocked(s, ReasonShutdown, nil)
		return s
	}
	if deviceID != "" {
		if old := h.byDevice[deviceID]; old != nil {
			h.endLocked(old, ReasonReplaced, nil)
		}
		h.byDevice[deviceID] = s
	}
	add(h.byUser, userID, s)
	add(h.bySession, authSessionID, s)
	s.ch <- h.eventLocked(TypeHello, hello)
	return s
}

// Publish sends an event to every stream of a user. The payload is encoded
// once, as JSON. It never blocks: a subscriber whose buffer is full is
// dropped with an `error` event instead.
func (h *Hub) Publish(userID, typ string, payload any) error {
	return h.PublishTo([]string{userID}, typ, payload)
}

// PublishTo sends one event to every stream of each of the users (a user
// listed twice gets it once). All streams get the same event id.
func (h *Hub) PublishTo(userIDs []string, typ string, payload any) error {
	if !validType(typ) {
		return fmt.Errorf("events: invalid event type %q", typ)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("events: encode %s: %w", typ, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.shutdown {
		return nil
	}
	var ev Event
	minted := false
	seen := make(map[string]bool, len(userIDs))
	for _, u := range userIDs {
		if seen[u] {
			continue
		}
		seen[u] = true
		for s := range h.byUser[u] {
			if !minted {
				ev, minted = h.eventLocked(typ, data), true
			}
			if len(s.ch) >= h.buffer {
				errData, _ := json.Marshal(errorData{Code: ErrorOverflow})
				final := h.eventLocked(TypeError, errData)
				h.endLocked(s, ReasonOverflow, &final)
				continue
			}
			s.ch <- ev
		}
	}
	return nil
}

// CloseSession ends every stream opened under an auth session (sign-out,
// device revoke) with a final `session.revoked` event. Disabling or
// deleting a user ends each of their auth sessions through the same hook,
// so there is no separate per-user close.
func (h *Hub) CloseSession(authSessionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.revokeLocked(h.bySession[authSessionID])
}

func (h *Hub) revokeLocked(set map[*Subscriber]struct{}) {
	for s := range set {
		final := h.eventLocked(TypeSessionRevoked, json.RawMessage("{}"))
		h.endLocked(s, ReasonRevoked, &final)
	}
}

// Shutdown ends every stream (no final event: clients reconnect to the next
// server) and makes later Subscribe calls return ended subscribers and later
// publishes do nothing.
func (h *Hub) Shutdown() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shutdown = true
	for _, set := range h.byUser {
		for s := range set {
			h.endLocked(s, ReasonShutdown, nil)
		}
	}
}

// Subscribers returns how many streams are open (for status and tests).
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, set := range h.byUser {
		n += len(set)
	}
	return n
}

// validType accepts what may follow `event: ` on one line: lower-case
// letters, digits, '.' and '_'.
func validType(t string) bool {
	if t == "" || len(t) > 64 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_') {
			return false
		}
	}
	return true
}

func (h *Hub) eventLocked(typ string, data json.RawMessage) Event {
	h.nextID++
	return Event{ID: h.nextID, Type: typ, Data: data}
}

// endLocked ends s once: it queues final (there is always room for it),
// closes the channels and forgets s.
func (h *Hub) endLocked(s *Subscriber, r Reason, final *Event) {
	if s.reason != ReasonOpen {
		return
	}
	s.reason = r
	if final != nil {
		s.ch <- *final
	}
	close(s.ch)
	close(s.done)
	remove(h.byUser, s.userID, s)
	remove(h.bySession, s.sessionID, s)
	if s.deviceID != "" && h.byDevice[s.deviceID] == s {
		delete(h.byDevice, s.deviceID)
	}
}

func add(m map[string]map[*Subscriber]struct{}, key string, s *Subscriber) {
	set := m[key]
	if set == nil {
		set = map[*Subscriber]struct{}{}
		m[key] = set
	}
	set[s] = struct{}{}
}

func remove(m map[string]map[*Subscriber]struct{}, key string, s *Subscriber) {
	if set := m[key]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(m, key)
		}
	}
}

// Users snapshots the connected audience so access checks run outside the hub lock.
func (h *Hub) Users() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	ids := make([]string, 0, len(h.byUser))
	for id := range h.byUser {
		ids = append(ids, id)
	}
	return ids
}

func (h *Hub) PublishAll(typ string, payload any) error { return h.PublishTo(h.Users(), typ, payload) }
