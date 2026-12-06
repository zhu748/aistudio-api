package history

import (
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
		ElapsedMs:  120,
		Usage:      map[string]any{"totalTokenCount": 42},
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				m, err := store.DashboardMetrics(now-3600, now+60, 24, "", "")
				if err != nil {
					t.Errorf("DashboardMetrics error: %v", err)
					return
				}
				// Mutate returned map concurrently to verify callers receive isolated copies.
				m["caller_mut"] = idx
				_ = m["summary"]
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
