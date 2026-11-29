package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	netmail "net/mail"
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
	if msg.Raw != raw || msg.Body != "" || !strings.Contains(msg.HTML, "hello") {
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

func TestPollPageBudgetStopsBeforeNextChunk(t *testing.T) {
	previous := maxPollPageBytes
	maxPollPageBytes = 1
	t.Cleanup(func() { maxPollPageBytes = previous })
	search := "* SEARCH"
	for i := 1; i <= 101; i++ {
		search += fmt.Sprintf(" %d", i)
	}
	header := "Subject: hi\r\n\r\n"
	lines := []string{
		"* OK [UIDVALIDITY 4] stable",
		"* OK [UIDNEXT 102] next",
		"A0001 OK selected",
		search,
		"A0001 OK search",
		fmt.Sprintf("* 1 FETCH (UID 1 FLAGS () RFC822.SIZE 1 BODY[HEADER] {%d}", len(header)),
		header + ")",
		"A0001 OK fetch",
	}
	client, commands := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, err := client.PollMessages("user@example.com", PollOptions{Limit: 101})
	var exit *output.ExitError
	if !errors.As(err, &exit) || exit.Err.Code != "poll_page_limit" {
		t.Fatalf("poll error = %#v", err)
	}
	_ = client.conn.Close()
	fetches := 0
	for cmd := range commands {
		fields := strings.Fields(cmd)
		if len(fields) > 2 && strings.EqualFold(fields[1], "UID") && strings.EqualFold(fields[2], "FETCH") {
			fetches++
		}
	}
	if fetches != 1 {
		t.Fatalf("UID FETCH commands = %d", fetches)
	}
}

func TestSplitFetchKeepsFlagsAndFullBody(t *testing.T) {
	raw := "Subject: full\r\n\r\nbody"
	header := "Subject: header-only\r\n\r\n"
	lines := []string{
		"A0001 OK selected",
		fmt.Sprintf("* 1 FETCH (UID 5 FLAGS (\\Seen) BODY[] {%d}", len(raw)),
		raw + ")",
		fmt.Sprintf("* 1 FETCH (UID 5 BODY[HEADER] {%d}", len(header)),
		header + ")",
		"A0001 OK fetch",
	}
	client, _ := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	msg, err := client.FetchMessageWithOptions("INBOX", "5", FetchOptions{IncludeRaw: true})
	if err != nil {
		t.Fatal(err)
	}
	if msg.Raw != raw || len(msg.Flags) != 1 || msg.Flags[0] != `\Seen` {
		t.Fatalf("raw=%q flags=%#v", msg.Raw, msg.Flags)
	}
}

func TestFetchContinuationKeepsTaggedOKFlags(t *testing.T) {
	raw := "Subject: keep\r\n\r\n"
	msg := parseFetch("INBOX", "5", imapResponse{
		Lines: []string{
			`* 1 FETCH (UID 5 BODY[HEADER] {` + fmt.Sprint(len(raw)) + `}`,
			`A999 OK FLAGS (\Seen))`,
			`A0001 OK`,
		},
		Literals: []string{raw},
	}, FetchOptions{})
	if msg.Subject != "keep" || len(msg.Flags) != 1 || msg.Flags[0] != `\Seen` {
		t.Fatalf("message = %#v", msg)
	}
}

func TestDeleteFailureIsNotOK(t *testing.T) {
	client, _ := newScriptedIMAPClient(t, []string{
		`* LIST (\Trash) "/" Trash`,
		"A0001 OK list",
		"A0001 OK selected",
		"A0001 NO move",
		"A0001 NO copy",
	})
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	result, err := client.Delete("INBOX", "1", "Trash", false, false)
	if err == nil || result.OK {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestRepeatedDeleteListsTrashOnce(t *testing.T) {
	client, commands := newScriptedIMAPClient(t, []string{
		`* LIST (\Trash) "/" Trash`,
		"A0001 OK list",
		"A0001 OK selected",
		"A0001 OK move",
		"A0001 OK move",
	})
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Delete("INBOX", "1", "", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Delete("INBOX", "2", "", false, false); err != nil {
		t.Fatal(err)
	}
	_ = client.conn.Close()
	lists := 0
	for cmd := range commands {
		if strings.Contains(strings.ToUpper(cmd), " LIST ") {
			lists++
		}
	}
	if lists != 1 {
		t.Fatalf("LIST commands = %d", lists)
	}
}

func TestLiteralFailureClearsSelectedMailbox(t *testing.T) {
	client, commands := newScriptedIMAPClient(t, []string{
		"A0001 OK selected",
		"* SEARCH 1",
		"A0001 OK search",
		"A0001 NO rejected",
		"A0001 OK selected",
		"* SEARCH 2",
		"A0001 OK search",
	})
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := client.Search("INBOX", "ALL"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.commandLiteral("APPEND INBOX {%d}", []byte("x"), 1); err == nil {
		t.Fatal("rejected literal succeeded")
	}
	if _, err := client.Search("INBOX", "ALL"); err != nil {
		t.Fatal(err)
	}
	_ = client.conn.Close()
	selects := 0
	for cmd := range commands {
		fields := strings.Fields(cmd)
		if len(fields) > 1 && strings.EqualFold(fields[1], "SELECT") {
			selects++
		}
	}
	if selects != 2 {
		t.Fatalf("SELECT commands = %d", selects)
	}
}

func TestRenameClearsSelectedMailbox(t *testing.T) {
	client, commands := newScriptedIMAPClient(t, []string{
		"A0001 OK renamed",
		"A0001 OK selected",
		"* SEARCH",
		"A0001 OK search",
	})
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	client.selected = "INBOX"
	if err := client.RenameFolder("INBOX", "Archive"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Search("INBOX", "ALL"); err != nil {
		t.Fatal(err)
	}
	_ = client.conn.Close()
	var got []string
	for cmd := range commands {
		got = append(got, cmd)
	}
	if len(got) < 2 || !strings.Contains(got[0], "RENAME") || !strings.Contains(strings.ToUpper(got[1]), "SELECT") {
		t.Fatalf("commands = %#v", got)
	}
}

func TestFoldedHeadersRoundTrip(t *testing.T) {
	subject := "Hi, " + strings.TrimRight(strings.Repeat("word ", 220), " ")
	raw, err := buildMessage(SendRequest{
		From:    "sender@example.com",
		To:      []string{`"Alice  Bob" <alice@example.com>`, "bob@example.com"},
		Subject: subject,
		Headers: map[string]string{"X-Note": "a  b"},
		Text:    "body",
	})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := netmail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Subject") != subject || msg.Header.Get("X-Note") != "a  b" {
		t.Fatalf("subject=%q note=%q", msg.Header.Get("Subject"), msg.Header.Get("X-Note"))
	}
	addrs, err := msg.Header.AddressList("To")
	if err != nil || len(addrs) != 2 || addrs[0].Name != "Alice  Bob" {
		t.Fatalf("to=%v err=%v", addrs, err)
	}
	header, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	for _, line := range strings.Split(header, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("header line is %d octets", len(line))
		}
	}
}

func TestSplitFetchBodyAfterFlags(t *testing.T) {
	raw := "Subject: full\r\n\r\nbody"
	lines := []string{
		"A0001 OK selected",
		`* 1 FETCH (UID 5 FLAGS (\Seen))`,
		fmt.Sprintf("* 1 FETCH (UID 5 BODY[] {%d}", len(raw)),
		raw + ")",
		"A0001 OK fetch",
	}
	client, _ := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	msg, err := client.FetchMessageWithOptions("INBOX", "5", FetchOptions{IncludeRaw: true})
	if err != nil || msg.Raw != raw || len(msg.Flags) != 1 || msg.Flags[0] != `\Seen` {
		t.Fatalf("raw=%q flags=%#v err=%v", msg.Raw, msg.Flags, err)
	}
}

func TestSplitFetchFullBodyAfterHeader(t *testing.T) {
	header := "Subject: header-only\r\n\r\n"
	raw := "Subject: full\r\n\r\nbody"
	lines := []string{
		"A0001 OK selected",
		fmt.Sprintf("* 1 FETCH (UID 5 BODY[HEADER] {%d}", len(header)),
		header + ")",
		fmt.Sprintf("* 1 FETCH (UID 5 FLAGS (\\Seen) BODY[] {%d}", len(raw)),
		raw + ")",
		"A0001 OK fetch",
	}
	client, _ := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	msg, err := client.FetchMessageWithOptions("INBOX", "5", FetchOptions{IncludeRaw: true})
	if err != nil || msg.Raw != raw || len(msg.Flags) != 1 || msg.Flags[0] != `\Seen` {
		t.Fatalf("raw=%q flags=%#v err=%v", msg.Raw, msg.Flags, err)
	}
}

func TestPollBudgetIgnoresUnsolicitedFetch(t *testing.T) {
	previous := maxPollPageBytes
	maxPollPageBytes = 64
	t.Cleanup(func() { maxPollPageBytes = previous })
	header := "Subject: hi\r\n\r\n"
	extra := strings.Repeat("x", 200)
	lines := []string{
		"* OK [UIDVALIDITY 4] stable",
		"* OK [UIDNEXT 3] next",
		"A0001 OK selected",
		"* SEARCH 1",
		"A0001 OK search",
		fmt.Sprintf("* 9 FETCH (UID 9 FLAGS () RFC822.SIZE 200 BODY[HEADER] {%d}", len(extra)),
		extra + ")",
		fmt.Sprintf("* 1 FETCH (UID 1 FLAGS () RFC822.SIZE 1 BODY[HEADER] {%d}", len(header)),
		header + ")",
		"A0001 OK fetch",
		"* OK [UIDVALIDITY 4] stable",
		"* OK [UIDNEXT 3] next",
		"A0001 OK selected",
	}
	client, _ := newScriptedIMAPClient(t, lines)
	defer client.conn.Close()
	_ = client.conn.SetDeadline(time.Now().Add(2 * time.Second))
	result, err := client.PollMessages("user@example.com", PollOptions{Limit: 10})
	if err != nil || len(result.Messages) != 1 || result.Messages[0].ID != "1" {
		t.Fatalf("result=%#v err=%v", result, err)
	}
}

func TestFoldedAddressEscapesAndUnstructuredQuotes(t *testing.T) {
	tos := []string{`"Alice \" Bob" <alice@example.com>`}
	for i := 0; i < 50; i++ {
		tos = append(tos, fmt.Sprintf("person%02d@example.com", i))
	}
	subject := `10" ` + strings.TrimRight(strings.Repeat("monitor ", 200), " ")
	raw, err := buildMessage(SendRequest{From: "sender@example.com", To: tos, Subject: subject, Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := netmail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("Subject") != subject {
		t.Fatalf("subject=%q", msg.Header.Get("Subject"))
	}
	addrs, err := msg.Header.AddressList("To")
	if err != nil || len(addrs) != len(tos) || addrs[0].Name != `Alice " Bob` {
		t.Fatalf("to=%v err=%v", addrs, err)
	}
	assertHeaderLines(t, raw)
}

func TestFoldedHeaderKeepsBoundarySpaces(t *testing.T) {
	subject := strings.Repeat("a", 988) + "  " + strings.Repeat("b", 997)
	raw, err := buildMessage(SendRequest{From: "sender@example.com", To: []string{"bob@example.com"}, Subject: subject, Text: "body"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := netmail.ReadMessage(strings.NewReader(string(raw))); err != nil {
		t.Fatal(err)
	}
	if got := unfoldedHeader(string(raw), "Subject"); got != subject {
		t.Fatalf("unfolded subject = %q", got)
	}
	assertHeaderLines(t, raw)
}

func unfoldedHeader(raw, name string) string {
	header, _, _ := strings.Cut(raw, "\r\n\r\n")
	var value string
	reading := false
	for _, line := range strings.Split(header, "\r\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			if reading {
				value += line
			}
			continue
		}
		reading = len(line) > len(name) && strings.EqualFold(line[:len(name)+1], name+":")
		if reading {
			value = strings.TrimPrefix(line[len(name)+1:], " ")
		}
	}
	return value
}

func assertHeaderLines(t *testing.T, raw []byte) {
	t.Helper()
	header, _, _ := strings.Cut(string(raw), "\r\n\r\n")
	for _, line := range strings.Split(header, "\r\n") {
		if len(line) > 998 {
			t.Fatalf("header line is %d octets", len(line))
		}
		if line != "" && strings.Trim(line, " \t") == "" {
			t.Fatalf("whitespace-only header line %q", line)
		}
	}
}
