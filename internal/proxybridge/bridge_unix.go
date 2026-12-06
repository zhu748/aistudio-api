//go:build !windows

package proxybridge

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func configureCmdProcAttr(cmd *exec.Cmd) {
	// Own process group: Ctrl+C in a terminal must not kill the bridge before
	// graceful shutdown drains in-flight requests.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func signalTerminate(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	// Terminate the child's process group when possible, falling back to pid.
	if err := syscall.Kill(-proc.Pid, syscall.SIGTERM); err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return proc.Signal(syscall.SIGTERM)
}

func forceKill(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	if err := syscall.Kill(-proc.Pid, syscall.SIGKILL); err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return proc.Kill()
}

// processAlive probes a pid without signaling it; undecidable (EPERM) means alive.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}
