package logview_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zigai/naja/logview"
)

func TestParseTimeFilterDurationsKeywordsAndFutureClockRollback(t *testing.T) {
	t.Parallel()

	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 10, 14, 30, 0, 0, loc)

	// Reject empty, whitespace, zero, and negative durations.
	for _, bad := range []string{"", "   ", "0s", "0m", "0h0m", "-5m", "-1h", "bogus"} {
		if _, err := logview.ParseTimeFilter(bad, now, loc); err == nil {
			t.Errorf("ParseTimeFilter(%q) succeeded, want error", bad)
		}
	}

	// Compound positive duration.
	got, err := logview.ParseTimeFilter("1w2d3h", now, loc)
	if err != nil {
		t.Fatalf("ParseTimeFilter(1w2d3h) error = %v", err)
	}

	want := now.Add(-(9*24*time.Hour + 3*time.Hour))
	if !got.Equal(want) {
		t.Fatalf("1w2d3h = %v, want %v", got, want)
	}

	// Today / yesterday start of day in display timezone.
	today, err := logview.ParseTimeFilter("today", now, loc)
	if err != nil || !today.Equal(time.Date(2026, 12, 10, 0, 0, 0, 0, loc)) {
		t.Fatalf("today = (%v, %v)", today, err)
	}

	yesterday, err := logview.ParseTimeFilter("yesterday", now, loc)
	if err != nil || !yesterday.Equal(time.Date(2026, 12, 9, 0, 0, 0, 0, loc)) {
		t.Fatalf("yesterday = (%v, %v)", yesterday, err)
	}

	// Past clock time stays today.
	pastClock, err := logview.ParseTimeFilter("09:15", now, loc)
	if err != nil || !pastClock.Equal(time.Date(2026, 12, 10, 9, 15, 0, 0, loc)) {
		t.Fatalf("09:15 = (%v, %v)", pastClock, err)
	}

	// Future clock time rolls back to yesterday.
	futureClock, err := logview.ParseTimeFilter("23:45", now, loc)
	if err != nil || !futureClock.Equal(time.Date(2026, 12, 9, 23, 45, 0, 0, loc)) {
		t.Fatalf("23:45 = (%v, %v), want yesterday 23:45", futureClock, err)
	}
}

func TestParseHumanDurationAndTimeBoundEndOfDayDST(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "   ", "0s", "-5m", "today", "2026-12-10"} {
		if _, err := logview.ParseHumanDuration(bad); err == nil {
			t.Errorf("ParseHumanDuration(%q) succeeded, want error", bad)
		}
	}

	dur, err := logview.ParseHumanDuration(" 1w2d3h4m5s10ms20us30ns ")
	if err != nil {
		t.Fatalf("ParseHumanDuration error = %v", err)
	}

	wantDur := 9*24*time.Hour + 3*time.Hour + 4*time.Minute + 5*time.Second +
		10*time.Millisecond + 20*time.Microsecond + 30*time.Nanosecond
	if dur != wantDur {
		t.Fatalf("ParseHumanDuration = %v, want %v", dur, wantDur)
	}

	loc := time.FixedZone("CET", 3600)
	now := time.Date(2026, 12, 10, 14, 30, 0, 0, loc)

	for _, tc := range []struct {
		expr string
		want time.Time
	}{
		{
			expr: "today",
			want: time.Date(2026, 12, 10, 23, 59, 59, 999999999, loc),
		},
		{
			expr: "yesterday",
			want: time.Date(2026, 12, 9, 23, 59, 59, 999999999, loc),
		},
		{
			expr: "2026-12-05",
			want: time.Date(2026, 12, 5, 23, 59, 59, 999999999, loc),
		},
		{
			expr: "2026-12-05 11:22:33",
			want: time.Date(2026, 12, 5, 11, 22, 33, 0, loc),
		},
		{
			expr: "2h",
			want: now.Add(-2 * time.Hour),
		},
	} {
		got, err := logview.ParseTimeBound(tc.expr, now, loc, true)
		if err != nil {
			t.Fatalf("ParseTimeBound(%q, endOfDay=true) error = %v", tc.expr, err)
		}

		if !got.Equal(tc.want) {
			t.Errorf("ParseTimeBound(%q, endOfDay=true) = %v, want %v", tc.expr, got, tc.want)
		}
	}

	havana, err := time.LoadLocation("America/Havana")
	if err != nil {
		t.Skipf("timezone America/Havana unavailable: %v", err)
	}

	// America/Havana springs forward at midnight on 2024-03-10 (00:00 -> 01:00).
	springNow := time.Date(2024, 3, 10, 12, 0, 0, 0, havana)

	startGapDay, err := logview.ParseTimeBound("2024-03-10", springNow, havana, false)
	if err != nil {
		t.Fatalf("ParseTimeBound(2024-03-10) error = %v", err)
	}

	if y, m, d := startGapDay.In(havana).Date(); y != 2024 || m != time.March || d != 10 ||
		startGapDay.In(havana).Hour() != 1 {
		t.Fatalf("spring-forward startOfDay = %v, want 2024-03-10 01:00:00 -0400", startGapDay)
	}

	endBeforeGap, err := logview.ParseTimeBound("2024-03-09", springNow, havana, true)
	if err != nil {
		t.Fatalf("ParseTimeBound(2024-03-09, endOfDay=true) error = %v", err)
	}

	if !endBeforeGap.Equal(startGapDay.Add(-time.Nanosecond)) {
		t.Fatalf("endBeforeGap = %v, want %v", endBeforeGap, startGapDay.Add(-time.Nanosecond))
	}

	dayAfterNow := time.Date(2024, 3, 11, 0, 30, 0, 0, havana)

	yestGapDay, err := logview.ParseTimeBound("yesterday", dayAfterNow, havana, false)
	if err != nil {
		t.Fatalf("ParseTimeBound(yesterday) error = %v", err)
	}

	if !yestGapDay.Equal(startGapDay) {
		t.Fatalf("yesterday from 2024-03-11 00:30 = %v, want %v", yestGapDay, startGapDay)
	}
}

func TestRenderEscapingQuotingCompactAndJSON(t *testing.T) {
	t.Parallel()

	loc := time.UTC
	now := time.Date(2026, 12, 10, 14, 30, 0, 0, loc)
	raw := `{"time":"2026-12-10T14:28:00Z","level":"warning","component":"daemon",` +
		`"message":"hello \"world\" \u001b[31m\u202e","pid":42,"empty":"",` +
		`"expr":"a=b","quoted":"say \"hi\"","nested":{"bad":"\u009b\u202e"},` +
		`"duration_ms":1400,"error":"boom"}`

	rec, ok := logview.ParseLine([]byte(raw+"\r\n"), "")
	if !ok {
		t.Fatal("ParseLine failed on valid JSON record")
	}

	if rec.Level != logview.LevelWarn {
		t.Fatalf("level = %v, want LevelWarn for 'warning'", rec.Level)
	}

	// Compact human output.
	out := logview.FormatRecord(rec, logview.RenderOptions{
		Color:          false,
		TTY:            false,
		UTC:            true,
		SameDayElision: true,
		Now:            func() time.Time { return now },
	})

	// Same-day elision, normalized WARN, pruned pid and empty string, high-signal error first.
	if !strings.HasPrefix(out, "14:28:00 WARN  daemon: ") {
		t.Fatalf("unexpected prefix: %q", out)
	}

	if strings.Contains(out, "pid=") || strings.Contains(out, "empty=") {
		t.Fatalf("compact mode failed to prune pid/empty: %q", out)
	}

	// Equals sign must be quoted; quotes must NOT be double-escaped; C0/C1/bidi escaped everywhere.
	if !strings.Contains(out, `expr="a=b"`) {
		t.Fatalf("value containing '=' must be quoted: %q", out)
	}

	if !strings.Contains(out, `quoted="say \"hi\""`) || strings.Contains(out, `\\\"`) {
		t.Fatalf("quoted value double-escaped or malformed: %q", out)
	}

	if strings.Contains(out, "\x1b") || strings.ContainsRune(out, '\u202e') ||
		strings.ContainsRune(out, '\u009b') {
		t.Fatalf("hostile escape/bidi/C1 byte leaked into human output: %q", out)
	}

	if !strings.Contains(out, "duration_ms=1.4s") {
		t.Fatalf("duration_ms was not humanized: %q", out)
	}

	// Trailing backslash inside a quoted string must be escaped so it doesn't escape the closing quote.
	bsRaw := `{"time":"2026-12-10T14:28:00Z","level":"info","message":"path",` +
		`"win":"C:\\dir with space\\","duration_us":250,"duration_ns":750}`

	bsRec, ok := logview.ParseLine([]byte(bsRaw), "svc")
	if !ok {
		t.Fatal("ParseLine failed on backslash record")
	}

	bsOut := logview.FormatRecord(bsRec, logview.RenderOptions{UTC: true})
	if !strings.Contains(bsOut, `win="C:\\dir with space\\"`) {
		t.Fatalf("trailing backslash not escaped cleanly: %q", bsOut)
	}

	if !strings.Contains(bsOut, "duration_us=250us") ||
		!strings.Contains(bsOut, "duration_ns=750ns") {
		t.Fatalf("duration_us/duration_ns not humanized: %q", bsOut)
	}

	// InjectComponent injects component into multi-file JSON when absent.
	injected := logview.FormatRecord(
		bsRec,
		logview.RenderOptions{JSON: true, InjectComponent: true},
	)

	var injectedDoc map[string]any
	if err := json.Unmarshal(
		[]byte(injected),
		&injectedDoc,
	); err != nil ||
		injectedDoc["component"] != "svc" {
		t.Fatalf("InjectComponent failed: %q (%v)", injected, err)
	}

	// Verbose mode includes pruned fields.
	verboseOut := logview.FormatRecord(rec, logview.RenderOptions{Verbose: true, UTC: true})
	if !strings.Contains(verboseOut, "pid=42") || !strings.Contains(verboseOut, `empty=""`) {
		t.Fatalf("verbose mode missing pruned fields: %q", verboseOut)
	}

	// JSON mode is uncolored even when Color=true and supports 2-space --pretty.
	jsonOut := logview.FormatRecord(
		rec,
		logview.RenderOptions{Color: true, JSON: true, Pretty: true},
	)
	if strings.Contains(jsonOut, "\x1b[") {
		t.Fatalf("JSON output must never contain ANSI escapes: %q", jsonOut)
	}

	var decoded map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &decoded); err != nil {
		t.Fatalf("invalid pretty JSON (%v):\n%s", err, jsonOut)
	}

	if !strings.Contains(jsonOut, "\n  \"level\":") {
		t.Fatalf("expected 2-space indented pretty JSON:\n%s", jsonOut)
	}
}

func TestFileSourceRotationFilterBeforeTailOversizedWarnAndFastPaths(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	backup1 := active + ".1"

	// Backup has oldest error + a line exceeding custom 256-byte cap + malformed line.
	oversized := `{"time":"2026-12-10T10:01:00Z","level":"error","message":"` + strings.Repeat(
		"x",
		400,
	) + `"}`
	backupData := strings.Join([]string{
		`{"time":"2026-12-10T10:00:00Z","level":"error","component":"api","message":"err-1"}`,
		oversized,
		`not-valid-json`,
	}, "\n") + "\n"

	activeData := strings.Join([]string{
		`{"time":"2026-12-10T10:02:00Z","level":"info","component":"api","message":"info-1"}`,
		`{"time":"2026-12-10T10:03:00Z","level":"error","component":"db","message":"err-2"}`,
		`{"time":"2026-12-10T10:04:00Z","level":"info","component":"api","message":"info-2"}`,
		`{"time":"2026-12-10T10:05:00Z","level":"error","component":"api","message":"err-3"}`,
	}, "\n") + "\n"

	if err := os.WriteFile(backup1, []byte(backupData), 0o600); err != nil {
		t.Fatalf("write backup: %v", err)
	}

	if err := os.WriteFile(active, []byte(activeData), 0o600); err != nil {
		t.Fatalf("write active: %v", err)
	}

	src := logview.FileSource{Files: []logview.FileSpec{{Path: active}}}

	// Filter before tail: -l error -n 2 returns err-2 and err-3, warning on oversized & malformed lines.
	errLvl := logview.LevelError

	var out, warn bytes.Buffer

	err := src.Show(t.Context(), &out, logview.ViewOptions{
		Lines:          2,
		MaxRecordBytes: 256,
		Warn:           &warn,
		Filter:         logview.Filter{MinLevel: &errLvl},
		Render:         logview.RenderOptions{UTC: true},
	})
	if err != nil {
		t.Fatalf("Show error = %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "err-2") ||
		!strings.Contains(lines[1], "err-3") {
		t.Fatalf("filter-before-tail output = %q", out.String())
	}

	if !strings.Contains(warn.String(), "exceeds 256-byte record cap") ||
		!strings.Contains(warn.String(), "malformed JSON record") {
		t.Fatalf("expected warnings for oversized and malformed lines, got: %q", warn.String())
	}

	// Finite -n 0 must skip opening files entirely (even when pointed at a directory).
	dirSrc := logview.FileSource{Files: []logview.FileSpec{{Path: dir}}}

	var zeroOut bytes.Buffer

	if err := dirSrc.Show(t.Context(), &zeroOut, logview.ViewOptions{Lines: 0}); err != nil {
		t.Fatalf("finite -n 0 should not open files, got err = %v", err)
	}

	if zeroOut.Len() != 0 {
		t.Fatalf("finite -n 0 emitted %q", zeroOut.String())
	}
}

func TestFileSourceWatchSeekToEOFTruncationRotationAndPartialLines(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "watch.log")
	initial := `{"time":"2026-12-10T10:00:00Z","level":"info","message":"historical"}` + "\n"

	if err := os.WriteFile(active, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu   sync.Mutex
		out  bytes.Buffer
		warn bytes.Buffer
	)

	syncOut := &lockedWriter{mu: &mu, buf: &out}
	src := logview.FileSource{Files: []logview.FileSpec{{Path: active}}}

	errCh := make(chan error, 1)
	go func() {
		errCh <- src.Show(ctx, syncOut, logview.ViewOptions{
			Lines:          0,
			Watch:          true,
			MaxRecordBytes: 256,
			PollInterval:   20 * time.Millisecond,
			Warn:           &warn,
			Render:         logview.RenderOptions{UTC: true},
		})
	}()

	time.Sleep(50 * time.Millisecond)

	// Append a partial line first, then finish it.
	f, err := os.OpenFile(active, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}

	_, _ = f.WriteString(`{"time":"2026-12-10T10:01:00Z","level":"info",`)

	time.Sleep(40 * time.Millisecond)

	_, _ = f.WriteString(`"message":"after-partial"}` + "\n")
	_ = f.Close()

	waitForOutput(t, &mu, &out, "after-partial")

	// Truncate in place and write a new shorter line.
	if err := os.WriteFile(
		active,
		[]byte(`{"time":"2026-12-10T10:02:00Z","level":"warn","message":"post-trunc"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("truncate write: %v", err)
	}

	waitForOutput(t, &mu, &out, "post-trunc")

	// Rotate inode via rename + fresh file.
	if err := os.Rename(active, active+".1"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if err := os.WriteFile(
		active,
		[]byte(`{"time":"2026-12-10T10:03:00Z","level":"error","message":"post-rotate"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write rotated: %v", err)
	}

	waitForOutput(t, &mu, &out, "post-rotate")

	cancel()

	if watchErr := <-errCh; watchErr != nil {
		t.Fatalf("watch error = %v", watchErr)
	}

	mu.Lock()
	got := out.String()
	mu.Unlock()

	if strings.Contains(got, "historical") {
		t.Fatalf("-w -n 0 must not emit historical lines: %q", got)
	}
}

func TestClearFilesSafeInPlaceTruncationAndSymlinkRejection(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	backup := active + ".1"

	if err := os.WriteFile(active, []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write active: %v", err)
	}

	if err := os.WriteFile(backup, []byte("old\n"), 0o600); err != nil {
		t.Fatalf("write backup: %v", err)
	}

	beforeInfo, err := os.Stat(active)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}

	cleared, err := logview.ClearFiles([]logview.FileSpec{{Path: active}})
	if err != nil {
		t.Fatalf("ClearFiles error = %v", err)
	}

	if len(cleared) != 2 {
		t.Fatalf("cleared = %v, want 2 entries", cleared)
	}

	afterInfo, err := os.Stat(active)
	if err != nil {
		t.Fatalf("stat after: %v", err)
	}

	if !os.SameFile(beforeInfo, afterInfo) {
		t.Fatal("ClearFiles replaced inode instead of truncating in place")
	}

	if afterInfo.Size() != 0 {
		t.Fatalf("active size = %d, want 0", afterInfo.Size())
	}

	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("rotated backup was not removed: %v", err)
	}

	// Symlinked active log must fail BEFORE deleting backups or truncating target.
	target := filepath.Join(dir, "secret.txt")
	link := filepath.Join(dir, "link.log")
	linkBackup := link + ".1"

	if err := os.WriteFile(target, []byte("keep-me"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	if err := os.WriteFile(linkBackup, []byte("backup"), 0o600); err != nil {
		t.Fatalf("write linkBackup: %v", err)
	}

	if _, err := logview.ClearFiles([]logview.FileSpec{{Path: link}}); err == nil {
		t.Fatal("ClearFiles succeeded on symlinked active file")
	}

	gotTarget, _ := os.ReadFile(target)
	if string(gotTarget) != "keep-me" {
		t.Fatalf("symlink target was modified: %q", string(gotTarget))
	}

	if _, err := os.Stat(linkBackup); err != nil {
		t.Fatalf("backup should remain untouched when active path is rejected: %v", err)
	}
}

func TestJournalSourceFilterBeforeTailOversizedWarnAndFastPaths(t *testing.T) {
	t.Parallel()

	called := false
	src := logview.JournalSource{
		Unit: "demo.service",
		User: true,
		Runner: func(_ context.Context, _ []string) (io.ReadCloser, func() error, error) {
			called = true
			return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
		},
	}

	// Finite -n 0 must not invoke journalctl at all.
	var out bytes.Buffer
	if err := src.Show(t.Context(), &out, logview.ViewOptions{Lines: 0}); err != nil {
		t.Fatalf("JournalSource -n 0 error = %v", err)
	}

	if called {
		t.Fatal("JournalSource invoked runner on finite -n 0")
	}

	// Reverse filter-before-tail + oversized warning + cursor follow handoff.
	var seenArgs [][]string

	streamSrc := logview.JournalSource{
		Unit: "demo.service",
		User: true,
		Runner: func(_ context.Context, args []string) (io.ReadCloser, func() error, error) {
			seenArgs = append(seenArgs, args)
			if slices.Contains(args, "--reverse") {
				// Reverse chronological order from journalctl --reverse.
				payload := strings.Join([]string{
					`{"__CURSOR":"c3","__REALTIME_TIMESTAMP":"1765360803000000",` +
						`"PRIORITY":"3","SYSLOG_IDENTIFIER":"demo","MESSAGE":"err-new"}`,
					`{"__CURSOR":"c2","__REALTIME_TIMESTAMP":"1765360802000000",` +
						`"PRIORITY":"6","SYSLOG_IDENTIFIER":"demo","MESSAGE":"` +
						strings.Repeat("z", 400) + `"}`,
					`{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1765360801000000",` +
						`"PRIORITY":"3","SYSLOG_IDENTIFIER":"demo","MESSAGE":"err-old"}`,
				}, "\n") + "\n"

				return io.NopCloser(
					strings.NewReader(payload),
				), func() error { return nil }, nil
			}

			return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
		},
	}

	errLvl := logview.LevelError

	var jOut, jWarn bytes.Buffer

	err := streamSrc.Show(t.Context(), &jOut, logview.ViewOptions{
		Lines:          2,
		MaxRecordBytes: 256,
		Warn:           &jWarn,
		Filter: logview.Filter{
			MinLevel: &errLvl,
			Grep:     regexp.MustCompile("err-(old|new)$"),
		},
		Render: logview.RenderOptions{UTC: true},
	})
	if err != nil {
		t.Fatalf("JournalSource.Show error = %v", err)
	}

	lines := strings.Split(strings.TrimSpace(jOut.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "err-old") ||
		!strings.Contains(lines[1], "err-new") {
		t.Fatalf("journal filter-before-tail output = %q", jOut.String())
	}

	if !strings.Contains(jWarn.String(), "exceeds 256-byte record cap") {
		t.Fatalf("expected oversized warning from journal stream, got %q", jWarn.String())
	}

	if len(seenArgs) != 1 {
		t.Fatalf("expected 1 runner call, got %d", len(seenArgs))
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	n, err := l.buf.Write(p)
	if err != nil {
		return n, err
	}

	return n, nil
}

func waitForOutput(t *testing.T, mu *sync.Mutex, buf *bytes.Buffer, needle string) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		found := strings.Contains(buf.String(), needle)
		mu.Unlock()

		if found {
			return
		}

		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	got := buf.String()
	mu.Unlock()
	t.Fatalf("timed out waiting for %q in watch output:\n%s", needle, got)
}

func TestInjectComponentPreservesLargeIntegersAndHTMLChars(t *testing.T) {
	t.Parallel()

	raw := `{"time":"2026-12-10T10:00:00Z","level":"info","message":"<tag>&x","id":1234567890123456789}`

	rec, ok := logview.ParseLine([]byte(raw), "api")
	if !ok {
		t.Fatal("ParseLine failed")
	}

	for _, pretty := range []bool{false, true} {
		out := logview.FormatRecord(
			rec,
			logview.RenderOptions{JSON: true, Pretty: pretty, InjectComponent: true},
		)
		if !strings.Contains(out, `"id":`) || !strings.Contains(out, `1234567890123456789`) {
			t.Fatalf("pretty=%v large integer rewritten: %s", pretty, out)
		}

		if !strings.Contains(out, `"<tag>&x"`) {
			t.Fatalf("pretty=%v HTML characters escaped: %s", pretty, out)
		}

		var doc map[string]any
		if err := json.Unmarshal([]byte(out), &doc); err != nil || doc["component"] != "api" {
			t.Fatalf("pretty=%v missing injected component: %s (%v)", pretty, out, err)
		}
	}

	withComp := `{"component":"auth","id":1234567890123456789}`

	compRec, ok := logview.ParseLine([]byte(withComp), "api")
	if !ok {
		t.Fatal("ParseLine failed on existing component")
	}

	kept := logview.FormatRecord(
		compRec,
		logview.RenderOptions{JSON: true, InjectComponent: true},
	)
	if !strings.Contains(kept, `"component":"auth"`) ||
		!strings.Contains(kept, `1234567890123456789`) {
		t.Fatalf("existing component or large int changed: %s", kept)
	}

	emptyComp := `{"component":"","id":1234567890123456789}`

	emptyRec, ok := logview.ParseLine([]byte(emptyComp), "api")
	if !ok {
		t.Fatal("ParseLine failed on empty component")
	}

	replaced := logview.FormatRecord(
		emptyRec,
		logview.RenderOptions{JSON: true, InjectComponent: true},
	)
	if !strings.Contains(replaced, `"component":"api"`) ||
		!strings.Contains(replaced, `1234567890123456789`) {
		t.Fatalf("empty component not replaced cleanly: %s", replaced)
	}
}

func TestWatchTruncateAndRegrowPastOffsetEmitsNewRecords(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	first := `{"time":"2026-12-10T10:00:00Z","level":"info","message":"first"}` + "\n"

	if err := os.WriteFile(active, []byte(first), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu   sync.Mutex
		out  bytes.Buffer
		warn bytes.Buffer
	)

	syncOut := &lockedWriter{mu: &mu, buf: &out}
	syncWarn := &lockedWriter{mu: &mu, buf: &warn}
	src := logview.FileSource{Files: []logview.FileSpec{{Path: active}}}

	errCh := make(chan error, 1)

	go func() {
		errCh <- src.Show(ctx, syncOut, logview.ViewOptions{
			Lines:        0,
			Watch:        true,
			PollInterval: 10 * time.Millisecond,
			Warn:         syncWarn,
			Render:       logview.RenderOptions{UTC: true},
		})
	}()

	time.Sleep(40 * time.Millisecond)

	second := `{"time":"2026-12-10T10:01:00Z","level":"info","message":"second-regrown","pad":"` +
		strings.Repeat("B", 160) + `"}` + "\n"
	if err := os.WriteFile(active, []byte(second), 0o600); err != nil {
		t.Fatalf("truncate and regrow: %v", err)
	}

	waitForOutput(t, &mu, &out, "second-regrown")

	f, err := os.OpenFile(active, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}

	_, _ = f.WriteString(
		`{"time":"2026-12-10T10:02:00Z","level":"info","message":"third-appended"}` + "\n",
	)
	_ = f.Close()

	waitForOutput(t, &mu, &out, "third-appended")

	cancel()

	if watchErr := <-errCh; watchErr != nil {
		t.Fatalf("watch error = %v", watchErr)
	}

	mu.Lock()
	gotOut := out.String()
	gotWarn := warn.String()
	mu.Unlock()

	if got := strings.Count(gotOut, "second-regrown"); got != 1 {
		t.Fatalf("second-regrown count = %d, want 1 (%q)", got, gotOut)
	}

	if gotWarn != "" {
		t.Fatalf("unexpected warnings after truncate/regrow: %q", gotWarn)
	}
}

func TestWatchDoesNotDuplicateAfterOversizedLine(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	big := `{"time":"2026-12-10T10:00:00Z","level":"info","message":"` + strings.Repeat(
		"x",
		400,
	) + `"}`
	after := `{"time":"2026-12-10T10:00:01Z","level":"info","message":"after-big"}`

	if err := os.WriteFile(active, []byte(big+"\n"+after+"\n"), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu   sync.Mutex
		out  bytes.Buffer
		warn bytes.Buffer
	)

	syncOut := &lockedWriter{mu: &mu, buf: &out}
	syncWarn := &lockedWriter{mu: &mu, buf: &warn}
	src := logview.FileSource{Files: []logview.FileSpec{{Path: active}}}

	errCh := make(chan error, 1)

	go func() {
		errCh <- src.Show(ctx, syncOut, logview.ViewOptions{
			Lines:          1,
			Watch:          true,
			MaxRecordBytes: 256,
			PollInterval:   10 * time.Millisecond,
			Warn:           syncWarn,
			Render:         logview.RenderOptions{UTC: true},
		})
	}()

	waitForOutput(t, &mu, &out, "after-big")

	f, err := os.OpenFile(active, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}

	_, _ = f.WriteString(
		`{"time":"2026-12-10T10:00:02Z","level":"info","message":"live-after"}` + "\n",
	)
	_ = f.Close()

	waitForOutput(t, &mu, &out, "live-after")
	cancel()

	if watchErr := <-errCh; watchErr != nil {
		t.Fatalf("watch error = %v", watchErr)
	}

	mu.Lock()
	gotOut := out.String()
	gotWarn := warn.String()
	mu.Unlock()

	if got := strings.Count(gotOut, "after-big"); got != 1 {
		t.Fatalf("after-big emitted %d times: %q", got, gotOut)
	}

	if got := strings.Count(gotOut, "live-after"); got != 1 {
		t.Fatalf("live-after emitted %d times: %q", got, gotOut)
	}

	if got := strings.Count(gotWarn, "exceeds 256-byte record cap"); got != 1 {
		t.Fatalf("oversized warning count = %d, want 1 (%q)", got, gotWarn)
	}
}

func TestWatchKeepsUnterminatedRecordOnRotation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	active := filepath.Join(dir, "app.log")
	unterminated := `{"time":"2026-12-10T10:00:00Z","level":"error","message":"tail-lost"}`

	if err := os.WriteFile(active, []byte(unterminated), 0o600); err != nil {
		t.Fatalf("write active: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu  sync.Mutex
		out bytes.Buffer
	)

	syncOut := &lockedWriter{mu: &mu, buf: &out}
	src := logview.FileSource{Files: []logview.FileSpec{{Path: active}}}

	errCh := make(chan error, 1)

	go func() {
		errCh <- src.Show(ctx, syncOut, logview.ViewOptions{
			Lines:        1,
			Watch:        true,
			PollInterval: 10 * time.Millisecond,
			Render:       logview.RenderOptions{UTC: true},
		})
	}()

	time.Sleep(40 * time.Millisecond)

	if err := os.Rename(active, active+".1"); err != nil {
		t.Fatalf("rename: %v", err)
	}

	if err := os.WriteFile(active, nil, 0o600); err != nil {
		t.Fatalf("recreate active: %v", err)
	}

	waitForOutput(t, &mu, &out, "tail-lost")

	f, err := os.OpenFile(active+".1", os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open rotated: %v", err)
	}

	_, _ = f.WriteString("\n")
	_ = f.Close()

	if err := os.WriteFile(
		active,
		[]byte(`{"time":"2026-12-10T10:01:00Z","level":"info","message":"post-rotate-ok"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write post-rotate: %v", err)
	}

	waitForOutput(t, &mu, &out, "post-rotate-ok")
	cancel()

	if watchErr := <-errCh; watchErr != nil {
		t.Fatalf("watch error = %v", watchErr)
	}

	mu.Lock()
	got := out.String()
	mu.Unlock()

	if count := strings.Count(got, "tail-lost"); count != 1 {
		t.Fatalf("tail-lost count = %d, want 1 (%q)", count, got)
	}
}

func TestJournalFollowAndHistoryCancelWithOpenStream(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		opts logview.ViewOptions
	}{
		{
			name: "follow_zero_lines",
			opts: logview.ViewOptions{Watch: true, Lines: 0},
		},
		{
			name: "history_plus_follow_blocks_in_history",
			opts: logview.ViewOptions{Watch: true, Lines: 5},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pr, pw := io.Pipe()
			defer func() { _ = pw.Close() }()

			src := logview.JournalSource{
				Runner: func(_ context.Context, _ []string) (io.ReadCloser, func() error, error) {
					return pr, func() error { return nil }, nil
				},
			}

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)

			go func() {
				done <- src.Show(ctx, &bytes.Buffer{}, tc.opts)
			}()

			time.Sleep(30 * time.Millisecond)
			cancel()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Show error = %v, want nil", err)
				}
			case <-time.After(time.Second):
				t.Fatal("JournalSource.Show hung after context cancellation with open stream")
			}
		})
	}
}

type brokenPipeWriter struct {
	remaining int
}

func (w *brokenPipeWriter) Write(p []byte) (int, error) {
	if w.remaining == 0 {
		return 0, syscall.EPIPE
	}

	w.remaining--

	return len(p), nil
}

func TestJournalFollowStopsRunnerOnWriteError(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		lines  int
		writes int
	}{
		{name: "follow_zero_lines", lines: 0, writes: 0},
		{name: "follow_after_history", lines: 5, writes: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			src := logview.JournalSource{
				Runner: func(ctx context.Context, args []string) (io.ReadCloser, func() error, error) {
					stdout := io.NopCloser(strings.NewReader(`{"MESSAGE":"hello"}` + "\n"))
					if !slices.Contains(args, "--follow") {
						return stdout, func() error { return nil }, nil
					}

					// An idle `journalctl --follow` exits only once its context is canceled.
					return stdout, func() error {
						<-ctx.Done()
						return ctx.Err()
					}, nil
				},
			}

			done := make(chan error, 1)

			go func() {
				done <- src.Show(
					t.Context(),
					&brokenPipeWriter{remaining: tc.writes},
					logview.ViewOptions{Watch: true, Lines: tc.lines},
				)
			}()

			select {
			case err := <-done:
				if !errors.Is(err, syscall.EPIPE) {
					t.Fatalf("Show error = %v, want EPIPE", err)
				}
			case <-time.After(time.Second):
				t.Fatal("JournalSource.Show hung after output write error")
			}
		})
	}
}

func TestJournalFollowReturnsWaitErrorAfterEOF(t *testing.T) {
	t.Parallel()

	errExit := errors.New("exit status 1")
	src := logview.JournalSource{
		Runner: func(ctx context.Context, _ []string) (io.ReadCloser, func() error, error) {
			return io.NopCloser(strings.NewReader("")), func() error {
				// Like the default runner, a canceled context hides the exit error.
				if ctx.Err() == nil {
					return errExit
				}

				return nil
			}, nil
		},
	}

	err := src.Show(t.Context(), io.Discard, logview.ViewOptions{Watch: true, Lines: 0})
	if !errors.Is(err, errExit) {
		t.Fatalf("Show error = %v, want %v", err, errExit)
	}
}

func TestParseLineRejectsTrailingDataAndAcceptsTrailingWhitespace(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{
		`{"level":"info","message":"hi"} trailing`,
		`{"level":"info","message":"hi"}{"level":"error","message":"second"}`,
		`{"level":"info","message":"hi"} null`,
	} {
		rec, ok := logview.ParseLine([]byte(bad), "")
		if ok {
			t.Fatalf(
				"ParseLine(%q) accepted trailing data as structured (msg=%q)",
				bad,
				rec.Message,
			)
		}
	}

	rec, ok := logview.ParseLine([]byte(`{"level":"info","message":"hi"}   	`), "")
	if !ok || rec.Message != "hi" || rec.Level != logview.LevelInfo {
		t.Fatalf("ParseLine with trailing whitespace = (%+v, %v)", rec, ok)
	}
}

func TestParseRecordLevelConsistency(t *testing.T) {
	t.Parallel()

	rec, ok := logview.ParseLine([]byte(`{"level":30.0,"message":"x"}`), "")
	if !ok || !rec.HasLevel || rec.Level != logview.LevelInfo {
		t.Fatalf("30.0 parsed as (%+v, %v), want LevelInfo", rec, ok)
	}

	if _, exists := rec.Fields["level"]; exists {
		t.Fatalf("parsed numeric level leaked into Fields: %v", rec.Fields)
	}

	fracRec, ok := logview.ParseLine([]byte(`{"level":30.5,"message":"x"}`), "")
	if !ok || fracRec.HasLevel {
		t.Fatalf("30.5 should not parse as a level: %+v", fracRec)
	}

	for _, val := range []any{
		30,
		int64(30),
		float64(30),
		json.Number("30"),
		json.Number("30.0"),
		json.Number("3e1"),
	} {
		lvl, valid := logview.ParseRecordLevel(val)
		if !valid || lvl != logview.LevelInfo {
			t.Fatalf(
				"ParseRecordLevel(%T(%v)) = (%v, %v), want (LevelInfo, true)",
				val,
				val,
				lvl,
				valid,
			)
		}
	}

	for _, bad := range []any{
		float64(30.5),
		json.Number("30.5"),
		float64(1e20),
		math.NaN(),
		math.Inf(1),
	} {
		if lvl, valid := logview.ParseRecordLevel(bad); valid {
			t.Fatalf("ParseRecordLevel(%T(%v)) = (%v, true), want false", bad, bad, lvl)
		}
	}
}

func TestParseLineDeterministicAliasPrecedence(t *testing.T) {
	t.Parallel()

	raw := []byte(
		`{"time":"2026-12-10T10:00:00Z","ts":1,"level":"warn","lvl":"error",` +
			`"component":"auth","subsystem":"db","message":"primary","msg":"secondary"}`,
	)

	wantTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	for range 200 {
		rec, ok := logview.ParseLine(raw, "default")
		if !ok {
			t.Fatal("ParseLine failed")
		}

		if !rec.Time.Equal(wantTime) || rec.Level != logview.LevelWarn ||
			rec.Component != "auth" || rec.Message != "primary" {
			t.Fatalf("nondeterministic or wrong alias precedence: %+v", rec)
		}

		for _, leftover := range []string{"ts", "lvl", "subsystem", "msg"} {
			if _, exists := rec.Fields[leftover]; !exists {
				t.Fatalf("secondary alias %q missing from Fields: %v", leftover, rec.Fields)
			}
		}
	}

	fallbackRec, ok := logview.ParseLine(
		[]byte(`{"time":"invalid","ts":1765360800,"msg":"ok"}`),
		"",
	)
	if !ok || !fallbackRec.HasTime || fallbackRec.Message != "ok" {
		t.Fatalf("expected valid secondary timestamp alias fallback: %+v", fallbackRec)
	}
}

func TestParseLineRejectsOversizedEpochTimestamps(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		`{"time":1e19,"message":"x"}`,
		`{"time":"1e19","message":"x"}`,
		`{"time":9223372036854775808,"message":"x"}`,
	} {
		rec, ok := logview.ParseLine([]byte(line), "")
		if !ok {
			t.Fatalf("ParseLine(%s) failed", line)
		}

		if rec.HasTime {
			t.Fatalf("ParseLine(%s) accepted oversized epoch %v", line, rec.Time)
		}

		if _, exists := rec.Fields["time"]; !exists {
			t.Fatalf("ParseLine(%s) dropped rejected time from Fields", line)
		}
	}

	maxIntRec, ok := logview.ParseLine([]byte(`{"time":9223372036854775807,"message":"x"}`), "")
	if !ok || !maxIntRec.HasTime || maxIntRec.Time.Year() != 2262 {
		t.Fatalf("max int64 nanos timestamp parsed wrongly: %+v", maxIntRec)
	}
}

func TestParseFieldFilterOperatorPrecedence(t *testing.T) {
	t.Parallel()

	ff, err := logview.ParseFieldFilter("expr=a!=b")
	if err != nil {
		t.Fatalf("ParseFieldFilter(expr=a!=b) error = %v", err)
	}

	if ff.Key != "expr" || ff.Value != "a!=b" || ff.Negated {
		t.Fatalf("got %+v, want {Key:expr Value:a!=b Negated:false}", ff)
	}

	rec, _ := logview.ParseLine([]byte(`{"expr":"a!=b","message":"m"}`), "")
	if !(logview.Filter{Fields: []logview.FieldFilter{ff}}).Matches(rec) {
		t.Fatal("Filter.Matches rejected matching field containing !=")
	}

	neg, err := logview.ParseFieldFilter("k!=v!=x")
	if err != nil {
		t.Fatalf("ParseFieldFilter(k!=v!=x) error = %v", err)
	}

	if neg.Key != "k" || neg.Value != "v!=x" || !neg.Negated {
		t.Fatalf("got %+v, want {Key:k Value:v!=x Negated:true}", neg)
	}

	eqAfterNeq, err := logview.ParseFieldFilter("k!=v=x")
	if err != nil {
		t.Fatalf("ParseFieldFilter(k!=v=x) error = %v", err)
	}

	if eqAfterNeq.Key != "k" || eqAfterNeq.Value != "v=x" || !eqAfterNeq.Negated {
		t.Fatalf("got %+v, want {Key:k Value:v=x Negated:true}", eqAfterNeq)
	}

	for _, bad := range []string{"", "!=v", "=v", "nope"} {
		if _, err := logview.ParseFieldFilter(bad); err == nil {
			t.Errorf("ParseFieldFilter(%q) succeeded, want error", bad)
		}
	}
}

func TestInvalidUTF8PreservedAcrossJSONExportAndHumanEscape(t *testing.T) {
	t.Parallel()

	rec, structured := logview.ParseLine([]byte("plain latin1 caf\xe9\n"), "")
	if structured {
		t.Fatal("expected plain record")
	}

	for _, pretty := range []bool{false, true} {
		out := logview.FormatRecord(
			rec,
			logview.RenderOptions{JSON: true, Pretty: pretty, InjectComponent: true},
		)
		if !json.Valid([]byte(out)) {
			t.Fatalf("pretty=%v produced invalid JSON: %q", pretty, out)
		}

		back, ok := logview.ParseLine([]byte(out), "")
		if !ok {
			t.Fatalf("pretty=%v failed to re-parse JSON export: %q", pretty, out)
		}

		if back.Message != rec.Message {
			t.Fatalf(
				"pretty=%v round-trip message = %q, want %q",
				pretty,
				back.Message,
				rec.Message,
			)
		}

		if len(back.Fields) != 0 {
			t.Fatalf("pretty=%v unexpected fields after round-trip: %v", pretty, back.Fields)
		}
	}

	normal, ok := logview.ParseLine([]byte(`{"message":"ok","message_raw_base64":"Zm9v"}`), "")
	if !ok || normal.Message != "ok" || normal.Fields["message_raw_base64"] != "Zm9v" {
		t.Fatalf("normal message_raw_base64 field was altered: %+v", normal)
	}

	if got := logview.EscapeTerminal("caf\xe9"); got != "caf\xe9" {
		t.Fatalf("EscapeTerminal plain invalid UTF-8 = %q", got)
	}

	if got := logview.EscapeTerminal("caf\xe9\x01"); got != "caf\xe9\\x01" {
		t.Fatalf("EscapeTerminal invalid UTF-8 next to control = %q", got)
	}
}

func TestParseTimeFilterEnforcesSentinelAndMaxSpan(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 10, 14, 30, 0, 0, time.UTC)

	for _, raw := range []string{"", "-5m", "100001d", "soon"} {
		_, err := logview.ParseTimeFilter(raw, now, time.UTC)
		if !errors.Is(err, logview.ErrInvalidTimeFilter) {
			t.Errorf("ParseTimeFilter(%q) error = %v, want ErrInvalidTimeFilter", raw, err)
		}
	}

	if _, err := logview.ParseHumanDuration("100001d"); !errors.Is(
		err,
		logview.ErrInvalidTimeFilter,
	) {
		t.Errorf("ParseHumanDuration(100001d) error = %v, want ErrInvalidTimeFilter", err)
	}
}
