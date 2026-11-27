package config

import (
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
	want := Config{":9999", "/tmp/x.db", 30 * time.Minute, true, slog.LevelDebug, 3 * time.Second, 7 << 20}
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
