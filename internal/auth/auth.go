// Package auth implements user registration, password verification and
// server-side login sessions.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"logsense/internal/database"
)

const (
	MinPasswordLength = 8
	// bcrypt only uses the first 72 bytes; longer passwords are rejected rather
	// than silently truncated.
	MaxPasswordBytes = 72
	maxEmailLength   = 254
	bcryptCost       = 12
	tokenBytes       = 32
)

var (
	ErrInvalidEmail       = errors.New("enter a valid email address")
	ErrPasswordTooShort   = fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	ErrPasswordTooLong    = fmt.Errorf("password must be at most %d bytes", MaxPasswordBytes)
	ErrEmailTaken         = errors.New("an account with this email already exists")
	ErrInvalidCredentials = errors.New("invalid email or password")
	ErrNoSession          = errors.New("no valid session")
)

// User is a registered account.
type User struct {
	ID        int64
	Email     string
	CreatedAt time.Time
}

// Service handles accounts and sessions. It is safe for concurrent use.
type Service struct {
	db         *sql.DB
	sessionTTL time.Duration
	now        func() time.Time
	dummyHash  []byte
}

// NewService creates an auth service backed by db.
func NewService(db *sql.DB, sessionTTL time.Duration) (*Service, error) {
	// Compared against when an email is unknown, so login takes similar time
	// whether or not the account exists.
	dummy, err := bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcryptCost)
	if err != nil {
		return nil, err
	}
	return &Service{db: db, sessionTTL: sessionTTL, now: time.Now, dummyHash: dummy}, nil
}

// NormalizeEmail trims and lower-cases an email address and validates it.
func NormalizeEmail(raw string) (string, error) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > maxEmailLength {
		return "", ErrInvalidEmail
	}
	addr, err := mail.ParseAddress(email)
	// Reject display-name forms such as "Bob <bob@x.io>"; require a bare address.
	if err != nil || addr.Address != email || !strings.Contains(email[strings.LastIndex(email, "@")+1:], ".") {
		return "", ErrInvalidEmail
	}
	return email, nil
}

// ValidatePassword checks the password policy.
func ValidatePassword(password string) error {
	if len([]rune(password)) < MinPasswordLength {
		return ErrPasswordTooShort
	}
	if len(password) > MaxPasswordBytes {
		return ErrPasswordTooLong
	}
	return nil
}

// Register creates a new account.
func (s *Service) Register(ctx context.Context, rawEmail, password string) (User, error) {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return User{}, err
	}
	if err := ValidatePassword(password); err != nil {
		return User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return User{}, fmt.Errorf("hash password: %w", err)
	}

	now := s.now().UTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (email, password_hash, created_at) VALUES (?, ?, ?)`,
		email, string(hash), database.FormatTime(now))
	if err != nil {
		if isUniqueViolation(err) {
			return User{}, ErrEmailTaken
		}
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return User{}, err
	}
	return User{ID: id, Email: email, CreatedAt: now}, nil
}

// Authenticate verifies an email/password pair.
func (s *Service) Authenticate(ctx context.Context, rawEmail, password string) (User, error) {
	email, err := NormalizeEmail(rawEmail)
	if err != nil || len(password) > MaxPasswordBytes {
		_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return User{}, ErrInvalidCredentials
	}

	var (
		u         User
		hash      string
		createdAt string
	)
	err = s.db.QueryRowContext(ctx,
		`SELECT id, email, password_hash, created_at FROM users WHERE email = ?`, email,
	).Scan(&u.ID, &u.Email, &hash, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("load user: %w", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return User{}, ErrInvalidCredentials
	}
	u.CreatedAt, _ = database.ParseTime(createdAt)
	return u, nil
}

// CreateSession starts a new session for the user and returns the token to
// place in the session cookie. Only the token's hash is stored.
func (s *Service) CreateSession(ctx context.Context, userID int64) (token string, expires time.Time, err error) {
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	token = base64.RawURLEncoding.EncodeToString(raw)
	now := s.now().UTC()
	expires = now.Add(s.sessionTTL)
	hash := hashToken(token)

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		hash[:], userID, database.FormatTime(now), database.FormatTime(expires))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("insert session: %w", err)
	}
	return token, expires, nil
}

// UserForSession returns the user owning a valid, unexpired session.
func (s *Service) UserForSession(ctx context.Context, token string) (User, error) {
	if token == "" || len(token) > 128 {
		return User{}, ErrNoSession
	}
	hash := hashToken(token)
	var (
		u         User
		createdAt string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT u.id, u.email, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`,
		hash[:], database.FormatTime(s.now()),
	).Scan(&u.ID, &u.Email, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNoSession
	}
	if err != nil {
		return User{}, fmt.Errorf("load session: %w", err)
	}
	u.CreatedAt, _ = database.ParseTime(createdAt)
	return u, nil
}

// DeleteSession ends a session (logout). Unknown tokens are ignored.
func (s *Service) DeleteSession(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	hash := hashToken(token)
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash[:])
	return err
}

// DeleteExpiredSessions removes sessions past their expiry and returns how many.
func (s *Service) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, database.FormatTime(s.now()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func hashToken(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ErrUserNotFound is returned by FindByEmail for unknown accounts.
var ErrUserNotFound = errors.New("user not found")

// FindByEmail returns the account with the given email (used by admin tools
// such as the sample loader; not exposed over HTTP).
func (s *Service) FindByEmail(ctx context.Context, rawEmail string) (User, error) {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return User{}, err
	}
	var (
		u         User
		createdAt string
	)
	err = s.db.QueryRowContext(ctx, `SELECT id, email, created_at FROM users WHERE email = ?`, email).
		Scan(&u.ID, &u.Email, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUserNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt, _ = database.ParseTime(createdAt)
	return u, nil
}
