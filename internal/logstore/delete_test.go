package logstore

import (
	"context"
	"errors"
	"testing"
)

func TestDeleteUpload(t *testing.T) {
	db := openDB(t)
	s := New(db)
	ctx := context.Background()
	a, b := addUser(t, db, "a@x.io"), addUser(t, db, "b@x.io")
	loadSamples(t, s, a)
	uploads, err := s.ListUploads(ctx, a, 10)
	if err != nil || len(uploads) < 2 {
		t.Fatalf("uploads %v %v", uploads, err)
	}
	target := uploads[0]

	if _, err := s.DeleteUpload(ctx, b, target.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user: %v", err)
	}
	if _, err := db.Exec(`UPDATE log_uploads SET status = 'processing' WHERE id = ?`, target.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteUpload(ctx, a, target.ID); !errors.Is(err, ErrUploadProcessing) {
		t.Fatalf("processing: %v", err)
	}
	if _, err := db.Exec(`UPDATE log_uploads SET status = 'completed' WHERE id = ?`, target.ID); err != nil {
		t.Fatal(err)
	}

	before, _ := s.CountLogs(ctx, a, Filter{})
	removed, err := s.DeleteUpload(ctx, a, target.ID)
	if err != nil || removed != int64(target.SuccessfulRecords) || removed == 0 {
		t.Fatalf("delete: %d %v", removed, err)
	}
	after, _ := s.CountLogs(ctx, a, Filter{})
	if before-after != removed {
		t.Fatalf("counts %d -> %d, removed %d", before, after, removed)
	}
	var orphans int
	db.QueryRow(`SELECT COUNT(*) FROM logs WHERE upload_id = ?`, target.ID).Scan(&orphans)
	if orphans != 0 {
		t.Fatal("log entries survived")
	}
	// The search index no longer returns the deleted rows.
	var fts, logs int
	db.QueryRow(`SELECT COUNT(*) FROM logs_fts`).Scan(&fts)
	db.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&logs)
	if fts != logs {
		t.Fatalf("fts rows %d, logs %d", fts, logs)
	}
	if _, err := s.GetUpload(ctx, a, target.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("upload still there: %v", err)
	}
}
