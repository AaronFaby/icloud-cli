package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestPollHelpAndValidation(t *testing.T) {
	for _, args := range [][]string{{"mail", "messages", "poll", "--help"}, {"calendar", "events", "--help"}, {"contacts", "contacts", "--help"}} {
		var out, stderr bytes.Buffer
		if code := Run(args, strings.NewReader(""), &out, &stderr); code != output.ExitOK {
			t.Fatalf("help failed: code=%d %s %s", code, out.String(), stderr.String())
		}
	}
}

func TestPollNormalizeAndRejectInvalidOptions(t *testing.T) {
	got := normalizeArgs([]string{"mail", "messages", "poll", "--start-now", "--json", "--limit", "1"})
	if strings.Join(got, " ") != "mail messages poll --start-now --limit 1" {
		t.Fatalf("%v", got)
	}
	for _, tc := range []struct {
		tail []string
		code string
	}{
		{[]string{"--limit", "0"}, "invalid_limit"},
		{[]string{"--start-now", "--cursor", "secret"}, "invalid_cursor"},
		{[]string{"unexpected"}, "unexpected_arguments"},
	} {
		args := append([]string{"mail", "messages", "poll"}, tc.tail...)
		var out, stderr bytes.Buffer
		code := Run(args, strings.NewReader(""), &out, &stderr)
		if code != output.ExitValidation || !strings.Contains(out.String(), `"code": "`+tc.code+`"`) {
			t.Fatalf("args=%v code=%d output=%s", args, code, out.String())
		}
	}
}
