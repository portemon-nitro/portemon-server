package config_test

import (
	"log/slog"
	"net/netip"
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
	"PORTEMON_TRUSTED_PROXIES",
	"PORTEMON_STORAGE_BUDGET_BYTES",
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

func TestLoadContainerListenAndTrustedProxies(t *testing.T) {
	baseEnv(t)
	t.Setenv("PORTEMON_LISTEN", "0.0.0.0:8080")
	t.Setenv("PORTEMON_TRUSTED_PROXIES", "172.18.0.2, 10.0.0.0/24,fd00::/64")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Listen != "0.0.0.0:8080" {
		t.Errorf("Listen = %q", cfg.Listen)
	}
	if len(cfg.TrustedProxies) != 3 {
		t.Fatalf("TrustedProxies = %v, want 3 entries", cfg.TrustedProxies)
	}
	if got := cfg.TrustedProxies[0].Addr().String(); got != "172.18.0.2" || cfg.TrustedProxies[0].Bits() != 32 {
		t.Errorf("first proxy = %v bits %d, want 172.18.0.2/32", cfg.TrustedProxies[0].Addr(), cfg.TrustedProxies[0].Bits())
	}
	if got := cfg.TrustedProxies[1].Addr().String(); got != "10.0.0.0" || cfg.TrustedProxies[1].Bits() != 24 {
		t.Errorf("second proxy = %v bits %d, want 10.0.0.0/24", cfg.TrustedProxies[1].Addr(), cfg.TrustedProxies[1].Bits())
	}
	if !cfg.TrustedProxies[2].Contains(netip.MustParseAddr("fd00::1")) || cfg.TrustedProxies[2].Contains(netip.MustParseAddr("fd00:0:1::1")) {
		t.Errorf("third proxy %v should contain fd00::1 only", cfg.TrustedProxies[2])
	}
}

func TestLoadRejectsBadTrustedProxies(t *testing.T) {
	for _, value := range []string{"proxy.example", "10.0.0.0/33", "10.0.0.1/24", "10.0.0.1,,10.0.0.2", "/24", "10.0.0.1/"} {
		t.Run(value, func(t *testing.T) {
			baseEnv(t)
			t.Setenv("PORTEMON_TRUSTED_PROXIES", value)
			if _, err := config.Load(); err == nil {
				t.Errorf("Load with PORTEMON_TRUSTED_PROXIES=%q succeeded, want error", value)
			}
		})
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
