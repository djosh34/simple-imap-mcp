package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/djosh34/simple-imap-mcp/internal/config"
	"github.com/djosh34/simple-imap-mcp/internal/events"
	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/testmail"
)

const token = "test-token"

// bearer adds the listener token to every request.
type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect starts the server's HTTP listener for cfg and returns an MCP client
// session on it, as the CLI would use it.
func connect(t *testing.T, cfg *config.Config) *mcp.ClientSession {
	t.Helper()
	return connectServer(t, newServer(t, cfg))
}

func newServer(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	account, err := mail.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return New(account, nil, cfg.MaxAttachmentBytes)
}

func connectServer(t *testing.T, srv *Server) *mcp.ClientSession {
	t.Helper()
	handler, err := srv.Handler(token)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(handler)
	t.Cleanup(hs.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             hs.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

// ok calls a tool, fails the test on a tool error and returns the text content.
func ok(t *testing.T, cs *mcp.ClientSession, tool string, args any) string {
	t.Helper()
	res := call(t, cs, tool, args)
	if res.IsError {
		t.Fatalf("%s returned an error: %s", tool, text(res))
	}
	return text(res)
}

func text(res *mcp.CallToolResult) string {
	var s []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			s = append(s, tc.Text)
		}
	}
	return strings.Join(s, "\n")
}

type searchResult struct {
	Count int        `json:"count"`
	Mails []mail.Row `json:"mails"`
}

func search(t *testing.T, cs *mcp.ClientSession, args map[string]any) searchResult {
	t.Helper()
	var r searchResult
	if err := json.Unmarshal([]byte(ok(t, cs, "search", args)), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func mustContain(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("missing %q in:\n%s", p, s)
		}
	}
}

const plainMail = "From: Alice <alice@example.com>\r\n" +
	"To: me@example.com\r\n" +
	"Subject: Lunch on Friday\r\n" +
	"Date: Mon, 01 Dec 2026 09:30:00 +0000\r\n" +
	"Message-ID: <lunch@example.com>\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Hi! Are you free for lunch on Friday? I was thinking of the noodle place. Let me know by Thursday.\r\n"

const htmlMail = "From: =?utf-8?q?Bj=C3=B6rn?= <bjorn@example.org>\r\n" +
	"To: me@example.com\r\n" +
	"Subject: Weekly news\r\n" +
	"Date: Wed, 03 Dec 2026 10:00:00 +0000\r\n" +
	"Message-ID: <news@example.org>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/html; charset=iso-8859-1\r\n" +
	"Content-Transfer-Encoding: quoted-printable\r\n" +
	"\r\n" +
	"<html><head><style>p{color:red}</style></head><body>" +
	"<p style=3D\"display:none\">preheader</p>" +
	"<p>Caf=E9 opens soon. Read <a href=3D\"https://example.org/a/very/long/link?x=3D1\">the plan</a>.</p>" +
	"<img src=3D\"https://t.example.org/p.gif\" width=3D\"1\" height=3D\"1\"></body></html>\r\n"

func attachmentMail(png, pdf []byte) string {
	return "From: bob@example.org\r\n" +
		"To: me@example.com\r\n" +
		"Subject: Two files\r\n" +
		"Date: Fri, 05 Dec 2026 11:15:00 +0000\r\n" +
		"Message-ID: <files@example.org>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b1\r\n" +
		"\r\n" +
		"--b1\r\n" +
		"Content-Type: multipart/alternative; boundary=b2\r\n" +
		"\r\n" +
		"--b2\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Here are the files. One picture and one PDF. Enjoy.\r\n" +
		"--b2\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>Here are the <b>files</b>.</p>\r\n" +
		"--b2--\r\n" +
		"--b1\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Disposition: attachment; filename=picture.png\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString(png) + "\r\n" +
		"--b1\r\n" +
		"Content-Type: application/pdf\r\n" +
		"Content-Disposition: attachment; filename=doc.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString(pdf) + "\r\n" +
		"--b1--\r\n"
}

var (
	pngData = []byte("\x89PNG\r\n\x1a\nnot really a png")
	pdfData = []byte("%PDF-1.4 not really a pdf")
)

// seed starts a test mail server with three mails in INBOX (UID 1 to 3,
// UIDVALIDITY 1) and returns a session on the server.
func seed(t *testing.T, opts testmail.Options) (*testmail.Env, *mcp.ClientSession) {
	t.Helper()
	env := testmail.Start(t, opts)
	env.Append(t, "INBOX", []byte(plainMail))
	env.Append(t, "INBOX", []byte(htmlMail), imap.FlagSeen)
	env.Append(t, "INBOX", []byte(attachmentMail(pngData, pdfData)))
	return env, connect(t, env.Config(t))
}

func inboxID(t *testing.T, cs *mcp.ClientSession, subject string) string {
	t.Helper()
	for _, m := range search(t, cs, map[string]any{"subject": subject}).Mails {
		return m.ID
	}
	t.Fatalf("no mail with subject %q", subject)
	return ""
}

func TestToolList(t *testing.T) {
	_, cs := seed(t, testmail.Options{})
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	readOnly := map[string]bool{}
	for _, tool := range res.Tools {
		readOnly[tool.Name] = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		if tool.Name == "send" {
			if fmt.Sprint(tool.Meta["openai/fileParams"]) != "[attachments]" {
				t.Errorf("send meta = %v", tool.Meta)
			}
		}
	}
	want := map[string]bool{"search": true, "read": true, "send": false, "update": false}
	if fmt.Sprint(readOnly) != fmt.Sprint(want) {
		t.Errorf("tools and readOnlyHint = %v, want %v", readOnly, want)
	}
}

func TestListenerNeedsToken(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	account, err := mail.New(env.Config(t))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(account, nil, 1<<20).Handler(token)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(handler)
	defer hs.Close()
	for _, auth := range []string{"", "Bearer wrong"} {
		req, err := http.NewRequest(http.MethodPost, hs.URL+"/mcp", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("auth %q: status %d, want 401", auth, resp.StatusCode)
		}
	}
}

func TestSearch(t *testing.T) {
	_, cs := seed(t, testmail.Options{})

	all := search(t, cs, nil)
	var subjects []string
	for _, m := range all.Mails {
		subjects = append(subjects, m.Subject)
	}
	if got := strings.Join(subjects, ","); got != "Two files,Weekly news,Lunch on Friday" {
		t.Fatalf("order = %s, want newest first", got)
	}
	files, news, lunch := all.Mails[0], all.Mails[1], all.Mails[2]
	if lunch.ID != "INBOX/1/1" || !lunch.Unread || lunch.From != "Alice <alice@example.com>" {
		t.Errorf("lunch row = %+v", lunch)
	}
	if lunch.Snippet != "Hi! Are you free for lunch on Friday?" {
		t.Errorf("snippet = %q", lunch.Snippet)
	}
	if news.Unread || news.From != "Björn <bjorn@example.org>" || news.Snippet != "Café opens soon. Read [the plan](https://example.org/a/very/long/link?x=1)." {
		t.Errorf("news row = %+v", news)
	}
	if files.Attachments != 2 || files.Snippet != "Here are the files. One picture and one PDF." {
		t.Errorf("files row = %+v", files)
	}

	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 2 {
		t.Errorf("unread: %d mails, want 2", r.Count)
	}
	if r := search(t, cs, map[string]any{"unread": false}); r.Count != 1 || r.Mails[0].Subject != "Weekly news" {
		t.Errorf("read: %+v", r)
	}
	if r := search(t, cs, map[string]any{"from": "alice"}); r.Count != 1 {
		t.Errorf("from: %+v", r)
	}
	if r := search(t, cs, map[string]any{"text": "noodle"}); r.Count != 1 {
		t.Errorf("text: %+v", r)
	}
	if r := search(t, cs, map[string]any{"limit": 1}); r.Count != 1 || r.Mails[0].Subject != "Two files" {
		t.Errorf("limit: %+v", r)
	}
	if r := search(t, cs, map[string]any{"mailbox": "Archive"}); r.Count != 0 {
		t.Errorf("Archive: %+v", r)
	}
	res := call(t, cs, "search", map[string]any{"since": "yesterday"})
	if !res.IsError {
		t.Error("bad date: no error")
	}

	// Searching did not mark anything read.
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 2 {
		t.Errorf("search marked mail read")
	}
}

func TestRead(t *testing.T) {
	_, cs := seed(t, testmail.Options{})

	clean := ok(t, cs, "read", map[string]any{"id": "INBOX/1/1"})
	mustContain(t, clean,
		"id: INBOX/1/1\n",
		"from: Alice <alice@example.com>\n",
		"subject: Lunch on Friday\n",
		"message_id: <lunch@example.com>\n",
		"date: 2026-12-01T09:30:00Z\n",
		"attachments: none\n",
		"Let me know by Thursday.")
	if r := search(t, cs, map[string]any{"unread": true}); slices.ContainsFunc(r.Mails, func(m mail.Row) bool { return m.ID == "INBOX/1/1" }) {
		t.Error("read did not mark the mail read")
	}

	news := ok(t, cs, "read", map[string]any{"id": "INBOX/1/2"})
	mustContain(t, news, "from: Björn <bjorn@example.org>", "Café opens soon. Read [the plan](https://example.org/a/very/long/link?x=1).")
	if strings.Contains(news, "preheader") || strings.Contains(news, "color:red") {
		t.Errorf("hidden text in clean view:\n%s", news)
	}
	html := ok(t, cs, "read", map[string]any{"id": "INBOX/1/2", "format": "html"})
	mustContain(t, html, `<p style="display:none">preheader</p>`, "Café")
	raw := ok(t, cs, "read", map[string]any{"id": "INBOX/1/1", "format": "raw"})
	if raw != plainMail {
		t.Errorf("raw = %q", raw)
	}

	files := ok(t, cs, "read", map[string]any{"id": "INBOX/1/3"})
	mustContain(t, files,
		"1. picture.png  image/png  24 bytes",
		"2. doc.pdf  application/pdf  25 bytes",
		"Here are the files. One picture and one PDF. Enjoy.")
	if strings.Contains(files, "<b>") {
		t.Errorf("clean view used the HTML part although there is text/plain:\n%s", files)
	}

	img := call(t, cs, "read", map[string]any{"id": "INBOX/1/3", "attachment": 1})
	if len(img.Content) != 2 {
		t.Fatalf("image attachment: %d content blocks", len(img.Content))
	}
	if ic, isImage := img.Content[1].(*mcp.ImageContent); !isImage || !bytes.Equal(ic.Data, pngData) || ic.MIMEType != "image/png" {
		t.Errorf("attachment 1 = %#v, want an image block with the PNG", img.Content[1])
	}
	pdf := call(t, cs, "read", map[string]any{"id": "INBOX/1/3", "attachment": 2})
	if er, isRes := pdf.Content[1].(*mcp.EmbeddedResource); !isRes || !bytes.Equal(er.Resource.Blob, pdfData) || er.Resource.MIMEType != "application/pdf" {
		t.Errorf("attachment 2 = %#v, want an embedded resource with the PDF bytes", pdf.Content[1])
	}

	for _, bad := range []map[string]any{
		{"id": "INBOX/1/3", "attachment": 3},
		{"id": "INBOX/2/1"}, // stale UIDVALIDITY
		{"id": "INBOX/1/99"},
		{"id": "nonsense"},
		{"id": "INBOX/1/1", "format": "pdf"},
		{"id": "INBOX/1/1", "format": "html"}, // no HTML part
		{"id": "INBOX/1/1", "extra": true},
	} {
		if res := call(t, cs, "read", bad); !res.IsError {
			t.Errorf("read %v: no error", bad)
		}
	}
	stale := text(call(t, cs, "read", map[string]any{"id": "INBOX/2/1"}))
	mustContain(t, stale, "stale")
}

func TestReadNon8bitRawIsBlob(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	latin1 := "From: a@example.com\r\nSubject: x\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: 8bit\r\n\r\nCaf\xe9\r\n"
	env.Append(t, "INBOX", []byte(latin1))
	cs := connect(t, env.Config(t))
	res := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "format": "raw"})
	er, isRes := res.Content[len(res.Content)-1].(*mcp.EmbeddedResource)
	if !isRes || string(er.Resource.Blob) != latin1 {
		t.Fatalf("raw of 8-bit mail = %#v, want the exact bytes as a blob", res.Content)
	}
	mustContain(t, ok(t, cs, "read", map[string]any{"id": "INBOX/1/1"}), "Café")
}

func TestReadOverTunnelLimit(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	big := make([]byte, 8<<20) // 8 MiB is over 10 MiB once base64 encoded
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	env.Append(t, "INBOX", []byte(attachmentMail(pngData, big)))
	cs := connect(t, env.Config(t))
	res := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "attachment": 2})
	if !res.IsError {
		t.Fatal("no error for a result over the tunnel limit")
	}
	mustContain(t, text(res), "bytes encoded, over the", "limit of the tunnel")
	// The clean view of the same mail still works.
	ok(t, cs, "read", map[string]any{"id": "INBOX/1/1"})
}

func TestSendAndReceive(t *testing.T) {
	env, cs := seed(t, testmail.Options{})
	out := ok(t, cs, "send", map[string]any{
		"to":          []string{"Alice <alice@example.com>"},
		"cc":          []string{"carol@example.com"},
		"bcc":         []string{"hidden@example.com"},
		"subject":     "Re: Lunch on Friday",
		"body":        "Yes, Friday works. Grüße!",
		"reply_to_id": "INBOX/1/1",
		"inline_attachments": []map[string]any{
			{"file_name": "notes.txt", "mime_type": "text/plain", "content_base64": base64.StdEncoding.EncodeToString([]byte("bring cash"))},
		},
	})
	mustContain(t, out, "Sent, message id <", "Copy saved as Sent/")

	delivered := env.Delivered()
	if len(delivered) != 1 {
		t.Fatalf("%d mails delivered, want 1", len(delivered))
	}
	raw := string(delivered[0])
	mustContain(t, raw, "In-Reply-To: <lunch@example.com>", "References: <lunch@example.com>", `From: "Me" <me@example.com>`, "Cc: <carol@example.com>")
	if strings.Contains(raw, "hidden@example.com") {
		t.Error("Bcc address is in the sent mail")
	}

	// The SMTP test server put it in INBOX: receive it over IMAP.
	got := search(t, cs, map[string]any{"subject": "Re: Lunch"})
	if got.Count != 1 || got.Mails[0].Attachments != 1 {
		t.Fatalf("received: %+v", got)
	}
	read := ok(t, cs, "read", map[string]any{"id": got.Mails[0].ID})
	mustContain(t, read, "in_reply_to: <lunch@example.com>", "Yes, Friday works. Grüße!", "1. notes.txt  text/plain  10 bytes")
	att := ok(t, cs, "read", map[string]any{"id": got.Mails[0].ID, "attachment": 1})
	mustContain(t, att, "notes.txt")

	sent := search(t, cs, map[string]any{"mailbox": "Sent"})
	if sent.Count != 1 || sent.Mails[0].Unread {
		t.Errorf("Sent copy: %+v", sent)
	}
}

func TestSendSentCopyFails(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	cfg.IMAP.SentMailbox = "NoSuchMailbox"
	cs := connect(t, cfg)
	res := call(t, cs, "send", map[string]any{"to": []string{"a@example.com"}, "subject": "hi", "body": "hello"})
	if res.IsError {
		t.Fatalf("send reported an error although SMTP accepted the mail: %s", text(res))
	}
	mustContain(t, text(res), "Sent, message id <", "Saving the copy to Sent failed", "do not send it again")
	if len(env.Delivered()) != 1 {
		t.Error("mail was not delivered")
	}
}

func TestSendErrors(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	cfg.MaxAttachmentBytes = 10
	cs := connect(t, cfg)
	for _, bad := range []map[string]any{
		{"to": []string{"not an address"}, "subject": "x", "body": "x"},
		{"to": []string{}, "subject": "x", "body": "x"},
		{"to": []string{"a@example.com"}, "subject": "x", "body": "x", "reply_to_id": "INBOX/1/42"},
		{"to": []string{"a@example.com"}, "subject": "x", "body": "x", "inline_attachments": []map[string]any{
			{"file_name": "big.bin", "content_base64": base64.StdEncoding.EncodeToString(make([]byte, 11))},
		}},
	} {
		if res := call(t, cs, "send", bad); !res.IsError {
			t.Errorf("send %v: no error", bad)
		}
	}
	if n := len(env.Delivered()); n != 0 {
		t.Errorf("%d mails went out from failed sends", n)
	}
}

func TestSendDownloadsChatGPTFiles(t *testing.T) {
	file := []byte("%PDF-1.4 the invoice")
	files := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") != "ok" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "text/calendar; method=REQUEST")
		_, _ = w.Write(file)
	}))
	defer files.Close()

	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	cfg.MaxAttachmentBytes = int64(len(file))
	srv := newServer(t, cfg)
	srv.httpClient.Transport = files.Client().Transport // trusts the test certificate
	cs := connectServer(t, srv)

	ok(t, cs, "send", map[string]any{
		"to": []string{"a@example.com"}, "subject": "invoice", "body": "attached",
		"attachments": []map[string]any{{"download_url": files.URL + "/f?sig=ok", "file_id": "file_1", "file_name": "invoice.pdf"}},
	})
	raw := string(env.Delivered()[0])
	mustContain(t, raw, `filename=invoice.pdf`, "Content-Type: text/calendar; method=REQUEST", base64.StdEncoding.EncodeToString(file))

	// A second copy of the file is over the budget of one send.
	twice := []map[string]any{
		{"download_url": files.URL + "/f?sig=ok", "file_id": "file_1"},
		{"download_url": files.URL + "/f?sig=ok", "file_id": "file_2"},
	}
	res := call(t, cs, "send", map[string]any{"to": []string{"a@example.com"}, "subject": "x", "body": "x", "attachments": twice})
	if !res.IsError || !strings.Contains(text(res), "limit per send") {
		t.Errorf("over budget: %s", text(res))
	}
	res = call(t, cs, "send", map[string]any{"to": []string{"a@example.com"}, "subject": "x", "body": "x",
		"attachments": []map[string]any{{"download_url": files.URL + "/f?sig=bad", "file_id": "file_3"}}})
	if !res.IsError || !strings.Contains(text(res), "HTTP 403") {
		t.Errorf("failed download: %s", text(res))
	}
	res = call(t, cs, "send", map[string]any{"to": []string{"a@example.com"}, "subject": "x", "body": "x",
		"attachments": []map[string]any{{"download_url": "http://127.0.0.1:1/f", "file_id": "file_4"}}})
	if !res.IsError || !strings.Contains(text(res), "must be https") {
		t.Errorf("http download_url: %s", text(res))
	}
	if len(env.Delivered()) != 1 {
		t.Error("a failed send delivered mail")
	}
}

// Attachments keep their bytes: no charset conversion, any image type is an image.
func TestReadAttachmentBytes(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	raw := "From: a@example.com\r\nSubject: csv\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nsee files\r\n" +
		"--b\r\nContent-Type: text/csv; charset=iso-8859-1\r\nContent-Disposition: attachment; filename=list.csv\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte("caf\xe9")) + "\r\n" +
		"--b\r\nContent-Type: image/tiff\r\nContent-Disposition: attachment; filename=scan.tif\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte("II*\x00tiff")) + "\r\n--b--\r\n"
	env.Append(t, "INBOX", []byte(raw))
	cs := connect(t, env.Config(t))
	csv := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "attachment": 1})
	if csv.IsError || len(csv.Content) != 2 {
		t.Fatalf("csv attachment: %s", text(csv))
	}
	if er, isRes := csv.Content[1].(*mcp.EmbeddedResource); !isRes || string(er.Resource.Blob) != "caf\xe9" {
		t.Errorf("csv attachment = %#v, want the original bytes", csv.Content[1])
	}
	tif := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "attachment": 2})
	if tif.IsError || len(tif.Content) != 2 {
		t.Fatalf("tiff attachment: %s", text(tif))
	}
	if ic, isImage := tif.Content[1].(*mcp.ImageContent); !isImage || string(ic.Data) != "II*\x00tiff" || ic.MIMEType != "image/tiff" {
		t.Errorf("tiff attachment = %#v, want an image block", tif.Content[1])
	}
}

// The CLI sends attachments base64 encoded in the request; 25 MB has to fit.
func TestSend25MBThroughListener(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	cs := connect(t, env.Config(t))

	// A file labelled with another charset goes out with its bytes unchanged.
	ok(t, cs, "send", map[string]any{
		"to": []string{"a@example.com"}, "subject": "csv", "body": "list",
		"inline_attachments": []map[string]any{{"file_name": "l.csv", "mime_type": "text/csv; charset=iso-8859-1", "content_base64": base64.StdEncoding.EncodeToString([]byte("caf\xe9"))}},
	})
	csv, err := mail.Parse(env.Delivered()[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(csv.Attachments) != 1 || string(csv.Attachments[0].Data) != "caf\xe9" || csv.Attachments[0].Type != "text/csv" {
		t.Fatalf("csv attachment = %+v", csv.Attachments)
	}
	mustContain(t, string(env.Delivered()[0]), "Content-Type: text/csv; charset=iso-8859-1")

	// A file declared as multipart goes out as plain bytes; the mail stays readable.
	inner := "--x\r\nContent-Type: text/plain\r\n\r\nhi\r\n--x--\r\n"
	ok(t, cs, "send", map[string]any{
		"to": []string{"a@example.com"}, "subject": "mp", "body": "see file",
		"inline_attachments": []map[string]any{{"file_name": "part.txt", "mime_type": "multipart/alternative; boundary=x", "content_base64": base64.StdEncoding.EncodeToString([]byte(inner))}},
	})
	mp, err := mail.Parse(env.Delivered()[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(mp.Attachments) != 1 || string(mp.Attachments[0].Data) != inner || mp.Attachments[0].Type != "application/octet-stream" {
		t.Fatalf("multipart attachment = %+v", mp.Attachments)
	}

	data := make([]byte, 25_000_000)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	ok(t, cs, "send", map[string]any{
		"to": []string{"a@example.com"}, "subject": "big", "body": "see attachment",
		"inline_attachments": []map[string]any{{"file_name": "big.bin", "content_base64": base64.StdEncoding.EncodeToString(data)}},
	})
	if len(env.Delivered()) != 3 {
		t.Fatal("not delivered")
	}
	m, err := mail.Parse(env.Delivered()[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Attachments) != 1 || !bytes.Equal(m.Attachments[0].Data, data) {
		t.Error("attachment bytes differ")
	}
}

func TestUpdate(t *testing.T) {
	_, cs := seed(t, testmail.Options{})

	ok(t, cs, "update", map[string]any{"ids": []string{"INBOX/1/1", "INBOX/1/3"}, "read": true, "flagged": true})
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 0 {
		t.Errorf("still unread: %+v", r)
	}
	ok(t, cs, "update", map[string]any{"ids": []string{"INBOX/1/1"}, "read": false})
	if r := search(t, cs, map[string]any{"unread": true}); r.Count != 1 {
		t.Errorf("mark unread: %+v", r)
	}

	out := ok(t, cs, "update", map[string]any{"ids": []string{"INBOX/1/1"}, "move_to": "Archive"})
	mustContain(t, out, `"from": "INBOX/1/1"`, `"to": "Archive/`)
	if r := search(t, cs, map[string]any{"mailbox": "Archive"}); r.Count != 1 || r.Mails[0].Subject != "Lunch on Friday" {
		t.Errorf("Archive: %+v", r)
	}

	out = ok(t, cs, "update", map[string]any{"ids": []string{"INBOX/1/2"}, "delete": true})
	mustContain(t, out, `"to": "Trash/`)
	if r := search(t, cs, map[string]any{"mailbox": "Trash"}); r.Count != 1 {
		t.Errorf("Trash: %+v", r)
	}
	if r := search(t, cs, nil); r.Count != 1 {
		t.Errorf("INBOX after moves: %+v", r)
	}

	for _, bad := range []map[string]any{
		{"ids": []string{"INBOX/1/3", "INBOX/1/1"}, "read": true}, // 1 was moved
		{"ids": []string{"INBOX/1/3"}},
		{"ids": []string{"INBOX/1/3"}, "move_to": "Archive", "delete": true},
		{"ids": []string{"INBOX/1/3"}, "move_to": "NoSuchMailbox"},
		{"ids": []string{}},
	} {
		if res := call(t, cs, "update", bad); !res.IsError {
			t.Errorf("update %v: no error", bad)
		}
	}
	res := call(t, cs, "update", map[string]any{"ids": []string{"INBOX/1/3"}, "move_to": "NoSuchMailbox", "flagged": false})
	if !res.IsError || !strings.Contains(text(res), "already made") {
		t.Errorf("failed move after a flag change: %s", text(res))
	}
	if r := search(t, cs, map[string]any{"subject": "Two files"}); r.Count != 1 || r.Mails[0].Unread {
		t.Errorf("a failed update changed mail: %+v", r)
	}
}

// Without MOVE, go-imap falls back to COPY, STORE and EXPUNGE.
func TestUpdateWithoutMove(t *testing.T) {
	_, cs := seed(t, testmail.Options{Caps: imap.CapSet{imap.CapIMAP4rev1: {}}})
	out := ok(t, cs, "update", map[string]any{"ids": []string{inboxID(t, cs, "Lunch")}, "move_to": "Archive"})
	mustContain(t, out, `"from": "INBOX/1/1"`)
	if r := search(t, cs, map[string]any{"mailbox": "Archive"}); r.Count != 1 {
		t.Errorf("Archive: %+v", r)
	}
	if r := search(t, cs, nil); r.Count != 2 {
		t.Errorf("INBOX: %+v", r)
	}
}

// A part that does not decode leaves the rest of the mail readable.
func TestBrokenPart(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	raw := "From: a@example.com\r\nSubject: broken\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nThe plain text is fine. It has two sentences.\r\n" +
		"--b\r\nContent-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!not base64!!!\r\n--b--\r\n"
	raw = strings.Replace(raw, "multipart/alternative", "multipart/mixed", 1)
	raw = strings.Replace(raw, "--b--\r\n", "--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=x.pdf\r\n"+
		"Content-Transfer-Encoding: x-unknown\r\n\r\nabc\r\n--b--\r\n", 1)
	env.Append(t, "INBOX", []byte(raw))
	cs := connect(t, env.Config(t))
	if r := search(t, cs, nil); r.Mails[0].Snippet != "The plain text is fine. It has two sentences." {
		t.Errorf("snippet = %q", r.Mails[0].Snippet)
	}
	mustContain(t, ok(t, cs, "read", map[string]any{"id": "INBOX/1/1"}), "The plain text is fine.")
	if res := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "format": "html"}); !res.IsError {
		t.Error("format html of a broken HTML part: no error")
	}
	if res := call(t, cs, "read", map[string]any{"id": "INBOX/1/1", "attachment": 1}); !res.IsError {
		t.Error("attachment with an unknown transfer encoding: no error")
	}
}

// The HTTP listener serves only the tools; events are for the tunnel.
func TestListenerHasNoEvents(t *testing.T) {
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	account, err := mail.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := events.Load(filepath.Join(t.TempDir(), "state.json"), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(account, ev, cfg.MaxAttachmentBytes).Handler(token)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(handler)
	defer hs.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	if err := mcp.AddSendingCustomMethod[*events.ListParams, *events.ListResult](c, "events/list"); err != nil {
		t.Fatal(err)
	}
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             hs.URL + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if _, err := mcp.CallCustomMethod[*events.ListParams, *events.ListResult](context.Background(), cs, "events/list", &events.ListParams{}); err == nil {
		t.Error("events/list works on the HTTP listener")
	}
}

// When the caller hangs up, the tool call ends and closes its IMAP
// connection, even when the IMAP server never answers.
func TestCallerHangsUpOnStalledIMAP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn // never answers, not even the TLS handshake
		}
	}()
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IMAP.Port, err = strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}
	cs := connectServer(t, newServer(t, cfg))

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "search", Arguments: map[string]any{}}); err == nil {
		t.Fatal("search on a stalled IMAP server returned")
	}
	conn := <-accepted
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Read the ClientHello, then wait for the close.
	buf := make([]byte, 4096)
	for {
		if _, err := conn.Read(buf); err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("the IMAP connection stayed open after the caller hung up")
			}
			return
		}
	}
}
