//go:build !linux && !darwin

package actions

import (
	"errors"
	"os"
)

func lockSelfUpdate() (*os.File, error) {
	return nil, errors.New("self_update: unsupported operating system")
}
