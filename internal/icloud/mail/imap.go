package mail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net"
	netmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"github.com/aaronfaby/icloud-cli/internal/config"
	"github.com/aaronfaby/icloud-cli/internal/logging"
	"github.com/aaronfaby/icloud-cli/internal/output"
)

const (
	DefaultIMAPHost      = "imap.mail.me.com:993"
	DefaultTrash         = "Trash"
	DefaultArchive       = "Archive"
	maxIMAPLineBytes     = 1 << 20
	maxIMAPResponseBytes = 64 << 20
	maxIMAPResponseLines = 100000
)

type IMAPClient struct {
	conn       net.Conn
	r          *bufio.Reader
	w          *bufio.Writer
	tag        int
	ctx        context.Context
	cancel     context.CancelFunc
	stopCancel func() bool
	selected   string
	trashName  string
	trashKnown bool
}

type imapResponse struct {
	Lines        []string
	Literals     []string
	LiteralAttrs []string
}

type imapFailure struct {
	*output.ExitError
	cause error
}

func (e *imapFailure) Unwrap() []error { return []error{e.ExitError, e.cause} }

func DialIMAP(ctx context.Context, cfg config.Config) (*IMAPClient, error) {
	ctx, cancel := context.WithTimeout(ctx, imapTimeout)
	c, err := dialIMAP(ctx, cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	c.cancel = cancel
	return c, nil
}

const imapTimeout = 30 * time.Second

func dialIMAP(ctx context.Context, cfg config.Config) (*IMAPClient, error) {
	start := time.Now()
	setup, cancel := context.WithTimeout(ctx, imapTimeout)
	defer cancel()
	logging.Info("imap_connect_start", "host", DefaultIMAPHost)
	dialer := &net.Dialer{Timeout: 20 * time.Second}
	tlsDialer := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: "imap.mail.me.com", MinVersion: tls.VersionTLS12}}
	conn, err := tlsDialer.DialContext(setup, "tcp", DefaultIMAPHost)
	if err != nil {
		logging.Error("imap_connect_failed", "host", DefaultIMAPHost, "duration_ms", time.Since(start).Milliseconds(), "error", err.Error())
		return nil, &imapFailure{output.Remote("imap_connect_failed", "failed to connect to iCloud IMAP", err.Error()), err}
	}
	c := &IMAPClient{conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn), ctx: ctx}
	c.stopCancel = context.AfterFunc(ctx, func() { _ = conn.Close() })
	deadline, _ := setup.Deadline()
	err = conn.SetDeadline(deadline)
	var greeting string
	if err == nil {
		greeting, err = c.readIMAPLine()
	}
	if err != nil {
		_ = c.Close()
		logging.Error("imap_greeting_failed", "host", DefaultIMAPHost, "duration_ms", time.Since(start).Milliseconds(), "error", err.Error())
		return nil, &imapFailure{output.Remote("imap_greeting_failed", "failed to read iCloud IMAP greeting", err.Error()), err}
	}
	if !strings.HasPrefix(strings.ToUpper(greeting), "* OK ") && !strings.EqualFold(strings.TrimSpace(greeting), "* OK") {
		_ = c.Close()
		return nil, output.Remote("imap_greeting_failed", "unexpected iCloud IMAP greeting", nil)
	}
	if err := c.Login(setup, cfg.AppleID, cfg.AppPassword); err != nil {
		_ = c.Close()
		return nil, err
	}
	logging.Info("imap_connect_success", "host", DefaultIMAPHost, "duration_ms", time.Since(start).Milliseconds())
	return c, nil
}

func (c *IMAPClient) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	// Closing the transport needs no round trip and cannot hang on a stalled LOGOUT.
	if c.stopCancel != nil {
		c.stopCancel()
	}
	if c.cancel != nil {
		c.cancel()
	}
	logging.Info("imap_close")
	return c.conn.Close()
}

func (c *IMAPClient) Login(ctx context.Context, appleID, appPassword string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.conn.SetDeadline(deadline); err != nil {
			return err
		}
	}
	start := time.Now()
	_, err := c.command("LOGIN %s %s", quote(appleID), quote(appPassword))
	if err != nil {
		logging.Warn("imap_login_failed", "duration_ms", time.Since(start).Milliseconds())
		return &imapFailure{output.Auth("imap_login_failed", "iCloud IMAP login failed", err.Error()), err}
	}
	logging.Info("imap_login_success", "duration_ms", time.Since(start).Milliseconds())
	return nil
}

func (c *IMAPClient) ListFolders() ([]Folder, error) {
	resp, err := c.command(`LIST "" "*"`)
	if err != nil {
		return nil, output.Remote("imap_list_failed", "failed to list mail folders", err.Error())
	}
	var folders []Folder
	literalIndex := 0
	for _, line := range resp.Lines {
		var literals []string
		if _, ok, _ := literalSize(line); ok && literalIndex < len(resp.Literals) {
			literals = resp.Literals[literalIndex : literalIndex+1]
			literalIndex++
		}
		if !strings.HasPrefix(strings.ToUpper(line), "* LIST ") {
			continue
		}
		folder := parseFolder(line, literals...)
		if folder.Name == "" {
			return nil, output.Remote("imap_list_failed", "invalid IMAP LIST response", nil)
		}
		folders = append(folders, folder)
	}
	logging.Info("imap_folders_listed", "count", len(folders))
	return folders, nil
}

func (c *IMAPClient) AppendMessage(folder string, flags []string, date time.Time, msg []byte) error {
	if strings.TrimSpace(folder) == "" {
		return output.Validation("missing_folder", "folder is required", nil)
	}
	for _, flag := range flags {
		if err := validateIMAPFlag(flag); err != nil {
			return err
		}
	}
	flagsPart := ""
	if len(flags) > 0 {
		flagsPart = " (" + strings.Join(flags, " ") + ")"
	}
	datePart := ""
	if !date.IsZero() {
		datePart = " " + quote(date.Format("02-Jan-2006 15:04:05 -0700"))
	}
	msg = ensureCRLF(msg)
	_, err := c.commandLiteral("APPEND %s%s%s {%d}", msg, quoteMailbox(folder), flagsPart, datePart, len(msg))
	if err != nil {
		logging.Error("imap_append_failed", "folder", folder, "bytes", len(msg), "error", err.Error())
		return output.Remote("imap_append_failed", "failed to append mail message", err.Error())
	}
	logging.Info("imap_message_appended", "folder", folder, "bytes", len(msg), "flag_count", len(flags))
	return nil
}

func (c *IMAPClient) CreateFolder(name string) error {
	if strings.TrimSpace(name) == "" {
		return output.Validation("missing_folder_name", "folder name is required", nil)
	}
	_, err := c.command("CREATE %s", quoteMailbox(name))
	if err != nil {
		logging.Error("imap_create_folder_failed", "error", err.Error())
		return output.Remote("imap_create_folder_failed", "failed to create mail folder", err.Error())
	}
	logging.Info("imap_folder_created")
	return nil
}

func (c *IMAPClient) RenameFolder(folder, name string) error {
	if strings.TrimSpace(folder) == "" || strings.TrimSpace(name) == "" {
		return output.Validation("missing_folder_name", "source and destination folder names are required", nil)
	}
	_, err := c.command("RENAME %s %s", quoteMailbox(folder), quoteMailbox(name))
	if err != nil {
		logging.Error("imap_rename_folder_failed", "error", err.Error())
		return output.Remote("imap_rename_folder_failed", "failed to rename mail folder", err.Error())
	}
	c.selected = ""
	logging.Info("imap_folder_renamed")
	return nil
}

func (c *IMAPClient) DeleteFolder(folder string) error {
	if strings.TrimSpace(folder) == "" {
		return output.Validation("missing_folder", "folder is required", nil)
	}
	_, err := c.command("DELETE %s", quoteMailbox(folder))
	if err != nil {
		logging.Error("imap_delete_folder_failed", "error", err.Error())
		return output.Remote("imap_delete_folder_failed", "failed to delete mail folder", err.Error())
	}
	c.selected = ""
	logging.Info("imap_folder_deleted")
	return nil
}

func (c *IMAPClient) ListMessages(folder string, limit int) ([]MessageSummary, error) {
	return c.ListMessagesWithOptions(MessageListOptions{Folder: folder, Limit: limit})
}

func (c *IMAPClient) ListMessagesWithOptions(opts MessageListOptions) ([]MessageSummary, error) {
	if opts.Limit < 1 || opts.Limit > 1000 {
		return nil, output.Validation("invalid_limit", "message list limit must be between 1 and 1000", nil)
	}
	folder := defaultFolder(opts.Folder)
	var ids []string
	var err error
	if !isASCII(opts.From) {
		from := strings.TrimSpace(opts.From)
		filters := opts
		filters.From = ""
		ids, err = c.search(folder, buildSearchCriteria(filters)+" FROM", &from)
	} else {
		ids, err = c.Search(folder, buildSearchCriteria(opts))
	}
	if err != nil {
		return nil, err
	}
	if len(ids) > opts.Limit {
		ids = ids[len(ids)-opts.Limit:]
	}
	ordered := make([]string, len(ids))
	for i := range ids {
		ordered[i] = ids[len(ids)-1-i]
	}
	msgs, _, err := c.fetchByUID(folder, ordered, FetchOptions{RawHeaders: opts.RawHeaders}, true, 0)
	if err != nil {
		return nil, err
	}
	out := make([]MessageSummary, 0, len(ordered))
	for _, id := range ordered {
		out = append(out, msgs[id].MessageSummary)
	}
	return out, nil
}

func (c *IMAPClient) Search(folder, query string) ([]string, error) {
	if err := validateIMAPLine(query); err != nil {
		return nil, err
	}
	criteria := strings.TrimSpace(query)
	if criteria == "" {
		criteria = "ALL"
	} else if !looksLikeIMAPCriteria(criteria) {
		if !isASCII(criteria) {
			return c.search(defaultFolder(folder), "TEXT", &criteria)
		}
		criteria = "TEXT " + quote(criteria)
	}
	if !isASCII(criteria) {
		return nil, output.Validation("unsupported_search_charset", "non-ASCII raw IMAP criteria are unsupported; use plain-text search or the --from list filter", nil)
	}
	return c.search(defaultFolder(folder), criteria, nil)
}

func (c *IMAPClient) search(folder, criteria string, literal *string) ([]string, error) {
	if err := validateIMAPLine(criteria); err != nil {
		return nil, err
	}
	if literal != nil {
		if err := validateIMAPLine(*literal); err != nil {
			return nil, err
		}
	}
	// command() cannot complete a literal handshake. A raw {n} marker would
	// leave the server waiting and desynchronize the session.
	if literal == nil && containsIMAPLiteral(criteria) {
		return nil, output.Validation("unsupported_search_literal", "raw IMAP search criteria cannot include a literal; quote the text or use a plain-text query", nil)
	}
	if err := c.selectFolder(folder); err != nil {
		return nil, err
	}
	var resp imapResponse
	var err error
	if literal != nil {
		resp, err = c.commandLiteral("UID SEARCH CHARSET UTF-8 %s {%d}", []byte(*literal), criteria, len(*literal))
	} else {
		resp, err = c.command("UID SEARCH %s", criteria)
	}
	if err != nil {
		logging.Error("imap_search_failed", "folder", folder, "error", err.Error())
		return nil, output.Remote("imap_search_failed", "failed to search mail", err.Error())
	}
	for _, line := range resp.Lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "*" && strings.EqualFold(fields[1], "SEARCH") {
			ids := parseSearch(line)
			logging.Info("imap_search_completed", "folder", folder, "count", len(ids))
			return ids, nil
		}
	}
	logging.Info("imap_search_completed", "folder", folder, "count", 0)
	return nil, nil
}

func (c *IMAPClient) FetchMessage(folder, id string, includeRaw bool) (Message, error) {
	return c.FetchMessageWithOptions(folder, id, FetchOptions{IncludeRaw: includeRaw})
}

func (c *IMAPClient) FetchMessageWithOptions(folder, id string, opts FetchOptions) (Message, error) {
	id, err := validateUID(id)
	if err != nil {
		return Message{}, err
	}
	folder = defaultFolder(folder)
	msgs, _, err := c.fetchByUID(folder, []string{id}, opts, true, 0)
	if err != nil {
		return Message{}, err
	}
	return msgs[id], nil
}

func (c *IMAPClient) FetchAttachment(folder, id string, attachmentID string) (Attachment, error) {
	if strings.TrimSpace(attachmentID) == "" {
		return Attachment{}, output.Validation("missing_attachment_id", "attachment id is required", nil)
	}
	msg, err := c.FetchMessageWithOptions(folder, id, FetchOptions{IncludeRaw: true, SkipBodyCopy: true})
	if err != nil {
		return Attachment{}, err
	}
	attachment, ok, err := attachmentWithContent(msg.Raw, attachmentID)
	if err != nil {
		return Attachment{}, output.Remote("message_parse_failed", "failed to parse mail message", err.Error())
	}
	if !ok {
		return Attachment{}, output.Validation("attachment_not_found", "attachment id was not found", map[string]string{"attachment": attachmentID})
	}
	return attachment, nil
}

func wantsFullMessage(opts FetchOptions) bool {
	return opts.IncludeRaw || opts.BodyMode != "" || opts.IncludeAttachments
}

func (c *IMAPClient) Move(folder, id, toFolder string) error {
	id, err := validateUID(id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(toFolder) == "" {
		return output.Validation("missing_destination_folder", "destination folder is required", nil)
	}
	if err := c.selectFolder(defaultFolder(folder)); err != nil {
		return err
	}
	_, err = c.command("UID MOVE %s %s", id, quoteMailbox(toFolder))
	if err == nil {
		logging.Info("imap_message_moved", "folder", folder, "id", id)
		return nil
	}
	if _, copyErr := c.command("UID COPY %s %s", id, quoteMailbox(toFolder)); copyErr != nil {
		logging.Error("imap_move_failed", "folder", folder, "id", id, "error", err.Error())
		return output.Remote("imap_move_failed", "failed to move mail message", err.Error())
	}
	if _, storeErr := c.command(`UID STORE %s +FLAGS.SILENT (\Deleted)`, id); storeErr != nil {
		logging.Error("imap_move_cleanup_failed", "folder", folder, "id", id, "error", storeErr.Error())
		return output.Remote("imap_move_cleanup_failed", "message copied but source could not be marked deleted", storeErr.Error())
	}
	// Prefer UID EXPUNGE so only the target message is removed. Never fall back to
	// mailbox-wide EXPUNGE, which would permanently delete unrelated \Deleted mail.
	if _, expungeErr := c.command("UID EXPUNGE %s", id); expungeErr != nil {
		logging.Error("imap_move_expunge_failed", "folder", folder, "id", id, "error", expungeErr.Error())
		return output.Remote("imap_move_cleanup_failed", "message copied and marked deleted, but source could not be expunged (UIDPLUS required)", expungeErr.Error())
	}
	logging.Warn("imap_message_moved_with_copy_delete_fallback", "folder", folder, "id", id)
	return nil
}

func (c *IMAPClient) Copy(folder, id, toFolder string) error {
	id, err := validateUID(id)
	if err != nil {
		return err
	}
	if strings.TrimSpace(toFolder) == "" {
		return output.Validation("missing_destination_folder", "destination folder is required", nil)
	}
	if err := c.selectFolder(defaultFolder(folder)); err != nil {
		return err
	}
	if _, err := c.command("UID COPY %s %s", id, quoteMailbox(toFolder)); err != nil {
		logging.Error("imap_copy_failed", "folder", folder, "id", id, "error", err.Error())
		return output.Remote("imap_copy_failed", "failed to copy mail message", err.Error())
	}
	logging.Info("imap_message_copied", "folder", folder, "id", id)
	return nil
}

func (c *IMAPClient) Delete(folder, id, trashFolder string, permanent bool, dryRun bool) (MutationResult, error) {
	rawID := strings.TrimSpace(id)
	id, err := validateUID(id)
	if err != nil {
		return MutationResult{ID: rawID, OK: false, Error: err.Error()}, err
	}
	if dryRun {
		mode := "move_to_trash"
		if permanent {
			mode = "permanent_delete"
		}
		logging.Info("imap_delete_dry_run", "folder", folder, "id", id, "mode", mode)
		return MutationResult{ID: id, OK: true, Warning: "dry_run:" + mode}, nil
	}
	if !permanent {
		if strings.TrimSpace(trashFolder) == "" {
			trashFolder = DefaultTrash
		}
		trashFolder = c.trashFolder(trashFolder)
		if err := c.Move(folder, id, trashFolder); err != nil {
			return MutationResult{ID: id, OK: false, Error: err.Error()}, err
		}
		return MutationResult{ID: id, OK: true}, nil
	}
	if err := c.selectFolder(defaultFolder(folder)); err != nil {
		return MutationResult{ID: id, OK: false, Error: err.Error()}, err
	}
	if _, err := c.command(`UID STORE %s +FLAGS.SILENT (\Deleted)`, id); err != nil {
		logging.Error("imap_delete_failed", "folder", folder, "id", id, "error", err.Error())
		return MutationResult{ID: id, OK: false, Error: err.Error()}, output.Remote("imap_delete_failed", "failed to mark mail message deleted", err.Error())
	}
	if _, err := c.command("UID EXPUNGE %s", id); err == nil {
		logging.Info("imap_message_permanently_deleted", "folder", folder, "id", id)
		return MutationResult{ID: id, OK: true}, nil
	}
	// Do not fall back to mailbox-wide EXPUNGE: that permanently removes every
	// message already marked \Deleted in the selected folder.
	logging.Error("imap_uid_expunge_unsupported", "folder", folder, "id", id)
	err = output.Remote("imap_expunge_failed", "permanent delete requires UID EXPUNGE (UIDPLUS); message was marked deleted but not expunged to avoid removing unrelated mail", map[string]string{"id": id, "folder": folder})
	return MutationResult{ID: id, OK: false, Error: err.Error(), Warning: "message marked \\Deleted; mailbox-wide EXPUNGE was not used"}, err
}

func (c *IMAPClient) Archive(folder, id, archiveFolder string) error {
	if strings.TrimSpace(archiveFolder) == "" {
		archiveFolder = DefaultArchive
	}
	return c.Move(folder, id, archiveFolder)
}

func (c *IMAPClient) SetFlag(folder, id, flag string, enable bool) error {
	if err := validateIMAPFlag(flag); err != nil {
		return err
	}
	id, err := validateUID(id)
	if err != nil {
		return err
	}
	if err := c.selectFolder(defaultFolder(folder)); err != nil {
		return err
	}
	op := "+FLAGS.SILENT"
	if !enable {
		op = "-FLAGS.SILENT"
	}
	if _, err := c.command("UID STORE %s %s (%s)", id, op, flag); err != nil {
		logging.Error("imap_flag_failed", "folder", folder, "id", id, "flag", flag, "enable", enable, "error", err.Error())
		return output.Remote("imap_flag_failed", "failed to update mail flags", err.Error())
	}
	logging.Info("imap_flag_updated", "folder", folder, "id", id, "flag", flag, "enable", enable)
	return nil
}

func (c *IMAPClient) selectFolder(folder string) error {
	folder = defaultFolder(folder)
	if c.selected == folder {
		return nil
	}
	if _, err := c.command("SELECT %s", quoteMailbox(folder)); err != nil {
		c.selected = ""
		logging.Error("imap_select_failed", "folder", folder, "error", err.Error())
		return output.Remote("imap_select_failed", "failed to select mail folder", err.Error())
	}
	c.selected = folder
	logging.Info("imap_folder_selected", "folder", folder)
	return nil
}

func (c *IMAPClient) trashFolder(requested string) string {
	if !shouldDiscoverTrashFolder(requested) {
		return requested
	}
	if c.trashKnown {
		return c.trashName
	}
	c.trashKnown = true
	folders, err := c.ListFolders()
	if err != nil {
		if strings.TrimSpace(requested) == "" {
			c.trashName = DefaultTrash
		} else {
			c.trashName = requested
		}
		return c.trashName
	}
	c.trashName = chooseTrashFolder(folders, requested)
	return c.trashName
}

// fetchByUID selects the mailbox once and fetches headers or bodies in chunks.
// strict reports a missing UID as message_not_found. The byte count is the sum of returned literals.
func (c *IMAPClient) fetchByUID(folder string, ids []string, opts FetchOptions, strict bool, budget int) (map[string]Message, int, error) {
	out := map[string]Message{}
	if len(ids) == 0 {
		return out, 0, nil
	}
	folder = defaultFolder(folder)
	if c.selected != folder {
		if err := c.selectFolder(folder); err != nil {
			return nil, 0, err
		}
	}
	const chunk = 100
	item := "BODY.PEEK[HEADER]"
	if wantsFullMessage(opts) {
		item = "BODY.PEEK[]"
	}
	pageBytes := 0
	for start := 0; start < len(ids); start += chunk {
		end := start + chunk
		if end > len(ids) {
			end = len(ids)
		}
		part := ids[start:end]
		resp, err := c.command("UID FETCH %s (UID FLAGS INTERNALDATE RFC822.SIZE %s)", strings.Join(part, ","), item)
		if err != nil {
			logging.Error("imap_fetch_failed", "folder", folder, "count", len(part), "include_raw", opts.IncludeRaw, "error", err.Error())
			return nil, pageBytes, pollRemote(err, "imap_fetch_failed", "failed to fetch mail message")
		}
		tag := fmt.Sprintf("A%04d", c.tag)
		merged, order := mergeFetchGroups(fetchGroups(resp, tag))
		wanted := make(map[string]struct{}, len(part))
		for _, id := range part {
			wanted[id] = struct{}{}
		}
		for _, id := range order {
			if _, ok := wanted[id]; !ok {
				continue
			}
			group := merged[id]
			if !linesHaveRequestedBody(group.Lines, opts) {
				continue
			}
			added := 0
			for _, literal := range group.Literals {
				added += len(literal)
			}
			if budget > 0 && pageBytes+added > budget {
				return nil, pageBytes + added, output.Remote("poll_page_limit", "poll header page exceeds 32 MiB; retry with a smaller limit", nil)
			}
			pageBytes += added
			msg, err := completeMessage(parseFetch(folder, id, group, opts), bodyLiteral(group), opts)
			if err != nil {
				return nil, pageBytes, err
			}
			out[id] = msg
			logging.Info("imap_message_fetched", "folder", folder, "id", id, "include_raw", opts.IncludeRaw, "body_mode", opts.BodyMode, "include_attachments", opts.IncludeAttachments, "raw_bytes", len(msg.Raw), "body_bytes", len(msg.Body))
		}
	}
	if strict {
		for _, id := range ids {
			if _, ok := out[id]; !ok {
				return nil, pageBytes, output.Remote("message_not_found", "mail message was not found", map[string]string{"id": id})
			}
		}
	}
	return out, pageBytes, nil
}

func completeMessage(msg Message, raw string, opts FetchOptions) (Message, error) {
	if raw == "" {
		return msg, nil
	}
	if opts.IncludeRaw {
		msg.Raw = raw
		parsed, err := netmail.ReadMessage(strings.NewReader(raw))
		if err == nil {
			msg.Headers = map[string][]string(parsed.Header)
			applyHeaders(&msg.MessageSummary, parsed.Header, opts.RawHeaders)
			if opts.BodyMode == "" && !opts.SkipBodyCopy {
				body, _ := io.ReadAll(io.LimitReader(parsed.Body, int64(maxMessageBytes)))
				msg.Body = string(body)
			}
		}
	}
	if opts.BodyMode != "" || opts.IncludeAttachments {
		content, err := parseMessageContent(raw)
		if err != nil {
			return Message{}, output.Remote("message_parse_failed", "failed to parse mail message", err.Error())
		}
		switch opts.BodyMode {
		case "text":
			msg.Body = content.Text
		case "html":
			msg.HTML = content.HTML
		}
		if opts.IncludeAttachments {
			msg.Attachments = content.Attachments
		}
	}
	return msg, nil
}

func (c *IMAPClient) command(format string, args ...any) (imapResponse, error) {
	line := fmt.Sprintf(format, args...)
	if err := validateIMAPLine(line); err != nil {
		return imapResponse{}, err
	}
	if containsIMAPLiteral(line) {
		return imapResponse{}, output.Validation("unsupported_imap_literal", "IMAP command cannot include a literal", nil)
	}
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return imapResponse{}, err
		}
	}
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	if _, err := fmt.Fprintf(c.w, "%s %s\r\n", tag, line); err != nil {
		c.selected = ""
		return imapResponse{}, err
	}
	if err := c.w.Flush(); err != nil {
		c.selected = ""
		return imapResponse{}, err
	}
	resp, err := c.readUntilTag(tag)
	if err != nil {
		c.selected = ""
		logging.Error("imap_command_failed", "command", imapCommandName(line), "error", err.Error())
		return resp, err
	}
	if len(resp.Lines) == 0 {
		c.selected = ""
		logging.Error("imap_command_empty_response", "command", imapCommandName(line))
		return resp, fmt.Errorf("empty IMAP response")
	}
	last := resp.Lines[len(resp.Lines)-1]
	if fields := strings.Fields(last); len(fields) < 2 || fields[0] != tag || !strings.EqualFold(fields[1], "OK") {
		c.selected = ""
		logging.Warn("imap_command_rejected", "command", imapCommandName(line), "line_count", len(resp.Lines), "literal_count", len(resp.Literals))
		return resp, fmt.Errorf("IMAP %s rejected by server", imapCommandName(line))
	}
	logging.Info("imap_command_ok", "command", imapCommandName(line), "line_count", len(resp.Lines), "literal_count", len(resp.Literals))
	return resp, nil
}

func (c *IMAPClient) commandLiteral(format string, literal []byte, args ...any) (imapResponse, error) {
	line := fmt.Sprintf(format, args...)
	if err := validateIMAPLine(line); err != nil {
		return imapResponse{}, err
	}
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return imapResponse{}, err
		}
	}
	c.tag++
	tag := fmt.Sprintf("A%04d", c.tag)
	fail := func(resp imapResponse, err error) (imapResponse, error) {
		c.selected = ""
		return resp, err
	}
	if _, err := fmt.Fprintf(c.w, "%s %s\r\n", tag, line); err != nil {
		return fail(imapResponse{}, err)
	}
	if err := c.w.Flush(); err != nil {
		return fail(imapResponse{}, err)
	}
	pendingBytes, pendingLines := 0, 0
	for {
		continuation, err := c.readIMAPLine()
		if err != nil {
			return fail(imapResponse{}, err)
		}
		pendingBytes += len(continuation)
		pendingLines++
		if pendingBytes > maxIMAPResponseBytes || pendingLines > maxIMAPResponseLines {
			_ = c.Close()
			return fail(imapResponse{}, fmt.Errorf("IMAP continuation response exceeds size limit"))
		}
		if strings.HasPrefix(continuation, "+") {
			break
		}
		if strings.HasPrefix(continuation, "* ") && !strings.HasPrefix(strings.ToUpper(continuation), "* BYE") {
			continue
		}
		return fail(imapResponse{}, fmt.Errorf("IMAP literal rejected by server"))
	}
	if _, err := c.w.Write(literal); err != nil {
		return fail(imapResponse{}, err)
	}
	if _, err := c.w.WriteString("\r\n"); err != nil {
		return fail(imapResponse{}, err)
	}
	if err := c.w.Flush(); err != nil {
		return fail(imapResponse{}, err)
	}
	resp, err := c.readUntilTag(tag)
	if err != nil {
		logging.Error("imap_literal_command_failed", "command", imapCommandName(line), "error", err.Error())
		return fail(resp, err)
	}
	if len(resp.Lines) == 0 {
		logging.Error("imap_literal_command_empty_response", "command", imapCommandName(line))
		return fail(resp, fmt.Errorf("empty IMAP response"))
	}
	last := resp.Lines[len(resp.Lines)-1]
	if fields := strings.Fields(last); len(fields) < 2 || fields[0] != tag || !strings.EqualFold(fields[1], "OK") {
		logging.Warn("imap_literal_command_rejected", "command", imapCommandName(line), "line_count", len(resp.Lines), "literal_count", len(resp.Literals))
		return fail(resp, fmt.Errorf("IMAP %s rejected by server", imapCommandName(line)))
	}
	logging.Info("imap_literal_command_ok", "command", imapCommandName(line), "line_count", len(resp.Lines), "literal_count", len(resp.Literals), "literal_bytes", len(literal))
	return resp, nil
}

func imapCommandName(line string) string {
	fields := strings.Fields(logging.SanitizedIMAPCommand(line))
	if len(fields) == 0 {
		return ""
	}
	if strings.EqualFold(fields[0], "UID") && len(fields) > 1 {
		return "UID " + strings.ToUpper(fields[1])
	}
	return strings.ToUpper(fields[0])
}

func (c *IMAPClient) readIMAPLine() (string, error) {
	var line strings.Builder
	for {
		fragment, err := c.r.ReadSlice('\n')
		if line.Len()+len(fragment) > maxIMAPLineBytes {
			_ = c.Close()
			return "", fmt.Errorf("IMAP response line exceeds 1 MiB")
		}
		line.Write(fragment)
		if err != bufio.ErrBufferFull {
			return line.String(), err
		}
	}
}

func (c *IMAPClient) readUntilTag(tag string) (imapResponse, error) {
	resp := imapResponse{}
	total := 0
	for {
		line, err := c.readIMAPLine()
		if err != nil {
			return resp, err
		}
		total += len(line)
		if total > maxIMAPResponseBytes || len(resp.Lines) >= maxIMAPResponseLines {
			_ = c.Close()
			return resp, fmt.Errorf("IMAP response exceeds size limit")
		}
		line = strings.TrimRight(line, "\r\n")
		resp.Lines = append(resp.Lines, line)
		if strings.HasPrefix(line, tag+" ") {
			return resp, nil
		}
		if len(line) >= 5 && strings.EqualFold(line[:5], "* BYE") && (len(line) == 5 || line[5] == ' ') {
			return resp, io.ErrUnexpectedEOF
		}
		n, literal, invalid := literalSize(line)
		if invalid {
			_ = c.Close()
			return resp, fmt.Errorf("invalid IMAP literal size")
		}
		if literal {
			if n > maxMessageBytes || n > maxIMAPResponseBytes-total {
				_ = c.Close()
				return resp, fmt.Errorf("IMAP literal or response exceeds size limit")
			}
			total += n
			var data strings.Builder
			data.Grow(n)
			if _, err := io.CopyN(&data, c.r, int64(n)); err != nil {
				return resp, err
			}
			// Keep literals only in Literals — never in Lines. Message bodies can
			// contain substrings like "FLAGS (" that would confuse protocol parsers.
			resp.Literals = append(resp.Literals, data.String())
			resp.LiteralAttrs = append(resp.LiteralAttrs, literalAttribute(line))
		}
	}
}

func validateIMAPLine(line string) error {
	if strings.ContainsAny(line, "\r\n\x00") || !utf8.ValidString(line) {
		return output.Validation("invalid_imap_command", "IMAP command values cannot contain NUL, line breaks, or invalid UTF-8", nil)
	}
	return nil
}

// containsIMAPLiteral reports an unquoted {n} or {n+} marker. command() sends
// one line and then reads; it never writes the octets a literal promises.
func containsIMAPLiteral(s string) bool {
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inQuote && i+1 < len(s) {
				i++
			}
		case '"':
			inQuote = !inQuote
		case '{':
			if inQuote {
				continue
			}
			j := i + 1
			if j >= len(s) || s[j] < '0' || s[j] > '9' {
				continue
			}
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if j < len(s) && s[j] == '+' {
				j++
			}
			if j < len(s) && s[j] == '}' {
				return true
			}
		}
	}
	return false
}

func quoteMailbox(name string) string {
	// Leave invalid input visible to the shared command validator; never encode it away.
	if validateIMAPLine(name) != nil {
		return quote(name)
	}
	return quote(encodeModifiedUTF7(name))
}

func encodeModifiedUTF7(name string) string {
	var out strings.Builder
	var nonASCII []rune
	flush := func() {
		if len(nonASCII) == 0 {
			return
		}
		var data []byte
		for _, word := range utf16.Encode(nonASCII) {
			data = append(data, byte(word>>8), byte(word))
		}
		out.WriteByte('&')
		out.WriteString(strings.ReplaceAll(base64.RawStdEncoding.EncodeToString(data), "/", ","))
		out.WriteByte('-')
		nonASCII = nonASCII[:0]
	}
	for _, r := range name {
		if r >= 0x20 && r <= 0x7e {
			flush()
			if r == '&' {
				out.WriteString("&-")
			} else {
				out.WriteRune(r)
			}
		} else {
			nonASCII = append(nonASCII, r)
		}
	}
	flush()
	return out.String()
}

func validateIMAPFlag(flag string) error {
	atom := strings.TrimPrefix(flag, `\`)
	if atom == "" {
		return output.Validation("invalid_flag", "IMAP flag must be a single atom", nil)
	}
	for _, r := range atom {
		if r <= 0x20 || r >= 0x7f || strings.ContainsRune(`(){%*"\]`, r) {
			return output.Validation("invalid_flag", "IMAP flag must be a single atom", nil)
		}
	}
	return nil
}

func quote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

// literalSize reports a trailing IMAP literal.
// invalid is set only for numeric, signed, or overflowing {n} syntax.
// Free-form text such as {12ms} is neither a literal nor invalid.
func literalSize(line string) (size int, isLiteral bool, invalid bool) {
	start := strings.LastIndex(line, "{")
	if start < 0 || !strings.HasSuffix(line, "}") {
		return 0, false, false
	}
	body := line[start+1 : len(line)-1]
	if body == "" {
		return 0, false, false
	}
	nonsync := false
	if strings.HasSuffix(body, "+") {
		nonsync = true
		body = body[:len(body)-1]
		if body == "" {
			return 0, false, false
		}
	}
	signed := body[0] == '+' || body[0] == '-'
	digits := body
	if signed {
		digits = body[1:]
	}
	if digits == "" {
		return 0, false, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false, false
		}
	}
	if signed || nonsync {
		return 0, false, true
	}
	n, err := strconv.ParseUint(digits, 10, 31)
	if err != nil {
		return 0, false, true
	}
	return int(n), true, false
}

func literalAttribute(line string) string {
	start := strings.LastIndex(line, "{")
	if start < 0 {
		return ""
	}
	head := strings.TrimSpace(line[:start])
	if head == "" {
		return ""
	}
	fields := strings.Fields(head)
	return strings.TrimLeft(fields[len(fields)-1], "(")
}

func parseFolder(line string, literals ...string) Folder {
	f := Folder{Flags: parseParen(line)}
	end := strings.IndexByte(line, ')')
	if end < 0 {
		return f
	}
	delimiter, rest, ok := imapString(line[end+1:], &literals)
	if !ok {
		return f
	}
	if token := strings.Fields(line[end+1:]); len(token) > 0 && !strings.EqualFold(token[0], "NIL") {
		f.Delimiter = delimiter
	}
	name, _, ok := imapString(rest, &literals)
	if ok {
		f.Name = decodeModifiedUTF7(name)
	}
	return f
}

// imapString reads a quoted string, literal, or atom without losing its boundary.
func imapString(s string, literals *[]string) (string, string, bool) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' {
		var value strings.Builder
		for i := 1; i < len(s); i++ {
			if s[i] == '"' {
				return value.String(), s[i+1:], true
			}
			if s[i] == '\\' {
				i++
				if i == len(s) {
					break
				}
			}
			value.WriteByte(s[i])
		}
		return "", "", false
	}
	if _, ok, _ := literalSize(s); ok {
		if len(*literals) == 0 {
			return "", "", false
		}
		value := (*literals)[0]
		*literals = (*literals)[1:]
		return value, "", true
	}
	end := strings.IndexAny(s, " \t")
	if end < 0 {
		return s, "", true
	}
	return s[:end], s[end:], true
}

func parseSearch(line string) []string {
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return nil
	}
	parts = parts[2:]
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if id, err := validateUID(p); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// IMAP attributes are name/value pairs. Parenthesized flags and quoted strings
// are single values, so their contents cannot masquerade as UID or size metadata.
func imapToken(s string) (string, string, bool) {
	s = strings.TrimLeft(s, " \t\r\n")
	if s == "" || s[0] == ')' {
		return "", s, false
	}
	paren, bracket := 0, 0
	bodySection := strings.HasPrefix(strings.ToUpper(s), "BODY[")
	quoted, escaped := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quoted {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				quoted = false
			}
			continue
		}
		switch ch {
		case '"':
			quoted = true
		case '[':
			if bodySection {
				bracket++
			}
		case ']':
			if bodySection {
				bracket--
			}
		case '(':
			paren++
		case ')':
			if paren == 0 && bracket == 0 {
				return s[:i], s[i:], i > 0
			}
			paren--
		case ' ', '\t', '\r', '\n':
			if paren == 0 && bracket == 0 {
				return s[:i], s[i:], true
			}
		}
		if paren < 0 || bracket < 0 {
			return "", s, false
		}
	}
	return s, "", !quoted && paren == 0 && bracket == 0
}

func fetchAttributes(lines []string) map[string]string {
	attrs := map[string]string{}
	protocol := strings.Join(lines, " ")
	start := strings.IndexByte(protocol, '(')
	if start < 0 {
		return attrs
	}
	protocol = protocol[start+1:]
	for {
		name, rest, ok := imapToken(protocol)
		if !ok {
			break
		}
		value, rest, ok := imapToken(rest)
		if !ok {
			break
		}
		attrs[strings.ToUpper(name)] = value
		protocol = rest
	}
	return attrs
}

func fetchAttributeGroups(lines []string) []map[string]string {
	var groups []map[string]string
	var current []string
	for _, line := range lines {
		if strings.HasPrefix(line, "* ") && len(current) > 0 {
			groups = append(groups, fetchAttributes(current))
			current = nil
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		groups = append(groups, fetchAttributes(current))
	}
	return groups
}

func isTaggedCompletion(fields []string, tag string) bool {
	if tag == "" || len(fields) < 2 || fields[0] != tag {
		return false
	}
	switch strings.ToUpper(fields[1]) {
	case "OK", "NO", "BAD":
		return true
	default:
		return false
	}
}

func mergeFetchGroups(groups []imapResponse) (map[string]imapResponse, []string) {
	merged := map[string]imapResponse{}
	var order []string
	for _, group := range groups {
		id := fetchAttributes(group.Lines)["UID"]
		if id == "" {
			continue
		}
		current, ok := merged[id]
		if !ok {
			merged[id] = group
			order = append(order, id)
			continue
		}
		current.Lines = append(current.Lines, group.Lines...)
		current.Literals = append(current.Literals, group.Literals...)
		current.LiteralAttrs = append(current.LiteralAttrs, group.LiteralAttrs...)
		merged[id] = current
	}
	return merged, order
}

// linesHaveRequestedBody reports whether any FETCH in the response carries the requested body section.
func linesHaveRequestedBody(lines []string, opts FetchOptions) bool {
	full, header := false, false
	for _, attrs := range fetchAttributeGroups(lines) {
		if _, ok := attrs["BODY[]"]; ok {
			full = true
		}
		if _, ok := attrs["BODY[HEADER]"]; ok {
			header = true
		}
	}
	if wantsFullMessage(opts) {
		return full
	}
	return full || header
}

// fetchGroups splits a FETCH response into one group per untagged FETCH.
// A tagged completion line closes the response and is not part of a group.
// Continuation lines are closed only when they carry the command tag, so a
// line whose second token happens to be OK/NO/BAD stays in the group.
func fetchGroups(resp imapResponse, tag string) []imapResponse {
	var groups []imapResponse
	var current imapResponse
	literalIndex := 0
	finish := func() {
		if len(current.Lines) > 0 {
			groups = append(groups, current)
		}
		current = imapResponse{}
	}
	for _, line := range resp.Lines {
		fields := strings.Fields(line)
		untagged := len(fields) > 0 && fields[0] == "*"
		tagged := isTaggedCompletion(fields, tag)
		if untagged || tagged {
			finish()
		}
		if tagged {
			continue
		}
		if untagged && len(fields) >= 3 && strings.EqualFold(fields[2], "FETCH") || len(current.Lines) > 0 {
			current.Lines = append(current.Lines, line)
		}
		if _, ok, _ := literalSize(line); ok && literalIndex < len(resp.Literals) {
			if len(current.Lines) > 0 {
				current.Literals = append(current.Literals, resp.Literals[literalIndex])
				if literalIndex < len(resp.LiteralAttrs) {
					current.LiteralAttrs = append(current.LiteralAttrs, resp.LiteralAttrs[literalIndex])
				}
			}
			literalIndex++
		}
	}
	finish()
	return groups
}

func bodyLiteral(resp imapResponse) string {
	if len(resp.LiteralAttrs) == 0 {
		if len(resp.Literals) == 0 {
			return ""
		}
		return resp.Literals[len(resp.Literals)-1]
	}
	best, rank := -1, 3
	for i, attr := range resp.LiteralAttrs {
		name := strings.ToUpper(attr)
		score := 3
		switch {
		case name == "BODY[]":
			score = 0
		case strings.HasPrefix(name, "BODY[HEADER]"):
			score = 1
		case strings.HasPrefix(name, "BODY["):
			score = 2
		default:
			continue
		}
		if score < rank {
			best, rank = i, score
		}
	}
	if best >= 0 && best < len(resp.Literals) {
		return resp.Literals[best]
	}
	return ""
}

// requestedFetch groups each untagged FETCH with its continuations and literals.
// Unsolicited responses for other UIDs must never supply this message's metadata.
func requestedFetch(resp imapResponse, id, tag string) (imapResponse, bool) {
	var selected imapResponse
	found := false
	for _, group := range fetchGroups(resp, tag) {
		attrs := fetchAttributes(group.Lines)
		if attrs["UID"] != id {
			continue
		}
		_, full := attrs["BODY[]"]
		_, header := attrs["BODY[HEADER]"]
		found = found || full || header
		selected.Lines = append(selected.Lines, group.Lines...)
		selected.Literals = append(selected.Literals, group.Literals...)
		selected.LiteralAttrs = append(selected.LiteralAttrs, group.LiteralAttrs...)
	}
	return selected, found
}

func parseFetch(folder, id string, resp imapResponse, opts FetchOptions) Message {
	resp, found := requestedFetch(resp, id, "")
	msg := Message{MessageSummary: MessageSummary{Folder: folder}}
	if !found {
		return msg
	}
	msg.ID = id
	for _, attrs := range fetchAttributeGroups(resp.Lines) {
		if date, exists := attrs["INTERNALDATE"]; exists {
			literals := []string(nil)
			msg.InternalDate, _, _ = imapString(date, &literals)
		}
		if size, exists := attrs["RFC822.SIZE"]; exists {
			msg.Size, _ = strconv.Atoi(size)
		}
		if flags, exists := attrs["FLAGS"]; exists {
			msg.Flags = parseParen(flags)
		}
	}
	if raw := bodyLiteral(resp); raw != "" {
		if opts.IncludeRaw {
			msg.Raw = raw
		}
		if parsed, err := netmail.ReadMessage(bytes.NewBufferString(raw)); err == nil {
			applyHeaders(&msg.MessageSummary, parsed.Header, opts.RawHeaders)
		}
	}
	return msg
}

func applyHeaders(summary *MessageSummary, header netmail.Header, includeRaw bool) {
	rawSubject := header.Get("Subject")
	rawFrom := header.Get("From")
	rawTo := header.Get("To")
	rawCC := header.Get("Cc")
	rawReplyTo := header.Get("Reply-To")
	rawDate := header.Get("Date")
	summary.Subject = decodeHeaderValue(rawSubject)
	summary.From = strings.Join(splitAddressList(rawFrom), ", ")
	summary.Date = rawDate
	summary.References = strings.TrimSpace(header.Get("References"))
	summary.MessageID = header.Get("Message-Id")
	if summary.MessageID == "" {
		summary.MessageID = header.Get("Message-ID")
	}
	if rawTo != "" {
		summary.To = splitAddressList(rawTo)
	}
	if rawCC != "" {
		summary.CC = splitAddressList(rawCC)
	}
	if rawReplyTo != "" {
		summary.ReplyTo = splitAddressList(rawReplyTo)
	}
	if includeRaw {
		summary.RawSubject = rawSubject
		summary.RawFrom = rawFrom
		summary.RawTo = rawTo
		summary.RawDate = rawDate
	}
}

func parseParen(line string) []string {
	start := strings.Index(line, "(")
	end := strings.Index(line, ")")
	if start < 0 || end <= start {
		return nil
	}
	return strings.Fields(line[start+1 : end])
}

func decodeModifiedUTF7(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '&' {
			out.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '-')
		if end < 0 {
			out.WriteByte(s[i])
			i++
			continue
		}
		encoded := s[i+1 : i+1+end]
		if encoded == "" {
			out.WriteByte('&')
		} else if decoded, ok := decodeModifiedUTF7Segment(encoded); ok {
			out.WriteString(decoded)
		} else {
			out.WriteString(s[i : i+end+2])
		}
		i += end + 2
	}
	return out.String()
}

func decodeModifiedUTF7Segment(encoded string) (string, bool) {
	encoded = strings.ReplaceAll(encoded, ",", "/")
	if rem := len(encoded) % 4; rem != 0 {
		encoded += strings.Repeat("=", 4-rem)
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data)%2 != 0 {
		return "", false
	}
	words := make([]uint16, 0, len(data)/2)
	for i := 0; i < len(data); i += 2 {
		words = append(words, uint16(data[i])<<8|uint16(data[i+1]))
	}
	return string(utf16.Decode(words)), true
}

func splitAddressList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parser := netmail.AddressParser{WordDecoder: &mime.WordDecoder{CharsetReader: charset.NewReaderLabel}}
	addrs, err := parser.ParseList(raw)
	if err != nil {
		return []string{raw}
	}
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, formatAddress(addr))
	}
	return out
}

func formatAddress(addr *netmail.Address) string {
	address := (&netmail.Address{Address: addr.Address}).String()
	if strings.TrimSpace(addr.Name) == "" {
		return strings.TrimSuffix(strings.TrimPrefix(address, "<"), ">")
	}
	// JSON summaries keep decoded names; quote the phrase without RFC 2047 encoding.
	name := strings.NewReplacer("\r", " ", "\n", " ").Replace(addr.Name)
	return quote(name) + " " + address
}

func decodeHeaderValue(raw string) string {
	if raw == "" {
		return ""
	}
	decoded, err := (&mime.WordDecoder{CharsetReader: charset.NewReaderLabel}).DecodeHeader(raw)
	if err != nil {
		return raw
	}
	return decoded
}

func buildSearchCriteria(opts MessageListOptions) string {
	var criteria []string
	if opts.Unread {
		criteria = append(criteria, "UNSEEN")
	}
	if opts.Flagged {
		criteria = append(criteria, "FLAGGED")
	}
	if strings.TrimSpace(opts.Since) != "" {
		criteria = append(criteria, "SINCE "+strings.TrimSpace(opts.Since))
	}
	if strings.TrimSpace(opts.From) != "" {
		criteria = append(criteria, "FROM "+quote(strings.TrimSpace(opts.From)))
	}
	if len(criteria) == 0 {
		return "ALL"
	}
	return strings.Join(criteria, " ")
}

func looksLikeIMAPCriteria(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))
	keywords := []string{"ALL", "UNSEEN", "SEEN", "FLAGGED", "UNFLAGGED", "FROM ", "TO ", "SUBJECT ", "TEXT ", "SINCE ", "BEFORE ", "UID "}
	for _, kw := range keywords {
		if upper == strings.TrimSpace(kw) || strings.HasPrefix(upper, strings.TrimSpace(kw)+" ") {
			return true
		}
	}
	return false
}

func defaultFolder(folder string) string {
	if strings.TrimSpace(folder) == "" {
		return "INBOX"
	}
	return folder
}

// validateUID accepts a single decimal IMAP UID. Multi-token or non-numeric
// values must be rejected before they are interpolated into IMAP commands.
// ValidateMessageID checks a single decimal IMAP UID before a command is sent.
func ValidateMessageID(id string) (string, error) {
	return validateUID(id)
}

func validateUID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", output.Validation("missing_message_id", "message id is required", nil)
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return "", output.Validation("invalid_message_id", "message id must be a decimal IMAP UID", map[string]string{"id": id})
		}
	}
	value, err := strconv.ParseUint(id, 10, 32)
	if err != nil || value == 0 {
		return "", output.Validation("invalid_message_id", "message id must be a nonzero 32-bit IMAP UID", nil)
	}
	return strconv.FormatUint(value, 10), nil
}

func ensureCRLF(msg []byte) []byte {
	if bytes.HasSuffix(msg, []byte("\r\n")) {
		return msg
	}
	out := append([]byte{}, msg...)
	out = append(out, '\r', '\n')
	return out
}

func shouldDiscoverTrashFolder(folder string) bool {
	folder = strings.TrimSpace(folder)
	return folder == "" || strings.EqualFold(folder, DefaultTrash)
}

func chooseTrashFolder(folders []Folder, requested string) string {
	if !shouldDiscoverTrashFolder(requested) {
		return requested
	}
	for _, folder := range folders {
		for _, flag := range folder.Flags {
			if strings.EqualFold(flag, `\Trash`) {
				return folder.Name
			}
		}
	}
	if name, ok := matchMailboxAlias(folders, []string{"trash", "deleted messages", "deleted items"}); ok {
		return name
	}
	if strings.TrimSpace(requested) != "" {
		return requested
	}
	return DefaultTrash
}

func chooseSentFolder(folders []Folder, requested string) string {
	if strings.TrimSpace(requested) != "" {
		return requested
	}
	for _, folder := range folders {
		for _, flag := range folder.Flags {
			if strings.EqualFold(flag, `\Sent`) {
				return folder.Name
			}
		}
	}
	if name, ok := matchMailboxAlias(folders, []string{"sent", "sent messages", "sent items"}); ok {
		return name
	}
	return "Sent"
}

func chooseDraftFolder(folders []Folder, requested string) string {
	if strings.TrimSpace(requested) != "" {
		return requested
	}
	for _, folder := range folders {
		for _, flag := range folder.Flags {
			if strings.EqualFold(flag, `\Drafts`) || strings.EqualFold(flag, `\Draft`) {
				return folder.Name
			}
		}
	}
	if name, ok := matchMailboxAlias(folders, []string{"drafts", "draft", "draft messages"}); ok {
		return name
	}
	return "Drafts"
}

func matchMailboxAlias(folders []Folder, aliases []string) (string, bool) {
	for _, alias := range aliases {
		for _, folder := range folders {
			if mailboxHasAlias(folder.Name, alias) {
				return folder.Name, true
			}
		}
	}
	return "", false
}

func mailboxHasAlias(name, alias string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == alias {
		return true
	}
	for _, sep := range []string{"/", "."} {
		if strings.HasSuffix(name, sep+alias) {
			return true
		}
	}
	return false
}
