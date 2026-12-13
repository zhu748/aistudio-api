package upstreamdump

import (
	"fmt"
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
	if stats := Stats(); stats["success"] != 1 || stats["error"] != 1 || stats["bytes"] != 7 {
		t.Errorf("stats after pruning: %v", stats)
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
			_ = Stats()
		}
	})
	wg.Wait()
	Prune(5)
	if stats := Stats(); stats["success"].(int) > 5 || stats["error"] != 40 {
		t.Errorf("inventory after concurrent writes: %v", stats)
	}
}
