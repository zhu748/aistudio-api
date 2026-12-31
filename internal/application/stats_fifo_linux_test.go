package application

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestStatsIgnoreFIFOSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.json")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// An old loader waits for this writer and consumes its counters.
	written := make(chan error, 1)
	go func() { written <- os.WriteFile(path, []byte(`{"unexpected":{"requests":5}}`), 0600) }()
	stats := NewStats(path, true, "UTC")
	stats.Load()

	// Allow the writer to finish if Load correctly ignored the pipe.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if len(stats.Snapshot()) != 0 {
		t.Fatal("loaded counters from a named pipe")
	}
	stats.Record("local", "success", nil, "")
	if err := stats.Save(); err == nil {
		t.Fatal("overwrote stats pipe on save")
	}
	if info, err := os.Stat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("named pipe was replaced")
	}
}
