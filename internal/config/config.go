// Package config owns the strict process environment schema.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Mode selects development or production behavior.
type Mode string

const (
	// ModeDevelopment permits creating an explicitly requested data directory.
	ModeDevelopment Mode = "development"
	// ModeProduction never creates a data directory implicitly.
	ModeProduction Mode = "production"
)

// Config is the fully validated process configuration.
type Config struct {
	Mode               Mode
	DataDir            string
	Listen             string
	PublicURL          string
	LogLevel           slog.Level
	StorageBudgetBytes int64
	// TrustedProxies are the exact peer IPs/CIDRs whose
	// X-Forwarded-For header may be honored for admission
	// identity. Empty trusts no proxy beyond a loopback peer.
	TrustedProxies []netip.Prefix
}

// DefaultStorageBudgetBytes bounds total retained save payload bytes
// when PORTEMON_STORAGE_BUDGET_BYTES is not supplied. It is sized
// for the small shared host: operators must set the budget from
// measured filesystem capacity including snapshots and restore
// headroom (see docs/deployment.md).
const DefaultStorageBudgetBytes int64 = 512 << 20

var knownKeys = map[string]bool{
	"PORTEMON_MODE":                 true,
	"PORTEMON_DATA_DIR":             true,
	"PORTEMON_LISTEN":               true,
	"PORTEMON_PUBLIC_URL":           true,
	"PORTEMON_LOG_LEVEL":            true,
	"PORTEMON_STORAGE_BUDGET_BYTES": true,
	"PORTEMON_TRUSTED_PROXIES":      true,
}

// Load reads and validates the environment exactly once. Unknown
// PORTEMON_* names and malformed values are errors; error messages name
// the offending key but never echo its value.
func Load() (Config, error) {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PORTEMON_") && !knownKeys[key] {
			return Config{}, fmt.Errorf("config: unknown environment variable %s", key)
		}
	}

	mode, err := parseMode()
	if err != nil {
		return Config{}, err
	}

	dataDir, err := parseDataDir()
	if err != nil {
		return Config{}, err
	}

	listen := envOr("PORTEMON_LISTEN", "127.0.0.1:8080")
	if err := validateListen(listen); err != nil {
		return Config{}, err
	}

	publicURL := os.Getenv("PORTEMON_PUBLIC_URL")
	if publicURL != "" {
		normalized, err := validatePublicURL(publicURL)
		if err != nil {
			return Config{}, err
		}
		publicURL = normalized
	}

	level, err := parseLogLevel()
	if err != nil {
		return Config{}, err
	}

	budget, err := parseStorageBudget()
	if err != nil {
		return Config{}, err
	}

	trustedProxies, err := parseTrustedProxies(os.Getenv("PORTEMON_TRUSTED_PROXIES"))
	if err != nil {
		return Config{}, err
	}

	return Config{
		Mode:               mode,
		DataDir:            dataDir,
		Listen:             listen,
		PublicURL:          publicURL,
		LogLevel:           level,
		StorageBudgetBytes: budget,
		TrustedProxies:     trustedProxies,
	}, nil
}

func envOr(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok && value != "" {
		return value
	}
	return fallback
}

func parseMode() (Mode, error) {
	modeValue, ok := os.LookupEnv("PORTEMON_MODE")
	if !ok || modeValue == "" {
		return "", fmt.Errorf("config: PORTEMON_MODE is required")
	}
	mode := Mode(modeValue)
	switch mode {
	case ModeDevelopment, ModeProduction:
	default:
		return "", fmt.Errorf("config: PORTEMON_MODE must be development or production")
	}
	return mode, nil
}

func parseDataDir() (string, error) {
	dataDir, ok := os.LookupEnv("PORTEMON_DATA_DIR")
	if !ok || dataDir == "" {
		return "", fmt.Errorf("config: PORTEMON_DATA_DIR is required")
	}
	if !filepath.IsAbs(dataDir) {
		return "", fmt.Errorf("config: PORTEMON_DATA_DIR must be an absolute path")
	}
	return filepath.Clean(dataDir), nil
}

func parseLogLevel() (slog.Level, error) {
	levelValue := strings.ToLower(envOr("PORTEMON_LOG_LEVEL", "info"))
	var level slog.Level
	switch levelValue {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		return slog.Level(0), fmt.Errorf("config: PORTEMON_LOG_LEVEL must be debug, info, warn, or error")
	}
	return level, nil
}

func parseStorageBudget() (int64, error) {
	budgetValue := envOr("PORTEMON_STORAGE_BUDGET_BYTES", strconv.FormatInt(DefaultStorageBudgetBytes, 10))
	budget, err := strconv.ParseInt(budgetValue, 10, 64)
	if err != nil || budget <= 0 {
		return 0, fmt.Errorf("config: PORTEMON_STORAGE_BUDGET_BYTES must be a positive decimal integer")
	}
	return budget, nil
}

func validateListen(listen string) error {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("config: PORTEMON_LISTEN must be host:port")
	}
	// Any explicit IP bind is accepted: loopback for direct local
	// development, or a container bind such as 0.0.0.0:8080 behind
	// an infra-owned proxy on a private network. Hostnames are
	// rejected so the bind never depends on name resolution.
	if _, err := netip.ParseAddr(host); err != nil {
		return fmt.Errorf("config: PORTEMON_LISTEN host must be an IP address")
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 0 || portNum > 65535 {
		return fmt.Errorf("config: PORTEMON_LISTEN port must be numeric")
	}
	return nil
}

// parseTrustedProxies parses the comma-separated PORTEMON_TRUSTED_PROXIES
// list: bare IPs become host prefixes and CIDRs must be masked.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	proxies := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, fmt.Errorf("config: PORTEMON_TRUSTED_PROXIES entries must be IP addresses or CIDRs")
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			bits := addr.BitLen()
			proxies = append(proxies, netip.PrefixFrom(addr, bits))
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil || prefix != prefix.Masked() {
			return nil, fmt.Errorf("config: PORTEMON_TRUSTED_PROXIES entries must be IP addresses or CIDRs")
		}
		proxies = append(proxies, prefix)
	}
	return proxies, nil
}

func validatePublicURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("config: PORTEMON_PUBLIC_URL is malformed")
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("config: PORTEMON_PUBLIC_URL must use https")
	}
	if u.User != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("config: PORTEMON_PUBLIC_URL must be an origin without credentials, query, or fragment")
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("config: PORTEMON_PUBLIC_URL must not contain a path")
	}
	u.Path = ""
	u.RawPath = ""
	return u.String(), nil
}
