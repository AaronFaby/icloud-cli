package mail

import (
	"strings"
	"testing"

	"github.com/aaronfaby/icloud-cli/internal/config"
)

func TestPrepareReplyUsesReplyToAndThreading(t *testing.T) {
	source := Message{MessageSummary: MessageSummary{
		ID:         "123",
		Folder:     "INBOX",
		Subject:    "Hello",
		From:       "Sender <sender@example.com>",
		ReplyTo:    []string{"Replies <reply@example.com>"},
		To:         []string{"me@example.com"},
		Date:       "Sun, 14 Jun 2026 10:00:00 -0700",
		MessageID:  "<source@example.com>",
		References: "<root@example.com>",
	}, Body: "original body"}
	prepared, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseReply, ResponseInput{Text: "Thanks", BCC: []string{"private@example.com"}}, "send")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Subject != "Re: Hello" {
		t.Fatalf("subject = %q", prepared.Subject)
	}
	if len(prepared.To) != 1 || prepared.To[0] != `"Replies" <reply@example.com>` {
		t.Fatalf("to = %#v", prepared.To)
	}
	if prepared.Headers["In-Reply-To"] != "<source@example.com>" {
		t.Fatalf("in-reply-to = %q", prepared.Headers["In-Reply-To"])
	}
	if prepared.Headers["References"] != "<root@example.com> <source@example.com>" {
		t.Fatalf("references = %q", prepared.Headers["References"])
	}
	if strings.Contains(string(prepared.message), "private@example.com") {
		t.Fatal("SMTP reply exposed a Bcc recipient")
	}
	body := preparedText(t, prepared)
	if !strings.Contains(body, "On Sun, 14 Jun 2026 10:00:00 -0700, Sender <sender@example.com> wrote:") {
		t.Fatalf("reply text missing attribution: %q", body)
	}
	if !strings.Contains(body, "> original body") {
		t.Fatalf("reply text missing quote: %q", body)
	}
}

func TestPrepareReplyAllDeduplicatesAndExcludesSender(t *testing.T) {
	source := Message{MessageSummary: MessageSummary{
		ID:      "123",
		Folder:  "INBOX",
		Subject: "Re: Hello",
		From:    "Sender <sender@example.com>",
		To:      []string{"Me <me@example.com>", "Other <other@example.com>", "Sender <sender@example.com>"},
		CC:      []string{"Other <other@example.com>", "CC <cc@example.com>"},
	}}
	prepared, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseReplyAll, ResponseInput{Text: "Thanks", CC: []string{"Extra <extra@example.com>"}}, "send")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Subject != "Re: Hello" {
		t.Fatalf("subject = %q", prepared.Subject)
	}
	wantTo := strings.Join([]string{`"Sender" <sender@example.com>`, `"Other" <other@example.com>`}, "\n")
	if strings.Join(prepared.To, "\n") != wantTo {
		t.Fatalf("to = %#v", prepared.To)
	}
	wantCC := strings.Join([]string{`"CC" <cc@example.com>`, `"Extra" <extra@example.com>`}, "\n")
	if strings.Join(prepared.CC, "\n") != wantCC {
		t.Fatalf("cc = %#v", prepared.CC)
	}
}

func TestPrepareForwardUsesFwdSubjectAndNoReplyThreading(t *testing.T) {
	source := Message{MessageSummary: MessageSummary{
		ID:        "123",
		Folder:    "INBOX",
		Subject:   "Fwd: Hello",
		From:      "Sender <sender@example.com>",
		To:        []string{"me@example.com"},
		Date:      "Sun, 14 Jun 2026 10:00:00 -0700",
		MessageID: "<source@example.com>",
	}, Body: "original body"}
	prepared, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseForward, ResponseInput{To: []string{"me@example.com"}, CC: []string{"me@example.com", "copy@example.com"}, Text: "FYI"}, "send")
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Subject != "Fwd: Hello" {
		t.Fatalf("subject = %q", prepared.Subject)
	}
	if prepared.Headers["In-Reply-To"] != "" || prepared.Headers["References"] != "" {
		t.Fatalf("forward used reply threading headers: %#v", prepared.Headers)
	}
	if prepared.Headers["Message-ID"] == "" {
		t.Fatalf("missing message-id: %#v", prepared.Headers)
	}
	if got, want := strings.Join(prepared.To, ","), "me@example.com"; got != want {
		t.Fatalf("to = %q, want %q", got, want)
	}
	if got, want := strings.Join(prepared.CC, ","), "copy@example.com"; got != want {
		t.Fatalf("cc = %q, want %q", got, want)
	}
	body := preparedText(t, prepared)
	if !strings.Contains(body, "---------- Forwarded message ---------") || !strings.Contains(body, "> original body") {
		t.Fatalf("forward body = %q", body)
	}
}

func preparedText(t *testing.T, prepared PreparedResponse) string {
	t.Helper()
	content, err := parseMessageContent(string(prepared.message))
	if err != nil {
		t.Fatal(err)
	}
	return content.Text
}

func TestPrepareResponseValidation(t *testing.T) {
	source := Message{MessageSummary: MessageSummary{ID: "123", Folder: "INBOX", From: "sender@example.com"}}
	if _, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseReply, ResponseInput{}, "send"); err == nil {
		t.Fatal("expected missing text error")
	}
	if _, err := PrepareResponse(config.Config{AppleID: "me@example.com"}, source, ResponseForward, ResponseInput{Text: "FYI"}, "send"); err == nil {
		t.Fatal("expected missing forward recipient error")
	}
}

func TestExtractReadableTextDecodesTransferEncodingsAndMultipart(t *testing.T) {
	qp := Message{Raw: "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nhello=20world\r\n"}
	if got, err := extractReadableText(qp); err != nil || !strings.Contains(got, "hello world") {
		t.Fatalf("quoted-printable text = %q", got)
	}
	b64 := Message{Raw: "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\naGVsbG8gd29ybGQ=\r\n"}
	if got, err := extractReadableText(b64); err != nil || !strings.Contains(got, "hello world") {
		t.Fatalf("base64 text = %q", got)
	}
	multipart := Message{Raw: "Content-Type: multipart/alternative; boundary=abc\r\n\r\n--abc\r\nContent-Type: text/html\r\n\r\n<p>html</p>\r\n--abc\r\nContent-Type: text/plain\r\n\r\nplain body\r\n--abc--\r\n"}
	if got, err := extractReadableText(multipart); err != nil || !strings.Contains(got, "plain body") {
		t.Fatalf("multipart text = %q", got)
	}
}

func TestParseMessageContentExtractsTextHTMLAndAttachments(t *testing.T) {
	raw := strings.Join([]string{
		"Content-Type: multipart/mixed; boundary=mix",
		"",
		"--mix",
		"Content-Type: multipart/alternative; boundary=alt",
		"",
		"--alt",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<div onclick=\"bad()\">Hello&nbsp;<b>HTML</b><script>alert(1)</script><a href=\"javascript:bad()\">x</a></div>",
		"--alt",
		"Content-Type: text/plain; charset=utf-8",
		"Content-Transfer-Encoding: quoted-printable",
		"",
		"plain=20body",
		"--alt--",
		"--mix",
		"Content-Type: text/plain; name=\"note.txt\"",
		"Content-Disposition: attachment; filename=\"note.txt\"",
		"Content-Transfer-Encoding: base64",
		"",
		"aGVsbG8=",
		"--mix--",
		"",
	}, "\r\n")

	content, err := parseMessageContent(raw)
	if err != nil {
		t.Fatal(err)
	}
	if content.Text != "plain body" {
		t.Fatalf("text = %q", content.Text)
	}
	if strings.Contains(content.HTML, "script") || strings.Contains(content.HTML, "onclick") || strings.Contains(content.HTML, "javascript:") {
		t.Fatalf("html was not sanitized: %q", content.HTML)
	}
	if len(content.Attachments) != 1 {
		t.Fatalf("attachments = %#v", content.Attachments)
	}
	attachment := content.Attachments[0]
	if attachment.ID != "1" || attachment.Filename != "note.txt" || attachment.ContentType != "text/plain" || attachment.Size != 5 || attachment.ContentBase64 != "" {
		t.Fatalf("attachment = %#v", attachment)
	}
}

func TestParseMessageContentFallsBackFromHTMLToText(t *testing.T) {
	raw := "Content-Type: text/html; charset=utf-8\r\n\r\n<p>Hello<br>World &amp; friends</p>"
	content, err := parseMessageContent(raw)
	if err != nil {
		t.Fatal(err)
	}
	if content.Text != "Hello\nWorld & friends" {
		t.Fatalf("text = %q", content.Text)
	}
}

func TestParseMessageContentUsesRicherHTMLWhenPlainTextIsStub(t *testing.T) {
	raw := strings.Join([]string{
		"Content-Type: multipart/alternative; boundary=alt",
		"",
		"--alt",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Ticketmaster",
		"--alt",
		"Content-Type: text/html; charset=utf-8",
		"",
		"<html><body><table><tr><td>Ticketmaster</td><td>Section 101</td></tr><tr><td>Row B</td><td>Seat 12</td></tr></table><p>Your mobile ticket is ready for the event. Please review entry details, venue policies, transfer options, order information, and arrival instructions before you go.</p></body></html>",
		"--alt--",
		"",
	}, "\r\n")

	content, err := parseMessageContent(raw)
	if err != nil {
		t.Fatal(err)
	}
	if content.Text == "Ticketmaster" {
		t.Fatalf("text stayed on stub: %q", content.Text)
	}
	if !strings.Contains(content.Text, "Section 101") || !strings.Contains(content.Text, "arrival instructions") {
		t.Fatalf("text did not use rich html fallback: %q", content.Text)
	}
}

func TestAttachmentWithContentReturnsBase64(t *testing.T) {
	raw := strings.Join([]string{
		"Content-Type: multipart/mixed; boundary=mix",
		"",
		"--mix",
		"Content-Type: text/plain",
		"",
		"body",
		"--mix",
		"Content-Type: application/octet-stream",
		"Content-Disposition: attachment; filename=\"file.bin\"",
		"Content-Transfer-Encoding: base64",
		"",
		"aGVsbG8=",
		"--mix--",
		"",
	}, "\r\n")

	attachment, ok, err := attachmentWithContent(raw, "1")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("attachment not found")
	}
	if attachment.ContentBase64 != "aGVsbG8=" || attachment.Size != 5 || attachment.Filename != "file.bin" {
		t.Fatalf("attachment = %#v", attachment)
	}
}
