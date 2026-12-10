package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

// gzipMinBytes is the smallest response size worth compressing: below it the
// CPU and framing overhead outweigh the bandwidth saved.
const gzipMinBytes = 512

// gzipResponse compresses JSON and text responses when the client accepts
// gzip. SSE streams and bodyless statuses are never compressed, and neither
// are responses the handler already encoded or smaller than gzipMinBytes.
func (s *Server) gzipResponse(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/realtime" || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Add("Vary", "Accept-Encoding")
		gz := gzipPool.Get().(*gzip.Writer)
		gz.Reset(w)
		gw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		next.ServeHTTP(gw, r)
		_ = gw.finish()
		gzipPool.Put(gz)
	})
}

var gzipPool = sync.Pool{
	New: func() any { return gzip.NewWriter(io.Discard) },
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz        *gzip.Writer
	status    int
	forwarded bool
	eligible  bool
	decided   bool
	compress  bool
	pending   bytes.Buffer
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		part = strings.TrimSpace(part)
		if part == "gzip" || strings.HasPrefix(part, "gzip;") {
			return !strings.Contains(strings.ReplaceAll(part, " ", ""), "q=0")
		}
	}
	return false
}

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return // superfluous WriteHeader calls are ignored, like net/http
	}
	w.status = status
	if status == http.StatusNoContent || status == http.StatusNotModified ||
		status == http.StatusResetContent {
		w.decided = true
		w.forwardPlain()
		return
	}
	if !w.decided {
		w.decided = true
		ct := w.Header().Get("Content-Type")
		w.eligible = w.Header().Get("Content-Encoding") == "" &&
			(strings.Contains(ct, "application/json") || strings.Contains(ct, "text/"))
	}
	if !w.eligible {
		w.forwardPlain()
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.compress {
		return w.gz.Write(p)
	}
	if !w.eligible {
		return w.ResponseWriter.Write(p)
	}
	w.pending.Write(p)
	if w.pending.Len() >= gzipMinBytes {
		if err := w.activate(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *gzipResponseWriter) activate() error {
	w.compress = true
	w.Header().Set("Content-Encoding", "gzip")
	w.Header().Del("Content-Length")
	w.forwardHeader()
	if _, err := w.gz.Write(w.pending.Bytes()); err != nil {
		return err
	}
	w.pending.Reset()
	return nil
}

func (w *gzipResponseWriter) forwardHeader() {
	if w.forwarded {
		return
	}
	w.forwarded = true
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *gzipResponseWriter) forwardPlain() {
	w.forwardHeader()
	if w.pending.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.pending.Bytes())
		w.pending.Reset()
	}
}

// Flush implements http.Flusher so streaming handlers keep working; the
// realtime endpoint is excluded before this writer is installed.
func (w *gzipResponseWriter) Flush() {
	if !w.forwarded {
		if w.eligible && w.pending.Len() > 0 {
			_ = w.activate()
		} else {
			w.forwardPlain()
		}
	}
	if w.compress {
		_ = w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) finish() error {
	if !w.forwarded {
		w.forwardPlain()
	}
	if w.compress {
		return w.gz.Close()
	}
	return nil
}
