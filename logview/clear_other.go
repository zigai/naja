//go:build !unix

package logview

import (
	"errors"
	"fmt"
	"os"
)

// ClearFiles safely truncates active regular log files in place and removes rotated backups.
func ClearFiles(files []FileSpec) ([]string, error) {
	var cleared []string

	for _, spec := range files {
		truncated, err := truncateRegularFile(spec.Path)
		if err != nil {
			return cleared, err
		}

		if truncated {
			cleared = append(cleared, spec.Path)
		}

		finder := spec.RotatedPaths
		if finder == nil {
			finder = DiscoverRotatedBackups
		}

		backups, err := finder(spec.Path)
		if err != nil {
			return cleared, err
		}

		for _, backup := range backups {
			removed, remErr := removeRegularBackup(backup)
			if remErr != nil {
				return cleared, remErr
			}

			if removed {
				cleared = append(cleared, backup)
			}
		}
	}

	return cleared, nil
}

func openRegularReadOnly(path string) (*os.File, os.FileInfo, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, os.ErrNotExist
		}

		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: %s", errSymlinkPath, path)
	}

	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}

	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("stat %s: %w", path, statErr)
	}

	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	return f, info, nil
}

func truncateRegularFile(path string) (bool, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("stat %s: %w", path, err)
	}

	if linfo.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s", errSymlinkPath, path)
	}

	if !linfo.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return false, fmt.Errorf("open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	if err := f.Truncate(0); err != nil {
		return false, fmt.Errorf("truncate %s: %w", path, err)
	}

	return true, nil
}

func removeRegularBackup(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("stat rotated backup %s: %w", path, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: %s", errSymlinkPath, path)
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("remove rotated backup %s: %w", path, err)
	}

	return true, nil
}
