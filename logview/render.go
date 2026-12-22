package logview

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

const (
	ansiReset     = "\x1b[0m"
	ansiTime      = "\x1b[90m"
	ansiTrace     = "\x1b[1;37m"
	ansiDebug     = "\x1b[1;34m"
	ansiInfo      = "\x1b[1;32m"
	ansiWarn      = "\x1b[1;33m"
	ansiError     = "\x1b[1;31m"
	ansiFatal     = "\x1b[1;7;31m"
	ansiComponent = "\x1b[1;2m"
	ansiFieldKey  = "\x1b[2m"
	ansiHighlight = "\x1b[36m"

	fullTimestampLayout = "2006-01-02 15:04:05"
	timeOnlyLayout      = "15:04:05"
	relativeWidth       = 10
	defaultWrapWidth    = 80
	minWrapBodyWidth    = 16
	justNowThresholdSec = 5
	relativeDaysCutoff  = 30
	usPerMillisecond    = 1000.0
	nsPerMicrosecond    = 1000.0
	nsPerMillisecond    = 1_000_000.0
	msPerSecond         = 1000.0
	msPerMinute         = 60000.0
	secondsPerMinute    = 60

	escapeGrowPad  = 8
	quoteGrowPad   = 4
	jsonObjInitCap = 4
	maxByteRune    = 0x100
	maxBMPRune     = 0xffff
	bidiArabicMark = 0x061c
	bidiLRM        = 0x200e
	bidiRLM        = 0x200f
)

var (
	defaultHighSignalKeys = []string{
		"error",
		"code",
		"status",
		"duration",
		"duration_ms",
		"duration_us",
		"duration_ns",
		"operation",
	}
	defaultPruneKeys = []string{"pid", "version", "commit"}
)

// RenderOptions controls human and JSON log record formatting.
//
//exhaustruct:optional
type RenderOptions struct {
	Color           bool
	TTY             bool
	Width           int
	Verbose         bool
	Relative        bool
	UTC             bool
	NoWrap          bool
	JSON            bool
	Pretty          bool
	SameDayElision  bool
	InjectComponent bool
	Location        *time.Location
	Now             func() time.Time
	HighSignalKeys  []string
	PruneKeys       []string
	PruneFunc       func(rec Record, key string, val any) bool
}

// EscapeTerminal sanitizes untrusted text for terminal output by escaping ASCII C0/DEL controls,
// C1 controls (\u0080-\u009f), and Unicode bidirectional overrides without escaping normal quotes
// or backslashes.
func EscapeTerminal(s string) string {
	if !containsHostileRune(s) {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + escapeGrowPad)

	for i := 0; i < len(s); {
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

// FormatRecord formats one record as either human-readable text or uncolored JSON.
func FormatRecord(rec Record, opts RenderOptions) string {
	if opts.JSON {
		return formatJSONRecord(rec, opts.Pretty, opts.InjectComponent)
	}

	return formatHumanRecord(rec, opts)
}

// WriteRecord formats rec and writes it with a trailing newline to w, flushing if w supports Flush.
func WriteRecord(w io.Writer, rec Record, opts RenderOptions) error {
	line := FormatRecord(rec, opts)
	if _, err := io.WriteString(w, line+"\n"); err != nil {
		return fmt.Errorf("write log record: %w", err)
	}

	if flusher, ok := w.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return fmt.Errorf("flush log record: %w", err)
		}
	}

	return nil
}

// AllFromToday reports whether every timestamped record in records falls on today's calendar date
// in loc (used for same-day date elision on bounded finite runs).
func AllFromToday(records []Record, now time.Time, loc *time.Location) bool {
	if len(records) == 0 {
		return false
	}

	if loc == nil {
		loc = time.Local //nolint:gosmopolitan // CLI logs default to workstation local time
	}

	ny, nm, nd := now.In(loc).Date()
	seenTime := false

	for _, rec := range records {
		if !rec.HasTime {
			continue
		}

		seenTime = true

		ry, rm, rd := rec.Time.In(loc).Date()
		if ry != ny || rm != nm || rd != nd {
			return false
		}
	}

	return seenTime
}

func containsHostileRune(s string) bool {
	for i := 0; i < len(s); {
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

func formatJSONRecord(rec Record, pretty bool, injectComponent bool) string {
	rawBytes := encodeJSONRecordBytes(rec, injectComponent)

	if !pretty {
		var compact bytes.Buffer
		if err := json.Compact(&compact, rawBytes); err == nil {
			return compact.String()
		}

		return string(rawBytes)
	}

	var indented bytes.Buffer
	if err := json.Indent(&indented, rawBytes, "", "  "); err == nil {
		return indented.String()
	}

	return string(rawBytes)
}

func encodeJSONRecordBytes(rec Record, injectComponent bool) []byte {
	if rec.Structured && json.Valid([]byte(rec.Raw)) {
		return maybeInjectComponentJSON([]byte(rec.Raw), rec.Component, injectComponent)
	}

	obj := make(map[string]any, jsonObjInitCap)
	if rec.HasTime {
		obj["time"] = rec.Time.UTC().Format(time.RFC3339Nano)
	}

	if rec.HasLevel {
		obj["level"] = rec.Level.String()
	}

	if rec.Component != "" {
		obj["component"] = rec.Component
	}

	obj["message"] = rec.Message
	if !utf8.ValidString(rec.Message) {
		obj[rawMessageBase64Key] = base64.StdEncoding.EncodeToString([]byte(rec.Message))
	}

	for _, k := range rec.FieldOrder {
		obj[k] = rec.Fields[k]
	}

	encoded, err := marshalJSONNoEscape(obj)
	if err == nil {
		return encoded
	}

	fallback, fbErr := marshalJSONNoEscape(map[string]string{"message": rec.Raw})
	if fbErr != nil {
		return []byte(`{"message":""}`)
	}

	return fallback
}

func maybeInjectComponentJSON(raw []byte, component string, inject bool) []byte {
	if !inject || component == "" {
		return raw
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}

	if compRaw, ok := obj["component"]; ok {
		var existing string
		if err := json.Unmarshal(compRaw, &existing); err == nil &&
			strings.TrimSpace(existing) != "" {
			return raw
		}
	}

	compBytes, err := marshalJSONNoEscape(component)
	if err != nil {
		return raw
	}

	obj["component"] = json.RawMessage(compBytes)

	encoded, err := marshalJSONNoEscape(obj)
	if err != nil {
		return raw
	}

	return encoded
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer

	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}

	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func formatHumanRecord(rec Record, opts RenderOptions) string {
	loc := resolveLocation(opts)

	now := time.Now()
	if opts.Now != nil {
		now = opts.Now()
	}

	tsPlain := formatTimestamp(rec, now, loc, opts)
	levelPlain := formatLevelLabel(rec)

	var prefix strings.Builder

	hangCols := 0

	if tsPlain != "" {
		prefix.WriteString(styleText(tsPlain, ansiTime, opts.Color))
		prefix.WriteByte(' ')

		hangCols += ansi.StringWidth(tsPlain) + 1
	}

	if levelPlain != "" {
		prefix.WriteString(styleText(levelPlain, levelANSICode(rec.Level), opts.Color))
		prefix.WriteByte(' ')

		hangCols += ansi.StringWidth(levelPlain) + 1
	}

	tokens := buildBodyTokens(rec, opts)
	if !opts.TTY || opts.NoWrap {
		if len(tokens) == 0 {
			return strings.TrimRight(prefix.String(), " ")
		}

		return prefix.String() + strings.Join(tokens, " ")
	}

	width := opts.Width
	if width <= 0 {
		width = defaultWrapWidth
	}

	return wrapTokens(prefix.String(), hangCols, tokens, width)
}

func resolveLocation(opts RenderOptions) *time.Location {
	if opts.UTC {
		return time.UTC
	}

	if opts.Location != nil {
		return opts.Location
	}

	return time.Local //nolint:gosmopolitan // CLI logs default to workstation local time
}

func formatTimestamp(rec Record, now time.Time, loc *time.Location, opts RenderOptions) string {
	if !rec.HasTime {
		return ""
	}

	t := rec.Time.In(loc)
	if opts.Relative {
		return formatRelativeTime(t, now.In(loc))
	}

	if opts.SameDayElision {
		return EscapeTerminal(t.Format(timeOnlyLayout))
	}

	return EscapeTerminal(t.Format(fullTimestampLayout))
}

func formatRelativeTime(t time.Time, now time.Time) string {
	diff := max(now.Sub(t), 0)

	var label string

	switch {
	case diff < justNowThresholdSec*time.Second:
		label = "just now"
	case diff < time.Minute:
		label = fmt.Sprintf("%ds ago", int(diff.Seconds()))
	case diff < time.Hour:
		label = fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < hoursPerDay*time.Hour:
		label = fmt.Sprintf("%dh ago", int(diff.Hours()))
	case diff < relativeDaysCutoff*hoursPerDay*time.Hour:
		label = fmt.Sprintf("%dd ago", int(diff.Hours()/hoursPerDay))
	default:
		label = t.Format("2006-01-02")
	}

	if len(label) < relativeWidth {
		return strings.Repeat(" ", relativeWidth-len(label)) + label
	}

	return label
}

func formatLevelLabel(rec Record) string {
	if !rec.HasLevel && !rec.Structured {
		return ""
	}

	if !rec.HasLevel {
		return LevelInfo.PaddedLabel()
	}

	return rec.Level.PaddedLabel()
}

func levelANSICode(level Level) string {
	switch level {
	case LevelTrace:
		return ansiTrace
	case LevelDebug:
		return ansiDebug
	case LevelInfo:
		return ansiInfo
	case LevelWarn:
		return ansiWarn
	case LevelError:
		return ansiError
	case LevelFatal:
		return ansiFatal
	default:
		return ansiInfo
	}
}

func buildBodyTokens(rec Record, opts RenderOptions) []string {
	var tokens []string

	if rec.Component != "" {
		comp := EscapeTerminal(rec.Component) + ":"
		tokens = append(tokens, styleText(comp, ansiComponent, opts.Color))
	}

	if rec.Message != "" {
		msg := EscapeTerminal(rec.Message)
		if !opts.TTY || opts.NoWrap {
			tokens = append(tokens, msg)
		} else {
			tokens = append(tokens, strings.Fields(msg)...)
		}
	}

	if !rec.Structured || len(rec.FieldOrder) == 0 {
		return tokens
	}

	keys := orderFields(rec, opts)
	for _, key := range keys {
		val := rec.Fields[key]
		if !opts.Verbose &&
			(shouldPrune(key, val, opts.PruneKeys) ||
				(opts.PruneFunc != nil && opts.PruneFunc(rec, key, val))) {
			continue
		}

		tokens = append(tokens, formatFieldToken(key, val, opts.Color))
	}

	return tokens
}

func orderFields(rec Record, opts RenderOptions) []string {
	highSignal := opts.HighSignalKeys
	if len(highSignal) == 0 {
		highSignal = defaultHighSignalKeys
	}

	ordered := make([]string, 0, len(rec.FieldOrder))
	seen := make(map[string]bool, len(rec.FieldOrder))

	for _, hk := range highSignal {
		if _, ok := rec.Fields[hk]; ok && !seen[hk] {
			ordered = append(ordered, hk)
			seen[hk] = true
		}
	}

	for _, key := range rec.FieldOrder {
		if !seen[key] {
			ordered = append(ordered, key)
			seen[key] = true
		}
	}

	return ordered
}

func shouldPrune(key string, val any, extraPrune []string) bool {
	if s, ok := val.(string); ok && s == "" {
		return true
	}

	if val == nil {
		return true
	}

	if slices.Contains(defaultPruneKeys, key) {
		return true
	}

	return slices.Contains(extraPrune, key)
}

func formatFieldToken(key string, val any, color bool) string {
	safeKey := EscapeTerminal(key)
	renderedVal := formatFieldValue(key, val)

	styledKey := styleText(safeKey+"=", ansiFieldKey, color)
	if isHighlightKey(key) {
		renderedVal = styleText(renderedVal, ansiHighlight, color)
	}

	return styledKey + renderedVal
}

func isHighlightKey(key string) bool {
	switch key {
	case "status", "code", "error_code", "duration", "duration_ms", "duration_us", "duration_ns":
		return true
	default:
		return false
	}
}

func formatFieldValue(key string, val any) string {
	if formatted, ok := formatDurationField(key, val); ok {
		return formatted
	}

	switch typed := val.(type) {
	case string:
		return quoteFieldString(EscapeTerminal(typed))
	case bool:
		return strconv.FormatBool(typed)
	case json.Number:
		return EscapeTerminal(typed.String())
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return quoteFieldString(EscapeTerminal(fmt.Sprint(typed)))
		}

		// Escape any raw C1 control or bidi bytes inside JSON arrays/objects.
		return EscapeTerminal(string(encoded))
	}
}

func formatDurationField(key string, val any) (string, bool) {
	num, ok := asFloat64(val)
	if !ok {
		return "", false
	}

	switch key {
	case "duration_ms":
		return formatDurationMillis(num), true
	case "duration_us":
		return formatDurationMicros(num), true
	case "duration_ns":
		return formatDurationNanos(num), true
	default:
		return "", false
	}
}

func quoteFieldString(safe string) string {
	if safe == "" {
		return `""`
	}

	if !strings.ContainsAny(safe, " \t\r\n\"=") {
		return safe
	}

	var b strings.Builder
	b.Grow(len(safe) + quoteGrowPad)
	b.WriteByte('"')

	for i := range len(safe) {
		switch safe[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(safe[i])
		}
	}

	b.WriteByte('"')

	return b.String()
}

func asFloat64(val any) (float64, bool) {
	switch typed := val.(type) {
	case json.Number:
		f, err := typed.Float64()
		return f, err == nil
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	default:
		return 0, false
	}
}

func formatDurationMicros(us float64) string {
	if math.IsNaN(us) || math.IsInf(us, 0) || us < 0 {
		return strconv.FormatFloat(us, 'f', -1, 64) + "us"
	}

	if us < usPerMillisecond {
		if us == math.Trunc(us) {
			return fmt.Sprintf("%dus", int64(us))
		}

		return fmt.Sprintf("%.1fus", us)
	}

	return formatDurationMillis(us / usPerMillisecond)
}

func formatDurationNanos(ns float64) string {
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns < 0 {
		return strconv.FormatFloat(ns, 'f', -1, 64) + "ns"
	}

	if ns < nsPerMicrosecond {
		return fmt.Sprintf("%dns", int64(math.Round(ns)))
	}

	if ns < nsPerMillisecond {
		return formatDurationMicros(ns / nsPerMicrosecond)
	}

	return formatDurationMillis(ns / nsPerMillisecond)
}

func formatDurationMillis(ms float64) string {
	if math.IsNaN(ms) || math.IsInf(ms, 0) || ms < 0 {
		return strconv.FormatFloat(ms, 'f', -1, 64) + "ms"
	}

	switch {
	case ms < msPerSecond:
		if ms == math.Trunc(ms) {
			return fmt.Sprintf("%dms", int64(ms))
		}

		return fmt.Sprintf("%.1fms", ms)
	case ms < msPerMinute:
		return fmt.Sprintf("%.1fs", ms/msPerSecond)
	default:
		totalSec := int64(math.Round(ms / msPerSecond))
		mins := totalSec / secondsPerMinute
		secs := totalSec % secondsPerMinute

		return fmt.Sprintf("%dm%ds", mins, secs)
	}
}

func styleText(text string, code string, color bool) string {
	if !color || code == "" || text == "" {
		return text
	}

	return code + text + ansiReset
}

func wrapTokens(prefix string, hangCols int, tokens []string, width int) string {
	if len(tokens) == 0 {
		return strings.TrimRight(prefix, " ")
	}

	avail := max(width-hangCols, minWrapBodyWidth)
	indent := strings.Repeat(" ", hangCols)

	var b strings.Builder
	b.WriteString(prefix)

	lineW := 0

	for _, tok := range tokens {
		tokW := ansi.StringWidth(tok)
		if lineW == 0 {
			b.WriteString(tok)

			lineW = tokW

			continue
		}

		if lineW+1+tokW <= avail {
			b.WriteByte(' ')
			b.WriteString(tok)

			lineW += 1 + tokW

			continue
		}

		b.WriteByte('\n')
		b.WriteString(indent)
		b.WriteString(tok)

		lineW = tokW
	}

	return b.String()
}
