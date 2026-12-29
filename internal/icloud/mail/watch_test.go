package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

func TestWatchReconnectsDuringFetchAndReturnsResumableCursors(t *testing.T) {
	for _, drop := range []string{"", "* BYE server restarting\r\n"} {
		t.Run(strings.TrimSpace(drop), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cfg := config.Config{AppleID: "me@example.com"}
			dials := 0
			dial := func(ctx context.Context, _ config.Config) (*IMAPClient, error) {
				dials++
				switch dials {
				case 1:
					return watchTestClient(t, ctx, []watchExchange{
						watchCapabilities("IMAP4rev1"),
						watchSelect(9, 10), watchSelect(9, 10),
						watchSelect(9, 11), watchSearch("10:10", 10), watchFetch("10", 10), watchSelect(9, 12),
						watchSelect(9, 12), watchSearch("11:11", 11),
						{watchFetchCommand("11"), drop},
					}, nil), nil
				case 2:
					return watchTestClient(t, ctx, []watchExchange{
						watchCapabilities("IMAP4rev1"),
						watchSelect(9, 13), watchSearch("11:12", 11, 12),
						watchFetch("11,12", 11, 12),
						watchSelect(9, 13),
					}, nil), nil
				default:
					t.Fatal("watch reconnected after a writer failure")
					return nil, nil
				}
			}
			var ids []string
			var delays []time.Duration
			err := watchMessages(ctx, cfg, PollOptions{}, func(msg MessageSummary, resume string) error {
				ids = append(ids, msg.ID)
				cursor, err := parsePollCursor(cfg.AppleID, PollOptions{Cursor: resume})
				wantBoundary := uint64(13)
				if len(ids) == 1 {
					wantBoundary = 11
				}
				if want := uint64(10 + len(ids)); err != nil || cursor.Next != want || cursor.Boundary != wantBoundary {
					t.Fatalf("message %s resume cursor = %+v, err = %v", msg.ID, cursor, err)
				}
				if len(ids) == 3 {
					return io.ErrUnexpectedEOF
				}
				return nil
			}, dial, func(_ context.Context, delay time.Duration) error {
				delays = append(delays, delay)
				return nil
			})
			if err != io.ErrUnexpectedEOF || dials != 2 || !reflect.DeepEqual(ids, []string{"10", "11", "12"}) ||
				!reflect.DeepEqual(delays, []time.Duration{watchPollDelay, time.Second}) {
				t.Fatalf("err = %v, dials = %d, ids = %q, delays = %v", err, dials, ids, delays)
			}
		})
	}
}

func TestWatchCatchesMailDuringSelectAndIdleHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	steps := []watchExchange{
		watchCapabilities("IMAP4rev1 iDlE"),
		watchSelect(9, 10), watchSelect(9, 11),
		watchSelect(9, 11), watchSearch("10:10", 10), watchFetch("10", 10), watchSelect(9, 11),
		{"IDLE", "* 11 EXISTS\r\n+ idling\r\n"},
		{"DONE", "$TAG OK idle completed\r\n"},
		watchSelect(9, 12), watchSearch("11:11", 11), watchFetch("11", 11), watchSelect(9, 12),
	}
	stop := errors.New("stop after two messages")
	var ids []string
	err := watchMessages(ctx, config.Config{}, PollOptions{}, func(msg MessageSummary, _ string) error {
		ids = append(ids, msg.ID)
		if len(ids) == 2 {
			return stop
		}
		return nil
	}, func(ctx context.Context, _ config.Config) (*IMAPClient, error) {
		return watchTestClient(t, ctx, steps, nil), nil
	}, func(context.Context, time.Duration) error {
		t.Fatal("watch waited while mail was pending")
		return nil
	})
	if err != stop || !reflect.DeepEqual(ids, []string{"10", "11"}) {
		t.Fatalf("err = %v, ids = %q", err, ids)
	}
}

func TestWatchIdleRenewal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := watchTestClient(t, ctx, []watchExchange{
		{"IDLE", "+ idling\r\n"},
		{"DONE", "$TAG OK idle completed\r\n"},
	}, nil)
	supported, err := c.idle(time.Millisecond)
	if !supported || err != nil {
		t.Fatalf("idle supported = %v, err = %v", supported, err)
	}
}

func TestWatchFallsBackWhenServerRejectsIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stop := errors.New("stop after fallback poll")
	var delays []time.Duration
	err := watchMessages(ctx, config.Config{}, PollOptions{}, func(MessageSummary, string) error {
		t.Fatal("watch emitted mail from an empty snapshot")
		return nil
	}, func(ctx context.Context, _ config.Config) (*IMAPClient, error) {
		return watchTestClient(t, ctx, []watchExchange{
			watchCapabilities("IMAP4rev1 IDLE"),
			watchSelect(9, 10), watchSelect(9, 10),
			{"IDLE", "$TAG NO IDLE unavailable\r\n"},
			watchSelect(9, 10), watchSelect(9, 10),
		}, nil), nil
	}, func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		if len(delays) == 2 {
			return stop
		}
		return nil
	})
	if err != stop || !reflect.DeepEqual(delays, []time.Duration{watchPollDelay, watchPollDelay}) {
		t.Fatalf("err = %v, delays = %v", err, delays)
	}
}

func TestWatchCancellationWhileIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := watchMessages(ctx, config.Config{}, PollOptions{}, func(MessageSummary, string) error {
		t.Fatal("watch emitted existing mail")
		return nil
	}, func(ctx context.Context, _ config.Config) (*IMAPClient, error) {
		return watchTestClient(t, ctx, []watchExchange{
			watchCapabilities("IMAP4rev1 IDLE"),
			watchSelect(9, 10), watchSelect(9, 10),
			{"IDLE", "+ idling\r\n"},
		}, cancel), nil
	}, func(context.Context, time.Duration) error {
		t.Fatal("watch retried after cancellation")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("watch error = %v", err)
	}
}

func TestWatchStopsOnInvalidCursorAuthAndMailboxReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cfg := config.Config{AppleID: "me@example.com"}
	cursor, err := parsePollCursor(cfg.AppleID, PollOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cursor.Validity, cursor.Boundary = 9, 10
	for _, tc := range []struct {
		code   string
		cursor string
		dial   func(context.Context, config.Config) (*IMAPClient, error)
	}{
		{"invalid_cursor", base64.RawURLEncoding.EncodeToString([]byte(`{"u":9,"b":10}`)),
			func(context.Context, config.Config) (*IMAPClient, error) {
				t.Fatal("watch dialed with an incomplete cursor")
				return nil, nil
			}},
		{"imap_login_failed", "", func(context.Context, config.Config) (*IMAPClient, error) {
			return nil, output.Auth("imap_login_failed", "authentication failed", nil)
		}},
		{"mailbox_reset", cursor.encode(), func(ctx context.Context, _ config.Config) (*IMAPClient, error) {
			return watchTestClient(t, ctx, []watchExchange{
				watchCapabilities("IMAP4rev1 IDLE"), watchSelect(10, 11),
			}, nil), nil
		}},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := watchMessages(ctx, cfg, PollOptions{Cursor: tc.cursor}, func(MessageSummary, string) error {
				t.Fatal("watch emitted mail after an error")
				return nil
			}, tc.dial, func(context.Context, time.Duration) error {
				t.Fatal("watch retried a permanent error")
				return nil
			})
			var exit *output.ExitError
			if !errors.As(err, &exit) || exit.Err.Code != tc.code {
				t.Fatalf("watch error = %v, want %s", err, tc.code)
			}
		})
	}
}

type watchExchange struct {
	command, reply string
}

func watchCapabilities(caps string) watchExchange {
	return watchExchange{"CAPABILITY", "* CAPABILITY " + caps + "\r\n$TAG OK completed\r\n"}
}

func watchSelect(validity, next uint) watchExchange {
	return watchExchange{`SELECT "INBOX"`, fmt.Sprintf("* OK [UIDVALIDITY %d] valid\r\n* OK [UIDNEXT %d] next\r\n$TAG OK selected\r\n", validity, next)}
}

func watchSearch(set string, ids ...int) watchExchange {
	reply := "* SEARCH"
	for _, uid := range ids {
		reply += fmt.Sprintf(" %d", uid)
	}
	return watchExchange{"UID SEARCH UID " + set, reply + "\r\n$TAG OK search complete\r\n"}
}

func watchFetchCommand(set string) string {
	return "UID FETCH " + set + " (UID FLAGS INTERNALDATE RFC822.SIZE BODY.PEEK[HEADER])"
}

func watchFetch(set string, ids ...int) watchExchange {
	header := "Subject: New mail\r\n\r\n"
	reply := ""
	for _, uid := range ids {
		reply += fmt.Sprintf("* %d FETCH (UID %d BODY[HEADER] {%d}\r\n%s)\r\n", uid, uid, len(header), header)
	}
	return watchExchange{watchFetchCommand(set), reply + "$TAG OK fetch complete\r\n"}
}

func watchTestClient(t *testing.T, ctx context.Context, exchanges []watchExchange, onFinish func()) *IMAPClient {
	t.Helper()
	conn, server := net.Pipe()
	c := &IMAPClient{conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn), ctx: ctx}
	c.stopCancel = context.AfterFunc(ctx, func() { _ = conn.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		reader := bufio.NewReader(server)
		tag := ""
		for _, exchange := range exchanges {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Errorf("reading %q: %v", exchange.command, err)
				return
			}
			command := strings.TrimRight(line, "\r\n")
			if command != "DONE" {
				tag, command, _ = strings.Cut(command, " ")
			}
			if command != exchange.command {
				t.Errorf("command = %q, want %q", command, exchange.command)
				return
			}
			if _, err := io.WriteString(server, strings.ReplaceAll(exchange.reply, "$TAG", tag)); err != nil {
				t.Errorf("replying to %q: %v", command, err)
				return
			}
		}
		if onFinish != nil {
			onFinish()
		}
	}()
	t.Cleanup(func() {
		_ = c.Close()
		<-done
	})
	return c
}
