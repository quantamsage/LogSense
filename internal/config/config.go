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
	// AI configures the investigation assistant.
	AI AIConfig
}

// Secret holds a credential. Its String, GoString and LogValue methods never
// reveal the value, so printing or logging a Config cannot leak it; code that
// needs the value converts explicitly with string(s).
type Secret string

func (s Secret) String() string {
	if s == "" {
		return ""
	}
	return "[redacted]"
}

// GoString keeps %#v from printing the value.
func (s Secret) GoString() string { return `config.Secret("` + s.String() + `")` }

// LogValue keeps slog from printing the value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// MarshalText keeps encoders (JSON, text) from printing the value.
func (s Secret) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// AI providers.
const (
	ProviderAnthropic = "anthropic"
	// ProviderDemo is a development-only scripted provider that calls the real
	// tools but writes its answer from a template, without any LLM. It exists
	// so the investigation flow can be exercised end to end without an API key.
	ProviderDemo = "demo"
)

// Effort levels accepted by LOGSENSE_AI_EFFORT.
var aiEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// Bounds for the AI settings.
const (
	MinAIToolCalls = 1
	MaxAIToolCalls = 25
	MinAITokens    = 1024
	MaxAITokens    = 64000
	MinAITimeout   = 10 * time.Second
	MaxAITimeout   = 30 * time.Minute
)

// AIConfig configures the LLM used for investigations.
type AIConfig struct {
	Provider string // ProviderAnthropic (default) or ProviderDemo
	APIKey   Secret
	Model    string
	// MaxToolCalls bounds the tool executions of one investigation.
	MaxToolCalls int
	// MaxTokens is the output token limit of each model response.
	MaxTokens int
	// Effort is the Messages API output_config.effort level.
	Effort string
	// Timeout bounds one whole investigation, all model calls and tools included.
	Timeout time.Duration
}

// Enabled reports whether investigations can run.
func (c AIConfig) Enabled() bool {
	return c.Provider == ProviderDemo || (c.Provider == ProviderAnthropic && c.APIKey != "")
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
		AI: AIConfig{
			Provider:     ProviderAnthropic,
			Model:        "claude-opus-5-5",
			MaxToolCalls: 8,
			MaxTokens:    16000,
			Effort:       "high",
			Timeout:      5 * time.Minute,
		},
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

	errs = append(errs, loadAI(lookup, &cfg.AI)...)
	return cfg, errors.Join(errs...)
}

func loadAI(lookup func(string) (string, bool), ai *AIConfig) []error {
	var errs []error
	if v, ok := lookup("LOGSENSE_AI_PROVIDER"); ok && v != "" {
		switch v = strings.ToLower(strings.TrimSpace(v)); v {
		case ProviderAnthropic, ProviderDemo:
			ai.Provider = v
		default:
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_PROVIDER: must be %q or %q, got %q", ProviderAnthropic, ProviderDemo, v))
		}
	}
	if v, ok := lookup("LOGSENSE_ANTHROPIC_API_KEY"); ok {
		v = strings.TrimSpace(v)
		// Never echo the value in an error message.
		if strings.ContainsAny(v, " \t\r\n") || len(v) > 512 {
			errs = append(errs, errors.New("LOGSENSE_ANTHROPIC_API_KEY: contains whitespace or is too long"))
		} else {
			ai.APIKey = Secret(v)
		}
	}
	if v, ok := lookup("LOGSENSE_AI_MODEL"); ok && v != "" {
		v = strings.TrimSpace(v)
		if !validModelID(v) {
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_MODEL: %q is not a valid model ID", v))
		} else {
			ai.Model = v
		}
	}
	if v, ok := lookup("LOGSENSE_AI_MAX_TOOL_CALLS"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < MinAIToolCalls || n > MaxAIToolCalls {
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_MAX_TOOL_CALLS: must be a whole number between %d and %d, got %q", MinAIToolCalls, MaxAIToolCalls, v))
		} else {
			ai.MaxToolCalls = n
		}
	}
	if v, ok := lookup("LOGSENSE_AI_MAX_TOKENS"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < MinAITokens || n > MaxAITokens {
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_MAX_TOKENS: must be a whole number between %d and %d, got %q", MinAITokens, MaxAITokens, v))
		} else {
			ai.MaxTokens = n
		}
	}
	if v, ok := lookup("LOGSENSE_AI_EFFORT"); ok && v != "" {
		v = strings.ToLower(strings.TrimSpace(v))
		valid := false
		for _, e := range aiEfforts {
			valid = valid || e == v
		}
		if !valid {
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_EFFORT: must be one of %s, got %q", strings.Join(aiEfforts, ", "), v))
		} else {
			ai.Effort = v
		}
	}
	if v, ok := lookup("LOGSENSE_AI_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < MinAITimeout || d > MaxAITimeout {
			errs = append(errs, fmt.Errorf("LOGSENSE_AI_TIMEOUT: must be a duration between %s and %s, got %q", MinAITimeout, MaxAITimeout, v))
		} else {
			ai.Timeout = d
		}
	}
	return errs
}

// validModelID accepts the characters model IDs use (letters, digits, '-',
// '.', '_', ':', '@', '/'), so a typo cannot inject anything into requests.
func validModelID(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._:@/", r)
		if !ok {
			return false
		}
	}
	return true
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
