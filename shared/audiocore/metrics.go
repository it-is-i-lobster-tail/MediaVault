package audiocore

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// latencyBounds are histogram upper bounds in milliseconds.
var latencyBounds = []float64{5, 25, 100, 500, 2500, 10000}

type routeStats struct {
	count    uint64
	classes  [6]uint64 // index status/100
	sumMS    float64
	maxMS    float64
	buckets  []uint64 // len(latencyBounds)+1, last is +Inf
	lastUnix int64
}

// Metrics is a small in-process registry exposed at GET /v1/admin/metrics.
// Route labels are mux patterns, so cardinality is bounded by the route table.
type Metrics struct {
	Denied            atomic.Uint64 // authentication or role refusals
	Conflicts         atomic.Uint64 // stale progress writes (412)
	StreamStalls      atomic.Uint64 // failed or stalled audio writes
	HandshakeRefusals atomic.Uint64 // TLS handshakes refused by the transport policy
	ConnRefusals      atomic.Uint64 // connections dropped by the accept limiter
	Panics            atomic.Uint64 // handler panics recovered as 500

	mu       sync.Mutex
	routes   map[string]*routeStats
	counters map[string]*atomic.Uint64
	started  time.Time
}

func NewMetrics() *Metrics {
	return &Metrics{routes: map[string]*routeStats{}, counters: map[string]*atomic.Uint64{}, started: time.Now()}
}

// Counter returns the named module counter, creating it on first use.
// Use a stable "module_event" name.
func (m *Metrics) Counter(name string) *atomic.Uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.counters[name]
	if c == nil {
		c = new(atomic.Uint64)
		m.counters[name] = c
	}
	return c
}

func (m *Metrics) observe(route string, status int, d time.Duration) {
	ms := float64(d.Microseconds()) / 1000
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.routes[route]
	if s == nil {
		s = &routeStats{buckets: make([]uint64, len(latencyBounds)+1)}
		m.routes[route] = s
	}
	s.count++
	if c := status / 100; c >= 0 && c < len(s.classes) {
		s.classes[c]++
	}
	s.sumMS += ms
	s.maxMS = max(s.maxMS, ms)
	i := sort.SearchFloat64s(latencyBounds, ms)
	s.buckets[i]++
	s.lastUnix = time.Now().Unix()
}

// Snapshot returns a JSON-ready copy.
func (m *Metrics) Snapshot() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	routes := map[string]any{}
	for k, s := range m.routes {
		classes := map[string]uint64{}
		for i, n := range s.classes {
			if n > 0 {
				classes[fmt.Sprintf("%dxx", i)] = n
			}
		}
		buckets := map[string]uint64{}
		for i, n := range s.buckets {
			name := "le_inf"
			if i < len(latencyBounds) {
				name = fmt.Sprintf("le_%g", latencyBounds[i])
			}
			buckets[name] = n
		}
		routes[k] = map[string]any{"count": s.count, "status": classes, "latency_ms": map[string]any{"sum": s.sumMS, "max": s.maxMS, "buckets": buckets}, "last_unix": s.lastUnix}
	}
	counters := map[string]uint64{
		"denied_requests":       m.Denied.Load(),
		"progress_conflicts":    m.Conflicts.Load(),
		"stream_write_failures": m.StreamStalls.Load(),
		"handshake_refusals":    m.HandshakeRefusals.Load(),
		"connection_refusals":   m.ConnRefusals.Load(),
		"handler_panics":        m.Panics.Load(),
	}
	for k, c := range m.counters {
		counters[k] = c.Load()
	}
	return map[string]any{"uptime_seconds": int64(time.Since(m.started).Seconds()), "routes": routes, "counters": counters}
}
