# LogSense

An AI-powered log analysis and troubleshooting platform. Upload application logs,
explore and filter them, spot error patterns, and ask an AI assistant to
investigate problems through controlled backend tools.

**Current status: Phase 1 — project foundation.** The application runs, users can
register and log in, data is stored in SQLite with versioned migrations, and
protected pages require a session. Log upload, the log explorer, monitoring
charts, AI investigations and incident reports come in later phases.

## Requirements

- Go 1.26 or newer
- No C compiler needed: SQLite uses the pure-Go driver `modernc.org/sqlite`

## Running locally

```bash
cp .env.example .env        # optional; defaults work for local use
go run ./cmd/logsense
```

Open http://127.0.0.1:8080 and create an account.

To build a binary:

```bash
go build -o bin/logsense ./cmd/logsense
./bin/logsense
```

The database file (default `data/logsense.db`) is created on first start and
migrated automatically. Press Ctrl+C to stop: the server finishes in-flight
requests (up to `LOGSENSE_SHUTDOWN_TIMEOUT`) before exiting.

## Configuration

Settings come from environment variables. For local development they can also be
placed in a `.env` file in the working directory; real environment variables take
precedence. Invalid values stop startup with a clear error.

| Variable | Default | Purpose |
| --- | --- | --- |
| `LOGSENSE_ADDR` | `127.0.0.1:8080` | Listen address |
| `LOGSENSE_DATABASE_PATH` | `data/logsense.db` | SQLite file |
| `LOGSENSE_SESSION_TTL` | `12h` | Login session lifetime (minimum `1m`) |
| `LOGSENSE_COOKIE_SECURE` | `false` | Set `true` behind HTTPS so cookies are `Secure` |
| `LOGSENSE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `LOGSENSE_SHUTDOWN_TIMEOUT` | `10s` | Grace period for in-flight requests on shutdown |

## Tests

```bash
go test ./...
```

Tests use temporary SQLite databases and `httptest` servers; nothing external is needed.

## Project structure

```
cmd/logsense/          main: config, database, server startup, graceful shutdown
internal/config/       environment and .env loading with validation
internal/database/     SQLite connection, embedded SQL migrations, time format
  migrations/          NNNN_name.sql files, applied in order
internal/auth/         registration, bcrypt passwords, server-side sessions
internal/web/          routes, middleware, CSRF, templates, handlers
  templates/           html/template pages (embedded into the binary)
  static/              CSS (embedded)
```

HTTP handlers only translate between HTTP and the services. Business logic lives
in its own packages, and dependencies are passed in explicitly (no global state).

## Design decisions

### Database and migrations

- **Driver:** `modernc.org/sqlite`, a pure-Go driver. It builds on any platform
  without cgo and includes FTS5 for full-text log search in later phases. The
  trade-off is somewhat lower raw speed than the cgo driver.
- **Connection settings:** foreign keys enforced, WAL journal, 5 s busy timeout,
  and `BEGIN IMMEDIATE` for write transactions to avoid lock-upgrade conflicts.
- **Migrations:** `internal/database/migrations/NNNN_name.sql` files are embedded
  in the binary. Each runs in its own transaction and is recorded in
  `schema_migrations`. A failed migration rolls back completely. A database
  migrated by a newer build is refused rather than silently used.
- **Timestamps:** stored as fixed-width UTC strings
  (`2006-01-02T15:04:05.000000Z`), so text ordering matches time ordering.

### Authentication and sessions

- Passwords are hashed with bcrypt (cost 12). They must be 8+ characters and at
  most 72 bytes (bcrypt's limit), so nothing is silently truncated.
- Login performs the same bcrypt work for unknown emails, so response time does
  not reveal which accounts exist.
- Sessions are stored on the server. The cookie holds a random 256-bit token and
  the database stores only its SHA-256 hash. Cookies are `HttpOnly`,
  `SameSite=Lax`, and `Secure` when configured.
- Every login creates a new session and revokes any session the browser already
  had, preventing session fixation. Logout deletes the session on the server.
  Expired sessions are cleaned up hourly.
- After login, users are only redirected to local paths (`?next=`), preventing
  open redirects.

### Request protection

- **CSRF:** every page sets a random token cookie, and POST requests must echo it
  in a form field or `X-CSRF-Token` header. Requests whose `Origin`/`Referer`
  names another host are rejected outright.
- **Security headers:** a strict `Content-Security-Policy` (same-origin scripts and
  styles only, no framing), `X-Content-Type-Options: nosniff`, `X-Frame-Options:
  DENY` and `Referrer-Policy: same-origin`. Authenticated pages are `no-store`.
- All pages use `html/template` (contextual auto-escaping). Form bodies are
  capped at 1 MiB and the server sets read, write and header timeouts.
- Request logs record method, path, status, size and duration — never query
  strings, form values or passwords.

## Known limitations (Phase 1)

- No rate limiting on login attempts yet (planned for the Phase 6 security review).
- No password reset or account deletion.
- The dashboard is a shell: statistics and charts arrive with log ingestion (Phase 2)
  and the monitoring dashboard (Phase 3).
