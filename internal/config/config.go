// Package config reads hookrelay's settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Config holds every runtime setting.
type Config struct {
	Addr string
	// DatabaseURL is a PostgreSQL connection string. Empty means use the
	// in-memory store.
	DatabaseURL string
	// APIKey authenticates API requests. Empty means generate one at
	// startup (development only).
	APIKey         string
	Workers        int
	MaxAttempts    int
	RetryBase      time.Duration
	RetryMax       time.Duration
	PollInterval   time.Duration
	RequestTimeout time.Duration
	LogFormat      string
}

// Load builds a Config from getenv (normally os.Getenv). It reports every
// invalid variable at once instead of stopping at the first.
func Load(getenv func(string) string) (Config, error) {
	var errs []error
	str := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	integer := func(key string, def, minimum int) int {
		v := getenv(key)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < minimum {
			errs = append(errs, fmt.Errorf("%s must be an integer >= %d, got %q", key, minimum, v))
			return def
		}
		return n
	}
	duration := func(key string, def time.Duration) time.Duration {
		v := getenv(key)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive duration like 5s or 1m, got %q", key, v))
			return def
		}
		return d
	}

	cfg := Config{
		Addr:           str("HOOKRELAY_ADDR", ":8080"),
		DatabaseURL:    getenv("HOOKRELAY_DATABASE_URL"),
		APIKey:         getenv("HOOKRELAY_API_KEY"),
		Workers:        integer("HOOKRELAY_WORKERS", 8, 1),
		MaxAttempts:    integer("HOOKRELAY_MAX_ATTEMPTS", 10, 1),
		RetryBase:      duration("HOOKRELAY_RETRY_BASE", 5*time.Second),
		RetryMax:       duration("HOOKRELAY_RETRY_MAX", time.Hour),
		PollInterval:   duration("HOOKRELAY_POLL_INTERVAL", time.Second),
		RequestTimeout: duration("HOOKRELAY_REQUEST_TIMEOUT", 10*time.Second),
		LogFormat:      str("HOOKRELAY_LOG_FORMAT", "json"),
	}

	if cfg.LogFormat != "json" && cfg.LogFormat != "text" {
		errs = append(errs, fmt.Errorf("HOOKRELAY_LOG_FORMAT must be json or text, got %q", cfg.LogFormat))
	}
	if cfg.RetryMax < cfg.RetryBase {
		errs = append(errs, errors.New("HOOKRELAY_RETRY_MAX must not be less than HOOKRELAY_RETRY_BASE"))
	}
	return cfg, errors.Join(errs...)
}
