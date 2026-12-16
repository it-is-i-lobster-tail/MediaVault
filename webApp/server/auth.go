package console

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"sync"
	"time"
)

// MinSecretBytes and MaxSecretBytes bound the bootstrap secret. The sign-in
// body limit (signInBodyLimit) is derived from MaxSecretBytes, so every
// secret the loader accepts can be typed in.
const (
	MinSecretBytes = 32
	MaxSecretBytes = 512
	// minSecretBits is the least estimated entropy accepted (see NewSecret).
	minSecretBits = 128
	// minSecretSymbols is the least number of distinct bytes accepted.
	minSecretSymbols = 10
)

// signInBodyLimit fits a MaxSecretBytes secret even if every byte were JSON
// escaped as \u00XX, plus the object around it.
const signInBodyLimit = 6*MaxSecretBytes + 64

// LoadSecret reads the operator-provisioned bootstrap secret. One trailing
// newline (LF or CRLF) is removed; what remains must be MinSecretBytes to
// MaxSecretBytes long and pass a coarse entropy check. Only its SHA-256 is
// kept in memory. Errors never echo the file's content.
func LoadSecret(path string) (Secret, error) {
	f, e := os.Open(path)
	if e != nil {
		return Secret{}, errors.New("bootstrap secret: cannot open file")
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, MaxSecretBytes+3))
	if e != nil {
		return Secret{}, errors.New("bootstrap secret: cannot read file")
	}
	return NewSecret(b)
}

// NewSecret validates raw secret bytes (see LoadSecret).
func NewSecret(b []byte) (Secret, error) {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	switch {
	case len(b) < MinSecretBytes:
		return Secret{}, fmt.Errorf("bootstrap secret: must be at least %d bytes", MinSecretBytes)
	case len(b) > MaxSecretBytes:
		return Secret{}, fmt.Errorf("bootstrap secret: must be at most %d bytes", MaxSecretBytes)
	}
	if symbols, bits := secretStrength(b); symbols < minSecretSymbols || bits < minSecretBits {
		return Secret{}, fmt.Errorf("bootstrap secret: too predictable (at least %d distinct characters and about %d bits are required; generate one with: head -c 32 /dev/urandom | base64)", minSecretSymbols, minSecretBits)
	}
	s := Secret{digest: sha256.Sum256(b)}
	clear(b)
	return s, nil
}

// secretStrength is a coarse sanity check, not an entropy measurement: the
// number of distinct bytes and the length times the empirical Shannon entropy
// of the byte distribution. It rejects repeated or near-constant values; a
// random 32-byte base64 value scores about 4.6 bits per character.
func secretStrength(b []byte) (symbols int, bits float64) {
	var counts [256]int
	for _, c := range b {
		counts[c]++
	}
	n := float64(len(b))
	h := 0.0
	for _, k := range counts {
		if k > 0 {
			symbols++
			p := float64(k) / n
			h -= p * math.Log2(p)
		}
	}
	return symbols, h * n
}

// Secret holds the SHA-256 of the bootstrap secret.
type Secret struct{ digest [32]byte }

// Matches compares a candidate in constant time. Both sides are hashed first,
// so neither the comparison nor its duration depends on the candidate's
// length or on how many leading bytes are right.
func (s Secret) Matches(candidate []byte) bool {
	c := sha256.Sum256(candidate)
	zero := [32]byte{}
	return subtle.ConstantTimeCompare(c[:], s.digest[:]) == 1 && subtle.ConstantTimeCompare(s.digest[:], zero[:]) == 0
}

// ---------------------------------------------------------------- limiter --

// LimiterConfig bounds sign-in attempts.
//
// Sources are client IP addresses (see Config.TrustedProxies). Behind NAT or
// a proxy that is not listed as trusted, every client shares one source, so
// one client's failures lock out the others there too.
type LimiterConfig struct {
	FreeFailures int           // failures per source before lockout (default 5)
	BaseLockout  time.Duration // first lockout (default 30 s), doubling per further failure
	MaxLockout   time.Duration // cap (default 15 min)
	Forget       time.Duration // a source with no failure for this long starts over (default 1 h)
	GlobalPerMin int           // failures per minute across all sources before attempts are slowed (default 30)
	GlobalDelay  time.Duration // delay per attempt once over GlobalPerMin (default 1 s), growing with the excess
	MaxDelay     time.Duration // cap on that delay (default 5 s)
	HardPerMin   int           // failures per minute across all sources that refuse outright (default 10×GlobalPerMin)
	DelaySlots   int           // attempts that may wait out a delay at once (default 4); more are refused
	MaxSources   int           // tracked sources (default 4096); oldest are dropped
}

func (c *LimiterConfig) defaults() {
	if c.FreeFailures <= 0 {
		c.FreeFailures = 5
	}
	if c.BaseLockout <= 0 {
		c.BaseLockout = 30 * time.Second
	}
	if c.MaxLockout <= 0 {
		c.MaxLockout = 15 * time.Minute
	}
	if c.Forget <= 0 {
		c.Forget = time.Hour
	}
	if c.GlobalPerMin <= 0 {
		c.GlobalPerMin = 30
	}
	if c.GlobalDelay <= 0 {
		c.GlobalDelay = time.Second
	}
	if c.MaxDelay <= 0 {
		c.MaxDelay = 5 * time.Second
	}
	if c.HardPerMin <= 0 {
		c.HardPerMin = 10 * c.GlobalPerMin
	}
	if c.DelaySlots <= 0 {
		c.DelaySlots = 4
	}
	if c.MaxSources <= 0 {
		c.MaxSources = 4096
	}
}

type source struct {
	failures int
	until    time.Time // locked out until
	last     time.Time
}

// Limiter applies per-source lockout with exponential backoff plus a global
// failure budget. A locked-out attempt is refused before the secret is
// evaluated and does not count as a failure. Only failures count against the
// global budget; once it is spent, attempts from every source are slowed
// (Decision.Delay) rather than refused, so the operator can still sign in
// during a distributed guessing run. Only far past the budget, or when too
// many slowed attempts are already waiting, is an attempt refused.
type Limiter struct {
	mu      sync.Mutex
	cfg     LimiterConfig
	sources map[string]*source
	window  time.Time
	fails   int
	slots   chan struct{}
}

// NewLimiter builds a limiter; zero fields take defaults.
func NewLimiter(c LimiterConfig) *Limiter {
	c.defaults()
	return &Limiter{cfg: c, sources: map[string]*source{}, slots: make(chan struct{}, c.DelaySlots)}
}

// Decision is the limiter's answer for one attempt.
type Decision struct {
	OK    bool          // the attempt may be evaluated (after Delay)
	Wait  time.Duration // when !OK: how long until it may
	Delay time.Duration // when OK: wait this long first (global budget spent)
}

// Admit decides whether an attempt from src may be evaluated now.
func (l *Limiter) Admit(src string, now time.Time) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s := l.sources[src]; s != nil {
		if now.Sub(s.last) > l.cfg.Forget && !now.Before(s.until) {
			delete(l.sources, src)
		} else if now.Before(s.until) {
			return Decision{Wait: s.until.Sub(now)}
		}
	}
	l.roll(now)
	if l.fails >= l.cfg.HardPerMin {
		return Decision{Wait: l.window.Add(time.Minute).Sub(now)}
	}
	if over := l.fails - l.cfg.GlobalPerMin; over >= 0 {
		d := l.cfg.GlobalDelay * time.Duration(1+over/l.cfg.GlobalPerMin)
		return Decision{OK: true, Delay: min(d, l.cfg.MaxDelay)}
	}
	return Decision{OK: true}
}

func (l *Limiter) roll(now time.Time) {
	if now.Sub(l.window) >= time.Minute {
		l.window, l.fails = now, 0
	}
}

// Slot reserves one of the DelaySlots for an attempt that must wait out a
// delay; release it when done. False means too many are already waiting.
func (l *Limiter) Slot() (release func(), ok bool) {
	select {
	case l.slots <- struct{}{}:
		return func() { <-l.slots }, true
	default:
		return nil, false
	}
}

// Fail records a wrong secret from src and returns the lockout now in force.
func (l *Limiter) Fail(src string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roll(now)
	l.fails++
	s := l.sources[src]
	if s == nil {
		if len(l.sources) >= l.cfg.MaxSources {
			l.evict()
		}
		s = &source{}
		l.sources[src] = s
	}
	s.failures++
	s.last = now
	over := s.failures - l.cfg.FreeFailures
	if over < 0 {
		return 0
	}
	d := l.cfg.BaseLockout
	for i := 0; i < over && d < l.cfg.MaxLockout; i++ {
		d *= 2
	}
	d = min(d, l.cfg.MaxLockout)
	s.until = now.Add(d)
	return d
}

// Succeed clears src's failure history. It does not touch the global budget.
func (l *Limiter) Succeed(src string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.sources, src)
}

// evict drops the least recently failing quarter of the sources that are not
// locked out (locked-out sources are kept so eviction cannot lift a lockout
// early, unless every source is locked out).
func (l *Limiter) evict() {
	type kv struct {
		k string
		s *source
	}
	var all []kv
	for k, s := range l.sources {
		all = append(all, kv{k, s})
	}
	sort.Slice(all, func(i, j int) bool {
		li, lj := all[i].s.until.IsZero(), all[j].s.until.IsZero()
		if li != lj {
			return li
		}
		return all[i].s.last.Before(all[j].s.last)
	})
	for _, x := range all[:max(1, len(all)/4)] {
		delete(l.sources, x.k)
	}
}

// --------------------------------------------------------------- sessions --

// SessionConfig sets session lifetimes.
type SessionConfig struct {
	Idle     time.Duration // default 15 min
	Absolute time.Duration // default 8 h
	Max      int           // concurrent sessions (default 32); the least recently used is ended
}

// Session is a signed-in browser. The id itself is never stored; the store is
// keyed by its SHA-256.
type Session struct {
	Operator string
	CSRF     string
	Tag      string // first 16 hex characters of SHA-256(id): log and audit correlation
	Created  time.Time
	LastUsed time.Time
}

// Sessions is the in-memory session store. A process restart forgets it, so
// every session ends.
type Sessions struct {
	mu  sync.Mutex
	cfg SessionConfig
	m   map[[32]byte]*Session
}

// NewSessions builds a store; zero fields take defaults.
func NewSessions(c SessionConfig) *Sessions {
	if c.Idle <= 0 {
		c.Idle = 15 * time.Minute
	}
	if c.Absolute <= 0 {
		c.Absolute = 8 * time.Hour
	}
	if c.Max <= 0 {
		c.Max = 32
	}
	return &Sessions{cfg: c, m: map[[32]byte]*Session{}}
}

// Config returns the effective lifetimes.
func (s *Sessions) Config() SessionConfig { return s.cfg }

func random32() string {
	var b [32]byte
	if _, e := rand.Read(b[:]); e != nil {
		panic(e) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Create starts a session and returns its id (43 base64url characters
// encoding 256 random bits).
func (s *Sessions) Create(now time.Time) (string, Session) {
	return s.create(now, "")
}

func (s *Sessions) create(now time.Time, operator string) (string, Session) {
	id := random32()
	h := sha256.Sum256([]byte(id))
	v := &Session{Operator: operator, CSRF: random32(), Tag: hex.EncodeToString(h[:8]), Created: now, LastUsed: now}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	if len(s.m) >= s.cfg.Max {
		var oldest [32]byte
		var at time.Time
		first := true
		for k, x := range s.m {
			if first || x.LastUsed.Before(at) {
				oldest, at, first = k, x.LastUsed, false
			}
		}
		delete(s.m, oldest)
	}
	s.m[h] = v
	return id, *v
}

// Lookup finds a live session. touch extends the idle timer. An expired
// session is deleted.
func (s *Sessions) Lookup(id string, now time.Time, touch bool) (Session, bool) {
	if !validSessionID(id) {
		return Session{}, false
	}
	h := sha256.Sum256([]byte(id))
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.m[h]
	if v == nil {
		return Session{}, false
	}
	if s.expired(v, now) {
		delete(s.m, h)
		return Session{}, false
	}
	if touch {
		v.LastUsed = now
	}
	return *v, true
}

// Expiry reports when a session ends: idle and absolute deadlines.
func (s *Sessions) Expiry(v Session) (idle, absolute time.Time) {
	return v.LastUsed.Add(s.cfg.Idle), v.Created.Add(s.cfg.Absolute)
}

func (s *Sessions) expired(v *Session, now time.Time) bool {
	return !now.Before(v.LastUsed.Add(s.cfg.Idle)) || !now.Before(v.Created.Add(s.cfg.Absolute))
}

func (s *Sessions) sweep(now time.Time) {
	for k, v := range s.m {
		if s.expired(v, now) {
			delete(s.m, k)
		}
	}
}

// End ends one session.
func (s *Sessions) End(id string) {
	h := sha256.Sum256([]byte(id))
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, h)
}

// EndAll ends every session (sign-out).
func (s *Sessions) EndAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.m)
}

// Count returns the number of stored sessions (tests, metrics).
func (s *Sessions) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

func validSessionID(id string) bool {
	if len(id) != 43 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// ConstantTimeEqual compares two tokens in constant time for equal lengths.
func ConstantTimeEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Sessions) list(operator string, now time.Time) []sessionView {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	out := []sessionView{}
	for _, v := range s.m {
		if v.Operator == operator {
			out = append(out, sessionView{v.Tag, v.Created, v.LastUsed})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func (s *Sessions) revoke(operator, tag string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	for k, v := range s.m {
		if v.Operator == operator && v.Tag == tag {
			delete(s.m, k)
			return true
		}
	}
	return false
}
