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
	done := make(chan *Store, 1)
	go func() { done <- New(path, true, 7, 100) }()
	select {
	case s := <-done:
		defer s.Close()
		if s.enabled || s.db != nil {
			t.Fatal("invalid file should disable persistence")
		}
		s.Begin(Record{RequestID: "local"})
		if rows := s.Active(); len(rows) != 1 || rows[0].RequestID != "local" {
			t.Fatal("memory history unavailable")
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
}
