package cli

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/icloud/mail"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

var errWatchOutput = errors.New("mail watch output failed")

func (a app) mailWatch(args []string) (any, error) {
	fs := newFlagSet("mail messages watch")
	configPath := fs.String("config", "", "config path")
	format := fs.String("format", "jsonl", "output format (jsonl)")
	var options mail.PollOptions
	fs.StringVar(&options.Folder, "folder", "INBOX", "folder")
	fs.StringVar(&options.Cursor, "cursor", "", "opaque resume cursor; omitted starts after current mail")
	fs.BoolVar(&options.RawHeaders, "raw-headers", false, "include raw header fields")
	if help, err := parseFlags(fs, args); help != nil || err != nil {
		return help, err
	}
	if *format != "jsonl" {
		return nil, output.Validation("invalid_watch_format", "mail watch requires the jsonl format", nil)
	}
	cfg, _, err := config.RequireCredentials(*configPath)
	if err != nil {
		return nil, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err = a.watchMessages(ctx, cfg, options, func(message mail.MessageSummary, cursor string) error {
		data := map[string]any{"message": message, "next_cursor": cursor}
		if err := output.WriteLine(a.stdout, output.Envelope{OK: true, Service: "mail", Operation: "messages.watch", Data: data}); err != nil {
			return errWatchOutput
		}
		return nil
	})
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil, nil
	}
	return nil, err
}
