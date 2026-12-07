//go:build windows

package proxybridge

import (
	"os"
	"os/exec"
)

func configureCmdProcAttr(cmd *exec.Cmd) {}

func signalTerminate(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Kill()
}

func forceKill(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	return proc.Kill()
}

// processAlive conservatively treats unknown PIDs as alive on Windows so
// orphan sweeping only ever under-deletes.
func processAlive(pid int) bool {
	return pid > 0
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
