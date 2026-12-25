//go:build unix

package term

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"golang.org/x/sys/unix"
	xterm "golang.org/x/term"
)

func openTestPTY(t *testing.T) (*os.File, *os.File, func()) {
	t.Helper()

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no PTY available: %v", err)
	}

	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = ptmx.Close()

		t.Skipf("TIOCSPTLCK unsupported: %v", err)
	}

	ptyNum, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		_ = ptmx.Close()

		t.Skipf("TIOCGPTN unsupported: %v", err)
	}

	ptsPath := fmt.Sprintf("/dev/pts/%d", ptyNum)

	pts, err := os.OpenFile(ptsPath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = ptmx.Close()

		t.Skipf("open slave PTY %s: %v", ptsPath, err)
	}

	_ = unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80})

	return ptmx, pts, func() {
		_ = pts.Close()
		_ = ptmx.Close()
	}
}

type rawFDReader int

func (r rawFDReader) Fd() uintptr { return uintptr(r) }

func (r rawFDReader) Read(p []byte) (int, error) { return unix.Read(int(r), p) }

type signalWriter chan struct{}

func (w signalWriter) Write(p []byte) (int, error) {
	close(w)

	return len(p), nil
}

func TestConfirmContextClosedDescriptorReturnsEBADF(t *testing.T) {
	t.Parallel()

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	// A high descriptor number cannot be reused by the wakeup pipe or parallel tests.
	fd, err := unix.FcntlInt(pts.Fd(), unix.F_DUPFD_CLOEXEC, 512)
	if err != nil {
		t.Fatalf("dup PTY slave: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	prompted := make(signalWriter)
	errCh := make(chan error, 1)

	go func() {
		_, confirmErr := ConfirmContext(ctx, rawFDReader(fd), prompted, "Proceed?", false)
		errCh <- confirmErr
	}()

	<-prompted

	if err := unix.Close(fd); err != nil {
		t.Fatalf("close descriptor: %v", err)
	}

	// Input on the PTY wakes a poll that was already blocked before the close.
	if _, err := ptmx.WriteString("\n"); err != nil {
		t.Fatalf("write PTY: %v", err)
	}

	if err := <-errCh; !errors.Is(err, syscall.EBADF) {
		t.Fatalf("ConfirmContext error = %v, want EBADF", err)
	}
}

func TestConfirmPromptReadErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		input   io.Reader
		want    bool
		wantErr error
	}{
		{name: "eof", input: strings.NewReader("")},
		{name: "eof after y", input: strings.NewReader("y"), want: true},
		{name: "failed read", input: iotest.ErrReader(syscall.EIO), wantErr: syscall.EIO},
		{
			name:    "failed read after y",
			input:   io.MultiReader(strings.NewReader("y"), iotest.ErrReader(syscall.EIO)),
			wantErr: syscall.EIO,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := confirmPrompt(t.Context(), tc.input, nil, "Proceed?", false, true)
			if got != tc.want || !errors.Is(err, tc.wantErr) {
				t.Fatalf("confirmPrompt = (%v, %v), want (%v, %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSplitShellWords(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want []string
	}{
		{in: "vi", want: []string{"vi"}},
		{in: "code --wait", want: []string{"code", "--wait"}},
		{
			in:   `"/opt/my editor/bin" --flag 'a b'`,
			want: []string{"/opt/my editor/bin", "--flag", "a b"},
		},
		{in: `my\ editor --opt=\"x\"`, want: []string{"my editor", `--opt="x"`}},
		{in: "   ", want: nil},
	}

	for _, tc := range cases {
		got := splitShellWords(tc.in)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("splitShellWords(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestEditNonTTYRefusal(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	_, err := Edit(t.Context(), "hello\n", EditOptions{
		Stdin:      strings.NewReader(""),
		Stdout:     &stdout,
		Stderr:     &stderr,
		NonTTYHint: "pass --file instead",
	})
	if !errors.Is(err, ErrNonInteractiveEdit) {
		t.Fatalf("Edit error = %v, want ErrNonInteractiveEdit", err)
	}

	if !strings.Contains(err.Error(), "pass --file instead") {
		t.Fatalf("error missing hint: %v", err)
	}
}

func TestEditPTYVisualPrecedenceMode0600AndCleanup(t *testing.T) {
	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	tmpDir := t.TempDir()
	metaOut := filepath.Join(tmpDir, "meta.txt")
	script := filepath.Join(tmpDir, "my editor.sh")

	scriptBody := fmt.Sprintf(`#!/bin/sh
mode=$(stat -c %%a "$2")
printf "%%s|%%s|%%s\n" "$1" "$mode" "$2" > %q
printf "updated content\n" > "$2"
`, metaOut)
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}

	t.Setenv("EDITOR", "false")
	t.Setenv("VISUAL", fmt.Sprintf("%q --wait", script))

	got, err := Edit(t.Context(), "initial\n", EditOptions{
		Stdin:  pts,
		Stdout: pts,
		Stderr: pts,
		Ext:    ".yaml",
	})
	if err != nil {
		t.Fatalf("Edit error = %v", err)
	}

	if got != "updated content\n" {
		t.Fatalf("edited = %q, want %q", got, "updated content\n")
	}

	metaBytes, err := os.ReadFile(metaOut)
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}

	parts := strings.Split(strings.TrimSpace(string(metaBytes)), "|")
	if len(parts) != 3 {
		t.Fatalf("unexpected meta output: %q", string(metaBytes))
	}

	if parts[0] != "--wait" {
		t.Fatalf("arg1 = %q, want --wait", parts[0])
	}

	if parts[1] != "600" {
		t.Fatalf("temp file mode = %q, want 600", parts[1])
	}

	if !strings.HasSuffix(parts[2], ".yaml") {
		t.Fatalf("temp file %q missing .yaml ext", parts[2])
	}

	if _, err := os.Stat(parts[2]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file %q was not cleaned up (err=%v)", parts[2], err)
	}

	_ = ptmx
}

func TestEditAbortOnNonZeroAndUnchanged(t *testing.T) {
	_, pts, cleanup := openTestPTY(t)
	defer cleanup()

	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "false")

	_, err := Edit(t.Context(), "hello\n", EditOptions{
		Stdin:  pts,
		Stdout: pts,
		Stderr: pts,
	})
	if !errors.Is(err, ErrEditAborted) {
		t.Fatalf("Edit(false) error = %v, want ErrEditAborted", err)
	}

	t.Setenv("EDITOR", "true")

	_, err = Edit(t.Context(), "hello\n", EditOptions{
		Stdin:  pts,
		Stdout: pts,
		Stderr: pts,
	})
	if !errors.Is(err, ErrEditUnchanged) {
		t.Fatalf("Edit(true) error = %v, want ErrEditUnchanged", err)
	}

	tmpDir := t.TempDir()
	clearScript := filepath.Join(tmpDir, "clear.sh")

	err = os.WriteFile(clearScript, []byte("#!/bin/sh\nprintf '   \\n' > \"$1\"\n"), 0o755)
	if err != nil {
		t.Fatalf("write clear script: %v", err)
	}

	t.Setenv("EDITOR", clearScript)

	_, err = Edit(t.Context(), "hello\n", EditOptions{
		Stdin:  pts,
		Stdout: pts,
		Stderr: pts,
	})
	if !errors.Is(err, ErrEditUnchanged) {
		t.Fatalf("Edit(whitespace, AllowEmpty=false) = %v, want ErrEditUnchanged", err)
	}

	got, err := Edit(t.Context(), "hello\n", EditOptions{
		Stdin:      pts,
		Stdout:     pts,
		Stderr:     pts,
		AllowEmpty: true,
	})
	if err != nil || got != "   \n" {
		t.Fatalf("Edit(AllowEmpty=true) = (%q, %v), want ('   \\n', nil)", got, err)
	}
}

func TestPageShellWordSplitAndPTYFallback(t *testing.T) {
	if got := resolvePagerArgs(""); !slices.Equal(got, []string{"less", "-FIRX"}) {
		t.Fatalf("resolvePagerArgs('') = %v, want [less -FIRX]", got)
	}

	if got := resolvePagerArgs(`"cat" -n`); !slices.Equal(got, []string{"cat", "-n"}) {
		t.Fatalf("resolvePagerArgs('\"cat\" -n') = %v, want [cat -n]", got)
	}

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	_ = unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 5, Col: 80})

	// Drain master PTY so slave writes never block.
	var (
		masterOut bytes.Buffer
		outMu     sync.Mutex
	)

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				outMu.Lock()
				masterOut.Write(buf[:n])
				outMu.Unlock()
			}

			if err != nil {
				return
			}
		}
	}()

	t.Setenv("LINES", "5")
	t.Setenv("PAGER", "cat")

	content := strings.Repeat("row\n", 15)
	if err := Page(t.Context(), pts, pts, content); err != nil {
		t.Fatalf("Page(cat) error = %v", err)
	}

	// Verify nonexistent pager falls back to direct write.
	t.Setenv("PAGER", "naja-nonexistent-pager-binary")

	fallbackText := "fallback\nline1\nline2\nline3\nline4\nline5\n"
	if err := Page(t.Context(), pts, pts, fallbackText); err != nil {
		t.Fatalf("Page(missing pager) error = %v", err)
	}

	_ = pts.Close()

	<-drainDone

	_ = ptmx.Close()

	outMu.Lock()
	captured := masterOut.String()
	outMu.Unlock()

	if !strings.Contains(captured, "row") || !strings.Contains(captured, "fallback") {
		t.Fatalf("unexpected PTY output: %q", captured)
	}
}

func TestSpinnerAndStatusBehavior(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")

	// Non-TTY emits nothing.
	var nonTTY bytes.Buffer

	spNonTTY := NewSpinner(t.Context(), &nonTTY, "Loading", SpinnerOptions{Delay: -1})
	spNonTTY.Update("Still loading")
	spNonTTY.Stop()

	if nonTTY.Len() != 0 {
		t.Fatalf("non-TTY spinner wrote %q, want empty", nonTTY.String())
	}

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	var (
		mu         sync.Mutex
		ptyOutput  bytes.Buffer
		drainReady = make(chan struct{})
	)

	go func() {
		defer close(drainReady)

		buf := make([]byte, 4096)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				mu.Lock()
				ptyOutput.Write(buf[:n])
				mu.Unlock()
			}

			if err != nil {
				return
			}
		}
	}()

	// Stopped before delay elapses -> zero bytes written.
	spDelayed := NewSpinner(
		t.Context(),
		pts,
		"Delayed",
		SpinnerOptions{Delay: 300 * time.Millisecond},
	)
	spDelayed.Stop()

	// Quiet -> zero bytes written.
	spQuiet := NewSpinner(t.Context(), pts, "Quiet", SpinnerOptions{Quiet: true, Delay: -1})
	spQuiet.Stop()

	// Immediate spinner (Delay < 0) renders and clears cleanly.
	spNow := NewSpinner(t.Context(), pts, "Working\non\nit", SpinnerOptions{
		Delay:    -1,
		Interval: 20 * time.Millisecond,
	})

	time.Sleep(35 * time.Millisecond)
	spNow.Update("Almost\x1b[31mdone")
	time.Sleep(25 * time.Millisecond)
	spNow.Stop()

	st := NewStatus(t.Context(), pts, "Checking", SpinnerOptions{Delay: -1})

	time.Sleep(15 * time.Millisecond)
	st.Update("Verified")
	st.Done("All clear")

	Statusf(pts, true, "hidden %d", 1)
	Statusf(pts, false, "line %d", 2)

	// TERM=dumb -> zero output.
	t.Setenv("TERM", "dumb")
	Statusf(pts, false, "dumb hidden")

	_ = pts.Close()

	<-drainReady

	_ = ptmx.Close()

	mu.Lock()
	got := ptyOutput.String()
	mu.Unlock()

	if strings.Contains(got, "Delayed") || strings.Contains(got, "Quiet") ||
		strings.Contains(got, "hidden") || strings.Contains(got, "dumb hidden") {
		t.Fatalf("unexpected suppressed output in %q", got)
	}

	if !strings.Contains(got, "Working on it") || !strings.Contains(got, "All clear") ||
		!strings.Contains(got, "line 2") {
		t.Fatalf("missing expected progress output in %q", got)
	}

	if strings.Contains(got, "\x1b[31m") {
		t.Fatalf("control escape was not sanitized in %q", got)
	}
}

func TestWatchResizeReceivesSIGWINCH(t *testing.T) {
	t.Setenv("COLUMNS", "")
	t.Setenv("LINES", "")

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	gotCh := make(chan [2]int, 4)

	stop := WatchResize(t.Context(), pts, func(width int, height int) {
		gotCh <- [2]int{width, height}
	})

	defer stop()

	if err := unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{
		Row: 42,
		Col: 110,
	}); err != nil {
		t.Fatalf("TIOCSWINSZ error = %v", err)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatalf("kill SIGWINCH error = %v", err)
	}

	select {
	case dims := <-gotCh:
		if dims != [2]int{110, 42} {
			t.Fatalf("WatchResize got %v, want [110 42]", dims)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchResize callback")
	}

	stop()
}

func TestRunProcessGroupReapsEntireTreeOnCancel(t *testing.T) {
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := exec.CommandContext(
		t.Context(),
		"/bin/sh",
		"-c",
		fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile),
	)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)

	go func() {
		errCh <- RunProcessGroupWithGrace(ctx, cmd, 50*time.Millisecond)
	}()

	var childPID int

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			if parsed, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil &&
				parsed > 0 {
				childPID = parsed
				break
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	if childPID == 0 {
		t.Fatal("timed out waiting for background child PID")
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunProcessGroupWithGrace error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunProcessGroupWithGrace did not return promptly after cancel")
	}

	// Verify both parent and spawned background child in the process group are dead.
	pgid := cmd.Process.Pid
	if err := unix.Kill(-pgid, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("process group %d still alive after RunProcessGroup returned (err=%v)", pgid, err)
	}

	if err := unix.Kill(childPID, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatalf(
			"grandchild PID %d still alive after RunProcessGroup returned (err=%v)",
			childPID,
			err,
		)
	}
}

func TestGuardPTYRestoresEchoAndFlushesSequence(t *testing.T) {
	t.Parallel()

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	origTermios, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS error = %v", err)
	}

	if origTermios.Lflag&unix.ECHO == 0 {
		origTermios.Lflag |= unix.ECHO
		_ = unix.IoctlSetTermios(int(pts.Fd()), unix.TCSETS, origTermios)
	}

	g := NewGuard(pts)
	if !g.HasState() {
		t.Fatal("expected Guard to capture PTY state")
	}

	if _, err := xterm.MakeRaw(int(pts.Fd())); err != nil {
		t.Fatalf("MakeRaw error = %v", err)
	}

	rawTermios, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS(raw) error = %v", err)
	}

	if rawTermios.Lflag&unix.ECHO != 0 {
		t.Fatal("expected MakeRaw to clear ECHO flag")
	}

	var (
		mu         sync.Mutex
		ptyOutput  bytes.Buffer
		drainReady = make(chan struct{})
	)

	go func() {
		defer close(drainReady)

		buf := make([]byte, 4096)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				mu.Lock()
				ptyOutput.Write(buf[:n])
				mu.Unlock()
			}

			if readErr != nil {
				return
			}
		}
	}()

	g.Restore()

	restoredTermios, err := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS(restored) error = %v", err)
	}

	if restoredTermios.Lflag&unix.ECHO == 0 {
		t.Fatal("expected Guard.Restore to restore cooked ECHO flag")
	}

	bw := bufio.NewWriter(pts)
	if _, err := bw.WriteString("pre"); err != nil {
		t.Fatalf("WriteString error = %v", err)
	}

	if bw.Buffered() != 3 {
		t.Fatalf("buffered = %d, want 3", bw.Buffered())
	}

	gBuf := NewGuardFor(pts, &wrappedBufferedTTY{bw: bw, tty: pts})
	gBuf.Restore()

	if bw.Buffered() != 0 {
		t.Fatalf("expected Guard.Restore to flush bufio.Writer, buffered=%d", bw.Buffered())
	}

	_ = pts.Close()

	<-drainReady

	_ = ptmx.Close()

	mu.Lock()
	got := ptyOutput.String()
	mu.Unlock()

	if !strings.Contains(got, "pre"+restoreTerminalSeq) {
		t.Fatalf("expected flushed restore sequence on PTY, got %q", got)
	}
}

func TestPageForegroundProcessGroupHandoff(t *testing.T) {
	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	_ = unix.IoctlSetWinsize(int(ptmx.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 5, Col: 80})

	outFile := filepath.Join(t.TempDir(), "pgid.txt")
	cmd := exec.CommandContext(
		t.Context(),
		os.Args[0],
		"-test.run=^TestPageForegroundHelper$",
	)
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	cmd.Env = append(
		os.Environ(),
		"NAJA_PAGE_HELPER=1",
		"NAJA_PAGE_OUT="+outFile,
		"LINES=5",
	)

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		_, _ = io.Copy(io.Discard, ptmx)
	}()

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	_ = pts.Close()

	waitErr := cmd.Wait()
	_ = ptmx.Close()

	<-drainDone

	if waitErr != nil {
		t.Fatalf("helper failed: %v", waitErr)
	}

	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read %s: %v", outFile, err)
	}

	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("unexpected helper output %q", string(data))
	}

	if lines[0] != "ok" {
		t.Fatalf("pager did not own foreground pgrp: %q", string(data))
	}

	if lines[1] != "restored" {
		t.Fatalf("foreground pgrp was not restored: %q", string(data))
	}
}

func TestPageForegroundHelper(t *testing.T) {
	if os.Getenv("NAJA_PAGE_HELPER") != "1" {
		return
	}

	outFile := os.Getenv("NAJA_PAGE_OUT")

	origPgid, err := unix.IoctlGetInt(int(os.Stdout.Fd()), unix.TIOCGPGRP)
	if err != nil || origPgid <= 0 {
		t.Fatalf("helper TIOCGPGRP failed: pgid=%d err=%v", origPgid, err)
	}

	statOut := filepath.Join(t.TempDir(), "stat.txt")
	pagerCmd := fmt.Sprintf(
		`/bin/sh -c 'cat >/dev/null; cut -d" " -f5,8 /proc/self/stat > %q'`,
		statOut,
	)

	t.Setenv("PAGER", pagerCmd)

	content := strings.Repeat("line\n", 20)
	if err := Page(t.Context(), os.Stdout, os.Stderr, content); err != nil {
		t.Fatalf("Page() error = %v", err)
	}

	restoredPgid, err := unix.IoctlGetInt(int(os.Stdout.Fd()), unix.TIOCGPGRP)
	if err != nil {
		t.Fatalf("restored TIOCGPGRP error = %v", err)
	}

	statBytes, err := os.ReadFile(statOut)
	if err != nil {
		t.Fatalf("read pager stat: %v", err)
	}

	fields := strings.Fields(string(statBytes))
	if len(fields) != 2 {
		t.Fatalf("unexpected stat fields %q", string(statBytes))
	}

	pagerPgrp, err1 := strconv.Atoi(fields[0])
	pagerTpgid, err2 := strconv.Atoi(fields[1])

	pgrpStatus := "mismatch"
	if err1 == nil && err2 == nil && pagerPgrp > 0 && pagerPgrp == pagerTpgid &&
		pagerPgrp != origPgid {
		pgrpStatus = "ok"
	}

	restoreStatus := "not-restored"
	if restoredPgid == origPgid {
		restoreStatus = "restored"
	}

	if err := os.WriteFile(outFile, []byte(pgrpStatus+"\n"+restoreStatus+"\n"), 0o600); err != nil {
		t.Fatalf("write helper result: %v", err)
	}
}

func TestPagePTYJobControl(t *testing.T) {
	t.Parallel()

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	if err := unix.IoctlSetWinsize(
		int(pts.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Row: 5, Col: 80},
	); err != nil {
		t.Fatalf("TIOCSWINSZ error = %v", err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPageJobControlHelper$")
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	cmd.Env = append(os.Environ(), "NAJA_PAGE_JOB_HELPER=foreground", "PAGER=true")

	var output bytes.Buffer

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		_, _ = io.Copy(&output, ptmx)
	}()

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	_ = pts.Close()

	waitErr := cmd.Wait()

	<-drainDone

	if waitErr != nil {
		t.Fatalf("helper failed: %v\n%s", waitErr, output.String())
	}

	// PAGER=true discards its input, so content reaches the terminal only when no pager ran.
	if !strings.Contains(output.String(), "background line") {
		t.Fatalf("background Page did not write content directly:\n%s", output.String())
	}
}

func TestPageJobControlHelper(t *testing.T) {
	role := os.Getenv("NAJA_PAGE_JOB_HELPER")
	if role == "" {
		return
	}

	content := strings.Repeat(role+" line\n", 10)

	if role == "background" {
		if err := Page(t.Context(), os.Stdout, os.Stderr, content); err != nil {
			t.Fatalf("background Page error = %v", err)
		}

		return
	}

	fd := int(os.Stdout.Fd())
	assertForeground := func(after string) {
		t.Helper()

		foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		if err != nil {
			t.Fatalf("TIOCGPGRP error = %v", err)
		}

		if foreground != unix.Getpgrp() {
			t.Fatalf("foreground group after %s = %d, want %d", after, foreground, unix.Getpgrp())
		}
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPageJobControlHelper$")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Env = append(os.Environ(), "NAJA_PAGE_JOB_HELPER=background")

	if err := cmd.Run(); err != nil {
		t.Fatalf("background process: %v", err)
	}

	assertForeground("background Page")

	// An executable that execve rejects fails only after the child has taken the foreground.
	pager := filepath.Join(t.TempDir(), "pager")
	if err := os.WriteFile(pager, []byte("not a program\n"), 0o700); err != nil {
		t.Fatalf("write pager: %v", err)
	}

	t.Setenv("PAGER", pager)

	if err := Page(t.Context(), os.Stdout, os.Stderr, content); err == nil {
		t.Fatal("Page with an unrunnable pager succeeded")
	}

	assertForeground("failed pager start")
}

func TestGuardPTYJobControl(t *testing.T) {
	t.Parallel()

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGuardJobControlHelper$")
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	cmd.Env = append(os.Environ(), "NAJA_GUARD_HELPER=foreground")

	var output bytes.Buffer

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		_, _ = io.Copy(&output, ptmx)
	}()

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	_ = pts.Close()

	waitErr := cmd.Wait()

	<-drainDone

	if waitErr != nil {
		t.Fatalf("helper failed: %v\n%s", waitErr, output.String())
	}
}

func TestGuardJobControlHelper(t *testing.T) {
	switch os.Getenv("NAJA_GUARD_HELPER") {
	case "background":
		NewGuard(os.Stdout).Restore()
		// The test runner's own report would stop a background process under tostop.
		os.Exit(0)
	case "foreground":
	default:
		return
	}

	fd := int(os.Stdout.Fd())

	termios, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS error = %v", err)
	}

	termios.Lflag |= unix.TOSTOP | unix.ECHO
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, termios); err != nil {
		t.Fatalf("TCSETS error = %v", err)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGuardJobControlHelper$")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Env = append(os.Environ(), "NAJA_GUARD_HELPER=background")

	if err := cmd.Start(); err != nil {
		t.Fatalf("start background process: %v", err)
	}

	var status syscall.WaitStatus
	if _, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil); err != nil {
		t.Fatalf("wait4 error = %v", err)
	}

	if status.Stopped() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()

		t.Fatalf("background Restore stopped the process: %v", status.StopSignal())
	}

	if status.ExitStatus() != 0 {
		t.Fatalf("background process exit status = %d", status.ExitStatus())
	}

	guard := NewGuard(os.Stdout)

	if _, err := xterm.MakeRaw(fd); err != nil {
		t.Fatalf("MakeRaw error = %v", err)
	}

	guard.Restore()

	restored, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatalf("TCGETS(restored) error = %v", err)
	}

	if restored.Lflag&unix.ECHO == 0 {
		t.Fatal("foreground Restore did not restore ECHO")
	}
}

func TestPagePTYSuspend(t *testing.T) {
	t.Parallel()

	ptmx, pts, cleanup := openTestPTY(t)
	defer cleanup()

	if err := unix.IoctlSetWinsize(
		int(pts.Fd()),
		unix.TIOCSWINSZ,
		&unix.Winsize{Row: 5, Col: 80},
	); err != nil {
		t.Fatalf("TIOCSWINSZ error = %v", err)
	}

	// A pager that is never resumed hangs the helper.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPageSuspendHelper$")
	cmd.Stdin = pts
	cmd.Stdout = pts
	cmd.Stderr = pts
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	cmd.Env = append(os.Environ(), "NAJA_PAGE_SUSPEND_HELPER=shell")

	var output bytes.Buffer

	drainDone := make(chan struct{})

	go func() {
		defer close(drainDone)

		_, _ = io.Copy(&output, ptmx)
	}()

	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	_ = pts.Close()

	waitErr := cmd.Wait()

	<-drainDone

	if waitErr != nil {
		t.Fatalf("helper failed: %v\n%s", waitErr, output.String())
	}

	if got := strings.Count(output.String(), "pager resumed"); got != 2 {
		t.Fatalf("resumed pagers = %d, want 2:\n%s", got, output.String())
	}
}

// The helper leads the terminal's session and then acts as a job control shell for a child.
func TestPageSuspendHelper(t *testing.T) {
	role := os.Getenv("NAJA_PAGE_SUSPEND_HELPER")
	if role == "" {
		return
	}

	// Stops its own group as Ctrl-Z does, then changes the terminal modes as less does on resume.
	t.Setenv("PAGER", `sh -c 'kill -s TSTP 0; stty echo </dev/tty; echo pager resumed'`)

	content := strings.Repeat("line\n", 10)

	// A session leader's group cannot be suspended, so the pager must be resumed at once.
	if err := Page(t.Context(), os.Stdout, os.Stderr, content); err != nil {
		t.Fatalf("Page error = %v", err)
	}

	if role == "job" {
		return
	}

	fd := int(os.Stdin.Fd())

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPageSuspendHelper$")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}

	cmd.Env = append(os.Environ(), "NAJA_PAGE_SUSPEND_HELPER=job")

	if err := cmd.Start(); err != nil {
		t.Fatalf("start job: %v", err)
	}

	signal.Ignore(syscall.SIGTTOU)

	wait := func() syscall.WaitStatus {
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil); err != nil {
			t.Fatalf("wait4 error = %v", err)
		}

		return status
	}
	foreground := func(pgid int) {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, pgid); err != nil {
			t.Fatalf("TIOCSPGRP error = %v", err)
		}
	}
	resume := func() {
		if err := unix.Kill(-cmd.Process.Pid, unix.SIGCONT); err != nil {
			t.Fatalf("SIGCONT error = %v", err)
		}
	}

	if status := wait(); !status.Stopped() {
		t.Fatalf("job did not stop with its pager: status %#x", status)
	}

	// bg: the pager stops again on touching the terminal, and so must the job.
	foreground(unix.Getpgrp())
	resume()

	if status := wait(); !status.Stopped() {
		t.Fatalf("background job did not stop: status %#x", status)
	}

	// fg
	foreground(cmd.Process.Pid)
	resume()

	if status := wait(); !status.Exited() || status.ExitStatus() != 0 {
		t.Fatalf("resumed job status %#x", status)
	}

	foreground(unix.Getpgrp())
}
