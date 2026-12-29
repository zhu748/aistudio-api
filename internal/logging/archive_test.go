package logging

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestLogArchiveDescendingQueryAcrossBlocks(t *testing.T) {
	// Exercise both a block split inside a long JSON line and a final line
	// from a legacy file with no newline terminator.
	long := strings.Repeat("Xc", 1<<17)
	middle, err := json.Marshal(Entry{Message: long})
	if err != nil {
		t.Fatal(err)
	}
	for _, pad := range []string{"", "\n", strings.Repeat("\n", 1<<16)} {
		dir := t.TempDir()
		if err := StartArchive(dir); err != nil {
			t.Fatal(err)
		}
		input := "{\"message\":\"old\"}\ninvalid\n" + string(middle) + "\r\n" +
			"{\"message\":\"new\"}" + pad
		if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), []byte(input), 0600); err != nil {
			StopArchive()
			t.Fatal(err)
		}
		result, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "desc", "", "", "", "", 1, 3, false)
		StopArchive()
		var messages []string
		for _, row := range result.Entries {
			messages = append(messages, row.Message)
		}
		if err != nil || result.Total != 3 || !slices.Equal(messages, []string{"new", long, "old"}) {
			t.Fatalf("archive query with %d padding bytes read %d of %d rows: %v", len(pad), len(messages), result.Total, err)
		}
	}
}

func TestLogArchiveScanClearsOmittedFields(t *testing.T) {
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	input := "{\"level\":\"ERROR\",\"request_id\":\"fixture\",\"message\":\"first\"}\n{\"message\":\"second\"}\n"
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := QueryArchivePageWithPositions(t.Context(), "ERROR", "", "desc", "", "fixture", "", "", 1, 10, false)
	if err != nil || result.Total != 1 || len(result.Entries) != 1 || result.Entries[0].Message != "first" {
		t.Fatalf("archive filter returned %+v, total=%d, err=%v", result.Entries, result.Total, err)
	}
}

func TestLogArchiveScanStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := strings.NewReader("{\"message\":\"first\"}\n{\"message\":\"second\"}\n")
	var messages []string
	err := scanArchiveLines(ctx, rows, func(line []byte, _ int64) {
		var row Entry
		if decodeArchiveLine(line, &row) {
			messages = append(messages, row.Message)
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || len(messages) != 1 || messages[0] != "first" {
		t.Fatalf("cancelled archive scan: messages=%v err=%v", messages, err)
	}
}

func TestLogArchivePersistRotateAndQuery(t *testing.T) {
	dir := t.TempDir()
	SetLevel("DEBUG")
	Clear()
	if err := StartArchive(dir); err != nil {
		t.Fatalf("StartArchive: %v", err)
	}
	defer StopArchive()

	WithContext("INFO", "test.archive", "req_1", "gemini-3.8-flash", "acc_a", "archive entry one")
	WithContext("WARNING", "test.archive", "req_2", "gemini-3.8-flash", "acc_b", "archive entry two")

	// Trigger rotation and write a third entry into the new active archive file.
	std.archiveMu.Lock()
	std.rotateArchiveLocked()
	std.archiveMu.Unlock()

	WithContext("ERROR", "test.archive", "req_3", "gemini-4-argon", "acc_a", "archive entry three")

	// Verify rotated backup exists on disk.
	if _, err := os.Stat(filepath.Join(dir, archiveFileName+".1")); err != nil {
		t.Fatalf("expected rotated archive file .1 to exist: %v", err)
	}

	removed, cleared := ClearWithCursor()
	Info("test.archive", "new ring entry")
	delta, current := QuerySinceSeq(cleared.Seq-int64(removed), "INFO", "", "", "", "", "")
	if removed != 3 || cleared.Size != 0 || cleared.Seq <= 0 || cleared.ClearedThrough != cleared.Seq {
		t.Fatalf("clear receipt: removed=%d cursor=%+v", removed, cleared)
	}
	if len(delta) != 1 || current.Size != 1 || delta[0].RingSeq != current.Seq ||
		current.ClearedThrough != cleared.Seq || current.ID != cleared.ID {
		t.Fatalf("post-clear delta: rows=%+v cursor=%+v", delta, current)
	}

	// Clearing the ring must not hide archived rows across a rotation.
	all, err := QueryArchivePageWithPositions(t.Context(), "INFO", "archive entry", "desc", "", "", "", "", 1, 10, false)
	if err != nil || all.Source != "archive" || all.Total != 3 || len(all.Entries) != 3 {
		t.Fatalf("archive after clear: %+v err=%v", all, err)
	}
	if all.Entries[0].RequestID != "req_3" || all.Entries[2].RequestID != "req_1" {
		t.Fatalf("expected desc order [req_3 .. req_1], got %+v", all.Entries)
	}
	page, err := QueryArchivePageWithPositions(t.Context(), "INFO", "archive entry", "desc", "", "", "", "", 2, 1, false)
	if err != nil || page.Total != all.Total || len(page.Entries) != 1 || page.Entries[0].RequestID != "req_2" {
		t.Fatalf("second archive page: %+v err=%v", page, err)
	}

	// Filtering by level=ERROR and account_id=acc_a.
	filtered, err := QueryArchivePageWithPositions(t.Context(), "ERROR", "", "asc", "", "", "", "acc_a", 1, 10, false)
	if err != nil || filtered.Total != 1 || len(filtered.Entries) != 1 || filtered.Entries[0].RequestID != "req_3" {
		t.Fatalf("filtered archive mismatch: %+v err=%v", filtered, err)
	}
}

func TestLogCursorAfterRingWrap(t *testing.T) {
	ring := newLogger(4)
	for seq := int64(1); seq <= 6; seq++ {
		ring.seq = seq
		ring.pushLocked(Entry{RingSeq: seq})
	}
	for cursor, want := range map[int64][]int64{0: {3, 4, 5, 6}, 3: {4, 5, 6}, 5: {6}, 6: nil, 7: nil} {
		rows := ring.snapshotSinceLocked(cursor)
		if len(rows) != len(want) {
			t.Fatalf("after %d: got %d rows, want %d", cursor, len(rows), len(want))
		}
		for i, seq := range want {
			if rows[i].RingSeq != seq {
				t.Fatalf("after %d: row %d has sequence %d, want %d", cursor, i, rows[i].RingSeq, seq)
			}
		}
	}
}

func TestScanArchiveLinesRetainsOffsetsAcrossLongRows(t *testing.T) {
	rows := []string{
		"{\"message\":\"old\"}\n",
		"{\"message\":\"" + strings.Repeat("x", 1<<17) + "\"}\r\n",
		"{\"message\":\"" + strings.Repeat("y", 1<<17) + "\"}",
	}
	var offset int64
	var index int
	err := scanArchiveLines(t.Context(), strings.NewReader(strings.Join(rows, "")), func(line []byte, at int64) {
		if index >= len(rows) || at != offset || string(line) != rows[index] {
			t.Fatalf("row %d: offset %d (want %d), length %d", index, at, offset, len(line))
		}
		offset += int64(len(line))
		index++
	})
	if err != nil || index != len(rows) {
		t.Fatalf("scan returned %d rows: %v", index, err)
	}
}

type cancelArchiveReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelArchiveReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestScanArchiveLinesCancelsDuringLongRow(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader := strings.NewReader(strings.Repeat("x", 1<<20))
	err := scanArchiveLines(ctx, cancelArchiveReader{Reader: reader, cancel: cancel}, func([]byte, int64) {
		t.Fatal("called handler after cancellation during a long row")
	})
	if !errors.Is(err, context.Canceled) || reader.Len() != (1<<20)-(64<<10) {
		t.Fatalf("scan error=%v, %d bytes remained", err, reader.Len())
	}
}

func TestArchiveReadTracksOpenWriterAcrossRenames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("renaming an open file is not portable to Windows")
	}
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	std.appendArchive(Entry{Message: "first"})
	check := func(total int, partial bool) {
		t.Helper()
		page, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", "", "", "", 1, 10, false)
		if err != nil || page.Total != total || len(page.Entries) != total || page.Partial != partial || page.Dropped != 0 {
			t.Fatalf("want total=%d partial=%v; got %+v err=%v", total, partial, page, err)
		}
	}
	active := filepath.Join(dir, archiveFileName)
	other := active + ".saved"
	if err := os.Rename(active, other); err != nil {
		t.Fatal(err)
	}
	check(0, true)
	if err := os.WriteFile(active, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	std.appendArchive(Entry{Message: "second"})
	check(0, true) // Same name but not the file receiving writes.
	if err := os.Rename(other, active+".1"); err != nil {
		t.Fatal(err)
	}
	check(2, false)
	// Simulate seeing the writer in two slots during a rename.
	if err := os.Link(active+".1", active+".2"); err == nil {
		check(2, false)
	}
}

func TestArchiveCriticalLevelAndCancellation(t *testing.T) {
	fillAuditRing(t, 0, 5000)
	if err := StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	for _, level := range []string{"critical", "ERROR", "FATAL"} {
		Log(level, "fixture", "level %s", level)
	}
	read := func(ctx context.Context) (ArchivePage, error) {
		return QueryArchivePageWithPositions(ctx, "FATAL", "", "asc", "", "", "", "", 1, 2, false)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := read(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled archive query: %v", err)
	}
	page, err := read(t.Context())
	if err != nil || page.Total != 2 || len(page.Entries) != 2 || page.Entries[0].Level != "CRITICAL" ||
		page.Entries[1].Level != "CRITICAL" || page.Entries[1].Message != "level FATAL" {
		t.Fatalf("critical rows: %+v err=%v", page, err)
	}
}
