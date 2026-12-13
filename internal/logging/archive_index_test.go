package logging

import (
	"os"
	"path/filepath"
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
