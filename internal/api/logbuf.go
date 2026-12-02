package api

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// requestLogEntry is the subset of request metadata exposed to the panel.
type requestLogEntry struct {
	Time       int64   `json:"time"`
	Method     string  `json:"method"`
	Path       string  `json:"path"`
	Status     int     `json:"status"`
	Bytes      int64   `json:"bytes"`
	DurationMS float64 `json:"durationMs"`
	IP         string  `json:"ip"`
	RequestID  string  `json:"requestId"`
}

type logBuffer struct {
	mu      sync.Mutex
	entries []requestLogEntry
	max     int
}

func newLogBuffer(max int) *logBuffer {
	if max < 50 {
		max = 50
	}
	return &logBuffer{entries: make([]requestLogEntry, 0, max), max: max}
}

// SetMax resizes the ring and drops the oldest entries when it shrinks.
func (b *logBuffer) SetMax(max int) {
	if b == nil {
		return
	}
	if max < 50 {
		max = 50
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.max = max
	if len(b.entries) > max {
		b.entries = append([]requestLogEntry(nil), b.entries[len(b.entries)-max:]...)
	}
}

func (b *logBuffer) Add(entry requestLogEntry) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.entries) >= b.max {
		copy(b.entries, b.entries[1:])
		b.entries[len(b.entries)-1] = entry
		return
	}
	b.entries = append(b.entries, entry)
}

// List returns the newest matching entries first. total counts every match
// before the limit is applied.
func (b *logBuffer) List(q string, status, limit int) ([]requestLogEntry, int, bool) {
	if b == nil {
		return []requestLogEntry{}, 0, false
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}
	q = strings.ToLower(strings.TrimSpace(q))

	b.mu.Lock()
	defer b.mu.Unlock()

	matched := make([]requestLogEntry, 0, len(b.entries))
	for i := len(b.entries) - 1; i >= 0; i-- {
		entry := b.entries[i]
		if status > 0 && entry.Status != status {
			continue
		}
		if q != "" {
			haystack := strings.ToLower(entry.Method + " " + entry.Path + " " + entry.IP + " " + entry.RequestID)
			if !strings.Contains(haystack, q) {
				continue
			}
		}
		matched = append(matched, entry)
	}
	total := len(matched)
	truncated := total > limit
	if truncated {
		matched = matched[:limit]
	}
	return matched, total, truncated
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// requestLogger records API requests in memory for the panel log screen. The
// SSE stream is passed through untouched so streaming keeps working.
func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.logs == nil || !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/realtime" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		recorder := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(recorder, r)
		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		s.logs.Add(requestLogEntry{
			Time:       start.UTC().UnixMilli(),
			Method:     r.Method,
			Path:       r.URL.Path,
			Status:     status,
			Bytes:      recorder.bytes,
			DurationMS: float64(time.Since(start).Microseconds()) / 1000,
			IP:         s.clientIP(r),
			RequestID:  RequestID(r.Context()),
		})
	})
}

// clientIP returns the caller identity used by request logs and auth rate
// limiting. X-Forwarded-For is honored only when the server is explicitly
// configured behind a trusted reverse proxy; otherwise the transport peer is
// authoritative and clients cannot spoof their identity.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		return forwardedClientIP(r)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func forwardedClientIP(r *http.Request) string {
	if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
		if first, _, ok := strings.Cut(forwarded, ","); ok {
			return strings.TrimSpace(first)
		}
		return forwarded
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
