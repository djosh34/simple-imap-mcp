# live-check (throwaway prototype for #33)

Question: what do ChatGPT and dots actually do with our tools?

One Go binary with fake hardcoded mail. It has four tools (search, read, send, update) and an MCP Events `mail.received` event. It serves:

- loopback HTTP at `http://127.0.0.1:8765/mcp`, plus `POST /trigger` to fire a fake new mail
- the same server through an embedded OpenAI tunnel client, when `-tunnel-id` and `-key-file` are given

Every MCP message, tool call, download and webhook attempt goes to stdout. Signing secrets and download URL query strings are redacted.

## Run

```sh
cd prototype/live-check
go run . -tunnel-id tunnel_xxx -key-file ~/.config/live-check/key 2>&1 | tee session.log
# in another terminal, to fire a mail.received event:
curl -X POST http://127.0.0.1:8765/trigger
```

Without the tunnel flags it serves loopback only.

## Local check

```sh
go run . -allow-local-callbacks -subs /tmp/subs.json   # terminal 1
go run ./localtest                                     # terminal 2
```

`-allow-local-callbacks` lets webhooks go to `http://127.0.0.1`. Never use it with the tunnel.

## Fake mail

| id | mailbox | what |
|---|---|---|
| m1 | INBOX | unread, no attachments |
| m2 | INBOX | read, an invoice |
| m3 | INBOX | unread, `picture.png` shows the word PELICAN, `document.pdf` contains the word MARMALADE |
| m4 | Archive | old notes |

The two words appear nowhere else, so if the model says them, it saw the file.
