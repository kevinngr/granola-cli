package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// parseFlags separates flags from positional arguments wherever they appear.
// spec maps each flag name to whether it takes a value.
func parseFlags(args []string, spec map[string]bool) (map[string]string, []string, error) {
	flags := map[string]string{}
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") {
			positional = append(positional, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		takesValue, known := spec[name]
		if !known {
			return nil, nil, fmt.Errorf("unknown flag --%s", name)
		}
		switch {
		case !takesValue && hasValue:
			return nil, nil, fmt.Errorf("--%s does not take a value", name)
		case !takesValue:
			value = "true"
		case !hasValue:
			i++
			if i >= len(args) {
				return nil, nil, fmt.Errorf("--%s requires a value", name)
			}
			// The next flag is not a value: the value was left out.
			if strings.HasPrefix(args[i], "--") {
				return nil, nil, fmt.Errorf("--%s requires a value: for a value that starts with --, write --%s=VALUE", name, name)
			}
			value = args[i]
		}
		flags[name] = value
	}
	return flags, positional, nil
}

func intFlag(flags map[string]string, name string, fallback int) (int, error) {
	raw, ok := flags[name]
	if !ok {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("--%s must be a positive number", name)
	}
	return n, nil
}

// parseDate accepts YYYY-MM-DD, RFC 3339, today, yesterday, and ages such as
// 7d, 2w and 3m. dateOnly reports that the value names a whole day.
func parseDate(raw string, now time.Time) (t time.Time, dateOnly bool, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	switch s {
	case "today":
		return midnight, true, nil
	case "yesterday":
		return midnight.AddDate(0, 0, -1), true, nil
	}
	if len(s) >= 2 {
		if n, convErr := strconv.Atoi(s[:len(s)-1]); convErr == nil && n >= 0 && n <= maxAge {
			switch s[len(s)-1] {
			case 'd':
				return midnight.AddDate(0, 0, -n), true, nil
			case 'w':
				return midnight.AddDate(0, 0, -7*n), true, nil
			case 'm':
				return monthsBefore(midnight, n), true, nil
			}
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, now.Location()); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
		return t, false, nil
	}
	return time.Time{}, false, fmt.Errorf("cannot read date %q: use YYYY-MM-DD, today, yesterday, or an age such as 7d", raw)
}

// maxAge bounds the number in an age such as 7d. Far larger numbers would
// overflow the date arithmetic and produce a meaningless date.
const maxAge = 100_000

// monthsBefore is the same day of the month n months earlier, or that
// month's last day when it is shorter: one month before March 31 is the end
// of February, where AddDate would roll over into March.
func monthsBefore(day time.Time, n int) time.Time {
	first := time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, day.Location()).AddDate(0, -n, 0)
	last := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(day.Day(), last), 0, 0, 0, 0, day.Location())
}

type dateRange struct {
	since, until time.Time
}

func parseRange(flags map[string]string) (dateRange, error) {
	var r dateRange
	now := time.Now()
	if raw, ok := flags["date"]; ok {
		_, since := flags["since"]
		_, until := flags["until"]
		if since || until {
			return r, errors.New("use --date alone, or --since and --until")
		}
		t, dateOnly, err := parseDate(raw, now)
		if err != nil {
			return r, err
		}
		if !dateOnly {
			return r, errors.New("--date takes a day, such as 2026-12-01 or yesterday")
		}
		r.since, r.until = t, t.AddDate(0, 0, 1)
		return r, nil
	}
	if raw, ok := flags["since"]; ok {
		t, _, err := parseDate(raw, now)
		if err != nil {
			return r, err
		}
		r.since = t
	}
	if raw, ok := flags["until"]; ok {
		t, dateOnly, err := parseDate(raw, now)
		if err != nil {
			return r, err
		}
		if dateOnly {
			t = t.AddDate(0, 0, 1)
		}
		r.until = t
	}
	return r, nil
}

func (r dateRange) contains(date string) bool {
	if r.since.IsZero() && r.until.IsZero() {
		return true
	}
	t, err := time.Parse(time.RFC3339, date)
	if err != nil {
		return false
	}
	if !r.since.IsZero() && t.Before(r.since) {
		return false
	}
	return r.until.IsZero() || t.Before(r.until)
}
