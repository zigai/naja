//go:build linux

package logwrite_test

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zigai/naja/logwrite"
)

func openLocked(t *testing.T, path string) *os.File {
	t.Helper()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile error = %v", err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatalf("Flock error = %v", err)
	}

	return f
}

func waitForFlockWaiter(t *testing.T, f *os.File) {
	t.Helper()

	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		t.Fatalf("Fstat error = %v", err)
	}

	pid := strconv.Itoa(os.Getpid())
	inode := ":" + strconv.FormatUint(st.Ino, 10)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		locks, err := os.ReadFile("/proc/locks")
		if err != nil {
			t.Fatalf("ReadFile error = %v", err)
		}

		// Blocked requests read "<id>: -> FLOCK ADVISORY WRITE <pid> <major>:<minor>:<inode> ...".
		for line := range strings.Lines(string(locks)) {
			fields := strings.Fields(line)
			if len(fields) > 6 && fields[1] == "->" && fields[5] == pid &&
				strings.HasSuffix(fields[6], inode) {
				return
			}
		}

		time.Sleep(time.Millisecond)
	}

	t.Fatalf("writer never blocked on the lock of %s", f.Name())
}

func rename(t *testing.T, oldPath string, newPath string) {
	t.Helper()

	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatalf("Rename error = %v", err)
	}
}

func TestRotatingWriterFollowsRotationsWhileWaitingForLock(t *testing.T) {
	t.Parallel()

	path := t.TempDir() + "/app.jsonl"

	w, err := logwrite.NewRotatingWriter(path, logwrite.Options{})
	if err != nil {
		t.Fatalf("NewRotatingWriter error = %v", err)
	}
	defer func() { _ = w.Close() }()

	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatalf("Write error = %v", err)
	}

	original := openLocked(t, path)
	done := make(chan error, 1)

	go func() {
		_, writeErr := w.Write([]byte("second\n"))
		done <- writeErr
	}()

	waitForFlockWaiter(t, original)
	rename(t, path, path+".1")
	replacement := openLocked(t, path)
	_ = original.Close()

	waitForFlockWaiter(t, replacement)
	rename(t, path+".1", path+".2")
	rename(t, path, path+".1")

	_ = replacement.Close()

	if err := <-done; err != nil {
		t.Fatalf("Write after double rotation error = %v", err)
	}

	for file, want := range map[string]string{path: "second\n", path + ".1": "", path + ".2": "first\n"} {
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("ReadFile error = %v", err)
		}

		if string(got) != want {
			t.Fatalf("%s = %q, want %q", file, got, want)
		}
	}
}
