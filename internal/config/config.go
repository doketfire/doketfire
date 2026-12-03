// Package config loads and validates Doketfire runtime configuration from
// defaults, strict YAML config files, and DOKET_* environment variables.
// Declarative collection schemas remain separate in doketfire.yaml.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config holds the runtime configuration for a Doketfire server instance.
type Config struct {
	SchemaPath    string              `yaml:"schema_path"`
	Server        ServerConfig        `yaml:"server"`
	Database      DatabaseConfig      `yaml:"database"`
	Auth          AuthConfig          `yaml:"auth"`
	Storage       StorageConfig       `yaml:"storage"`
	Query         QueryConfig         `yaml:"query"`
	Realtime      RealtimeConfig      `yaml:"realtime"`
	Observability ObservabilityConfig `yaml:"observability"`
}

// ServerConfig configures the HTTP/TLS listener.
type ServerConfig struct {
	Addr string   `yaml:"addr"`
	CORS []string `yaml:"cors"`
	// TrustProxy makes the server use X-Forwarded-For for client identity
	// (request logs and auth rate limiting). Enable it only behind a trusted
	// reverse proxy; otherwise clients can spoof their address.
	TrustProxy bool      `yaml:"trust_proxy"`
	TLS        TLSConfig `yaml:"tls"`
}

// TLSConfig configures transport security.
type TLSConfig struct {
	Mode        string `yaml:"mode"` // none | acme | manual
	Domain      string `yaml:"domain"`
	Cert        string `yaml:"cert"`
	Key         string `yaml:"key"`
	AutocertDir string `yaml:"autocert_dir"`
}

// DatabaseConfig configures the database engine and connection pool.
type DatabaseConfig struct {
	Engine       string        `yaml:"engine"` // sqlite (implemented). libsql/bbolt are reserved, not implemented yet.
	Path         string        `yaml:"path"`
	BusyTimeout  time.Duration `yaml:"busy_timeout"`
	MaxOpenConns int           `yaml:"max_open_conns"`
	Synchronous  string        `yaml:"synchronous"` // NORMAL | FULL
	// OptimizeInterval runs PRAGMA optimize periodically and once at shutdown.
	// Zero disables it.
	OptimizeInterval Duration `yaml:"optimize_interval"`
}

// Duration is a time.Duration that accepts Go duration strings in YAML
// ("24h", "45m") and the bare integer 0 used to disable optional timers.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Tag == "!!int" {
		if node.Value == "0" {
			*d = 0
			return nil
		}
		return fmt.Errorf("duration %q must include a unit (e.g. 24h); use 0 to disable", node.Value)
	}
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// AuthConfig configures authentication providers, roles, and token TTLs.
type AuthConfig struct {
	Providers  []string                       `yaml:"providers"`
	Roles      []string                       `yaml:"roles"`
	AccessTTL  time.Duration                  `yaml:"access_ttl"`
	RefreshTTL time.Duration                  `yaml:"refresh_ttl"`
	JWTSecret  string                         `yaml:"jwt_secret"`
	Issuer     string                         `yaml:"issuer"`
	Audience   string                         `yaml:"audience"`
	OAuth      map[string]OAuthProviderConfig `yaml:"oauth"`
}

// OAuthProviderConfig configures a GitHub- or Google-style OAuth2 provider.
type OAuthProviderConfig struct {
	ClientID     string   `yaml:"client_id"`
	ClientSecret string   `yaml:"client_secret"`
	RedirectURL  string   `yaml:"redirect_url"`
	Scopes       []string `yaml:"scopes"`
}

// StorageConfig configures file storage.
type StorageConfig struct {
	Driver   string                  `yaml:"driver"` // local (implemented). s3 is reserved, not implemented yet.
	LocalDir string                  `yaml:"local_dir"`
	Buckets  map[string]BucketConfig `yaml:"buckets"`
}

// BucketConfig configures a logical storage bucket.
type BucketConfig struct {
	Public       bool  `yaml:"public"`
	MaxSizeBytes int64 `yaml:"max_size_bytes"`
}

// QueryConfig bounds query pagination and execution time.
type QueryConfig struct {
	DefaultLimit int           `yaml:"default_limit"`
	MaxLimit     int           `yaml:"max_limit"`
	MaxSortDocs  int           `yaml:"max_sort_docs"`
	Timeout      time.Duration `yaml:"timeout"`
}

// RealtimeConfig bounds the outbox poller, SSE buffers and retention window.
type RealtimeConfig struct {
	PollInterval    time.Duration `yaml:"poll_interval"`
	BatchLimit      int           `yaml:"batch_limit"`
	Heartbeat       time.Duration `yaml:"heartbeat"`
	Buffer          int           `yaml:"buffer"`
	Ring            int           `yaml:"ring"`
	CleanupInterval time.Duration `yaml:"cleanup_interval"`
	RetentionDays   int           `yaml:"retention_days"`
	RetentionRows   int           `yaml:"retention_rows"`
}

// ObservabilityConfig configures logging and metrics exposure.
type ObservabilityConfig struct {
	LogLevel string `yaml:"log_level"` // debug | info | warn | error
	Metrics  bool   `yaml:"metrics"`
}

// Default returns safe baseline configuration values.
func Default() Config {
	return Config{
		SchemaPath: "doketfire.yaml",
		Server: ServerConfig{
			Addr: "127.0.0.1:8090",
			TLS: TLSConfig{
				Mode: "none",
			},
		},
		Database: DatabaseConfig{
			Engine:           "sqlite",
			Path:             "./data/app.db",
			BusyTimeout:      5 * time.Second,
			MaxOpenConns:     4,
			Synchronous:      "NORMAL",
			OptimizeInterval: Duration(24 * time.Hour),
		},
		Auth: AuthConfig{
			Providers:  []string{"password"},
			Roles:      []string{"anon", "user", "admin"},
			AccessTTL:  15 * time.Minute,
			RefreshTTL: 720 * time.Hour,
		},
		Storage: StorageConfig{
			Driver:   "local",
			LocalDir: "./data/files",
		},
		Query: QueryConfig{
			DefaultLimit: 50,
			MaxLimit:     500,
			MaxSortDocs:  10000,
			Timeout:      5 * time.Second,
		},
		Realtime: RealtimeConfig{
			PollInterval:    200 * time.Millisecond,
			BatchLimit:      500,
			Heartbeat:       15 * time.Second,
			Buffer:          256,
			Ring:            1024,
			CleanupInterval: time.Hour,
			RetentionDays:   7,
			RetentionRows:   10000,
		},
		Observability: ObservabilityConfig{
			LogLevel: "info",
			Metrics:  true,
		},
	}
}

// Load reads runtime configuration from defaults, an optional strict YAML file,
// and DOKET_* environment variables (with DOCPOCKET_* legacy aliases where applicable),
// then validates the resulting configuration.
func Load(path string) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config %q: %w", path, err)
		}
		if err := decodeYAML(bytes.NewReader(data), &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %q: %w", path, err)
		}
	}
	if err := applyEnv(&cfg); err != nil {
		return Config{}, err
	}
	normalize(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Parse decodes strict YAML config on top of defaults without reading env vars.
func Parse(r io.Reader) (Config, error) {
	cfg := Default()
	if err := decodeYAML(r, &cfg); err != nil {
		return Config{}, err
	}
	normalize(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func decodeYAML(r io.Reader, cfg *Config) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read yaml: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("decode yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("decode yaml: multiple documents are not supported")
		}
		return fmt.Errorf("decode yaml: %w", err)
	}
	return nil
}

func normalize(cfg *Config) {
	cfg.SchemaPath = strings.TrimSpace(cfg.SchemaPath)
	cfg.Server.Addr = strings.TrimSpace(cfg.Server.Addr)
	cfg.Server.TLS.Mode = strings.ToLower(strings.TrimSpace(cfg.Server.TLS.Mode))
	cfg.Database.Engine = strings.ToLower(strings.TrimSpace(cfg.Database.Engine))
	cfg.Database.Path = strings.TrimSpace(cfg.Database.Path)
	cfg.Database.Synchronous = strings.ToUpper(strings.TrimSpace(cfg.Database.Synchronous))
	cfg.Storage.Driver = strings.ToLower(strings.TrimSpace(cfg.Storage.Driver))
	cfg.Storage.LocalDir = strings.TrimSpace(cfg.Storage.LocalDir)
	cfg.Observability.LogLevel = strings.ToLower(strings.TrimSpace(cfg.Observability.LogLevel))
}

func applyEnv(cfg *Config) error {
	if v, ok := lookupEnv("DOKET_SCHEMA"); ok {
		cfg.SchemaPath = v
	}
	if v, ok := lookupEnv("DOKET_HTTP", "DOCPOCKET_HTTP"); ok {
		cfg.Server.Addr = v
	}
	if v, ok := lookupEnv("DOKET_CORS", "DOCPOCKET_CORS"); ok {
		cfg.Server.CORS = splitCSV(v)
	}
	if v, ok := lookupEnv("DOKET_TRUST_PROXY"); ok {
		parsed, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid DOKET_TRUST_PROXY %q: %w", v, err)
		}
		cfg.Server.TrustProxy = parsed
	}
	if v, ok := lookupEnv("DOKET_TLS_MODE"); ok {
		cfg.Server.TLS.Mode = v
	}
	if v, ok := lookupEnv("DOKET_TLS_DOMAIN"); ok {
		cfg.Server.TLS.Domain = v
	}
	if v, ok := lookupEnv("DOKET_TLS_CERT"); ok {
		cfg.Server.TLS.Cert = v
	}
	if v, ok := lookupEnv("DOKET_TLS_KEY"); ok {
		cfg.Server.TLS.Key = v
	}
	if v, ok := lookupEnv("DOKET_AUTOCERT_DIR"); ok {
		cfg.Server.TLS.AutocertDir = v
	}
	if v, ok := lookupEnv("DOKET_DB_ENGINE"); ok {
		cfg.Database.Engine = v
	}
	if v, ok := lookupEnv("DOKET_DB_PATH"); ok {
		cfg.Database.Path = v
	}
	if v, ok := lookupEnv("DOKET_DB_SYNCHRONOUS"); ok {
		cfg.Database.Synchronous = v
	}
	if err := applyDurationEnv(&cfg.Database.BusyTimeout, "DOKET_DB_BUSY_TIMEOUT"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Database.MaxOpenConns, "DOKET_DB_MAX_OPEN_CONNS"); err != nil {
		return err
	}
	optimize := time.Duration(cfg.Database.OptimizeInterval)
	if err := applyDurationEnv(&optimize, "DOKET_DB_OPTIMIZE_INTERVAL"); err != nil {
		return err
	}
	cfg.Database.OptimizeInterval = Duration(optimize)
	if err := applyDurationEnv(&cfg.Auth.AccessTTL, "DOKET_AUTH_ACCESS_TTL"); err != nil {
		return err
	}
	if err := applyDurationEnv(&cfg.Auth.RefreshTTL, "DOKET_AUTH_REFRESH_TTL"); err != nil {
		return err
	}
	if v, ok := lookupEnv("DOKET_AUTH_JWT_SECRET"); ok {
		cfg.Auth.JWTSecret = v
	}
	if v, ok := lookupEnv("DOKET_AUTH_ISSUER"); ok {
		cfg.Auth.Issuer = v
	}
	if v, ok := lookupEnv("DOKET_AUTH_AUDIENCE"); ok {
		cfg.Auth.Audience = v
	}
	for _, provider := range []string{"github", "google"} {
		envPrefix := "DOKET_AUTH_" + strings.ToUpper(provider) + "_"
		key := strings.ToLower(provider)
		pc := cfg.Auth.OAuth[key]
		if v, ok := lookupEnv(envPrefix + "CLIENT_ID"); ok {
			pc.ClientID = v
		}
		if v, ok := lookupEnv(envPrefix + "CLIENT_SECRET"); ok {
			pc.ClientSecret = v
		}
		if v, ok := lookupEnv(envPrefix + "REDIRECT_URL"); ok {
			pc.RedirectURL = v
		}
		if pc.ClientID != "" || pc.ClientSecret != "" || pc.RedirectURL != "" {
			if cfg.Auth.OAuth == nil {
				cfg.Auth.OAuth = make(map[string]OAuthProviderConfig)
			}
			cfg.Auth.OAuth[key] = pc
		}
	}
	if v, ok := lookupEnv("DOKET_STORAGE_DRIVER"); ok {
		cfg.Storage.Driver = v
	}
	if v, ok := lookupEnv("DOKET_STORAGE_LOCAL_DIR"); ok {
		cfg.Storage.LocalDir = v
	}
	if err := applyIntEnv(&cfg.Query.DefaultLimit, "DOKET_QUERY_DEFAULT_LIMIT"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Query.MaxLimit, "DOKET_QUERY_MAX_LIMIT"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Query.MaxSortDocs, "DOKET_QUERY_MAX_SORT_DOCS"); err != nil {
		return err
	}
	if err := applyDurationEnv(&cfg.Query.Timeout, "DOKET_QUERY_TIMEOUT"); err != nil {
		return err
	}
	if err := applyDurationEnv(&cfg.Realtime.PollInterval, "DOKET_REALTIME_POLL_INTERVAL"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Realtime.BatchLimit, "DOKET_REALTIME_BATCH_LIMIT"); err != nil {
		return err
	}
	if err := applyDurationEnv(&cfg.Realtime.Heartbeat, "DOKET_REALTIME_HEARTBEAT"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Realtime.Buffer, "DOKET_REALTIME_BUFFER"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Realtime.Ring, "DOKET_REALTIME_RING"); err != nil {
		return err
	}
	if err := applyDurationEnv(&cfg.Realtime.CleanupInterval, "DOKET_REALTIME_CLEANUP_INTERVAL"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Realtime.RetentionDays, "DOKET_REALTIME_RETENTION_DAYS"); err != nil {
		return err
	}
	if err := applyIntEnv(&cfg.Realtime.RetentionRows, "DOKET_REALTIME_RETENTION_ROWS"); err != nil {
		return err
	}
	if v, ok := lookupEnv("DOKET_LOG_LEVEL", "DOCPOCKET_LOG_LEVEL"); ok {
		cfg.Observability.LogLevel = v
	}
	if v, ok := lookupEnv("DOKET_METRICS"); ok {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid DOKET_METRICS %q: %w", v, err)
		}
		cfg.Observability.Metrics = b
	}
	return nil
}

func lookupEnv(keys ...string) (string, bool) {
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok && strings.TrimSpace(v) != "" {
			return v, true
		}
	}
	return "", false
}

func applyIntEnv(dst *int, key string) error {
	v, ok := lookupEnv(key)
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", key, v, err)
	}
	*dst = n
	return nil
}

func applyDurationEnv(dst *time.Duration, key string) error {
	v, ok := lookupEnv(key)
	if !ok {
		return nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("invalid %s %q: %w", key, v, err)
	}
	*dst = d
	return nil
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Validate checks runtime configuration invariants before starting services.
func (c Config) Validate() error {
	if c.SchemaPath == "" {
		return errors.New("config: schema_path is required")
	}
	if c.Server.Addr == "" {
		return errors.New("config: server.addr is required")
	}
	switch c.Server.TLS.Mode {
	case "none":
	case "acme":
		if strings.TrimSpace(c.Server.TLS.Domain) == "" {
			return errors.New("config: server.tls.domain is required when tls.mode is acme")
		}
	case "manual":
		if strings.TrimSpace(c.Server.TLS.Cert) == "" || strings.TrimSpace(c.Server.TLS.Key) == "" {
			return errors.New("config: server.tls.cert and server.tls.key are required when tls.mode is manual")
		}
	default:
		return fmt.Errorf("config: invalid server.tls.mode %q", c.Server.TLS.Mode)
	}

	switch c.Database.Engine {
	case "sqlite":
	case "libsql", "bbolt":
		return fmt.Errorf("config: database.engine %q is not implemented yet (supported: sqlite)", c.Database.Engine)
	default:
		return fmt.Errorf("config: invalid database.engine %q (supported: sqlite)", c.Database.Engine)
	}
	if c.Database.Path == "" {
		return errors.New("config: database.path is required")
	}
	if c.Database.BusyTimeout <= 0 {
		return errors.New("config: database.busy_timeout must be positive")
	}
	if c.Database.MaxOpenConns < 1 {
		return errors.New("config: database.max_open_conns must be >= 1")
	}
	if c.Database.Synchronous != "NORMAL" && c.Database.Synchronous != "FULL" {
		return fmt.Errorf("config: database.synchronous must be NORMAL or FULL, got %q", c.Database.Synchronous)
	}
	if c.Database.OptimizeInterval < 0 {
		return errors.New("config: database.optimize_interval cannot be negative")
	}

	if len(c.Auth.Providers) == 0 {
		return errors.New("config: auth.providers cannot be empty")
	}
	if len(c.Auth.Roles) == 0 {
		return errors.New("config: auth.roles cannot be empty")
	}
	if c.Auth.AccessTTL <= 0 {
		return errors.New("config: auth.access_ttl must be positive")
	}
	if c.Auth.RefreshTTL < c.Auth.AccessTTL {
		return errors.New("config: auth.refresh_ttl must be >= auth.access_ttl")
	}
	if c.Auth.JWTSecret != "" && len(c.Auth.JWTSecret) < 32 {
		return errors.New("config: auth.jwt_secret must be at least 32 bytes")
	}

	switch c.Storage.Driver {
	case "local":
		if c.Storage.LocalDir == "" {
			return errors.New("config: storage.local_dir is required for local driver")
		}
	case "s3":
		return fmt.Errorf("config: storage.driver %q is not implemented yet (supported: local)", c.Storage.Driver)
	default:
		return fmt.Errorf("config: invalid storage.driver %q (supported: local)", c.Storage.Driver)
	}
	for name, b := range c.Storage.Buckets {
		if b.MaxSizeBytes < 0 {
			return fmt.Errorf("config: bucket %q max_size_bytes cannot be negative", name)
		}
	}

	if c.Query.DefaultLimit < 1 {
		return errors.New("config: query.default_limit must be >= 1")
	}
	if c.Query.DefaultLimit > c.Query.MaxLimit {
		return errors.New("config: query.default_limit cannot exceed query.max_limit")
	}
	if c.Query.MaxSortDocs < 1 {
		return errors.New("config: query.max_sort_docs must be >= 1")
	}
	if c.Query.Timeout <= 0 {
		return errors.New("config: query.timeout must be positive")
	}

	if c.Realtime.PollInterval <= 0 {
		return errors.New("config: realtime.poll_interval must be positive")
	}
	if c.Realtime.BatchLimit < 1 || c.Realtime.BatchLimit > 1000 {
		return errors.New("config: realtime.batch_limit must be between 1 and 1000")
	}
	if c.Realtime.Heartbeat <= 0 {
		return errors.New("config: realtime.heartbeat must be positive")
	}
	if c.Realtime.Buffer < 1 {
		return errors.New("config: realtime.buffer must be >= 1")
	}
	if c.Realtime.Ring < 1 {
		return errors.New("config: realtime.ring must be >= 1")
	}
	if c.Realtime.CleanupInterval <= 0 {
		return errors.New("config: realtime.cleanup_interval must be positive")
	}
	if c.Realtime.RetentionDays < 1 {
		return errors.New("config: realtime.retention_days must be >= 1")
	}
	if c.Realtime.RetentionRows < 1 {
		return errors.New("config: realtime.retention_rows must be >= 1")
	}

	switch c.Observability.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: invalid observability.log_level %q", c.Observability.LogLevel)
	}
	return nil
}
