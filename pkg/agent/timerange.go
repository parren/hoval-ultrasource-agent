package agent

import (
	"fmt"
	"strings"
	"time"
)

type TimePoint struct {
	Hour   int
	Minute int
}

type TimeRange struct {
	Start TimePoint
	End   TimePoint
}

type TimeRanges []TimeRange

func (tr TimeRanges) String() string {
	var parts []string
	for _, r := range tr {
		parts = append(parts, fmt.Sprintf("%02d:%02d-%02d:%02d", r.Start.Hour, r.Start.Minute, r.End.Hour, r.End.Minute))
	}
	return strings.Join(parts, ",")
}

func (tr *TimeRanges) Set(value string) error {
	var parsed TimeRanges
	for _, rangeStr := range strings.Split(value, ",") {
		rangeStr = strings.TrimSpace(rangeStr)
		if rangeStr == "" {
			continue
		}
		parts := strings.Split(rangeStr, "-")
		if len(parts) != 2 {
			return fmt.Errorf("invalid range format: %s", rangeStr)
		}

		start, err := parseTimePoint(parts[0])
		if err != nil {
			return fmt.Errorf("invalid start time in range %s: %v", rangeStr, err)
		}

		end, err := parseTimePoint(parts[1])
		if err != nil {
			return fmt.Errorf("invalid end time in range %s: %v", rangeStr, err)
		}

		parsed = append(parsed, TimeRange{Start: start, End: end})
	}
	*tr = append(*tr, parsed...)
	return nil
}

func ParseTimeRanges(values []string) (TimeRanges, error) {
	var tr TimeRanges
	for _, v := range values {
		if err := tr.Set(v); err != nil {
			return nil, err
		}
	}
	return tr, nil
}

func parseTimePoint(s string) (TimePoint, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return TimePoint{}, err
	}
	return TimePoint{Hour: t.Hour(), Minute: t.Minute()}, nil
}

// Contains reports whether t falls inside any configured range and returns the
// remaining duration until the matching range ends. Ranges where start > end
// wrap around midnight.
func (tr TimeRanges) Contains(t time.Time) (bool, time.Duration) {
	for _, r := range tr {
		start := time.Date(t.Year(), t.Month(), t.Day(), r.Start.Hour, r.Start.Minute, 0, 0, t.Location())
		end := time.Date(t.Year(), t.Month(), t.Day(), r.End.Hour, r.End.Minute, 0, 0, t.Location())

		if start.After(end) {
			if t.Equal(start) || t.After(start) {
				end = time.Date(t.Year(), t.Month(), t.Day()+1, r.End.Hour, r.End.Minute, 0, 0, t.Location())
				return true, end.Sub(t)
			}
			if t.Before(end) {
				return true, end.Sub(t)
			}
		} else {
			if (t.Equal(start) || t.After(start)) && t.Before(end) {
				return true, end.Sub(t)
			}
		}
	}
	return false, 0
}
