package logging

import (
	"encoding/json"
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

			result, err := QueryArchivePageWithPositions(t.Context(), "INFO", "", "asc", "", "", "", "", 1, 10, false)
			got := make([]string, 0, len(result.Entries))
			for _, row := range result.Entries {
				got = append(got, row.Message)
			}
			if err != nil || result.Total != len(tc.want) || !slices.Equal(got, tc.want) {
				t.Fatalf("archive after first append: rows=%q total=%d err=%v; want %q", got, result.Total, err, tc.want)
			}
		})
	}
}

func TestArchiveRotationPreservesBackupsPastGap(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, archiveFileName)
	const old = "{\"message\":\"previous\"}\n"
	for _, suffix := range []string{"", ".5"} {
		if err := os.WriteFile(base+suffix, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(base+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	defer StopArchive()
	next := Entry{Message: "next"}
	line, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	// Force a rotation while the first backup slot is blocked.
	std.archiveMu.Lock()
	std.archiveSize = archiveMaxFileBytes
	std.archiveMu.Unlock()
	std.appendArchive(next)
	if ArchiveDropped() != 1 {
		t.Fatal("rotation past a non-file backup slot should fail")
	}
	if err := os.Remove(base + ".1"); err != nil {
		t.Fatal(err)
	}
	std.appendArchive(next)
	for path, want := range map[string]string{base: string(line) + "\n", base + ".1": old, base + ".5": old} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("%s = %q, err=%v, want %q", path, got, err, want)
		}
	}
	if ArchiveDropped() != 1 || std.archiveSize != int64(len(line)+1) {
		t.Errorf("recovered archive: dropped=%d size=%d", ArchiveDropped(), std.archiveSize)
	}
}
