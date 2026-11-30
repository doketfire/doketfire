package realtimev1

import "time"

// Config holds the v1 realtime limits. It mirrors config.RealtimeConfig
// without making the runtime package depend on the YAML loader.
type Config struct {
	PollInterval    time.Duration
	BatchLimit      int
	Heartbeat       time.Duration
	Buffer          int
	Ring            int
	CleanupInterval time.Duration
	RetentionDays   int
	RetentionRows   int
}

// DefaultConfig returns safe bounds for the outbox poller and SSE clients.
func DefaultConfig() Config {
	return Config{
		PollInterval:    DefaultPollInterval,
		BatchLimit:      DefaultBatchLimit,
		Heartbeat:       15 * time.Second,
		Buffer:          256,
		Ring:            1024,
		CleanupInterval: time.Hour,
		RetentionDays:   7,
		RetentionRows:   10000,
	}
}

func (c Config) normalized() Config {
	d := DefaultConfig()
	if c.PollInterval <= 0 {
		c.PollInterval = d.PollInterval
	}
	if c.BatchLimit <= 0 {
		c.BatchLimit = d.BatchLimit
	}
	if c.Heartbeat <= 0 {
		c.Heartbeat = d.Heartbeat
	}
	if c.Buffer <= 0 {
		c.Buffer = d.Buffer
	}
	if c.Ring <= 0 {
		c.Ring = d.Ring
	}
	if c.CleanupInterval <= 0 {
		c.CleanupInterval = d.CleanupInterval
	}
	if c.RetentionDays <= 0 {
		c.RetentionDays = d.RetentionDays
	}
	if c.RetentionRows <= 0 {
		c.RetentionRows = d.RetentionRows
	}
	if c.BatchLimit > 1000 {
		c.BatchLimit = 1000
	}
	return c
}
