package config_test

import (
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/portemon-nitro/portemon-server/internal/config"
)

var envKeys = []string{
	"PORTEMON_MODE",
	"PORTEMON_DATA_DIR",
	"PORTEMON_LISTEN",
	"PORTEMON_PUBLIC_URL",
	"PORTEMON_LOG_LEVEL",
}

// unsetPortemon clears every PORTEMON_* variable for the duration of a test.
func unsetPortemon(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if len(key) >= 9 && key[:9] == "PORTEMON_" {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatalf("unset %s: %v", key, err)
			}
		}
	}
	for _, key := range envKeys {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
}

func baseEnv(t *testing.T) {
	t.Helper()
	unsetPortemon(t)
	t.Setenv("PORTEMON_MODE", "development")
	t.Setenv("PORTEMON_DATA_DIR", t.TempDir())
}

func TestLoadDefaults(t *testing.T) {
	baseEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Mode != config.ModeDevelopment {
		t.Errorf("Mode = %q", cfg.Mode)
	}
	if cfg.Listen != "127.0.0.1:8080" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if cfg.PublicURL != "" {
		t.Errorf("PublicURL = %q, want empty", cfg.PublicURL)
	}
	if cfg.LogLevel != slog.LevelInfo {
		t.Errorf("LogLevel = %v, want info", cfg.LogLevel)
	}
}

func TestLoadValidVariants(t *testing.T) {
	baseEnv(t)
	t.Setenv("PORTEMON_MODE", "production")
	t.Setenv("PORTEMON_LISTEN", "[::1]:9090")
	t.Setenv("PORTEMON_PUBLIC_URL", "https://example.com/")
	t.Setenv("PORTEMON_LOG_LEVEL", "WARN")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Mode != config.ModeProduction || cfg.Listen != "[::1]:9090" {
		t.Errorf("unexpected cfg: %+v", cfg)
	}
	if cfg.PublicURL != "https://example.com" {
		t.Errorf("PublicURL = %q", cfg.PublicURL)
	}
	if cfg.LogLevel != slog.LevelWarn {
		t.Errorf("LogLevel = %v, want warn", cfg.LogLevel)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := []struct {
		name string
		set  map[string]string
	}{
		{"missing mode", map[string]string{"PORTEMON_MODE": ""}},
		{"missing data dir", map[string]string{"PORTEMON_DATA_DIR": ""}},
		{"relative data dir", map[string]string{"PORTEMON_DATA_DIR": "relative/path"}},
		{"bad mode", map[string]string{"PORTEMON_MODE": "staging"}},
		{"unknown key", map[string]string{"PORTEMON_SURPRISE": "1"}},
		{"non-loopback listen", map[string]string{"PORTEMON_LISTEN": "0.0.0.0:8080"}},
		{"hostname listen", map[string]string{"PORTEMON_LISTEN": "localhost:8080"}},
		{"service port", map[string]string{"PORTEMON_LISTEN": "127.0.0.1:http"}},
		{"missing port", map[string]string{"PORTEMON_LISTEN": "127.0.0.1"}},
		{"http public url", map[string]string{"PORTEMON_PUBLIC_URL": "http://example.com"}},
		{"public url path", map[string]string{"PORTEMON_PUBLIC_URL": "https://example.com/app"}},
		{"public url query", map[string]string{"PORTEMON_PUBLIC_URL": "https://example.com/?x=1"}},
		{"public url fragment", map[string]string{"PORTEMON_PUBLIC_URL": "https://example.com/#x"}},
		{"public url credentials", map[string]string{"PORTEMON_PUBLIC_URL": "https://user@example.com"}},
		{"bad log level", map[string]string{"PORTEMON_LOG_LEVEL": "verbose"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseEnv(t)
			for k, v := range tc.set {
				if v == "" {
					if err := os.Unsetenv(k); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv(k, v)
				}
			}
			if _, err := config.Load(); err == nil {
				t.Fatalf("Load succeeded with %v, want error", tc.set)
			}
		})
	}
}
