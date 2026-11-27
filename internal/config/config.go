// Package config loads LogSense settings from environment variables, with an
// optional .env file for local development.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings. It is built once at startup and passed
// explicitly to the components that need it (no global state).
type Config struct {
	Addr            string
	DatabasePath    string
	SessionTTL      time.Duration
	CookieSecure    bool
	LogLevel        slog.Level
	ShutdownTimeout time.Duration
	// MaxUploadBytes caps the size of one uploaded log file.
	MaxUploadBytes int64
}

// Default returns the configuration used when no variables are set.
func Default() Config {
	return Config{
		Addr:            "127.0.0.1:8080",
		DatabasePath:    "data/logsense.db",
		SessionTTL:      12 * time.Hour,
		CookieSecure:    false,
		LogLevel:        slog.LevelInfo,
		ShutdownTimeout: 10 * time.Second,
		MaxUploadBytes:  50 << 20,
	}
}

// Load reads configuration from the environment. lookup is normally
// os.LookupEnv; tests pass their own function.
func Load(lookup func(string) (string, bool)) (Config, error) {
	cfg := Default()
	var errs []error

	if v, ok := lookup("LOGSENSE_ADDR"); ok && v != "" {
		cfg.Addr = v
	}
	if v, ok := lookup("LOGSENSE_DATABASE_PATH"); ok && v != "" {
		cfg.DatabasePath = v
	}
	if v, ok := lookup("LOGSENSE_SESSION_TTL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("LOGSENSE_SESSION_TTL: %w", err))
		case d < time.Minute:
			errs = append(errs, errors.New("LOGSENSE_SESSION_TTL must be at least 1m"))
		default:
			cfg.SessionTTL = d
		}
	}
	if v, ok := lookup("LOGSENSE_COOKIE_SECURE"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("LOGSENSE_COOKIE_SECURE: %w", err))
		} else {
			cfg.CookieSecure = b
		}
	}
	if v, ok := lookup("LOGSENSE_LOG_LEVEL"); ok && v != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(v)); err != nil {
			errs = append(errs, fmt.Errorf("LOGSENSE_LOG_LEVEL: %w", err))
		}
	}
	if v, ok := lookup("LOGSENSE_SHUTDOWN_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("LOGSENSE_SHUTDOWN_TIMEOUT: invalid duration %q", v))
		} else {
			cfg.ShutdownTimeout = d
		}
	}

	if v, ok := lookup("LOGSENSE_MAX_UPLOAD_MB"); ok && v != "" {
		mb, err := strconv.Atoi(v)
		if err != nil || mb < 1 || mb > 1024 {
			errs = append(errs, fmt.Errorf("LOGSENSE_MAX_UPLOAD_MB: must be a whole number between 1 and 1024, got %q", v))
		} else {
			cfg.MaxUploadBytes = int64(mb) << 20
		}
	}

	return cfg, errors.Join(errs...)
}

// LoadDotEnv sets variables from a .env file that are not already present in
// the environment. A missing file is not an error.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	pairs, err := parseDotEnv(f)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for key, value := range pairs {
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseDotEnv understands KEY=VALUE lines, blank lines, # comments and
// optionally quoted values.
func parseDotEnv(f *os.File) (map[string]string, error) {
	pairs := map[string]string{}
	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, found := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !found || key == "" {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		pairs[key] = value
	}
	return pairs, scanner.Err()
}
