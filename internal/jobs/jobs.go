// Package jobs is a minimal config-driven scheduler (cron-lite): each job
// runs a single SQL statement or an HTTP POST on a fixed interval. It is
// stateless — no run history is recorded — and uses only a stdlib ticker.
//
// The first run of every job happens one interval after Run starts, never
// immediately. Runs of the same job never overlap; a run still in flight
// when its next tick comes due is skipped (missed runs are dropped, not
// caught up). Each run executes under a context derived from the Run
// context with a timeout, so shutdown interrupts in-flight work promptly.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Defaults applied when the corresponding Options field is zero.
const (
	DefaultTickInterval = 500 * time.Millisecond
	DefaultRunTimeout   = 30 * time.Second
)

// Job is one scheduled task. Exactly one of SQL or URL must be set.
type Job struct {
	Name  string
	Every time.Duration
	SQL   string
	URL   string
}

// SQLExecutor runs one SQL statement. In production it wraps the live
// *sql.DB (see internal/app); tests inject fakes.
type SQLExecutor func(ctx context.Context, stmt string) error

// Poster delivers one URL job. In production it is HTTPPoster; tests inject
// fakes.
type Poster func(ctx context.Context, name string, url string) error

// Options configures a Scheduler. Zero fields take defaults; RunSQL is
// required only when a job sets SQL, and a nil Post falls back to
// HTTPPoster(http.DefaultClient).
type Options struct {
	RunSQL     SQLExecutor
	Post       Poster
	Now        func() time.Time
	Tick       time.Duration
	RunTimeout time.Duration
	Logger     *slog.Logger
}

type jobState struct {
	job     Job
	next    time.Time
	running bool
}

// Scheduler runs a fixed set of jobs on a single ticker goroutine.
type Scheduler struct {
	states     []*jobState
	runSQL     SQLExecutor
	post       Poster
	now        func() time.Time
	tick       time.Duration
	runTimeout time.Duration
	log        *slog.Logger

	mu sync.Mutex // guards jobState.next/running and begun
	wg sync.WaitGroup
	// begun reports whether begin has anchored schedules (set by Run).
	begun bool
}

// New validates jobs and builds a Scheduler. Job definitions are copied and
// normalized (names, URLs and SQL are trimmed; one trailing SQL semicolon
// is dropped).
func New(list []Job, opts Options) (*Scheduler, error) {
	if opts.Tick < 0 {
		return nil, fmt.Errorf("jobs: tick interval cannot be negative, got %v", opts.Tick)
	}
	if opts.Tick == 0 {
		opts.Tick = DefaultTickInterval
	}
	if opts.RunTimeout < 0 {
		return nil, fmt.Errorf("jobs: run timeout cannot be negative, got %v", opts.RunTimeout)
	}
	if opts.RunTimeout == 0 {
		opts.RunTimeout = DefaultRunTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Post == nil {
		opts.Post = HTTPPoster(nil)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	seen := make(map[string]struct{}, len(list))
	states := make([]*jobState, 0, len(list))
	start := opts.Now()
	for i, job := range list {
		job.Name = strings.TrimSpace(job.Name)
		job.SQL = strings.TrimSpace(job.SQL)
		job.URL = strings.TrimSpace(job.URL)
		if job.Name == "" {
			return nil, fmt.Errorf("jobs: jobs[%d].name is required", i)
		}
		if _, dup := seen[job.Name]; dup {
			return nil, fmt.Errorf("jobs: jobs[%d].name %q is duplicated", i, job.Name)
		}
		seen[job.Name] = struct{}{}
		if job.Every <= 0 {
			return nil, fmt.Errorf("jobs: job %q: every must be positive", job.Name)
		}
		switch {
		case job.SQL != "" && job.URL != "":
			return nil, fmt.Errorf("jobs: job %q: exactly one of sql or url must be set, got both", job.Name)
		case job.SQL == "" && job.URL == "":
			return nil, fmt.Errorf("jobs: job %q: exactly one of sql or url must be set", job.Name)
		case job.URL != "":
			parsed, err := url.Parse(job.URL)
			if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
				return nil, fmt.Errorf("jobs: job %q: url must be an http(s) URL", job.Name)
			}
		default:
			stmt, err := normalizeSQL(job.SQL)
			if err != nil {
				return nil, fmt.Errorf("jobs: job %q: sql: %w", job.Name, err)
			}
			job.SQL = stmt
			if opts.RunSQL == nil {
				return nil, fmt.Errorf("jobs: job %q sets sql but no SQL executor is configured", job.Name)
			}
		}
		states = append(states, &jobState{job: job, next: start.Add(job.Every)})
	}

	return &Scheduler{
		states:     states,
		runSQL:     opts.RunSQL,
		post:       opts.Post,
		now:        opts.Now,
		tick:       opts.Tick,
		runTimeout: opts.RunTimeout,
		log:        log,
	}, nil
}

// Run anchors every job's first run one interval from now, then ticks until
// ctx is cancelled. On cancellation it waits for in-flight runs (whose
// contexts derive from ctx, so they abort) and returns ctx.Err().
func (s *Scheduler) Run(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.begin(s.now())

	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return ctx.Err()
		case <-ticker.C:
			s.tickOnce(ctx, s.now())
		}
	}
}

// begin (re)anchors schedules: next run is start+Every for every job.
func (s *Scheduler) begin(start time.Time) {
	s.mu.Lock()
	for _, st := range s.states {
		st.next = start.Add(st.job.Every)
		st.running = false
	}
	s.begun = true
	s.mu.Unlock()
}

// hasBegun reports whether Run has anchored the schedules. It lets tests
// synchronize with the Run goroutine before advancing a fake clock.
func (s *Scheduler) hasBegun() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.begun
}

// tickOnce launches every job due at now that is not already running. Due
// jobs always advance their next run to now+Every, so runs missed while a
// previous run was still executing (or while the process was busy) are
// dropped rather than caught up in a burst.
func (s *Scheduler) tickOnce(parent context.Context, now time.Time) {
	s.mu.Lock()
	var due []*jobState
	for _, st := range s.states {
		if now.Before(st.next) {
			continue
		}
		st.next = now.Add(st.job.Every)
		if st.running {
			continue
		}
		st.running = true
		due = append(due, st)
	}
	s.mu.Unlock()

	for _, st := range due {
		s.wg.Add(1)
		go s.execute(parent, st)
	}
}

func (s *Scheduler) execute(parent context.Context, st *jobState) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		st.running = false
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(parent, s.runTimeout)
	defer cancel()
	started := s.now()

	var err error
	if st.job.SQL != "" {
		err = s.runSQL(ctx, st.job.SQL)
	} else {
		err = s.post(ctx, st.job.Name, st.job.URL)
	}
	if err != nil {
		// Shutdown cancellation is expected, not a job failure.
		if parent.Err() != nil && errors.Is(err, context.Canceled) {
			return
		}
		s.log.Warn("job failed", "job", st.job.Name, "err", err)
		return
	}
	s.log.Debug("job completed", "job", st.job.Name, "duration", s.now().Sub(started))
}

// HTTPPoster returns a Poster that POSTs {"job": name} as JSON to the job
// URL using client (http.DefaultClient when nil). The request context —
// in production the per-run timeout context — bounds the call. A non-2xx
// response is an error.
func HTTPPoster(client *http.Client) Poster {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context, name string, rawURL string) error {
		body, err := json.Marshal(map[string]string{"job": name})
		if err != nil {
			return fmt.Errorf("jobs: marshal job payload: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("jobs: POST %q: %w", rawURL, err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("jobs: POST %q: %w", rawURL, err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
			return fmt.Errorf("jobs: POST %q returned %s", rawURL, resp.Status)
		}
		return nil
	}
}

// normalizeSQL trims one trailing semicolon and applies the same
// single-statement guard as the admin SQL console: a semicolon outside
// quoted literals means a second statement and is rejected.
func normalizeSQL(stmt string) (string, error) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("sql statement is empty")
	}
	if hasMultipleStatements(s) {
		return "", errors.New("only a single SQL statement is allowed")
	}
	return s, nil
}

func hasMultipleStatements(stmt string) bool {
	inSingle, inDouble := false, false
	for i := 0; i < len(stmt); i++ {
		switch stmt[i] {
		case '\'':
			if inSingle && i+1 < len(stmt) && stmt[i+1] == '\'' {
				i++ // escaped quote inside a string literal
				continue
			}
			inSingle = !inSingle
		case '"':
			inDouble = !inDouble
		case ';':
			if !inSingle && !inDouble {
				return true
			}
		}
	}
	return false
}
