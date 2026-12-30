// Package automations implements a zero-dependency 5-field CRON_TZ scheduler,
// trust-gated .uta/automations.yaml configuration, and an atomic JSON review
// queue shared with the Web Cockpit.
package automations

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSchedule represents a parsed 5-field cron expression (minute, hour,
// day-of-month, month, day-of-week) with an optional IANA timezone.
type CronSchedule struct {
	Raw      string
	Expr     string
	TZ       string
	Location *time.Location

	minute  uint64 // bits 0..59
	hour    uint64 // bits 0..23
	dom     uint64 // bits 1..31
	month   uint64 // bits 1..12
	dow     uint64 // bits 0..6 (0 = Sunday)
	domWild bool
	dowWild bool
}

var cronMacros = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4,
	"may": 5, "jun": 6, "jul": 7, "aug": 8,
	"sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3,
	"thu": 4, "fri": 5, "sat": 6,
}

// ParseCron parses a 5-field cron expression or macro, optionally prefixed
// with "CRON_TZ=<IANA>" or "TZ=<IANA>".
func ParseCron(expr string) (*CronSchedule, error) {
	return ParseCronWithTZ(expr, "")
}

// ParseCronWithTZ parses a 5-field cron expression or macro with an optional
// explicit IANA timezone (e.g. from the YAML `tz:` field). It also supports
// an inline `CRON_TZ=<IANA>` prefix inside expr; if both are specified and
// disagree, an error is returned.
func ParseCronWithTZ(expr, tz string) (*CronSchedule, error) {
	raw := strings.TrimSpace(expr)
	explicitTZ := strings.TrimSpace(tz)
	if raw == "" {
		return nil, errors.New("cron: empty schedule expression")
	}

	var prefixTZ string
	rest := raw
	if fields := strings.Fields(raw); len(fields) > 0 {
		first := fields[0]
		if strings.HasPrefix(first, "CRON_TZ=") {
			prefixTZ = strings.TrimSpace(strings.TrimPrefix(first, "CRON_TZ="))
			if prefixTZ == "" {
				return nil, fmt.Errorf("cron: empty CRON_TZ value in %q", expr)
			}
			rest = strings.TrimSpace(strings.TrimPrefix(raw, first))
		} else if strings.HasPrefix(first, "TZ=") {
			prefixTZ = strings.TrimSpace(strings.TrimPrefix(first, "TZ="))
			if prefixTZ == "" {
				return nil, fmt.Errorf("cron: empty TZ value in %q", expr)
			}
			rest = strings.TrimSpace(strings.TrimPrefix(raw, first))
		}
	}

	if prefixTZ != "" && explicitTZ != "" && prefixTZ != explicitTZ {
		return nil, fmt.Errorf("cron: conflicting timezones: schedule has %q, tz field has %q", prefixTZ, explicitTZ)
	}
	effectiveTZ := explicitTZ
	if effectiveTZ == "" {
		effectiveTZ = prefixTZ
	}

	var loc *time.Location
	if effectiveTZ != "" {
		loaded, err := time.LoadLocation(effectiveTZ)
		if err != nil {
			return nil, fmt.Errorf("cron: invalid timezone %q: %w", effectiveTZ, err)
		}
		loc = loaded
	}

	if rest == "" {
		return nil, fmt.Errorf("cron: missing schedule fields after timezone in %q", expr)
	}

	expanded := rest
	if strings.HasPrefix(rest, "@") {
		macro, ok := cronMacros[strings.ToLower(rest)]
		if !ok {
			return nil, fmt.Errorf("cron: unsupported macro %q", rest)
		}
		expanded = macro
	}

	parts := strings.Fields(expanded)
	if len(parts) != 5 {
		return nil, fmt.Errorf("cron: expected 5 fields (minute hour dom mon dow), got %d in %q", len(parts), rest)
	}

	minuteBits, _, err := parseCronField(parts[0], 0, 59, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron minute (%s): %w", parts[0], err)
	}
	hourBits, _, err := parseCronField(parts[1], 0, 23, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron hour (%s): %w", parts[1], err)
	}
	domBits, domWild, err := parseCronField(parts[2], 1, 31, nil, false)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-month (%s): %w", parts[2], err)
	}
	monthBits, _, err := parseCronField(parts[3], 1, 12, monthNames, false)
	if err != nil {
		return nil, fmt.Errorf("cron month (%s): %w", parts[3], err)
	}
	dowBits, dowWild, err := parseCronField(parts[4], 0, 7, dowNames, true)
	if err != nil {
		return nil, fmt.Errorf("cron day-of-week (%s): %w", parts[4], err)
	}

	return &CronSchedule{
		Raw:      raw,
		Expr:     rest,
		TZ:       effectiveTZ,
		Location: loc,
		minute:   minuteBits,
		hour:     hourBits,
		dom:      domBits,
		month:    monthBits,
		dow:      dowBits,
		domWild:  domWild,
		dowWild:  dowWild,
	}, nil
}

func parseCronField(field string, minVal, maxVal int, names map[string]int, isDOW bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, errors.New("empty field")
	}
	isWild := field == "*"
	var mask uint64

	for _, tok := range strings.Split(field, ",") {
		if tok == "" {
			return 0, false, fmt.Errorf("empty list element in %q", field)
		}
		rangePart := tok
		step := 1
		hasStep := false
		if slash := strings.IndexByte(tok, '/'); slash >= 0 {
			if strings.Count(tok, "/") > 1 {
				return 0, false, fmt.Errorf("multiple '/' in %q", tok)
			}
			rangePart = tok[:slash]
			stepStr := tok[slash+1:]
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return 0, false, fmt.Errorf("invalid step %q in %q", stepStr, tok)
			}
			step = n
			hasStep = true
		}

		var start, end int
		switch {
		case rangePart == "*":
			start = minVal
			end = maxVal
			if isDOW {
				// Avoid double-counting Sunday (0 and 7) when stepping over *.
				end = 6
			}
		case strings.Contains(rangePart, "-"):
			dashParts := strings.Split(rangePart, "-")
			if len(dashParts) != 2 || dashParts[0] == "" || dashParts[1] == "" {
				return 0, false, fmt.Errorf("invalid range %q", rangePart)
			}
			a, err := parseCronAtom(dashParts[0], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			b, err := parseCronAtom(dashParts[1], minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			// Allow FRI-SUN (5-0 -> 5-7) in day-of-week ranges.
			if isDOW && b == 0 && strings.EqualFold(dashParts[1], "sun") && a > 0 {
				b = 7
			}
			if a > b {
				return 0, false, fmt.Errorf("range start %d > end %d in %q", a, b, rangePart)
			}
			start, end = a, b
		default:
			v, err := parseCronAtom(rangePart, minVal, maxVal, names)
			if err != nil {
				return 0, false, err
			}
			start = v
			if hasStep {
				end = maxVal
				if isDOW {
					end = 6
				}
			} else {
				end = v
			}
		}

		for v := start; v <= end; v += step {
			bit := v
			if isDOW && bit == 7 {
				bit = 0
			}
			mask |= 1 << uint(bit)
		}
	}

	if mask == 0 {
		return 0, false, fmt.Errorf("field %q matches no values", field)
	}
	return mask, isWild, nil
}

func parseCronAtom(raw string, minVal, maxVal int, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToLower(raw)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d..%d]", v, minVal, maxVal)
	}
	return v, nil
}

func (s *CronSchedule) locFor(t time.Time) *time.Location {
	if s != nil && s.Location != nil {
		return s.Location
	}
	if t.Location() != nil {
		return t.Location()
	}
	return time.UTC
}

func (s *CronSchedule) matchesDay(t time.Time) bool {
	domOK := (s.dom & (1 << uint(t.Day()))) != 0
	dowOK := (s.dow & (1 << uint(t.Weekday()))) != 0
	if !s.domWild && !s.dowWild {
		return domOK || dowOK
	}
	return domOK && dowOK
}

// Matches reports whether t's minute, hour, day, month, and weekday satisfy
// the 5-field cron schedule in the schedule's timezone (or t's location when
// no timezone was configured).
func (s *CronSchedule) Matches(t time.Time) bool {
	if s == nil {
		return false
	}
	lt := t.In(s.locFor(t))
	if (s.month & (1 << uint(lt.Month()))) == 0 {
		return false
	}
	if !s.matchesDay(lt) {
		return false
	}
	if (s.hour & (1 << uint(lt.Hour()))) == 0 {
		return false
	}
	return (s.minute & (1 << uint(lt.Minute()))) != 0
}

// Next returns the earliest time strictly after after that matches the cron
// schedule, in the schedule's timezone (or after's location if unset). Returns
// the zero time if no match exists within 5 years (e.g., February 30).
func (s *CronSchedule) Next(after time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	loc := s.locFor(after)
	a := after.In(loc)
	// Start strictly after `after` at the next whole minute boundary.
	t := a.Add(time.Minute - time.Duration(a.Second())*time.Second - time.Duration(a.Nanosecond())).In(loc)
	limit := a.AddDate(5, 0, 0)

	for !t.After(limit) {
		if (s.month & (1 << uint(t.Month()))) == 0 {
			next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			if !next.After(t) {
				t = t.Add(time.Hour).In(loc)
			} else {
				t = next
			}
			continue
		}
		if !s.matchesDay(t) {
			next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			if !next.After(t) {
				t = t.Add(time.Hour).In(loc)
			} else {
				t = next
			}
			continue
		}
		if (s.hour & (1 << uint(t.Hour()))) == 0 {
			next := time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			if !next.After(t) {
				t = t.Add(time.Minute).In(loc)
			} else {
				t = next
			}
			continue
		}
		if (s.minute & (1 << uint(t.Minute()))) == 0 {
			t = t.Add(time.Minute).In(loc)
			continue
		}
		return t
	}
	return time.Time{}
}
