package history

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestActiveAndCancelledClearDuringBlockedFinish(t *testing.T) {
	store := New(filepath.Join(t.TempDir(), "history.sqlite3"), true, 7, 1000)
	defer store.Close()
	store.db.SetMaxOpenConns(1)
	start := float64(time.Now().Unix())
	record := Record{RequestID: "current", StartedAt: start, Result: "running"}
	store.Begin(record)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan struct{})
	defer func() {
		_ = conn.Close()
		<-finished
	}()
	waitCount := store.db.Stats().WaitCount
	go func() {
		record.Result = "success"
		store.Finish(record)
		close(finished)
	}()
	deadline := time.After(3 * time.Second)
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for store.db.Stats().WaitCount == waitCount {
		select {
		case <-deadline:
			t.Fatal("finish did not wait for SQLite")
		case <-poll.C:
		}
	}
	active := make(chan []Record, 1)
	go func() { active <- store.Active() }()
	select {
	case records := <-active:
		if len(records) != 1 || records[0].RequestID != "current" || records[0].Result != "running" {
			t.Errorf("uncommitted finish changed active records: %+v", records)
		}
	case <-time.After(200 * time.Millisecond):
		t.Error("active listing waited for a SQLite write")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	cleared := make(chan error, 1)
	go func() { _, err := store.ClearContext(ctx); cleared <- err }()
	select {
	case err := <-cleared:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("clear returned %v, want deadline exceeded", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Error("cancelled clear waited for a SQLite write")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-finished
	if records := store.Active(); len(records) != 0 {
		t.Errorf("completed finish remained active: %+v", records)
	}
	if rec, ok, err := store.GetContext(t.Context(), record.RequestID); err != nil || !ok || rec.Result != "success" {
		t.Errorf("finished result missing: %+v, %v, %v", rec, ok, err)
	}
}

func BenchmarkActiveDuringHistoryWrites(b *testing.B) {
	store := New(filepath.Join(b.TempDir(), "history.sqlite3"), true, 7, 1000)
	b.Cleanup(store.Close)
	if store.db == nil {
		b.Fatal("missing database")
	}
	start := float64(time.Now().Unix())
	store.Begin(Record{RequestID: "active", StartedAt: start, Result: "running"})
	record := Record{RequestID: "writer", StartedAt: start, Result: "success", ClientBody: strings.Repeat("x", 64<<10)}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				store.Finish(record)
			}
		}
	}()
	b.Cleanup(func() { close(stop); <-done })
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if records := store.Active(); len(records) != 1 || records[0].RequestID != "active" {
				b.Errorf("unexpected active rows: %d", len(records))
			}
		}
	})
	b.StopTimer()
}
