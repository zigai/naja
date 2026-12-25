//go:build unix && !aix

package logwrite

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockFile(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if errors.Is(err, syscall.EINTR) {
			continue
		}

		if err != nil {
			return fmt.Errorf("lock file: %w", err)
		}

		return nil
	}
}

func unlockFile(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
}
