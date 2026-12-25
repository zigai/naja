package term

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	xterm "golang.org/x/term"
)

const (
	restoreTerminalSeq = "\x1b[?25h\x1b[?1049l"
	shortCommitLen     = 7
	maxUnwrapHops      = 16
	invalidFD          = ^uintptr(0)
)

var (
	// ErrNonInteractiveConfirm indicates a confirmation prompt was required without a TTY or --yes.
	ErrNonInteractiveConfirm = errors.New(
		"confirmation required in non-interactive mode; pass --yes to confirm",
	)

	// ErrNonInteractiveEdit indicates an interactive editor was requested without a terminal.
	ErrNonInteractiveEdit = errors.New("interactive editor requires a terminal")

	// ErrEditAborted indicates the editor exited with an error or yielded no changes.
	ErrEditAborted = errors.New("edit aborted")

	// ErrEditUnchanged indicates the edited buffer was unchanged or empty.
	ErrEditUnchanged = fmt.Errorf("%w: buffer unchanged", ErrEditAborted)

	errEmptyPath = errors.New("path cannot be empty")
)

type fdProvider interface {
	Fd() uintptr
}

type writerUnwrapper interface {
	Unwrap() io.Writer
}

type readerUnwrapper interface {
	Unwrap() io.Reader
}

type flusher interface {
	Flush() error
}

type readDeadlineSetter interface {
	SetReadDeadline(t time.Time) error
}

type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error {
	return nil
}

// VersionInfo holds application version, VCS commit, build date, and dirty metadata.
//
//exhaustruct:optional
type VersionInfo struct {
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
	Date    string `json:"date,omitempty"`
	Dirty   bool   `json:"dirty,omitempty"`
}

// EditOptions configures Edit.
//
//exhaustruct:optional
type EditOptions struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	Ext        string
	Pattern    string
	NonTTYHint string
	AllowEmpty bool
}

// Guard saves initial cooked terminal state and restores cursor visibility and alternate screen
// mode on normal return, signals, or panics.
type Guard struct {
	mu       sync.Mutex
	restored bool
	fd       int
	state    *xterm.State
	hasState bool
	w        io.Writer
}

// NewGuard captures cooked terminal state from w (when backed by a TTY) and restores w on Restore.
func NewGuard(w io.Writer) *Guard {
	return NewGuardFor(w, w)
}

// NewGuardFor captures cooked terminal state from stateTarget (falling back to w) and writes
// restore sequences to w on Restore.
func NewGuardFor(stateTarget any, w io.Writer) *Guard {
	g := &Guard{
		mu:       sync.Mutex{},
		restored: false,
		fd:       0,
		state:    nil,
		hasState: false,
		w:        w,
	}

	if fd, ok := lookupTerminalFD(stateTarget); ok {
		if st, err := xterm.GetState(fd); err == nil && st != nil {
			g.fd = fd
			g.state = st
			g.hasState = true
		}
	} else if fd, ok := lookupTerminalFD(w); ok {
		if st, err := xterm.GetState(fd); err == nil && st != nil {
			g.fd = fd
			g.state = st
			g.hasState = true
		}
	}

	return g
}

// HasState reports whether Guard captured an initial cooked terminal state.
func (g *Guard) HasState() bool {
	if g == nil {
		return false
	}

	return g.hasState
}

// Restore idempotently restores cooked terminal state, shows the cursor, exits alternate screen
// mode, and flushes w if w supports Flush. A terminal whose foreground process group is not this
// process's is left unchanged.
func (g *Guard) Restore() {
	if g == nil {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.restored {
		return
	}

	g.restored = true

	// Changing a terminal from the background stops the process with SIGTTOU.
	if g.hasState && g.state != nil && !inBackground(g.fd) {
		_ = xterm.Restore(g.fd, g.state)
	}

	Restore(g.w)
}

// Resolve fills empty fields from [runtime/debug.ReadBuildInfo] when available.
func (v VersionInfo) Resolve() VersionInfo {
	out := v
	if bi, ok := debug.ReadBuildInfo(); ok {
		out = applyBuildInfo(out, bi)
	}

	if out.Version == "" {
		out.Version = "dev"
	}

	return out
}

// Format renders the version string with optional commit, dirty, and build date metadata.
func (v VersionInfo) Format() string {
	resolved := v.Resolve()

	var meta []string
	if resolved.Commit != "" {
		meta = append(meta, resolved.Commit)
	}

	if resolved.Dirty && !strings.HasSuffix(resolved.Commit, "-dirty") {
		meta = append(meta, "dirty")
	}

	if resolved.Date != "" {
		meta = append(meta, resolved.Date)
	}

	if len(meta) == 0 {
		return resolved.Version
	}

	return fmt.Sprintf("%s (%s)", resolved.Version, strings.Join(meta, ", "))
}

// ColorEnabled reports whether ANSI color output should be enabled for w.
// Precedence: NO_COLOR != "" / NOCOLOR != "" / TERM=dumb (off) > CLICOLOR_FORCE != "" && != "0" (on) > TTY.
func ColorEnabled(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("NOCOLOR") != "" {
		return false
	}

	if os.Getenv("TERM") == "dumb" {
		return false
	}

	if force := os.Getenv("CLICOLOR_FORCE"); force != "" && force != "0" {
		return true
	}

	return IsTerminal(w)
}

// IsTerminal reports whether v (or an unwrapped underlying stream) is backed by an interactive
// terminal file descriptor.
func IsTerminal(v any) bool {
	_, ok := lookupTerminalFD(v)

	return ok
}

// Size returns the terminal width and height for w when backed by a TTY or COLUMNS/LINES.
func Size(w io.Writer) (int, int, bool) {
	width := 0
	height := 0

	if fd, ok := lookupTerminalFD(w); ok {
		if tw, th, err := xterm.GetSize(fd); err == nil {
			width = tw
			height = th
		}
	}

	if cols := os.Getenv("COLUMNS"); cols != "" {
		if parsed, err := strconv.Atoi(cols); err == nil && parsed > 0 {
			width = parsed
		}
	}

	if lines := os.Getenv("LINES"); lines != "" {
		if parsed, err := strconv.Atoi(lines); err == nil && parsed > 0 {
			height = parsed
		}
	}

	return width, height, width > 0 || height > 0
}

// Width returns the terminal column width for w, preferring COLUMNS, then term.GetSize,
// and falling back to fallback when unavailable.
func Width(w io.Writer, fallback int) int {
	if cols := os.Getenv("COLUMNS"); cols != "" {
		if parsed, err := strconv.Atoi(cols); err == nil && parsed > 0 {
			return parsed
		}
	}

	if fd, ok := lookupTerminalFD(w); ok {
		if width, _, err := xterm.GetSize(fd); err == nil && width > 0 {
			return width
		}
	}

	return fallback
}

// Restore writes cursor-show and alternate-screen-exit escape sequences to w when w is a TTY, then
// flushes w if w supports Flush. The sequences are not written from a background process group.
func Restore(w io.Writer) {
	fd, ok := lookupTerminalFD(w)
	if !ok {
		return
	}

	if !inBackground(fd) {
		_, _ = io.WriteString(w, restoreTerminalSeq)
	}

	flushWriter(w)
}

// Page writes content directly to stdout unless stdout is a TTY and content exceeds the terminal
// height, in which case it invokes $PAGER (split with shell quoting) or "less -FIRX" when unset.
// A background process writes content directly.
func Page(ctx context.Context, stdout io.Writer, stderr io.Writer, content string) error {
	if !IsTerminal(stdout) {
		return writeString(stdout, content)
	}

	_, height, _ := Size(stdout)
	if height <= 0 || strings.Count(content, "\n") < height {
		return writeString(stdout, content)
	}

	args := resolvePagerArgs(os.Getenv("PAGER"))
	if len(args) == 0 {
		return writeString(stdout, content)
	}

	return runPager(ctx, args, content, stdout, stderr)
}

// Edit opens content in the user's configured editor ($VISUAL, $EDITOR, or vi/notepad) using a
// 0600 temporary file and returns the modified buffer.
func Edit(ctx context.Context, content string, opts EditOptions) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("edit canceled: %w", err)
	}

	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}

	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}

	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	if !IsTerminal(stdin) || !IsTerminal(stdout) {
		if opts.NonTTYHint != "" {
			return "", fmt.Errorf("%w: %s", ErrNonInteractiveEdit, opts.NonTTYHint)
		}

		return "", ErrNonInteractiveEdit
	}

	pattern := opts.Pattern
	if pattern == "" {
		pattern = "edit-*" + opts.Ext
	}

	tmp, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", fmt.Errorf("create edit temp file: %w", err)
	}

	tmpPath := tmp.Name()

	defer func() {
		_ = os.Remove(tmpPath)
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod edit temp file: %w", err)
	}

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write edit temp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close edit temp file: %w", err)
	}

	args := resolveEditorArgs()
	cmdArgs := append(slices.Clone(args[1:]), tmpPath)

	cmd := exec.CommandContext(ctx, args[0], cmdArgs...)
	cmd.Stdin = unwrapStdFileReader(stdin)
	cmd.Stdout = unwrapStdFileWriter(stdout)
	cmd.Stderr = unwrapStdFileWriter(stderr)

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %w", ErrEditAborted, err)
	}

	updatedBytes, err := os.ReadFile(tmpPath)
	if err != nil {
		return "", fmt.Errorf("read edit temp file: %w", err)
	}

	updated := string(updatedBytes)
	if updated == content || (!opts.AllowEmpty && strings.TrimSpace(updated) == "") {
		return "", ErrEditUnchanged
	}

	return updated, nil
}

// WriteJSON writes v to w as 2-space indented JSON without HTML escaping and with hostile
// Unicode bidirectional control runes escaped as \uXXXX sequences.
func WriteJSON(w io.Writer, v any) error {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")

	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode json: %w", err)
	}

	if _, err := w.Write(EscapeBidiJSON(buf.Bytes())); err != nil {
		return fmt.Errorf("write json: %w", err)
	}

	return nil
}

// WriteJSONNormalized normalizes nil slices inside v (recursively across maps, slices, and
// structs) to empty JSON arrays [] before writing 2-space indented JSON to w.
func WriteJSONNormalized(w io.Writer, v any) error {
	return WriteJSON(w, NormalizeNilSlices(v))
}

// WriteJSONSlice writes items to w as 2-space indented JSON, encoding nil slices as [].
func WriteJSONSlice[T any](w io.Writer, items []T) error {
	out := items
	if out == nil {
		out = []T{}
	}

	return WriteJSON(w, out)
}

// WriteJSONLine writes v to w as a single compact NDJSON line without HTML escaping and with
// hostile Unicode bidirectional control runes escaped as \uXXXX sequences.
func WriteJSONLine(w io.Writer, v any) error {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("encode json line: %w", err)
	}

	if _, err := w.Write(EscapeBidiJSON(buf.Bytes())); err != nil {
		return fmt.Errorf("write json line: %w", err)
	}

	return nil
}

// EscapeBidiJSON replaces raw UTF-8 Unicode bidirectional control runes inside JSON bytes with
// valid \uXXXX JSON escape sequences so terminal output cannot be spoofed.
func EscapeBidiJSON(data []byte) []byte {
	hasBidi := false

	for i := 0; i < len(data); {
		if data[i] < utf8.RuneSelf {
			i++
			continue
		}

		r, size := utf8.DecodeRune(data[i:])
		if isBidiControl(r) {
			hasBidi = true
			break
		}

		i += size
	}

	if !hasBidi {
		return data
	}

	var b bytes.Buffer
	b.Grow(len(data) + 16)

	for i := 0; i < len(data); {
		if data[i] < utf8.RuneSelf {
			b.WriteByte(data[i])
			i++

			continue
		}

		r, size := utf8.DecodeRune(data[i:])
		if isBidiControl(r) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.Write(data[i : i+size])
		}

		i += size
	}

	return b.Bytes()
}

// NormalizeNilSlices returns a JSON-equivalent value with nil slices (top-level or nested inside
// maps, slices, arrays, and structs) converted to empty [] slices so JSON output never emits null
// arrays.
func NormalizeNilSlices(v any) any {
	if v == nil {
		return nil
	}

	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice && rv.IsNil() {
		return []any{}
	}

	normalized, changed := normalizeReflectValue(rv)
	if !changed {
		return v
	}

	return normalized.Interface()
}

func normalizeReflectValue(rv reflect.Value) (reflect.Value, bool) {
	if !rv.IsValid() {
		return rv, false
	}

	if rv.CanInterface() {
		if _, ok := reflect.TypeAssert[json.Marshaler](rv); ok {
			return rv, false
		}
	}

	switch rv.Kind() { //nolint:exhaustive // only composite container kinds need recursive nil-slice normalization
	case reflect.Interface:
		if rv.IsNil() {
			return rv, false
		}

		inner, changed := normalizeReflectValue(rv.Elem())
		if !changed {
			return rv, false
		}

		out := reflect.New(rv.Type()).Elem()
		out.Set(inner)

		return out, true
	case reflect.Pointer:
		if rv.IsNil() {
			return rv, false
		}

		inner, changed := normalizeReflectValue(rv.Elem())
		if !changed {
			return rv, false
		}

		ptr := reflect.New(inner.Type())
		ptr.Elem().Set(inner)

		return ptr, true
	case reflect.Slice:
		return normalizeReflectSlice(rv)
	case reflect.Array:
		return normalizeReflectArray(rv)
	case reflect.Map:
		return normalizeReflectMap(rv)
	case reflect.Struct:
		return normalizeReflectStruct(rv)
	default:
		return rv, false
	}
}

func normalizeReflectSlice(rv reflect.Value) (reflect.Value, bool) {
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		return rv, false
	}

	if rv.IsNil() {
		return reflect.MakeSlice(rv.Type(), 0, 0), true
	}

	changed := false
	out := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())

	for i := range rv.Len() {
		elem, c := normalizeReflectValue(rv.Index(i))
		if c {
			changed = true
		}

		out.Index(i).Set(elem)
	}

	if !changed {
		return rv, false
	}

	return out, true
}

func normalizeReflectMap(rv reflect.Value) (reflect.Value, bool) {
	if rv.IsNil() {
		return rv, false
	}

	changed := false
	out := reflect.MakeMapWithSize(rv.Type(), rv.Len())

	iter := rv.MapRange()
	for iter.Next() {
		val, c := normalizeReflectValue(iter.Value())
		if c {
			changed = true
		}

		out.SetMapIndex(iter.Key(), val)
	}

	if !changed {
		return rv, false
	}

	return out, true
}

func normalizeReflectStruct(rv reflect.Value) (reflect.Value, bool) {
	changed := false
	out := reflect.New(rv.Type()).Elem()
	out.Set(rv)

	for i := range rv.NumField() {
		field := out.Field(i)
		if !field.CanSet() {
			continue
		}

		val, c := normalizeReflectValue(field)
		if c {
			changed = true

			field.Set(val)
		}
	}

	if !changed {
		return rv, false
	}

	return out, true
}

func normalizeReflectArray(rv reflect.Value) (reflect.Value, bool) {
	if rv.Type().Elem().Kind() == reflect.Uint8 {
		return rv, false
	}

	var out reflect.Value

	for i := range rv.Len() {
		elem, changed := normalizeReflectValue(rv.Index(i))
		if !changed {
			continue
		}

		if !out.IsValid() {
			out = reflect.New(rv.Type()).Elem()
			out.Set(rv)
		}

		out.Index(i).Set(elem)
	}

	if !out.IsValid() {
		return rv, false
	}

	return out, true
}

// OpenInput opens path for reading, mapping "-" to stdin without closing stdin on Close.
func OpenInput(path string, stdin io.Reader) (io.ReadCloser, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("open input: %w", errEmptyPath)
	}

	if path == "-" {
		in := stdin
		if in == nil {
			in = os.Stdin
		}

		return io.NopCloser(in), nil
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open input %q: %w", path, err)
	}

	return f, nil
}

// CreateOutput opens path for writing, mapping "-" to stdout without closing stdout on Close.
func CreateOutput(path string, stdout io.Writer) (io.WriteCloser, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("create output: %w", errEmptyPath)
	}

	if path == "-" {
		out := stdout
		if out == nil {
			out = os.Stdout
		}

		return nopWriteCloser{Writer: out}, nil
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create output %q: %w", path, err)
	}

	return f, nil
}

// AtomicWriteFile writes data to a temporary sibling file, syncs, sets permissions, and renames
// into path atomically. Mode 0 defaults to 0644.
func AtomicWriteFile(path string, data []byte, mode os.FileMode) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("atomic write file: %w", errEmptyPath)
	}

	fileMode := mode
	if fileMode == 0 {
		fileMode = 0o644
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	tmpPath := tmp.Name()
	cleanup := true

	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}

	if err := tmp.Chmod(fileMode); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}

	cleanup = false

	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync parent directory: %w", err)
	}

	return nil
}

// Confirm prompts the operator with a safe [y/N] default. When yes is true it returns true
// immediately. When r is not a terminal and yes is false it returns ErrNonInteractiveConfirm.
func Confirm(r io.Reader, w io.Writer, prompt string, yes bool) (bool, error) {
	return ConfirmContext(context.Background(), r, w, prompt, yes)
}

// ConfirmContext prompts the operator with a safe [y/N] default and honors ctx cancellation.
func ConfirmContext(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	prompt string,
	yes bool,
) (bool, error) {
	return confirmPrompt(ctx, r, w, prompt, yes, IsTerminal(r))
}

type confirmReadResult struct {
	line string
	err  error
}

func confirmPrompt(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	prompt string,
	yes bool,
	interactive bool,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("confirm canceled: %w", err)
	}

	if yes {
		return true, nil
	}

	if !interactive {
		return false, ErrNonInteractiveConfirm
	}

	out := w
	if out == nil {
		out = io.Discard
	}

	reader := bufio.NewReader(r)
	promptLine := formatConfirmPrompt(prompt)

	for {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("confirm canceled: %w", err)
		}

		if _, err := io.WriteString(out, promptLine); err != nil {
			return false, fmt.Errorf("write prompt: %w", err)
		}

		line, readErr, canceled, cancelErr := readLineContext(ctx, r, reader)
		if canceled {
			return false, cancelErr
		}

		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return false, fmt.Errorf("read confirmation: %w", readErr)
		}

		if confirmed, decided := parseConfirmAnswer(line); decided {
			return confirmed, nil
		}

		if errors.Is(readErr, io.EOF) {
			return false, nil
		}

		if _, err := fmt.Fprintln(out, "Please answer yes or no."); err != nil {
			return false, fmt.Errorf("write reprompt: %w", err)
		}
	}
}

func readLineDeadlineFallback(
	ctx context.Context,
	r io.Reader,
	reader *bufio.Reader,
) (string, error, bool, error) {
	deadlineTarget := findReadDeadlineSetter(r)
	ch := make(chan confirmReadResult, 1)

	go func() {
		line, err := reader.ReadString('\n')
		ch <- confirmReadResult{line: line, err: err}
	}()

	select {
	case res := <-ch:
		if deadlineTarget != nil {
			_ = deadlineTarget.SetReadDeadline(time.Time{})
		}

		return res.line, res.err, false, nil
	case <-ctx.Done():
		if deadlineTarget != nil {
			if err := deadlineTarget.SetReadDeadline(time.Now()); err == nil {
				<-ch

				_ = deadlineTarget.SetReadDeadline(time.Time{})
			}
		}

		return "", nil, true, fmt.Errorf("confirm canceled: %w", ctx.Err())
	}
}

func formatConfirmPrompt(prompt string) string {
	promptText := strings.TrimSpace(prompt)
	if strings.Contains(promptText, "[y/N]") {
		return promptText + " "
	}

	return promptText + " [y/N]: "
}

func parseConfirmAnswer(line string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "n", "no":
		return false, true
	case "y", "yes":
		return true, true
	default:
		return false, false
	}
}

func resolvePagerArgs(pagerEnv string) []string {
	trimmed := strings.TrimSpace(pagerEnv)
	if trimmed == "" {
		return []string{"less", "-FIRX"}
	}

	return splitShellWords(trimmed)
}

func resolveEditorArgs() []string {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			if args := splitShellWords(val); len(args) > 0 {
				return args
			}
		}
	}

	if runtime.GOOS == "windows" {
		return []string{"notepad"}
	}

	return []string{"vi"}
}

func splitShellWords(s string) []string {
	var (
		args     []string
		buf      strings.Builder
		inSingle bool
		inDouble bool
		escaped  bool
		hasToken bool
	)

	flush := func() {
		if hasToken {
			args = append(args, buf.String())
			buf.Reset()

			hasToken = false
		}
	}

	for _, r := range s {
		if escaped {
			buf.WriteRune(r)

			escaped = false
			hasToken = true

			continue
		}

		if inSingle {
			if r == '\'' {
				inSingle = false
			} else {
				buf.WriteRune(r)
			}

			hasToken = true

			continue
		}

		if inDouble {
			switch r {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			default:
				buf.WriteRune(r)
			}

			hasToken = true

			continue
		}

		switch {
		case r == '\\':
			escaped = true
			hasToken = true
		case r == '\'':
			inSingle = true
			hasToken = true
		case r == '"':
			inDouble = true
			hasToken = true
		case unicode.IsSpace(r):
			flush()
		default:
			buf.WriteRune(r)

			hasToken = true
		}
	}

	if escaped {
		buf.WriteByte('\\')
	}

	flush()

	return args
}

func lookupTerminalFD(v any) (int, bool) {
	cur := v

	for range maxUnwrapHops {
		if cur == nil {
			return 0, false
		}

		if f, ok := cur.(fdProvider); ok {
			raw := f.Fd()
			if raw == invalidFD {
				return 0, false
			}

			fd := int(raw)
			if !xterm.IsTerminal(fd) {
				return 0, false
			}

			return fd, true
		}

		switch u := cur.(type) {
		case writerUnwrapper:
			cur = u.Unwrap()
		case readerUnwrapper:
			cur = u.Unwrap()
		default:
			return 0, false
		}
	}

	return 0, false
}

func unwrapStdFileWriter(w io.Writer) io.Writer {
	cur := w

	for range maxUnwrapHops {
		if cur == nil {
			return w
		}

		if f, ok := cur.(*os.File); ok {
			return f
		}

		u, ok := cur.(writerUnwrapper)
		if !ok {
			return w
		}

		cur = u.Unwrap()
	}

	return w
}

func unwrapStdFileReader(r io.Reader) io.Reader {
	cur := r

	for range maxUnwrapHops {
		if cur == nil {
			return r
		}

		if f, ok := cur.(*os.File); ok {
			return f
		}

		u, ok := cur.(readerUnwrapper)
		if !ok {
			return r
		}

		cur = u.Unwrap()
	}

	return r
}

func findReadDeadlineSetter(r io.Reader) readDeadlineSetter {
	cur := r

	for range maxUnwrapHops {
		if cur == nil {
			return nil
		}

		if d, ok := cur.(readDeadlineSetter); ok {
			return d
		}

		u, ok := cur.(readerUnwrapper)
		if !ok {
			return nil
		}

		cur = u.Unwrap()
	}

	return nil
}

func flushWriter(w io.Writer) {
	cur := w

	for range maxUnwrapHops {
		if cur == nil {
			return
		}

		if f, ok := cur.(flusher); ok {
			_ = f.Flush()
			return
		}

		u, ok := cur.(writerUnwrapper)
		if !ok {
			return
		}

		cur = u.Unwrap()
	}
}

func writeString(w io.Writer, s string) error {
	if _, err := io.WriteString(w, s); err != nil {
		return fmt.Errorf("write output: %w", err)
	}

	return nil
}

func applyBuildInfo(out VersionInfo, bi *debug.BuildInfo) VersionInfo {
	if out.Version == "" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		out.Version = bi.Main.Version
	}

	revision, date, modified := extractVCSSettings(bi.Settings)
	if out.Date == "" && date != "" {
		out.Date = date
	}

	if out.Commit == "" && revision != "" {
		if len(revision) > shortCommitLen {
			revision = revision[:shortCommitLen]
		}

		out.Commit = revision
	}

	if modified {
		out.Dirty = true
	}

	return out
}

func extractVCSSettings(settings []debug.BuildSetting) (string, string, bool) {
	var (
		revision string
		date     string
		modified bool
	)

	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.time":
			date = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}

	return revision, date, modified
}
