package logwrite_test

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/zigai/naja"
	"github.com/zigai/naja/logview"
	"github.com/zigai/naja/logwrite"
)

func TestRotatingWriterLazyCreateRotateClearAndRateLimit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "logs", "app.jsonl")

	var (
		errBuf     bytes.Buffer
		suppressed bool
		now        = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	)

	w, err := logwrite.NewRotatingWriter(logPath, logwrite.Options{
		MaxBytes:       40,
		MaxBackups:     2,
		Stderr:         &errBuf,
		SuppressErrors: func() bool { return suppressed },
		ErrorInterval:  10 * time.Second,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewRotatingWriter error = %v", err)
	}
	defer func() { _ = w.Close() }()

	// Lazy: directory and file must not exist until first write.
	if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected lazy creation, stat err = %v", statErr)
	}

	records := []string{
		`{"msg":"first-record-payload-0001"}` + "\n",
		`{"msg":"second-record-payload-002"}` + "\n",
		`{"msg":"third-record-payload-0003"}` + "\n",
	}
	for _, rec := range records {
		if _, err := w.Write([]byte(rec)); err != nil {
			t.Fatalf("Write error = %v", err)
		}
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatalf("Stat error = %v", err)
		}

		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
		}
	}

	backups, err := logview.DiscoverRotatedBackups(logPath)
	if err != nil {
		t.Fatalf("DiscoverRotatedBackups error = %v", err)
	}

	if len(backups) != 2 {
		t.Fatalf("backups = %v, want 2 rotated files", backups)
	}

	// Clearing active + backups via logview.ClearFiles must leave the writer working cleanly.
	if _, err := logview.ClearFiles([]logview.FileSpec{{Path: logPath}}); err != nil {
		t.Fatalf("ClearFiles error = %v", err)
	}

	if _, err := w.Write([]byte(`{"msg":"after-clear"}` + "\n")); err != nil {
		t.Fatalf("Write after ClearFiles error = %v", err)
	}

	got, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile error = %v", err)
	}

	if string(got) != "{\"msg\":\"after-clear\"}\n" {
		t.Fatalf("post-clear content = %q", string(got))
	}

	// Rate-limited write error reporting + suppression check.
	badPath := filepath.Join(dir, "blocker")
	if err := os.WriteFile(badPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}

	failing, err := logwrite.NewRotatingWriter(
		filepath.Join(badPath, "app.jsonl"),
		logwrite.Options{
			Stderr:         &errBuf,
			SuppressErrors: func() bool { return suppressed },
			ErrorInterval:  10 * time.Second,
			Now:            func() time.Time { return now },
		},
	)
	if err != nil {
		t.Fatalf("NewRotatingWriter error = %v", err)
	}

	_, _ = failing.Write([]byte("a\n"))
	_, _ = failing.Write([]byte("b\n"))

	if count := strings.Count(errBuf.String(), "warning: log write failed:"); count != 1 {
		t.Fatalf("expected 1 rate-limited warning, got %d (%q)", count, errBuf.String())
	}

	suppressed = true
	now = now.Add(20 * time.Second)
	_, _ = failing.Write([]byte("c\n"))

	if count := strings.Count(errBuf.String(), "warning: log write failed:"); count != 1 {
		t.Fatalf("expected suppressed warning in JSON mode, got %d", count)
	}
}

func TestBindLogLevelFlagAndResolveLevel(t *testing.T) {
	t.Setenv("MYAPP_LOG_LEVEL", "warn")

	var level string

	root := &cobra.Command{
		Use:   "myapp",
		Short: "Demo app",
		RunE:  func(_ *cobra.Command, _ []string) error { return nil },
	}
	logwrite.BindLogLevelFlag(root, &level, "", "MYAPP_LOG_LEVEL")
	naja.Apply(root)

	var out, errBuf bytes.Buffer

	code := naja.ExecuteWithIO(
		t.Context(),
		root,
		strings.NewReader(""),
		&out,
		&errBuf,
		naja.WithArgs([]string{"--help"}),
	)
	if code != naja.ExitOK || !strings.Contains(out.String(), "[env: MYAPP_LOG_LEVEL]") {
		t.Fatalf("help = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	resolved, err := logwrite.ResolveLevel("", "MYAPP_LOG_LEVEL", logview.LevelInfo)
	if err != nil || resolved != logview.LevelWarn {
		t.Fatalf("ResolveLevel(env) = (%v, %v), want warn", resolved, err)
	}

	resolved, err = logwrite.ResolveLevel("debug", "MYAPP_LOG_LEVEL", logview.LevelInfo)
	if err != nil || resolved != logview.LevelDebug {
		t.Fatalf("ResolveLevel(flag) = (%v, %v), want debug", resolved, err)
	}
}
