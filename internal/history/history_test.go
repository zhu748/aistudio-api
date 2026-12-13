package history

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSummaryProjectionMatchesRecordContract(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	now := float64(time.Now().Unix())
	firstByte := 17.25
	history := Record{
		RequestID: "r1", StartedAt: now, Result: "success", Protocol: "openai",
		Model: "gemini", RequestedModel: "fixture-model", AccountName: "Fixture account",
		StatusCode: 200, FirstByteMs: &firstByte, IsStream: true, ElapsedMs: new(51.0),
		Usage: map[string]any{"total_tokens": 12}, Attempts: []Attempt{{StatusCode: 429}, {StatusCode: 200}},
		ClientBody: strings.Repeat("large payload ", 10000),
	}
	s.Finish(history)
	s.Finish(Record{RequestID: "r2", StartedAt: now + 1, Result: "error", Protocol: "claude"})
	s.Begin(Record{RequestID: "r3", StartedAt: now + 2, Result: "running", Protocol: "openai"})
	wantJSON, err := json.Marshal(history.Summary())
	if err != nil {
		t.Fatal(err)
	}
	retried := true
	filter := QueryFilters{Protocol: "openai", Retried: &retried}
	items, total, err := s.QuerySummaries(context.Background(), 1, 1, filter)
	if err != nil || len(items) != 1 || total != 1 {
		t.Fatalf("summary page: rows=%d total=%d err=%v", len(items), total, err)
	}
	var got, want map[string]any
	if json.Unmarshal(items[0], &got) != nil || json.Unmarshal(wantJSON, &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("projected summary = %s; want %s", items[0], wantJSON)
	}
	empty, count, err := s.QuerySummaries(context.Background(), 2, 1, filter)
	if err != nil || len(empty) != 0 || count != total {
		t.Fatalf("out-of-range page: rows=%d total=%d err=%v", len(empty), count, err)
	}
}

func TestSQLiteHistoryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	s := New(path, true, 7, 1000)
	defer s.Close()
	s.Finish(Record{RequestID: "r1", StartedAt: float64(time.Now().Unix()) - 100, Model: "gemini-3.7-flash", AccountID: "acc1", KeyID: "k1", Result: "success", StatusCode: 200, Protocol: "gemini", ElapsedMs: new(120.0)})
	s.Finish(Record{RequestID: "r2", StartedAt: float64(time.Now().Unix()) - 50, Model: "gemini-3.7-flash", AccountID: "acc1", KeyID: "k1", Result: "error", StatusCode: 500, Protocol: "openai", ElapsedMs: new(900.0)})

	items, total := s.Query(1, 10, "", "", "", "", "", "", nil, 0)
	if total != 2 || len(items) != 2 {
		t.Fatalf("expected 2 rows, got %d/%d", len(items), total)
	}
	if items[0].RequestID != "r2" {
		t.Fatalf("expected newest first, got %v", items[0].RequestID)
	}

	// Search filter.
	items, _ = s.Query(1, 10, "", "", "", "", "r1", "", nil, 0)
	if len(items) != 1 || items[0].RequestID != "r1" {
		t.Fatalf("search failed: %+v", items)
	}

	// Failed filter excludes success.
	items, total = s.Query(1, 10, "", "", "", "failed", "", "", nil, 0)
	if total != 1 || items[0].RequestID != "r2" {
		t.Fatalf("failed filter: %+v total=%d", items, total)
	}

	// Min elapsed.
	_, total = s.Query(1, 10, "", "", "", "", "", "", nil, 500)
	if total != 1 {
		t.Fatalf("min elapsed filter expected 1, got %d", total)
	}

	// Metrics.
	m, err := s.Metrics(0, float64(time.Now().Unix())+10, "", "")
	if err != nil {
		t.Fatal(err)
	}
	totals := m["totals"].(map[string]any)
	if totals["requests"] != 2 {
		t.Fatalf("metrics requests: %v", totals["requests"])
	}
	if _, ok := totals["latency_p50_ms"]; !ok {
		t.Fatal("missing latency percentile")
	}
	if len(m["series"].([]any)) == 0 {
		t.Fatal("missing series")
	}
}

func TestMetricsSelectsLatestNonEmptyAccountName(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer store.Close()
	now := float64(time.Now().Unix())
	for i, name := range []string{"New name", "Old name", ""} {
		store.Finish(Record{
			RequestID: name, StartedAt: now + []float64{-2, -3, -1}[i],
			AccountID: "fixture", AccountName: name, Result: "success",
			Model: "fixture-model", ElapsedMs: new(10.0),
		})
	}
	metrics, err := store.Metrics(now-10, now, "", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	account := metrics["accounts"].(map[string]any)["fixture"].(map[string]any)
	if account["name"] != "New name" || account["requests"] != 3 || account["latency_p95_ms"] != 10.0 {
		t.Fatalf("account metrics: %+v", account)
	}
}

func TestMetricsDoesNotReuseOptionalFieldsFromPreviousRow(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer store.Close()
	now := float64(time.Now().Unix())
	firstByte := 120.0
	store.Finish(Record{
		RequestID: "rich", StartedAt: now - 1, AccountID: "fixture", Result: "success",
		FirstByteMs: &firstByte, FinishReason: "STOP", Usage: map[string]any{"total_tokens": 7},
	})
	store.Finish(Record{RequestID: "sparse", StartedAt: now - 2, AccountID: "fixture", Result: "success"})
	metrics, err := store.Metrics(now-10, now, "", "")
	if err != nil {
		t.Fatal(err)
	}
	totals := metrics["totals"].(map[string]any)
	if totals["requests"] != 2 || totals["total_tokens"] != 7 || totals["first_byte_p50_ms"] != 120.0 ||
		totals["finish_reasons"].(map[string]int)["STOP"] != 1 {
		t.Fatalf("unexpected aggregate: %+v", totals)
	}
}

func TestClearContextCountsDeletedRowsAndPreservesRunning(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	now := float64(time.Now().Unix())
	for _, id := range []string{"a", "b"} {
		s.Finish(Record{RequestID: id, StartedAt: now, Result: "success"})
	}
	s.Begin(Record{RequestID: "running", StartedAt: now, Result: "running"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if removed, err := s.ClearContext(ctx); err == nil || removed != 0 {
		t.Fatalf("cancelled clear: removed=%d err=%v", removed, err)
	}
	if removed, err := s.ClearContext(context.Background()); err != nil || removed != 2 {
		t.Fatalf("clear: removed=%d err=%v", removed, err)
	}
	if row, ok := s.Get("running"); !ok || row.Result != "running" {
		t.Fatalf("running row after clear: %+v, found=%v", row, ok)
	}
	if removed, err := s.ClearContext(context.Background()); err != nil || removed != 0 {
		t.Fatalf("repeated clear: removed=%d err=%v", removed, err)
	}
}

func TestGetContextDistinguishesMissingAndUnreadableHistory(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	s.Finish(Record{RequestID: "saved", StartedAt: float64(time.Now().Unix()), Result: "success"})
	if _, found, err := s.GetContext(t.Context(), "missing"); err != nil || found {
		t.Fatalf("missing row: found=%v err=%v", found, err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE requests SET payload = ? WHERE request_id = ?", "{", "saved"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.GetContext(t.Context(), "saved"); err == nil || found {
		t.Fatalf("unreadable row: found=%v err=%v", found, err)
	}
}

func TestExportFitsExactBudgetAndReportsSkippedRecords(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	now := float64(time.Now().Unix())
	s.Finish(Record{RequestID: "saved", StartedAt: now, Result: "success"})
	var payload string
	if err := s.db.QueryRow("SELECT payload FROM requests WHERE request_id = 'saved'").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var dst bytes.Buffer
	want := "[" + payload + "]\n"
	result, err := s.Export(t.Context(), &dst, QueryFilters{}, true, len(want))
	if err != nil || result.Count != 1 || result.Truncated || dst.String() != want {
		t.Fatalf("exact size export: result=%+v length=%d err=%v", result, dst.Len(), err)
	}
	s.Finish(Record{RequestID: "unreadable", StartedAt: now + 1, Result: "success"})
	if _, err := s.db.Exec("UPDATE requests SET payload = ? WHERE request_id = 'unreadable'", "{"); err != nil {
		t.Fatal(err)
	}
	dst.Reset()
	result, err = s.Export(t.Context(), &dst, QueryFilters{}, false, 1<<20)
	want = `{"items":[` + payload + `],"total":2,"page":1,"page_size":5000,"truncated":true}` + "\n"
	if err != nil || result.Count != 1 || result.Total != 2 || !result.Truncated || dst.String() != want {
		t.Fatalf("export with skipped row: result=%+v body=%q err=%v", result, dst.String(), err)
	}
}

func TestInterruptedRecoveryRollsBackOnWriteFailure(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	now := float64(time.Now().Unix())
	s.Begin(Record{RequestID: "running", StartedAt: now, Result: "running"})
	s.Finish(Record{RequestID: "delivery", StartedAt: now, Result: "awaiting_delivery", DeliveryState: "awaiting_delivery"})
	if _, err := s.db.Exec(`CREATE TRIGGER reject_delivery_update BEFORE UPDATE ON requests
		WHEN OLD.request_id = 'delivery' BEGIN SELECT RAISE(ABORT, 'fixture write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverInterrupted(); err == nil {
		t.Fatal("expected recovery to fail")
	}
	var running string
	if err := s.db.QueryRow("SELECT result FROM requests WHERE request_id = 'running'").Scan(&running); err != nil || running != "running" {
		t.Fatalf("running row after failed recovery: result=%q err=%v", running, err)
	}
	if active := s.Active(); len(active) != 1 || active[0].RequestID != "running" {
		t.Fatalf("failed recovery changed active records: %+v", active)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_delivery_update"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverInterrupted(); err != nil {
		t.Fatal(err)
	}
	interrupted, _ := s.Get("running")
	delivery, _ := s.Get("delivery")
	if interrupted.Result != "interrupted" || delivery.Result != "cancelled" ||
		delivery.DeliveryState != "expired" || len(s.Active()) != 0 {
		t.Fatalf("recovered running=%+v delivery=%+v", interrupted, delivery)
	}
}

func TestRecoverInterrupted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	s := New(path, true, 7, 1000)
	defer s.Close()
	s.Begin(Record{RequestID: "run1", StartedAt: float64(time.Now().Unix()), Model: "m", Result: "running"})
	s2 := New(path, true, 7, 1000)
	defer s2.Close()
	if r, ok := s2.Get("run1"); !ok || r.Result != "interrupted" {
		t.Fatalf("expected interrupted after reload, got %+v ok=%v", r, ok)
	}
}

func TestHistoryAppliesRetentionOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	now := float64(time.Now().Unix())
	initial := New(path, true, 30, 1000)
	initial.Finish(Record{RequestID: "expired", StartedAt: now - 14*86400, Result: "success"})
	initial.Finish(Record{RequestID: "extra", StartedAt: now - 1, Result: "success"})
	initial.Finish(Record{RequestID: "newest", StartedAt: now, Result: "success"})
	initial.Close()

	withinDays := New(path, true, 7, 1000)
	_, expired := withinDays.Get("expired")
	_, retained := withinDays.Get("extra")
	withinDays.Close()
	if expired || !retained {
		t.Fatalf("age retention on reopen: expired row found=%v, recent row found=%v", expired, retained)
	}

	reopened := New(path, true, 7, 1)
	defer reopened.Close()
	items, total, err := reopened.QueryPage(context.Background(), 1, 10, QueryFilters{})
	if err != nil || total != 1 || len(items) != 1 || items[0].RequestID != "newest" {
		t.Fatalf("reopened history: items=%+v total=%d err=%v", items, total, err)
	}
}

func TestFullHistoryPageSharesFiltersAndHonorsCancellation(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 1000)
	defer s.Close()
	now := float64(time.Now().UnixMilli()) / 1000
	s.Finish(Record{RequestID: "r0", StartedAt: now, Model: "models/gemini", Result: "success", ClientBody: "first"})
	s.Finish(Record{RequestID: "r1", StartedAt: now, Model: "gemini", Result: "success", ClientBody: "second"})
	s.Finish(Record{RequestID: "r2", StartedAt: now, Model: "other", Result: "success"})
	filter := QueryFilters{Model: "gemini", Result: "success"}
	items, total, err := s.QueryPage(context.Background(), 2, 1, filter)
	if err != nil || total != 2 || len(items) != 1 || items[0].RequestID != "r0" || items[0].ClientBody != "first" {
		t.Fatalf("full history page = %#v, total=%d, err=%v", items, total, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := s.QueryPage(ctx, 1, 1, filter); err != context.Canceled {
		t.Fatalf("cancelled full history query returned %v", err)
	}
	if _, err := s.DashboardMetricsContext(ctx, 0, 0, 24, "", ""); err != context.Canceled {
		t.Fatalf("cancelled dashboard query returned %v", err)
	}
}
