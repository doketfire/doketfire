package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGzipCompressesJSONResponses(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})

	rec := env.request(t, http.MethodGet, "/api/openapi.json", "", map[string]string{
		"Accept-Encoding": "gzip",
	})
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	body, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if !strings.Contains(string(body), `"openapi"`) {
		t.Fatalf("decompressed body = %s", body[:min(len(body), 120)])
	}
}

func TestGzipSkipsWhenNotAccepted(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})

	rec := env.request(t, http.MethodGet, "/api/openapi.json", "", nil)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding = %q, want empty", rec.Header().Get("Content-Encoding"))
	}
	rec = env.request(t, http.MethodGet, "/api/openapi.json", "", map[string]string{
		"Accept-Encoding": "gzip;q=0",
	})
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("q=0 must disable gzip, got %q", rec.Header().Get("Content-Encoding"))
	}
}

func TestGzipMiddlewareUnit(t *testing.T) {
	t.Parallel()
	s := &Server{}
	payload := `{"hello":"` + strings.Repeat("world", 120) + `"}`
	handler := s.gzipResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(payload))
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/anything", nil)
	req.Header.Set("Accept-Encoding", "br, gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	body, err := io.ReadAll(gz)
	if err != nil || string(body) != payload {
		t.Fatalf("body = %q err=%v", body, err)
	}

	// Small responses stay uncompressed (below the 512-byte threshold).
	small := s.gzipResponse(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hello":"world"}`))
	}))
	rec = httptest.NewRecorder()
	small.ServeHTTP(rec, req)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("small body Content-Encoding = %q, want empty",
			rec.Header().Get("Content-Encoding"))
	}
	if rec.Body.String() != `{"hello":"world"}` {
		t.Fatalf("small body = %q", rec.Body.String())
	}
}

func TestOpenAPIETagAndConditionalRequest(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t, Deps{})

	rec := env.request(t, http.MethodGet, "/api/openapi.json", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("openapi status = %d", rec.Code)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, "\"") {
		t.Fatalf("ETag = %q, want quoted", etag)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=60") {
		t.Fatalf("Cache-Control = %q, want max-age=60", cc)
	}

	rec2 := env.request(t, http.MethodGet, "/api/openapi.json", "", map[string]string{
		"If-None-Match": etag,
	})
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304; body %s", rec2.Code, rec2.Body.String())
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("304 body = %q, want empty", rec2.Body.String())
	}
}
