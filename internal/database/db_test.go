package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func openTemp(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nested", "test.db")
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func TestOpenCreatesSchema(t *testing.T) {
	db, _ := openTemp(t)
	for _, table := range []string{"users", "sessions", "schema_migrations", "log_uploads", "logs", "parse_errors"} {
		var name string
		err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil {
			t.Errorf("table %s missing: %v", table, err)
		}
	}
	all, _ := Migrations()
	v, err := CurrentVersion(context.Background(), db)
	if err != nil || v != all[len(all)-1].Version {
		t.Fatalf("version = %d, %v", v, err)
	}
}

func TestReopenIsIdempotentAndPersists(t *testing.T) {
	db, path := openTemp(t)
	if _, err := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('a@b.co', 'h', 'now')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db2, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var n int
	db2.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	if n != 1 {
		t.Fatalf("users = %d after reopen", n)
	}
	var applied int
	db2.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied)
	all, _ := Migrations()
	if applied != len(all) {
		t.Fatalf("schema_migrations has %d rows, want %d", applied, len(all))
	}
}

func TestPragmasApplied(t *testing.T) {
	db, _ := openTemp(t)
	var fk int
	var mode string
	db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
	db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if fk != 1 || mode != "wal" {
		t.Fatalf("foreign_keys=%d journal_mode=%s", fk, mode)
	}
}

func TestForeignKeyCascade(t *testing.T) {
	db, _ := openTemp(t)
	res, _ := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('a@b.co', 'h', 'now')`)
	uid, _ := res.LastInsertId()
	if _, err := db.Exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (zeroblob(32), ?, 'a', 'b')`, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (randomblob(32), 999, 'a', 'b')`); err == nil {
		t.Fatal("expected foreign key violation for unknown user")
	}
	db.Exec(`DELETE FROM users WHERE id = ?`, uid)
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n)
	if n != 0 {
		t.Fatalf("sessions not cascaded: %d", n)
	}
}

func TestEmailUniqueCaseInsensitive(t *testing.T) {
	db, _ := openTemp(t)
	db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('a@b.co', 'h', 'now')`)
	if _, err := db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES ('A@B.CO', 'h', 'now')`); err == nil {
		t.Fatal("expected unique violation")
	}
}

func TestFailedMigrationRollsBack(t *testing.T) {
	db, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), "x.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ms := []Migration{
		{Version: 1, Name: "ok", SQL: `CREATE TABLE a (id INTEGER);`},
		{Version: 2, Name: "broken", SQL: `CREATE TABLE b (id INTEGER); THIS IS NOT SQL;`},
	}
	err = apply(context.Background(), db, ms)
	if err == nil || !strings.Contains(err.Error(), "0002_broken") {
		t.Fatalf("expected failure naming the migration, got %v", err)
	}
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='b'`).Scan(&n)
	if n != 0 {
		t.Fatal("table from failed migration was left behind")
	}
	v, _ := CurrentVersion(context.Background(), db)
	if v != 1 {
		t.Fatalf("version = %d, want 1", v)
	}
}

func TestUnknownAppliedMigrationIsRejected(t *testing.T) {
	db, _ := openTemp(t)
	db.Exec(`INSERT INTO schema_migrations VALUES (9999, 'future', 'x')`)
	if err := Migrate(context.Background(), db); err == nil {
		t.Fatal("expected an error for a newer database")
	}
}

func TestLoadMigrationsValidatesNames(t *testing.T) {
	for name, files := range map[string]fstest.MapFS{
		"bad name":  {"m/abc.sql": {Data: []byte("")}},
		"duplicate": {"m/0001_a.sql": {Data: []byte("")}, "m/1_b.sql": {Data: []byte("")}},
	} {
		if _, err := loadMigrations(files, "m"); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	ms, err := loadMigrations(fstest.MapFS{
		"m/0002_second.sql": {Data: []byte("2")},
		"m/0001_first.sql":  {Data: []byte("1")},
		"m/README.txt":      {Data: []byte("ignored")},
	}, "m")
	if err != nil || len(ms) != 2 || ms[0].Name != "first" || ms[1].Version != 2 {
		t.Fatalf("got %+v, %v", ms, err)
	}
}

func TestTimeFormatSortsChronologically(t *testing.T) {
	a := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 3*3600))
	b := a.Add(time.Microsecond)
	if !(FormatTime(a) < FormatTime(b)) {
		t.Fatal("formatted times do not sort")
	}
	got, err := ParseTime(FormatTime(a))
	if err != nil || !got.Equal(a.Truncate(time.Microsecond)) {
		t.Fatalf("round trip: %v %v", got, err)
	}
}

func TestLogTablesConstraintsAndCascade(t *testing.T) {
	db, _ := openTemp(t)
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO users (id, email, password_hash, created_at) VALUES (1, 'a@b.co', 'h', 'now')`)
	mustExec(`INSERT INTO log_uploads (id, user_id, filename, format, uploaded_at) VALUES (1, 1, 'a.log', 'text', 'now')`)
	mustExec(`INSERT INTO logs (upload_id, user_id, line_number, level, message, raw_content, created_at) VALUES (1, 1, 1, 'ERROR', 'm', 'm', 'now')`)
	mustExec(`INSERT INTO parse_errors (upload_id, line_number, reason, raw_excerpt) VALUES (1, 2, 'bad', '{')`)

	for name, q := range map[string]string{
		"unknown level":     `INSERT INTO logs (upload_id, user_id, line_number, level, message, raw_content, created_at) VALUES (1, 1, 3, 'LOUD', 'm', 'm', 'now')`,
		"bad format":        `INSERT INTO log_uploads (user_id, filename, format, uploaded_at) VALUES (1, 'x', 'xml', 'now')`,
		"bad status":        `INSERT INTO log_uploads (user_id, filename, format, status, uploaded_at) VALUES (1, 'x', 'text', 'done', 'now')`,
		"inconsistent":      `INSERT INTO log_uploads (user_id, filename, format, total_records, successful_records, uploaded_at) VALUES (1, 'x', 'text', 5, 3, 'now')`,
		"empty filename":    `INSERT INTO log_uploads (user_id, filename, format, uploaded_at) VALUES (1, '', 'text', 'now')`,
		"zero line number":  `INSERT INTO parse_errors (upload_id, line_number, reason, raw_excerpt) VALUES (1, 0, 'r', 'x')`,
		"unknown upload id": `INSERT INTO logs (upload_id, user_id, line_number, message, raw_content, created_at) VALUES (99, 1, 1, 'm', 'm', 'now')`,
	} {
		if _, err := db.Exec(q); err == nil {
			t.Errorf("%s: constraint not enforced", name)
		}
	}

	mustExec(`DELETE FROM log_uploads WHERE id = 1`)
	for _, table := range []string{"logs", "parse_errors"} {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n)
		if n != 0 {
			t.Errorf("%s not cascaded on upload delete: %d rows", table, n)
		}
	}
}
