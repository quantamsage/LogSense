# LogSense

An AI-powered log analysis and troubleshooting platform. Upload application logs,
explore and filter them, spot error patterns, and ask an AI assistant to
investigate problems through controlled backend tools.

**Current status: Phase 2 — log ingestion and parsing.** Users can register, log
in, upload JSON and plain-text log files, and review each upload's statistics,
first records and parse errors. The log explorer, monitoring charts, AI
investigations and incident reports come in later phases.

## Requirements

- Go 1.26 or newer
- No C compiler needed: SQLite uses the pure-Go driver `modernc.org/sqlite`

## Running locally

```bash
cp .env.example .env        # optional; defaults work for local use
go run ./cmd/logsense
```

Open http://127.0.0.1:8080, create an account, and upload a log file from
**Upload logs** in the sidebar.

### Sample data

`samples/` contains deterministic logs from five services (API gateway,
authentication, payment, database and notification) on fixed timestamps
(2026-11-20, 09:00–10:00 UTC). They include normal traffic plus several
incidents whose causes can be traced through earlier log entries:

- an analytics query holding database connections → pool exhaustion → payment
  timeouts → HTTP 500s at the gateway (correlated by `request_id`);
- repeated failed logins ending in an account lock, then a JWKS key-refresh
  outage causing 401s;
- SMTP throttling that ends with the notification worker crashing.

Load them into an account through the same pipeline as the upload form:

```bash
go run ./cmd/loadsamples -email you@example.com
# or create the account at the same time:
go run ./cmd/loadsamples -email demo@example.com -password demo-password-1
```

`-db` selects a different database file and `-dir` a different directory.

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
| `LOGSENSE_MAX_UPLOAD_MB` | `50` | Largest log file accepted (1–1024) |

## Tests

```bash
go test ./...
```

Tests use temporary SQLite databases and `httptest` servers; nothing external is needed.

## Project structure

```
cmd/logsense/          main: config, database, server startup, graceful shutdown
cmd/loadsamples/       loads samples/ into an account
samples/               deterministic sample logs
internal/config/       environment and .env loading with validation
internal/database/     SQLite connection, embedded SQL migrations, time format
  migrations/          NNNN_name.sql files, applied in order
internal/auth/         registration, bcrypt passwords, server-side sessions
internal/ingest/       log parsing (JSON, text formats), normalization, streaming ingester
internal/logstore/     SQL for uploads, log entries and parse errors (user-scoped)
internal/web/          routes, middleware, CSRF, templates, handlers
  templates/           html/template pages (embedded into the binary)
  static/              CSS (embedded)
```

HTTP handlers only translate between HTTP and the services. Business logic lives
in its own packages, and dependencies are passed in explicitly (no global state).

## Log ingestion

### Supported files

| Extension | Treated as |
| --- | --- |
| `.json`, `.jsonl`, `.ndjson` | JSON: one object per line, or a single top-level array |
| `.log`, `.txt` | Plain text (each line may also be a JSON object) |

Files must be UTF-8 text. Empty files, binary files (detected from the content,
not the extension) and UTF-16 files are rejected before anything is stored. A
UTF-8 byte-order mark is ignored and invalid UTF-8 bytes are replaced with `�`.

### Formats recognized

**JSON.** Field names are matched case-insensitively, including nested
ECS-style fields:

| Field | Accepted names |
| --- | --- |
| timestamp | `@timestamp`, `timestamp`, `time`, `ts`, `datetime`, `date` (ISO strings or Unix epochs in s/ms/µs/ns) |
| level | `level`, `severity`, `lvl`, `loglevel`, `levelname`, `log.level` (names, or numeric syslog 0–7 / pino 10–60) |
| message | `message`, `msg`, `@message`, `event`, `log`, `text` |
| service | `service`, `service.name`, `app`, `application`, `name` |
| component | `component`, `logger`, `logger_name`, `module`, `category` |
| source | `source`, `host`, `hostname`, `host.name`, `file`, `caller` |

A record without a message keeps its compact JSON as the message so it stays
searchable. Other fields (request IDs, error objects, ...) are kept in the raw
record.

**Plain text**, tried in this order:

1. a JSON object on one line;
2. Apache/nginx access logs (5xx → ERROR, 4xx → WARN, otherwise INFO);
3. syslog RFC 5424 and RFC 3164 (level from the PRI value; RFC 3164 has no
   year, so the upload's year is used, rolling back a year for future dates);
4. application lines: `2026-11-20 09:14:03.120 ERROR [service/component] message`
   (bracketed or bare level, optional `[service]`, `[service/component]` or
   `[service:component]`);
5. logfmt: `time=… level=warn msg="…" service=auth`;
6. level-prefixed lines: `ERROR: …`, `[warn] …`, Python's `ERROR:logger:message`.

Lines that start with whitespace (stack-trace frames) or `Caused by:` are
attached to the previous record instead of becoming records of their own.

### Normalization

- **Levels** become `DEBUG`, `INFO`, `WARN`, `ERROR` or `FATAL`
  (`trace`→DEBUG, `notice`→INFO, `warning`→WARN, `err`/`severe`→ERROR,
  `critical`/`crit`/`panic`/`emerg`/`alert`→FATAL). Unrecognized levels are
  stored as empty rather than guessed; the original text stays in the raw record.
- **Timestamps** are stored in UTC. Times without a zone are taken as UTC.
  Numbers below 1e9 are not treated as epochs (they are usually counters).
- `service`, `component` and `source` are capped at 200 characters; messages
  and raw records at 64 KiB.

### How records are counted

Every non-blank line (or JSON array element) is a record:

- **Stored** — saved as a log entry. This includes **unstructured** records:
  plain-text lines in no known format, saved verbatim with the whole line as
  the message. They count as stored (nothing was lost and they are searchable)
  and are also counted separately so you can see how much of a file was
  understood.
- **Failed** — could not be saved: invalid JSON or a non-object value in a JSON
  file, or a line longer than 64 KiB. Each failure is listed with its line
  number, reason and an excerpt (details are kept for the first 1,000 failures;
  the count is always exact).

Blank lines and stack-trace continuation lines are not separate records.
`total = stored + failed` always holds, enforced by a database constraint.

The final status is **completed** (nothing failed), **completed with errors**
(some records failed) or **failed** (nothing could be stored, or the file was
too large). For a top-level JSON array, a syntax error stops reading at that
element; everything before it is kept.

### Processing model

Uploads are processed synchronously while the request is open. This keeps the
design simple (no job queue) and is bounded by the size limit and a 15-minute
request deadline:

- The multipart file part is streamed straight into the parser. The file is
  never written to disk, and the browser-supplied filename is only stored,
  after sanitizing, as a display name.
- Lines are read with a bounded buffer and JSON arrays element by element, so
  memory use does not grow with file size.
- Records are written in batches of 500. Each batch's entries, parse errors and
  the upload's counters are committed in one transaction, so the statistics
  always match the stored rows.
- If the size limit is exceeded part-way, everything stored for that upload is
  discarded and it is marked failed. Uploads left "processing" by a crash or
  restart are marked failed at the next startup.

### CSRF for uploads

Ordinary forms are protected as described below. Parsing a multipart body to
find the token would mean buffering the whole file first, so the upload form
puts `csrf_token` before the file field. The server requires the token to be
the **first** part and checks it before reading any file data. Scripted clients
can send the `X-CSRF-Token` header instead. Only `POST /uploads` may defer the
check in this way, and the Origin check still applies to it.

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

## Known limitations

- No rate limiting on login attempts yet (planned for the Phase 6 security review).
- No password reset or account deletion; uploads cannot be deleted yet.
- Uploads are processed in the request: the browser waits until the file has
  been processed (a few seconds for tens of MB).
- Only the first JSON array in a file is read; JSON arrays report element
  positions instead of line numbers.
- Plain-text formats beyond those listed are stored as unstructured records.
- Searching and filtering stored logs, charts and statistics arrive in Phase 3.
