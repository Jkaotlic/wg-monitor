//go:build !windows

package actions

import (
	"errors"
	"syscall"
)

// processAlive -- сигнал 0: процесс существует (EPERM -- тоже существует).
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
