package logging

import (
	"strings"
	"testing"
)

func TestMissingCacheDirLogsToStderr(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv(EnvLog, "")
	t.Setenv(EnvLogFile, "")
	cfg := LoadConfig()
	if cfg.Destination != DestinationStderr {
		t.Fatalf("destination = %s path = %s", cfg.Destination, cfg.FilePath)
	}
	if strings.Contains(cfg.FilePath, "icloud-cli") || strings.Contains(cfg.FilePath, "/tmp/") {
		t.Fatalf("fallback path = %q", cfg.FilePath)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "user cache directory is unavailable") {
		t.Fatalf("warnings = %#v", cfg.Warnings)
	}
}
