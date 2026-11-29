package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/icloud"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "icloud-cli-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", dir)
	os.Setenv("XDG_CACHE_HOME", dir)
	os.Setenv("ICLOUD_CLI_LOG", "off")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func TestErrorCodeUnwrapsExitError(t *testing.T) {
	wrapped := &url.Error{Op: "Get", URL: "https://caldav.icloud.com/calendar/", Err: output.Remote("webdav_transport_failed", "iCloud WebDAV request failed", nil)}
	if got := errorCode(wrapped); got != "webdav_transport_failed" {
		t.Fatalf("error code = %s", got)
	}
}

func TestHelpUsageNamesEverySupportedOperation(t *testing.T) {
	t.Setenv("ICLOUD_APPLE_ID", "")
	t.Setenv("ICLOUD_APP_PASSWORD", "")
	for _, service := range icloud.Capabilities() {
		for _, op := range service.Operations {
			args := []string{service.Service}
			args = append(args, strings.Split(op, ":")...)
			want := "icloud " + strings.Join(args, " ") + " [flags]"
			var stdout bytes.Buffer
			code := Run(append(args, "--help"), strings.NewReader(""), &stdout, &bytes.Buffer{})
			if code != output.ExitOK || !strings.Contains(stdout.String(), `"usage": "`+want+`"`) {
				t.Fatalf("%s usage code=%d output=%s", want, code, stdout.String())
			}
		}
	}
}

func TestMailMutationsValidateBeforeNetwork(t *testing.T) {
	t.Setenv("ICLOUD_APPLE_ID", "")
	t.Setenv("ICLOUD_APP_PASSWORD", "")
	t.Setenv("ICLOUD_CONFIG", t.TempDir()+"/missing.json")
	cases := []struct {
		args []string
		code int
		err  string
	}{
		{[]string{"mail", "messages", "delete", "--id", "123", "--dry-run"}, output.ExitOK, ""},
		{[]string{"mail", "messages", "move", "--id", "bad", "--to-folder", "Archive", "--dry-run"}, output.ExitValidation, "invalid_message_id"},
		{[]string{"mail", "messages", "move", "--id", "123", "--dry-run"}, output.ExitValidation, "missing_destination_folder"},
		{[]string{"mail", "messages", "list", "--limit", "0"}, output.ExitValidation, "invalid_limit"},
		{[]string{"mail", "messages", "list", "--limit", "-1"}, output.ExitValidation, "invalid_limit"},
		{[]string{"mail", "batch", "delete", "--input-json", `{"dryrun":true,"ids":["1"]}`}, output.ExitValidation, "invalid_input_json"},
		{[]string{"mail", "batch", "delete", "--input-json", `{"dry_run":true,"ids":["1","2"]}`}, output.ExitOK, ""},
	}
	for _, tc := range cases {
		var stdout bytes.Buffer
		code := Run(tc.args, strings.NewReader(""), &stdout, &bytes.Buffer{})
		if code != tc.code || (tc.err != "" && !strings.Contains(stdout.String(), `"code": "`+tc.err+`"`)) {
			t.Fatalf("args=%v code=%d output=%s", tc.args, code, stdout.String())
		}
		if tc.code == output.ExitOK && !strings.Contains(stdout.String(), "dry_run:move_to_trash") {
			t.Fatalf("dry-run warning missing: %s", stdout.String())
		}
	}
}

func TestJSONInputRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "input.fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		var stdout bytes.Buffer
		done <- Run([]string{"mail", "batch", "delete", "--input-json", "@" + path}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	}()
	select {
	case code := <-done:
		if code != output.ExitValidation {
			t.Fatalf("fifo input code=%d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reading a FIFO JSON input blocked")
	}
}

func TestStructuredUpdateIgnoresAlarmUID(t *testing.T) {
	t.Setenv("ICLOUD_APPLE_ID", "test@example.invalid")
	t.Setenv("ICLOUD_APP_PASSWORD", "dummy")
	t.Setenv("ICLOUD_CONFIG", t.TempDir()+"/missing.json")
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var put string
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.Method {
		case http.MethodGet:
			body = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:master-event\r\nSUMMARY:Old\r\nDTSTART:20260907T170000Z\r\nDTEND:20260907T180000Z\r\nBEGIN:VALARM\r\nUID:alarm-uid\r\nACTION:DISPLAY\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		case http.MethodPut:
			b, _ := io.ReadAll(r.Body)
			put = string(b)
		default:
			t.Fatalf("unexpected %s", r.Method)
		}
		header := http.Header{}
		header.Set("ETag", `"v1"`)
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	var stdout bytes.Buffer
	code := Run([]string{"calendar", "events", "update", "--calendar", "https://caldav.icloud.com/calendars/work/", "--id", "event.ics", "--input-json", `{"summary":"New","start":"2026-09-07T17:00:00Z","end":"2026-09-07T18:00:00Z"}`}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	if code != output.ExitOK || !strings.Contains(put, "UID:master-event") || strings.Contains(put, "UID:alarm-uid\r\nSUMMARY") {
		t.Fatalf("code=%d put=%s output=%s", code, put, stdout.String())
	}
}

func TestDAVDeadlineIsRemote(t *testing.T) {
	t.Setenv("ICLOUD_APPLE_ID", "test@example.invalid")
	t.Setenv("ICLOUD_APP_PASSWORD", "dummy")
	t.Setenv("ICLOUD_CONFIG", t.TempDir()+"/missing.json")
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: r.Method, URL: r.URL.String(), Err: context.DeadlineExceeded}
	})
	for _, args := range [][]string{
		{"calendar", "events", "delete", "--calendar", "https://caldav.icloud.com/calendars/work/", "--id", "event.ics"},
		{"contacts", "contacts", "search", "--book", "https://contacts.icloud.com/book/", "--query", "Ada"},
		{"calendar", "events", "create", "--calendar", "https://caldav.icloud.com/calendars/work/", "--input-json", `{"summary":"Title","start":"2026-09-07T17:00:00Z","end":"2026-09-07T18:00:00Z"}`},
	} {
		var stdout bytes.Buffer
		code := Run(args, strings.NewReader(""), &stdout, &bytes.Buffer{})
		var env output.Envelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if code != output.ExitRemote || env.Error == nil || env.Error.Code == "unexpected_error" || env.Error.Code == "invalid_patch" {
			t.Fatalf("args=%v code=%d output=%s", args, code, stdout.String())
		}
	}
}
