package upstreamdump

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSnapshotRetentionAndInventory(t *testing.T) {
	dir := t.TempDir()
	oldDir := Dir()
	SetDir(dir)
	t.Cleanup(func() { SetDir(oldDir) })
	now := time.Now()
	for _, tc := range []struct {
		name string
		size int
		at   time.Time
	}{
		{"req_success.upstream.ok.json", 4, now.Add(-20 * 24 * time.Hour)},
		{"req_success_old.upstream.ok.json", 4, now.Add(-30 * 24 * time.Hour)},
		{"req_error_expired.upstream.json", 1, now.Add(-8 * 24 * time.Hour)},
		{"req_error_large.upstream.json", 11, now},
		{"req_error_a.upstream.json", 3, now.Add(-time.Hour)},
		{"req_error_b.upstream.json", 3, now.Add(-time.Hour)},
		{"other.json", 3, now},
		{".upstream-pending.tmp", 7, now},
		{"bad.name.upstream.json", 7, now},
	} {
		path := filepath.Join(dir, tc.name)
		if err := os.WriteFile(path, make([]byte, tc.size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, tc.at, tc.at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "not_a_file.upstream.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	pruneSnapshots(dir, 1, 1, 7, 10)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]bool, len(entries))
	for _, entry := range entries {
		got[entry.Name()] = true
	}
	for _, name := range []string{"req_success.upstream.ok.json", "req_error_b.upstream.json", "other.json", ".upstream-pending.tmp", "bad.name.upstream.json", "not_a_file.upstream.json"} {
		if !got[name] {
			t.Errorf("expected %s retained", name)
		}
		delete(got, name)
	}
	if len(got) != 0 {
		t.Errorf("unexpected files retained: %v", got)
	}
	if stats, err := Stats(context.Background()); err != nil || stats != (Inventory{Success: 1, Errors: 1, Bytes: 7}) {
		t.Errorf("stats after pruning: %v, %v", stats, err)
	}
	if removed := Clear("success"); removed["success"] != 1 || removed["error"] != 0 {
		t.Errorf("success-only clear removed: %v", removed)
	}
	if removed := Clear("all"); removed["success"] != 0 || removed["error"] != 1 {
		t.Errorf("remaining clear removed: %v", removed)
	}
}

func TestSnapshotInventoryConcurrentChanges(t *testing.T) {
	dir := t.TempDir()
	oldDir := Dir()
	SetDir(dir)
	t.Cleanup(func() { SetDir(oldDir) })
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			for i := range 20 {
				status := 200
				if i%2 == 0 {
					status = 500
				}
				exchange := Exchange{RequestID: fmt.Sprintf("req_%d_%d", worker, i), Status: status, URL: "https://example.test/GenerateContent", Body: "[]"}
				if Save(exchange, 5) == "" {
					t.Error("failed to write a snapshot")
				}
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			Prune(5)
			Clear("success")
		}
	})
	wg.Go(func() {
		for range 80 {
			stats, err := Stats(context.Background())
			if err != nil || stats.Bytes < int64(stats.Success+stats.Errors) || stats.Errors > 40 {
				t.Errorf("concurrent inventory: %v, %v", stats, err)
			}
		}
	})
	wg.Wait()
	Prune(5)
	if stats, err := Stats(context.Background()); err != nil || stats.Success > 5 || stats.Errors != 40 {
		t.Errorf("inventory after concurrent writes: %v, %v", stats, err)
	}
}

func TestSnapshotInventoryBatchBoundaries(t *testing.T) {
	oldDir := Dir()
	t.Cleanup(func() { SetDir(oldDir) })
	SetDir("")
	if got, err := Stats(context.Background()); got != (Inventory{}) || err != nil {
		t.Fatalf("unconfigured snapshot directory: %v, %v", got, err)
	}
	dir := t.TempDir()
	SetDir(dir)
	for _, n := range []int{0, 127, 128, 129, 2011} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			for _, name := range []string{"other.json", "bad.name.upstream.json", ".upstream-pending.tmp"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("ignored"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Join(dir, "nested.upstream.ok.json"), 0o700); err != nil {
				t.Fatal(err)
			}
			for i := range n {
				suffix := errorSuffix
				if i%2 == 0 {
					suffix = successSuffix
				}
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("req_%d%s", i, suffix)), []byte("ok"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want := Inventory{Success: (n + 1) / 2, Errors: n / 2, Bytes: int64(n) * 2}
			if got, err := Stats(context.Background()); err != nil || got != want {
				t.Fatalf("stats: %v, %v; want %v", got, err, want)
			}
		})
	}
}

type inventoryInfoEntry struct {
	os.DirEntry
	info func() (os.FileInfo, error)
}

func (e inventoryInfoEntry) Info() (os.FileInfo, error) { return e.info() }

func TestSnapshotInventoryRejectsPartialResults(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "one"+errorSuffix), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("inventory fixture: %d entries, %v", len(entries), err)
	}
	entry := entries[0]
	t.Run("cancel while measuring metadata", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		readCalls, infoCalls := 0, 0
		countedEntry := inventoryInfoEntry{entry, func() (os.FileInfo, error) {
			infoCalls++
			cancel()
			return entry.Info()
		}}
		got, err := readInventory(ctx, dir, func(n int) ([]os.DirEntry, error) {
			readCalls++
			if n != inventoryBatchSize || readCalls > 1 {
				t.Fatalf("unexpected read batch %d facing limit %d", readCalls, n)
			}
			return []os.DirEntry{countedEntry, countedEntry}, nil
		})
		if got != (Inventory{}) || !errors.Is(err, context.Canceled) || readCalls != 1 || infoCalls != 1 {
			t.Fatalf("canceled scan: %v, %v; reads: %d, metadata: %d", got, err, readCalls, infoCalls)
		}
	})
	t.Run("read failure after a successful batch", func(t *testing.T) {
		first := true
		got, err := readInventory(context.Background(), dir, func(n int) ([]os.DirEntry, error) {
			if first {
				first = false
				return entries, nil
			}
			return nil, io.ErrUnexpectedEOF
		})
		if got != (Inventory{}) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("partly readable directory: %v, %v", got, err)
		}
	})
	t.Run("regular file removed during enumeration", func(t *testing.T) {
		missing := inventoryInfoEntry{entry, func() (os.FileInfo, error) { return nil, os.ErrNotExist }}
		got, err := readInventory(context.Background(), dir, func(n int) ([]os.DirEntry, error) {
			return []os.DirEntry{missing, entry}, io.EOF
		})
		if got != (Inventory{Errors: 1, Bytes: 4}) || err != nil {
			t.Fatalf("removed file counted: %v, %v", got, err)
		}
	})
	t.Run("unreadable file", func(t *testing.T) {
		unreadable := inventoryInfoEntry{entry, func() (os.FileInfo, error) { return nil, os.ErrPermission }}
		got, err := readInventory(context.Background(), dir, func(n int) ([]os.DirEntry, error) {
			return []os.DirEntry{entry, unreadable}, io.EOF
		})
		if got != (Inventory{}) || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("partly readable directory: %v, %v", got, err)
		}
	})
}
