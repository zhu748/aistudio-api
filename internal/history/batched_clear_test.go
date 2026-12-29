package history

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// All rows go through the real requests table and its projection triggers.
// Generate the batch fixture in SQLite rather than individually serializing
// identical records in Go. Keep overflow-page payloads at batch boundaries
// and in the retained tail; the remaining rows exercise the same indexes.
func seedFinishedRows(t *testing.T, s *Store, prefix string, now float64, count, expired int, body string) {
	t.Helper()
	_, err := s.db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM ids WHERE i+1 < ?1),
	rows AS (
		SELECT printf('%s-%04d', ?2, i) id,
			CASE WHEN i < ?3 THEN ?4-4*86400-(?3-i) ELSE ?4-?1+i END ts,
			CASE WHEN i%?5=0 OR i=?1-1 THEN ?6 ELSE '' END body
		FROM ids
	)
	INSERT INTO requests SELECT id, ts, 'gemini-helium', 'acc1', 'k1', 'success', 200,
		json_object('request_id',id,'started_at',ts,'model','gemini-helium','account_id','acc1','key_id','k1',
			'result','success','status_code',200,'client_body',body)
	FROM rows`, count, prefix, expired, now, historyBatchSize, body)
	if err != nil {
		t.Fatal(err)
	}
}

func TestBatchedClearAndRetentionTrimKeepRunningRows(t *testing.T) {
	s := newTestHistory(t, 3, 100)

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

	// 1050 finished rows (>5 batches), 50 beyond the three-day cutoff.
	seedFinishedRows(t, s, "r", now, 1050, 50, body)

	// cleanupNow trims both >3-day rows and excess >100 rows in batches, keeping running.
	if err := s.cleanupNow(); err != nil {
		t.Fatalf("cleanupNow: %v", err)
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
	if rec, ok := s.Get("r-1049"); !ok || rec.ClientBody != body {
		t.Fatal("newest row or retained overflow-page body missing after cleanup")
	}

	// Add enough rows for a three-batch ClearContext pass.
	seedFinishedRows(t, s, "c", now, 450, 0, body)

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

func TestNewDefersCleanupAndDrainTrimsInBatches(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "requests.sqlite3")
	seed := New(dbPath, true, 14, 100000)
	now := float64(time.Now().Unix())
	seed.Begin(Record{RequestID: "running-keep", StartedAt: now - 5*86400, Result: "running"})
	seedFinishedRows(t, seed, "legacy", now, 1050, 50, "")

	seed.Close()

	// Reopening with NewDeferred and tighter defaults (3 days / 100 rows) must NOT block startup deleting legacy rows.
	s := NewDeferred(dbPath, true, 3, 100)
	t.Cleanup(s.Close)
	_, before, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || before != 1051 {
		// RecoverInterrupted marks running-keep as interrupted on reopen.
		t.Fatalf("expected NewDeferred() to defer cleanup (1051 finished rows), got total=%d err=%v", before, err)
	}

	s.drainCleanup()
	_, after, err := s.QuerySummaryPage(t.Context(), 1, 50, QueryFilters{})
	if err != nil || after != 100 {
		t.Fatalf("expected 100 finished rows after drainCleanup, got total=%d err=%v", after, err)
	}
	if _, ok := s.Get("legacy-0000"); ok {
		t.Fatal("oldest expired row survived drainCleanup")
	}
	if _, ok := s.Get("legacy-1049"); !ok {
		t.Fatal("newest row missing after drainCleanup")
	}
}
