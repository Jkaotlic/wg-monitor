//go:build linux || darwin

package actions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func lockSelfUpdate() (*os.File, error) {
	if err := os.MkdirAll(selfUpdateStateDir, 0o700); err != nil {
		return nil, fmt.Errorf("self_update: create update state directory: %w", err)
	}
	path := filepath.Join(selfUpdateStateDir, "self-update.lock")
	// Keep the lock file in place so every process locks the same inode.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("self_update: open update lock: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errors.New("self_update: another update is already in progress")
		}
		return nil, fmt.Errorf("self_update: acquire update lock: %w", err)
	}
	return f, nil
}
