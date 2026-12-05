//go:build unix

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

func openBackendUpdatePendingFile(path string) (*os.File, error) {
	// Apply both checks at open time in case the pending path changed since Lstat.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
