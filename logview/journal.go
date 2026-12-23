package logview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	journalWaitDelay   = time.Second
	baseArgsInitCap    = 4
	syslogEmerg        = 0
	syslogAlert        = 1
	syslogCrit         = 2
	syslogErr          = 3
	syslogWarn         = 4
	syslogNotice       = 5
	syslogInfo         = 6
	syslogDebug        = 7
	journalBinary      = "journalctl"
	journalStreamLabel = "journalctl"
)

// JournalRunner starts a journalctl invocation and returns its stdout stream and a wait function.
// Set on JournalSource.Runner to inject fake streams in tests.
type JournalRunner func(ctx context.Context, args []string) (io.ReadCloser, func() error, error)

// JournalSource reads and follows records from systemd journald via journalctl --output=json.
//
//exhaustruct:optional
type JournalSource struct {
	Unit      string
	User      bool
	ExtraArgs []string
	Runner    JournalRunner
}

// CommandString returns the human-readable journalctl command used by `logs path`.
func (s JournalSource) CommandString() string {
	return journalBinary + " " + strings.Join(s.baseArgs(), " ")
}

// Show streams matching journald entries to w with bounded record reads, filter-before-tail,
// true -n 0 and -w -n 0 fast paths, and cursor-based follow handoff.
func (s JournalSource) Show(ctx context.Context, w io.Writer, opts ViewOptions) error {
	if !opts.Watch && !opts.All && opts.Lines == 0 {
		return nil
	}

	maxBytes, _ := resolveViewDefaults(opts)

	runner := s.Runner
	if runner == nil {
		runner = defaultJournalRunner
	}

	if opts.Watch && !opts.All && opts.Lines == 0 {
		args := append(s.baseArgs(), "--output=json", "--no-pager", "--follow", "--lines=0")
		return streamJournalFollow(ctx, w, runner, args, opts, maxBytes)
	}

	records, lastCursor, err := readJournalHistory(ctx, runner, s.baseArgs(), opts, maxBytes)
	if err != nil {
		return err
	}

	if err := emitJournalHistory(w, records, opts); err != nil {
		return err
	}

	if !opts.Watch || ctx.Err() != nil {
		// Context cancellation ends the optional follow phase after history was
		// emitted; TestJournalFollowAndHistoryCancelWithOpenStream expects nil.
		//nolint:nilerr // reason: cancellation ends optional follow cleanly.
		return nil
	}

	return followJournalAfter(ctx, w, runner, s.baseArgs(), lastCursor, opts, maxBytes)
}

// DecodeJournalEntry parses one JSON line produced by `journalctl --output=json`.
// When MESSAGE itself is a JSON log object, its structured fields, level, component, and timestamp
// take precedence while preserving journald fallbacks.
func DecodeJournalEntry(line []byte) (Record, string, bool) {
	trimmed := bytes.TrimRight(line, "\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Record{}, "", false
	}

	var entry map[string]any
	if err := json.Unmarshal(trimmed, &entry); err != nil || entry == nil {
		return Record{}, "", false
	}

	cursor, _ := entry["__CURSOR"].(string)
	msg := extractJournalMessage(entry["MESSAGE"])
	comp, _ := entry["SYSLOG_IDENTIFIER"].(string)
	journalTime, hasTime := parseJournalTimestamp(entry["__REALTIME_TIMESTAMP"])
	journalLevel, hasLevel := parseSyslogPriority(entry["PRIORITY"])

	if embedded, ok := ParseLine([]byte(msg), comp); ok {
		return backfillRecordMeta(
			embedded,
			journalTime,
			hasTime,
			journalLevel,
			hasLevel,
		), cursor, true
	}

	return Record{
		Raw:        msg,
		Time:       journalTime,
		HasTime:    hasTime,
		Level:      journalLevel,
		HasLevel:   hasLevel,
		Component:  comp,
		Message:    msg,
		Structured: false,
	}, cursor, true
}

func (s JournalSource) baseArgs() []string {
	args := make([]string, 0, baseArgsInitCap+len(s.ExtraArgs))
	if s.User {
		args = append(args, "--user")
	}

	if s.Unit != "" {
		args = append(args, "--unit="+s.Unit)
	}

	args = append(args, s.ExtraArgs...)

	return args
}

func emitJournalHistory(w io.Writer, records []Record, opts ViewOptions) error {
	renderOpts := opts.Render
	if !opts.Watch && !opts.All && opts.Lines > 0 && !renderOpts.Relative && !renderOpts.JSON {
		now := time.Now()
		if renderOpts.Now != nil {
			now = renderOpts.Now()
		}

		renderOpts.SameDayElision = AllFromToday(records, now, resolveLocation(renderOpts))
	}

	for _, rec := range records {
		if err := WriteRecord(w, rec, renderOpts); err != nil {
			return err
		}
	}

	return nil
}

func followJournalAfter(
	ctx context.Context,
	w io.Writer,
	runner JournalRunner,
	baseArgs []string,
	lastCursor string,
	opts ViewOptions,
	maxBytes int,
) error {
	followArgs := append(slices.Clone(baseArgs), "--output=json", "--no-pager", "--follow")
	if lastCursor != "" {
		followArgs = append(followArgs, "--after-cursor="+lastCursor)
	} else {
		followArgs = append(followArgs, "--lines=0")
	}

	watchOpts := opts
	watchOpts.Render.SameDayElision = false

	return streamJournalFollow(ctx, w, runner, followArgs, watchOpts, maxBytes)
}

func defaultJournalRunner(ctx context.Context, args []string) (io.ReadCloser, func() error, error) {
	cmd := exec.CommandContext(ctx, journalBinary, args...)
	cmd.WaitDelay = journalWaitDelay

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("create journalctl stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer

	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start %s: %w", journalBinary, err)
	}

	waitFn := func() error {
		waitErr := cmd.Wait()
		if waitErr != nil && ctx.Err() == nil {
			msg := strings.TrimSpace(stderrBuf.String())
			if msg != "" {
				return fmt.Errorf("%s failed: %s: %w", journalBinary, msg, waitErr)
			}

			return fmt.Errorf("%s failed: %w", journalBinary, waitErr)
		}

		return nil
	}

	return stdout, waitFn, nil
}

func readJournalHistory(
	ctx context.Context,
	runner JournalRunner,
	baseArgs []string,
	opts ViewOptions,
	maxBytes int,
) ([]Record, string, error) {
	if ctx.Err() != nil {
		return nil, "", nil
	}

	reverseMode := !opts.All && opts.Lines > 0

	args := append(slices.Clone(baseArgs), "--output=json", "--no-pager")
	if reverseMode {
		args = append(args, "--reverse")
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stdout, waitFn, err := runner(streamCtx, args)
	if err != nil {
		return nil, "", err
	}

	cleanup := closeOnCancel(streamCtx, stdout)
	records, lastCursor, readErr := collectJournalLines(
		streamCtx,
		stdout,
		opts,
		maxBytes,
		reverseMode,
		cancel,
	)

	cleanup()

	waitErr := waitFn()

	if readErr != nil {
		return nil, "", readErr
	}

	if ctx.Err() != nil {
		return nil, "", nil
	}

	if waitErr != nil && streamCtx.Err() == nil {
		return nil, "", waitErr
	}

	if reverseMode {
		slices.Reverse(records)
	}

	return records, lastCursor, nil
}

func collectJournalLines(
	ctx context.Context,
	stdout io.Reader,
	opts ViewOptions,
	maxBytes int,
	reverseMode bool,
	cancel context.CancelFunc,
) ([]Record, string, error) {
	reader := bufio.NewReaderSize(stdout, readChunkSize)

	var (
		records    []Record
		lastCursor string
		lineNum    int64
	)

	for {
		if ctx.Err() != nil {
			// Cancellation stops collection as a clean end, matching the reader
			// cancellation branch; TestJournalFollowAndHistoryCancelWithOpenStream covers it.
			//nolint:nilerr // reason: canceled journal history stops cleanly with nil.
			return nil, "", nil
		}

		res, readErr := readBoundedLine(reader, maxBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if ctx.Err() != nil {
				//nolint:nilerr // reason: stream closed on context cancellation
				return nil, "", nil
			}

			cancel()

			return nil, "", fmt.Errorf("read %s output: %w", journalStreamLabel, readErr)
		}

		isEOF := errors.Is(readErr, io.EOF)
		if res.rawLen == 0 && isEOF {
			return records, lastCursor, nil
		}

		lineNum++

		rec, cursor, ok := processJournalLine(res.data, res.tooLong, lineNum, maxBytes, opts.Warn)
		lastCursor = updateJournalCursor(lastCursor, cursor, reverseMode)

		if ok && opts.Filter.Matches(rec) {
			records = append(records, rec)
		}

		if reverseMode && len(records) >= opts.Lines {
			cancel()
			return records, lastCursor, nil
		}

		if isEOF {
			return records, lastCursor, nil
		}
	}
}

func streamJournalFollow(
	ctx context.Context,
	w io.Writer,
	runner JournalRunner,
	args []string,
	opts ViewOptions,
	maxBytes int,
) error {
	if ctx.Err() != nil {
		// Cancellation before follow starts is a clean no-op; the Show cancellation
		// test TestJournalFollowAndHistoryCancelWithOpenStream requires nil.
		return nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stdout, waitFn, err := runner(streamCtx, args)
	if err != nil {
		return err
	}

	cleanup := closeOnCancel(streamCtx, stdout)

	readErr := drainJournalFollow(streamCtx, w, stdout, opts, maxBytes)
	if readErr != nil {
		// An idle `journalctl --follow` does not exit just because its stdout is closed.
		cancel()
	}

	cleanup()

	waitErr := waitFn()

	if readErr != nil {
		return readErr
	}

	if ctx.Err() != nil {
		// Cancellation kills the followed process; waitFn's exit error is expected
		// and the Show cancellation test expects nil after cleanup.
		return nil
	}

	return waitErr
}

func drainJournalFollow(
	ctx context.Context,
	w io.Writer,
	stdout io.Reader,
	opts ViewOptions,
	maxBytes int,
) error {
	reader := bufio.NewReaderSize(stdout, readChunkSize)

	var lineNum int64

	for {
		if ctx.Err() != nil {
			// Cancellation stops draining before the next line; the follow
			// cancellation test expects nil while the stream is still open.
			//nolint:nilerr // reason: canceled journal drain stops cleanly.
			return nil
		}

		res, readErr := readBoundedLine(reader, maxBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if ctx.Err() != nil {
				//nolint:nilerr // reason: journal stream closed on context cancellation
				return nil
			}

			return fmt.Errorf("read %s stream: %w", journalStreamLabel, readErr)
		}

		isEOF := errors.Is(readErr, io.EOF)
		if res.rawLen == 0 && isEOF {
			return nil
		}

		lineNum++

		rec, _, ok := processJournalLine(res.data, res.tooLong, lineNum, maxBytes, opts.Warn)
		if ok && opts.Filter.Matches(rec) {
			if err := WriteRecord(w, rec, opts.Render); err != nil {
				return err
			}
		}

		if isEOF {
			return nil
		}
	}
}

func closeOnCancel(ctx context.Context, c io.Closer) func() {
	var once sync.Once

	closeStream := func() {
		once.Do(func() {
			_ = c.Close()
		})
	}

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		select {
		case <-ctx.Done():
			closeStream()
		case <-stop:
		}
	}()

	return func() {
		close(stop)
		<-done
		closeStream()
	}
}

func processJournalLine(
	line []byte,
	tooLong bool,
	lineNum int64,
	maxBytes int,
	warn io.Writer,
) (Record, string, bool) {
	if tooLong {
		warnSkipped(
			warn,
			journalStreamLabel,
			lineNum,
			fmt.Sprintf("exceeds %d-byte record cap", maxBytes),
		)

		return Record{}, "", false
	}

	rec, cursor, ok := DecodeJournalEntry(line)
	if !ok {
		warnSkipped(warn, journalStreamLabel, lineNum, "malformed journal JSON entry")
		return Record{}, "", false
	}

	return rec, cursor, true
}

func updateJournalCursor(current string, candidate string, reverseMode bool) string {
	if candidate == "" {
		return current
	}

	if reverseMode && current != "" {
		return current
	}

	return candidate
}

func parseJournalTimestamp(raw any) (time.Time, bool) {
	rawUS, ok := raw.(string)
	if !ok {
		return time.Time{}, false
	}

	us, err := strconv.ParseInt(rawUS, 10, 64)
	if err != nil || us <= 0 {
		return time.Time{}, false
	}

	return time.UnixMicro(us).UTC(), true
}

func backfillRecordMeta(
	rec Record,
	journalTime time.Time,
	hasTime bool,
	journalLevel Level,
	hasLevel bool,
) Record {
	if !rec.HasTime && hasTime {
		rec.Time = journalTime
		rec.HasTime = true
	}

	if !rec.HasLevel && hasLevel {
		rec.Level = journalLevel
		rec.HasLevel = true
	}

	return rec
}

func extractJournalMessage(raw any) string {
	switch typed := raw.(type) {
	case string:
		return typed
	case []any:
		buf := make([]byte, 0, len(typed))
		for _, item := range typed {
			if n, ok := item.(float64); ok {
				buf = append(buf, byte(n))
			}
		}

		return string(buf)
	default:
		return ""
	}
}

func parseSyslogPriority(raw any) (Level, bool) {
	var p int

	switch typed := raw.(type) {
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(typed))
		if err != nil {
			return 0, false
		}

		p = n
	case float64:
		p = int(typed)
	default:
		return 0, false
	}

	switch p {
	case syslogEmerg, syslogAlert, syslogCrit:
		return LevelFatal, true
	case syslogErr:
		return LevelError, true
	case syslogWarn:
		return LevelWarn, true
	case syslogNotice, syslogInfo:
		return LevelInfo, true
	case syslogDebug:
		return LevelDebug, true
	default:
		return 0, false
	}
}
