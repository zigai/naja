package table

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	prettytable "github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"

	"github.com/zigai/naja/term"
)

const (
	defaultGap      = 2
	defaultMinWidth = 4
	defaultEmptyMsg = "No items found."
	ruleChar        = "─"
	ellipsis        = "…"
	escapeGrowPad   = 8
	maxByteRune     = 0x100
	maxBMPRune      = 0xffff
	bidiArabicMark  = 0x061c
	bidiLRM         = 0x200e
	bidiRLM         = 0x200f
)

const (
	// AlignLeft left-aligns text, names, categories, and identifiers.
	AlignLeft Align = iota
	// AlignRight right-aligns numbers, counts, percentages, sizes, and durations.
	AlignRight
)

// Align controls horizontal alignment within a table column.
type Align int

// Column describes a single column in a console table.
//
//exhaustruct:optional
type Column struct {
	Header         string
	Align          Align
	Truncate       bool
	Wrap           bool
	MinWidth       int
	ShrinkPriority int
}

// Options configures table rendering behavior.
//
//exhaustruct:optional
type Options struct {
	EmptyMessage        string
	ShowHeaderWhenEmpty bool
	MaxWidth            int
	NoTruncate          bool
	Full                bool
	CardFallback        bool
	Gap                 int
	SummaryRow          []string
}

// Table renders thin-rule aligned console tables via go-pretty without vertical borders.
type Table struct {
	columns []Column
	rows    [][]string
	opts    Options
}

// New creates a Table with the given columns and optional rendering configuration.
func New(columns []Column, opts *Options) *Table {
	cfg := Options{
		EmptyMessage: defaultEmptyMsg,
		Gap:          defaultGap,
	}
	if opts != nil {
		cfg = *opts
		if cfg.EmptyMessage == "" {
			cfg.EmptyMessage = defaultEmptyMsg
		}

		if cfg.Gap <= 0 {
			cfg.Gap = defaultGap
		}

		if len(cfg.SummaryRow) > 0 {
			cfg.SummaryRow = sanitizeRow(cfg.SummaryRow, len(columns))
		}
	}

	cols := make([]Column, len(columns))
	for i, col := range columns {
		col.Header = sanitizeCell(col.Header)
		cols[i] = col
	}

	return &Table{
		columns: cols,
		rows:    nil,
		opts:    cfg,
	}
}

// AddRow appends a data row to the table.
func (t *Table) AddRow(cells ...string) {
	t.rows = append(t.rows, sanitizeRow(cells, len(t.columns)))
}

// SetSummary sets an optional summary or total row separated by a second thin rule.
func (t *Table) SetSummary(cells ...string) {
	t.opts.SummaryRow = sanitizeRow(cells, len(t.columns))
}

// Render writes the formatted table (or empty-state notice) to w.
func (t *Table) Render(w io.Writer) error {
	if len(t.rows) == 0 && !t.opts.ShowHeaderWhenEmpty {
		if _, err := fmt.Fprintln(w, t.opts.EmptyMessage); err != nil {
			return fmt.Errorf("write empty table notice: %w", err)
		}

		return nil
	}

	if len(t.columns) == 0 {
		return nil
	}

	maxWidth := t.resolveMaxWidth(w)
	widths := t.computeWidths(maxWidth)
	totalWidth := sumWidths(widths, t.opts.Gap)

	if t.opts.CardFallback && maxWidth > 0 && !t.opts.NoTruncate && totalWidth > maxWidth {
		var b strings.Builder
		t.renderVertical(&b)

		if _, err := io.WriteString(w, b.String()); err != nil {
			return fmt.Errorf("write table: %w", err)
		}

		return nil
	}

	rendered := t.renderPrettyTable(widths)
	rendered = trimRulePadding(rendered, totalWidth)

	if _, err := fmt.Fprintln(w, rendered); err != nil {
		return fmt.Errorf("write table: %w", err)
	}

	return nil
}

func (t *Table) renderPrettyTable(widths []int) string {
	tw := prettytable.NewWriter()

	style := prettytable.StyleDefault
	style.Box.PaddingLeft = ""
	style.Box.PaddingRight = strings.Repeat(" ", t.opts.Gap)
	style.Box.MiddleHorizontal = ruleChar
	style.Format.Header = text.FormatDefault
	style.Format.Footer = text.FormatDefault
	style.Options = prettytable.OptionsNoBordersAndSeparators
	style.Options.SeparateHeader = true
	style.Options.SeparateFooter = len(t.opts.SummaryRow) > 0
	tw.SetStyle(style)

	header := make(prettytable.Row, len(t.columns))
	colConfigs := make([]prettytable.ColumnConfig, len(t.columns))

	for i, col := range t.columns {
		header[i] = col.Header
		align := prettyAlign(col.Align)

		cfg := prettytable.ColumnConfig{
			Number:            i + 1,
			Name:              "",
			Align:             align,
			AlignHeader:       align,
			AlignFooter:       align,
			AutoMerge:         false,
			Colors:            nil,
			ColorsHeader:      nil,
			ColorsFooter:      nil,
			Hidden:            false,
			Transformer:       nil,
			TransformerHeader: nil,
			TransformerFooter: nil,
			VAlign:            0,
			VAlignHeader:      0,
			VAlignFooter:      0,
			WidthMin:          widths[i],
			WidthMax:          0,
			WidthMaxEnforcer:  nil,
		}

		switch {
		case col.Wrap || t.opts.Full:
			cfg.WidthMax = widths[i]
			cfg.WidthMaxEnforcer = wrapEnforcer
		case col.Truncate:
			cfg.WidthMax = widths[i]
			cfg.WidthMaxEnforcer = truncateEnforcer
		}

		colConfigs[i] = cfg
	}

	tw.SetColumnConfigs(colConfigs)
	tw.AppendHeader(header)

	for _, row := range t.rows {
		tw.AppendRow(toPrettyRow(row, len(t.columns)))
	}

	if len(t.opts.SummaryRow) > 0 {
		tw.AppendFooter(toPrettyRow(t.opts.SummaryRow, len(t.columns)))
	}

	tw.SuppressTrailingSpaces()

	return tw.Render()
}

func prettyAlign(a Align) text.Align {
	if a == AlignRight {
		return text.AlignRight
	}

	return text.AlignLeft
}

func toPrettyRow(cells []string, colCount int) prettytable.Row {
	row := make(prettytable.Row, colCount)
	for i := range colCount {
		if i < len(cells) {
			row[i] = cells[i]
		} else {
			row[i] = ""
		}
	}

	return row
}

func trimRulePadding(rendered string, totalWidth int) string {
	rule := strings.Repeat(ruleChar, totalWidth)
	lines := strings.Split(rendered, "\n")

	for i, line := range lines {
		if isRuleLine(line) && ansi.StringWidth(line) > totalWidth {
			lines[i] = rule
		}
	}

	return strings.Join(lines, "\n")
}

func isRuleLine(line string) bool {
	if line == "" {
		return false
	}

	for _, r := range line {
		if string(r) != ruleChar {
			return false
		}
	}

	return true
}

func (t *Table) resolveMaxWidth(w io.Writer) int {
	if t.opts.MaxWidth > 0 {
		return t.opts.MaxWidth
	}

	if !t.opts.NoTruncate && term.IsTerminal(w) {
		return term.Width(w, 0)
	}

	return 0
}

func (t *Table) computeWidths(maxWidth int) []int {
	widths := make([]int, len(t.columns))
	for i, col := range t.columns {
		widths[i] = ansi.StringWidth(col.Header)
	}

	for _, row := range t.rows {
		expandWidthsForRow(widths, row)
	}

	expandWidthsForRow(widths, t.opts.SummaryRow)

	if maxWidth > 0 && !t.opts.NoTruncate {
		t.shrinkFlexible(widths, maxWidth, false)

		if t.opts.CardFallback && sumWidths(widths, t.opts.Gap) > maxWidth {
			t.shrinkFlexible(widths, maxWidth, true)
		}
	}

	return widths
}

func expandWidthsForRow(widths []int, row []string) {
	limit := min(len(widths), len(row))
	for i := range limit {
		if w := ansi.StringWidth(row[i]); w > widths[i] {
			widths[i] = w
		}
	}
}

func (t *Table) renderVertical(b *strings.Builder) {
	for rowIdx, row := range t.rows {
		if rowIdx > 0 {
			b.WriteByte('\n')
		}

		for colIdx, col := range t.columns {
			val := ""
			if colIdx < len(row) {
				val = row[colIdx]
			}

			b.WriteString(col.Header)

			if val == "" {
				b.WriteString(":\n")
			} else {
				b.WriteString(": ")
				b.WriteString(val)
				b.WriteByte('\n')
			}
		}
	}

	if len(t.opts.SummaryRow) == 0 {
		return
	}

	wroteSummaryGap := false

	for colIdx, col := range t.columns {
		val := ""
		if colIdx < len(t.opts.SummaryRow) {
			val = t.opts.SummaryRow[colIdx]
		}

		if val == "" {
			continue
		}

		if !wroteSummaryGap {
			b.WriteByte('\n')

			wroteSummaryGap = true
		}

		b.WriteString(col.Header)
		b.WriteString(": ")
		b.WriteString(val)
		b.WriteByte('\n')
	}
}

func (t *Table) shrinkFlexible(widths []int, maxWidth int, forceMinOne bool) {
	excess := sumWidths(widths, t.opts.Gap) - maxWidth
	if excess <= 0 {
		return
	}

	mins := t.computeMinWidths(widths, forceMinOne)

	for excess > 0 {
		bestIdx := pickShrinkColumn(widths, mins, t.columns, t.opts.Full)
		if bestIdx == -1 {
			break
		}

		widths[bestIdx]--
		excess--
	}
}

func isFlexColumn(col Column, fullWrap bool) bool {
	return col.Truncate || col.Wrap || fullWrap
}

func (t *Table) computeMinWidths(widths []int, forceMinOne bool) []int {
	mins := make([]int, len(t.columns))
	for i, col := range t.columns {
		if !isFlexColumn(col, t.opts.Full) {
			mins[i] = widths[i]
			continue
		}

		minW := col.MinWidth
		if forceMinOne {
			minW = 1
		} else if minW <= 0 {
			minW = defaultMinWidth
		}

		// Wrapping cannot split a 2-cell glyph into a 1-cell column.
		if minW < 2 && (col.Wrap || t.opts.Full) && t.hasWideGlyph(i) {
			minW = 2
		}

		mins[i] = min(minW, widths[i])
	}

	return mins
}

func (t *Table) hasWideGlyph(colIdx int) bool {
	if hasWideCluster(t.columns[colIdx].Header) {
		return true
	}

	if colIdx < len(t.opts.SummaryRow) && hasWideCluster(t.opts.SummaryRow[colIdx]) {
		return true
	}

	return slices.ContainsFunc(t.rows, func(row []string) bool {
		return hasWideCluster(row[colIdx])
	})
}

func hasWideCluster(s string) bool {
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}

		cluster, width := ansi.FirstGraphemeCluster(s[i:], ansi.GraphemeWidth)
		if width > 1 {
			return true
		}

		i += len(cluster)
	}

	return false
}

func pickShrinkColumn(widths []int, mins []int, columns []Column, fullWrap bool) int {
	bestIdx := -1
	bestSlack := 0

	for i, col := range columns {
		if !isFlexColumn(col, fullWrap) {
			continue
		}

		slack := widths[i] - mins[i]
		if slack <= 0 {
			continue
		}

		if bestIdx == -1 || shouldPreferShrink(col, slack, columns[bestIdx], bestSlack) {
			bestSlack = slack
			bestIdx = i
		}
	}

	return bestIdx
}

func shouldPreferShrink(col Column, slack int, bestCol Column, bestSlack int) bool {
	if col.ShrinkPriority != bestCol.ShrinkPriority {
		return col.ShrinkPriority > bestCol.ShrinkPriority
	}

	return slack > bestSlack
}

func sumWidths(widths []int, gap int) int {
	if len(widths) == 0 {
		return 0
	}

	total := 0
	for _, w := range widths {
		total += w
	}

	return total + gap*(len(widths)-1)
}

func wrapEnforcer(s string, maxWidth int) string {
	if maxWidth <= 0 || ansi.StringWidth(s) <= maxWidth {
		return s
	}

	wrapped := ansi.Wordwrap(s, maxWidth, "")
	rawLines := strings.Split(wrapped, "\n")
	out := make([]string, 0, len(rawLines))

	for _, line := range rawLines {
		if ansi.StringWidth(line) <= maxWidth {
			out = append(out, line)
			continue
		}

		out = append(out, strings.Split(ansi.Hardwrap(line, maxWidth, true), "\n")...)
	}

	return strings.Join(out, "\n")
}

func truncateEnforcer(s string, maxWidth int) string {
	if maxWidth <= 0 || ansi.StringWidth(s) <= maxWidth {
		return s
	}

	if maxWidth == 1 {
		return ellipsis
	}

	return ansi.Truncate(s, maxWidth, ellipsis)
}

func sanitizeRow(cells []string, colCount int) []string {
	row := make([]string, colCount)
	for i := range min(len(cells), colCount) {
		row[i] = sanitizeCell(cells[i])
	}

	return row
}

func sanitizeCell(s string) string {
	if !needsSanitize(s) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + escapeGrowPad)

	for i := 0; i < len(s); {
		if sgrLen := matchSGRSequence(s[i:]); sgrLen > 0 {
			b.WriteString(s[i : i+sgrLen])
			i += sgrLen

			continue
		}

		r, width := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && width == 1 {
			b.WriteByte(s[i])
			i++

			continue
		}

		if !isHostileRune(r) {
			b.WriteString(s[i : i+width])
			i += width

			continue
		}

		writeEscapedRune(&b, r)

		i += width
	}

	return b.String()
}

func needsSanitize(s string) bool {
	for i := 0; i < len(s); {
		if sgrLen := matchSGRSequence(s[i:]); sgrLen > 0 {
			i += sgrLen
			continue
		}

		r, width := utf8.DecodeRuneInString(s[i:])
		i += width

		if r == utf8.RuneError && width == 1 {
			continue
		}

		if isHostileRune(r) {
			return true
		}
	}

	return false
}

func matchSGRSequence(s string) int {
	if len(s) < 3 || s[0] != '\x1b' || s[1] != '[' {
		return 0
	}

	i := 2
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == ';') {
		i++
	}

	if i < len(s) && s[i] == 'm' {
		return i + 1
	}

	return 0
}

func isHostileRune(r rune) bool {
	if r < 0x20 || r == 0x7f {
		return true
	}

	if r >= 0x80 && r <= 0x9f {
		return true
	}

	switch {
	case r == bidiArabicMark, r == bidiLRM, r == bidiRLM:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	}

	return false
}

func writeEscapedRune(b *strings.Builder, r rune) {
	switch r {
	case '\n':
		b.WriteString(`\n`)
	case '\r':
		b.WriteString(`\r`)
	case '\t':
		b.WriteString(`\t`)
	case '\a':
		b.WriteString(`\a`)
	case '\b':
		b.WriteString(`\b`)
	case '\f':
		b.WriteString(`\f`)
	case '\v':
		b.WriteString(`\v`)
	default:
		switch {
		case r < maxByteRune:
			fmt.Fprintf(b, `\x%02x`, r)
		case r <= maxBMPRune:
			fmt.Fprintf(b, `\u%04x`, r)
		default:
			fmt.Fprintf(b, `\U%08x`, r)
		}
	}
}
