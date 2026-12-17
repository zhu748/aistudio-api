package logging

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMemoryAndArchiveUseDifferentBoundedMessageWindows(t *testing.T) {
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	msg := strings.Repeat("测", 9000) + "END-STORAGE-MARKER"
	WithContext("INFO", "requests", "req_longmessage", "", "", "%s", msg)
	live, _ := RecentSnapshot("INFO", 1, "", "desc", "model", "req_longmessage", "", "")
	page, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "desc", "model", "req_longmessage", "", "", 1, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	archive := page.Entries
	if len(live) != 1 || len(archive) != 1 || !strings.HasPrefix(live[0].Message, strings.Repeat("测", 2048)) || utf8.RuneCountInString(live[0].Message) > 2120 || utf8.RuneCountInString(archive[0].Message) != 8192 {
		t.Fatal("diagnostics not clipped by Unicode character separately for ring and archive")
	}
	if !utf8.ValidString(live[0].Message) || !utf8.ValidString(archive[0].Message) || strings.Contains(live[0].Message, "END-STORAGE-MARKER") || strings.Contains(archive[0].Message, "END-STORAGE-MARKER") {
		t.Fatal("window split a multibyte string or retained its tail")
	}
}

func TestArchiveWriteFailureIsCounted(t *testing.T) {
	if err := StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	std.archiveMu.Lock()
	err := std.archiveFile.Close()
	std.archiveMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	std.appendArchive(Entry{Level: "INFO", Message: "fixture"})
	if ArchiveDropped() != 1 {
		t.Fatalf("dropped archive records = %d, want 1", ArchiveDropped())
	}
}
