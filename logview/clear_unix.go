//go:build unix

package logview

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// ClearFiles pins each parent directory with O_DIRECTORY | O_NOFOLLOW, truncates active regular
// log files in place via Openat(O_WRONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC) + fstat + ftruncate,
// and only then removes regular rotated backups via Fstatat(AT_SYMLINK_NOFOLLOW) + Unlinkat.
// Missing files are ignored cleanly. Returns the list of paths that were cleared or removed.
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

func openPinnedDir(path string) (int, string, error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)

	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, base, os.ErrNotExist
		}

		if errors.Is(err, unix.ELOOP) {
			return -1, base, fmt.Errorf("%w: %s", errSymlinkPath, dir)
		}

		if errors.Is(err, unix.ENOTDIR) {
			return -1, base, fmt.Errorf("%w: %s", errNotRegularFile, dir)
		}

		return -1, base, fmt.Errorf("open directory %s: %w", dir, err)
	}

	return dirFD, base, nil
}

func openRegularReadOnly(path string) (*os.File, os.FileInfo, error) {
	dirFD, base, err := openPinnedDir(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(
		dirFD,
		base,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil, os.ErrNotExist
		}

		if errors.Is(err, unix.ELOOP) {
			return nil, nil, fmt.Errorf("%w: %s", errSymlinkPath, path)
		}

		if errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENXIO) {
			return nil, nil, fmt.Errorf("%w: %s", errNotRegularFile, path)
		}

		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}

	file := os.NewFile(uintptr(fd), path)

	info, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		return nil, nil, fmt.Errorf("stat %s: %w", path, statErr)
	}

	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	return file, info, nil
}

func truncateRegularFile(path string) (bool, error) {
	dirFD, base, err := openPinnedDir(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	fd, err := unix.Openat(
		dirFD,
		base,
		unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}

		if errors.Is(err, unix.ELOOP) {
			return false, fmt.Errorf("%w: %s", errSymlinkPath, path)
		}

		if errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENXIO) ||
			errors.Is(err, syscall.ENXIO) {
			return false, fmt.Errorf("%w: %s", errNotRegularFile, path)
		}

		return false, fmt.Errorf("open %s for truncation: %w", path, err)
	}

	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()

	info, statErr := file.Stat()
	if statErr != nil {
		return false, fmt.Errorf("stat %s: %w", path, statErr)
	}

	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	if err := file.Truncate(0); err != nil {
		return false, fmt.Errorf("truncate %s: %w", path, err)
	}

	return true, nil
}

func removeRegularBackup(path string) (bool, error) {
	dirFD, base, err := openPinnedDir(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}

		return false, err
	}
	defer func() { _ = unix.Close(dirFD) }()

	var st unix.Stat_t
	if err := unix.Fstatat(dirFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}

		return false, fmt.Errorf("stat rotated backup %s: %w", path, err)
	}

	modeType := st.Mode & unix.S_IFMT
	if modeType == unix.S_IFLNK {
		return false, fmt.Errorf("%w: %s", errSymlinkPath, path)
	}

	if modeType != unix.S_IFREG {
		return false, fmt.Errorf("%w: %s", errNotRegularFile, path)
	}

	if err := unix.Unlinkat(dirFD, base, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}

		return false, fmt.Errorf("remove rotated backup %s: %w", path, err)
	}

	return true, nil
}
