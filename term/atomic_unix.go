//go:build unix

package term

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}

	syncErr := d.Sync()
	closeErr := d.Close()

	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) {
		return fmt.Errorf("sync directory: %w", syncErr)
	}

	if closeErr != nil {
		return fmt.Errorf("close directory: %w", closeErr)
	}

	return nil
}
