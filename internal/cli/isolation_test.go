package cli

import (
	"os"
	"strings"
	"testing"
)

func TestRuntimeHomeAndLoggingAreIsolated(t *testing.T) {
	if os.Getenv("ICLOUD_CLI_LOG") != "off" {
		t.Fatalf("ICLOUD_CLI_LOG = %q", os.Getenv("ICLOUD_CLI_LOG"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("XDG_CACHE_HOME") != home || !strings.Contains(home, "icloud-cli-test-home-") {
		t.Fatalf("home=%q cache=%q", home, os.Getenv("XDG_CACHE_HOME"))
	}
}
