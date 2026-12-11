package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock for deterministic scheduling.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// lockedBuffer makes slog output safe to read while executors run.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func waitSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestNewValidation(t *testing.T) {
	okSQL := func(context.Context, string) error { return nil }
	base := Job{Name: "nightly", Every: time.Hour, SQL: "PRAGMA optimize"}

	invalid := []struct {
		name string
		jobs []Job
		opts Options
		want string
	}{
		{"empty name", []Job{{Every: time.Hour, SQL: "SELECT 1"}}, Options{RunSQL: okSQL}, "name is required"},
		{"duplicate name", []Job{base, base}, Options{RunSQL: okSQL}, "duplicated"},
		{"zero every", []Job{{Name: "a", SQL: "SELECT 1"}}, Options{RunSQL: okSQL}, "every must be positive"},
		{"negative every", []Job{{Name: "a", Every: -time.Minute, SQL: "SELECT 1"}}, Options{RunSQL: okSQL}, "every must be positive"},
		{"both sql and url", []Job{{Name: "a", Every: time.Hour, SQL: "SELECT 1", URL: "https://example.com/hook"}}, Options{RunSQL: okSQL}, "exactly one"},
		{"neither sql nor url", []Job{{Name: "a", Every: time.Hour}}, Options{RunSQL: okSQL}, "exactly one"},
		{"blank sql and url", []Job{{Name: "a", Every: time.Hour, SQL: "  ", URL: " "}}, Options{RunSQL: okSQL}, "exactly one"},
		{"bad url scheme", []Job{{Name: "a", Every: time.Hour, URL: "ftp://example.com/hook"}}, Options{}, "http(s)"},
		{"url without host", []Job{{Name: "a", Every: time.Hour, URL: "https:///hook"}}, Options{}, "http(s)"},
		{"relative url", []Job{{Name: "a", Every: time.Hour, URL: "/hook"}}, Options{}, "http(s)"},
		{"multi statement sql", []Job{{Name: "a", Every: time.Hour, SQL: "DELETE FROM a; DELETE FROM b"}}, Options{RunSQL: okSQL}, "single SQL statement"},
		{"empty sql statement", []Job{{Name: "a", Every: time.Hour, SQL: " ; "}}, Options{RunSQL: okSQL}, "empty"},
		{"sql without executor", []Job{base}, Options{}, "no SQL executor"},
		{"negative tick", []Job{base}, Options{RunSQL: okSQL, Tick: -time.Second}, "tick"},
		{"negative run timeout", []Job{base}, Options{RunSQL: okSQL, RunTimeout: -time.Second}, "run timeout"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.jobs, tt.opts)
			if err == nil {
				t.Fatalf("New(%+v) succeeded, want error containing %q", tt.jobs, tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}

	valid := []struct {
		name string
		jobs []Job
		opts Options
	}{
		{"sql job", []Job{base}, Options{RunSQL: okSQL}},
		{"url job without explicit poster uses default", []Job{{Name: "a", Every: time.Hour, URL: "https://example.com/hook"}}, Options{}},
		{"trailing semicolon", []Job{{Name: "a", Every: time.Hour, SQL: "PRAGMA optimize;"}}, Options{RunSQL: okSQL}},
		{"semicolon in single quotes", []Job{{Name: "a", Every: time.Hour, SQL: "INSERT INTO t VALUES ('a;b')"}}, Options{RunSQL: okSQL}},
		{"semicolon in double quotes", []Job{{Name: "a", Every: time.Hour, SQL: `SELECT "a;b"`}}, Options{RunSQL: okSQL}},
		{"escaped quote then semicolon in literal", []Job{{Name: "a", Every: time.Hour, SQL: "INSERT INTO t VALUES ('it''s; ok')"}}, Options{RunSQL: okSQL}},
		{"no jobs", nil, Options{}},
	}
	for _, tt := range valid {
		t.Run("valid/"+tt.name, func(t *testing.T) {
			if _, err := New(tt.jobs, tt.opts); err != nil {
				t.Fatalf("New(%+v) error: %v", tt.jobs, err)
			}
		})
	}
}

// TestRunAtInterval drives Run with a fake clock: nothing runs before the
// first interval elapses, then the job fires once per interval.
func TestRunAtInterval(t *testing.T) {
	clock := newFakeClock()
	var mu sync.Mutex
	var stmts []string
	ran := make(chan struct{}, 4)
	sched, err := New([]Job{{Name: "nightly", Every: time.Hour, SQL: " PRAGMA optimize; "}}, Options{
		Now:  clock.now,
		Tick: 5 * time.Millisecond,
		RunSQL: func(_ context.Context, stmt string) error {
			mu.Lock()
			stmts = append(stmts, stmt)
			mu.Unlock()
			ran <- struct{}{}
			return nil
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sched.Run(ctx) }()
	waitFor(t, "scheduler to begin", sched.hasBegun)

	// Not immediately, and not before the interval elapses on the fake clock.
	select {
	case <-ran:
		t.Fatal("job ran before its first interval elapsed")
	case <-time.After(50 * time.Millisecond):
	}

	clock.advance(time.Hour)
	waitSignal(t, "first run", ran)

	clock.advance(time.Hour)
	waitSignal(t, "second run", ran)

	mu.Lock()
	got := append([]string(nil), stmts...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("runs = %d (%v), want 2", len(got), got)
	}
	for _, stmt := range got {
		if stmt != "PRAGMA optimize" {
			t.Fatalf("stmt = %q, want trimmed %q", stmt, "PRAGMA optimize")
		}
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

// TestSQLVsURLRouting fires one SQL job and one URL job on the same tick and
// checks each reaches the right executor with the right arguments.
func TestSQLVsURLRouting(t *testing.T) {
	clock := newFakeClock()
	sqlRan := make(chan string, 1)
	postRan := make(chan [2]string, 1)
	sched, err := New([]Job{
		{Name: "cleanup", Every: time.Hour, SQL: "DELETE FROM t WHERE old = 1"},
		{Name: "ping", Every: time.Hour, URL: "https://example.com/hook"},
	}, Options{
		Now: clock.now,
		RunSQL: func(_ context.Context, stmt string) error {
			sqlRan <- stmt
			return nil
		},
		Post: func(_ context.Context, name string, url string) error {
			postRan <- [2]string{name, url}
			return nil
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sched.begin(clock.now())
	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())

	select {
	case stmt := <-sqlRan:
		if stmt != "DELETE FROM t WHERE old = 1" {
			t.Fatalf("sql stmt = %q", stmt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SQL job did not run")
	}
	select {
	case got := <-postRan:
		if got != [2]string{"ping", "https://example.com/hook"} {
			t.Fatalf("post = %v, want [ping https://example.com/hook]", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("URL job did not run")
	}
	waitFor(t, "jobs to finish", func() bool {
		sched.mu.Lock()
		defer sched.mu.Unlock()
		return !sched.states[0].running && !sched.states[1].running
	})
}

// TestNoOverlapWhileRunning: while a run is blocked, further due ticks must
// not start a second run of the same job; after it finishes, the next due
// tick runs it again.
func TestNoOverlapWhileRunning(t *testing.T) {
	clock := newFakeClock()
	var calls atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	sched, err := New([]Job{{Name: "slow", Every: time.Hour, SQL: "SELECT 1"}}, Options{
		Now: clock.now,
		RunSQL: func(ctx context.Context, _ string) error {
			calls.Add(1)
			started <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sched.begin(clock.now())

	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	waitSignal(t, "first run started", started)
	if n := calls.Load(); n != 1 {
		t.Fatalf("calls = %d, want 1", n)
	}

	// Two more intervals pass while the first run is still blocked: both
	// ticks are due but must be skipped, and no second goroutine starts.
	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	if n := calls.Load(); n != 1 {
		t.Fatalf("calls while running = %d, want 1 (no overlap)", n)
	}
	select {
	case <-started:
		t.Fatal("second run started while first was still running")
	default:
	}

	close(release)
	waitFor(t, "first run to finish", func() bool {
		sched.mu.Lock()
		defer sched.mu.Unlock()
		return !sched.states[0].running
	})

	// next was advanced to (last skip)+Every; reaching it runs the job again.
	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	waitSignal(t, "second run started", started)
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls after release = %d, want 2", n)
	}
	waitFor(t, "second run to finish", func() bool {
		sched.mu.Lock()
		defer sched.mu.Unlock()
		return !sched.states[0].running
	})
}

// TestStopMidJobTerminatesPromptly: cancelling the Run context while an
// executor is blocked on its context must let Run return promptly — this is
// what keeps app Close (cancel -> wg.Wait -> DB close) from hanging.
func TestStopMidJobTerminatesPromptly(t *testing.T) {
	clock := newFakeClock()
	started := make(chan struct{}, 1)
	sched, err := New([]Job{{Name: "slow", Every: time.Hour, SQL: "SELECT 1"}}, Options{
		Now:  clock.now,
		Tick: 5 * time.Millisecond,
		RunSQL: func(ctx context.Context, _ string) error {
			started <- struct{}{}
			<-ctx.Done() // block until the run context is cancelled
			return ctx.Err()
		},
		Logger: discardLogger(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sched.Run(ctx) }()
	waitFor(t, "scheduler to begin", sched.hasBegun)

	clock.advance(time.Hour)
	waitSignal(t, "job started", started)

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return promptly after cancel mid-job")
	}
}

// TestFailureIsLoggedAndSchedulerContinues: a failing run is logged and does
// not stop later runs.
func TestFailureIsLoggedAndSchedulerContinues(t *testing.T) {
	clock := newFakeClock()
	logs := &lockedBuffer{}
	var calls atomic.Int32
	sched, err := New([]Job{{Name: "flaky", Every: time.Hour, SQL: "SELECT 1"}}, Options{
		Now: clock.now,
		RunSQL: func(context.Context, string) error {
			if calls.Add(1) == 1 {
				return errors.New("boom")
			}
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sched.begin(clock.now())

	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	waitFor(t, "failure to be logged", func() bool {
		return strings.Contains(logs.String(), "job failed") && strings.Contains(logs.String(), "flaky")
	})

	clock.advance(time.Hour)
	sched.tickOnce(ctx, clock.now())
	waitFor(t, "second run", func() bool { return calls.Load() == 2 })
}

// TestHTTPPoster: the production poster POSTs {"job": name} JSON, treats
// non-2xx as an error, and surfaces transport failures.
func TestHTTPPoster(t *testing.T) {
	type request struct {
		method      string
		contentType string
		job         string
	}
	seen := make(chan request, 1)
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]string
		_ = json.Unmarshal(body, &payload)
		seen <- request{method: r.Method, contentType: r.Header.Get("Content-Type"), job: payload["job"]}
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	post := HTTPPoster(http.DefaultClient)
	ctx := context.Background()
	if err := post(ctx, "nightly", srv.URL); err != nil {
		t.Fatalf("POST 200: %v", err)
	}
	select {
	case got := <-seen:
		if got.method != http.MethodPost || got.job != "nightly" || got.contentType != "application/json" {
			t.Fatalf("request = %+v, want POST nightly application/json", got)
		}
	default:
		t.Fatal("server did not receive request")
	}

	status.Store(http.StatusInternalServerError)
	if err := post(ctx, "nightly", srv.URL); err == nil {
		t.Fatal("POST 500 succeeded, want error")
	} else if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %q, want it to mention 500", err)
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	if err := post(ctx, "nightly", closedURL); err == nil {
		t.Fatal("POST to closed server succeeded, want error")
	}
}
