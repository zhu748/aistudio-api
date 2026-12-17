package logging

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
)

// Exercise real partial writes without changing the file limit of the test runner.
func TestArchiveShortWrites(t *testing.T) {
	const child = "AISTUDIO_TEST_LIMIT_ARCHIVE"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestArchiveShortWrites$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("limited writer: %v\n%s", err, out)
		}
		return
	}

	signal.Ignore(syscall.SIGXFSZ)
	var prior syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &prior); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	path := filepath.Join(dir, archiveFileName)
	entry := Entry{Level: "INFO", Message: "interrupted"}
	row := func(e Entry) string {
		t.Helper()
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return string(line) + "\n"
	}
	limited := func(extra int) {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		limit := prior
		limit.Cur = uint64(st.Size()) + uint64(extra)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		std.appendArchive(entry)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &prior); err != nil {
			t.Fatal(err)
		}
	}

	first := Entry{Level: "INFO", Message: "first"}
	next := Entry{Level: "INFO", Message: "next"}
	limited(0) // No bytes, so no extra newline before the first good row.
	std.appendArchive(first)
	limited(40)
	limited(0) // Still no space for a separator.
	limited(1) // Only the separator fits; do not repeat it.
	limited(40)
	page, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", "", "", "", 1, 10, false)
	if err != nil || page.Total != 1 || page.Dropped != 5 {
		t.Fatalf("before recovery: %+v err=%v", page, err)
	}
	std.appendArchive(next)
	limited(len(row(entry)) - 1) // Valid JSON, missing only the newline.
	std.appendArchive(next)

	fragment := row(entry)[:40] + "\n"
	want := row(first) + fragment + fragment + row(next) + row(entry) + row(next)
	if got, err := os.ReadFile(path); err != nil || string(got) != want || std.archiveSize != int64(len(want)) {
		t.Errorf("archive=%q size=%d err=%v; want %q", got, std.archiveSize, err, want)
	}
	page, err = QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", "", "", "", 1, 10, false)
	if err != nil || page.Total != 4 || len(page.Entries) != 4 || page.Dropped != 6 ||
		page.Entries[1].Message != next.Message || page.Entries[2].Message != entry.Message || page.Entries[3].Message != next.Message {
		t.Fatalf("after recovery: %+v err=%v", page, err)
	}

	// Only the separator tips the next good row over the 5 MiB limit.
	// The old fragment must rotate as-is; the new file must start with JSON.
	StopArchive()
	pad := archiveMaxFileBytes - 40 - len(row(next))
	if err := os.WriteFile(path, bytes.Repeat([]byte{'\n'}, pad), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	limited(40)
	std.appendArchive(next)
	if got, err := os.ReadFile(path); err != nil || string(got) != row(next) || ArchiveDropped() != 1 {
		t.Errorf("rotated archive: size=%d dropped=%d err=%v", len(got), ArchiveDropped(), err)
	}
	if st, err := os.Stat(path + ".1"); err != nil || st.Size() != int64(pad+40) {
		t.Errorf("rotated backup: %v err=%v", st, err)
	}
}
