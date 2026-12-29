package mail

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/aaronfaby/icloud-cli/internal/output"
)

type PollOptions struct {
	Folder, Cursor string
	Limit          int
	RawHeaders     bool
	StartNow       bool
}
type PollResult struct {
	Messages   []MessageSummary `json:"messages"`
	NextCursor string           `json:"next_cursor"`
	HasMore    bool             `json:"has_more"`

	cursor      pollCursor
	mailboxNext uint64
}
type pollCursor struct {
	Version  int    `json:"v"`
	Account  string `json:"a"`
	Folder   string `json:"f"`
	Validity uint64 `json:"u"`
	Next     uint64 `json:"n"`
	Boundary uint64 `json:"b"`
}

var uidStatePattern = regexp.MustCompile(`(?i)^(?:\*|[A-Za-z0-9]+) OK \[(UIDVALIDITY|UIDNEXT) ([0-9]+)\]`)

// maxPollPageBytes is the fetched-header budget for one poll page.
var maxPollPageBytes = maxMessageBytes

func parsePollCursor(account string, opts PollOptions) (pollCursor, error) {
	if opts.StartNow && opts.Cursor != "" {
		return pollCursor{}, output.Validation("invalid_cursor", "start-now cannot be combined with cursor", nil)
	}
	if opts.Limit < 0 || opts.Limit > 1000 {
		return pollCursor{}, output.Validation("invalid_limit", "poll limit must be between 1 and 1000", nil)
	}
	folder := defaultFolder(opts.Folder)
	accountHash := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(account)))))
	if opts.Cursor == "" {
		return pollCursor{Version: 1, Account: accountHash, Folder: folder, Next: 1}, nil
	}
	if len(opts.Cursor) > 4096 {
		return pollCursor{}, output.Validation("invalid_cursor", "invalid mail cursor", nil)
	}
	var cursor pollCursor
	raw, err := base64.RawURLEncoding.DecodeString(opts.Cursor)
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Version != 1 || cursor.Account != accountHash || cursor.Folder != folder || cursor.Next < 1 || cursor.Boundary < cursor.Next || cursor.Boundary > 1<<32 || cursor.Validity == 0 {
		return pollCursor{}, output.Validation("invalid_cursor", "cursor is invalid or belongs to another account or folder", nil)
	}
	return cursor, nil
}

func (cursor pollCursor) encode() string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// PollMessages returns ascending UIDs from a fixed UIDNEXT snapshot. An empty
// cursor starts with existing mail. A completed cursor starts a new snapshot.
func (c *IMAPClient) PollMessages(account string, opts PollOptions) (PollResult, error) {
	result := PollResult{Messages: []MessageSummary{}}
	cursor, err := parsePollCursor(account, opts)
	if err != nil {
		return result, err
	}
	if opts.Limit == 0 {
		opts.Limit = 100
	}
	folder := cursor.Folder
	resp, err := c.command("SELECT %s", quoteMailbox(folder))
	if err != nil {
		return result, pollRemote(err, "imap_select_failed", "failed to select mail folder")
	}
	c.selected = folder
	var validity, next uint64
	for _, line := range resp.Lines {
		for _, m := range uidStatePattern.FindAllStringSubmatch(line, -1) {
			n, e := strconv.ParseUint(m[2], 10, 32)
			if e != nil || n == 0 {
				return result, output.Remote("invalid_mailbox_state", "invalid mailbox UID state", nil)
			}
			if strings.EqualFold(m[1], "UIDVALIDITY") {
				validity = n
			} else {
				next = n
			}
		}
	}
	if validity == 0 || next == 0 {
		return result, output.Remote("missing_mailbox_state", "server did not provide UIDVALIDITY and UIDNEXT", nil)
	}
	if cursor.Validity != 0 && cursor.Validity != validity {
		return result, output.Remote("mailbox_reset", "mailbox UIDVALIDITY changed; discard cursor and restart explicitly", nil)
	}
	cursor.Validity = validity
	if opts.StartNow {
		cursor.Next = next
		cursor.Boundary = next
	}
	if cursor.Boundary == 0 || cursor.Next == cursor.Boundary {
		cursor.Boundary = next
	}
	if next < cursor.Boundary || cursor.Next > cursor.Boundary {
		return result, output.Remote("invalid_mailbox_state", "mailbox UIDNEXT moved backwards", nil)
	}
	if cursor.Next < cursor.Boundary {
		// Use a closed interval and filter returned UIDs: n:* includes the highest
		// message even when n is greater than the highest UID.
		found, err := c.pollSearchUIDs(fmt.Sprintf("%d:%d", cursor.Next, cursor.Boundary-1))
		if err != nil {
			return result, err
		}
		ids := found[:0]
		seen := map[uint64]bool{}
		for _, uid := range found {
			if uid >= cursor.Next && uid < cursor.Boundary && !seen[uid] {
				ids = append(ids, uid)
				seen[uid] = true
			}
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		result.HasMore = len(ids) > opts.Limit
		if result.HasMore {
			ids = ids[:opts.Limit]
		}
		idStrings := make([]string, len(ids))
		for i, uid := range ids {
			idStrings[i] = strconv.FormatUint(uid, 10)
		}
		msgs, _, e := c.fetchByUID(folder, idStrings, FetchOptions{RawHeaders: opts.RawHeaders}, false, maxPollPageBytes)
		if e != nil {
			return PollResult{}, pollRemote(e, "imap_fetch_failed", "failed to fetch mail message")
		}
		var missing []string
		for i, uid := range ids {
			id := idStrings[i]
			if msg, ok := msgs[id]; ok {
				result.Messages = append(result.Messages, msg.MessageSummary)
			} else {
				missing = append(missing, id)
			}
			cursor.Next = uid + 1
		}
		// An expunge between SEARCH and FETCH can legitimately remove a message.
		if len(missing) > 0 {
			remaining, err := c.pollSearchUIDs(strings.Join(missing, ","))
			if err != nil {
				return PollResult{}, err
			}
			if len(remaining) > 0 {
				return PollResult{}, output.Remote("incomplete_fetch", "server omitted headers for a message that still exists", nil)
			}
		}
		if !result.HasMore {
			cursor.Next = cursor.Boundary
		}
	}
	// Recheck before returning any cursor: mailbox identity may change during
	// this page (for example following server failover). Force a new SELECT
	// even when this page already selected the mailbox.
	c.selected = ""
	final, err := c.command("SELECT %s", quoteMailbox(folder))
	if err != nil {
		return PollResult{}, pollRemote(err, "imap_select_failed", "failed to select mail folder")
	}
	finalValidity := uint64(0)
	for _, line := range final.Lines {
		for _, m := range uidStatePattern.FindAllStringSubmatch(line, -1) {
			if strings.EqualFold(m[1], "UIDVALIDITY") {
				finalValidity, _ = strconv.ParseUint(m[2], 10, 32)
			} else if n, err := strconv.ParseUint(m[2], 10, 32); err == nil {
				result.mailboxNext = n
			}
		}
	}
	if finalValidity != validity {
		return PollResult{}, output.Remote("mailbox_reset", "mailbox UIDVALIDITY changed while polling; discard cursor and restart explicitly", nil)
	}
	c.selected = folder
	result.cursor = cursor
	result.NextCursor = cursor.encode()
	return result, nil
}

func (c *IMAPClient) pollSearchUIDs(uidSet string) ([]uint64, error) {
	resp, err := c.command("UID SEARCH UID %s", uidSet)
	if err != nil {
		return nil, pollRemote(err, "imap_search_failed", "failed to search mail")
	}
	var ids []uint64
	found := false
	for _, line := range resp.Lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "*" || !strings.EqualFold(fields[1], "SEARCH") {
			continue
		}
		found = true
		for _, id := range fields[2:] {
			uid, err := strconv.ParseUint(id, 10, 32)
			if err != nil || uid == 0 {
				return nil, output.Remote("invalid_search", "invalid search UID", nil)
			}
			ids = append(ids, uid)
		}
	}
	if !found {
		return nil, output.Remote("invalid_search", "server omitted SEARCH result", nil)
	}
	return ids, nil
}

// pollRemote maps a protocol or deadline failure to exit 4. A caller-initiated
// cancellation stays unwrapped so it is distinct from a remote fault. Typed
// exit errors, including validation, are preserved.
func pollRemote(err error, code, message string) error {
	if errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var exit *output.ExitError
	if errors.As(err, &exit) {
		return err
	}
	return &imapFailure{output.Remote(code, message, err.Error()), err}
}
