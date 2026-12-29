package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/logging"
)

const (
	idleRenewal     = 29 * time.Minute
	watchPollDelay  = 30 * time.Second
	watchMaxBackoff = 30 * time.Second
)

// WatchMessages emits new mail and a cursor for resuming after each message.
// With no cursor, it starts at the mailbox's first successful checkpoint.
func WatchMessages(ctx context.Context, cfg config.Config, opts PollOptions, emit func(MessageSummary, string) error) error {
	return watchMessages(ctx, cfg, opts, emit, dialIMAP, waitWatch)
}

func watchMessages(ctx context.Context, cfg config.Config, opts PollOptions, emit func(MessageSummary, string) error,
	dial func(context.Context, config.Config) (*IMAPClient, error), wait func(context.Context, time.Duration) error) error {
	if _, err := parsePollCursor(cfg.AppleID, opts); err != nil {
		return err
	}
	opts.StartNow = opts.Cursor == ""
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		c, err := dial(ctx, cfg)
		retry := watchRetryable(err)
		if err == nil {
			retry, err = c.watch(ctx, cfg.AppleID, &opts, emit, wait)
			_ = c.Close()
		}
		if !retry {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Since(start) >= watchMaxBackoff {
			backoff = time.Second
		}
		logging.Warn("imap_watch_reconnecting", "duration_ms", backoff.Milliseconds())
		if err := wait(ctx, backoff); err != nil {
			return err
		}
		backoff = min(backoff*2, watchMaxBackoff)
	}
	return ctx.Err()
}

func (c *IMAPClient) watch(ctx context.Context, account string, opts *PollOptions, emit func(MessageSummary, string) error,
	wait func(context.Context, time.Duration) error) (bool, error) {
	if err := c.conn.SetDeadline(time.Now().Add(imapTimeout)); err != nil {
		return watchRetryable(err), pollRemote(err, "imap_watch_failed", "failed to set IMAP deadline")
	}
	capabilities, err := c.command("CAPABILITY")
	if err != nil {
		return watchRetryable(err), pollRemote(err, "imap_capability_failed", "failed to read IMAP capabilities")
	}
	idle := false
	for _, line := range capabilities.Lines {
		fields := strings.Fields(strings.ToUpper(line))
		if len(fields) >= 2 && fields[0] == "*" && fields[1] == "CAPABILITY" {
			for _, capability := range fields[2:] {
				idle = idle || capability == "IDLE"
			}
		}
	}
	for ctx.Err() == nil {
		if err := c.conn.SetDeadline(time.Now().Add(imapTimeout)); err != nil {
			return watchRetryable(err), pollRemote(err, "imap_watch_failed", "failed to set IMAP deadline")
		}
		page, err := c.PollMessages(account, *opts)
		if err != nil {
			return watchRetryable(err), err
		}
		checkpoint := page.cursor
		for i, message := range page.Messages {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			resume := page.NextCursor
			if i < len(page.Messages)-1 {
				uid, _ := strconv.ParseUint(message.ID, 10, 32)
				checkpoint.Next = uid + 1
				resume = checkpoint.encode()
			}
			if err := emit(message, resume); err != nil {
				return false, err
			}
			opts.Cursor = resume
		}
		opts.Cursor, opts.StartNow = page.NextCursor, false
		if page.HasMore || page.mailboxNext > page.cursor.Next {
			continue
		}
		if idle && page.mailboxNext == page.cursor.Next {
			idle, err = c.idle(idleRenewal)
			if err != nil {
				return watchRetryable(err), pollRemote(err, "imap_idle_failed", "failed to wait for new mail")
			}
			if idle {
				continue
			}
		}
		if err := wait(ctx, watchPollDelay); err != nil {
			return false, err
		}
	}
	return false, ctx.Err()
}

func (c *IMAPClient) idle(renewal time.Duration) (bool, error) {
	if err := c.conn.SetDeadline(time.Now().Add(imapTimeout)); err != nil {
		return false, err
	}
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if _, err := fmt.Fprintf(c.w, "%s IDLE\r\n", tag); err != nil {
		return false, err
	}
	if err := c.w.Flush(); err != nil {
		return false, err
	}
	pending := false
	bytes, lines := 0, 0
	read := func() (string, error) {
		line, err := c.readIMAPLine()
		if err != nil {
			return line, err
		}
		bytes += len(line)
		lines++
		line = strings.TrimRight(line, "\r\n")
		_, literal, invalid := literalSize(line)
		if bytes > maxIMAPResponseBytes || lines > maxIMAPResponseLines || literal || invalid {
			return "", errors.New("invalid or oversized IMAP IDLE response")
		}
		fields := strings.Fields(strings.ToUpper(line))
		if len(fields) >= 2 && fields[0] == "*" && fields[1] == "BYE" {
			return "", io.ErrUnexpectedEOF
		}
		pending = pending || idleMailboxUpdate(line, fields)
		return line, nil
	}
	for {
		line, err := read()
		if err != nil {
			return false, err
		}
		if line == "+" || strings.HasPrefix(line, "+ ") {
			break
		}
		if strings.HasPrefix(line, "* ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == tag && (strings.EqualFold(fields[1], "NO") || strings.EqualFold(fields[1], "BAD")) {
			return false, nil
		}
		return false, errors.New("unexpected IMAP IDLE continuation")
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(renewal)); err != nil {
		return false, err
	}
	for !pending {
		line, err := read()
		if err != nil {
			var timeout net.Error
			if line == "" && errors.As(err, &timeout) && timeout.Timeout() {
				break
			}
			return false, err
		}
		if !strings.HasPrefix(line, "* ") {
			return false, errors.New("unexpected response during IMAP IDLE")
		}
	}
	if err := c.conn.SetDeadline(time.Now().Add(imapTimeout)); err != nil {
		return false, err
	}
	if _, err := c.w.WriteString("DONE\r\n"); err != nil {
		return false, err
	}
	if err := c.w.Flush(); err != nil {
		return false, err
	}
	response, err := c.readUntilTag(tag)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(response.Lines[len(response.Lines)-1])
	if len(fields) < 2 || !strings.EqualFold(fields[1], "OK") {
		return false, errors.New("IMAP server rejected IDLE completion")
	}
	return true, nil
}

func idleMailboxUpdate(line string, fields []string) bool {
	if len(fields) < 3 || fields[0] != "*" {
		return false
	}
	switch fields[2] {
	case "EXISTS", "RECENT", "EXPUNGE":
		return true
	}
	return uidStatePattern.MatchString(line)
}

func waitWatch(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func watchRetryable(err error) bool {
	var network net.Error
	return (errors.As(err, &network) && network.Timeout()) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
}
