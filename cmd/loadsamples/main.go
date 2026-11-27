// Command loadsamples loads the sample log files into a LogSense database for
// a user, through the same ingestion pipeline as the upload form.
//
//	go run ./cmd/loadsamples -email you@example.com
//	go run ./cmd/loadsamples -email demo@example.com -password demo-password-1   # creates the account if missing
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"logsense/internal/auth"
	"logsense/internal/config"
	"logsense/internal/database"
	"logsense/internal/ingest"
	"logsense/internal/logstore"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "loadsamples:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if err := config.LoadDotEnv(".env"); err != nil {
		return err
	}
	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet("loadsamples", flag.ContinueOnError)
	email := fs.String("email", "", "email of the account to load the samples into (required)")
	password := fs.String("password", "", "create the account with this password if it does not exist")
	dir := fs.String("dir", "samples", "directory containing the sample log files")
	dbPath := fs.String("db", cfg.DatabasePath, "SQLite database file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *email == "" {
		fs.Usage()
		return errors.New("-email is required")
	}

	ctx := context.Background()
	db, err := database.Open(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	authSvc, err := auth.NewService(db, cfg.SessionTTL)
	if err != nil {
		return err
	}
	user, err := authSvc.FindByEmail(ctx, *email)
	if errors.Is(err, auth.ErrUserNotFound) && *password != "" {
		user, err = authSvc.Register(ctx, *email, *password)
		if err == nil {
			fmt.Fprintf(out, "created account %s\n", user.Email)
		}
	}
	if errors.Is(err, auth.ErrUserNotFound) {
		return fmt.Errorf("no account for %s: register in the app first or pass -password to create one", *email)
	}
	if err != nil {
		return err
	}

	store := logstore.New(db)
	ingester := ingest.NewIngester(store, ingest.Options{MaxBytes: cfg.MaxUploadBytes})
	return loadDir(ctx, ingester, user.ID, *dir, out)
}

// loadDir ingests every supported file in dir, in name order.
func loadDir(ctx context.Context, ing *ingest.Ingester, userID int64, dir string, out io.Writer) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() {
			if _, err := ingest.FormatFor(e.Name()); err == nil {
				names = append(names, e.Name())
			}
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("no .log, .txt, .json, .jsonl or .ndjson files in %s", dir)
	}
	sort.Strings(names)

	for _, name := range names {
		res, err := loadFile(ctx, ing, userID, filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		status := strings.ReplaceAll(res.Status, "_", " ")
		fmt.Fprintf(out, "%-22s upload #%-4d %-22s %5d records, %5d stored, %3d failed, %3d unstructured\n",
			name, res.UploadID, status, res.Total, res.Successful, res.Failed, res.Unstructured)
	}
	return nil
}

func loadFile(ctx context.Context, ing *ingest.Ingester, userID int64, path string) (ingest.Result, error) {
	f, err := os.Open(path)
	if err != nil {
		return ingest.Result{}, err
	}
	defer f.Close()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return ing.Ingest(ctx, userID, filepath.Base(path), f)
}
