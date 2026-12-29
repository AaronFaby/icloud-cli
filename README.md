# iCloud CLI

`icloud` is a noninteractive Go CLI for iCloud Mail (IMAP/SMTP), Calendar (CalDAV), and Contacts (CardDAV). It uses an Apple app-specific password and writes JSON to stdout.

[Install](#install) · [Credentials](#credentials) · [Mail](#mail) · [Calendar](#calendar) · [Contacts](#contacts) · [Testing](#testing)

## Install

Download a binary from [GitHub Releases](https://github.com/AaronFaby/icloud-cli/releases/latest) or install with Homebrew. Each Linux amd64, Linux arm64, and macOS arm64 archive has a matching `.sha256` file.

```sh
brew install AaronFaby/tap/icloud
```

[`v1.2.0`](https://github.com/AaronFaby/icloud-cli/releases/tag/v1.2.0) introduced `mail messages watch`, `calendar agenda`, batch counts and `--fail-on-error`. The [Homebrew formula](https://github.com/AaronFaby/homebrew-tap/blob/main/Formula/icloud.rb) updates separately. If it still points to an older tag, use the release archive or build from source.

To build with Go 1.26 or newer, run these commands from the repository root.

```sh
export GOCACHE="$PWD/.gocache" GOMODCACHE="$PWD/.gomodcache"
go build -o ./icloud ./cmd/icloud
./icloud services list
```

Use `./icloud` in place of `icloud` below to run the local build. Check `services list` for supported operations and `--help` for the flags on your installed version. Both work offline.

See [the CLI skill](skill/icloud-cli/SKILL.md) for agent workflows and [AGENTS.md](AGENTS.md) for development and release instructions.

## Credentials

Environment variables are preferred for containers, CI jobs, and agents because they avoid writing credentials to disk:

```sh
export ICLOUD_APPLE_ID="name@example.com"
export ICLOUD_APP_PASSWORD="app-specific-password"
```

Create the app-specific password from your Apple Account. Apple documents the flow in [Sign in to apps with your Apple Account using app-specific passwords](https://support.apple.com/en-us/102654): sign in at `account.apple.com`, open Sign-In and Security, then select App-Specific Passwords. Two-factor authentication must be enabled on the Apple Account.

Use the generated app-specific password as `ICLOUD_APP_PASSWORD`, not your primary Apple Account password. If you reset your primary Apple Account password or revoke the app-specific password, generate a new app-specific password and update the environment variable or saved config.

Each environment variable overrides the corresponding field in the config file. The default file is `$HOME/.config/icloud-cli/config.json`. Set `ICLOUD_CONFIG` to change the default or pass `--config` to override it for one command.

Prefer injecting secrets through a secret manager or CI. Literal credentials can appear in shell history or process listings. To opt into plaintext storage, run `icloud auth save` with credentials already in the environment. It replaces the config atomically with mode `0600`. Config input must be a regular file of at most 64 KiB.

```sh
icloud auth check
icloud auth doctor
```

Both commands run locally. `auth check` requires both credentials. `auth doctor` reports credential sources and service endpoints even if credentials are missing. To verify access with iCloud, use the read-only listing command for each service.

```sh
icloud mail folders list
icloud calendar calendars list
icloud contacts books list
```

## Logging

The CLI writes structured JSON logs outside stdout so command output remains machine-readable. Logging is configured with environment variables:

- `ICLOUD_CLI_LOG`: `file`, `stderr`, or `off`; default `file`.
- `ICLOUD_CLI_LOG_LEVEL`: `info`, `warn`, or `error`; default `warn`.
- `ICLOUD_CLI_LOG_FILE`: log file path; default is the OS user cache directory plus `icloud-cli/icloud.log`.
- `ICLOUD_CLI_LOG_SIZE`: active log file size in MB before rotation; default `10`.
- `ICLOUD_CLI_LOG_NUM`: number of historical log files to preserve; default `3`.

Inspect the effective logging configuration:

```sh
icloud log status
```

Logs include operational metadata such as command lifecycle, timings, remote status codes, resource counts, message IDs, and mutation results. Logs do not include app passwords, auth headers, SMTP auth payloads, Apple ID values, message bodies, raw RFC822 messages, vCards, iCalendar payloads, mail subjects, event summaries, or contact names.

## Exit Codes

- `0`: success
- `1`: unexpected error or failure writing the JSON output
- `2`: validation error
- `3`: authentication or missing credentials
- `4`: remote service or protocol error
- `5`: unsupported service

## JSON input and output

Commands return a JSON envelope with `ok`, `service`, `operation`, and either `data` or `error`. Watch streams one envelope per line. Logs stay separate. The optional `--json` flag has no effect.

Use named flags after the command. Unexpected positional arguments fail validation. Nested help, such as `icloud mail messages get --help`, works without credentials.

Commands that accept `--input-json` read one JSON value from the argument, a regular file prefixed with `@`, or stdin when the flag is omitted. The input limit is 48 MiB. Unknown request fields and extra JSON values are rejected.

## Mail

### List, search and read

Use a message UID from the selected folder as `--id`. Replace example IDs, addresses and paths with your own. Listing defaults to 25 messages and accepts `--limit` from 1 to 1,000.

```sh
icloud mail messages list --folder INBOX --limit 10
icloud mail messages list --folder INBOX --unread --since 24h --from domain.com --flagged --limit 10
icloud mail messages search --folder INBOX --query 'FROM "alerts@example.com"'
icloud mail messages get --folder INBOX --id 123 --raw
icloud mail messages get --folder INBOX --id 123 --body text --attachments
icloud mail messages attachment get --folder INBOX --id 123 --attachment 1
```

Mail message summaries decode encoded headers such as RFC 2047 subjects by default. Use `--raw-headers` with `mail messages list`, `poll`, or `watch` to include `raw_subject`, `raw_from`, `raw_to`, and `raw_date` alongside decoded fields.

`--since` accepts a duration, RFC3339 timestamp, or `YYYY-MM-DD` date. IMAP uses calendar-day precision, so `--since 24h` can include older messages from the same date. Plain-text searches and the list command's `--from` filter support Unicode. Raw IMAP search criteria must be ASCII and cannot include an IMAP literal (`{n}` or `{n+}`). Quote that text or use a plain-text query.

`mail messages get` is header-only by default. Use `--body text` for readable text, `--body html` for decoded sanitized HTML, `--attachments` for attachment metadata, and `--raw` for the full RFC822 message. Text extraction prefers useful `text/plain` parts and falls back to HTML-derived text when the plain part is missing or only a tiny stub. Retrieve attachment bytes with `mail messages attachment get --attachment <id>`; the payload is returned as `content_base64` in the JSON envelope.

Mail parsing is bounded: messages and IMAP literals are limited to 32 MiB, MIME nesting to 16 levels, MIME entities to 1,000, and cumulative decoded reads to 128 MiB. Multipart content is streamed; metadata-only attachment reads discard file bytes. IMAP responses are limited to 64 MiB, 100,000 lines, and 1 MiB per line. Exceeding a limit returns an error.

Decoded and sanitized HTML are limited to 4 MiB, 50,000 tokens and attributes combined, and 1 MiB per token. Input is checked before tree construction; text extraction reuses the sanitized tree. Overly large or complex HTML returns an explicit error.

### Send, reply and forward

`mail messages send` sends immediately. Only reply, reply-all and forward support `--draft` and `--dry-run`. These previews fetch the original message but do not save or send anything.

```sh
icloud mail messages reply --folder INBOX --id 123 --dry-run --input-json '{"text":"Thanks"}'
icloud mail messages reply-all --folder INBOX --id 123 --dry-run --input-json '{"text":"Thanks"}'
icloud mail messages forward --folder INBOX --id 123 --dry-run --input-json '{"to":["person@example.com"],"text":"FYI"}'
```

To send a new message:

```sh
icloud mail messages send --input-json '{
  "to": ["person@example.com"],
  "subject": "Hello",
  "text": "Sent from icloud-cli"
}'
```

Attach local regular files or base64 data with an `attachments` array:

```sh
icloud mail messages send --input-json '{
  "to": ["person@example.com"], "subject": "Report", "text": "Attached.",
  "attachments": [{"path":"/tmp/report.pdf","content_type":"application/pdf"}]
}'
icloud mail messages forward --folder INBOX --id 123 --dry-run --input-json '{
  "to":["person@example.com"], "text":"FYI", "include_attachments":true
}'
```

Each attachment accepts `path` or `content_base64`, with optional `filename` and `content_type` (default `application/octet-stream`). Reply, reply-all, and forward also accept new attachments. Only forward accepts `include_attachments` to copy source attachments; it defaults to false. Dry-run previews include filename, content type, and size, without file paths or base64 content. Limits are 100 attachments, 20 MiB total decoded attachment bytes, and 32 MiB for the complete encoded message.

Zero-byte files are valid path attachments, including on replies and forwards.

SMTP acceptance means the message was sent. Check `data.sent_copy.ok` separately to confirm the IMAP copy. For replies and forwards, check `data.source_flag.ok` for the flag update on the original. **Do not resend solely because either follow-up failed.**

One-shot IMAP sessions have a 30-second deadline. SMTP sends and DAV operations have 45-second deadlines. Saving a Sent copy uses a separate IMAP session. Outgoing header lines that cannot be folded to 998 octets fail validation.

Replies preserve `In-Reply-To` and `References`. Forwards use `Fwd:` subjects. Quotes are plain text. Replace `--dry-run` with `--draft` to save a draft, or omit both flags to send.

Saved drafts retain Bcc recipients. SMTP message headers and the Sent copy omit Bcc.

### Poll for new mail

Use `--start-now` to skip existing messages. Set `CURSOR` to the returned `data.next_cursor` before the second command.

```sh
icloud mail messages poll --folder INBOX --start-now
icloud mail messages poll --folder INBOX --cursor "$CURSOR" --limit 100
```

Read `data.messages`, `data.next_cursor`, and `data.has_more` from the JSON envelope. Save the next cursor only after successfully processing the page; retrying an earlier cursor can repeat messages. Without a cursor, polling includes existing mail; `--start-now` instead returns a checkpoint after current mail and cannot be combined with a cursor. Follow `has_more` to finish the current snapshot, then reuse the completed cursor to check for later arrivals. Polling returns ascending UIDs and does not mark messages read. Cursors belong to one account and folder; a `mailbox_reset` error requires explicitly restarting. This detects new messages, not changes to flags or deletions. Limits are 1–1,000 messages per page (default 100) and 32 MiB of fetched headers per page.

If a message still exists but the server omits its headers, polling reports `incomplete_fetch` without returning a new cursor. Messages deleted during polling are skipped.

### Watch for new mail

Run either command until interrupted with Ctrl-C.

```sh
icloud mail messages watch --folder INBOX --format jsonl
icloud mail messages watch --folder INBOX --cursor "$CURSOR"
```

Without a cursor, watch starts at its first successful mailbox checkpoint. It renews IMAP IDLE every 29 minutes when quiet. If IDLE is unavailable, it polls every 30 seconds. Reconnect delays after transient disconnects grow from 1 to 30 seconds. Watching leaves read status unchanged.

Each arrival produces one JSON line with a header summary in `data.message` and a resumable `data.next_cursor`. Save that cursor after processing the message. To include existing mail, run `poll` first and pass its saved cursor to `watch`. To cover restarts before the first arrival, save a checkpoint with `poll --start-now` before starting watch. Reusing an older cursor can repeat messages.

JSON Lines is the default and only watch format. Use `--raw-headers` to include raw header fields. A terminal error produces a final line with `ok:false` and a nonzero exit code. Ctrl-C ends the stream without a final record.

### Manage folders and messages

Folder commands write immediately. Use `mail folders list` to verify the name before renaming or deleting a folder.

```sh
icloud mail folders create --name Example
icloud mail folders rename --folder Example --name Example-Renamed
icloud mail folders delete --folder Example-Renamed
```

For individual message changes, `--dry-run` validates the request locally without checking whether the message or destination exists. Remove the flag to apply the change.

```sh
icloud mail messages move --folder INBOX --id 123 --to-folder Archive --dry-run
icloud mail messages copy --folder INBOX --id 123 --to-folder Archive --dry-run
icloud mail messages archive --folder INBOX --id 123 --archive-folder Archive --dry-run
```

Flag and read-state operations:

```sh
icloud mail messages flag --folder INBOX --id 123
icloud mail messages unflag --folder INBOX --id 123
icloud mail messages mark-read --folder INBOX --id 123
icloud mail messages mark-unread --folder INBOX --id 123
```

Delete moves to Trash by default:

```sh
icloud mail messages delete --folder INBOX --id 123
```

The CLI detects the server's `\Trash` mailbox when available, which handles iCloud folders such as `Deleted Messages`.

Preview a permanent deletion with the command below. Removing `--dry-run` permanently deletes the message.

```sh
icloud mail messages delete --folder INBOX --id 123 --permanent --dry-run
```

### Batch changes

Use `move`, `copy`, `delete`, `flag`, `unflag`, `mark-read` or `mark-unread`. For a batch, set `"dry_run": true` in the JSON to preview. Omit it to apply changes.

```sh
icloud mail batch move --fail-on-error --input-json '{
  "folder": "INBOX",
  "ids": ["123", "124"],
  "dry_run": true,
  "to_folder": "Archive"
}'
```

Batch output includes `succeeded` and `failed` counts and per-item `results`. Without `--fail-on-error`, inspect the results even when the command exits 0. With the flag, any item failure returns exit 4 with the same counts and results under `error.detail`. The flag still processes the whole batch, so check which items succeeded before retrying. Dry-run counts reflect validated previews.

## Calendar

### Agenda

Use `agenda` for a normalized schedule across calendars, including events that started earlier and overlap the requested dates.

```sh
icloud calendar agenda --today
icloud calendar agenda --days 7 --time-zone America/Los_Angeles
```

The default is today in the system time zone. Choose either `--today` or `--days` (1–366, including today). Use an IANA time zone to set local day boundaries and display times. The range starts at midnight, so it includes earlier meetings today.

`data` is an array sorted by start time. Each event includes its calendar, summary, UID, href, start, end and `all_day` status. Timed events use RFC3339 offsets. All-day events use dates with an exclusive end. Without an end or duration, a timed event ends at its start and an all-day event lasts one day.

Agenda requests individual occurrences from CalDAV and skips cancelled events. If the server returns unexpanded rules or omits required event data, the command fails to avoid reporting an incomplete schedule. The combined agenda is limited to 100,000 events and 32 MiB of event field values. Request fewer days if you hit a limit.

### List and edit events

Run `icloud calendar calendars list` to find the calendar href. For `events list`, choose either `--calendar` or `--calendar-name`. A name must match exactly one display name, ignoring case. Listing returns resources with iCalendar data. Writes require the calendar href.

```sh
icloud calendar events list --calendar /123/calendars/work/ --from 2026-06-08T00:00:00Z --to 2026-06-15T00:00:00Z
icloud calendar events list --calendar-name Work --from 2026-06-08T00:00:00Z --to 2026-06-15T00:00:00Z
icloud calendar events create --calendar /123/calendars/work/ --input-json '{
  "id": "planning-example",
  "summary": "Planning",
  "start": "2026-06-10T17:00:00Z",
  "end": "2026-06-10T17:30:00Z"
}'
icloud calendar events update --calendar /123/calendars/work/ --id planning-example --input-json '{"summary":"Planning updated","start":"2026-06-10T17:00:00Z","end":"2026-06-10T17:30:00Z"}'
```

Event IDs may be bare resource IDs such as `planning-example`, full `.ics` names, absolute hrefs returned by `events list`, or full resource URLs. The example supplies an ID to make the sequence reproducible; when omitting it, use the returned resource href for subsequent operations.

Creates generate random IDs when omitted and reject an existing resource instead of overwriting it. Updates require a target ID and an existing resource. Structured updates preserve the stored UID and use its ETag to reject concurrent changes when the server provides one. Calendar and contact updates replace the complete resource; include all fields you want to retain. Use `calendar_data` or `vcard` with the existing UID to preserve fields outside the structured input, such as recurrence, alarms, attendees, or additional contact properties.

Calendar listing accepts either or both time bounds; omit a bound for an open-ended range. Times must be valid RFC3339 values or compact UTC values such as `20260610T170000Z`. Credentialed DAV requests require HTTPS, including redirects.

Create an all-day event with date-only values and an exclusive end date, or provide local wall times with an IANA timezone:

```sh
icloud calendar events create --calendar /123/calendars/work/ --input-json '{"summary":"Away","all_day":true,"start":"2026-09-10","end":"2026-09-12"}'
icloud calendar events create --calendar /123/calendars/work/ --input-json '{"summary":"Planning","start":"2026-09-10T09:00","end":"2026-09-10T09:30","time_zone":"America/Los_Angeles"}'
```

All-day events cannot specify `time_zone`. Timed events are stored as UTC instants; timezone data is embedded for containers. Nonexistent or ambiguous local times during daylight-saving transitions are rejected; use RFC3339 times with an explicit valid offset to disambiguate. When also supplying `time_zone`, the offset must agree with that zone. Timed inputs require whole-second precision and years 1–9999 after UTC conversion.

### Patch and delete events or contacts

Use `patch` to change selected fields while retaining other stored properties. Use the resource ID or href as `--id`, even when the stored UID differs.

```sh
icloud calendar events patch --calendar /123/calendars/work/ --id planning-example --input-json '{"summary":"Revised planning","location":null}'
```

Omitted fields remain unchanged; `null` clears optional fields, while required names and event times cannot be cleared. Unknown patch keys are errors. Contact patches support `formatted_name`, `given_name`, `family_name`, `emails`, `phones`, `organization`, and `note`; arrays replace the corresponding email or phone properties. Event patches support `summary`, `description`, `location`, `start`, `end`, `all_day`, and `time_zone`. Patches preserve the stored UID and untargeted properties, including alarms and recurrence components, and require a verified strong ETag. A concurrent change fails instead of overwriting it. Existing `update` commands still replace the full resource.

A single event endpoint can be patched when the other stored endpoint can be resolved. Changed timed endpoints serialize UTC; omitted endpoints remain verbatim. Changing `all_day` or `time_zone` requires both `start` and `end`. Metadata patches support recurring events; temporal patches of recurring events are rejected to avoid changing recurrence semantics. Recurrence-aware time editing and new recurrence creation are outside this structured feature set. DAV GET and XML response bodies are limited to 32 MiB; content parsing allows 100,000 physical lines and 32 component levels.

To convert a timed event to an all-day event, pass `all_day:true` with a date-only start and exclusive end. Omit `time_zone` to drop the inherited zone.

Event/contact deletion first verifies that the target is an individual resource of the expected service, then deletes it conditionally using its strong ETag. Collections, missing or ambiguous metadata, and weak or missing ETags are rejected. Delete requests do not follow redirects; legitimate absolute resource hrefs and opaque resource names remain supported.

To remove the example event after testing:

```sh
icloud calendar events delete --calendar /123/calendars/work/ --id planning-example
```

## Contacts

Choose the entry from `icloud contacts books list` whose `resource_types` includes `addressbook`. Collection roots are not writable address books. Contact IDs can be bare IDs, `.vcf` names, resource hrefs or full URLs.

```sh
icloud contacts contacts list --book /123/carddavhome/card/
icloud contacts contacts create --book /123/carddavhome/card/ --input-json '{
  "id": "ada-example",
  "formatted_name": "Ada Lovelace",
  "given_name": "Ada",
  "family_name": "Lovelace",
  "emails": ["ada@example.com"]
}'
icloud contacts contacts get --book /123/carddavhome/card/ --id ada-example
icloud contacts contacts update --book /123/carddavhome/card/ --id ada-example --input-json '{"formatted_name":"Ada Lovelace","given_name":"Ada","family_name":"Lovelace","emails":["ada@example.com"],"organization":"Example"}'
icloud contacts contacts patch --book /123/carddavhome/card/ --id ada-example --input-json '{"organization":"Example","note":null}'
icloud contacts contacts delete --book /123/carddavhome/card/ --id ada-example
```

### Search contacts

```sh
icloud contacts contacts search --book /123/carddavhome/card/ --query Ada --limit 20
icloud contacts contacts search --book /123/carddavhome/card/ --email example.com
```

Specify exactly one of `--query`, `--name`, `--email`, `--phone`, or `--organization`. Matching is case-insensitive substring matching; `--query` searches across all these fields. Results include href, ETag, raw vCard, and normalized `contact` fields. The limit defaults to 100 and accepts 1–1,000 results.

## Testing

Builds require Go 1.26 or newer. The CLI uses `golang.org/x/net` for HTML parsing and charset support and `golang.org/x/text` for decoding. See [go.mod](go.mod) for pinned versions. CI uses stable Go and checks formatting, public paths, vet and race tests before building release binaries.

Run checks from the repository root with workspace-local Go caches.

```sh
export GOCACHE="$PWD/.gocache" GOMODCACHE="$PWD/.gomodcache"
go test ./...
go vet ./...
go test -race ./...
go build -o /tmp/icloud-cli ./cmd/icloud
```

For read-only live checks, list folders, calendars and address books. Check `calendar agenda --today` and start `mail messages watch` with a cursor from `poll --start-now`. A quiet watch produces no output until mail arrives. Stop it with Ctrl-C.

For authorized write tests, use disposable records and clean them up in the same run.

- Mail: send to yourself, verify Sent copy, flag/read-state changes, then delete test mail.
- Calendar: create a temporary event, list it, update it, delete it, verify it is gone.
- Contacts: create a temporary contact in the writable address book, get it, update it, delete it, verify it returns 404.

## Unsupported Services

Apple app-specific passwords are usable with documented third-party access paths for Mail, Calendar, and Contacts. This CLI intentionally does not use private iCloud web APIs in V1. Commands for services such as Notes, iCloud Drive, Reminders, and Photos return exit code `5` with a structured JSON explanation.

## License

This project is licensed under the MIT License. See [LICENSE](LICENSE).
