package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	EnvLog      = "ICLOUD_CLI_LOG"
	EnvLogLevel = "ICLOUD_CLI_LOG_LEVEL"
	EnvLogFile  = "ICLOUD_CLI_LOG_FILE"
	EnvLogSize  = "ICLOUD_CLI_LOG_SIZE"
	EnvLogNum   = "ICLOUD_CLI_LOG_NUM"

	DestinationFile   = "file"
	DestinationStderr = "stderr"
	DestinationOff    = "off"

	defaultLevel   = "warn"
	defaultSizeMB  = 10
	defaultHistory = 3
)

type Config struct {
	Destination string   `json:"destination"`
	Level       string   `json:"level"`
	FilePath    string   `json:"file_path,omitempty"`
	SizeMB      int      `json:"size_mb"`
	History     int      `json:"history"`
	Warnings    []string `json:"warnings,omitempty"`
}

type FileStatus struct {
	Exists    bool  `json:"exists"`
	SizeBytes int64 `json:"size_bytes"`
}

type Status struct {
	Enabled          bool        `json:"enabled"`
	Destination      string      `json:"destination"`
	Level            string      `json:"level"`
	FilePath         string      `json:"file_path,omitempty"`
	SizeMB           int         `json:"size_mb"`
	History          int         `json:"history"`
	ActiveFile       *FileStatus `json:"active_file,omitempty"`
	RotatedFileCount int         `json:"rotated_file_count,omitempty"`
	Warnings         []string    `json:"warnings,omitempty"`
}

var (
	mu          sync.RWMutex
	active      = slog.New(slog.NewJSONHandler(io.Discard, nil))
	ownedWriter io.Closer
	cfg         = Config{Destination: DestinationOff, Level: defaultLevel, SizeMB: defaultSizeMB, History: defaultHistory}
)

func LoadConfig() Config {
	out := Config{
		Destination: DestinationFile,
		Level:       defaultLevel,
		SizeMB:      defaultSizeMB,
		History:     defaultHistory,
	}
	if path, ok := defaultFilePath(); ok {
		out.FilePath = path
	}

	if value := strings.TrimSpace(os.Getenv(EnvLog)); value != "" {
		switch strings.ToLower(value) {
		case DestinationFile, DestinationStderr, DestinationOff:
			out.Destination = strings.ToLower(value)
		default:
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s=%q is invalid; using %s", EnvLog, value, DestinationFile))
		}
	}

	if value := strings.TrimSpace(os.Getenv(EnvLogLevel)); value != "" {
		switch strings.ToLower(value) {
		case "info", "warn", "error":
			out.Level = strings.ToLower(value)
		default:
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s=%q is invalid; using %s", EnvLogLevel, value, defaultLevel))
		}
	}

	if value := strings.TrimSpace(os.Getenv(EnvLogFile)); value != "" {
		out.FilePath = value
	}

	if value := strings.TrimSpace(os.Getenv(EnvLogSize)); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s=%q is invalid; using %d", EnvLogSize, value, defaultSizeMB))
		} else {
			out.SizeMB = n
		}
	}

	if value := strings.TrimSpace(os.Getenv(EnvLogNum)); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s=%q is invalid; using %d", EnvLogNum, value, defaultHistory))
		} else {
			out.History = n
		}
	}
	if out.Destination == DestinationFile && strings.TrimSpace(out.FilePath) == "" {
		out.Destination = DestinationStderr
		out.Warnings = append(out.Warnings, "user cache directory is unavailable; logging to stderr")
	}

	return out
}

func Configure(config Config, stderr io.Writer) Config {
	level := slogLevel(config.Level)
	handlerOpts := &slog.HandlerOptions{Level: level, ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
		// Remote and parser error strings can echo credentials or user content.
		// Keep the event, error code, status, and timing, never the echoed text.
		switch attr.Key {
		case "error", "error_message", "folder", "config_path":
			// Folder names and config paths are user-chosen and can identify a mailbox or account.
			return slog.String(attr.Key, "[redacted]")
		}
		return attr
	}}

	for _, warning := range config.Warnings {
		fmt.Fprintf(fallbackWriter(stderr), "icloud logging warning: %s\n", warning)
	}
	printedWarnings := len(config.Warnings)

	if config.Destination == DestinationOff {
		setLogger(slog.New(slog.NewJSONHandler(io.Discard, handlerOpts)), config, nil)
		return config
	}

	var writer io.Writer
	switch config.Destination {
	case DestinationStderr:
		writer = fallbackWriter(stderr)
	case DestinationFile:
		w, err := newRotatingWriter(config.FilePath, int64(config.SizeMB)*1024*1024, config.History)
		if err != nil {
			config.Warnings = append(config.Warnings, fmt.Sprintf("failed to open log file %q: %v; using stderr", config.FilePath, err))
			config.Destination = DestinationStderr
			writer = fallbackWriter(stderr)
		} else {
			writer = w
		}
	default:
		config.Warnings = append(config.Warnings, fmt.Sprintf("unknown log destination %q; using file", config.Destination))
		config.Destination = DestinationFile
		w, err := newRotatingWriter(config.FilePath, int64(config.SizeMB)*1024*1024, config.History)
		if err != nil {
			config.Warnings = append(config.Warnings, fmt.Sprintf("failed to open log file %q: %v; using stderr", config.FilePath, err))
			config.Destination = DestinationStderr
			writer = fallbackWriter(stderr)
		} else {
			writer = w
		}
	}
	for _, warning := range config.Warnings[printedWarnings:] {
		fmt.Fprintf(fallbackWriter(stderr), "icloud logging warning: %s\n", warning)
	}

	var owned io.Closer
	if fileWriter, ok := writer.(*rotatingWriter); ok {
		owned = fileWriter
	}
	setLogger(slog.New(slog.NewJSONHandler(writer, handlerOpts)), config, owned)
	return config
}

func CurrentConfig() Config {
	mu.RLock()
	defer mu.RUnlock()
	return cfg
}

func CurrentStatus() Status {
	config := CurrentConfig()
	status := Status{
		Enabled:     config.Destination != DestinationOff,
		Destination: config.Destination,
		Level:       config.Level,
		SizeMB:      config.SizeMB,
		History:     config.History,
		Warnings:    append([]string{}, config.Warnings...),
	}
	if config.Destination == DestinationFile {
		status.FilePath = config.FilePath
		active := FileStatus{}
		if info, err := os.Stat(config.FilePath); err == nil {
			active.Exists = true
			active.SizeBytes = info.Size()
		}
		status.ActiveFile = &active
		status.RotatedFileCount = countRotated(config.FilePath, config.History)
	}
	return status
}

func Info(msg string, args ...any) {
	logWithLevel(slog.LevelInfo, msg, args...)
}

func Warn(msg string, args ...any) {
	logWithLevel(slog.LevelWarn, msg, args...)
}

func Error(msg string, args ...any) {
	logWithLevel(slog.LevelError, msg, args...)
}

func SanitizedArgs(args []string) []string {
	out := make([]string, 0, len(args))
	redactNext := false
	flagsStarted := false
	for _, arg := range args {
		if redactNext {
			out = append(out, "[redacted]")
			redactNext = false
			continue
		}
		name, hasValue := splitFlag(arg)
		if !strings.HasPrefix(name, "-") {
			if !flagsStarted && strings.Contains(" auth check save doctor services list capabilities log status mail folders messages batch create update patch poll watch rename delete get search send attachment reply reply-all forward move copy archive flag unflag mark-read mark-unread calendar calendars events agenda contacts books help drive icloud-drive icloud_drive notes reminders photos ", " "+arg+" ") && !strings.ContainsAny(arg, " \t\r\n") {
				out = append(out, arg)
			} else {
				out = append(out, "[redacted]")
			}
			continue
		}
		flagsStarted = true
		switch strings.TrimLeft(name, "-") {
		case "help", "h", "json", "unread", "flagged", "raw-headers", "raw", "attachments", "permanent", "dry-run", "draft", "start-now", "fail-on-error", "today":
			if hasValue {
				out = append(out, name+"=[redacted]")
			} else {
				out = append(out, name)
			}
		case "input-json":
			if hasValue {
				out = append(out, name+"=[json]")
			} else {
				out = append(out, name)
				redactNext = true
			}
		case "config", "apple-id", "app-password", "folder", "name", "limit", "since", "from", "id", "body", "attachment", "query", "to-folder", "trash-folder", "archive-folder", "calendar", "calendar-name", "to", "book", "cursor", "email", "phone", "organization", "format", "days", "time-zone":
			if hasValue {
				out = append(out, name+"=[redacted]")
			} else {
				out = append(out, name)
				redactNext = true
			}
		default:
			out = append(out, "[redacted]")
		}
	}
	return out
}

func SanitizedIMAPCommand(line string) string {
	line = strings.TrimSpace(line)
	upper := strings.ToUpper(line)
	if strings.HasPrefix(upper, "LOGIN ") {
		return "LOGIN [redacted]"
	}
	return redactInlineSecrets(line)
}

func SanitizedSMTPCommand(line string) string {
	line = strings.TrimSpace(line)
	upper := strings.ToUpper(line)
	if strings.HasPrefix(upper, "AUTH ") {
		return "AUTH [redacted]"
	}
	return redactInlineSecrets(line)
}

func SanitizedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[redacted]"
	}
	// DAV resource paths can contain account identifiers or user-chosen names.
	return u.Scheme + "://" + u.Host
}

func setLogger(logger *slog.Logger, config Config, owned io.Closer) {
	mu.Lock()
	defer mu.Unlock()
	if ownedWriter != nil {
		_ = ownedWriter.Close()
	}
	ownedWriter = owned
	active = logger
	cfg = config
}

func logWithLevel(level slog.Level, msg string, args ...any) {
	mu.RLock()
	defer mu.RUnlock()
	logger := active
	logger.Log(context.Background(), level, msg, args...)
}

func fallbackWriter(stderr io.Writer) io.Writer {
	if stderr != nil {
		return stderr
	}
	return os.Stderr
}

func slogLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "info":
		return slog.LevelInfo
	case "error":
		return slog.LevelError
	default:
		return slog.LevelWarn
	}
}

func defaultFilePath() (string, bool) {
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		return "", false
	}
	return filepath.Join(base, "icloud-cli", "icloud.log"), true
}

func splitFlag(arg string) (string, bool) {
	if !strings.HasPrefix(arg, "-") {
		return arg, false
	}
	if i := strings.Index(arg, "="); i >= 0 {
		return arg[:i], true
	}
	return arg, false
}

func redactInlineSecrets(s string) string {
	lower := strings.ToLower(s)
	if strings.Contains(lower, "app_password") || strings.Contains(lower, "app-password") || strings.Contains(lower, "authorization") {
		return "[redacted]"
	}
	return s
}

func countRotated(path string, history int) int {
	count := 0
	for i := 1; i <= history; i++ {
		if _, err := os.Stat(fmt.Sprintf("%s.%d", path, i)); err == nil {
			count++
		}
	}
	return count
}
