package history

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFinishedIndexMigratesExistingHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	legacy, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = legacy.Close() })
	if _, err := legacy.Exec(requestsSchema); err != nil {
		t.Fatal(err)
	}
	now := float64(time.Now().Unix())
	body := strings.Repeat("client request\n", 1024)
	record := Record{
		RequestID: "previous", StartedAt: now, Model: "models/gemini", AccountID: "__unknown__",
		Result: "success", StatusCode: 200, Protocol: "openai", IsStream: true, ClientBody: body,
		AccountName: "Legacy account", ElapsedMs: new(200.0), Attempts: []Attempt{{StatusCode: 429}, {StatusCode: 200}},
		Usage: map[string]any{"total_tokens": 25},
	}
	if _, err := legacy.Exec("INSERT INTO requests VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		record.RequestID, now, record.Model, record.AccountID, "", record.Result, record.StatusCode, record.encodePayload()); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec("INSERT INTO requests VALUES ('corrupt', ?, '', '', '', 'error', 500, '{')", now); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		store := New(path, true, 7, 1000)
		t.Cleanup(store.Close)
		filter := QueryFilters{AccountID: "__unknown__", Protocol: "openai", Search: "Legacy", Retried: true, MinElapsed: 100}
		items, total, err := store.encodedSummaryPage(t.Context(), 1, 50, filter)
		if err != nil || len(items) != 1 || total != 1 || strings.Contains(string(items[0]), "client request") {
			t.Fatalf("migrated summary: count=%d total=%d err=%v", len(items), total, err)
		}
		details, total, err := store.QueryPage(t.Context(), 1, 50, filter)
		if err != nil || len(details) != 1 || total != 1 || details[0].ClientBody != body {
			t.Fatalf("migrated detail: count=%d total=%d err=%v", len(details), total, err)
		}
		metrics, err := store.scanMetrics(t.Context(), now-1, now+1, "", "")
		if err != nil || metrics.Totals.Requests != 2 ||
			metrics.Totals.TotalTokens != 25 {
			t.Fatalf("migrated metrics: %v, %v", metrics, err)
		}
		store.Close()
	}
}

func TestFinishedIndexTracksReplaceUpdateAndClear(t *testing.T) {
	store := newTestHistory(t, 7, 1000)
	now := float64(time.Now().Unix())
	record := Record{RequestID: "fixture", StartedAt: now, Result: "success", StatusCode: 200}
	check := func(result string, want int) {
		t.Helper()
		items, total, err := store.encodedSummaryPage(t.Context(), 1, 50, QueryFilters{Result: result})
		if err != nil || len(items) != want || total != want {
			t.Fatalf("summary with result %q: count=%d total=%d err=%v", result, len(items), total, err)
		}
	}
	record.ProducerResult = "success"
	record.DeliveryState = "awaiting_delivery"
	store.Finish(record)
	check("success", 1)
	if err := store.SyncResumeReceipt(record.RequestID, 499, nil, "expired"); err != nil {
		t.Fatal(err)
	}
	check("success", 0)
	check("cancelled", 1)
	record.ProducerResult, record.DeliveryState = "", ""
	record.Result = "running"
	store.Begin(record)
	check("", 0)
	record.Result = "success"
	store.Finish(record)
	check("success", 1)
	if deleted, err := store.ClearContext(t.Context()); err != nil || deleted != 1 {
		t.Fatalf("clear: count=%d err=%v", deleted, err)
	}
	check("", 0)
}

func TestBrokenReceiptPreservesLegacyProducerOutcome(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	const id = "legacy"
	s.Finish(Record{RequestID: id, StartedAt: float64(time.Now().Unix()), Result: "success", StatusCode: 200})
	if err := s.SyncResumeReceipt(id, 502, new(42.5), "broken"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetContext(t.Context(), id)
	if err != nil || !ok || got.Result != "success" || got.StatusCode != 502 || got.DeliveryState != "broken" ||
		got.FirstByteMs == nil || *got.FirstByteMs != 42.5 {
		t.Fatalf("broken delivery receipt: %+v, found=%v err=%v", got, ok, err)
	}
}

func TestResumeReceiptPreservesFirstByteAndRespectsClear(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	r := Record{RequestID: "pending", StartedAt: float64(time.Now().Unix()), FirstByteMs: new(0.0),
		Result: "awaiting_delivery", ProducerResult: "error", DeliveryState: "awaiting_delivery"}
	s.Finish(r)
	receive := func() {
		t.Helper()
		if err := s.SyncResumeReceipt(r.RequestID, 502, new(42.5), "delivered"); err != nil {
			t.Fatal(err)
		}
	}
	receive()
	got, ok, err := s.GetContext(t.Context(), r.RequestID)
	if err != nil || !ok || got.Result != "error" || got.StatusCode != 502 || got.DeliveryState != "delivered" ||
		got.FirstByteMs == nil || *got.FirstByteMs != 0 {
		t.Fatalf("delivered error: %+v, found=%v err=%v", got, ok, err)
	}
	if n, err := s.ClearContext(t.Context()); err != nil || n != 1 {
		t.Fatalf("clear: count=%d err=%v", n, err)
	}
	receive()
	if _, found, err := s.GetContext(t.Context(), r.RequestID); err != nil || found {
		t.Fatalf("after late receipt: found=%v err=%v", found, err)
	}
}

func TestHistorySummariesExposeDeliveryState(t *testing.T) {
	s := newTestHistory(t, 7, 1000)
	now := float64(time.Now().Unix())
	rec := Record{RequestID: "req_delivery", StartedAt: now, Result: "success", StatusCode: 200}
	check := func(want any) {
		t.Helper()
		encoded, err := json.Marshal(rec.Summary())
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		fromRecord, has := fields["delivery_state"]
		if !has || fromRecord != want {
			t.Fatalf("Record.Summary delivery state = %v (present %v), want %v", fromRecord, has, want)
		}
		items, count, err := s.encodedSummaryPage(t.Context(), 1, 10, QueryFilters{})
		if err != nil || count != 1 || len(items) != 1 {
			t.Fatalf("summary: len=%d count=%d err=%v", len(items), count, err)
		}
		var summary map[string]any
		if err := json.Unmarshal(items[0], &summary); err != nil {
			t.Fatal(err)
		}
		got, has := summary["delivery_state"]
		if !has || got != want || summary["result"] != "success" {
			t.Fatalf("delivery summary = %+v, want delivery_state %v and success", summary, want)
		}
	}
	s.Finish(rec)
	check(nil)
	rec.DeliveryState = "awaiting_delivery"
	s.Finish(rec)
	check("awaiting_delivery")
	if err := s.SyncResumeReceipt(rec.RequestID, 200, nil, "delivered"); err != nil {
		t.Fatal(err)
	}
	rec.DeliveryState = "delivered"
	check("delivered")
}

func TestDashboardCountsExpiredReceiptAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	s := New(path, true, 7, 1000)
	t.Cleanup(s.Close)
	now := float64(time.Now().Unix() - 1)
	s.Finish(Record{RequestID: "pending", StartedAt: now, Result: "success",
		ProducerResult: "success", DeliveryState: "awaiting_delivery"})
	check := func(want int) {
		t.Helper()
		stats, err := s.DashboardMetricsContext(t.Context(), 0, 0, 24, "", "")
		if err != nil || stats.Totals.Requests != want {
			t.Fatalf("final metrics: %v, %v", stats, err)
		}
	}
	check(0)
	s.Close()
	s = New(path, true, 7, 1000)
	t.Cleanup(s.Close)
	check(1)
	if r, ok := s.Get("pending"); !ok || r.DeliveryState != "expired" || r.Result != "cancelled" {
		t.Fatalf("missing expiry on restart: %+v", r)
	}
}
