# simple-imap-mcp

A small MCP server for one mail account over IMAP and SMTP. One binary, one
YAML config. It is small on purpose: every tool call it exposes is easy to see
and easy to change.

ChatGPT reaches it through the OpenAI Secure MCP Tunnel, whose client is built
into the binary. When new mail arrives, it sends an event that wakes a ChatGPT
Work chat or dot. The binary is also a CLI, which uses the server's HTTP
listener with a token.

## Tools

| Tool | What it does |
|---|---|
| `search` | Search or list one mailbox (default INBOX) by `from`, `to`, `subject`, `text`, `since`, `before` and `unread`. Newest first, `limit` default 20. Each row has the id, date, sender, subject, unread, attachment count and the first two sentences. Does not mark mail read. |
| `read` | Read one mail by id and mark it read. `format`: `clean` (default: headers, attachment list and the text), `html` (the decoded HTML part) or `raw` (the full source). `attachment: N` returns that attachment: an image as an image, any other file as an embedded file. |
| `send` | Send a plain-text mail with `to`, `cc`, `bcc`, `subject`, `body` and an optional `reply_to_id`. Attachments come as ChatGPT files (`attachments`) or as base64 (`inline_attachments`). A copy goes to the Sent mailbox. |
| `update` | Mark mail read or unread, flag or unflag, move it (`move_to`) or delete it (`delete` moves it to Trash). Returns the new ids of moved mail. |

A mail id is `<mailbox>/<uidvalidity>/<uid>`, for example `INBOX/1700000000/4821`.
When the mailbox is reset on the server, old ids stop working instead of
opening the wrong mail.

Limits:

- All attachments of one send together may be at most `max_attachment_bytes`
  (default 25 MiB). The HTTP listener accepts requests big enough for that as
  base64.
- A tool result must fit through the tunnel: 10 MiB per message. A bigger
  result, such as a large attachment, returns an error with its size.

## Push on new mail

The server watches INBOX with IMAP IDLE. For each new mail it sends one
`mail.received` event with the mail's `id`, `from`, `subject` and `date`, by
[MCP Events](https://developers.openai.com/plugins/build/mcp-events) with
webhook delivery. A ChatGPT Work chat or dot that watches the event wakes up
and can read the mail with `read`.

- The IMAP server must support IDLE. Without it the server stops with an error.
- Subscriptions and the last reported mail are kept in `state_file`, so both
  survive a restart. Mail that arrives while the server is down is reported
  after the restart. Mail that was already in INBOX at the first start is not.
- When INBOX gets a new UIDVALIDITY, all UIDs change and old and new mail
  cannot be told apart, so the server starts again at the end of INBOX. Mail
  that arrived between the reset and the reconnect is not reported.
- A failed delivery (network error, 5xx, 408 or 429) is retried for about
  two minutes plus request time, then dropped. Mail is reported one after another, so while a
  callback keeps failing, later mail waits for those retries, also for the
  other subscriptions.
- Each event id comes from the mail id, so a retry keeps it. If the server
  stops between sending an event and saving the state, that mail is sent once
  more after the restart, with the same event id.
- Webhooks go only to https URLs on public addresses, and redirects are not
  followed.

## CLI

The same binary is a command line client of a running server. It connects to
the HTTP listener with the token and calls the same tools. Results are JSON:
`search` prints an array of rows, `update` prints `{"ids": {old: new}}` for
moved mail, `send` prints the message id. An attachment or the raw source is
written to stdout as is.

```sh
export SIMPLE_IMAP_MCP_SERVER=http://10.0.0.5:8765
export SIMPLE_IMAP_MCP_TOKEN_FILE=~/.config/simple-imap-mcp/token

simple-imap-mcp search --from alice --unread --limit 2
simple-imap-mcp read INBOX/1700000000/4821
simple-imap-mcp read INBOX/1700000000/4821 --attachment 1 > q4.xlsx
simple-imap-mcp send --to bob@example.com --subject Invoice --body "Hi Bob" --attach ./invoice.pdf
simple-imap-mcp update INBOX/1700000000/4821 --read --move-to Archive
```

| Command | Flags |
|---|---|
| `search` | `--mailbox`, `--from`, `--to`, `--subject`, `--text`, `--since`, `--before`, `--unread` or `--read`, `--limit` |
| `read ID` | `--format clean\|html\|raw`, `--attachment N` |
| `send` | `--to`, `--cc`, `--bcc` (each may repeat), `--subject`, `--body` or `--body-file` (`-` is stdin), `--reply-to ID`, `--attach FILE` (may repeat) |
| `update ID...` | `--read` or `--unread`, `--flag` or `--unflag`, `--move-to MAILBOX`, `--delete` |

`--server` and `--token-file` override the environment. A tool error goes to
stderr with exit code 1; a usage error has exit code 2.

## Run

```sh
go install github.com/djosh34/simple-imap-mcp@latest
simple-imap-mcp -config /etc/simple-imap-mcp.yaml
```

See [config.example.yaml](config.example.yaml) for every setting. Passwords,
the listener token, the tunnel id and the tunnel key are read from files.
The log says `tunnel: connected` once the tunnel client has reached OpenAI.

## Test

```sh
go test ./...
```

This runs the tools against in-memory IMAP and SMTP servers. The tests against
a real mail server (GreenMail in Docker) run when `REALMAIL_CA` is set:

```sh
eval "$(scripts/greenmail.sh)"
go test ./...
docker rm -f simple-imap-mcp-greenmail
```
