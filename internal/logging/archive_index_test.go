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
		result, err := QueryArchivePageWithPositions(t.Context(), "INFO", search, order, "", "", "", "", page, 1, false)
		if err != nil || result.Total != total || len(result.Entries) != 1 || result.Entries[0].Message != want {
			t.Fatalf("rows=%v total=%d err=%v want=%s", result.Entries, result.Total, err, want)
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

func TestArchiveTinyFirstReadCoversFullIndexDepth(t *testing.T) {
	if err := StartArchive(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	for i := range 501 {
		std.appendArchive(Entry{Level: "INFO", TSMs: int64(i), Message: "中Key Ⱥ Σς"})
	}
	for _, page := range []int{1, 500, 501, 2} {
		result, err := QueryArchivePageWithPositions(t.Context(), "INFO", "中key ⱥ σς", "desc", "", "", "", "", page, 1, false)
		if err != nil || result.Total != 501 || len(result.Entries) != 1 || result.Entries[0].TSMs != int64(501-page) {
			t.Fatalf("page %d: rows=%v total=%d err=%v", page, result.Entries, result.Total, err)
		}
	}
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
		result, err := QueryArchivePageWithPositions(t.Context(), "INFO", search, "desc", "", "", "", "", 1, 10, false)
		var got []string
		for _, row := range result.Entries {
			got = append(got, row.Message)
		}
		if err != nil || result.Total != len(want) || !slices.Equal(got, want) {
			t.Fatalf("search %q: rows=%q total=%d err=%v want=%q", search, got, result.Total, err, want)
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
	// Pair each success with a failed write. A snapshot may fall between the
	// two, but must not include failures from later than its pinned file sizes.
	unencodable := Entry{SigMeta: map[string]any{"invalid": make(chan int)}}
	appendEntry := func(i int) {
		std.appendArchive(Entry{TSMs: int64(i), Level: "INFO", Message: "fixture"})
		std.appendArchive(unencodable)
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
				page, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "desc", "", "", "", "", 1, 3, false)
				items, total := page.Entries, page.Total
				if page.Source != "archive" || page.Dropped < int64(total-1) || page.Dropped > int64(total) {
					t.Errorf("archive snapshot source=%q dropped=%d total=%d err=%v", page.Source, page.Dropped, total, err)
					return
				}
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
	result, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "desc", "", "", "", "", 1, 1, false)
	if err != nil || result.Total != rows || len(result.Entries) != 1 || result.Entries[0].TSMs != rows {
		t.Fatalf("final snapshot: items=%v total=%d err=%v", result.Entries, result.Total, err)
	}
}

func TestArchiveExactFiltersPreserveJSONSemantics(t *testing.T) {
	dir := t.TempDir()
	// Legacy archives can use JSON escapes for both keys and values. A
	// literal in another field (or an overwritten field) isn't a match.
	data := `{"request_id":"req_1","account_id":"甲","model":"models/one","message":"plain"}
{"request_\u0069d":"req_\u0031","account_id":"\u7532","model":"o\u006ee","message":"escaped"}
{"request_id":"other","message":"req_1 甲 one"}
{"request_id":"req_1","request_id":"second","message":"overwritten"}
{"request_id":"req_1","message":false}
` + "{\"request_id\":\"req_\xff\",\"message\":\"repaired\"}\n"
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	for _, tc := range []struct {
		id, model, account string
		want               []string
	}{
		{"req_1", "", "", []string{"plain", "escaped"}},
		{"", "models/one", "", []string{"plain", "escaped"}},
		{"", "", "甲", []string{"plain", "escaped"}},
		{"req_1", "one", "other", nil},
		{"req_\ufffd", "", "", []string{"repaired"}},
	} {
		result, err := QueryArchivePageWithPositions(t.Context(), "ALL", "", "asc", "", tc.id, tc.model, tc.account, 1, 100, false)
		var got []string
		for _, row := range result.Entries {
			got = append(got, row.Message)
		}
		if err != nil || result.Total != len(tc.want) || !slices.Equal(got, tc.want) {
			t.Errorf("filter %+v: got %q total=%d err=%v", tc, got, result.Total, err)
		}
	}
}

func TestArchiveSearchPreservesDecodedFields(t *testing.T) {
	dir := t.TempDir()
	// The set of fields searched is smaller than the raw JSON. Include
	// an escaped value, a duplicate key, non-ASCII case mappings and
	// an invalid UTF-8 byte repaired by encoding/json.
	data := `{"ts_ms":1,"message":"timEout"}
{"ts_ms":2,"name":"time\u004fut"}
{"ts_ms":3,"stage":"TIMEOUT","stage":"new"}
{"ts_ms":4,"sig_meta":{"message":"timeout"}}
{"ts_ms":5,"time":"timeout","message":"中Key Ⱥ Σς"}
{"ts_ms":6,"request_id":"timeout","message":123}
{"ts_ms":7,"account_id":"İstanbul"}
` + "{\"ts_ms\":8,\"message\":\"invalid\xff\"}\n"
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
	for _, tc := range []struct {
		search string
		want   []int64
	}{
		{" TIMEOUT ", []int64{1, 2}}, {"message", nil}, {"中Key ⱥ σς", []int64{5}},
		{"istanbul", []int64{7}}, {"invalid�", []int64{8}},
	} {
		result, err := QueryArchivePageWithPositions(t.Context(), "ALL", tc.search, "asc", "", "", "", "", 1, 10, false)
		var got []int64
		for _, row := range result.Entries {
			got = append(got, row.TSMs)
		}
		if err != nil || result.Total != len(tc.want) || !slices.Equal(got, tc.want) {
			t.Errorf("search %q: got %v total=%d err=%v want=%v", tc.search, got, result.Total, err, tc.want)
		}
	}
}
