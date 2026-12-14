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
the HTTP listener with the token and calls the same tools. It reads two keys
from the server's config file, `listen` and `token_file`, and ignores the
rest, so it needs none of the mail secrets. The file is
`~/.config/simple-imap-mcp/config.yaml`, or the one given with `--config`,
before or after the command. A listener on all addresses, such as
`0.0.0.0:8765`, is called on `127.0.0.1`. Results are JSON:
`search` prints an array of rows, `update` prints `{"ids": {old: new}}` for
moved mail, `send` prints the message id. An attachment or the raw source is
written to stdout as is.

```sh
simple-imap-mcp search --from alice --unread --limit 2
simple-imap-mcp --config ./other.yaml search --text invoice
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

A tool error goes to stderr with exit code 1; a usage error has exit code 2.
A command that gets no answer within 2 minutes stops with an error.

The CLI must reach the listener at the address in `listen`, and `token_file`
must be readable where the CLI runs. With the image, that means the config
and the token are at the same paths in the container and on the host. To
call a server on another machine, give the CLI its own small file with just
these two keys and `--config`.

## Install

Run the image from ghcr (linux/amd64 and linux/arm64):

```sh
docker pull ghcr.io/djosh34/simple-imap-mcp:v0.1.1
```

Or install the binary with Go 1.27.2 or newer:

```sh
go install github.com/djosh34/simple-imap-mcp@v0.1.1
```

## Config

One YAML file. Passwords, the listener token, the tunnel id and the tunnel
key are never in it, only paths to files that hold them. Each such file holds
one line. An unknown key is an error.
[config.example.yaml](config.example.yaml) has every key with an example.

| Key | Required | What it is |
|---|---|---|
| `listen` | one of `listen`, `tunnel.id_file` | Address of the HTTP listener for the CLI, for example `127.0.0.1:8765`. Leave it out to run without the listener. |
| `token_file` | with `listen` | File with the token. Every request needs `Authorization: Bearer <token>`. |
| `max_attachment_bytes` | no | Total size of all attachments of one send. Default 26214400 (25 MiB). |
| `state_file` | with `tunnel.id_file` | Where the event subscriptions and the last mail reported as new are kept. Its directory must be writable. Without it there is no push on new mail. |
| `imap.host`, `imap.port` | yes | The IMAP server. Implicit TLS, usually port 993. |
| `imap.username`, `imap.password_file` | yes | The IMAP login. |
| `imap.ca_file` | no | PEM file with the CA of a server with a private CA. Default: the system CAs. |
| `imap.sent_mailbox` | yes | Gets a copy of every sent mail, for example `Sent`. |
| `imap.trash_mailbox` | yes | Where `delete` moves mail, for example `Trash`. |
| `smtp.host`, `smtp.port` | yes | The SMTP server, usually port 465 or 587. |
| `smtp.starttls` | no | `false` (default): implicit TLS, port 465. `true`: STARTTLS, port 587. |
| `smtp.username`, `smtp.password_file` | yes | The SMTP login. |
| `smtp.ca_file` | no | Like `imap.ca_file`, for the SMTP server. |
| `smtp.from_address` | yes | The sender address. |
| `smtp.from_name` | no | The sender name. |
| `tunnel.id_file` | one of `listen`, `tunnel.id_file` | File with the OpenAI tunnel id (`tunnel_...`). Leave it out to run without ChatGPT. |
| `tunnel.key_file` | with `tunnel.id_file` | File with the restricted OpenAI key for the tunnel. |

## Run the image

The image runs `simple-imap-mcp -config /etc/simple-imap-mcp.yaml` as a
non-root user. Mount the config and the secret files, and a volume for the
state at `/var/lib/simple-imap-mcp`:

```sh
docker run -d --name simple-imap-mcp --restart unless-stopped \
  -v /etc/simple-imap-mcp.yaml:/etc/simple-imap-mcp.yaml:ro \
  -v /etc/simple-imap-mcp/secrets:/run/secrets:ro \
  -v simple-imap-mcp-state:/var/lib/simple-imap-mcp \
  -p 10.0.0.5:8765:8765 \
  ghcr.io/djosh34/simple-imap-mcp:v0.1.1
```

Here the config has `state_file: /var/lib/simple-imap-mcp/state.json`, the
secret paths under `/run/secrets/`, and `listen: 0.0.0.0:8765`, because inside
the container the listener has to accept connections from outside it. `-p`
then decides which host address it is reachable on; replace `10.0.0.5` with
an address of your host, such as its VPN address. The secret files must be
readable by the container user (uid 65532). Every path in the config is a
path inside the container, so a PEM file for `imap.ca_file` or
`smtp.ca_file` goes in the mounted secrets directory too.

The CLI cannot use this config on the host: the token is at a different path
there, and the listener is published on `10.0.0.5`, not `127.0.0.1`. Give the
CLI a file of its own with the host's view, and pass it with `--config`, or
save it as `~/.config/simple-imap-mcp/config.yaml`:

```yaml
listen: 10.0.0.5:8765
token_file: /etc/simple-imap-mcp/secrets/mcp_token
```

`docker logs simple-imap-mcp` shows `listening on ...` for the listener and
`tunnel: connected` once the tunnel client has reached OpenAI. That can take
about 30 seconds.

Without Docker:

```sh
simple-imap-mcp -config /etc/simple-imap-mcp.yaml
```

## Connect ChatGPT

ChatGPT reaches the server through an OpenAI Secure MCP Tunnel. The server
connects out to OpenAI; nothing needs to be reachable from the internet. See
OpenAI's [Secure MCP Tunnel guide](https://developers.openai.com/api/docs/guides/secure-mcp-tunnels).

1. **Create a tunnel.** On the OpenAI Platform, open
   [Settings → Organization → Tunnels](https://platform.openai.com/settings/organization/tunnels)
   and create one. Associate it with your Platform organization and with your
   ChatGPT workspace, or ChatGPT will not list it. Put the `tunnel_...` id in
   the file of `tunnel.id_file`. Creating a tunnel needs Tunnels Read +
   Manage on your account.
2. **Create a restricted key.** Open
   [API keys](https://platform.openai.com/settings/organization/api-keys),
   create a key, choose **Restricted** and set only **Tunnels: Read + Use**.
   Put it in the file of `tunnel.key_file`. Do not use an admin key or a key
   with all permissions. The user or service account that owns the key also
   needs Tunnels Read + Use for this tunnel, or the key gets a 403. If you
   set an expiry, the server stops reaching ChatGPT when it runs out.
3. **Start the server** and wait for `tunnel: connected` in the log. Run only
   one server per tunnel.
4. **Add the server in ChatGPT** on the web: open
   [chatgpt.com/plugins](https://chatgpt.com/plugins), click **+**, then
   **Add custom MCP server**. Choose **Connection: Tunnel** and pick your
   tunnel, and **Authentication: No authentication**. Read the warning and
   create it as a plugin, then install the plugin. The plugin page lists
   the four tools and the `mail.received` event. After a server update,
   rescan it there.

Your own account needs Tunnels Read + Use to pick the tunnel. With **No
authentication**, everyone who can use this plugin in your workspace can use
the mailbox, so keep it to yourself.

Use the plugin in a chat with `@`. To act on new mail, ask a Work chat or a
dot to watch `mail.received`.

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
