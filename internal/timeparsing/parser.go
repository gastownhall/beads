// Package timeparsing provides layered time parsing for relative date/time expressions.
//
// The parsing follows a layered architecture (ADR-001):
//  1. Compact duration (+6h, -1d, +2w)
//  2. Absolute timestamp (date-only, RFC3339, zone-less datetime)
//  3. Natural language (tomorrow, next monday)
package timeparsing

import (
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/olebedev/when"
	"github.com/olebedev/when/rules/common"
	"github.com/olebedev/when/rules/en"
)

// compactDurationRe matches compact duration patterns: [+-]?(\d+)(min|[hdwmy])
// Examples: +6h, -1d, +2w, 3m, 1y, +30min
var compactDurationRe = regexp.MustCompile(`^([+-]?)(\d+)(min|[hdwmy])$`)

// ParseCompactDuration parses compact duration syntax and returns the resulting time.
//
// Format: [+-]?(\d+)(min|[hdwmy])
//
// Units:
//   - min = minutes
//   - h = hours
//   - d = days
//   - w = weeks
//   - m = months (NOT minutes; use "min" for minutes)
//   - y = years
//
// Examples:
//   - "+30min" -> now + 30 minutes
//   - "+6h" -> now + 6 hours
//   - "-1d" -> now - 1 day
//   - "+2w" -> now + 2 weeks
//   - "3m"  -> now + 3 months (no sign = positive)
//   - "1y"  -> now + 1 year
//
// Returns error if input doesn't match the compact duration pattern.
func ParseCompactDuration(s string, now time.Time) (time.Time, error) {
	matches := compactDurationRe.FindStringSubmatch(s)
	if matches == nil {
		return time.Time{}, fmt.Errorf("not a compact duration: %q", s)
	}

	sign := matches[1]
	amountStr := matches[2]
	unit := matches[3]

	amount, err := strconv.Atoi(amountStr)
	if err != nil {
		// Should not happen given regex ensures digits, but handle gracefully
		return time.Time{}, fmt.Errorf("invalid duration amount: %q", amountStr)
	}

	// Apply sign (default positive)
	if sign == "-" {
		amount = -amount
	}

	return applyDuration(now, amount, unit), nil
}

// applyDuration applies the given amount and unit to the base time.
func applyDuration(base time.Time, amount int, unit string) time.Time {
	switch unit {
	case "min":
		return base.Add(time.Duration(amount) * time.Minute)
	case "h":
		return base.Add(time.Duration(amount) * time.Hour)
	case "d":
		return base.AddDate(0, 0, amount)
	case "w":
		return base.AddDate(0, 0, amount*7)
	case "m":
		return base.AddDate(0, amount, 0)
	case "y":
		return base.AddDate(amount, 0, 0)
	default:
		// Should not happen given regex, but return base unchanged
		return base
	}
}

// IsCompactDuration reports whether s is in the compact duration syntax that
// ParseCompactDuration parses; only an amount too large for an int matches it
// and still fails to parse. Callers that classify a compact duration without
// parsing it (the query lexer) use this instead of keeping their own copy of
// the unit set, so a unit added to compactDurationRe reaches them with no edit
// of theirs.
func IsCompactDuration(s string) bool {
	return compactDurationRe.MatchString(s)
}

// nlpParser is the singleton natural language parser (olebedev/when).
// Initialized lazily on first use.
var nlpParser *when.Parser

// getNLPParser returns the singleton NLP parser, initializing it if needed.
func getNLPParser() *when.Parser {
	if nlpParser == nil {
		nlpParser = when.New(nil)
		nlpParser.Add(en.All...)
		nlpParser.Add(common.All...)
	}
	return nlpParser
}

// parseNaturalLanguage parses natural language time expressions using olebedev/when.
//
// Examples:
//   - "tomorrow" -> tomorrow at current time
//   - "next monday" -> next Monday at current time
//   - "next monday at 9am" -> next Monday at 9:00
//   - "in 3 days" -> now + 3 days
//   - "3 days ago" -> now - 3 days
//
// Known Issues (olebedev/when):
//   - Month name "September" may not parse correctly in some contexts.
//     Workaround: Use date format "2025-09-15" instead of "September 15" or "Sep 15".
//     This is a known issue in the olebedev/when library.
//
// Returns error if input cannot be parsed as natural language.
func parseNaturalLanguage(s string, now time.Time) (time.Time, error) {
	parser := getNLPParser()
	result, err := parser.Parse(s, now)
	if err != nil {
		return time.Time{}, fmt.Errorf("NLP parse error: %w", err)
	}
	if result == nil {
		return time.Time{}, fmt.Errorf("not a natural language time expression: %q", s)
	}
	return result.Time, nil
}

// dateOnlyRe matches date-only format YYYY-MM-DD to avoid NLP misinterpretation.
var dateOnlyRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// datePrefixRe matches input that starts like a dashed date, after optional
// leading whitespace, by one of two branches:
//   - digits, a dash, optional digits and a second dash: two dashes with no
//     letter between them. That covers every YYYY-MM-DD-like form that
//     fails to parse (2025-1-5, 2025-011-05, 20255-01-05, 05-01-2025), a
//     missing field (2025-11- 08:30, 2025--07 08:30) and a trailing dash.
//   - three or more digits, a dash, one or two digits, then whitespace or the
//     end: a year and a month with no day (2025-11 08:30, 2025-11).
//
// It is not end-anchored: any such input is meant as an absolute time. A run
// of three or more digits before a single dash is not enough on its own,
// because 1030-11am and 0900-1700 tomorrow are clock ranges that natural
// language parsing reads; the second branch ends at whitespace or the end so
// that they stay with it. A short range with one dash (10-15, 3-5pm) is left
// to natural language parsing as well. The cost is that a clock range whose
// end has one or two digits and is followed by a space (1030-11 am) is
// refused with the year-and-month forms, since the two read alike.
var datePrefixRe = regexp.MustCompile(`^\s*(\d+-\d*-|\d{3,}-\d{1,2}(\s|$))`)

// ParseRelativeTime parses a time expression using the layered architecture (ADR-001).
//
// Parsing order:
//  1. Compact duration (+6h, -1d, +2w)
//  2. Absolute formats - checked before NLP to avoid misinterpretation:
//     date-only (2025-01-15), RFC3339 (2025-01-15T10:00:00Z), and zone-less
//     YYYY-MM-DD[T| ]HH:MM[:SS] (2025-01-15 10:00, 2025-01-15T10:00:00)
//  3. Natural language (tomorrow, next monday)
//
// Timezone-less inputs are interpreted in now's location. Input that starts
// like a dashed date but matches no absolute format (an invalid date, a
// missing or extra digit or field, another field order, leading whitespace, a 12-hour
// or zoned minute suffix, trailing text) is rejected rather than passed to
// natural language parsing. Returns the parsed time in UTC or an error if no
// layer could parse the input.
func ParseRelativeTime(s string, now time.Time) (time.Time, error) {
	location := now.Location()

	// Layer 1: Compact duration
	if t, err := ParseCompactDuration(s, now); err == nil {
		return t.UTC(), nil
	}

	// Layer 2: Absolute formats (must be checked before NLP to avoid misinterpretation)
	// NLP parser can incorrectly parse "2025-02-01" as a time, so we check date formats first.

	// Try date-only format (YYYY-MM-DD)
	if dateOnlyRe.MatchString(s) {
		if t, err := time.ParseInLocation("2006-01-02", s, location); err == nil {
			return t.UTC(), nil
		}
	}

	// Try RFC3339 format (2025-01-15T10:00:00Z)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}

	// Try ISO 8601 datetime without timezone (2025-01-15T10:00:00)
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", s, location); err == nil {
		return t.UTC(), nil
	}

	// Try datetime with space (2025-01-15 10:00:00)
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, location); err == nil {
		return t.UTC(), nil
	}

	// Try ISO 8601 datetime without seconds or timezone (2025-01-15T10:00)
	if t, err := time.ParseInLocation("2006-01-02T15:04", s, location); err == nil {
		return t.UTC(), nil
	}

	// Try datetime with space, without seconds (2025-01-15 10:00)
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, location); err == nil {
		return t.UTC(), nil
	}

	// A leading dashed date that no absolute layout accepted is a typo or an
	// unsupported form. NLP has no rule for dashed dates: it would pick up a
	// clock-like fragment of one ("11-07" as 11:07) and drop the date.
	if datePrefixRe.MatchString(s) {
		return time.Time{}, fmt.Errorf("cannot parse time expression: %q (absolute forms: YYYY-MM-DD, YYYY-MM-DD[T| ]HH:MM, YYYY-MM-DD[T| ]HH:MM:SS[.fff], RFC3339 such as 2025-01-15T10:00:00Z or 2025-01-15T10:00:00-05:00)", s)
	}

	// Layer 3: Natural language (after absolute formats to avoid misinterpretation)
	if t, err := parseNaturalLanguage(s, now); err == nil {
		return t.UTC(), nil
	}

	return time.Time{}, fmt.Errorf("cannot parse time expression: %q (examples: +30min, +6h, tomorrow, 2025-01-15)", s)
}
