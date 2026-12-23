package logwrite

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/zigai/naja"
	"github.com/zigai/naja/logview"
)

const (
	// DefaultMaxBytes is the default 10 MiB rotation threshold per active log file.
	DefaultMaxBytes int64 = 10 * 1024 * 1024
	// DefaultMaxBackups is the default number of rotated backups (<path>.1 .. <path>.N).
	DefaultMaxBackups = 3
	// DefaultFileMode is the restrictive owner-only permission for diagnostic log files.
	DefaultFileMode os.FileMode = 0o600
	// DefaultDirMode is the directory permission used when creating missing log directories.
	DefaultDirMode os.FileMode = 0o750
	// DefaultErrorInterval rate-limits stderr notices when log writes fail.
	DefaultErrorInterval = 30 * time.Second
)

var errEmptyLogPath = errors.New("log path cannot be empty")

// Options configures a [RotatingWriter].
//
//exhaustruct:optional
type Options struct {
	MaxBytes       int64
	MaxBackups     int
	FileMode       os.FileMode
	DirMode        os.FileMode
	Stderr         io.Writer
	SuppressErrors func() bool
	ErrorInterval  time.Duration
	Now            func() time.Time
}

// RotatingWriter is a multi-process-safe [io.WriteCloser] for diagnostic JSONL files. It creates
// files with 0600 permissions, coordinates rotation via advisory file locks, detects external
// rotation or in-place truncation (such as `logs clear`), and rotates numbered backups (<path>.1..N)
// compatible with [logview.DiscoverRotatedBackups].
//
//exhaustruct:optional
type RotatingWriter struct {
	mu           sync.Mutex
	path         string
	opts         Options
	file         *os.File
	info         os.FileInfo
	closed       bool
	lastErrAt    time.Time
	hasLastErrAt bool
}

// NewRotatingWriter creates a lazy multi-process rotating writer targeting path. It does not create
// directories or files until the first Write call.
func NewRotatingWriter(path string, opts Options) (*RotatingWriter, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errEmptyLogPath
	}

	resolved := opts
	if resolved.MaxBytes <= 0 {
		resolved.MaxBytes = DefaultMaxBytes
	}

	if resolved.MaxBackups < 0 {
		resolved.MaxBackups = 0
	} else if resolved.MaxBackups == 0 && opts.MaxBackups == 0 {
		resolved.MaxBackups = DefaultMaxBackups
	}

	if resolved.FileMode == 0 {
		resolved.FileMode = DefaultFileMode
	}

	if resolved.DirMode == 0 {
		resolved.DirMode = DefaultDirMode
	}

	if resolved.ErrorInterval <= 0 {
		resolved.ErrorInterval = DefaultErrorInterval
	}

	return &RotatingWriter{
		mu:   sync.Mutex{},
		path: filepath.Clean(trimmed),
		opts: resolved,
	}, nil
}

// Path returns the cleaned active log file path.
func (w *RotatingWriter) Path() string {
	if w == nil {
		return ""
	}

	return w.path
}

// Write appends p to the active log file, reopening on rotation/replacement, respecting in-place
// truncation from `logs clear`, and rotating numbered backups when size exceeds MaxBytes.
func (w *RotatingWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return 0, os.ErrClosed
	}

	if err := w.writeLocked(p); err != nil {
		w.reportWriteError(err)
		return 0, err
	}

	return len(p), nil
}

// Sync flushes buffered OS file writes if the active file is currently open.
func (w *RotatingWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.file == nil {
		return nil
	}

	if err := w.file.Sync(); err != nil {
		return fmt.Errorf("sync log file %s: %w", w.path, err)
	}

	return nil
}

// Close closes the underlying file handle if open.
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.closed = true
	if w.file == nil {
		return nil
	}

	err := w.file.Close()
	w.file = nil
	w.info = nil

	if err != nil {
		return fmt.Errorf("close log file %s: %w", w.path, err)
	}

	return nil
}

func (w *RotatingWriter) writeLocked(p []byte) error {
	if err := w.ensureOpenLocked(); err != nil {
		return err
	}

	if err := lockFile(w.file); err != nil {
		return fmt.Errorf("lock log file %s: %w", w.path, err)
	}

	unlock := true
	lockedFile := w.file

	defer func() {
		if unlock && lockedFile != nil {
			unlockFile(lockedFile)
		}
	}()

	// Re-check whether another process rotated or replaced the path while we waited for the lock.
	if err := w.reopenIfReplacedLocked(&lockedFile); err != nil {
		return err
	}

	info, err := w.file.Stat()
	if err != nil {
		return fmt.Errorf("stat log file %s: %w", w.path, err)
	}

	w.info = info

	if w.opts.MaxBytes > 0 && info.Size() > 0 && info.Size()+int64(len(p)) > w.opts.MaxBytes {
		if err := w.rotateLocked(&lockedFile); err != nil {
			return err
		}
	}

	if _, err := w.file.Write(p); err != nil {
		return fmt.Errorf("write log file %s: %w", w.path, err)
	}

	return nil
}

func (w *RotatingWriter) ensureOpenLocked() error {
	if w.file != nil {
		pathInfo, err := os.Stat(w.path)
		if err == nil && w.info != nil && os.SameFile(w.info, pathInfo) {
			return nil
		}

		_ = w.file.Close()
		w.file = nil
		w.info = nil
	}

	return w.openActiveLocked()
}

func (w *RotatingWriter) reopenIfReplacedLocked(lockedFile **os.File) error {
	// The path can be rotated again while we wait for the reopened file lock.
	for {
		pathInfo, err := os.Stat(w.path)
		if err == nil && w.info != nil && os.SameFile(w.info, pathInfo) {
			return nil
		}

		if *lockedFile != nil {
			unlockFile(*lockedFile)
			_ = (*lockedFile).Close()
			*lockedFile = nil
			w.file = nil
			w.info = nil
		}

		if err := w.openActiveLocked(); err != nil {
			return err
		}

		if err := lockFile(w.file); err != nil {
			_ = w.file.Close()
			w.file = nil
			w.info = nil

			return fmt.Errorf("relock log file %s: %w", w.path, err)
		}

		*lockedFile = w.file
	}
}

func (w *RotatingWriter) openActiveLocked() error {
	if err := os.MkdirAll(filepath.Dir(w.path), w.opts.DirMode); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, w.opts.FileMode)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", w.path, err)
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat log file %s: %w", w.path, err)
	}

	w.file = f
	w.info = info

	return nil
}

func (w *RotatingWriter) rotateLocked(lockedFile **os.File) error {
	if w.opts.MaxBackups == 0 {
		if err := w.file.Truncate(0); err != nil {
			return fmt.Errorf("truncate log file %s: %w", w.path, err)
		}

		if _, err := w.file.Seek(0, io.SeekEnd); err != nil {
			return fmt.Errorf("seek log file %s: %w", w.path, err)
		}

		return nil
	}

	oldest := fmt.Sprintf("%s.%d", w.path, w.opts.MaxBackups)
	_ = os.Remove(oldest)

	for i := w.opts.MaxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", w.path, i)
		dst := fmt.Sprintf("%s.%d", w.path, i+1)

		if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate %s to %s: %w", src, dst, err)
		}
	}

	firstBackup := w.path + ".1"
	if err := os.Rename(w.path, firstBackup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rotate %s to %s: %w", w.path, firstBackup, err)
	}

	prev := *lockedFile
	w.file = nil
	w.info = nil

	if err := w.openActiveLocked(); err != nil {
		if prev != nil {
			unlockFile(prev)
			_ = prev.Close()
			*lockedFile = nil
		}

		return err
	}

	if err := lockFile(w.file); err != nil {
		_ = w.file.Close()
		w.file = nil
		w.info = nil

		if prev != nil {
			unlockFile(prev)
			_ = prev.Close()
			*lockedFile = nil
		}

		return fmt.Errorf("lock rotated log file %s: %w", w.path, err)
	}

	if prev != nil {
		unlockFile(prev)
		_ = prev.Close()
	}

	*lockedFile = w.file

	// Another writer may have locked and rotated the new file before we did.
	return w.reopenIfReplacedLocked(lockedFile)
}

func (w *RotatingWriter) reportWriteError(err error) {
	if w.opts.Stderr == nil {
		return
	}

	if w.opts.SuppressErrors != nil && w.opts.SuppressErrors() {
		return
	}

	now := time.Now()
	if w.opts.Now != nil {
		now = w.opts.Now()
	}

	if w.hasLastErrAt && now.Sub(w.lastErrAt) < w.opts.ErrorInterval {
		return
	}

	w.lastErrAt = now
	w.hasLastErrAt = true

	_, _ = fmt.Fprintf(w.opts.Stderr, "warning: log write failed: %v\n", err)
}

// EnableCrashOutput creates or appends to crashPath (mode 0600) and installs it via
// [runtime/debug.SetCrashOutput] so unrecovered Go runtime panics are captured on disk.
func EnableCrashOutput(crashPath string) (*os.File, error) {
	trimmed := strings.TrimSpace(crashPath)
	if trimmed == "" {
		return nil, errEmptyLogPath
	}

	if err := os.MkdirAll(filepath.Dir(trimmed), DefaultDirMode); err != nil {
		return nil, fmt.Errorf("create crash log directory: %w", err)
	}

	f, err := os.OpenFile(trimmed, os.O_CREATE|os.O_APPEND|os.O_WRONLY, DefaultFileMode)
	if err != nil {
		return nil, fmt.Errorf("open crash log %s: %w", trimmed, err)
	}

	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("set crash output: %w", err)
	}

	return f, nil
}

// BindLogLevelFlag registers a persistent --log-level flag on cmd with choices
// trace|debug|info|warn|error, optional [env: ...] help annotation, and alias "warning" -> "warn".
func BindLogLevelFlag(
	cmd *cobra.Command,
	target *string,
	defVal string,
	envVar string,
) *pflag.Flag {
	if cmd == nil {
		return nil
	}

	flag := naja.PersistentEnumFlag(
		cmd,
		target,
		"log-level",
		"",
		defVal,
		[]string{"trace", "debug", "info", "warn", "error"},
		map[string]string{"warning": "warn"},
		"Diagnostic log level",
	)

	if flag != nil && strings.TrimSpace(envVar) != "" {
		naja.SetFlagEnv(flag, envVar)
	}

	return flag
}

// ResolveLevel resolves a log level from explicit flag value, environment variable, or fallback.
func ResolveLevel(flagVal string, envVar string, fallback logview.Level) (logview.Level, error) {
	if strings.TrimSpace(flagVal) != "" {
		lvl, err := logview.ParseLevel(flagVal)
		if err != nil {
			return 0, fmt.Errorf("parse --log-level: %w", err)
		}

		return lvl, nil
	}

	if envVar != "" {
		if envVal := strings.TrimSpace(os.Getenv(envVar)); envVal != "" {
			lvl, err := logview.ParseLevel(envVal)
			if err != nil {
				return 0, fmt.Errorf("parse %s: %w", envVar, err)
			}

			return lvl, nil
		}
	}

	return fallback, nil
}
