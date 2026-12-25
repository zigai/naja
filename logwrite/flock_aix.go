//go:build aix

package logwrite

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// AIX has no flock. An fcntl record lock excludes other processes, but not other descriptors held
// by the same process.
func lockFile(f *os.File) error {
	for {
		err := setFileLock(f, unix.F_WRLCK)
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
	_ = setFileLock(f, unix.F_UNLCK)
}

func setFileLock(f *os.File, lockType int16) error {
	// A zero Start and Len cover the whole file, including data appended later.
	lock := unix.Flock_t{
		Type:   lockType,
		Whence: io.SeekStart,
		Sysid:  0,
		Pid:    0,
		Vfs:    0,
		Start:  0,
		Len:    0,
	}

	if err := unix.FcntlFlock(f.Fd(), unix.F_SETLKW, &lock); err != nil {
		return fmt.Errorf("fcntl: %w", err)
	}

	return nil
}
