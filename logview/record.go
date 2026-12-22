package logview

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// LevelTrace is fine-grained diagnostic output.
	LevelTrace Level = iota + 1
	// LevelDebug is diagnostic output for developers.
	LevelDebug
	// LevelInfo is normal operational milestones.
	LevelInfo
	// LevelWarn is degraded or recovered unexpected conditions.
	LevelWarn
	// LevelError is user-visible or unrecoverable errors.
	LevelError
	// LevelFatal is process-terminating errors or panics.
	LevelFatal

	pinoTrace = 10
	pinoDebug = 20
	pinoInfo  = 30
	pinoWarn  = 40
	pinoError = 50
	pinoFatal = 60

	epochMillisThreshold    = 1e12
	epochMicrosThreshold    = 1e15
	epochNanosThreshold     = 1e18
	epochMillisThresholdInt = int64(1_000_000_000_000)
	epochMicrosThresholdInt = int64(1_000_000_000_000_000)
	epochNanosThresholdInt  = int64(1_000_000_000_000_000_000)
	maxInt64Float           = float64(0x1p63)
	minInt64Float           = -float64(0x1p63)
	rawMessageBase64Key     = "message_raw_base64"
	decimalBase             = 10
	bitSize64               = 64
)

var (
	errInvalidLevel = errors.New(
		"invalid log level: expected trace, debug, info, warn, or error",
	)
	timeAliasKeys      = []string{"time", "timestamp", "ts", "@timestamp"}
	levelAliasKeys     = []string{"level", "lvl", "severity"}
	componentAliasKeys = []string{"component", "subsystem"}
	messageAliasKeys   = []string{"message", "msg", "event"}
)

// Level represents a normalized log severity ordered from most verbose to most severe.
type Level int

// Record holds a parsed log record (either structured JSON or normalized plain text).
//
//exhaustruct:optional
type Record struct {
	Raw        string
	Time       time.Time
	HasTime    bool
	Level      Level
	HasLevel   bool
	Component  string
	Message    string
	Fields     map[string]any
	FieldOrder []string
	Structured bool
}

// String returns the canonical lowercase level name.
func (l Level) String() string {
	switch l {
	case LevelTrace:
		return "trace"
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	case LevelFatal:
		return "fatal"
	default:
		return ""
	}
}

// PaddedLabel returns the 5-character uppercase display label for human output.
func (l Level) PaddedLabel() string {
	switch l {
	case LevelTrace:
		return "TRACE"
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO "
	case LevelWarn:
		return "WARN "
	case LevelError:
		return "ERROR"
	case LevelFatal:
		return "FATAL"
	default:
		return "INFO "
	}
}

// ParseLevel parses a user-supplied --level flag value (accepting "warning" as an alias for "warn").
func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "trace":
		return LevelTrace, nil
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	default:
		return 0, errInvalidLevel
	}
}

// ParseRecordLevel parses a level string or numeric value from a stored log record.
func ParseRecordLevel(val any) (Level, bool) {
	switch typed := val.(type) {
	case string:
		return parseStringRecordLevel(typed)
	case float64:
		return parseFloatRecordLevel(typed)
	case int:
		return parseNumericLevel(int64(typed))
	case int64:
		return parseNumericLevel(typed)
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return parseNumericLevel(n)
		}

		if f, err := typed.Float64(); err == nil {
			return parseFloatRecordLevel(f)
		}
	}

	return 0, false
}

// ParseLine decodes one raw log line (with trailing CR/LF stripped).
// It returns (record, true) for valid JSON objects and (plainRecord, false) for non-JSON lines.
func ParseLine(line []byte, defaultComponent string) (Record, bool) {
	trimmed := bytes.TrimRight(line, "\r\n")
	raw := string(trimmed)

	if len(trimmed) == 0 || trimmed[0] != '{' {
		return plainRecord(raw, defaultComponent), false
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return plainRecord(raw, defaultComponent), false
	}

	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return plainRecord(raw, defaultComponent), false
	}

	rec := Record{
		Raw:        raw,
		Component:  defaultComponent,
		Structured: true,
		Fields:     make(map[string]any, len(payload)),
	}

	consumed := assignKnownFields(&rec, payload)

	for key, val := range payload {
		if consumed[key] {
			continue
		}

		rec.Fields[key] = val
		rec.FieldOrder = append(rec.FieldOrder, key)
	}

	slices.Sort(rec.FieldOrder)

	return rec, true
}

func plainRecord(raw string, defaultComponent string) Record {
	return Record{
		Raw:        raw,
		Component:  defaultComponent,
		Message:    raw,
		Structured: false,
	}
}

func assignKnownFields(rec *Record, payload map[string]any) map[string]bool {
	consumed := make(map[string]bool, len(timeAliasKeys)+len(levelAliasKeys)+1)

	for _, key := range timeAliasKeys {
		if val, ok := payload[key]; ok && assignTimeField(rec, val) {
			consumed[key] = true
			break
		}
	}

	for _, key := range levelAliasKeys {
		if val, ok := payload[key]; ok && assignLevelField(rec, val) {
			consumed[key] = true
			break
		}
	}

	for _, key := range componentAliasKeys {
		if val, ok := payload[key]; ok && assignComponentField(rec, val) {
			consumed[key] = true
			break
		}
	}

	for _, key := range messageAliasKeys {
		if val, ok := payload[key]; ok && assignMessageField(rec, val) {
			consumed[key] = true

			if rec.Message != "" {
				break
			}
		}
	}

	if restoreRawMessage(rec, payload) {
		consumed[rawMessageBase64Key] = true
	}

	return consumed
}

func restoreRawMessage(rec *Record, payload map[string]any) bool {
	rawB64, ok := payload[rawMessageBase64Key].(string)
	if !ok || rawB64 == "" {
		return false
	}

	decoded, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil || utf8.Valid(decoded) {
		return false
	}

	if replaceInvalidUTF8(decoded) != rec.Message {
		return false
	}

	rec.Message = string(decoded)

	return true
}

func replaceInvalidUTF8(data []byte) string {
	var b strings.Builder
	b.Grow(len(data))

	for i := 0; i < len(data); {
		if data[i] < utf8.RuneSelf {
			b.WriteByte(data[i])
			i++

			continue
		}

		_, size := utf8.DecodeRune(data[i:])
		if size == 1 {
			b.WriteRune(utf8.RuneError)

			i++

			continue
		}

		b.Write(data[i : i+size])
		i += size
	}

	return b.String()
}

func assignTimeField(rec *Record, val any) bool {
	if rec.HasTime {
		return false
	}

	parsed, ok := parseRecordTime(val)
	if !ok {
		return false
	}

	rec.Time = parsed
	rec.HasTime = true

	return true
}

func assignLevelField(rec *Record, val any) bool {
	if rec.HasLevel {
		return false
	}

	parsed, ok := ParseRecordLevel(val)
	if !ok {
		return false
	}

	rec.Level = parsed
	rec.HasLevel = true

	return true
}

func assignComponentField(rec *Record, val any) bool {
	s, ok := val.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return false
	}

	rec.Component = strings.TrimSpace(s)

	return true
}

func assignMessageField(rec *Record, val any) bool {
	if rec.Message != "" {
		return false
	}

	s, ok := val.(string)
	if !ok {
		return false
	}

	rec.Message = s

	return true
}

func parseStringRecordLevel(raw string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "trace", "trc":
		return LevelTrace, true
	case "debug", "dbg":
		return LevelDebug, true
	case "info", "inf", "notice":
		return LevelInfo, true
	case "warn", "warning", "wrn":
		return LevelWarn, true
	case "error", "err":
		return LevelError, true
	case "fatal", "panic", "dpanic", "critical", "crit", "alert", "emerg", "emergency":
		return LevelFatal, true
	default:
		return 0, false
	}
}

func parseFloatRecordLevel(v float64) (Level, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
		return 0, false
	}

	if v < minInt64Float || v >= maxInt64Float {
		return 0, false
	}

	return parseNumericLevel(int64(v))
}

func parseNumericLevel(n int64) (Level, bool) {
	switch {
	case n == pinoTrace:
		return LevelTrace, true
	case n == pinoDebug:
		return LevelDebug, true
	case n == pinoInfo:
		return LevelInfo, true
	case n == pinoWarn:
		return LevelWarn, true
	case n == pinoError:
		return LevelError, true
	case n >= pinoFatal:
		return LevelFatal, true
	default:
		return 0, false
	}
}

func parseRecordTime(val any) (time.Time, bool) {
	switch typed := val.(type) {
	case string:
		return parseStringTime(typed)
	case json.Number:
		if i, err := typed.Int64(); err == nil {
			return epochIntToTime(i)
		}

		if f, err := typed.Float64(); err == nil {
			return epochFloatToTime(f)
		}
	case float64:
		return epochFloatToTime(typed)
	case int64:
		return epochIntToTime(typed)
	}

	return time.Time{}, false
}

func parseStringTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}

	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed, true
		}
	}

	if i, err := strconv.ParseInt(s, decimalBase, bitSize64); err == nil {
		return epochIntToTime(i)
	}

	if f, err := strconv.ParseFloat(s, bitSize64); err == nil {
		return epochFloatToTime(f)
	}

	return time.Time{}, false
}

func epochIntToTime(v int64) (time.Time, bool) {
	if v <= 0 {
		return time.Time{}, false
	}

	switch {
	case v >= epochNanosThresholdInt:
		return time.Unix(0, v).UTC(), true
	case v >= epochMicrosThresholdInt:
		return time.UnixMicro(v).UTC(), true
	case v >= epochMillisThresholdInt:
		return time.UnixMilli(v).UTC(), true
	default:
		return time.Unix(v, 0).UTC(), true
	}
}

func epochFloatToTime(v float64) (time.Time, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v >= maxInt64Float {
		return time.Time{}, false
	}

	switch {
	case v >= epochNanosThreshold:
		return time.Unix(0, int64(v)).UTC(), true
	case v >= epochMicrosThreshold:
		return time.UnixMicro(int64(v)).UTC(), true
	case v >= epochMillisThreshold:
		return time.UnixMilli(int64(v)).UTC(), true
	default:
		sec, frac := math.Modf(v)
		return time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC(), true
	}
}

func stringifyFieldValue(val any) string {
	switch typed := val.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		return strconv.FormatBool(typed)
	case json.Number:
		return typed.String()
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return fmt.Sprint(typed)
		}

		return string(encoded)
	}
}
