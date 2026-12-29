package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aaronfaby/icloud-cli/internal/icloud/mail"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestMailBatchDryRunCounts(t *testing.T) {
	var stdout bytes.Buffer
	code := Run([]string{"mail", "batch", "delete", "--fail-on-error", "--json", "--input-json", `{"dry_run":true,"ids":["1","2"]}`}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	var result struct {
		OK   bool
		Data struct {
			Succeeded int
			Failed    int
			Results   []mail.MutationResult
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if code != output.ExitOK || !result.OK || result.Data.Succeeded != 2 || result.Data.Failed != 0 || len(result.Data.Results) != 2 {
		t.Fatalf("exit %d: %s", code, &stdout)
	}
}

func TestMailBatchResultPreservesItemFailures(t *testing.T) {
	results := []mail.MutationResult{
		{ID: "1", OK: true},
		{ID: "2", Error: "copy failed", Warning: "partial result"},
	}
	for _, strict := range []bool{false, true} {
		var stdout bytes.Buffer
		data, err := mailBatchResult("INBOX", "copy", results, strict)
		code := output.ExitOK
		if err != nil {
			code = output.Failure(&stdout, "mail", "batch.copy", err)
		} else {
			code = output.Success(&stdout, "mail", "batch.copy", data)
		}
		type batchData struct {
			Succeeded int
			Failed    int
			Results   []mail.MutationResult
		}
		var result struct {
			OK    bool
			Data  batchData
			Error struct {
				Code   string
				Detail batchData
			}
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		got := result.Data
		if strict {
			if result.OK || code != output.ExitRemote || result.Error.Code != "mail_batch_failed" {
				t.Fatalf("strict exit %d: %s", code, &stdout)
			}
			got = result.Error.Detail
		} else if !result.OK || code != output.ExitOK {
			t.Fatalf("exit %d: %s", code, &stdout)
		}
		if got.Succeeded != 1 || got.Failed != 1 || len(got.Results) != 2 || got.Results[1] != results[1] {
			t.Fatalf("strict=%t: %s", strict, &stdout)
		}
	}
}
