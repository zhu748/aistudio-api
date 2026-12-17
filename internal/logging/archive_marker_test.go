package logging

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func markedPage(t *testing.T, page int) ArchivePage {
	t.Helper()
	got, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "desc", "", "", "", "", page, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestArchivePositionsFollowOnlyTheOpenWriter(t *testing.T) {
	dir := t.TempDir()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	e := Entry{Level: "INFO", TSMs: 8, RequestID: "same", Message: "identical"}
	for range 500 {
		std.appendArchive(e)
	}
	old := markedPage(t, 1)
	if len(old.Positions) != 100 {
		t.Fatalf("markers: %d", len(old.Positions))
	}
	seen := map[string]bool{}
	for _, pos := range old.Positions {
		raw, err := base64.RawURLEncoding.DecodeString(pos)
		if err != nil || len(raw) != 16 || seen[pos] {
			t.Fatal("duplicate or malformed marker")
		}
		seen[pos] = true
	}
	for range 7 {
		std.appendArchive(e)
	}
	plain, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "desc", "", "", "", "", 1, 100, false)
	if err != nil || plain.Positions != nil {
		t.Fatal("default read produced marks", err)
	}
	next := markedPage(t, 1)
	if !reflect.DeepEqual(plain.Entries, next.Entries) || len(next.Positions) != 100 || !slices.Equal(old.Positions[:93], next.Positions[7:]) {
		t.Fatal("a verified extension changed an old position or page")
	}
	second := markedPage(t, 2)
	if len(second.Positions) != 100 || !slices.Equal(old.Positions[93:], second.Positions[:7]) {
		t.Fatal("lost marks across pages")
	}
	if deep := markedPage(t, 6); len(deep.Entries) != 7 || deep.Positions != nil {
		t.Fatal("unexpected deep page")
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	reopened := markedPage(t, 1)
	if len(reopened.Positions) != 100 || reopened.Positions[7] == old.Positions[0] {
		t.Fatal("reopened writer reused a position")
	}
	std.archiveMu.Lock()
	ok := std.rotateArchiveLocked()
	std.archiveMu.Unlock()
	if !ok {
		t.Fatal("rotation failed")
	}
	if page := markedPage(t, 1); page.Total != 507 || page.Positions != nil {
		t.Fatal("marked a backup")
	}
	std.appendArchive(e)
	mixed := markedPage(t, 1)
	if len(mixed.Positions) != 100 || mixed.Positions[0] == "" || slices.Contains(reopened.Positions, mixed.Positions[0]) || strings.Join(mixed.Positions[1:], "") != "" {
		t.Fatal("mistook an identical backup row for a writer row")
	}
	std.appendArchive(Entry{SigMeta: map[string]any{"invalid": make(chan int)}})
	if page := markedPage(t, 1); page.Positions != nil || page.Dropped == 0 {
		t.Fatal("marked after a failed write")
	}
}

func TestArchivePositionsRequireContinuity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, archiveFileName)
	line := []byte("{\"ts_ms\":1,\"level\":\"INFO\",\"message\":\"same\"}\n")
	initial := bytes.Repeat(line, 4)
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(initial)
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	mark := func() string {
		t.Helper()
		page := markedPage(t, 1)
		if len(page.Positions) != page.Total || page.Total < 4 {
			t.Fatal("expected a shallow page")
		}
		return page.Positions[page.Total-1]
	}
	first := mark()
	// Truncate and rewrite a different row of exactly the same length.
	// The target, writer handle, file size and byte offset are unchanged.
	write(append(bytes.Clone(initial[:3*len(line)]), bytes.Replace(line, []byte("same"), []byte("next"), 1)...))
	stamp := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	second := mark()
	if first == second {
		t.Fatal("stale mark after a same-size rewrite")
	}
	write(initial)
	std.appendArchive(Entry{Level: "INFO", TSMs: 5, Message: "newest"})
	if mark() == second {
		t.Fatal("stale mark after a failed prefix verification")
	}
	write(line)
	if page := markedPage(t, 1); len(page.Entries) != 1 || page.Positions != nil {
		t.Fatal("marked externally truncated archive")
	}
}

func TestArchivePositionsConcurrentReadsAndAppends(t *testing.T) {
	if err := StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	appendEntry := func(i int) { std.appendArchive(Entry{TSMs: int64(i), Level: "INFO", Message: "sample"}) }
	appendEntry(1)
	initial := markedPage(t, 1)
	if len(initial.Positions) != 1 {
		t.Fatal("expected position")
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 2; i <= 99; i++ {
			appendEntry(i)
		}
	})
	for range 6 {
		wg.Go(func() {
			for range 10 {
				page := markedPage(t, 1)
				if len(page.Positions) != page.Total || page.Total < 1 || page.Positions[page.Total-1] != initial.Positions[0] {
					t.Errorf("lost or misaligned position on %d-row page", page.Total)
					return
				}
			}
		})
	}
	wg.Wait()
}
