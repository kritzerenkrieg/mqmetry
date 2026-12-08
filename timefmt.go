package main

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // zone names for device mappings (F8) work on any host
)

// One timestamp parser for device payloads (B12) and API parameters (C4).
// Every result is unix milliseconds. Accepted:
//
//   - epoch numbers in seconds, milliseconds, microseconds or nanoseconds,
//     told apart by magnitude, fractions allowed: 1765180800, 1765180800.5,
//     1765180800000, 1765180800000000
//   - ISO 8601 / RFC 3339 and their usual relatives: 2026-12-08T10:00:00Z,
//     2026-12-08 10:00:00.123+07:00, 2026-12-08T10:00+0700, 2026/12/08 10:00,
//     2026-12-08T10:00:00,5Z (comma fraction), 2026-12-08 10:00:00 UTC,
//     20261208T100000Z (basic format), 2026-12-08 (midnight)
//   - HTTP / e-mail dates: Mon, 08 Dec 2026 10:00:00 GMT (RFC 1123, 822, 850),
//     ANSI C and Unix date output
//
// A date or time without a zone is UTC (C17). Relative times ("now",
// "now-1h", "-15m", "-7d") are accepted by parseTimeParam only: in a
// device payload they would mean nothing.

var errBadTime = errors.New("unrecognised time")

// scaleEpoch turns an epoch number in s, ms, µs or ns into ms.
func scaleEpoch(f float64) int64 {
	switch a := math.Abs(f); {
	case a < 1e11: // seconds (until year 5138)
		return int64(math.Round(f * 1e3))
	case a < 1e14: // milliseconds
		return int64(math.Round(f))
	case a < 1e17: // microseconds
		return int64(math.Round(f / 1e3))
	default: // nanoseconds
		return int64(math.Round(f / 1e6))
	}
}

var (
	// date part: 2026-12-08 or 2026/12/08, then an optional time part.
	reDateLead = regexp.MustCompile(`^(\d{4})[-/](\d{1,2})[-/](\d{1,2})(?:[Tt ]+(.*))?$`)
	// time part: 10:00[:00[.frac]] then an optional zone.
	reTimePart = regexp.MustCompile(`^(\d{1,2}):(\d{2})(?::(\d{2})(?:[.,](\d{1,9}))?)?\s*(.*)$`)
	reZone     = regexp.MustCompile(`^(?:Z|z|UTC|GMT|[+-]\d{2}(?::?\d{2})?)$`)
)

// isoTime parses the ISO-like forms by hand, so separators, comma
// fractions, missing seconds and zone spellings all work.
func isoTime(s string, loc *time.Location) (time.Time, bool) {
	m := reDateLead.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	y, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	d, _ := strconv.Atoi(m[3])
	var hh, mm, ss, ns int
	if rest := strings.TrimSpace(m[4]); rest != "" {
		t := reTimePart.FindStringSubmatch(rest)
		if t == nil {
			return time.Time{}, false
		}
		hh, _ = strconv.Atoi(t[1])
		mm, _ = strconv.Atoi(t[2])
		ss, _ = strconv.Atoi(t[3])
		if t[4] != "" {
			frac := (t[4] + "000000000")[:9]
			ns, _ = strconv.Atoi(frac)
		}
		if z := strings.TrimSpace(t[5]); z != "" {
			if !reZone.MatchString(z) {
				return time.Time{}, false
			}
			if z[0] == '+' || z[0] == '-' {
				digits := strings.ReplaceAll(z[1:], ":", "")
				zh, _ := strconv.Atoi(digits[:2])
				zm := 0
				if len(digits) == 4 {
					zm, _ = strconv.Atoi(digits[2:])
				}
				off := zh*3600 + zm*60
				if z[0] == '-' {
					off = -off
				}
				loc = time.FixedZone("", off)
			}
		}
	}
	if mo < 1 || mo > 12 || d < 1 || d > 31 || hh > 24 || mm > 59 || ss > 60 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, hh, mm, ss, ns, loc)
	if t.Day() != d && !(hh == 24) { // 2026-02-31 and the like
		return time.Time{}, false
	}
	return t, true
}

// Other layouts tried in order with time.Parse.
var timeLayouts = []string{
	"20060102T150405Z0700",
	"20060102T150405.999999999Z0700",
	"20060102T150405",
	time.RFC1123Z,
	time.RFC1123,
	"Mon, 2 Jan 2006 15:04:05 MST",
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"2 Jan 2006 15:04:05 MST",
	"2 Jan 2006 15:04:05 -0700",
	time.RFC850,
	time.RFC822Z,
	time.RFC822,
	time.ANSIC,
	time.UnixDate,
	time.RubyDate,
	"2006-01-02 15:04:05.999999999 -0700 MST", // Go's own time.String()
}

// parseAbsTime parses an absolute time: an epoch number or a date string.
// A time without a zone is UTC (C17).
func parseAbsTime(s string) (int64, error) { return parseAbsTimeIn(s, time.UTC) }

// parseAbsTimeIn is parseAbsTime with the zone used for zone-less times
// (a device mapping's zone, F8).
func parseAbsTimeIn(s string, loc *time.Location) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errBadTime
	}
	if f, ok := parseNumber(s); ok {
		return scaleEpoch(f), nil
	}
	if t, ok := isoTime(s, loc); ok {
		return t.UnixMilli(), nil
	}
	for _, l := range timeLayouts {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("%w %q", errBadTime, s)
}

var reRelPart = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(ns|us|µs|ms|s|m|h|d|w)`)

// parseRelDur parses "1h", "90m", "1d12h", "1.5h" (d = 24 h, w = 7 d).
func parseRelDur(s string) (time.Duration, bool) {
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return 0, false
	}
	idx := reRelPart.FindAllStringSubmatchIndex(s, -1)
	pos := 0
	var total float64
	unit := map[string]float64{
		"ns": 1, "us": 1e3, "µs": 1e3, "ms": 1e6, "s": 1e9, "m": 60e9, "h": 3600e9,
		"d": 86400e9, "w": 7 * 86400e9,
	}
	for _, m := range idx {
		if m[0] != pos {
			return 0, false
		}
		n, _ := strconv.ParseFloat(s[m[2]:m[3]], 64)
		total += n * unit[s[m[4]:m[5]]]
		pos = m[1]
	}
	if pos != len(s) || total > math.MaxInt64 {
		return 0, false
	}
	return time.Duration(total), true
}

// parseTimeParam parses an API time parameter: anything parseAbsTime takes,
// plus "now", "now-1h", "now+30m" and the short "-1h".
func parseTimeParam(s string, now time.Time) (int64, error) {
	s = strings.TrimSpace(s)
	rel := s
	if strings.HasPrefix(strings.ToLower(rel), "now") {
		rel = strings.TrimSpace(rel[3:])
		if rel == "" {
			return now.UnixMilli(), nil
		}
	} else if !strings.HasPrefix(rel, "-") && !strings.HasPrefix(rel, "+") {
		return parseAbsTime(s)
	}
	if rel != "" && (rel[0] == '-' || rel[0] == '+') {
		if d, ok := parseRelDur(rel[1:]); ok {
			if rel[0] == '-' {
				d = -d
			}
			return now.Add(d).UnixMilli(), nil
		}
	}
	// "-1765180800" and the like: a signed epoch number.
	return parseAbsTime(s)
}
