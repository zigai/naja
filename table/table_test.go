package table_test

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/zigai/naja/table"
)

func TestTableThinRuleAlignmentAndSummary(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "name", Align: table.AlignLeft},
		{Header: "status", Align: table.AlignLeft},
		{Header: "instances", Align: table.AlignRight},
		{Header: "uptime", Align: table.AlignRight},
	}, nil)

	tbl.AddRow("prod-worker-01", "running", "8", "12d")
	tbl.AddRow("staging-api", "degraded", "2", "3h")
	tbl.SetSummary("TOTAL", "", "10", "")

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	out := buf.String()
	if strings.ContainsAny(out, "│┼┌┐└┘") {
		t.Fatalf("table must not contain box borders:\n%s", out)
	}

	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 6 {
		t.Fatalf("line count = %d, want 6:\n%s", len(lines), out)
	}

	wantHeader := "name            status    instances  uptime"
	wantRule := strings.Repeat("─", len(wantHeader))
	wantRow1 := "prod-worker-01  running           8     12d"
	wantRow2 := "staging-api     degraded          2      3h"
	wantSummary := "TOTAL                            10"

	if lines[0] != wantHeader {
		t.Errorf("header  = %q\nwant    = %q", lines[0], wantHeader)
	}

	if lines[1] != wantRule {
		t.Errorf("rule 1  = %q\nwant    = %q", lines[1], wantRule)
	}

	if lines[2] != wantRow1 {
		t.Errorf("row 1   = %q\nwant    = %q", lines[2], wantRow1)
	}

	if lines[3] != wantRow2 {
		t.Errorf("row 2   = %q\nwant    = %q", lines[3], wantRow2)
	}

	if lines[4] != wantRule {
		t.Errorf("rule 2  = %q\nwant    = %q", lines[4], wantRule)
	}

	if lines[5] != wantSummary {
		t.Errorf("summary = %q\nwant    = %q", lines[5], wantSummary)
	}
}

func TestTableEmptyStateOmitsHeaderAndRule(t *testing.T) {
	t.Parallel()

	tbl := table.New(
		[]table.Column{
			{Header: "name"},
			{Header: "status"},
		},
		&table.Options{EmptyMessage: "No instances found."},
	)

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	if buf.String() != "No instances found.\n" {
		t.Fatalf("output = %q, want %q", buf.String(), "No instances found.\n")
	}
}

func TestTableSecondaryTruncationAndNoTruncateToggle(t *testing.T) {
	t.Parallel()

	cols := []table.Column{
		{Header: "id", Align: table.AlignLeft},
		{Header: "description", Align: table.AlignLeft, Truncate: true, MinWidth: 6},
	}

	t.Run("truncates secondary column with ellipsis", func(t *testing.T) {
		t.Parallel()

		tbl := table.New(cols, &table.Options{MaxWidth: 20})
		tbl.AddRow("job-123", "A very long secondary description text")

		var buf bytes.Buffer
		if err := tbl.Render(&buf); err != nil {
			t.Fatalf("Render error = %v", err)
		}

		out := buf.String()
		if !strings.Contains(out, "job-123") {
			t.Fatalf("primary column was truncated:\n%s", out)
		}

		if !strings.Contains(out, "…") {
			t.Fatalf("expected ellipsis truncation:\n%s", out)
		}
	})

	t.Run("NoTruncate preserves full text", func(t *testing.T) {
		t.Parallel()

		fullDesc := "A very long secondary description text"
		tbl := table.New(cols, &table.Options{MaxWidth: 20, NoTruncate: true})
		tbl.AddRow("job-123", fullDesc)

		var buf bytes.Buffer
		if err := tbl.Render(&buf); err != nil {
			t.Fatalf("Render error = %v", err)
		}

		if !strings.Contains(buf.String(), fullDesc) {
			t.Fatalf("NoTruncate should preserve full description:\n%s", buf.String())
		}
	})
}

func TestTableANSIWidthAlignment(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "status", Align: table.AlignLeft},
		{Header: "count", Align: table.AlignRight},
	}, nil)
	tbl.AddRow("\x1b[32mok\x1b[0m", "12")
	tbl.AddRow("\x1b[31mfail\x1b[0m", "3")

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	// "status" (6) + 2 gap + "count" (5) = 13 runes
	if lines[1] != strings.Repeat("─", 13) {
		t.Fatalf(
			"ANSI escape codes inflated rule width: %q (len=%d)",
			lines[1],
			len([]rune(lines[1])),
		)
	}
}

func TestTableWideCharactersAndANSIPreservingTruncation(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "id", Align: table.AlignLeft},
		{Header: "label", Align: table.AlignLeft, Truncate: true, MinWidth: 6},
	}, &table.Options{MaxWidth: 16})
	tbl.AddRow(
		"1",
		"\x1b[32m日本語テキスト長い\x1b[0m", //nolint:gosmopolitan // wide-character CJK fixture
	)

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "\x1b[32m") || !strings.Contains(out, "\x1b[0m") {
		t.Fatalf("ANSI color was stripped on truncation:\n%q", out)
	}

	if !strings.Contains(out, "…") {
		t.Fatalf("expected ellipsis truncation:\n%q", out)
	}
}

func TestTableSanitizesHostileBytesWhilePreservingSGR(t *testing.T) {
	t.Parallel()

	tbl := table.New(
		[]table.Column{
			{Header: "col\n1"},
			{Header: "col\x1b[2J2"},
		},
		&table.Options{
			SummaryRow: []string{"sum\x07", "\u202erev"},
		},
	)
	tbl.AddRow(
		"\x1b[32mok\x1b[m\r\t\x7f\u009b",
		"bidi:\u061c\u200e\u200f\u202a\u2066\u2069\x1b]0;title\x07",
	)

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "\x1b[32mok\x1b[m") {
		t.Fatalf("valid SGR sequence was stripped:\n%q", out)
	}

	for _, forbidden := range []string{
		"\x1b[2J",
		"\x1b]0;",
		"\r",
		"\t",
		"\x07",
		"\x7f",
		"\u009b",
		"\u061c",
		"\u200e",
		"\u200f",
		"\u202a",
		"\u202e",
		"\u2066",
		"\u2069",
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("output leaked unescaped %q:\n%q", forbidden, out)
		}
	}

	for _, wantEsc := range []string{
		`col\n1`,
		`\x1b[2J2`,
		`sum\a`,
		`\u202erev`,
		`\r\t\x7f\x9b`,
		`\u061c\u200e\u200f\u202a\u2066\u2069\x1b]0;title\a`,
	} {
		if !strings.Contains(out, wantEsc) {
			t.Errorf("output missing escaped sequence %q:\n%q", wantEsc, out)
		}
	}
}

func TestTableShrinkPriorityOrdering(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "low", Truncate: true, MinWidth: 4, ShrinkPriority: 1},
		{Header: "high", Truncate: true, MinWidth: 4, ShrinkPriority: 10},
	}, &table.Options{MaxWidth: 22})
	// Natural widths: 12 + 2 + 12 = 26; excess = 4.
	// High priority shrinks 4 columns down to 8, leaving low untouched at 12.
	tbl.AddRow("123456789012", "abcdefghijkl")

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "123456789012") {
		t.Fatalf("low-priority column was shrunk before high-priority had hit MinWidth:\n%s", out)
	}

	if !strings.Contains(out, "abcdefg…") {
		t.Fatalf("high-priority column did not shrink to 8:\n%s", out)
	}
}

func TestTableNarrowFallbackVerticalRecords(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "id", Truncate: false},
		{Header: "path", Truncate: false},
		{Header: "notes", Truncate: true, MinWidth: 4},
	}, &table.Options{MaxWidth: 20, CardFallback: true})
	tbl.AddRow("svc-alpha", "/var/log/svc-alpha/current.log", "healthy")
	tbl.AddRow("svc-beta", "/var/log/svc-beta/current.log", "")
	tbl.SetSummary("TOTAL", "", "2")

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	want := strings.Join([]string{
		"id: svc-alpha",
		"path: /var/log/svc-alpha/current.log",
		"notes: healthy",
		"",
		"id: svc-beta",
		"path: /var/log/svc-beta/current.log",
		"notes:",
		"",
		"id: TOTAL",
		"notes: 2",
		"",
	}, "\n")
	if buf.String() != want {
		t.Fatalf("vertical fallback =\n%q\nwant:\n%q", buf.String(), want)
	}
}

func TestTableAutoWidthGatedOnTerminal(t *testing.T) {
	// Verify non-TTY writers ignore COLUMNS and never truncate when MaxWidth <= 0.
	t.Setenv("COLUMNS", "15")

	cols := []table.Column{
		{Header: "name"},
		{Header: "desc", Truncate: true, MinWidth: 4},
	}

	nonTTY := table.New(cols, nil)
	nonTTY.AddRow("alpha", "a very long description that exceeds fifteen columns")

	var buf bytes.Buffer
	if err := nonTTY.Render(&buf); err != nil {
		t.Fatalf("Render(nonTTY) error = %v", err)
	}

	if strings.Contains(buf.String(), "…") {
		t.Fatalf("non-TTY writer should not auto-truncate from COLUMNS:\n%s", buf.String())
	}

	// On a real TTY (unwrapped), auto-width uses COLUMNS/TTY width unless NoTruncate is set.
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no PTY available in test environment")
	}
	defer func() { _ = ptmx.Close() }()

	var ttyCapture bytes.Buffer

	wrapped := &ttyCaptureWriter{buf: &ttyCapture, tty: ptmx}
	ttyTable := table.New(cols, nil)
	ttyTable.AddRow("alpha", "a very long description that exceeds fifteen columns")

	if err := ttyTable.Render(wrapped); err != nil {
		t.Fatalf("Render(TTY) error = %v", err)
	}

	if !strings.Contains(ttyCapture.String(), "…") {
		t.Fatalf(
			"TTY writer with MaxWidth<=0 should auto-truncate to COLUMNS=15:\n%s",
			ttyCapture.String(),
		)
	}

	ttyCapture.Reset()

	noTrunc := table.New(cols, &table.Options{NoTruncate: true})
	noTrunc.AddRow("alpha", "a very long description that exceeds fifteen columns")

	if err := noTrunc.Render(wrapped); err != nil {
		t.Fatalf("Render(TTY, NoTruncate) error = %v", err)
	}

	if strings.Contains(ttyCapture.String(), "…") {
		t.Fatalf("NoTruncate=true on TTY must not truncate:\n%s", ttyCapture.String())
	}
}

func TestTableFullWrapMultiLineAndNoSurpriseCards(t *testing.T) {
	t.Parallel()

	tbl := table.New([]table.Column{
		{Header: "id"},
		{Header: "notes", Wrap: true, MinWidth: 8},
	}, &table.Options{MaxWidth: 24, Full: true})
	tbl.AddRow("svc-1", "alpha beta gamma delta")

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	got := buf.String()
	if !strings.Contains(got, "─") {
		t.Fatalf("expected tabular output with rule, got:\n%s", got)
	}

	if strings.Contains(got, "…") {
		t.Fatalf("Full wrapped table should wrap instead of truncating:\n%s", got)
	}

	if strings.Count(got, "\n") < 4 {
		t.Fatalf("expected multi-line wrapped row, got:\n%s", got)
	}

	// Without CardFallback: true, narrow tables must stay tabular instead of switching to cards.
	noCard := table.New([]table.Column{
		{Header: "id"},
		{Header: "path"},
	}, &table.Options{MaxWidth: 12})
	noCard.AddRow("svc-alpha", "/var/log/svc-alpha/current.log")

	var noCardBuf bytes.Buffer
	if err := noCard.Render(&noCardBuf); err != nil {
		t.Fatalf("Render(noCard) error = %v", err)
	}

	if !strings.Contains(noCardBuf.String(), "─") {
		t.Fatalf("expected tabular output when CardFallback is false:\n%s", noCardBuf.String())
	}
}

func TestTableWrappedWideGlyphsRespectMaxWidth(t *testing.T) {
	t.Parallel()

	render := func(t *testing.T, opts table.Options) string {
		t.Helper()

		tbl := table.New([]table.Column{
			{Header: "id"},
			{Header: "t", MinWidth: 1, ShrinkPriority: 10},
		}, &opts)
		tbl.AddRow("0123456789abcdef", "日本語テスト") //nolint:gosmopolitan // wide-character CJK fixture

		var buf bytes.Buffer
		if err := tbl.Render(&buf); err != nil {
			t.Fatalf("Render error = %v", err)
		}

		return buf.String()
	}

	t.Run("other columns absorb the excess", func(t *testing.T) {
		t.Parallel()

		out := render(t, table.Options{MaxWidth: 19, Full: true})
		for line := range strings.SplitSeq(strings.TrimSuffix(out, "\n"), "\n") {
			if width := ansi.StringWidth(line); width > 19 {
				t.Errorf("line width = %d, want <= 19: %q", width, line)
			}
		}
	})

	t.Run("falls back to cards when a glyph cannot fit", func(t *testing.T) {
		t.Parallel()

		// id at 1 and a gap of 2 leave only one cell for the 2-cell glyphs.
		out := render(t, table.Options{MaxWidth: 4, Full: true, CardFallback: true})
		if !strings.HasPrefix(out, "id: ") {
			t.Fatalf("expected vertical cards:\n%s", out)
		}
	})
}

func TestTableShowHeaderWhenEmpty(t *testing.T) {
	t.Parallel()

	tbl := table.New(
		[]table.Column{
			{Header: "ID"},
			{Header: "STATUS"},
		},
		&table.Options{ShowHeaderWhenEmpty: true},
	)

	var buf bytes.Buffer
	if err := tbl.Render(&buf); err != nil {
		t.Fatalf("Render error = %v", err)
	}

	want := "ID  STATUS\n──────────\n"
	if buf.String() != want {
		t.Fatalf("output = %q, want %q", buf.String(), want)
	}
}

type ttyCaptureWriter struct {
	buf *bytes.Buffer
	tty *os.File
}

func (w *ttyCaptureWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func (w *ttyCaptureWriter) Unwrap() io.Writer {
	return w.tty
}
