package history

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestRetentionKeepsNewestFinishedRowsAcrossTies(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 2)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	for _, rec := range []Record{
		{RequestID: "done-a", StartedAt: now - 1, Result: "error", StatusCode: 429},
		{RequestID: "done-z", StartedAt: now, Result: "success", StatusCode: 200},
		{RequestID: "done-c", StartedAt: now - 1, Result: "success", StatusCode: 200},
		{RequestID: "done-b", StartedAt: now - 1, Result: "error", StatusCode: 500},
		{RequestID: "old", StartedAt: now - 8*86400, Result: "success", StatusCode: 200},
	} {
		s.Finish(rec)
	}
	s.Begin(Record{RequestID: "running", StartedAt: now - 9*86400, Result: "running"})
	s.lastCleanup = time.Time{}
	if err := s.cleanupLocked(); err != nil {
		t.Fatal(err)
	}

	want := []string{"done-z", "done-c"}
	items, n, err := s.encodedSummaryPage(t.Context(), 1, 10, QueryFilters{})
	if err != nil || len(items) != len(want) || n != len(want) {
		t.Fatalf("finished page: len=%d total=%d err=%v", len(items), n, err)
	}
	var ids []string
	for _, item := range items {
		var row Record
		if err := json.Unmarshal(item, &row); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.RequestID)
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("finished ids = %v, want %v", ids, want)
	}

	var output bytes.Buffer
	result, err := s.Export(t.Context(), &output, QueryFilters{}, true, 1<<20)
	var exported []Record
	if err != nil || result.Count != 2 || result.Total != 2 || result.Truncated {
		t.Fatalf("export = %+v, %v", result, err)
	}
	if err := json.Unmarshal(output.Bytes(), &exported); err != nil {
		t.Fatal(err)
	}
	if len(exported) != 2 || exported[0].RequestID != want[0] || exported[1].RequestID != want[1] {
		t.Fatalf("exported records = %+v", exported)
	}

	if active, ok := s.Get("running"); !ok || active.Result != "running" {
		t.Fatalf("cleanup removed running request: record=%+v found=%v", active, ok)
	}
	for _, id := range []string{"old", "done-a", "done-b"} {
		if rec, ok := s.Get(id); ok {
			t.Fatalf("cleanup kept %s: %+v", id, rec)
		}
	}
}

func TestUnfilteredExportKeepsSnapshotWhenRowsAreCleared(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 1000)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix())
	for _, id := range []string{"before-a", "before-b"} {
		s.Finish(Record{RequestID: id, StartedAt: now, Result: "success"})
	}
	var output bytes.Buffer
	cleared := false
	dst := exportWriter(func(chunk []byte) (int, error) {
		// Start the mutation after the exporter has counted the snapshot
		// and read its first row, while the read transaction is still open.
		if !cleared && bytes.Contains(chunk, []byte(`"before-b"`)) {
			cleared = true
			count, err := s.ClearContext(t.Context())
			if err != nil || count != 2 {
				t.Fatalf("clear during export: count=%d err=%v", count, err)
			}
			s.Finish(Record{RequestID: "after", StartedAt: now + 1, Result: "success"})
		}
		return output.Write(chunk)
	})
	result, err := s.Export(t.Context(), dst, QueryFilters{}, true, 1<<20)
	var rows []Record
	if err != nil || !cleared || result.Total != 2 || result.Count != 2 || result.Truncated {
		t.Fatalf("original export = %+v, clear=%v err=%v", result, cleared, err)
	}
	if err := json.Unmarshal(output.Bytes(), &rows); err != nil || len(rows) != 2 || rows[0].RequestID != "before-b" || rows[1].RequestID != "before-a" {
		t.Fatalf("inconsistent export: len=%d err=%v", len(rows), err)
	}
	rows, total, err := s.QueryPage(t.Context(), 1, 10, QueryFilters{})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].RequestID != "after" {
		t.Fatalf("fresh snapshot: len=%d total=%d err=%v", len(rows), total, err)
	}
}

type exportWriter func([]byte) (int, error)

func (w exportWriter) Write(p []byte) (int, error) { return w(p) }
