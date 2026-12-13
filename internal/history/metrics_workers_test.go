package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestDashboardMetricsKeepsSQLiteCapacityForOtherOperations(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer s.Close()
	if s.db == nil {
		t.Fatal("missing database")
	}

	// Hold the four connections to model a busy database without depending
	// on machine speed or generating a large real request history.
	var held []*sql.Conn
	for range 4 {
		conn, err := s.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		held = append(held, conn)
	}

	const readers = 12
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	out := make(chan error, readers)
	before := s.db.Stats().WaitCount
	for i := range readers {
		wg.Go(func() {
			_, err := s.DashboardMetricsContext(ctx, 0, 0, 24, fmt.Sprint(i), "")
			out <- err
		})
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for {
		s.mu.RLock()
		pending := len(s.metricsPending)
		s.mu.RUnlock()
		if pending == readers && s.db.Stats().WaitCount-before >= 2 {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("readers did not queue")
		case <-poll.C:
		}
	}
	// Give the admitted calls time to reach database/sql. Calls outside
	// the aggregation gate must remain cancellable without queuing there.
	time.Sleep(50 * time.Millisecond)
	cancel()
	wg.Wait()
	for range readers {
		if err := <-out; !errors.Is(err, context.Canceled) {
			t.Fatalf("queued request returned %v, want cancelled", err)
		}
	}
	if got := s.db.Stats().WaitCount - before; got != 2 {
		t.Errorf("%d statistics requests queued in SQLite, want exactly 2", got)
	}
	s.mu.RLock()
	pending := len(s.metricsPending)
	s.mu.RUnlock()
	if pending != 0 {
		t.Errorf("%d cancelled flights retained", pending)
	}
	if err := held[0].Close(); err != nil {
		t.Fatal(err)
	}
	nextCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if _, err := s.DashboardMetricsContext(nextCtx, 0, 0, 24, "0", ""); err != nil {
		t.Fatalf("history aggregation did not recover after cancellations: %v", err)
	}
}
