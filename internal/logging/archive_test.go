package logging

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogArchiveScanStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := strings.NewReader("{\"message\":\"first\"}\n{\"message\":\"second\"}\n")
	var messages []string
	err := scanJSONLFile(ctx, rows, func(row Entry) {
		messages = append(messages, row.Message)
		cancel()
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

	// QueryArchive must still return all 3 archived entries across active + rotated files in desc order.
	entries, total, _ := QueryArchive("INFO", "archive entry", "desc", "", "", "", "", 1, 10)
	if total != 3 || len(entries) != 3 {
		t.Fatalf("expected 3 archived entries after ring clear, got total=%d len=%d", total, len(entries))
	}
	if entries[0].RequestID != "req_3" || entries[2].RequestID != "req_1" {
		t.Fatalf("expected desc order [req_3 .. req_1], got %q .. %q", entries[0].RequestID, entries[2].RequestID)
	}

	// Filtering by level=ERROR and account_id=acc_a.
	errEntries, errTotal, _ := QueryArchive("ERROR", "", "asc", "", "", "", "acc_a", 1, 10)
	if errTotal != 1 || len(errEntries) != 1 || errEntries[0].RequestID != "req_3" {
		t.Fatalf("filtered archive mismatch: total=%d entries=%+v", errTotal, errEntries)
	}
}

func TestLogCursorAfterRingWrap(t *testing.T) {
	ring := &Logger{capacity: 4}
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
