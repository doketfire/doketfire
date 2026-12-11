package config

import (
	"strings"
	"testing"
	"time"
)

func TestJobsYAMLLoad(t *testing.T) {
	t.Parallel()

	cfg, err := Parse(strings.NewReader(`
jobs:
  - name: nightly-cleanup
    every: 24h
    sql: DELETE FROM sessions WHERE created_at < 0
  - name: ping-external
    every: 45m
    url: https://example.com/hook
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Jobs) != 2 {
		t.Fatalf("jobs = %+v, want 2 entries", cfg.Jobs)
	}
	first := cfg.Jobs[0]
	if first.Name != "nightly-cleanup" || time.Duration(first.Every) != 24*time.Hour ||
		first.SQL != "DELETE FROM sessions WHERE created_at < 0" || first.URL != "" {
		t.Fatalf("first job = %+v", first)
	}
	second := cfg.Jobs[1]
	if second.Name != "ping-external" || time.Duration(second.Every) != 45*time.Minute ||
		second.URL != "https://example.com/hook" || second.SQL != "" {
		t.Fatalf("second job = %+v", second)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate loaded config: %v", err)
	}
}

// TestNoJobsKeepsDefaults: a config without a jobs: key loads exactly as
// before — no jobs, and the rest of the defaults untouched.
func TestNoJobsKeepsDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := Parse(strings.NewReader("schema_path: custom.yaml\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", cfg.Jobs)
	}
	if cfg.SchemaPath != "custom.yaml" || cfg.Server.Addr != Default().Server.Addr {
		t.Fatalf("defaults changed: %+v", cfg)
	}

	cfg, err = Load("")
	if err != nil {
		t.Fatalf("Load(\"\"): %v", err)
	}
	if len(cfg.Jobs) != 0 {
		t.Fatalf("jobs = %+v, want none", cfg.Jobs)
	}
}

func TestJobsStrictDecodingStillRejectsUnknownKeys(t *testing.T) {
	t.Parallel()

	if _, err := Parse(strings.NewReader("bogus_key: true\n")); err == nil {
		t.Fatal("expected unknown top-level key to be rejected")
	}
	if _, err := Parse(strings.NewReader(`
jobs:
  - name: a
    every: 1h
    sql: SELECT 1
    bogus: true
`)); err == nil {
		t.Fatal("expected unknown job key to be rejected")
	}
}

func TestJobEveryYAMLRejectsUnitlessAndZeroFailsValidation(t *testing.T) {
	t.Parallel()

	if _, err := Parse(strings.NewReader(`
jobs:
  - name: a
    every: 24
    sql: SELECT 1
`)); err == nil {
		t.Fatal("expected unitless every to be rejected")
	}
	if _, err := Parse(strings.NewReader(`
jobs:
  - name: a
    every: 0
    sql: SELECT 1
`)); err == nil {
		t.Fatal("expected every: 0 to fail validation")
	}
}

func TestJobValidation(t *testing.T) {
	t.Parallel()

	valid := []JobConfig{
		{Name: "cleanup", Every: Duration(time.Hour), SQL: "DELETE FROM t"},
		{Name: "cleanup", Every: Duration(time.Hour), SQL: "DELETE FROM t;"}, // trailing semicolon tolerated
		{Name: "cleanup", Every: Duration(time.Hour), SQL: "INSERT INTO t VALUES ('a;b')"},
		{Name: "cleanup", Every: Duration(time.Hour), SQL: `SELECT "a;b"`},
		{Name: "cleanup", Every: Duration(time.Hour), SQL: "INSERT INTO t VALUES ('it''s; ok')"},
		{Name: "ping", Every: Duration(time.Hour), URL: "https://example.com/hook"},
		{Name: "ping", Every: Duration(time.Hour), URL: "http://localhost:9000/hook"},
	}
	for _, job := range valid {
		cfg := Default()
		cfg.Jobs = []JobConfig{job}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate(%+v): %v", job, err)
		}
	}

	t.Run("two valid jobs", func(t *testing.T) {
		cfg := Default()
		cfg.Jobs = []JobConfig{
			{Name: "a", Every: Duration(time.Hour), SQL: "SELECT 1"},
			{Name: "b", Every: Duration(time.Hour), URL: "https://example.com/hook"},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
	})

	invalid := []struct {
		name string
		jobs []JobConfig
		want string
	}{
		{"empty name", []JobConfig{{Every: Duration(time.Hour), SQL: "SELECT 1"}}, "jobs[0].name"},
		{"blank name", []JobConfig{{Name: "  ", Every: Duration(time.Hour), SQL: "SELECT 1"}}, "jobs[0].name"},
		{"duplicate name", []JobConfig{
			{Name: "a", Every: Duration(time.Hour), SQL: "SELECT 1"},
			{Name: "a", Every: Duration(time.Hour), URL: "https://example.com/hook"},
		}, "duplicated"},
		{"zero every", []JobConfig{{Name: "a", SQL: "SELECT 1"}}, "jobs[0].every"},
		{"negative every", []JobConfig{{Name: "a", Every: Duration(-time.Minute), SQL: "SELECT 1"}}, "jobs[0].every"},
		{"both sql and url", []JobConfig{{Name: "a", Every: Duration(time.Hour), SQL: "SELECT 1", URL: "https://example.com/hook"}}, "exactly one"},
		{"neither sql nor url", []JobConfig{{Name: "a", Every: Duration(time.Hour)}}, "exactly one"},
		{"blank sql only", []JobConfig{{Name: "a", Every: Duration(time.Hour), SQL: "  "}}, "exactly one"},
		{"bad url scheme", []JobConfig{{Name: "a", Every: Duration(time.Hour), URL: "ftp://example.com/hook"}}, "jobs[0].url"},
		{"url without host", []JobConfig{{Name: "a", Every: Duration(time.Hour), URL: "https:///hook"}}, "jobs[0].url"},
		{"relative url", []JobConfig{{Name: "a", Every: Duration(time.Hour), URL: "/hook"}}, "jobs[0].url"},
		{"multi statement sql", []JobConfig{{Name: "a", Every: Duration(time.Hour), SQL: "DELETE FROM a; DELETE FROM b"}}, "single SQL statement"},
		{"double trailing semicolon", []JobConfig{{Name: "a", Every: Duration(time.Hour), SQL: "SELECT 1;;"}}, "single SQL statement"},
		{"empty sql statement", []JobConfig{{Name: "a", Every: Duration(time.Hour), SQL: ";"}}, "empty"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Default()
			cfg.Jobs = tt.jobs
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("Validate(%+v) succeeded, want error containing %q", tt.jobs, tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want substring %q", err, tt.want)
			}
		})
	}
}
