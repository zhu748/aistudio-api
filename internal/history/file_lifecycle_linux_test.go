package history

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestHistoryFileRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- prepareHistoryFile(path) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted FIFO as a history database")
		}
	case <-time.After(time.Second):
		// Release a potentially blocked legacy open before declaring failure.
		reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		t.Fatal("history initialization blocked opening a FIFO for writing")
	}
	s := New(path, true, 7, 100)
	defer s.Close()
	if s.enabled || s.db != nil {
		t.Fatal("invalid file should disable persistence")
	}
	s.Begin(Record{RequestID: "local"})
	if rows := s.Active(); len(rows) != 1 || rows[0].RequestID != "local" {
		t.Fatal("memory history unavailable")
	}
}
