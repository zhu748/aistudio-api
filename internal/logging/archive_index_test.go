package logging

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestArchiveIndexTracksAppendRotationAndFilters(t *testing.T) {
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	path := filepath.Join(dir, archiveFileName)
	appendEntry := func(message string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(`{"ts":"2026-01-01 10:00:00","level":"INFO","name":"requests","message":"` + message + `"}` + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(order, search string, page, total int, want string) {
		t.Helper()
		rows, n, _, err := QueryArchiveContext(t.Context(), "INFO", search, order, "", "", "", "", page, 1)
		if err != nil || n != total || len(rows) != 1 || rows[0].Message != want {
			t.Fatalf("rows=%v total=%d err=%v want=%s", rows, n, err, want)
		}
	}
	appendEntry("first")
	check("desc", "", 1, 1, "first")
	check("desc", "", 1, 1, "first")
	appendEntry("second")
	check("desc", "", 1, 2, "second")
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendEntry("third")
	check("desc", "", 1, 3, "third")
	check("desc", "", 2, 3, "second")
	check("asc", "", 1, 3, "first")
	check("desc", "first", 1, 1, "first")
}

// A growing archive may have been externally rewritten, or may have ended
// midway through a record. In either case the shallow page must be rebuilt.
func TestArchivePageAfterNonAppendGrowth(t *testing.T) {
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	path := filepath.Join(dir, archiveFileName)
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(search string, want ...string) {
		t.Helper()
		rows, total, _, err := QueryArchiveContext(t.Context(), "INFO", search, "desc", "", "", "", "", 1, 10)
		var got []string
		for _, row := range rows {
			got = append(got, row.Message)
		}
		if err != nil || total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("search %q: rows=%q total=%d err=%v want=%q", search, got, total, err, want)
		}
	}
	const old = "{\"level\":\"INFO\",\"message\":\"old\"}\n"
	const newRow = "{\"level\":\"INFO\",\"message\":\"new\"}\n"
	const tail = "{\"level\":\"INFO\",\"message\":\"tail\"}\n"
	write(old)
	check("old", "old")
	check("", "old")
	write(newRow + tail)
	check("old")
	check("", "tail", "new")

	// Keep the cached prefix intact, but stop inside the next record.
	partial := newRow + tail[:len(tail)-3]
	write(newRow + tail + partial)
	check("", "new", "tail", "new")
	write(newRow + tail + partial + tail[len(tail)-3:])
	check("", "tail", "new", "tail", "new")
}

func TestArchiveAppendAndRotationWithConcurrentReaders(t *testing.T) {
	if err := StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	var wg sync.WaitGroup
	const rows = 300
	appendEntry := func(i int) {
		std.appendArchive(Entry{TSMs: int64(i), Level: "INFO", Message: "fixture"})
	}
	appendEntry(1)
	wg.Go(func() {
		for i := 2; i <= rows; i++ {
			if i == rows/2 {
				std.archiveMu.Lock()
				std.rotateArchiveLocked()
				std.archiveMu.Unlock()
			}
			appendEntry(i)
		}
	})
	for range 8 {
		wg.Go(func() {
			for range 24 {
				items, total, _, err := QueryArchiveContext(t.Context(), "INFO", "", "desc", "", "", "", "", 1, 3)
				if err != nil || total < 1 || total > rows || len(items) != min(total, 3) {
					t.Errorf("archive snapshot: items=%d total=%d err=%v", len(items), total, err)
					return
				}
				for i, item := range items {
					if item.TSMs != int64(total-i) {
						t.Errorf("archive snapshot at row %d: stamp=%d total=%d", i, item.TSMs, total)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	items, total, _, err := QueryArchiveContext(t.Context(), "INFO", "", "desc", "", "", "", "", 1, 1)
	if err != nil || total != rows || len(items) != 1 || items[0].TSMs != rows {
		t.Fatalf("final snapshot: items=%v total=%d err=%v", items, total, err)
	}
}
