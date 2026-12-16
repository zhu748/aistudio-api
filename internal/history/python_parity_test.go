package history

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Python's request_snapshot and upstream_attempt round milliseconds to two
// decimal places. Do not construct this fixture through Go's Record encoder.
func TestPythonJournalSurvivesUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(requestsSchema); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	payload := fmt.Sprintf(`{"request_id":"req_legacy","started_at":%d,"model":"legacy","result":"success","elapsed_ms":102.93,"attempts":[{"status_code":200,"elapsed_ms":10.72}],"events":[{"stage":"finished","elapsed_ms":102.88}]}`, now)
	if _, err := db.Exec("INSERT INTO requests VALUES ('req_legacy', ?, 'legacy', '', '', 'success', 200, ?), ('req_interrupted', ?, 'legacy', 'local', '', 'running', 0, '{')", now, payload, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := New(path, true, 7, 100)
	defer s.Close()
	rec, found, err := s.GetContext(t.Context(), "req_legacy")
	if err != nil || !found || rec.ElapsedMs == nil || *rec.ElapsedMs != 102.93 || len(rec.Attempts) != 1 || float64(rec.Attempts[0].ElapsedMs) != 10.72 || len(rec.Events) != 1 || float64(rec.Events[0].ElapsedMs) != 102.88 {
		t.Fatalf("Python detail not preserved: %+v, %v, %v", rec, found, err)
	}
	items, total, err := s.QueryPage(t.Context(), 1, 50, QueryFilters{Result: "success"})
	if err != nil || total != 1 || len(items) != 1 || items[0].RequestID != rec.RequestID {
		t.Fatalf("Python detail list = %+v, total %d: %v", items, total, err)
	}
	rec, found, err = s.GetContext(t.Context(), "req_interrupted")
	if err != nil || !found || rec.RequestID != "req_interrupted" || rec.Result != "interrupted" || rec.AccountID != "local" {
		t.Fatalf("invalid in-flight JSON not recovered from SQL columns: %+v, %v, %v", rec, found, err)
	}
	summary, total, err := s.encodedSummaryPage(t.Context(), 1, 50, QueryFilters{Result: "interrupted"})
	if err != nil || total != 1 || len(summary) != 1 || !strings.Contains(string(summary[0]), `"elapsed_ms":null`) {
		t.Fatalf("unknown recovery duration should not become zero: %+v, %v", summary, err)
	}
}
