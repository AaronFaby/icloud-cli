package webdav

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/config"
)

func TestAgendaAcrossCalendarsAndDST(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	calls := []string{}
	client := agendaTestClient(t, func(r *http.Request) *http.Response {
		calls = append(calls, r.URL.Path)
		request, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if r.Method != "REPORT" || r.Header.Get("Depth") != "1" {
			t.Fatalf("unexpected REPORT method or depth: %s %s", r.Method, r.Header)
		}
		const bounds = ` start="20260306T080000Z" end="20260311T070000Z"/>`
		for _, tag := range []string{"<C:expand", "<C:time-range"} {
			if !strings.Contains(string(request), tag+bounds) {
				t.Fatalf("missing window for %s: %s", tag, request)
			}
		}
		var entries string
		switch r.URL.Path {
		case "/calendars/work/":
			entries = agendaTestCalendarData(r.URL.Path, "series", `BEGIN:VEVENT
UID:daily
DTSTART:20260308T100000Z
DURATION:PT30M
SUMMARY:Standup\, day one
LOCATION:Room
  A
END:VEVENT
BEGIN:VEVENT
UID:daily
RECURRENCE-ID:20260308T180000Z
DTSTART:20260308T180000Z
END:VEVENT
BEGIN:VEVENT
UID:daily
RECURRENCE-ID:20260308T200000Z
STATUS:CANCELLED
END:VEVENT
`) + agendaTestCalendarData(r.URL.Path, "end-edge", `BEGIN:VEVENT
UID:excluded
DTSTART:20260309T070000Z
END:VEVENT
`)
		case "/calendars/home/":
			entries = agendaTestCalendarData(r.URL.Path, "date", `BEGIN:VEVENT
UID:day
DTSTART;VALUE=DATE:20260308
SUMMARY:Travel
END:VEVENT
`) + agendaTestCalendarData(r.URL.Path, "overnight", `BEGIN:VEVENT
UID:overnight
DTSTART;TZID=America/Los_Angeles:20260307T233000
DURATION:P1D
END:VEVENT
`) + agendaTestCalendarData(r.URL.Path, "start-edge", `BEGIN:VEVENT
UID:excluded
DTSTART:20260308T070000Z
DTEND:20260308T080000Z
END:VEVENT
`)
		default:
			t.Fatalf("unexpected agenda REPORT %s", r.URL.Path)
		}
		return agendaTestMultistatus(r, entries)
	})
	events, err := client.Agenda(context.Background(), time.Date(2026, 3, 8, 12, 0, 0, 0, loc), 1)
	if err != nil || len(events) != 4 {
		t.Fatalf("agenda %#v, err %v", events, err)
	}
	want := []AgendaEvent{
		{UID: "overnight", Calendar: "Home", Start: "2026-03-07T23:30:00-08:00", End: "2026-03-08T23:30:00-07:00", Href: CalendarBase + "calendars/home/overnight.ics"},
		{UID: "day", Calendar: "Home", Start: "2026-03-08", End: "2026-03-09", AllDay: true, Summary: "Travel", Href: CalendarBase + "calendars/home/date.ics"},
		{UID: "daily", Calendar: "Work", Start: "2026-03-08T03:00:00-07:00", End: "2026-03-08T03:30:00-07:00", Summary: "Standup, day one", Location: "Room A", Href: CalendarBase + "calendars/work/series.ics"},
		{UID: "daily", Calendar: "Work", Start: "2026-03-08T11:00:00-07:00", End: "2026-03-08T11:00:00-07:00", RecurrenceID: "20260308T180000Z", Href: CalendarBase + "calendars/work/series.ics"},
	}
	for i, event := range events {
		event.start = time.Time{}
		if event != want[i] {
			t.Errorf("event %d = %#v, want %#v", i, event, want[i])
		}
	}
	if got := strings.Join(calls, " "); got != "/calendars/work/ /calendars/home/" {
		t.Fatalf("queried %s", got)
	}
}

func TestAgendaRejectsPartialAndUnsupportedResults(t *testing.T) {
	valid := "BEGIN:VEVENT\nUID:ok\nDTSTART:20260308T160000Z\nEND:VEVENT\n"
	cases := map[string]struct {
		response string
		code     string
	}{
		"resource failure": {
			`<D:response><D:href>/calendars/home/forgotten.ics</D:href><D:status>HTTP/1.1 403 Forbidden</D:status></D:response>`,
			"incomplete_webdav_response",
		},
		"missing calendar data": {
			`<D:response><D:href>/calendars/home/forgotten.ics</D:href><D:propstat><D:prop><C:calendar-data/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`,
			"incomplete_webdav_response",
		},
		"fractional seconds": {
			agendaTestCalendarData("/calendars/home/", "bad", strings.Replace(valid, "160000Z", "160000.5Z", 1)),
			"invalid_agenda_event",
		},
		"unexpanded recurrence": {
			agendaTestCalendarData("/calendars/home/", "bad", strings.Replace(valid, "END:VEVENT", "RRULE:FREQ=DAILY\nEND:VEVENT", 1)),
			"agenda_unexpanded_recurrence",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client := agendaTestClient(t, func(r *http.Request) *http.Response {
				if r.URL.Path == "/calendars/work/" {
					return agendaTestMultistatus(r, agendaTestCalendarData(r.URL.Path, "valid", valid))
				}
				return agendaTestMultistatus(r, tc.response)
			})
			events, err := client.Agenda(context.Background(), time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC), 1)
			if len(events) != 0 || !isExitCode(err, tc.code) {
				t.Fatalf("agenda returned %#v with %v, want %s", events, err, tc.code)
			}
		})
	}
}

func TestAgendaLocalTimeGapAndFold(t *testing.T) {
	for _, tc := range []struct {
		zone, wall, want string
		dayBoundary      bool
	}{
		{"America/Sao_Paulo", "20181104T000000", "2018-11-04T01:00:00-02:00", true},
		{"America/Los_Angeles", "20260308T023000", "2026-03-08T03:30:00-07:00", false},
		{"America/Los_Angeles", "20261101T013000", "2026-11-01T01:30:00-07:00", false},
	} {
		loc, err := time.LoadLocation(tc.zone)
		if err != nil {
			t.Fatal(err)
		}
		wall, err := time.Parse(agendaDateTime, tc.wall)
		if err != nil {
			t.Fatal(err)
		}
		if got := agendaLocalTime(wall, loc, tc.dayBoundary).Format(time.RFC3339); got != tc.want {
			t.Fatalf("%s %s = %s, want %s", tc.zone, tc.wall, got, tc.want)
		}
	}
}

func agendaTestClient(t *testing.T, report func(*http.Request) *http.Response) *Client {
	t.Helper()
	client := New(CalendarBase, config.Config{})
	client.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/.well-known/caldav":
			body = `<D:response><D:href>/.well-known/caldav</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal></D:prop></D:propstat></D:response>`
		case "/principal/":
			body = `<D:response><D:href>/principal/</D:href><D:propstat><D:prop><C:calendar-home-set><D:href>/calendars/</D:href></C:calendar-home-set></D:prop></D:propstat></D:response>`
		case "/calendars/":
			body = `
<D:response><D:href>/calendars/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>
<D:response><D:href>/calendars/work/</D:href><D:propstat><D:prop><D:displayname>Work</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype></D:prop></D:propstat></D:response>
<D:response><D:href>/calendars/tasks/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/><C:calendar/></D:resourcetype><C:supported-calendar-component-set><C:comp name="VTODO"/></C:supported-calendar-component-set></D:prop></D:propstat></D:response>
<D:response><D:href>/calendars/home/</D:href><D:propstat><D:prop><D:displayname>Home</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype><C:supported-calendar-component-set><C:comp name="VEVENT"/></C:supported-calendar-component-set></D:prop></D:propstat></D:response>`
		default:
			return report(r), nil
		}
		if r.Method != "PROPFIND" {
			t.Fatalf("unexpected %s %s", r.Method, r.URL)
		}
		return agendaTestMultistatus(r, body), nil
	})
	return client
}

func agendaTestCalendarData(path, name, data string) string {
	return fmt.Sprintf(`<D:response><D:href>%s%s.ics</D:href><D:propstat><D:prop><C:calendar-data><![CDATA[BEGIN:VCALENDAR
%sEND:VCALENDAR
]]></C:calendar-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, path, name, data)
}

func agendaTestMultistatus(r *http.Request, responses string) *http.Response {
	return deleteResponse(r, 207, `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`+responses+`</D:multistatus>`)
}
