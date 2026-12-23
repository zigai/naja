package term

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	xterm "golang.org/x/term"
)

type wrappedWriter struct {
	inner io.Writer
}

func (w *wrappedWriter) Write(p []byte) (int, error) {
	return w.inner.Write(p)
}

func (w *wrappedWriter) Unwrap() io.Writer {
	return w.inner
}

type wrappedReader struct {
	inner io.Reader
}

func (r *wrappedReader) Read(p []byte) (int, error) {
	return r.inner.Read(p)
}

func (r *wrappedReader) Unwrap() io.Reader {
	return r.inner
}

type cyclicWriter struct {
	self io.Writer
}

func (c *cyclicWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (c *cyclicWriter) Unwrap() io.Writer {
	return c.self
}

type trackingCloser struct {
	io.Reader
	io.Writer

	closed bool
}

func (t *trackingCloser) Close() error {
	t.closed = true
	return nil
}

func TestColorEnabledPrecedence(t *testing.T) {
	var nonTTY bytes.Buffer

	t.Setenv("NO_COLOR", "")
	t.Setenv("NOCOLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TERM", "xterm-256color")

	if ColorEnabled(&nonTTY) {
		t.Fatal("ColorEnabled must be false for non-TTY writer")
	}

	t.Setenv("CLICOLOR_FORCE", "1")

	if !ColorEnabled(&nonTTY) {
		t.Fatal("CLICOLOR_FORCE=1 should enable color on non-TTY")
	}

	t.Setenv("TERM", "dumb")

	if ColorEnabled(&nonTTY) {
		t.Fatal("TERM=dumb must override CLICOLOR_FORCE=1")
	}

	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")

	if ColorEnabled(&nonTTY) {
		t.Fatal("NO_COLOR=1 must override CLICOLOR_FORCE=1")
	}

	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "0")

	if ColorEnabled(&nonTTY) {
		t.Fatal("CLICOLOR_FORCE=0 must not enable color on non-TTY")
	}

	tty, cleanup := openTestTTY(t)
	if tty == nil {
		t.Skip("no PTY available in test environment")
	}
	defer cleanup()

	t.Setenv("NO_COLOR", "")
	t.Setenv("NOCOLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("TERM", "xterm-256color")

	if !ColorEnabled(tty) {
		t.Fatal("ColorEnabled should be true on TTY when NO_COLOR is empty")
	}
}

func TestUnwrapTerminalIntrospectionAndCycleSafety(t *testing.T) {
	var cyc cyclicWriter

	cyc.self = &cyc

	if IsTerminal(&cyc) {
		t.Fatal("cyclic writer must not report IsTerminal=true")
	}

	if w := Width(&cyc, 80); w != 80 {
		t.Fatalf("Width(cyclic) = %d, want 80", w)
	}

	tty, cleanup := openTestTTY(t)
	if tty == nil {
		t.Skip("no PTY available in test environment")
	}
	defer cleanup()

	t.Setenv("COLUMNS", "")
	t.Setenv("LINES", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("NOCOLOR", "")
	t.Setenv("TERM", "xterm-256color")

	wrappedW := &wrappedWriter{inner: &wrappedWriter{inner: tty}}
	wrappedR := &wrappedReader{inner: &wrappedReader{inner: tty}}

	if !IsTerminal(wrappedW) {
		t.Fatal("IsTerminal should unwrap io.Writer wrappers")
	}

	if !IsTerminal(wrappedR) {
		t.Fatal("IsTerminal should unwrap io.Reader wrappers")
	}

	if !ColorEnabled(wrappedW) {
		t.Fatal("ColorEnabled should unwrap io.Writer wrappers")
	}

	// Verify Size and Width do not panic or lose unwrapped fd.
	w, h, ok := Size(wrappedW)
	if ok && (w < 0 || h < 0) {
		t.Fatalf("unexpected negative size: %dx%d", w, h)
	}

	_ = Width(wrappedW, 80)
}

func TestGuardCapturesRestoresIdempotentlyAndFlushes(t *testing.T) {
	t.Parallel()

	nonTTYGuard := NewGuard(&bytes.Buffer{})
	if nonTTYGuard.HasState() {
		t.Fatal("non-TTY Guard must not report HasState=true")
	}

	nonTTYGuard.Restore()

	tty, cleanup := openTestTTY(t)
	if tty == nil {
		t.Skip("no PTY available in test environment")
	}
	defer cleanup()

	origState, err := xterm.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatalf("GetState error = %v", err)
	}

	g := NewGuard(tty)
	if !g.HasState() {
		t.Fatal("expected TTY Guard to capture terminal state")
	}

	_, err = xterm.MakeRaw(int(tty.Fd()))
	if err != nil {
		t.Fatalf("MakeRaw error = %v", err)
	}
	defer func() {
		_ = xterm.Restore(int(tty.Fd()), origState)
	}()

	rawState, err := xterm.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatalf("GetState(raw) error = %v", err)
	}

	if reflect.DeepEqual(origState, rawState) {
		t.Fatal("expected MakeRaw to alter terminal state")
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			g.Restore()
		})
	}

	wg.Wait()

	restoredState, err := xterm.GetState(int(tty.Fd()))
	if err != nil {
		t.Fatalf("GetState(restored) error = %v", err)
	}

	if !reflect.DeepEqual(origState, restoredState) {
		t.Fatal("expected Guard.Restore to restore initial terminal state")
	}

	// Verify Restore also flushes pre-buffered writes on buffered TTY wrappers.
	bwTTY := bufio.NewWriter(tty)
	if _, err := bwTTY.WriteString("pre"); err != nil {
		t.Fatalf("WriteString error = %v", err)
	}

	if bwTTY.Buffered() == 0 {
		t.Fatal("expected non-zero buffered bytes before Guard.Restore")
	}

	gBuf := NewGuardFor(tty, &wrappedBufferedTTY{bw: bwTTY, tty: tty})
	gBuf.Restore()

	if bwTTY.Buffered() != 0 {
		t.Fatalf("expected Guard.Restore to flush bufio.Writer, buffered=%d", bwTTY.Buffered())
	}
}

type wrappedBufferedTTY struct {
	bw  *bufio.Writer
	tty *os.File
}

func (w *wrappedBufferedTTY) Write(p []byte) (int, error) {
	return w.bw.Write(p)
}

func (w *wrappedBufferedTTY) Flush() error {
	return w.bw.Flush()
}

func (w *wrappedBufferedTTY) Unwrap() io.Writer {
	return w.tty
}

func TestWriteJSONJSONSliceAndJSONLine(t *testing.T) {
	t.Parallel()

	payload := struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}{
		Name: "a<b&c>",
		URL:  "https://example.com?a=1&b=2",
	}

	var pretty bytes.Buffer
	if err := WriteJSON(&pretty, payload); err != nil {
		t.Fatalf("WriteJSON error = %v", err)
	}

	wantPretty := "{\n  \"name\": \"a<b&c>\",\n  \"url\": \"https://example.com?a=1&b=2\"\n}\n"
	if pretty.String() != wantPretty {
		t.Fatalf("WriteJSON =\n%s\nwant:\n%s", pretty.String(), wantPretty)
	}

	var (
		nilSlice []string
		sliceBuf bytes.Buffer
	)

	if err := WriteJSONSlice(&sliceBuf, nilSlice); err != nil {
		t.Fatalf("WriteJSONSlice(nil) error = %v", err)
	}

	if sliceBuf.String() != "[]\n" {
		t.Fatalf("WriteJSONSlice(nil) = %q, want %q", sliceBuf.String(), "[]\n")
	}

	var line bytes.Buffer
	if err := WriteJSONLine(&line, payload); err != nil {
		t.Fatalf("WriteJSONLine error = %v", err)
	}

	wantLine := "{\"name\":\"a<b&c>\",\"url\":\"https://example.com?a=1&b=2\"}\n"
	if line.String() != wantLine {
		t.Fatalf("WriteJSONLine = %q, want %q", line.String(), wantLine)
	}

	// Bidi controls must be escaped as \uXXXX inside JSON output.
	var bidiBuf bytes.Buffer
	if err := WriteJSON(&bidiBuf, map[string]string{"msg": "safe\u202espoof"}); err != nil {
		t.Fatalf("WriteJSON(bidi) error = %v", err)
	}

	if strings.ContainsRune(bidiBuf.String(), '\u202e') ||
		!strings.Contains(bidiBuf.String(), `\u202e`) {
		t.Fatalf("expected escaped bidi in JSON, got %q", bidiBuf.String())
	}

	// Nested nil slices normalize to [].
	type nested struct {
		Items []string `json:"items"`
	}

	var normBuf bytes.Buffer
	if err := WriteJSONNormalized(&normBuf, nested{Items: nil}); err != nil {
		t.Fatalf("WriteJSONNormalized error = %v", err)
	}

	if !strings.Contains(normBuf.String(), `"items": []`) {
		t.Fatalf("expected empty array for nested nil slice, got %q", normBuf.String())
	}

	var arrayBuf bytes.Buffer
	if err := WriteJSONNormalized(&arrayBuf, [2][]string{nil, {"a"}}); err != nil {
		t.Fatalf("WriteJSONNormalized(array) error = %v", err)
	}

	wantArray := "[\n  [],\n  [\n    \"a\"\n  ]\n]\n"
	if arrayBuf.String() != wantArray {
		t.Fatalf("WriteJSONNormalized(array) = %q, want %q", arrayBuf.String(), wantArray)
	}
}

func TestOpenInputCreateOutputAndAtomicWriteFile(t *testing.T) {
	t.Parallel()

	if _, err := OpenInput("  ", nil); err == nil {
		t.Fatal("expected error for empty OpenInput path")
	}

	if _, err := CreateOutput("", nil); err == nil {
		t.Fatal("expected error for empty CreateOutput path")
	}

	if err := AtomicWriteFile(" ", []byte("x"), 0); err == nil {
		t.Fatal("expected error for empty AtomicWriteFile path")
	}

	stdinMock := &trackingCloser{Reader: strings.NewReader("hello"), Writer: nil}

	rc, err := OpenInput("-", stdinMock)
	if err != nil {
		t.Fatalf("OpenInput(-) error = %v", err)
	}

	gotIn, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll error = %v", err)
	}

	if string(gotIn) != "hello" {
		t.Fatalf("input = %q, want hello", gotIn)
	}

	if err := rc.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if stdinMock.closed {
		t.Fatal("OpenInput(-) Close must not close caller stdin")
	}

	var outBuf bytes.Buffer

	stdoutMock := &trackingCloser{Reader: nil, Writer: &outBuf}

	wc, err := CreateOutput("-", stdoutMock)
	if err != nil {
		t.Fatalf("CreateOutput(-) error = %v", err)
	}

	if _, err := io.WriteString(wc, "world"); err != nil {
		t.Fatalf("WriteString error = %v", err)
	}

	if err := wc.Close(); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if stdoutMock.closed {
		t.Fatal("CreateOutput(-) Close must not close caller stdout")
	}

	if outBuf.String() != "world" {
		t.Fatalf("output = %q, want world", outBuf.String())
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "config.yaml")

	if err := AtomicWriteFile(target, []byte("v1\n"), 0o600); err != nil {
		t.Fatalf("AtomicWriteFile(v1) error = %v", err)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat error = %v", err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 0600", info.Mode().Perm())
	}

	if err := AtomicWriteFile(target, []byte("v2\n"), 0); err != nil {
		t.Fatalf("AtomicWriteFile(v2) error = %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile error = %v", err)
	}

	if string(data) != "v2\n" {
		t.Fatalf("content = %q, want v2\\n", data)
	}

	inFile, err := OpenInput(target, nil)
	if err != nil {
		t.Fatalf("OpenInput(file) error = %v", err)
	}

	fileBytes, err := io.ReadAll(inFile)
	_ = inFile.Close()

	if err != nil || string(fileBytes) != "v2\n" {
		t.Fatalf("OpenInput(file) = (%q, %v), want v2\\n", fileBytes, err)
	}

	outPath := filepath.Join(dir, "out.txt")

	outFile, err := CreateOutput(outPath, nil)
	if err != nil {
		t.Fatalf("CreateOutput(file) error = %v", err)
	}

	_, _ = io.WriteString(outFile, "saved")
	_ = outFile.Close()

	saved, err := os.ReadFile(outPath)
	if err != nil || string(saved) != "saved" {
		t.Fatalf("CreateOutput(file) = (%q, %v), want saved", saved, err)
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		t.Fatalf("ReadDir error = %v", err)
	}

	if len(entries) != 1 {
		t.Fatalf("expected 1 file in target dir (no leftover temp files), got %d", len(entries))
	}
}

func TestConfirmNonTTYAndInteractiveAnswers(t *testing.T) {
	t.Parallel()

	t.Run("yes bypasses prompt", func(t *testing.T) {
		t.Parallel()

		var out bytes.Buffer

		ok, err := Confirm(strings.NewReader(""), &out, "Delete cluster?", true)
		if err != nil || !ok {
			t.Fatalf("Confirm(yes=true) = (%v, %v), want (true, nil)", ok, err)
		}

		if out.Len() != 0 {
			t.Fatalf("prompt output = %q, want empty", out.String())
		}
	})

	t.Run("non-TTY without yes returns ErrNonInteractiveConfirm", func(t *testing.T) {
		t.Parallel()

		var out bytes.Buffer

		ok, err := Confirm(strings.NewReader("y\n"), &out, "Delete cluster?", false)
		if ok || !errors.Is(err, ErrNonInteractiveConfirm) {
			t.Fatalf("Confirm = (%v, %v), want (false, ErrNonInteractiveConfirm)", ok, err)
		}
	})

	t.Run("pre-canceled context fails even with yes=true", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		var out bytes.Buffer

		ok, err := ConfirmContext(ctx, strings.NewReader(""), &out, "Delete?", true)
		if ok || !errors.Is(err, context.Canceled) {
			t.Fatalf("ConfirmContext = (%v, %v), want (false, context.Canceled)", ok, err)
		}
	})

	t.Run("nil writer does not panic", func(t *testing.T) {
		t.Parallel()

		got, err := confirmPrompt(
			t.Context(),
			strings.NewReader("y\n"),
			nil,
			"Proceed?",
			false,
			true,
		)
		if err != nil || !got {
			t.Fatalf("confirmPrompt(nil w) = (%v, %v), want (true, nil)", got, err)
		}
	})

	t.Run("context cancellation wakes blocked pipe reader cleanly", func(t *testing.T) {
		t.Parallel()

		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe error = %v", err)
		}
		defer func() {
			_ = pr.Close()
			_ = pw.Close()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()

		var out bytes.Buffer

		start := time.Now()
		ok, err := confirmPrompt(ctx, pr, &out, "Proceed?", false, true)
		elapsed := time.Since(start)

		if ok || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("confirmPrompt = (%v, %v), want (false, DeadlineExceeded)", ok, err)
		}

		if elapsed > time.Second {
			t.Fatalf("cancellation took %v, expected prompt wakeup", elapsed)
		}
	})

	cases := []struct {
		name  string
		input string
		want  bool
	}{
		{name: "empty defaults safe N", input: "\n", want: false},
		{name: "lowercase y", input: "y\n", want: true},
		{name: "uppercase Y", input: "Y\n", want: true},
		{name: "lowercase yes", input: "yes\n", want: true},
		{name: "uppercase YES", input: "YES\n", want: true},
		{name: "lowercase n", input: "n\n", want: false},
		{name: "uppercase NO", input: "NO\n", want: false},
		{name: "eof defaults safe N", input: "", want: false},
		{name: "invalid reprompts then yes", input: "maybe\nyes\n", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			got, err := confirmPrompt(
				t.Context(),
				strings.NewReader(tc.input),
				&out,
				"Delete cluster?",
				false,
				true,
			)
			if err != nil {
				t.Fatalf("confirmPrompt error = %v", err)
			}

			if got != tc.want {
				t.Fatalf("confirmPrompt(%q) = %v, want %v", tc.input, got, tc.want)
			}

			if !strings.Contains(out.String(), "Delete cluster? [y/N]: ") {
				t.Fatalf("unexpected prompt text: %q", out.String())
			}
		})
	}
}

func TestPageWritesDirectlyWhenPiped(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	content := strings.Repeat("line\n", 200)

	if err := Page(t.Context(), &stdout, &stderr, content); err != nil {
		t.Fatalf("Page() error = %v", err)
	}

	if stdout.String() != content {
		t.Fatal("piped Page() output mismatch")
	}
}

func openTestTTY(t *testing.T) (*os.File, func()) {
	t.Helper()

	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, func() {}
	}

	if !IsTerminal(ptmx) {
		_ = ptmx.Close()
		return nil, func() {}
	}

	return ptmx, func() {
		_ = ptmx.Close()
	}
}
