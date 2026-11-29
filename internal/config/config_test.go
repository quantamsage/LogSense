package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg != Default() {
		t.Fatalf("got %+v, want defaults", cfg)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(lookupFrom(map[string]string{
		"LOGSENSE_ADDR":             ":9999",
		"LOGSENSE_DATABASE_PATH":    "/tmp/x.db",
		"LOGSENSE_SESSION_TTL":      "30m",
		"LOGSENSE_COOKIE_SECURE":    "true",
		"LOGSENSE_LOG_LEVEL":        "debug",
		"LOGSENSE_SHUTDOWN_TIMEOUT": "3s",
		"LOGSENSE_MAX_UPLOAD_MB":    "7",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.Addr, want.DatabasePath, want.SessionTTL, want.CookieSecure = ":9999", "/tmp/x.db", 30*time.Minute, true
	want.LogLevel, want.ShutdownTimeout, want.MaxUploadBytes = slog.LevelDebug, 3*time.Second, 7<<20
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	_, err := Load(lookupFrom(map[string]string{
		"LOGSENSE_SESSION_TTL":      "forever",
		"LOGSENSE_COOKIE_SECURE":    "maybe",
		"LOGSENSE_LOG_LEVEL":        "loud",
		"LOGSENSE_SHUTDOWN_TIMEOUT": "-1s",
		"LOGSENSE_MAX_UPLOAD_MB":    "0",
	}))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, name := range []string{"SESSION_TTL", "COOKIE_SECURE", "LOG_LEVEL", "SHUTDOWN_TIMEOUT", "MAX_UPLOAD_MB"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error %q does not mention %s", err, name)
		}
	}
}

func TestSessionTTLMinimum(t *testing.T) {
	if _, err := Load(lookupFrom(map[string]string{"LOGSENSE_SESSION_TTL": "5s"})); err == nil {
		t.Fatal("expected an error for a TTL below one minute")
	}
}

func TestLoadDotEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\n\nLOGSENSE_TEST_A=one\nexport LOGSENSE_TEST_B=\"two words\"\nLOGSENSE_TEST_C=from-file\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGSENSE_TEST_C", "from-env") // real environment wins
	t.Setenv("LOGSENSE_TEST_A", "")
	os.Unsetenv("LOGSENSE_TEST_A")
	t.Cleanup(func() { os.Unsetenv("LOGSENSE_TEST_A"); os.Unsetenv("LOGSENSE_TEST_B") })

	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"LOGSENSE_TEST_A": "one", "LOGSENSE_TEST_B": "two words", "LOGSENSE_TEST_C": "from-env"} {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestLoadDotEnvMissingFileIsFine(t *testing.T) {
	if err := LoadDotEnv(filepath.Join(t.TempDir(), "nope.env")); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDotEnvRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(path, []byte("NOT A PAIR\n"), 0o600)
	if err := LoadDotEnv(path); err == nil {
		t.Fatal("expected a parse error")
	}
}

func TestAIDefaults(t *testing.T) {
	cfg, err := Load(lookupFrom(nil))
	if err != nil {
		t.Fatal(err)
	}
	ai := cfg.AI
	if ai.Provider != ProviderAnthropic || ai.Model != "claude-opus-5-5" || ai.MaxToolCalls != 8 ||
		ai.MaxTokens != 16000 || ai.Effort != "high" || ai.Timeout != 5*time.Minute || ai.APIKey != "" {
		t.Fatalf("AI defaults: %+v", ai)
	}
	if ai.Enabled() {
		t.Error("AI enabled without an API key")
	}
}

func TestAIOverrides(t *testing.T) {
	cfg, err := Load(lookupFrom(map[string]string{
		"LOGSENSE_ANTHROPIC_API_KEY": " sk-ant-test-123 ",
		"LOGSENSE_AI_MODEL":          "claude-sonnet-5-5",
		"LOGSENSE_AI_MAX_TOOL_CALLS": "12",
		"LOGSENSE_AI_MAX_TOKENS":     "8000",
		"LOGSENSE_AI_EFFORT":         "Medium",
		"LOGSENSE_AI_TIMEOUT":        "90s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := AIConfig{Provider: ProviderAnthropic, APIKey: "sk-ant-test-123", Model: "claude-sonnet-5-5",
		MaxToolCalls: 12, MaxTokens: 8000, Effort: "medium", Timeout: 90 * time.Second}
	if cfg.AI != want {
		t.Fatalf("got %+v, want %+v", cfg.AI, want)
	}
	if !cfg.AI.Enabled() {
		t.Error("AI not enabled with a key")
	}
	demo, err := Load(lookupFrom(map[string]string{"LOGSENSE_AI_PROVIDER": "demo"}))
	if err != nil || !demo.AI.Enabled() || demo.AI.Provider != ProviderDemo {
		t.Fatalf("demo provider: %+v %v", demo.AI, err)
	}
}

func TestAIRejectsInvalidValues(t *testing.T) {
	cases := map[string]string{
		"LOGSENSE_AI_PROVIDER":       "openai",
		"LOGSENSE_AI_MODEL":          "claude opus; rm -rf",
		"LOGSENSE_AI_MAX_TOOL_CALLS": "0",
		"LOGSENSE_AI_MAX_TOKENS":     "100",
		"LOGSENSE_AI_EFFORT":         "extreme",
		"LOGSENSE_AI_TIMEOUT":        "1s",
	}
	for key, value := range cases {
		if _, err := Load(lookupFrom(map[string]string{key: value})); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%q: error %v", key, value, err)
		}
	}
	for _, v := range []string{"26", "-3", "eight", "8.5"} {
		if _, err := Load(lookupFrom(map[string]string{"LOGSENSE_AI_MAX_TOOL_CALLS": v})); err == nil {
			t.Errorf("max tool calls %q accepted", v)
		}
	}
	for _, v := range []string{"31m", "forever", "-5m"} {
		if _, err := Load(lookupFrom(map[string]string{"LOGSENSE_AI_TIMEOUT": v})); err == nil {
			t.Errorf("timeout %q accepted", v)
		}
	}
}

func TestAPIKeyNeverPrinted(t *testing.T) {
	const key = "sk-ant-super-secret-value"
	_, err := Load(lookupFrom(map[string]string{"LOGSENSE_ANTHROPIC_API_KEY": key + " with space"}))
	if err == nil || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("invalid key error leaks the value or is missing: %v", err)
	}
	cfg, err := Load(lookupFrom(map[string]string{"LOGSENSE_ANTHROPIC_API_KEY": key}))
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	logger.Info("config", "cfg", cfg, "key", cfg.AI.APIKey)
	json := slog.New(slog.NewJSONHandler(&buf, nil))
	json.Info("config", "cfg", cfg)
	for _, s := range []string{fmt.Sprint(cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg), fmt.Sprintf("%v", cfg.AI.APIKey), buf.String()} {
		if strings.Contains(s, "super-secret") {
			t.Fatalf("API key printed: %s", s)
		}
	}
	if string(cfg.AI.APIKey) != key {
		t.Fatal("explicit conversion must return the key")
	}
}
