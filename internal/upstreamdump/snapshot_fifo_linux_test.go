package upstreamdump

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestSpecialSnapshotFileDoesNotBlockPreview(t *testing.T) {
	dir := useSnapshotDir(t)

	const id = "req_fifo"
	fifo := filepath.Join(dir, id+successSuffix)
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+errorSuffix), []byte(`{"upstream":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		_, ok := ReadPreview(id)
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected regular fallback snapshot")
		}
	case <-time.After(time.Second):
		// Unblock an old reader before ending the test.
		if f, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
			select {
			case <-done:
			case <-time.After(time.Second):
			}
		}
		t.Fatal("preview blocked while opening a named pipe")
	}
	if stats, err := Stats(context.Background()); err != nil || stats.Success != 0 || stats.Errors != 1 {
		t.Fatalf("inventory counted unreadable entries: %v, %v", stats, err)
	}
}

func TestSnapshotInventoryAndDownloadsUseSameRoot(t *testing.T) {
	dir := useSnapshotDir(t)
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("subdir", filepath.Join(dir, "req_subdir"+errorSuffix)); err != nil {
		t.Fatal(err)
	}
	if stats, err := Stats(context.Background()); err != nil || stats != (Inventory{}) {
		t.Fatalf("directory symlink counted as a downloadable snapshot: %v, %v", stats, err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "req_external"+errorSuffix)); err != nil {
		t.Fatal(err)
	}
	if _, err := Stats(context.Background()); err == nil {
		t.Fatal("inventory followed a link outside its root")
	}
	if file, err := OpenFile("req_external"); err == nil {
		file.Close()
		t.Fatal("download opened a link outside its root")
	}
}
