package webdav

import (
	"errors"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/aaronfaby/icloud-cli/internal/output"
)

// errAmbiguousTime means a stored local time falls in a DST fold.
// An untouched endpoint may keep that value; a value the user supplied may not.
var errAmbiguousTime = errors.New("ambiguous event time")

func invalidEventTime() error {
	return output.Validation("invalid_event_time", "use ordered dates for all-day events, or RFC3339 times; local times require an IANA time_zone and must be unambiguous", nil)
}

// EventTimes builds DATE properties (exclusive end) or UTC DATE-TIME properties.
func EventTimes(start, end string, allDay bool, zone string) ([]string, error) {
	a, err := parseEndpoint(start, allDay, zone)
	if err != nil {
		return nil, invalidEventTime()
	}
	b, err := parseEndpoint(end, allDay, zone)
	if err != nil {
		return nil, invalidEventTime()
	}
	if !b.After(a) {
		return nil, invalidEventTime()
	}
	if !allDay && (a.Nanosecond() != 0 || b.Nanosecond() != 0 || a.UTC().Year() < 1 || a.UTC().Year() > 9999 || b.UTC().Year() < 1 || b.UTC().Year() > 9999) {
		return nil, invalidEventTime()
	}
	return []string{formatEndpoint("DTSTART", a, allDay), formatEndpoint("DTEND", b, allDay)}, nil
}

func parseEndpoint(s string, allDay bool, zone string) (time.Time, error) {
	s = strings.TrimSpace(s)
	zone = strings.TrimSpace(zone)
	if allDay {
		if zone != "" {
			return time.Time{}, invalidEventTime()
		}
		t, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, invalidEventTime()
		}
		return t, nil
	}
	var loc *time.Location
	if zone != "" {
		var err error
		loc, err = time.LoadLocation(zone)
		if err != nil || zone == "Local" {
			return time.Time{}, invalidEventTime()
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if loc != nil {
			_, a := t.Zone()
			_, b := t.In(loc).Zone()
			if a != b {
				return time.Time{}, invalidEventTime()
			}
		}
		return t, nil
	}
	if loc == nil {
		if t, err := time.Parse("20060102T150405Z", s); err == nil {
			return t, nil
		}
		return time.Time{}, invalidEventTime()
	}
	layout := "2006-01-02T15:04:05"
	if len(s) == 16 {
		layout = "2006-01-02T15:04"
	}
	wall, err := time.Parse(layout, s)
	if err != nil {
		return time.Time{}, invalidEventTime()
	}
	offsets := map[int]bool{}
	for h := -48; h <= 48; h++ {
		_, off := wall.Add(time.Duration(h) * time.Hour).In(loc).Zone()
		offsets[off] = true
	}
	var found []time.Time
	for off := range offsets {
		candidate := wall.Add(-time.Duration(off) * time.Second)
		if candidate.In(loc).Format(layout) == s {
			found = append(found, candidate)
		}
	}
	if len(found) == 0 {
		return time.Time{}, invalidEventTime()
	}
	if len(found) != 1 {
		return time.Time{}, errAmbiguousTime
	}
	return found[0], nil
}

func formatEndpoint(name string, t time.Time, allDay bool) string {
	if allDay {
		return name + ";VALUE=DATE:" + t.Format("20060102")
	}
	return name + ":" + t.UTC().Format("20060102T150405Z")
}

func storedEndpointTime(line contentLine) (time.Time, error) {
	all := strings.EqualFold(parameter(line.head, "VALUE"), "DATE")
	zone := parameter(line.head, "TZID")
	value := strings.TrimSpace(line.value)
	if all {
		if len(value) == 8 && !strings.Contains(value, "-") {
			value = value[0:4] + "-" + value[4:6] + "-" + value[6:8]
		}
		return parseEndpoint(value, true, "")
	}
	if zone != "" {
		if len(value) == 15 && value[8] == 'T' {
			value = value[0:4] + "-" + value[4:6] + "-" + value[6:8] + "T" + value[9:11] + ":" + value[11:13] + ":" + value[13:15]
		}
		return parseEndpoint(value, false, zone)
	}
	return parseEndpoint(value, false, "")
}
