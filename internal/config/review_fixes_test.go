package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/logging"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestConfigPathIsRedactedInLogs(t *testing.T) {
	var buf bytes.Buffer
	logging.Configure(logging.Config{Destination: logging.DestinationStderr, Level: "info", SizeMB: 1, History: 1}, &buf)
	t.Cleanup(func() {
		logging.Configure(logging.Config{Destination: logging.DestinationOff, Level: "warn", SizeMB: 1, History: 1}, &bytes.Buffer{})
	})
	path := filepath.Join(t.TempDir(), "config-path-marker.json")
	if err := os.WriteFile(path, []byte("{\"apple_id\":\"ada@example.com\",\"app_password\":\"secret\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(SaveOptions{Path: path, AppleID: "ada@example.com", AppPassword: "secret"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "config-path-marker") || strings.Contains(buf.String(), "ada@example.com") {
		t.Fatalf("log leaked config path or apple id: %s", buf.String())
	}
}

func TestConfigFileIsBoundedAndRegular(t *testing.T) {
	t.Setenv(EnvAppleID, "")
	t.Setenv(EnvAppPassword, "")
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, bytes.Repeat([]byte("a"), 64<<10+1), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := Load(big)
	var exit *output.ExitError
	if !errors.As(err, &exit) || !strings.Contains(fmt.Sprint(exit.Err.Detail), "input exceeds limit") {
		t.Fatalf("oversized config error = %#v", err)
	}
	fifo := filepath.Join(dir, "cfg.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := Load(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		var exit *output.ExitError
		if !errors.As(err, &exit) || !strings.Contains(fmt.Sprint(exit.Err.Detail), "not a regular file") {
			t.Fatalf("fifo error = %#v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reading a FIFO config blocked")
	}
}
