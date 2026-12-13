//go:build aistudio_native && (amd64 || arm64)

package api

import (
	"os"
	"syscall"

	"aistudioapi"
	"aistudioapi/internal/nativeupdate"
)

func init() {
	nativeUI = aistudioapi.NativeConsole
	if os.Getenv(nativeupdate.ControlEnv) == "1" {
		// Never pass the supervisor channel or lifetime lock to child tools.
		syscall.CloseOnExec(3)
		syscall.CloseOnExec(4)
	}
}
