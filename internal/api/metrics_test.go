package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestMetricsEndpoint(t *testing.T) {
	env := newTestEnv(t, Deps{Config: Config{Metrics: true}})

	for i := 0; i < 3; i++ {
		if rec := env.request(t, http.MethodGet, "/api/health", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("health status = %d", rec.Code)
		}
	}
	if rec := env.request(t, http.MethodGet, "/api/missing", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d", rec.Code)
	}

	rec := env.request(t, http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("metrics content type = %q", ct)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("metrics cache control = %q", got)
	}

	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE doketfire_uptime_seconds gauge",
		"# TYPE doketfire_http_in_flight_requests gauge",
		`doketfire_http_requests_total{method="GET",route="/api/health",status="200"} 3`,
		`doketfire_http_requests_total{method="GET",route="unmatched",status="404"} 1`,
		`doketfire_http_request_duration_seconds_count{method="GET",route="/api/health"} 3`,
		"# TYPE doketfire_go_goroutines gauge",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "doketfire_realtime_clients") {
		t.Fatal("metrics expose realtime without a runtime")
	}

	// The scrape itself is recorded after the response is generated, so the
	// next scrape must include it.
	next := env.request(t, http.MethodGet, "/metrics", "", nil).Body.String()
	if !strings.Contains(next, `doketfire_http_requests_total{method="GET",route="/metrics",status="200"} 1`) {
		t.Fatalf("second scrape did not record the first:\n%s", next)
	}
}

func TestMetricsDisabled(t *testing.T) {
	env := newTestEnv(t, Deps{})
	rec := env.request(t, http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("metrics status = %d, want 404", rec.Code)
	}
}

func TestRouteLabel(t *testing.T) {
	cases := map[string]string{
		"":                                    "unmatched",
		"GET /api/health":                     "/api/health",
		"GET /api/collections/{name}/records": "/api/collections/{name}/records",
		"POST /api/admin/collections/{name}":  "/api/admin/collections/{name}",
		"GET /api/collections/{name}/records/{id}": "/api/collections/{name}/records/{id}",
	}
	for pattern, want := range cases {
		if got := routeLabel(pattern); got != want {
			t.Fatalf("routeLabel(%q) = %q, want %q", pattern, got, want)
		}
	}
}

func TestEscapeLabel(t *testing.T) {
	if got := escapeLabel(`a"b\c` + "\n"); got != `a\"b\\c\n` {
		t.Fatalf("escapeLabel = %q", got)
	}
	if got := escapeLabel("/api/health"); got != "/api/health" {
		t.Fatalf("escapeLabel changed safe text: %q", got)
	}
}
