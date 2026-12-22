package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultBinaryProbeTimeout = 2 * time.Second
	defaultSocketDialTimeout  = 500 * time.Millisecond
	ownerWritePermMask        = 0o200
)

// CheckDirWritable verifies in read-only mode whether dir exists and is writable, or whether its
// nearest existing ancestor directory is writable when dir does not yet exist.
func CheckDirWritable(id string, group string, dir string) Check {
	if strings.TrimSpace(dir) == "" {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: "directory path is empty",
			Fix:     &Fix{Manual: "Configure a non-empty directory path"},
		}
	}

	quotedDir := shellQuote(dir)

	info, err := os.Stat(dir)
	if err == nil {
		if !info.IsDir() {
			return Check{
				ID:      id,
				Group:   group,
				Status:  StatusFail,
				Message: dir + " is not a directory",
				Fix:     &Fix{Manual: "Remove or rename " + dir + " so a directory can be created"},
			}
		}

		if isDirWritable(dir, info) {
			return Check{
				ID:      id,
				Group:   group,
				Status:  StatusOK,
				Message: dir + " is writable",
			}
		}

		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: dir + " is not writable",
			Fix: &Fix{
				Command: "chmod u+rwx " + quotedDir,
			},
		}
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot access %s: %v", dir, err),
			Fix:     &Fix{Manual: "Verify filesystem permissions for " + dir},
		}
	}

	ancestor, ancInfo, ok := findNearestExistingAncestor(dir)
	if !ok {
		return Check{
			ID:     id,
			Group:  group,
			Status: StatusFail,
			Message: fmt.Sprintf(
				"%s does not exist and parent %s is not accessible",
				dir,
				ancestor,
			),
			Fix: &Fix{Manual: "Verify filesystem permissions for " + ancestor},
		}
	}

	if !ancInfo.IsDir() {
		return Check{
			ID:     id,
			Group:  group,
			Status: StatusFail,
			Message: fmt.Sprintf(
				"%s does not exist (ancestor %s is not a directory)",
				dir,
				ancestor,
			),
			Fix: &Fix{Manual: "Remove or rename " + ancestor + " so the directory path is valid"},
		}
	}

	if isDirWritable(ancestor, ancInfo) {
		return Check{
			ID:     id,
			Group:  group,
			Status: StatusInfo,
			Message: fmt.Sprintf(
				"%s does not exist yet (parent %s is writable)",
				dir,
				ancestor,
			),
		}
	}

	return Check{
		ID:     id,
		Group:  group,
		Status: StatusFail,
		Message: fmt.Sprintf(
			"%s does not exist and parent %s is not writable",
			dir,
			ancestor,
		),
		Fix: &Fix{
			Command: "chmod u+rwx " + shellQuote(ancestor),
		},
	}
}

// CheckBinary checks that name resolves via PATH and optionally runs versionArgs with a bounded
// timeout to report the first line of version output.
func CheckBinary(
	ctx context.Context,
	id string,
	group string,
	name string,
	versionArgs ...string,
) Check {
	if strings.TrimSpace(name) == "" {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: "binary name is empty",
			Fix:     &Fix{Manual: "Configure a valid executable name"},
		}
	}

	path, err := exec.LookPath(name)
	if err != nil {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: name + " not found on PATH",
			Fix:     &Fix{Manual: fmt.Sprintf("Install %s and ensure it is on PATH", name)},
		}
	}

	if len(versionArgs) == 0 {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusOK,
			Message: path,
		}
	}

	probeCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc

		probeCtx, cancel = context.WithTimeout(ctx, defaultBinaryProbeTimeout)
		defer cancel()
	}

	cmd := exec.CommandContext(probeCtx, path, versionArgs...)
	out, probeErr := cmd.CombinedOutput()
	line := firstSanitizedLine(string(out))

	if probeErr != nil {
		var details []string
		if line != "" {
			details = []string{line}
		}

		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusWarn,
			Message: fmt.Sprintf("%s at %s (probe failed: %v)", name, path, probeErr),
			Details: details,
			Fix:     &Fix{Manual: fmt.Sprintf("Verify %s runs cleanly from PATH", name)},
		}
	}

	msg := path
	if line != "" {
		msg = fmt.Sprintf("%s at %s", line, path)
	}

	return Check{
		ID:      id,
		Group:   group,
		Status:  StatusOK,
		Message: msg,
	}
}

// CheckSocket performs a passive liveness check on a Unix domain socket without writing bytes or
// unlinking stale socket files.
func CheckSocket(ctx context.Context, id string, group string, socketPath string) Check {
	if strings.TrimSpace(socketPath) == "" {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: "socket path is empty",
			Fix:     &Fix{Manual: "Configure a valid Unix socket path"},
		}
	}

	info, err := os.Stat(socketPath)
	if errors.Is(err, fs.ErrNotExist) {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusWarn,
			Message: fmt.Sprintf("socket %s does not exist", socketPath),
			Fix:     &Fix{Manual: "Start the background service that owns " + socketPath},
		}
	}

	if err != nil {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: fmt.Sprintf("cannot access socket %s: %v", socketPath, err),
			Fix:     &Fix{Manual: "Verify filesystem permissions for " + socketPath},
		}
	}

	if info.Mode()&os.ModeSocket == 0 {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: socketPath + " is not a socket",
			Fix: &Fix{
				Manual: "Remove the non-socket file at " + socketPath + " and restart the service",
			},
		}
	}

	dialer := net.Dialer{Timeout: defaultSocketDialTimeout}

	conn, dialErr := dialer.DialContext(ctx, "unix", socketPath)
	if dialErr != nil {
		return Check{
			ID:      id,
			Group:   group,
			Status:  StatusFail,
			Message: fmt.Sprintf("socket %s is not listening: %v", socketPath, dialErr),
			Fix:     &Fix{Manual: "Restart the background service listening on " + socketPath},
		}
	}

	_ = conn.Close()

	return Check{
		ID:      id,
		Group:   group,
		Status:  StatusOK,
		Message: fmt.Sprintf("socket %s is listening", socketPath),
	}
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}

	safe := true

	for i := range len(s) {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || strings.ContainsRune("/._-:+@~", rune(ch)) {
			continue
		}

		safe = false

		break
	}

	if safe {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func findNearestExistingAncestor(dir string) (string, os.FileInfo, bool) {
	cur := filepath.Dir(filepath.Clean(dir))

	for {
		info, err := os.Stat(cur)
		if err == nil {
			return cur, info, true
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return cur, nil, false
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			return cur, nil, false
		}

		cur = parent
	}
}

func firstSanitizedLine(s string) string {
	for raw := range strings.SplitSeq(s, "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			return escapeTerminal(trimmed)
		}
	}

	return ""
}
