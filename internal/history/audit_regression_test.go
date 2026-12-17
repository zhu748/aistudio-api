package history

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestHistoryFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions")
	}
	path := filepath.Join(t.TempDir(), "requests.sqlite3")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	store := New(path, true, 7, 1000)
	defer store.Close()
	store.Finish(Record{RequestID: "req_fixture", StartedAt: float64(time.Now().Unix()), Result: "success"})
	if _, ok := store.Get("req_fixture"); !ok {
		t.Fatal("history database was not opened")
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("history file suffix %q has permissions %04o", suffix, mode)
		}
	}
}

func TestDashboardMetricsConcurrentAccessNoMapRace(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 14, 1000)
	defer store.Close()

	now := float64(time.Now().Unix())
	store.Finish(Record{
		RequestID:  "req-race-1",
		StartedAt:  now,
		Protocol:   "openai",
		Model:      "gemini-3.7-flash",
		AccountID:  "acc-1",
		StatusCode: 200,
		Result:     "success",
		ElapsedMs:  new(120.0),
		Usage:      map[string]any{"totalTokenCount": 42},
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				m, err := store.DashboardMetricsContext(t.Context(), now-3600, now+60, 24, "", "")
				if err != nil {
					t.Errorf("DashboardMetricsContext error: %v", err)
					return
				}
				// A caller must not be able to overwrite the shared active count.
				m.Active = idx
				if m.Active != idx {
					t.Error("shared report")
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestRecoverInterruptedMarksAwaitingDelivery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "history.sqlite3")
	store := New(dbPath, true, 14, 1000)
	now := float64(time.Now().Unix())
	store.Begin(Record{
		RequestID:     "req-awaiting",
		StartedAt:     now,
		Protocol:      "openai",
		Model:         "gemini-3.7-flash",
		Result:        "success",
		StatusCode:    200,
		DeliveryState: "awaiting_delivery",
	})
	store.Finish(Record{
		RequestID:     "req-awaiting",
		StartedAt:     now,
		Protocol:      "openai",
		Model:         "gemini-3.7-flash",
		Result:        "success",
		StatusCode:    200,
		DeliveryState: "awaiting_delivery",
	})
	store.Begin(Record{
		RequestID:     "req-awaiting-only",
		StartedAt:     now,
		Protocol:      "openai",
		Model:         "gemini-3.7-flash",
		Result:        "awaiting_delivery",
		StatusCode:    200,
		DeliveryState: "awaiting_delivery",
	})
	store.Finish(Record{
		RequestID:     "req-awaiting-only",
		StartedAt:     now,
		Protocol:      "openai",
		Model:         "gemini-3.7-flash",
		Result:        "awaiting_delivery",
		StatusCode:    200,
		DeliveryState: "awaiting_delivery",
	})
	store.Close()

	// Reopening calls RecoverInterrupted and must expire awaiting_delivery rows
	// while preserving an already-terminal result (success) and converting
	// result='awaiting_delivery' to 'cancelled'.
	reopened := New(dbPath, true, 14, 1000)
	defer reopened.Close()

	rec, ok := reopened.Get("req-awaiting")
	if !ok {
		t.Fatalf("expected req-awaiting record to exist")
	}
	if rec.DeliveryState != "expired" {
		t.Fatalf("DeliveryState = %q, want expired", rec.DeliveryState)
	}
	if rec.Result != "success" {
		t.Fatalf("Result = %q, want preserved terminal success", rec.Result)
	}

	rec2, ok := reopened.Get("req-awaiting-only")
	if !ok {
		t.Fatalf("expected req-awaiting-only record to exist")
	}
	if rec2.DeliveryState != "expired" || rec2.Result != "cancelled" {
		t.Fatalf("req-awaiting-only = (%q, %q), want (expired, cancelled)", rec2.DeliveryState, rec2.Result)
	}
}

func TestDashboardMetricsCancellationWhileWaiting(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer store.Close()
	if store.db == nil {
		t.Fatal("missing database")
	}
	// Hold the sole connection so a leader stays in flight until cancelled.
	store.db.SetMaxOpenConns(1)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	leader, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := store.DashboardMetricsContext(leader, 0, 0, 24, "", ""); result <- err }()
	deadline := time.Now().Add(3 * time.Second)
	for store.db.Stats().WaitCount == 0 {
		if time.Now().After(deadline) {
			t.Fatal("leader did not reach database")
		}
		time.Sleep(time.Millisecond)
	}
	waiting, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	if _, err := store.DashboardMetricsContext(waiting, 0, 0, 24, "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter: %v", err)
	}
	if n := store.db.Stats().WaitCount; n != 1 {
		t.Fatalf("issued %d identical database queries", n)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	retry, done := context.WithTimeout(t.Context(), 3*time.Second)
	defer done()
	if _, err := store.DashboardMetricsContext(retry, 0, 0, 24, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestDashboardDropsInvalidatedSnapshots(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 14, 1000)
	defer store.Close()

	now := float64(time.Now().Unix())
	store.Finish(Record{RequestID: "r1", StartedAt: now, Result: "success"})
	// Two dashboard windows exercise invalidation of entries that won't
	// necessarily be requested again.
	for _, hours := range []int{24, 48} {
		metrics, err := store.DashboardMetricsContext(t.Context(), 0, 0, hours, "", "")
		if err != nil || metrics.Totals.Requests != 1 {
			t.Fatalf("initial metrics: got %v", err)
		}
	}
	if got := len(store.metricsCache); got != 2 {
		t.Fatalf("fixture: %d cached snapshots, want 2", got)
	}
	store.Finish(Record{RequestID: "r2", StartedAt: now, Result: "success"})
	if got := len(store.metricsCache); got != 0 {
		t.Fatalf("invalidated revisions retain %d unreachable snapshots", got)
	}
	metrics, err := store.DashboardMetricsContext(t.Context(), 0, 0, 24, "", "")
	if err != nil || metrics.Totals.Requests != 2 {
		t.Fatalf("refreshed metrics: got %v", err)
	}
}

func TestClosedHistoryNeverServesCachedMetrics(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 14, 1000)
	t.Cleanup(store.Close)

	store.Finish(Record{RequestID: "r1", StartedAt: float64(time.Now().Unix()), Result: "success"})
	metrics, err := store.DashboardMetricsContext(t.Context(), 0, 0, 24, "", "")
	if err != nil || metrics.Totals.Requests != 1 {
		t.Fatalf("initial metrics: got %v", err)
	}
	store.Close()
	metrics, err = store.DashboardMetricsContext(t.Context(), 0, 0, 24, "", "")
	if err != nil || metrics.Totals.Requests != 0 {
		t.Fatalf("closed history served stale metrics (err=%v)", err)
	}
}
