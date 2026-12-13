package history

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The first select is either waiting for a worker or waiting for a scan.
// Signal after the reader chose its window, without timing the scheduler.
type windowContext struct {
	context.Context
	once  sync.Once
	ready chan struct{}
}

func (c *windowContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.ready) })
	return c.Context.Done()
}

func startWindowRead(t *testing.T, ctx context.Context, s *Store) func() (int, error) {
	t.Helper()
	c := &windowContext{Context: ctx, ready: make(chan struct{})}
	done := make(chan struct{})
	var count int
	var err error
	go func() {
		defer close(done)
		var m map[string]any
		m, err = s.DashboardMetricsContext(c, 0, 0, 24, "", "")
		if err == nil {
			count = m["totals"].(map[string]any)["requests"].(int)
		}
	}()
	select {
	case <-c.ready:
	case <-done:
		t.Fatalf("read returned before it queued: %d, %v", count, err)
	case <-time.After(3 * time.Second):
		t.Fatal("read did not queue")
	}
	return func() (int, error) {
		t.Helper()
		select {
		case <-done:
			return count, err
		case <-time.After(3 * time.Second):
			t.Fatal("window read stuck")
			return 0, nil
		}
	}
}

func blockedDashboard(t *testing.T) *Store {
	t.Helper()
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	t.Cleanup(s.Close)
	if s.db == nil {
		t.Fatal("history unavailable")
	}
	for range cap(s.metricsGate) {
		s.metricsGate <- struct{}{}
	}
	return s
}

func TestDashboardWaiterDoesNotCachePreWriteWindow(t *testing.T) {
	s := blockedDashboard(t)
	first := startWindowRead(t, t.Context(), s)
	waiter := startWindowRead(t, t.Context(), s)
	time.Sleep(3 * time.Millisecond) // strictly after both millisecond window ends
	s.Finish(Record{RequestID: "new", StartedAt: float64(time.Now().UnixMilli()) / 1000, Result: "success"})
	<-s.metricsGate
	if n, err := first(); err != nil || n != 0 {
		t.Fatalf("initial window: %d, %v", n, err)
	}
	if _, err := waiter(); err != nil {
		t.Fatal(err)
	}
	// A waiter used to recompute with its old end but the new revision,
	// hiding the finished row from all following readers for 15 seconds.
	for range 2 {
		got, err := s.DashboardMetrics(0, 0, 24, "", "")
		if err != nil || got["totals"].(map[string]any)["requests"] != 1 {
			t.Fatalf("newly committed row missing: %v, %v", got["totals"], err)
		}
	}
}

func TestDashboardNewRevisionWaitsForFreshWindow(t *testing.T) {
	s := blockedDashboard(t)
	first := startWindowRead(t, t.Context(), s)
	time.Sleep(3 * time.Millisecond)
	s.Finish(Record{RequestID: "new", StartedAt: float64(time.Now().UnixMilli()) / 1000, Result: "success"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	abandoned := startWindowRead(t, ctx, s)
	late := startWindowRead(t, t.Context(), s)
	s.mu.RLock()
	pending := len(s.metricsPending)
	s.mu.RUnlock()
	if pending != 1 {
		t.Errorf("same window queued %d scans across writes", pending)
	}
	cancel()
	if _, err := abandoned(); !errors.Is(err, context.Canceled) {
		t.Errorf("queued cancellation: %v", err)
	}
	<-s.metricsGate
	if n, err := first(); err != nil || n != 0 {
		t.Fatalf("initial window: %d, %v", n, err)
	}
	if n, err := late(); err != nil || n != 1 {
		t.Fatalf("post-write window: %d, %v", n, err)
	}
}

// An old leader finishing after a clear must neither publish to its
// waiters nor erase a fresh scan registered for the same window.
func TestDashboardClearDetachesPendingWindow(t *testing.T) {
	s := blockedDashboard(t)
	s.Finish(Record{RequestID: "old", StartedAt: float64(time.Now().Unix() - 1), Result: "error"})
	old := startWindowRead(t, t.Context(), s)
	waiter := startWindowRead(t, t.Context(), s)
	if n, err := s.ClearContext(t.Context()); n != 1 || err != nil {
		t.Fatalf("clear: %d, %v", n, err)
	}
	time.Sleep(3 * time.Millisecond)
	s.Finish(Record{RequestID: "new", StartedAt: float64(time.Now().UnixMilli()) / 1000, Result: "success"})
	fresh := startWindowRead(t, t.Context(), s)
	<-s.metricsGate
	if n, err := old(); n != 0 || err != nil {
		t.Fatalf("old window: %d, %v", n, err)
	}
	if n, err := fresh(); n != 1 || err != nil {
		t.Fatalf("new scan: %d, %v", n, err)
	}
	if n, err := waiter(); n != 1 || err != nil {
		t.Fatalf("waiter reused detached scan: %d, %v", n, err)
	}
}
