package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/icloud/mail"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestMailWatchJSONLines(t *testing.T) {
	t.Setenv(config.EnvAppleID, "test@example.invalid")
	t.Setenv(config.EnvAppPassword, "unused")
	t.Setenv(config.EnvConfig, t.TempDir()+"/missing")
	for _, terminalError := range []error{nil, output.Remote("mailbox_reset", "mailbox changed", nil)} {
		var stdout bytes.Buffer
		a := app{
			args:   []string{"mail", "messages", "watch", "--folder", "Archive", "--format", "jsonl", "--cursor", "checkpoint", "--raw-headers", "--json"},
			stdout: &stdout,
			stderr: io.Discard,
			watchMessages: func(_ context.Context, cfg config.Config, opts mail.PollOptions, emit func(mail.MessageSummary, string) error) error {
				if cfg.AppleID != "test@example.invalid" || opts.Folder != "Archive" || opts.Cursor != "checkpoint" || !opts.RawHeaders || opts.StartNow {
					t.Fatalf("watch options = %+v", opts)
				}
				for _, id := range []string{"4", "5"} {
					if err := emit(mail.MessageSummary{ID: id, Subject: "Line one\nLine two"}, "cursor-"+id); err != nil {
						return err
					}
				}
				return terminalError
			},
		}
		wantExit, wantLines := output.ExitOK, 2
		if terminalError != nil {
			wantExit, wantLines = output.ExitRemote, 3
		}
		if code := a.run(); code != wantExit {
			t.Fatalf("exit = %d, output = %s", code, &stdout)
		}
		lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
		if len(lines) != wantLines {
			t.Fatalf("expected %d JSON lines, got %s", wantLines, &stdout)
		}
		for i, line := range lines {
			var record struct {
				OK        bool   `json:"ok"`
				Operation string `json:"operation"`
				Data      struct {
					Message mail.MessageSummary `json:"message"`
					Cursor  string              `json:"next_cursor"`
				}
				Error *output.Error
			}
			if err := json.Unmarshal([]byte(line), &record); err != nil || record.Operation != "messages.watch" {
				t.Fatalf("watch line = %s, %v", line, err)
			}
			if i == 2 {
				if record.OK || record.Error == nil || record.Error.Code != "mailbox_reset" {
					t.Fatalf("terminal line = %s", line)
				}
				continue
			}
			id := []string{"4", "5"}[i]
			if !record.OK || record.Data.Message.ID != id || record.Data.Cursor != "cursor-"+id || record.Data.Message.Subject != "Line one\nLine two" {
				t.Fatalf("message line = %s", line)
			}
		}
	}
}

type watchShortWriter struct{ writes int }

func (w *watchShortWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p) / 2, nil
}

func TestMailWatchStopsAfterOutputFailure(t *testing.T) {
	t.Setenv(config.EnvAppleID, "test@example.invalid")
	t.Setenv(config.EnvAppPassword, "unused")
	t.Setenv(config.EnvConfig, t.TempDir()+"/missing")
	for _, failBeforeEmit := range []bool{false, true} {
		stdout := new(watchShortWriter)
		a := app{
			args:   []string{"mail", "messages", "watch"},
			stdout: stdout,
			stderr: io.Discard,
			watchMessages: func(_ context.Context, _ config.Config, _ mail.PollOptions, emit func(mail.MessageSummary, string) error) error {
				if failBeforeEmit {
					return output.Auth("imap_auth_failed", "authentication failed", nil)
				}
				return emit(mail.MessageSummary{ID: "4"}, "cursor-4")
			},
		}
		if code := a.run(); code != output.ExitUnexpected || stdout.writes != 1 {
			t.Fatalf("exit = %d, writes = %d", code, stdout.writes)
		}
	}
}

func TestReadCommandsValidateBeforeCredentials(t *testing.T) {
	t.Setenv(config.EnvAppleID, "")
	t.Setenv(config.EnvAppPassword, "")
	t.Setenv(config.EnvConfig, t.TempDir()+"/missing")
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"mail", "messages", "watch", "--format", "json"}, "invalid_watch_format"},
		{[]string{"mail", "messages", "watch", "extra"}, "unexpected_arguments"},
		{[]string{"calendar", "agenda", "--today", "--json", "--days", "1"}, "ambiguous_agenda_range"},
		{[]string{"calendar", "agenda", "--days", "0"}, "invalid_agenda_days"},
		{[]string{"calendar", "agenda", "--days", "367"}, "invalid_agenda_days"},
		{[]string{"calendar", "agenda", "--time-zone", "Not/A-Time-Zone"}, "invalid_time_zone"},
		{[]string{"calendar", "agenda", "extra"}, "unexpected_arguments"},
	} {
		var stdout bytes.Buffer
		code := Run(tc.args, strings.NewReader(""), &stdout, io.Discard)
		var env output.Envelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || code != output.ExitValidation || env.Error == nil || env.Error.Code != tc.code {
			t.Fatalf("args = %v, exit = %d, output = %s", tc.args, code, &stdout)
		}
		if tc.args[0] == "mail" && bytes.Count(stdout.Bytes(), []byte("\n")) != 1 {
			t.Fatalf("watch failure is not a single JSON line: %s", &stdout)
		}
	}
}

func TestCalendarAgendaUsesRequestedLocalDays(t *testing.T) {
	t.Setenv(config.EnvAppleID, "test@example.invalid")
	t.Setenv(config.EnvAppPassword, "unused")
	t.Setenv(config.EnvConfig, t.TempDir()+"/missing")

	const zone = "Asia/Kolkata"
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	bounds := func(now time.Time) (string, string) {
		y, m, d := now.In(loc).Date()
		start := time.Date(y, m, d, 0, 0, 0, 0, loc)
		return start.Add(-48 * time.Hour).UTC().Format("20060102T150405Z"), start.AddDate(0, 0, 7).Add(48 * time.Hour).UTC().Format("20060102T150405Z")
	}
	before := time.Now()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	requests := 0
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests++
		var prop string
		switch r.URL.Path {
		case "/.well-known/caldav":
			prop = `<D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal>`
		case "/principal/":
			prop = `<C:calendar-home-set><D:href>/calendars/</D:href></C:calendar-home-set>`
		case "/calendars/":
			prop = `<D:displayname>Work</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype><C:supported-calendar-component-set><C:comp name="VEVENT"/></C:supported-calendar-component-set>`
		case "/calendars/work/":
			if r.Method != "REPORT" {
				t.Fatalf("agenda calendar request = %s", r.Method)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatal(err)
			}
			matchRange := func(now time.Time) bool {
				start, end := bounds(now)
				return strings.Contains(string(body), `start="`+start+`" end="`+end+`"`)
			}
			if !matchRange(before) && !matchRange(time.Now()) {
				t.Fatalf("agenda range missing from REPORT: %s", body)
			}
		default:
			t.Fatalf("unexpected agenda request %s", r.URL)
		}
		body := `<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`
		if prop != "" {
			body += `<D:response><D:href>/calendars/work/</D:href><D:propstat><D:prop>` + prop + `</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`
		}
		body += `</D:multistatus>`
		return &http.Response{StatusCode: 207, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	var stdout bytes.Buffer
	code := Run([]string{"calendar", "agenda", "--days", "7", "--time-zone", zone}, strings.NewReader(""), &stdout, io.Discard)
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || code != output.ExitOK || !env.OK || env.Operation != "agenda" || requests != 4 {
		t.Fatalf("agenda exit = %d, requests = %d, output = %s", code, requests, &stdout)
	}
	if events, ok := env.Data.([]any); !ok || len(events) != 0 {
		t.Fatalf("empty agenda data = %#v", env.Data)
	}
}
