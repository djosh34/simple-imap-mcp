package server

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"mime"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/config"
)

// realMail returns a config for a fresh user on the GreenMail server that
// scripts/greenmail.sh starts. In CI the server must be there; locally the
// test is skipped without it.
func realMail(t *testing.T) *config.Config {
	t.Helper()
	ca := os.Getenv("REALMAIL_CA")
	if ca == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("REALMAIL_CA is not set; CI must start scripts/greenmail.sh")
		}
		t.Skip(`no real mail server: run eval "$(scripts/greenmail.sh)" first`)
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	user := "test-" + hex.EncodeToString(suffix) + "@example.com"
	cfg := &config.Config{
		MaxAttachmentBytes: config.DefaultMaxAttachmentBytes,
		IMAP: config.IMAP{
			Host: "127.0.0.1", Port: 3993, Username: user, Password: "pw", CAFile: ca,
			SentMailbox: "Sent", TrashMailbox: "Trash",
		},
		SMTP: config.SMTP{
			Host: "127.0.0.1", Port: 3465, Username: user, Password: "pw", CAFile: ca,
			FromAddress: user, FromName: "Test User",
		},
	}

	// GreenMail starts a user with only INBOX.
	c := imapConn(t, cfg)
	for _, name := range []string{"Sent", "Trash", "Archive"} {
		if err := c.Create(name, nil).Wait(); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	return cfg
}

func imapConn(t *testing.T, cfg *config.Config) *imapclient.Client {
	t.Helper()
	tlsConfig, err := tlsFor(cfg.IMAP.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := imapclient.DialTLS("127.0.0.1:3993", &imapclient.Options{
		TLSConfig:   tlsConfig,
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Login(cfg.IMAP.Username, cfg.IMAP.Password).Wait(); err != nil {
		t.Fatal(err)
	}
	return c
}

// waitFor searches until a mail with subject arrives in mailbox.
func waitFor(t *testing.T, cs *mcp.ClientSession, mailbox, subject string) searchResult {
	t.Helper()
	for range 50 {
		if r := search(t, cs, map[string]any{"mailbox": mailbox, "subject": subject}); r.Count > 0 {
			return r
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("no mail %q arrived in %s", subject, mailbox)
	return searchResult{}
}

// TestRealMailServer sends real mail over SMTP and receives it over IMAP,
// through every tool.
func TestRealMailServer(t *testing.T) {
	cfg := realMail(t)
	cs := connect(t, cfg)
	me := cfg.SMTP.FromAddress

	// send, with an image attachment, to ourselves.
	png := []byte("\x89PNG\r\n\x1a\nfake image bytes")
	out := ok(t, cs, "send", map[string]any{
		"to":      []string{me},
		"subject": "Real test",
		"body":    "First sentence here. Second sentence here. Third one.\nGrüße",
		"inline_attachments": []map[string]any{
			{"file_name": "pic.png", "mime_type": "image/png", "content_base64": base64.StdEncoding.EncodeToString(png)},
		},
	})
	mustContain(t, out, "Sent, message id <", "Copy saved as Sent/")

	// search finds it, unread, without marking it read.
	got := waitFor(t, cs, "INBOX", "Real test")
	row := got.Mails[0]
	if !row.Unread || row.Attachments != 1 || row.Snippet != "First sentence here. Second sentence here." || row.From != "Test User <"+me+">" {
		t.Fatalf("row = %+v", row)
	}
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 1 {
		t.Fatalf("unread search: %+v", r)
	}

	// read: clean marks it read; raw and attachment work.
	clean := ok(t, cs, "read", map[string]any{"id": row.ID})
	mustContain(t, clean, "subject: Real test", "1. pic.png  image/png", "Third one.\nGrüße")
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 0 {
		t.Errorf("read did not mark the mail read: %+v", r)
	}
	mustContain(t, ok(t, cs, "read", map[string]any{"id": row.ID, "format": "raw"}), "Subject: Real test")
	att := call(t, cs, "read", map[string]any{"id": row.ID, "attachment": 1})
	if att.IsError || len(att.Content) != 2 {
		t.Fatalf("attachment: %s", text(att))
	}
	if ic, isImage := att.Content[1].(*mcp.ImageContent); !isImage || !bytes.Equal(ic.Data, png) {
		t.Errorf("attachment = %#v", att.Content)
	}

	// read html: an HTML mail put in the mailbox with APPEND.
	htmlMail := "From: news@example.org\r\nTo: " + me + "\r\nSubject: Real html\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <a href=\"https://example.org/x\">there</a>.</p>\r\n"
	c := imapConn(t, cfg)
	app := c.Append("INBOX", int64(len(htmlMail)), nil)
	if _, err := app.Write([]byte(htmlMail)); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Wait(); err != nil {
		t.Fatal(err)
	}
	htmlID := waitFor(t, cs, "INBOX", "Real html").Mails[0].ID
	mustContain(t, ok(t, cs, "read", map[string]any{"id": htmlID}), "Hello [there](https://example.org/x).")
	mustContain(t, ok(t, cs, "read", map[string]any{"id": htmlID, "format": "html"}), `<a href="https://example.org/x">there</a>`)

	// send a reply.
	ok(t, cs, "send", map[string]any{"to": []string{me}, "subject": "Re: Real test", "body": "A reply.", "reply_to_id": row.ID})
	reply := waitFor(t, cs, "INBOX", "Re: Real test").Mails[0]
	mustContain(t, ok(t, cs, "read", map[string]any{"id": reply.ID}), "in_reply_to: <")
	if r := search(t, cs, map[string]any{"mailbox": "Sent"}); r.Count != 2 {
		t.Errorf("Sent has %d mails, want 2", r.Count)
	}

	// update: flag, mark unread, move and delete.
	ok(t, cs, "update", map[string]any{"ids": []string{row.ID}, "flagged": true, "read": false})
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 1 || r.Mails[0].ID != row.ID {
		t.Errorf("after mark unread: %+v", r)
	}
	moved := ok(t, cs, "update", map[string]any{"ids": []string{row.ID}, "move_to": "Archive"})
	mustContain(t, moved, `"to": "Archive/`)
	archived := waitFor(t, cs, "Archive", "Real test").Mails[0]
	if !strings.Contains(moved, archived.ID) {
		t.Errorf("update returned %s, but the mail is %s", moved, archived.ID)
	}
	mustContain(t, ok(t, cs, "read", map[string]any{"id": archived.ID}), "subject: Real test")
	ok(t, cs, "update", map[string]any{"ids": []string{htmlID, reply.ID}, "delete": true})
	if r := search(t, cs, map[string]any{"mailbox": "Trash"}); r.Count != 2 {
		t.Errorf("Trash: %+v", r)
	}
	if r := search(t, cs, nil); r.Count != 0 {
		t.Errorf("INBOX is not empty: %+v", r)
	}

	// The flag survived the move.
	sel, err := c.Select("Archive", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		t.Fatal(err)
	}
	if sel.NumMessages != 1 {
		t.Fatalf("Archive has %d mails", sel.NumMessages)
	}
	msgs, err := c.Fetch(imap.SeqSetNum(1), &imap.FetchOptions{Flags: true}).Collect()
	if err != nil {
		t.Fatal(err)
	}
	flagged := false
	for _, f := range msgs[0].Flags {
		flagged = flagged || f == imap.FlagFlagged
	}
	if !flagged {
		t.Errorf("flags in Archive = %v, want \\Flagged", msgs[0].Flags)
	}
}

func tlsFor(caFile string) (*tls.Config, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("no certificate in " + caFile)
	}
	return &tls.Config{RootCAs: roots}, nil
}

// TestRealMailPush: mail sent over SMTP to the real mail server gives one
// signed mail.received webhook, also after a restart.
func TestRealMailPush(t *testing.T) {
	testPush(t, realMail(t))
}
