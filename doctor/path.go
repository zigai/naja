package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// CheckPathCopies implements the install.path check by scanning PATH for executable copies
// of binName, deduplicating symlinks to the same file via [filepath.EvalSymlinks].
func CheckPathCopies(binName string) Check {
	return checkPathCopiesIn(binName, os.Getenv("PATH"))
}

func checkPathCopiesIn(binName string, pathEnv string) Check {
	copies := findPathCopies(binName, pathEnv)

	switch len(copies) {
	case 0:
		return Check{
			ID:      "install.path",
			Group:   "Install",
			Status:  StatusInfo,
			Message: binName + " not found on PATH",
		}
	case 1:
		return Check{
			ID:      "install.path",
			Group:   "Install",
			Status:  StatusOK,
			Message: copies[0] + ", no other copies on PATH",
		}
	default:
		return Check{
			ID:      "install.path",
			Group:   "Install",
			Status:  StatusWarn,
			Message: fmt.Sprintf("%d copies on PATH", len(copies)),
			Details: copies,
			Fix: &Fix{
				Manual: fmt.Sprintf("Remove unused copies of %s from PATH", binName),
			},
		}
	}
}

func findPathCopies(binName string, pathEnv string) []string {
	if binName == "" || pathEnv == "" {
		return nil
	}

	seen := make(map[string]struct{})

	var copies []string

	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}

		candidate := filepath.Join(dir, binName)
		if !isExecutableFile(candidate) {
			continue
		}

		canonical := canonicalPath(candidate)
		if _, exists := seen[canonical]; exists {
			continue
		}

		seen[canonical] = struct{}{}

		copies = append(copies, candidate)
	}

	return copies
}

func isExecutableFile(path string) bool {
	//nolint:gosec // PATH entry lookup is intentional for doctor diagnostics
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}

	if runtime.GOOS == "windows" {
		return true
	}

	return info.Mode()&0o111 != 0
}

func canonicalPath(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved
	}

	abs, err := filepath.Abs(path)
	if err == nil {
		return abs
	}

	return filepath.Clean(path)
}
