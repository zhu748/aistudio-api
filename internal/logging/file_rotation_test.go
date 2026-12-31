package logging

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func startRelativeFileLog(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
	if err := StartFileLogging("."); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopFileLogging)
	t.Chdir(t.TempDir())
}

func TestFileLogRotationPreservesOlderBackupsPastGap(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, fileLogName)
	if err := os.WriteFile(base, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".3", []byte("oldest\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	startRelativeFileLog(t, dir)
	if st, err := os.Stat(base); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0o600) {
		t.Errorf("log permission after reopening: %v, %v", st, err)
	}
	std.fileMu.Lock()
	std.fileSize = fileLogMaxBytes
	std.fileMu.Unlock()
	Info("test", "next")
	for path, want := range map[string]string{base + ".1": "old\n", base + ".3": "oldest\n"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Errorf("%s = %q, %v; want %q", path, data, err, want)
		}
	}
	if data, err := os.ReadFile(base); err != nil || !strings.Contains(string(data), "next") {
		t.Fatalf("new active file = %q, %v", data, err)
	}
}

func TestFileLoggingSeparatesUnterminatedPreviousLine(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, fileLogName)
	if err := os.WriteFile(base, []byte("previous line"), 0o600); err != nil {
		t.Fatal(err)
	}
	startRelativeFileLog(t, dir)
	Info("test", "next line")
	data, err := os.ReadFile(base)
	if err != nil || !strings.HasPrefix(string(data), "previous line\n") || !strings.HasSuffix(string(data), "test: next line\n") {
		t.Fatalf("reopened log = %q, %v", data, err)
	}
}
