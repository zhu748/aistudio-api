package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func BenchmarkArchiveDescendingFirstPage(b *testing.B) {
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
		rows, total, _, err := QueryArchiveContext(b.Context(), "INFO", "", "desc", "", "", "", "", 1, 100)
		if err != nil || len(rows) != 100 || total != count {
			b.Fatalf("archive returned %d rows out of %d: %v", len(rows), total, err)
		}
	}
}
