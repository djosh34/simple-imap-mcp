# simple-imap-mcp

A small MCP server for one mail account over IMAP and SMTP. One binary, one
YAML config. It is small on purpose: every tool call it exposes is easy to see
and easy to change.

ChatGPT reaches it through the OpenAI Secure MCP Tunnel, whose client is built
into the binary. Other clients, such as a CLI, use the HTTP listener with a
token.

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
