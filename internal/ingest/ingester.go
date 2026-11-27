package ingest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Upload statuses.
const (
	StatusProcessing          = "processing"
	StatusCompleted           = "completed"
	StatusCompletedWithErrors = "completed_with_errors"
	StatusFailed              = "failed"
)

// Upload formats.
const (
	FormatJSON = "json"
	FormatText = "text"
)

// ValidationError means the file was rejected before processing started. Its
// message is safe to show to the user.
type ValidationError struct{ msg string }

func (e *ValidationError) Error() string { return e.msg }

func invalid(format string, args ...any) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// ErrTooLarge is returned by the size-limited reader once the limit is passed.
var ErrTooLarge = errors.New("file exceeds the upload size limit")

// Failure is a record that could not be stored.
type Failure struct {
	LineNumber int
	Reason     string
	Excerpt    string
}

// Batch is one transaction's worth of work for the store.
type Batch struct {
	Entries []Entry
	// Failures to record in detail (capped per upload, see Options).
	Failures []Failure
	// Failed counts every failed record in the batch, including any beyond
	// the detail cap.
	Failed int
}

// Store persists uploads. logstore.Store implements it.
type Store interface {
	CreateUpload(ctx context.Context, userID int64, filename, format string, at time.Time) (int64, error)
	WriteBatch(ctx context.Context, uploadID, userID int64, b Batch, at time.Time) error
	DiscardRecords(ctx context.Context, uploadID int64) error
	FinishUpload(ctx context.Context, uploadID int64, status, message string, sizeBytes int64, at time.Time) error
}

// Options tune ingestion. Zero values take the defaults.
type Options struct {
	BatchSize       int   // records per transaction (default 500)
	MaxLineBytes    int   // longer lines are recorded as failures (default 64 KiB)
	MaxStoredErrors int   // failures stored in detail per upload (default 1000)
	MaxBytes        int64 // file size limit (default 50 MiB)
	Now             func() time.Time
}

func (o Options) withDefaults() Options {
	if o.BatchSize <= 0 {
		o.BatchSize = 500
	}
	if o.MaxLineBytes <= 0 {
		o.MaxLineBytes = 64 * 1024
	}
	if o.MaxStoredErrors <= 0 {
		o.MaxStoredErrors = 1000
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = 50 << 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Ingester streams uploaded files into a Store.
type Ingester struct {
	store Store
	opts  Options
}

// NewIngester creates an Ingester.
func NewIngester(store Store, opts Options) *Ingester {
	return &Ingester{store: store, opts: opts.withDefaults()}
}

// Result summarizes a finished ingestion.
type Result struct {
	UploadID     int64
	Status       string
	Message      string
	SizeBytes    int64
	Total        int
	Successful   int
	Failed       int
	Unstructured int
}

var allowedExtensions = map[string]string{
	".log": FormatText, ".txt": FormatText,
	".json": FormatJSON, ".jsonl": FormatJSON, ".ndjson": FormatJSON,
}

// SanitizeFilename reduces a client-supplied filename to a safe display name:
// the last path element only, without control characters, at most 255 bytes.
// The name is only ever stored and displayed, never used as a file path.
func SanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(strings.TrimRight(name, "/"))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	name = strings.TrimSpace(name)
	if name == "." || name == ".." || name == "/" {
		name = ""
	}
	for len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return name
}

// FormatFor returns the format implied by the file extension.
func FormatFor(filename string) (string, error) {
	ext := strings.ToLower(path.Ext(filename))
	format, ok := allowedExtensions[ext]
	if !ok {
		return "", invalid("unsupported file type %q: upload a .log, .txt, .json, .jsonl or .ndjson file", ext)
	}
	return format, nil
}

// Ingest validates and processes one file for userID. Validation problems are
// returned as *ValidationError before an upload record is created. Once an
// upload record exists, problems are reported through Result.Status and
// Result.Message instead, and the error is only non-nil for internal failures.
func (in *Ingester) Ingest(ctx context.Context, userID int64, filename string, r io.Reader) (Result, error) {
	filename = SanitizeFilename(filename)
	if filename == "" {
		return Result{}, invalid("the file has no name")
	}
	format, err := FormatFor(filename)
	if err != nil {
		return Result{}, err
	}

	counter := &limitReader{r: r, limit: in.opts.MaxBytes}
	br := bufio.NewReaderSize(counter, 64*1024)
	head, err := br.Peek(8192)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		if errors.Is(err, ErrTooLarge) {
			return Result{}, invalid("the file is larger than the %d MB limit", in.opts.MaxBytes>>20)
		}
		return Result{}, fmt.Errorf("read upload: %w", err)
	}
	if err := checkContent(head); err != nil {
		return Result{}, err
	}
	if bytes.HasPrefix(head, []byte("\xEF\xBB\xBF")) {
		br.Discard(3) //nolint:errcheck // bytes already buffered
	}

	now := in.opts.Now()
	uploadID, err := in.store.CreateUpload(ctx, userID, filename, format, now)
	if err != nil {
		return Result{}, err
	}

	run := &run{in: in, ctx: ctx, userID: userID, uploadID: uploadID, ref: now.UTC()}
	var procErr error
	if format == FormatJSON && firstNonSpace(head) == '[' {
		procErr = run.jsonArray(br)
	} else {
		procErr = run.lines(br, format)
	}
	if procErr == nil {
		procErr = run.flush()
	}
	return in.finish(ctx, run, counter.n, procErr)
}

func (in *Ingester) finish(ctx context.Context, run *run, size int64, procErr error) (Result, error) {
	res := Result{
		UploadID: run.uploadID, SizeBytes: size,
		Total: run.successful + run.failed, Successful: run.successful,
		Failed: run.failed, Unstructured: run.unstructured,
	}
	var internal error
	switch {
	case errors.Is(procErr, ErrTooLarge):
		res = Result{UploadID: run.uploadID, SizeBytes: size, Status: StatusFailed,
			Message: fmt.Sprintf("The file is larger than the %d MB limit. No records were stored.", in.opts.MaxBytes>>20)}
		if err := in.store.DiscardRecords(ctx, run.uploadID); err != nil {
			internal = err
		}
	case errors.Is(procErr, context.Canceled), errors.Is(procErr, context.DeadlineExceeded):
		res.Status, res.Message = StatusFailed, "Processing was interrupted before the file was fully read."
		internal = procErr
	case procErr != nil && run.stopReason == "":
		res.Status, res.Message = StatusFailed, "An internal error stopped processing."
		internal = procErr
	default:
		res.Message = run.stopReason
		switch {
		case res.Successful == 0 && res.Total == 0:
			res.Status = StatusFailed
			if res.Message == "" {
				res.Message = "The file contains no log records."
			}
		case res.Successful == 0:
			res.Status = StatusFailed
			if res.Message == "" {
				res.Message = "None of the records could be parsed."
			}
		case res.Failed > 0 || run.stopReason != "":
			res.Status = StatusCompletedWithErrors
		default:
			res.Status = StatusCompleted
		}
	}

	// Record the outcome even when the request context is gone.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := in.store.FinishUpload(finishCtx, run.uploadID, res.Status, res.Message, size, in.opts.Now()); err != nil && internal == nil {
		internal = err
	}
	return res, internal
}

// run holds the state of one ingestion.
type run struct {
	in       *Ingester
	ctx      context.Context
	userID   int64
	uploadID int64
	ref      time.Time

	batch        Batch
	pending      *Entry // text mode: record that may still receive continuation lines
	successful   int
	failed       int
	unstructured int
	storedErrors int
	stopReason   string // set when processing stopped early but kept what it had
}

func (r *run) addEntry(e Entry) error {
	r.batch.Entries = append(r.batch.Entries, e)
	r.successful++
	if !e.Structured {
		r.unstructured++
	}
	return r.maybeFlush()
}

func (r *run) addFailure(line int, reason string, raw []byte) error {
	r.failed++
	r.batch.Failed++
	if r.storedErrors < r.in.opts.MaxStoredErrors {
		r.storedErrors++
		r.batch.Failures = append(r.batch.Failures, Failure{LineNumber: line, Reason: reason, Excerpt: excerpt(raw)})
	}
	return r.maybeFlush()
}

func (r *run) maybeFlush() error {
	if len(r.batch.Entries)+r.batch.Failed < r.in.opts.BatchSize {
		return nil
	}
	return r.writeBatch()
}

func (r *run) writeBatch() error {
	if len(r.batch.Entries) == 0 && r.batch.Failed == 0 {
		return nil
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := r.in.store.WriteBatch(r.ctx, r.uploadID, r.userID, r.batch, r.in.opts.Now()); err != nil {
		return err
	}
	r.batch = Batch{}
	return nil
}

func (r *run) flush() error {
	if err := r.flushPending(); err != nil {
		return err
	}
	return r.writeBatch()
}

// lines processes newline-delimited input (NDJSON or plain text).
func (r *run) lines(br *bufio.Reader, format string) error {
	lineNo := 0
	for {
		line, overlong, err := readLine(br, r.in.opts.MaxLineBytes)
		if len(line) > 0 || overlong || err == nil {
			lineNo++
		}
		if overlong {
			if ferr := r.flushPending(); ferr != nil {
				return ferr
			}
			reason := fmt.Sprintf("line is longer than %d KiB", r.in.opts.MaxLineBytes/1024)
			if ferr := r.addFailure(lineNo, reason, line); ferr != nil {
				return ferr
			}
		} else if len(bytes.TrimSpace(line)) > 0 {
			if perr := r.processLine(line, lineNo, format); perr != nil {
				return perr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (r *run) processLine(line []byte, lineNo int, format string) error {
	if format == FormatJSON {
		e, err := ParseJSONRecord(bytes.TrimSpace(line), lineNo)
		if err != nil {
			return r.addFailure(lineNo, err.Error(), line)
		}
		return r.addEntry(e)
	}

	text := string(line)
	if r.pending != nil && IsContinuation(text) {
		if len(r.pending.Raw)+len(text)+1 <= maxMessageLen {
			r.pending.Raw += "\n" + text
			r.pending.Message += "\n" + strings.TrimRight(strings.ToValidUTF8(text, "�"), " \t")
		}
		return nil
	}
	if err := r.flushPending(); err != nil {
		return err
	}
	e := ParseTextLine(text, lineNo, r.ref)
	r.pending = &e
	return nil
}

func (r *run) flushPending() error {
	if r.pending == nil {
		return nil
	}
	p := *r.pending
	r.pending = nil
	p.finish()
	return r.addEntry(p)
}

// jsonArray streams a top-level JSON array element by element.
func (r *run) jsonArray(br *bufio.Reader) error {
	dec := json.NewDecoder(br)
	if _, err := dec.Token(); err != nil { // the opening '['
		return r.stop(1, "invalid JSON array: "+err.Error(), nil, err)
	}
	position := 0
	for dec.More() {
		position++
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, ErrTooLarge) {
				return err
			}
			// A syntax error leaves the decoder unable to continue.
			return r.stop(position, "invalid JSON: "+describeJSONError(err), raw, err)
		}
		e, err := ParseJSONRecord(raw, position)
		if err != nil {
			if ferr := r.addFailure(position, err.Error(), raw); ferr != nil {
				return ferr
			}
			continue
		}
		if err := r.addEntry(e); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing ']'
		if errors.Is(err, ErrTooLarge) {
			return err
		}
		return r.stop(position+1, "invalid JSON array: "+describeJSONError(err), nil, err)
	}
	return nil
}

// stop records the record at position as failed and ends processing while
// keeping everything stored so far. Read errors such as ErrTooLarge propagate.
func (r *run) stop(position int, reason string, raw []byte, cause error) error {
	if errors.Is(cause, ErrTooLarge) {
		return cause
	}
	if err := r.addFailure(position, reason, raw); err != nil {
		return err
	}
	r.stopReason = fmt.Sprintf("Reading stopped at element %d: %s. Records before it were stored.", position, reason)
	return nil
}

// readLine returns the next line without its terminator. Lines longer than
// max are drained and returned truncated with overlong=true, so memory use is
// bounded by max regardless of input.
func readLine(br *bufio.Reader, max int) (line []byte, overlong bool, err error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			overlong = true
			if room := max - len(buf); room > 0 {
				buf = append(buf, chunk[:room]...)
			}
		} else {
			buf = append(buf, chunk...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		buf = bytes.TrimRight(buf, "\r\n")
		return buf, overlong, err
	}
}

// checkContent rejects files that are empty or not text.
func checkContent(head []byte) error {
	if len(bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\xEF\xBB\xBF")))) == 0 {
		return invalid("the file is empty")
	}
	if bytes.HasPrefix(head, []byte("\xFF\xFE")) || bytes.HasPrefix(head, []byte("\xFE\xFF")) {
		return invalid("UTF-16 files are not supported; save the log as UTF-8")
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return invalid("the file looks binary, not like a text log")
	}
	ct := http.DetectContentType(head)
	if !strings.HasPrefix(ct, "text/") && ct != "application/json" {
		return invalid("the file looks binary (%s), not like a text log", ct)
	}
	return nil
}

func firstNonSpace(b []byte) byte {
	b = bytes.TrimLeft(bytes.TrimPrefix(b, []byte("\xEF\xBB\xBF")), " \t\r\n")
	if len(b) == 0 {
		return 0
	}
	return b[0]
}

func excerpt(raw []byte) string {
	const max = 300
	s := strings.ToValidUTF8(string(raw), "�")
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// limitReader counts bytes and fails with ErrTooLarge past limit.
type limitReader struct {
	r     io.Reader
	limit int64
	n     int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n > l.limit {
		return 0, ErrTooLarge
	}
	if remaining := l.limit + 1 - l.n; int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.limit {
		return n, ErrTooLarge
	}
	return n, err
}
