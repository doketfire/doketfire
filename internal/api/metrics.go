package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// httpMetrics collects bounded-cardinality HTTP counters for the Prometheus
// text exposition format. Routes come from net/http patterns, so user input
// (record IDs, collection names) never becomes a label.
type httpMetrics struct {
	start    time.Time
	inFlight atomic.Int64
	counts   sync.Map // metricKey -> *atomic.Uint64
	duration sync.Map // routeKey -> *durationStats
}

type metricKey struct {
	method string
	route  string
	status string
}

type routeKey struct {
	method string
	route  string
}

type durationStats struct {
	sum   atomic.Uint64 // nanoseconds
	count atomic.Uint64
}

func newHTTPMetrics() *httpMetrics {
	return &httpMetrics{start: time.Now()}
}

// middleware records every request handled by the mux. It must wrap the mux
// itself (inside the authentication middleware) so r.Pattern is populated and
// cloned requests keep the final route.
func (m *httpMetrics) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		m.inFlight.Add(1)
		rw := &metricsResponseWriter{ResponseWriter: w}
		defer func() {
			m.inFlight.Add(-1)
			status := rw.status
			if rec := recover(); rec != nil {
				status = http.StatusInternalServerError
				m.observe(r, status, time.Since(start))
				panic(rec)
			}
			if status == 0 {
				status = http.StatusOK
			}
			m.observe(r, status, time.Since(start))
		}()
		next.ServeHTTP(rw, r)
	})
}

func (m *httpMetrics) observe(r *http.Request, status int, elapsed time.Duration) {
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	route := routeLabel(r.Pattern)
	key := metricKey{method: method, route: route, status: strconv.Itoa(status)}
	counter, _ := m.counts.LoadOrStore(key, new(atomic.Uint64))
	counter.(*atomic.Uint64).Add(1)

	dkey := routeKey{method: method, route: route}
	stats, _ := m.duration.LoadOrStore(dkey, &durationStats{})
	stats.(*durationStats).sum.Add(uint64(elapsed))
	stats.(*durationStats).count.Add(1)
}

func routeLabel(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	if _, path, ok := strings.Cut(pattern, " "); ok {
		return path
	}
	return pattern
}

// metricsResponseWriter preserves the optional interfaces used by streaming
// handlers through Unwrap, notably http.ResponseController for SSE flushing.
type metricsResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *metricsResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *metricsResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *metricsResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	var b strings.Builder
	m := s.metrics
	if m == nil {
		_, _ = io.WriteString(w, b.String())
		return
	}

	writeMetric(&b, "doketfire_uptime_seconds", "gauge", "Seconds since the process started serving.", "", time.Since(m.start).Seconds())
	writeMetric(&b, "doketfire_http_in_flight_requests", "gauge", "HTTP requests currently being served.", "", float64(m.inFlight.Load()))

	writeType(&b, "doketfire_http_requests_total", "counter", "HTTP requests by method, route and status.")
	counts := make([]struct {
		key   metricKey
		value uint64
	}, 0, 32)
	m.counts.Range(func(k, v any) bool {
		counts = append(counts, struct {
			key   metricKey
			value uint64
		}{k.(metricKey), v.(*atomic.Uint64).Load()})
		return true
	})
	sort.Slice(counts, func(i, j int) bool {
		a, b := counts[i].key, counts[j].key
		if a.method != b.method {
			return a.method < b.method
		}
		if a.route != b.route {
			return a.route < b.route
		}
		return a.status < b.status
	})
	for _, sample := range counts {
		labels := fmt.Sprintf(`method="%s",route="%s",status="%s"`,
			escapeLabel(sample.key.method), escapeLabel(sample.key.route), escapeLabel(sample.key.status))
		writeSample(&b, "doketfire_http_requests_total", labels, float64(sample.value))
	}

	writeType(&b, "doketfire_http_request_duration_seconds", "summary", "HTTP request latency by method and route.")
	durations := make([]struct {
		key   routeKey
		stats *durationStats
	}, 0, 32)
	m.duration.Range(func(k, v any) bool {
		durations = append(durations, struct {
			key   routeKey
			stats *durationStats
		}{k.(routeKey), v.(*durationStats)})
		return true
	})
	sort.Slice(durations, func(i, j int) bool {
		if durations[i].key.method != durations[j].key.method {
			return durations[i].key.method < durations[j].key.method
		}
		return durations[i].key.route < durations[j].key.route
	})
	for _, sample := range durations {
		labels := fmt.Sprintf(`method="%s",route="%s"`,
			escapeLabel(sample.key.method), escapeLabel(sample.key.route))
		sum := float64(sample.stats.sum.Load()) / float64(time.Second)
		writeSample(&b, "doketfire_http_request_duration_seconds_sum", labels, sum)
		writeSample(&b, "doketfire_http_request_duration_seconds_count", labels, float64(sample.stats.count.Load()))
	}

	writeMetric(&b, "doketfire_go_goroutines", "gauge", "Number of goroutines that currently exist.", "", float64(runtime.NumGoroutine()))
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	writeMetric(&b, "doketfire_go_memstats_alloc_bytes", "gauge", "Bytes of allocated heap objects.", "", float64(mem.Alloc))

	if s.realtime != nil {
		hub := s.realtime.Hub.Stats()
		writeMetric(&b, "doketfire_realtime_clients", "gauge", "Connected SSE clients.", "", float64(hub.Clients))
		writeMetric(&b, "doketfire_realtime_events_total", "counter", "Events published to the hub.", "", float64(hub.Events))
		writeMetric(&b, "doketfire_realtime_events_per_second", "gauge", "Average hub publication rate since startup.", "", hub.EventsPerSecond)
		writeMetric(&b, "doketfire_realtime_discards_total", "counter", "Events dropped for slow SSE clients.", "", float64(hub.Discards))
		writeMetric(&b, "doketfire_realtime_published_total", "counter", "Outbox rows read by the publisher.", "", float64(s.realtime.Publisher.Published()))
		writeMetric(&b, "doketfire_realtime_sequence", "gauge", "Latest sequence known to the hub.", "", float64(hub.Sequence))

		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if lag, err := s.realtime.Publisher.Lag(ctx); err == nil {
			writeMetric(&b, "doketfire_realtime_lag", "gauge", "Retained outbox rows not yet consumed.", "", float64(lag))
		}
	}

	_, _ = io.WriteString(w, b.String())
}

func writeType(b *strings.Builder, name, kind, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

func writeMetric(b *strings.Builder, name, kind, help, labels string, value float64) {
	writeType(b, name, kind, help)
	writeSample(b, name, labels, value)
}

func writeSample(b *strings.Builder, name, labels string, value float64) {
	b.WriteString(name)
	if labels != "" {
		b.WriteByte('{')
		b.WriteString(labels)
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(strconv.FormatFloat(value, 'g', -1, 64))
	b.WriteByte('\n')
}

func escapeLabel(v string) string {
	if !strings.ContainsAny(v, "\\\"\n") {
		return v
	}
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}
