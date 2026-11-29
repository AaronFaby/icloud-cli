package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/logging"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestPollDeadlineIsRemote(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	client := &IMAPClient{ctx: ctx}
	_, err := client.PollMessages("user@example.com", PollOptions{Limit: 1})
	var exit *output.ExitError
	if !errors.As(err, &exit) || exit.ExitCode != output.ExitRemote {
		t.Fatalf("deadline error = %#v", err)
	}
	if errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("deadline was reported as cancellation")
	}
}

func TestFetchCommandCount(t *testing.T) {
	header := "Subject: n\r\n\r\n"
	var fetch []string
	search := "* SEARCH"
	for i := 1; i <= 10; i++ {
		search += fmt.Sprintf(" %d", i)
		fetch = append(fetch, fmt.Sprintf("* %d FETCH (UID %d FLAGS () RFC822.SIZE 1 BODY[HEADER] {%d}", i, i, len(header)))
		fetch = append(fetch, header+")")
	}
	fetch = append(fetch, "A0001 OK fetch")
	listLines := append([]string{"A0001 OK selected", search, "A0001 OK search"}, fetch...)
	client, commands := newScriptedIMAPClient(t, listLines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.ListMessages("INBOX", 10); err != nil {
		t.Fatal(err)
	}
	assertCommandCounts(t, commands, 1, 1)

	pollLines := append([]string{"* OK [UIDVALIDITY 4] stable", "* OK [UIDNEXT 11] next", "A0001 OK selected", search, "A0001 OK search"}, fetch...)
	pollLines = append(pollLines, "* OK [UIDVALIDITY 4] stable", "* OK [UIDNEXT 11] next", "A0001 OK selected")
	poller, pollCommands := newScriptedIMAPClient(t, pollLines)
	defer poller.conn.Close()
	_ = poller.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := poller.PollMessages("user@example.com", PollOptions{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	assertCommandCounts(t, pollCommands, 2, 1)
}

func assertCommandCounts(t *testing.T, commands <-chan string, selects, fetches int) {
	t.Helper()
	gotSelect, gotFetch := 0, 0
	for cmd := range commands {
		fields := strings.Fields(cmd)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToUpper(fields[1]) {
		case "SELECT":
			gotSelect++
		case "UID":
			if len(fields) > 2 && strings.EqualFold(fields[2], "FETCH") {
				gotFetch++
			}
		}
	}
	if gotSelect != selects || gotFetch != fetches {
		t.Fatalf("SELECT=%d FETCH=%d, want SELECT=%d FETCH=%d", gotSelect, gotFetch, selects, fetches)
	}
}

func TestTaggedCompletionDoesNotReadLiteral(t *testing.T) {
	client, _ := newScriptedIMAPClient(t, []string{"A0001 OK completed {12ms}", "A0001 OK done {10}", "A0001 OK next"})
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 3; i++ {
		if _, err := client.command("NOOP"); err != nil {
			t.Fatalf("command %d: %v", i+1, err)
		}
	}
}

func TestFetchContinuationKeepsOKToken(t *testing.T) {
	raw := "Subject: keep\r\n\r\n"
	msg := parseFetch("INBOX", "5", imapResponse{
		Lines: []string{
			`* 1 FETCH (UID 5 BODY[HEADER] {` + fmt.Sprint(len(raw)) + `}`,
			`X-Status OK FLAGS (\Seen))`,
			`A0001 OK`,
		},
		Literals: []string{raw},
	}, FetchOptions{})
	if msg.Subject != "keep" || len(msg.Flags) != 1 || msg.Flags[0] != `\Seen` {
		t.Fatalf("message = %#v", msg)
	}
}

func TestHTMLFetchDoesNotCopyRawBody(t *testing.T) {
	raw := "Subject: hi\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<html>hello</html>"
	late := "late"
	lines := []string{
		"A0001 OK selected",
		fmt.Sprintf("* 1 FETCH (UID 9 BODY[] {%d}", len(raw)),
		raw + fmt.Sprintf(" BODY[2] {%d}", len(late)),
		late + ")",
		"A0001 OK fetch",
	}
	client, _ := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	msg, err := client.FetchMessageWithOptions("INBOX", "9", FetchOptions{IncludeRaw: true, BodyMode: "html"})
	if err != nil {
		t.Fatal(err)
	}
	if msg.Raw != raw || !strings.Contains(msg.HTML, "hello") || strings.Contains(msg.Body, "Subject:") || strings.Contains(msg.Body, "late") {
		t.Fatalf("raw=%q body=%q html=%q", msg.Raw, msg.Body, msg.HTML)
	}
}

func TestFoldedReferencesStayWithinLineLimit(t *testing.T) {
	ids := make([]string, 60)
	for i := range ids {
		ids[i] = fmt.Sprintf("<msg-%02d@example.com>", i)
	}
	rawSource := "Subject: Hi\r\nFrom: sender@example.com\r\nMessage-ID: " + ids[0] + "\r\nReferences: " + strings.Join(ids, " ") + "\r\n\r\nbody\r\n"
	source := Message{MessageSummary: MessageSummary{From: "sender@example.com", Subject: "Hi", MessageID: ids[0], References: strings.Join(ids, " ")}, Raw: rawSource}
	prepared, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseReply, ResponseInput{To: []string{"sender@example.com"}, Text: "thanks"}, "send")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := buildMessage(prepared.Request)
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	for _, line := range strings.Split(header, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("header line is %d octets", len(line))
		}
	}
	if !strings.Contains(header, ids[len(ids)-1]) {
		t.Fatal("folded references dropped a message id")
	}
}

func TestOutgoingAttachmentRejectsEmptyAndParent(t *testing.T) {
	for _, a := range []SendAttachment{{}, {Filename: "..", ContentBase64: "YQ=="}, {Filename: "foo/..", ContentBase64: "YQ=="}} {
		if _, _, err := resolveAttachments([]SendAttachment{a}); err == nil {
			t.Fatalf("accepted %+v", a)
		}
	}
}

func TestFolderNamesAreRedactedInLogs(t *testing.T) {
	var buf bytes.Buffer
	logging.Configure(logging.Config{Destination: logging.DestinationStderr, Level: "info", SizeMB: 1, History: 1}, &buf)
	t.Cleanup(func() {
		logging.Configure(logging.Config{Destination: logging.DestinationOff, Level: "warn", SizeMB: 1, History: 1}, &bytes.Buffer{})
	})
	client, _ := newScriptedIMAPClient(t, []string{"A0001 OK selected", "* SEARCH", "A0001 OK search"})
	defer client.conn.Close()
	if _, err := client.Search("private-folder-marker", "ALL"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "private-folder-marker") {
		t.Fatalf("log leaked folder: %s", buf.String())
	}
}
