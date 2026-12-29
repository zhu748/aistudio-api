package history

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBatchedClearAndRetentionTrimKeepRunningRows(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 3, 100)
	t.Cleanup(s.Close)

	// Confirm secure_delete is OFF so large bulk deletes avoid zero-filling overflow pages.
	var secureDelete int
	if err := s.db.QueryRow("PRAGMA secure_delete").Scan(&secureDelete); err != nil {
		t.Fatal(err)
	}
	if secureDelete != 0 {
		t.Fatalf("expected PRAGMA secure_delete = 0, got %d", secureDelete)
	}

	now := float64(time.Now().Unix())
	body := strings.Repeat("x", 4096)
	s.Begin(Record{RequestID: "active-keep", StartedAt: now - 5*86400, Result: "running"})

	// Insert 1050 finished rows (> 5 batches of 200) directly via SQL for fast setup,
	// with 50 rows older than 3 days.
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO requests VALUES (?, ?, 'gemini-helium', 'acc1', 'k1', 'success', 200, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1050 {
		ts := now - float64(1050-i)
		if i < 50 {
			ts = now - 4*86400 - float64(50-i)
		}
		rec := Record{RequestID: fmt.Sprintf("r-%04d", i), StartedAt: ts, Model: "gemini-helium", AccountID: "acc1", KeyID: "k1", Result: "success", StatusCode: 200, ClientBody: body}
		if _, err := stmt.Exec(rec.RequestID, ts, rec.payload()); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// cleanupLocked trims both >3-day rows and excess >100 rows in batches, keeping running.
	s.lastCleanup = time.Time{}
	if err := s.cleanupLocked(); err != nil {
		t.Fatalf("cleanupLocked: %v", err)
	}
	_, total, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || total != 100 {
		t.Fatalf("expected 100 finished rows after cleanup, got total=%d err=%v", total, err)
	}
	if rec, ok := s.Get("active-keep"); !ok || rec.Result != "running" {
		t.Fatalf("running row lost during cleanup: %+v ok=%v", rec, ok)
	}
	if _, ok := s.Get("r-0000"); ok {
		t.Fatal("oldest expired row r-0000 survived cleanup")
	}
	if _, ok := s.Get("r-1049"); !ok {
		t.Fatal("newest row r-1049 missing after cleanup")
	}

	// ClearContext clears across multiple batches without touching running rows.
	tx, err = s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err = tx.Prepare("INSERT INTO requests VALUES (?, ?, 'gemini-helium', 'acc1', 'k1', 'success', 200, ?)")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 450 {
		id := fmt.Sprintf("c-%04d", i)
		rec := Record{RequestID: id, StartedAt: now + float64(i), Model: "gemini-helium", AccountID: "acc1", KeyID: "k1", Result: "success", StatusCode: 200, ClientBody: body}
		if _, err := stmt.Exec(id, rec.StartedAt, rec.payload()); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	removed, err := s.ClearContext(t.Context())
	if err != nil || removed != 550 {
		t.Fatalf("ClearContext removed=%d err=%v, want 550", removed, err)
	}
	if _, total, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{}); err != nil || total != 0 {
		t.Fatalf("expected 0 finished rows after clear, got total=%d err=%v", total, err)
	}
	if rec, ok := s.Get("active-keep"); !ok || rec.Result != "running" {
		t.Fatalf("running row lost during clear: %+v ok=%v", rec, ok)
	}
}
