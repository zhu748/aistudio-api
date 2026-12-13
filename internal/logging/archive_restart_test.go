package logging

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLogArchiveRestartSeparatesUnterminatedTail(t *testing.T) {
	for _, tc := range []struct {
		name, file, input string
		want              []string
	}{
		{"legacy line without terminator", pythonArchiveName, `{"level":"INFO","message":"legacy"}`, []string{"legacy", "next"}},
		{"interrupted record", archiveFileName, "{\"level\":\"INFO\",\"message\":\"previous\"}\n{\"level\":", []string{"previous", "next"}},
		{"already terminated", archiveFileName, "{\"level\":\"INFO\",\"message\":\"previous\"}\n", []string{"previous", "next"}},
		{"empty archive", archiveFileName, "", []string{"next"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, tc.file)
			// The existing startup contract also restores owner-read access.
			if err := os.WriteFile(file, []byte(tc.input), 0o200); err != nil {
				t.Fatal(err)
			}
			if err := StartArchive(dir); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(StopArchive)
			if err := StartArchive(dir); err != nil {
				t.Fatal(err)
			}
			wantBytes := tc.input
			if wantBytes != "" && !strings.HasSuffix(wantBytes, "\n") {
				wantBytes += "\n"
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != wantBytes {
				t.Fatalf("reopened file is %q, err=%v; want %q", got, err, wantBytes)
			}
			if std.archiveSize != int64(len(wantBytes)) {
				t.Fatalf("archive size=%d, want %d", std.archiveSize, len(wantBytes))
			}
			std.appendArchive(Entry{Level: "INFO", Message: "next", TSMs: 1})

			rows, total, _, err := QueryArchiveContext(t.Context(), "INFO", "", "asc", "", "", "", "", 1, 10)
			got := make([]string, 0, len(rows))
			for _, row := range rows {
				got = append(got, row.Message)
			}
			if err != nil || total != len(tc.want) || !slices.Equal(got, tc.want) {
				t.Fatalf("archive after first append: rows=%q total=%d err=%v; want %q", got, total, err, tc.want)
			}
		})
	}
}
