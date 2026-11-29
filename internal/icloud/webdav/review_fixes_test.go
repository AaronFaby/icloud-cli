package webdav

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestDerivedUIDCannotEscapeCollection(t *testing.T) {
	for _, tc := range []struct {
		name, component, ext, uid string
		create                    func(c *Client, uid string) error
	}{
		{"event", "VEVENT", ".ics", "/other/victim", func(c *Client, data string) error {
			_, err := c.CreateEvent(context.Background(), "https://caldav.icloud.com/123/calendars/work/", "", data)
			return err
		}},
		{"contact", "VCARD", ".vcf", "https://contacts.icloud.com/other/victim", func(c *Client, data string) error {
			_, err := c.CreateContact(context.Background(), "https://contacts.icloud.com/123/books/card/", "", data)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requested []string
			client := &Client{
				BaseURL: "https://caldav.icloud.com/",
				Config:  config.Config{AppleID: "dummy", AppPassword: "secret"},
				HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					requested = append(requested, r.URL.String())
					return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
				})},
			}
			if tc.name == "contact" {
				client.BaseURL = "https://contacts.icloud.com/"
			}
			data := "BEGIN:" + tc.component + "\r\nUID:" + tc.uid + "\r\nEND:" + tc.component + "\r\n"
			if tc.component == "VEVENT" {
				data = "BEGIN:VCALENDAR\r\n" + data + "END:VCALENDAR\r\n"
			}
			if err := tc.create(client, data); err == nil {
				t.Fatal("derived UID escaped the collection")
			}
			for _, got := range requested {
				if strings.Contains(got, "/other/victim") {
					t.Fatalf("request escaped collection: %s", got)
				}
			}
		})
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSequentialStartPatchOnTZIDEvent(t *testing.T) {
	data := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:stable\r\nDTSTART;TZID=America/Los_Angeles:20260907T100000\r\nDTEND;TZID=America/Los_Angeles:20260907T110000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	first, err := patchContent(data, "VEVENT", patchJSON(`{"start":"2026-09-07T10:00"}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := patchContent(first, "VEVENT", patchJSON(`{"start":"2026-09-07T17:30:00Z"}`))
	if err != nil || !strings.Contains(second, "DTSTART:20260907T173000Z") || !strings.Contains(second, "DTEND;TZID=America/Los_Angeles:20260907T110000") {
		t.Fatalf("%s %v", second, err)
	}
}

func TestMalformedContactSearchIsRemote(t *testing.T) {
	client := &Client{
		BaseURL: ContactsBase,
		Config:  config.Config{AppleID: "dummy", AppPassword: "secret"},
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			body := `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><D:response><D:href>/book/a.vcf</D:href><D:propstat><D:prop><C:address-data>not-a-vcard</C:address-data></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`
			return deleteResponse(r, http.StatusMultiStatus, body), nil
		})},
	}
	_, err := client.SearchContacts(context.Background(), "https://contacts.icloud.com/123/books/card/", ContactSearch{Query: "Ada"})
	var exit *output.ExitError
	if !errors.As(err, &exit) || exit.ExitCode != output.ExitRemote || exit.Err.Code == "invalid_patch" || exit.Err.Code == "unexpected_error" {
		t.Fatalf("search error = %#v", err)
	}
}

func TestPatchRejectsLossyMixedAndFoldedTimes(t *testing.T) {
	timed := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:stable\r\nDTSTART:20260907T170000Z\r\nDTEND:20260907T180000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := patchContent(timed, "VEVENT", patchJSON(`{"end":"2026-09-07T18:00:00.5Z"}`)); err == nil {
		t.Fatal("accepted fractional seconds")
	}
	if _, err := patchContent(timed, "VEVENT", patchJSON(`{"end":"9999-12-31T23:00:00-02:00"}`)); err == nil {
		t.Fatal("accepted a UTC year outside 1..9999")
	}
	mixed := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:stable\r\nDTSTART:20260907T170000Z\r\nDTEND;VALUE=DATE:20260908\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := patchContent(mixed, "VEVENT", patchJSON(`{"start":"2026-09-07T18:00:00Z"}`)); err == nil {
		t.Fatal("accepted mixed VALUE=DATE and timed endpoints")
	}
	fold := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:fold\r\nDTSTART:20261101T070000Z\r\nDTEND;TZID=America/Los_Angeles:20261101T013000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	if _, err := patchContent(fold, "VEVENT", patchJSON(`{"start":"2026-11-01T10:00:00Z"}`)); err == nil {
		t.Fatal("accepted a start after every instant of an ambiguous end")
	}
	updated, err := patchContent(fold, "VEVENT", patchJSON(`{"start":"2026-11-01T08:00:00Z"}`))
	if err != nil || !strings.Contains(updated, "DTSTART:20261101T080000Z") || !strings.Contains(updated, "DTEND;TZID=America/Los_Angeles:20261101T013000") {
		t.Fatalf("earlier start = %s %v", updated, err)
	}
}

func TestComponentUIDIgnoresDetachedInstance(t *testing.T) {
	both := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:master\r\nDTSTART:20260907T170000Z\r\nEND:VEVENT\r\nBEGIN:VEVENT\r\nUID:other\r\nRECURRENCE-ID:20260908T170000Z\r\nDTSTART:20260908T170000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	uid, err := ComponentUID(both, "VEVENT")
	if err != nil || uid != "master" {
		t.Fatalf("uid=%q err=%v", uid, err)
	}
	only := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:other\r\nRECURRENCE-ID:20260908T170000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	_, err = ComponentUID(only, "VEVENT")
	var exit *output.ExitError
	if !errors.As(err, &exit) || exit.Err.Code != "missing_resource_uid" {
		t.Fatalf("detached-only error = %#v", err)
	}
}

func TestComponentUIDRejectsDuplicateUID(t *testing.T) {
	for _, data := range []string{
		"BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:first\r\nUID:second\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
		"BEGIN:VCARD\r\nUID:first\r\nUID:second\r\nEND:VCARD\r\n",
	} {
		component := "VEVENT"
		if strings.Contains(data, "VCARD") {
			component = "VCARD"
		}
		_, err := ComponentUID(data, component)
		var exit *output.ExitError
		if !errors.As(err, &exit) || exit.Err.Code != "ambiguous_resource_uid" {
			t.Fatalf("%s error = %#v", component, err)
		}
	}
}

func TestDAVParseAndTransportKeepOperationCodes(t *testing.T) {
	client := New(CalendarBase, config.Config{AppleID: "user", AppPassword: "secret"})
	step := 0
	client.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		step++
		body := `<multistatus xmlns="DAV:"><response><href>/discovery/</href><propstat><prop><current-user-principal><href>/principal/</href></current-user-principal></prop></propstat></response></multistatus>`
		if step == 2 {
			body = `<multistatus xmlns="DAV:"><response><href>/principal/</href><propstat><prop><calendar-home-set><href>/calendars/</href></calendar-home-set></prop></propstat></response></multistatus>`
		}
		if step >= 3 {
			body = "not-xml"
		}
		return &http.Response{StatusCode: 207, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	_, err := client.ListCalendars(context.Background())
	var exit *output.ExitError
	if !errors.As(err, &exit) || exit.Err.Code != "caldav_list_failed" {
		t.Fatalf("list error = %#v", err)
	}

	searcher := New(ContactsBase, config.Config{AppleID: "user", AppPassword: "secret"})
	searcher.HTTP.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})
	_, err = searcher.SearchContacts(context.Background(), "https://contacts.icloud.com/123/books/card/", ContactSearch{Query: "Ada"})
	if !errors.As(err, &exit) || exit.Err.Code != "carddav_search_failed" {
		t.Fatalf("search transport error = %#v", err)
	}
}
