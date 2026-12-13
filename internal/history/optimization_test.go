package history

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

func TestWave3DZeroAttemptCountNotClampedToOne(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 100)
	t.Cleanup(store.Close)

	now := float64(time.Now().Unix())
	finishedAt := now + 0.05
	rec := Record{
		RequestID:  "req_zero_attempts",
		StartedAt:  now,
		FinishedAt: &finishedAt,
		Model:      "gemini-2.5-flash",
		Protocol:   "openai",
		Result:     "error",
		StatusCode: 413,
		ElapsedMs:  new(50.0),
		Error:      "Request body exceeds configured limit",
		Attempts:   []Attempt{},
	}

	if got := rec.Summary().AttemptCount; got != 0 {
		t.Fatalf("Record.Summary().AttemptCount = %v, want 0", got)
	}

	store.Begin(rec)
	store.Finish(rec)

	items, total, err := store.QuerySummaries(context.Background(), 1, 20, QueryFilters{})
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("QuerySummaries err=%v total=%d items=%d", err, total, len(items))
	}
	var summary struct {
		AttemptCount int `json:"attempt_count"`
	}
	if err := json.Unmarshal(items[0], &summary); err != nil {
		t.Fatal(err)
	}
	if summary.AttemptCount != 0 {
		t.Fatalf("QuerySummaries attempt_count = %d, want 0", summary.AttemptCount)
	}

	metrics, err := store.Metrics(now-60, now+60, "", "")
	if err != nil {
		t.Fatal(err)
	}
	totals := metrics["totals"].(map[string]any)
	if got := totals["attempts"]; got != 0 {
		t.Fatalf("Metrics totals[attempts] = %v, want 0", got)
	}
}
