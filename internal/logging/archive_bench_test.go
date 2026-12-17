package logging

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkArchiveDescendingFirstPage(b *testing.B) {
	benchmarkArchiveDescending(b, 1)
}

func BenchmarkArchiveDescendingUncached(b *testing.B) {
	// End of page 6 is beyond the shallow archive index's cache depth.
	benchmarkArchiveDescending(b, 6)
}

func benchmarkArchiveDescending(b *testing.B, page int) {
	dir := b.TempDir()
	if err := StartArchive(dir); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(StopArchive)
	const count = 50000
	entry := []byte("{\"ts\":\"2026-01-01 10:00:00\",\"level\":\"INFO\",\"name\":\"requests\",\"message\":\"generation complete\"}\n")
	data := bytes.Repeat(entry, count)
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), data, 0600); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		result, err := QueryArchivePageWithPositions(b.Context(), "INFO", "", "desc", "", "", "", "", page, 100, false)
		if err != nil || len(result.Entries) != 100 || result.Total != count {
			b.Fatalf("archive returned %d rows out of %d: %v", len(result.Entries), result.Total, err)
		}
	}
}

func BenchmarkScanLongArchiveLines(b *testing.B) {
	const count = 20
	line := "{\"message\":\"" + strings.Repeat("x", 256<<10) + "\"}\n"
	data := strings.Repeat(line, count)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		var scanned int
		err := scanArchiveLines(b.Context(), strings.NewReader(data), func(line []byte, _ int64) {
			scanned += len(line)
		})
		if err != nil || scanned != len(data) {
			b.Fatalf("scanned %d bytes: %v", scanned, err)
		}
	}
}

func BenchmarkArchiveFirstPageWithAppends(b *testing.B) {
	dir := b.TempDir()
	const count = 50000
	line := []byte("{\"ts_ms\":1,\"level\":\"INFO\",\"category\":\"model\",\"message\":\"generation complete\"}\n")
	if err := os.WriteFile(filepath.Join(dir, archiveFileName), bytes.Repeat(line, count), 0600); err != nil {
		b.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(StopArchive)
	query := func() ([]Entry, int) {
		b.Helper()
		result, err := QueryArchivePageWithPositions(b.Context(), "INFO", "", "desc", "model", "", "", "", 1, 100, false)
		if err != nil || len(result.Entries) != 100 {
			b.Fatalf("archive returned %d rows out of %d: %v", len(result.Entries), result.Total, err)
		}
		return result.Entries, result.Total
	}
	query() // warm the same page which each append invalidates
	b.ReportAllocs()
	n := count
	for b.Loop() {
		n++
		std.appendArchive(Entry{TSMs: int64(n), Level: "INFO", Category: "model", Message: "new entry"})
		rows, total := query()
		if total != n || rows[0].TSMs != int64(n) {
			b.Fatalf("latest append is missing: first timestamp %d, total %d", rows[0].TSMs, total)
		}
	}
}

func BenchmarkArchiveRequestLookup(b *testing.B) {
	dir := b.TempDir()
	const requests = 3000
	var data bytes.Buffer
	for i := range requests {
		for j := range 6 {
			fmt.Fprintf(&data, "{\"ts_ms\":%d,\"level\":\"INFO\",\"category\":\"model\",\"request_id\":\"req_%024x\",\"message\":\"generation stage %d\"}\n", i*6+j, i, j)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), data.Bytes(), 0600); err != nil {
		b.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(StopArchive)
	b.SetBytes(int64(data.Len()))
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		// Opening a different request each time exercises a cold filter.
		id := fmt.Sprintf("req_%024x", i%requests)
		result, err := QueryArchivePageWithPositions(b.Context(), "DEBUG", "", "asc", "model", id, "", "", 1, 100, false)
		if err != nil || len(result.Entries) != 6 || result.Total != 6 || result.Entries[0].RequestID != id {
			b.Fatalf("archive returned %d rows out of %d: %v", len(result.Entries), result.Total, err)
		}
		i++
	}
}

// The sixth page bypasses the shallow index, so even repeated searches
// for the same keyword pay for scanning the same input.
func BenchmarkArchiveTextSearch(b *testing.B) {
	dir := b.TempDir()
	const count = 18000
	var data bytes.Buffer
	for i := range count {
		message := "Request completed 正常"
		if i%100 == 0 {
			message = "Gateway timeOut 超时"
		}
		fmt.Fprintf(&data, `{"ts_ms":%d,"level":"INFO","name":"service","category":"model","request_id":"req_%024x","message":"%s"}`+"\n", i, i, message)
	}
	if err := os.WriteFile(filepath.Join(dir, archiveFileName+".1"), data.Bytes(), 0600); err != nil {
		b.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(StopArchive)
	for _, tc := range []struct {
		search string
		total  int
	}{
		{"missing", 0}, {"timeout", count / 100}, {"超时", count / 100},
		{"completed", count - count/100}, {"info", count},
	} {
		b.Run(tc.search, func(b *testing.B) {
			b.SetBytes(int64(data.Len()))
			b.ReportAllocs()
			for b.Loop() {
				result, err := QueryArchivePageWithPositions(b.Context(), "INFO", tc.search, "desc", "model", "", "", "", 6, 100, false)
				if err != nil || result.Total != tc.total || len(result.Entries) != min(100, max(0, result.Total-500)) {
					b.Fatalf("search %q: got %d rows out of %d: %v", tc.search, len(result.Entries), result.Total, err)
				}
			}
		})
	}
}
