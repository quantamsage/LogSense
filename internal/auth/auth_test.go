package auth

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logsense/internal/database"
)

const goodPassword = "correct-horse-battery"

func newService(t *testing.T) (*Service, *sql.DB) {
	t.Helper()
	db, err := database.Open(context.Background(), filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc, err := NewService(db, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return svc, db
}

func TestNormalizeEmail(t *testing.T) {
	ok := map[string]string{
		"  Alice@Example.COM ":   "alice@example.com",
		"a.b+tag@sub.example.io": "a.b+tag@sub.example.io",
	}
	for in, want := range ok {
		if got, err := NormalizeEmail(in); err != nil || got != want {
			t.Errorf("NormalizeEmail(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "plain", "a@b", "Bob <bob@example.com>", "a@@b.com", strings.Repeat("a", 250) + "@x.io"} {
		if _, err := NormalizeEmail(bad); !errors.Is(err, ErrInvalidEmail) {
			t.Errorf("NormalizeEmail(%q) accepted", bad)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	if err := ValidatePassword("short"); !errors.Is(err, ErrPasswordTooShort) {
		t.Errorf("short: %v", err)
	}
	if err := ValidatePassword(strings.Repeat("x", 73)); !errors.Is(err, ErrPasswordTooLong) {
		t.Errorf("long: %v", err)
	}
	if err := ValidatePassword(goodPassword); err != nil {
		t.Errorf("good: %v", err)
	}
}

func TestRegisterStoresBcryptHash(t *testing.T) {
	svc, db := newService(t)
	u, err := svc.Register(context.Background(), "Alice@Example.com", goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	if u.Email != "alice@example.com" || u.ID == 0 {
		t.Fatalf("unexpected user %+v", u)
	}
	var hash string
	db.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, u.ID).Scan(&hash)
	if !strings.HasPrefix(hash, "$2a$12$") || strings.Contains(hash, goodPassword) {
		t.Fatalf("password not stored as bcrypt hash: %q", hash)
	}
}

func TestRegisterRejectsDuplicatesAndBadInput(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	if _, err := svc.Register(ctx, "alice@example.com", goodPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Register(ctx, "ALICE@example.com", goodPassword); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := svc.Register(ctx, "nope", goodPassword); !errors.Is(err, ErrInvalidEmail) {
		t.Fatalf("bad email: %v", err)
	}
	if _, err := svc.Register(ctx, "bob@example.com", "123"); !errors.Is(err, ErrPasswordTooShort) {
		t.Fatalf("short password: %v", err)
	}
}

func TestAuthenticate(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	registered, _ := svc.Register(ctx, "alice@example.com", goodPassword)

	u, err := svc.Authenticate(ctx, " ALICE@example.com", goodPassword)
	if err != nil || u.ID != registered.ID {
		t.Fatalf("valid login failed: %+v %v", u, err)
	}
	for _, tc := range []struct{ email, password string }{
		{"alice@example.com", "wrong-password"},
		{"nobody@example.com", goodPassword},
		{"not-an-email", goodPassword},
		{"alice@example.com", strings.Repeat("x", 100)},
	} {
		if _, err := svc.Authenticate(ctx, tc.email, tc.password); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("Authenticate(%q) = %v, want ErrInvalidCredentials", tc.email, err)
		}
	}
}

func TestSessionLifecycle(t *testing.T) {
	svc, db := newService(t)
	ctx := context.Background()
	u, _ := svc.Register(ctx, "alice@example.com", goodPassword)

	token, expires, err := svc.CreateSession(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 40 || time.Until(expires) <= 0 {
		t.Fatalf("token %q expires %v", token, expires)
	}

	// The raw token is never stored.
	var stored []byte
	db.QueryRow(`SELECT token_hash FROM sessions`).Scan(&stored)
	if strings.Contains(string(stored), token) || len(stored) != 32 {
		t.Fatal("session token stored in plaintext")
	}

	got, err := svc.UserForSession(ctx, token)
	if err != nil || got.ID != u.ID {
		t.Fatalf("UserForSession: %+v %v", got, err)
	}
	if _, err := svc.UserForSession(ctx, token+"x"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("tampered token accepted: %v", err)
	}
	if _, err := svc.UserForSession(ctx, ""); !errors.Is(err, ErrNoSession) {
		t.Fatal("empty token accepted")
	}

	if err := svc.DeleteSession(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UserForSession(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatal("session still valid after logout")
	}
}

func TestSessionsAreUnique(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	u, _ := svc.Register(ctx, "alice@example.com", goodPassword)
	a, _, _ := svc.CreateSession(ctx, u.ID)
	b, _, _ := svc.CreateSession(ctx, u.ID)
	if a == b {
		t.Fatal("two sessions share a token")
	}
}

func TestSessionExpiry(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	u, _ := svc.Register(ctx, "alice@example.com", goodPassword)
	token, _, _ := svc.CreateSession(ctx, u.ID)

	svc.now = func() time.Time { return time.Now().Add(2 * time.Hour) } // TTL is 1h
	if _, err := svc.UserForSession(ctx, token); !errors.Is(err, ErrNoSession) {
		t.Fatal("expired session accepted")
	}
	n, err := svc.DeleteExpiredSessions(ctx)
	if err != nil || n != 1 {
		t.Fatalf("DeleteExpiredSessions = %d, %v", n, err)
	}
}
