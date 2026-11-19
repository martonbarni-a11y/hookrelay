package config

import (
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Addr != ":8080" || cfg.Workers != 8 || cfg.MaxAttempts != 10 {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.RetryBase != 5*time.Second || cfg.RetryMax != time.Hour {
		t.Errorf("unexpected retry defaults: base=%v max=%v", cfg.RetryBase, cfg.RetryMax)
	}
	if cfg.DatabaseURL != "" {
		t.Errorf("DatabaseURL = %q, want empty", cfg.DatabaseURL)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(envFrom(map[string]string{
		"HOOKRELAY_ADDR":         ":9999",
		"HOOKRELAY_WORKERS":      "3",
		"HOOKRELAY_RETRY_BASE":   "250ms",
		"HOOKRELAY_LOG_FORMAT":   "text",
		"HOOKRELAY_DATABASE_URL": "postgres://localhost/hookrelay",
	}))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Addr != ":9999" || cfg.Workers != 3 || cfg.RetryBase != 250*time.Millisecond || cfg.LogFormat != "text" {
		t.Errorf("overrides not applied: %+v", cfg)
	}
}

func TestLoadReportsEveryInvalidValue(t *testing.T) {
	_, err := Load(envFrom(map[string]string{
		"HOOKRELAY_WORKERS":      "zero",
		"HOOKRELAY_MAX_ATTEMPTS": "0",
		"HOOKRELAY_RETRY_BASE":   "soon",
		"HOOKRELAY_LOG_FORMAT":   "xml",
	}))
	if err == nil {
		t.Fatal("Load() succeeded, want error")
	}
	for _, key := range []string{"HOOKRELAY_WORKERS", "HOOKRELAY_MAX_ATTEMPTS", "HOOKRELAY_RETRY_BASE", "HOOKRELAY_LOG_FORMAT"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
}
