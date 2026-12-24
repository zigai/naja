package logview

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxFilterSpan is the maximum accepted duration span for time filters (100,000 days).
	MaxFilterSpan = 100_000 * 24 * time.Hour
	hoursPerDay   = 24
	daysPerWeek   = 7
	noonHour      = 12
	nanosPerSec   = float64(time.Second)
	nanosPerMin   = float64(time.Minute)
	nanosPerHour  = float64(time.Hour)
	nanosPerDay   = float64(hoursPerDay * time.Hour)
	nanosPerWeek  = float64(daysPerWeek * hoursPerDay * time.Hour)
)

// ErrInvalidTimeFilter is returned when a time filter or duration expression cannot be parsed
// or falls outside [0, MaxFilterSpan].
var ErrInvalidTimeFilter = errors.New("invalid time filter")

// ParseHumanDuration parses a strictly positive duration expression supporting compound units
// (ns, us, ms, s, m, h, d, w), such as "15m", "2h", or "1w2d3h".
func ParseHumanDuration(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("%w: duration cannot be empty", ErrInvalidTimeFilter)
	}

	dur, matched, err := parsePositiveDuration(trimmed)
	if err != nil {
		return 0, err
	}

	if !matched {
		return 0, fmt.Errorf(
			"%w %q: expected a positive duration (15m, 2h, 1d, 1w)",
			ErrInvalidTimeFilter,
			raw,
		)
	}

	return dur, nil
}

// ParseTimeFilter parses a --since or start-bound expression in loc relative to now.
// Supported forms: positive compound durations (15m, 2h, 1d, 1w, 1w2d3h), "today",
// "yesterday", RFC3339, YYYY-MM-DD, YYYY-MM-DD HH:MM[:SS], and HH:MM[:SS]
// (which rolls back to yesterday if that clock instant is still in the future relative to now).
func ParseTimeFilter(raw string, now time.Time, loc *time.Location) (time.Time, error) {
	return ParseTimeBound(raw, now, loc, false)
}

// ParseTimeBound parses a time filter bound in loc relative to now. When endOfDay is true,
// date-only expressions ("today", "yesterday", "YYYY-MM-DD") resolve to the final nanosecond
// of that calendar day in loc rather than its start.
func ParseTimeBound(
	raw string,
	now time.Time,
	loc *time.Location,
	endOfDay bool,
) (time.Time, error) {
	if loc == nil {
		loc = time.Local //nolint:gosmopolitan // CLI logs default to workstation local time
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("%w: time value cannot be empty", ErrInvalidTimeFilter)
	}

	localNow := now.In(loc)

	switch strings.ToLower(trimmed) {
	case "today":
		if endOfDay {
			return endOfDayInstant(localNow, loc), nil
		}

		return startOfDay(localNow, loc), nil
	case "yesterday":
		yesterday := dayNoon(localNow, loc).AddDate(0, 0, -1)
		if endOfDay {
			return endOfDayInstant(yesterday, loc), nil
		}

		return startOfDay(yesterday, loc), nil
	}

	if dur, matched, err := parsePositiveDuration(trimmed); matched {
		if err != nil {
			return time.Time{}, err
		}

		return localNow.Add(-dur), nil
	}

	if parsed, ok := parseAbsoluteTimestamp(trimmed, localNow, loc, endOfDay); ok {
		return parsed, nil
	}

	return time.Time{}, fmt.Errorf(
		"%w %q: expected a positive duration (15m, 2h, 1d, 1w), today, yesterday, or timestamp",
		ErrInvalidTimeFilter,
		raw,
	)
}

func startOfDay(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return startOfDayYMD(y, m, d, loc)
}

func startOfDayYMD(y int, m time.Month, day int, loc *time.Location) time.Time {
	candidate := time.Date(y, m, day, 0, 0, 0, 0, loc)
	if cy, cm, cd := candidate.Date(); cy == y && cm == m && cd == day {
		return candidate
	}

	// Midnight fell inside a DST spring-forward gap; binary-search the first instant of (y, m, day).
	hi := time.Date(y, m, day, noonHour, 0, 0, 0, loc)
	if hy, hm, hd := hi.Date(); hy != y || hm != m || hd != day {
		return candidate
	}

	lo := candidate
	for hi.Sub(lo) > time.Nanosecond {
		mid := lo.Add(hi.Sub(lo) / 2)
		if my, mm, md := mid.In(loc).Date(); my == y && mm == m && md == day {
			hi = mid
		} else {
			lo = mid
		}
	}

	return hi
}

func dayNoon(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, noonHour, 0, 0, 0, loc)
}

func endOfDayInstant(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return endOfDayYMD(y, m, d, loc)
}

func endOfDayYMD(y int, m time.Month, day int, loc *time.Location) time.Time {
	nextNoon := time.Date(y, m, day, noonHour, 0, 0, 0, loc).AddDate(0, 0, 1)
	return startOfDay(nextNoon, loc).Add(-time.Nanosecond)
}

func parseAbsoluteTimestamp(
	raw string,
	localNow time.Time,
	loc *time.Location,
	endOfDay bool,
) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.In(loc), true
		}
	}

	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if parsed, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return parsed, true
		}
	}

	if parsed, err := time.Parse("2006-01-02", raw); err == nil {
		y, m, d := parsed.Date()
		if endOfDay {
			return endOfDayYMD(y, m, d, loc), true
		}

		return startOfDayYMD(y, m, d, loc), true
	}

	for _, layout := range []string{"15:04:05", "15:04"} {
		if parsed, err := time.ParseInLocation(layout, raw, loc); err == nil {
			candidate := time.Date(
				localNow.Year(),
				localNow.Month(),
				localNow.Day(),
				parsed.Hour(),
				parsed.Minute(),
				parsed.Second(),
				0,
				loc,
			)
			if candidate.After(localNow) {
				candidate = candidate.AddDate(0, 0, -1)
			}

			return candidate, true
		}
	}

	return time.Time{}, false
}

func parsePositiveDuration(raw string) (time.Duration, bool, error) {
	if raw == "" {
		return 0, false, nil
	}

	if rest, neg := strings.CutPrefix(raw, "-"); neg {
		if _, ok := sumDurationNanos(rest); ok {
			return 0, true, fmt.Errorf(
				"%w %q: duration must be positive",
				ErrInvalidTimeFilter,
				raw,
			)
		}

		return 0, false, nil
	}

	totalNs, ok := sumDurationNanos(raw)
	if !ok {
		return 0, false, nil
	}

	if totalNs <= 0 || totalNs > float64(MaxFilterSpan) {
		return 0, true, fmt.Errorf(
			"%w %q: duration must be between 1ns and %v",
			ErrInvalidTimeFilter,
			raw,
			MaxFilterSpan,
		)
	}

	dur := time.Duration(math.Round(totalNs))
	if dur <= 0 || dur > MaxFilterSpan {
		return 0, true, fmt.Errorf(
			"%w %q: duration must be between 1ns and %v",
			ErrInvalidTimeFilter,
			raw,
			MaxFilterSpan,
		)
	}

	return dur, true, nil
}

func sumDurationNanos(raw string) (float64, bool) {
	var (
		totalNs  float64
		segments int
	)

	for i := 0; i < len(raw); {
		segNs, nextIdx, ok := parseDurationSegment(raw, i)
		if !ok {
			return 0, false
		}

		totalNs += segNs
		i = nextIdx
		segments++
	}

	return totalNs, segments > 0
}

func parseDurationSegment(raw string, start int) (float64, int, bool) {
	numEnd, ok := scanDurationNumber(raw, start)
	if !ok || numEnd >= len(raw) {
		return 0, start, false
	}

	val, err := strconv.ParseFloat(raw[start:numEnd], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, start, false
	}

	unitEnd := scanAlphaUnit(raw, numEnd)

	mult, unitOK := durationUnitNanos(strings.ToLower(raw[numEnd:unitEnd]))
	if !unitOK {
		return 0, start, false
	}

	return val * mult, unitEnd, true
}

func scanDurationNumber(raw string, start int) (int, bool) {
	i := start
	hasDigit := false
	hasDot := false

	for i < len(raw) {
		ch := raw[i]
		if ch >= '0' && ch <= '9' {
			hasDigit = true
			i++

			continue
		}

		if ch == '.' && !hasDot {
			hasDot = true
			i++

			continue
		}

		break
	}

	return i, hasDigit
}

func scanAlphaUnit(raw string, start int) int {
	i := start
	for i < len(raw) && ((raw[i] >= 'a' && raw[i] <= 'z') || (raw[i] >= 'A' && raw[i] <= 'Z')) {
		i++
	}

	return i
}

func durationUnitNanos(unit string) (float64, bool) {
	switch unit {
	case "ns":
		return 1, true
	case "us":
		return float64(time.Microsecond), true
	case "ms":
		return float64(time.Millisecond), true
	case "s":
		return nanosPerSec, true
	case "m":
		return nanosPerMin, true
	case "h":
		return nanosPerHour, true
	case "d":
		return nanosPerDay, true
	case "w":
		return nanosPerWeek, true
	default:
		return 0, false
	}
}
