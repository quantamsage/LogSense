package logstore

import (
	"context"
	"testing"
)

func TestEntriesByIDIsUserScoped(t *testing.T) {
	db := openDB(t)
	s := New(db)
	a, b := addUser(t, db, "a@x.io"), addUser(t, db, "b@x.io")
	loadSamples(t, s, a)
	var aID, maxID int64
	if err := db.QueryRow(`SELECT MIN(id), MAX(id) FROM logs WHERE user_id = ?`, a).Scan(&aID, &maxID); err != nil {
		t.Fatal(err)
	}
	ids := []int64{aID, aID, maxID + 1000, -1, 0}
	for i := int64(1); i <= 600; i++ { // more than one IN (...) chunk
		ids = append(ids, aID+i)
	}
	got, err := s.EntriesByID(context.Background(), a, ids)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[aID]; !ok || got[aID].Message == "" {
		t.Fatalf("own entry missing: %+v", got[aID])
	}
	if _, ok := got[maxID+1000]; ok {
		t.Fatal("nonexistent ID returned")
	}
	var want int
	if err := db.QueryRow(`SELECT COUNT(*) FROM logs WHERE user_id = ? AND id BETWEEN ? AND ?`, a, aID, aID+600).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if len(got) != want || want < 400 {
		t.Fatalf("got %d entries, want %d", len(got), want)
	}
	other, err := s.EntriesByID(context.Background(), b, []int64{aID})
	if err != nil || len(other) != 0 {
		t.Fatalf("other user sees %v (%v)", other, err)
	}
}
