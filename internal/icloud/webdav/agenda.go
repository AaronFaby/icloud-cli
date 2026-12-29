package webdav

import (
	"context"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/output"
)

const (
	agendaDate     = "2006-01-02"
	agendaDateTime = "20060102T150405"
	// Limit output aggregated across calendars as well as each DAV response.
	maxAgendaEvents = 100_000
)

type AgendaEvent struct {
	Summary      string `json:"summary"`
	Calendar     string `json:"calendar"`
	Start        string `json:"start"`
	End          string `json:"end"`
	AllDay       bool   `json:"all_day"`
	Location     string `json:"location,omitempty"`
	UID          string `json:"uid"`
	Href         string `json:"href"`
	RecurrenceID string `json:"recurrence_id,omitempty"`
	start        time.Time
}

// Agenda returns events overlapping local dates starting with the day of now.
func (c *Client) Agenda(ctx context.Context, now time.Time, days int) ([]AgendaEvent, error) {
	if days < 1 || days > 366 {
		return nil, output.Validation("invalid_agenda_days", "agenda days must be between 1 and 366", nil)
	}
	loc := now.Location()
	y, m, d := now.Date()
	first := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	last := first.AddDate(0, 0, days)
	start, end := agendaLocalTime(first, loc, true), agendaLocalTime(last, loc, true)
	// shortcut: calendar and server zones may differ from the display zone, use CALDAV:timezone if this needs tighter queries.
	// Pad the server query for dates and floating times; filter against the exact local window below.
	from := start.UTC().Add(-48 * time.Hour).Format(agendaDateTime + "Z")
	to := end.UTC().Add(48 * time.Hour).Format(agendaDateTime + "Z")
	calendars, err := c.listCalendars(ctx, "resourcetype")
	if err != nil {
		return nil, err
	}
	body := calendarQueryBody(from, to, true)
	events := []AgendaEvent{}
	seen := map[string]bool{}
	size := 0
	for _, calendar := range calendars {
		if !calendar.isCalendar || calendar.noCalendarEvents || seen[calendar.Href] {
			continue
		}
		seen[calendar.Href] = true
		resources, err := c.xmlRequest(ctx, "REPORT", calendar.Href, body, "1", "calendar-data")
		if err != nil {
			return nil, wrapRemote("caldav_agenda_failed", "failed to fetch calendar agenda", err)
		}
		name := calendar.DisplayName
		if name == "" {
			name = calendar.Href
		}
		for _, res := range resources {
			instances, err := agendaInstances(res.Data, name, res.Href, loc)
			if err != nil {
				return nil, err
			}
			for _, instance := range instances {
				begin, finish := start, end
				eventStart, eventEnd := instance.event.start, instance.end
				if instance.event.AllDay {
					begin, finish = first, last
					eventStart = instance.date
				}
				point := eventStart.Equal(eventEnd)
				if !eventStart.Before(finish) || eventEnd.Before(begin) || !point && eventEnd.Equal(begin) {
					continue
				}
				event := instance.event
				size += len(event.Summary) + len(event.Calendar) + len(event.Start) + len(event.End) +
					len(event.Location) + len(event.UID) + len(event.Href) + len(event.RecurrenceID)
				if len(events) == maxAgendaEvents || size > maxDAVBody {
					return nil, output.Remote("agenda_limit", "calendar agenda is too large; request fewer days", nil)
				}
				events = append(events, event)
			}
		}
	}
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i], events[j]
		if !a.start.Equal(b.start) {
			return a.start.Before(b.start)
		}
		if a.AllDay != b.AllDay {
			return a.AllDay
		}
		if a.Href != b.Href {
			return a.Href < b.Href
		}
		return a.RecurrenceID < b.RecurrenceID
	})
	return events, nil
}

type agendaInstance struct {
	event AgendaEvent
	date  time.Time // Civil start of an all-day event, represented in UTC.
	end   time.Time // Civil end date or timed end instant.
}

func agendaInstances(data, calendar, href string, loc *time.Location) ([]agendaInstance, error) {
	lines, err := parseContent(data, "VEVENT")
	if err != nil {
		return nil, invalidAgendaEvent()
	}
	var instances []agendaInstance
	var props map[string]contentLine
	found := false
	for _, line := range lines {
		switch {
		case line.depth == 1 && line.name == "BEGIN" && strings.EqualFold(line.value, "VEVENT"):
			props = map[string]contentLine{}
			found = true
		case line.depth == 2 && props != nil:
			switch line.name {
			case "END":
				if !strings.EqualFold(props["STATUS"].value, "CANCELLED") {
					instance, err := agendaNormalize(props, calendar, href, loc)
					if err != nil {
						return nil, err
					}
					instances = append(instances, instance)
				}
				props = nil
			case "RRULE", "RDATE", "EXDATE", "EXRULE":
				return nil, output.Remote("agenda_unexpanded_recurrence", "calendar server returned recurrence rules instead of expanded events", nil)
			case "DTSTART", "DTEND", "DURATION", "UID", "SUMMARY", "LOCATION", "STATUS", "RECURRENCE-ID":
				if _, exists := props[line.name]; exists {
					return nil, invalidAgendaEvent()
				}
				props[line.name] = line
			}
		}
	}
	if !found {
		return nil, invalidAgendaEvent()
	}
	return instances, nil
}

func agendaNormalize(p map[string]contentLine, calendar, href string, loc *time.Location) (agendaInstance, error) {
	startLine := p["DTSTART"]
	allDay := strings.EqualFold(parameter(startLine.head, "VALUE"), "DATE")
	start, err := agendaEndpoint(startLine, allDay, loc)
	if err != nil || strings.TrimSpace(p["UID"].value) == "" {
		return agendaInstance{}, invalidAgendaEvent()
	}
	finish := start
	endLine, hasEnd := p["DTEND"]
	duration, hasDuration := p["DURATION"]
	switch {
	case hasEnd && hasDuration:
		return agendaInstance{}, invalidAgendaEvent()
	case hasEnd:
		finish, err = agendaEndpoint(endLine, allDay, loc)
	case hasDuration:
		finish, err = agendaDurationEnd(start, duration.value, allDay)
	case allDay:
		finish = start.AddDate(0, 0, 1)
	}
	if err != nil || (hasEnd || hasDuration || allDay) && !finish.After(start) {
		return agendaInstance{}, invalidAgendaEvent()
	}
	event := AgendaEvent{
		Summary: unescapeText(p["SUMMARY"].value), Calendar: calendar, AllDay: allDay,
		Location: unescapeText(p["LOCATION"].value), UID: unescapeText(p["UID"].value),
		Href: href, RecurrenceID: p["RECURRENCE-ID"].value,
	}
	if allDay {
		event.Start, event.End = start.Format(agendaDate), finish.Format(agendaDate)
		event.start = agendaLocalTime(start, loc, true)
	} else {
		event.start = start
		start, finish = start.In(loc), finish.In(loc)
		event.Start, event.End = start.Format(time.RFC3339), finish.Format(time.RFC3339)
	}
	if start.Year() < 1 || finish.Year() > 9999 {
		return agendaInstance{}, invalidAgendaEvent()
	}
	return agendaInstance{event: event, date: start, end: finish}, nil
}

func agendaEndpoint(line contentLine, allDay bool, loc *time.Location) (time.Time, error) {
	value := strings.ToUpper(parameter(line.head, "VALUE"))
	zone := parameter(line.head, "TZID")
	if allDay {
		if value != "DATE" || zone != "" {
			return time.Time{}, invalidAgendaEvent()
		}
		return time.Parse("20060102", line.value)
	}
	if value != "" && value != "DATE-TIME" {
		return time.Time{}, invalidAgendaEvent()
	}
	if zone == "" && strings.HasSuffix(line.value, "Z") {
		if len(line.value) != len(agendaDateTime)+1 {
			return time.Time{}, invalidAgendaEvent()
		}
		return time.Parse(agendaDateTime+"Z", line.value)
	}
	if zone != "" {
		var err error
		loc, err = time.LoadLocation(zone)
		if err != nil || zone == "Local" {
			return time.Time{}, invalidAgendaEvent()
		}
	}
	wall, err := time.Parse(agendaDateTime, line.value)
	if err != nil || len(line.value) != len(agendaDateTime) {
		return time.Time{}, invalidAgendaEvent()
	}
	return agendaLocalTime(wall, loc, false), nil
}

// Resolve RFC 5545 gaps with the old offset and folds with the first occurrence.
// A day boundary in a gap is the transition instant, the first time that day exists.
func agendaLocalTime(wall time.Time, loc *time.Location, dayBoundary bool) time.Time {
	y, m, d := wall.Date()
	hour, minute, second := wall.Clock()
	guess := time.Date(y, m, d, hour, minute, second, 0, loc)
	lower, upper := guess.ZoneBounds()
	for _, transition := range []time.Time{lower, upper} {
		if transition.IsZero() {
			continue
		}
		_, before := transition.Add(-time.Nanosecond).Zone()
		_, after := transition.Zone()
		oldWall := transition.UTC().Add(time.Duration(before) * time.Second)
		newWall := transition.UTC().Add(time.Duration(after) * time.Second)
		if before > after && !wall.Before(newWall) && wall.Before(oldWall) {
			return wall.Add(-time.Duration(before) * time.Second).In(loc)
		}
		if before < after && !wall.Before(oldWall) && wall.Before(newWall) {
			if dayBoundary {
				return transition
			}
			return wall.Add(-time.Duration(before) * time.Second).In(loc)
		}
	}
	return guess
}

var agendaDuration = regexp.MustCompile(`^\+?P(?:([0-9]+)W|(?:([0-9]+)D)?(?:T(?:([0-9]+)H)?(?:([0-9]+)M)?(?:([0-9]+)S)?)?)$`)

func agendaDurationEnd(start time.Time, value string, allDay bool) (time.Time, error) {
	parts := agendaDuration.FindStringSubmatch(value)
	if parts == nil || strings.HasSuffix(value, "T") || allDay && strings.Contains(value, "T") {
		return time.Time{}, invalidAgendaEvent()
	}
	n := [5]int64{}
	for i, part := range parts[1:] {
		if part == "" {
			continue
		}
		number, err := strconv.ParseInt(part, 10, 32)
		if err != nil {
			return time.Time{}, invalidAgendaEvent()
		}
		n[i] = number
	}
	days := 7*n[0] + n[1]
	seconds := 3600*n[2] + 60*n[3] + n[4]
	if days > 3_652_059 || seconds > math.MaxInt64/int64(time.Second) {
		return time.Time{}, invalidAgendaEvent()
	}
	if days > 0 {
		y, m, d := start.Date()
		hour, minute, second := start.Clock()
		wall := time.Date(y, m, d+int(days), hour, minute, second, 0, time.UTC)
		start = agendaLocalTime(wall, start.Location(), false)
	}
	return start.Add(time.Duration(seconds) * time.Second), nil
}

func invalidAgendaEvent() error {
	return output.Remote("invalid_agenda_event", "calendar server returned an invalid or unsupported agenda event", nil)
}
