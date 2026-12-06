package history

import (
	"database/sql"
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
		AccountName: "Legacy account", ElapsedMs: 200, Attempts: []Attempt{{StatusCode: 429}, {StatusCode: 200}},
		Usage: map[string]any{"total_tokens": 25},
	}
	if _, err := legacy.Exec("INSERT INTO requests VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		record.RequestID, now, record.Model, record.AccountID, "", record.Result, record.StatusCode, (&Store{}).payload(record)); err != nil {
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
		retried := true
		filter := QueryFilters{AccountID: "__unknown__", Protocol: "openai", Search: "Legacy", Retried: &retried, MinElapsed: 100}
		items, total, err := store.QuerySummaries(t.Context(), 1, 50, filter)
		if err != nil || len(items) != 1 || total != 1 || strings.Contains(string(items[0]), "client request") {
			t.Fatalf("migrated summary: count=%d total=%d err=%v", len(items), total, err)
		}
		details, total, err := store.QueryPage(t.Context(), 1, 50, filter)
		if err != nil || len(details) != 1 || total != 1 || details[0].ClientBody != body {
			t.Fatalf("migrated detail: count=%d total=%d err=%v", len(details), total, err)
		}
		metrics, err := store.Metrics(now-1, now+1, "", "")
		if err != nil || metrics["totals"].(map[string]any)["requests"] != 2 ||
			metrics["totals"].(map[string]any)["total_tokens"] != 25 {
			t.Fatalf("migrated metrics: %v, %v", metrics, err)
		}
		store.Close()
	}
}

func TestFinishedIndexTracksReplaceUpdateAndClear(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "requests.sqlite3"), true, 7, 1000)
	defer store.Close()
	now := float64(time.Now().Unix())
	record := Record{RequestID: "fixture", StartedAt: now, Result: "success", StatusCode: 200}
	check := func(result string, want int) {
		t.Helper()
		items, total, err := store.QuerySummaries(t.Context(), 1, 50, QueryFilters{Result: result})
		if err != nil || len(items) != want || total != want {
			t.Fatalf("summary with result %q: count=%d total=%d err=%v", result, len(items), total, err)
		}
	}
	store.Finish(record)
	check("success", 1)
	store.UpdateDelivery(record.RequestID, "cancelled", 499, nil, "expired")
	check("success", 0)
	check("cancelled", 1)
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
