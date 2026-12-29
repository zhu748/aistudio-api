package proxybridge

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestFindBinaryRejectsExecutableFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-program")
	if err := syscall.Mkfifo(path, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AISTUDIO_PROXY_BRIDGE_BIN", path)
	if isExecutableFile(path) || findBinary() == path {
		t.Fatal("a named pipe is not a runnable program")
	}
}
