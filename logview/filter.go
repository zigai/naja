package logview

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var errInvalidFieldFilter = errors.New("invalid field filter: expected key=value or key!=value")

// FieldFilter matches one structured field with equality (key=value) or inequality (key!=value).
type FieldFilter struct {
	Key     string
	Value   string
	Negated bool
}

// Filter defines all record-level filters evaluated before tailing.
//
//exhaustruct:optional
type Filter struct {
	MinLevel             *Level
	Components           []string
	ExcludeComponents    []string
	Fields               []FieldFilter
	Since                *time.Time
	Until                *time.Time
	Grep                 *regexp.Regexp
	InvertMatch          bool
	ComponentPrefixMatch bool
}

// ParseFieldFilter parses a "key=value" or "key!=value" expression.
func ParseFieldFilter(expr string) (FieldFilter, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return FieldFilter{}, errInvalidFieldFilter
	}

	eqIdx := strings.IndexByte(trimmed, '=')
	if eqIdx <= 0 {
		return FieldFilter{}, errInvalidFieldFilter
	}

	if trimmed[eqIdx-1] == '!' {
		key := strings.TrimSpace(trimmed[:eqIdx-1])
		if key == "" {
			return FieldFilter{}, errInvalidFieldFilter
		}

		return FieldFilter{Key: key, Value: trimmed[eqIdx+1:], Negated: true}, nil
	}

	key := strings.TrimSpace(trimmed[:eqIdx])
	if key == "" {
		return FieldFilter{}, errInvalidFieldFilter
	}

	return FieldFilter{Key: key, Value: trimmed[eqIdx+1:], Negated: false}, nil
}

// HasActiveFilters reports whether any filter constraint is set.
func (f Filter) HasActiveFilters() bool {
	return f.MinLevel != nil ||
		len(f.Components) > 0 ||
		len(f.ExcludeComponents) > 0 ||
		len(f.Fields) > 0 ||
		f.Since != nil ||
		f.Until != nil ||
		f.Grep != nil
}

// Matches reports whether rec satisfies all configured filters.
func (f Filter) Matches(rec Record) bool {
	if !f.matchesLevel(rec) {
		return false
	}

	if !f.matchesComponent(rec.Component) {
		return false
	}

	if !f.matchesTime(rec) {
		return false
	}

	if !f.matchesFields(rec) {
		return false
	}

	if !f.matchesGrep(rec) {
		return false
	}

	return true
}

func (f Filter) matchesLevel(rec Record) bool {
	if f.MinLevel == nil {
		return true
	}

	if !rec.HasLevel {
		return false
	}

	return rec.Level >= *f.MinLevel
}

func (f Filter) matchesComponent(component string) bool {
	if len(f.ExcludeComponents) > 0 &&
		componentInList(component, f.ExcludeComponents, f.ComponentPrefixMatch) {
		return false
	}

	if len(f.Components) > 0 && !componentInList(component, f.Components, f.ComponentPrefixMatch) {
		return false
	}

	return true
}

func componentInList(component string, targets []string, prefixMatch bool) bool {
	norm := strings.ToLower(strings.TrimSpace(component))
	if norm == "" {
		return false
	}

	for _, target := range targets {
		want := strings.ToLower(strings.TrimSpace(target))
		if want == "" {
			continue
		}

		if norm == want {
			return true
		}

		if prefixMatch && strings.HasPrefix(norm, want+".") {
			return true
		}
	}

	return false
}

func (f Filter) matchesTime(rec Record) bool {
	if f.Since == nil && f.Until == nil {
		return true
	}

	if !rec.HasTime {
		return false
	}

	if f.Since != nil && rec.Time.Before(*f.Since) {
		return false
	}

	if f.Until != nil && rec.Time.After(*f.Until) {
		return false
	}

	return true
}

func (f Filter) matchesFields(rec Record) bool {
	for _, ff := range f.Fields {
		actual, exists := lookupRecordField(rec, ff.Key)
		equal := exists && actual == ff.Value

		if ff.Negated {
			if equal {
				return false
			}

			continue
		}

		if !equal {
			return false
		}
	}

	return true
}

func lookupRecordField(rec Record, key string) (string, bool) {
	if val, ok := rec.Fields[key]; ok {
		return stringifyFieldValue(val), true
	}

	switch key {
	case "component":
		if rec.Component != "" {
			return rec.Component, true
		}
	case "level":
		if rec.HasLevel {
			return rec.Level.String(), true
		}
	case "message":
		if rec.Message != "" {
			return rec.Message, true
		}
	}

	return "", false
}

func (f Filter) matchesGrep(rec Record) bool {
	if f.Grep == nil {
		return true
	}

	matched := f.grepMatchesRecord(rec)
	if f.InvertMatch {
		return !matched
	}

	return matched
}

func (f Filter) grepMatchesRecord(rec Record) bool {
	if f.Grep.MatchString(rec.Raw) {
		return true
	}

	if rec.Message != "" && rec.Message != rec.Raw && f.Grep.MatchString(rec.Message) {
		return true
	}

	if rec.Component != "" && f.Grep.MatchString(rec.Component) {
		return true
	}

	if rec.HasLevel && f.Grep.MatchString(rec.Level.String()) {
		return true
	}

	for _, key := range rec.FieldOrder {
		pair := fmt.Sprintf("%s=%s", key, stringifyFieldValue(rec.Fields[key]))
		if f.Grep.MatchString(pair) {
			return true
		}
	}

	return false
}
