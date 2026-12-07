package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/server"
	"github.com/djosh34/simple-imap-mcp/internal/testmail"
)

// testCLI runs the CLI against a test server and returns its exit code,
// stdout and stderr.
type testCLI struct {
	server, tokenFile string
}

func start(t *testing.T) *testCLI {
	t.Helper()
	env := testmail.Start(t, testmail.Options{})
	cfg := env.Config(t)
	account, err := mail.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := server.New(account, nil, cfg.MaxAttachmentBytes).Handler("tok")
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(handler)
	t.Cleanup(hs.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &testCLI{server: hs.URL, tokenFile: tokenFile}
}

func (c *testCLI) run(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	args = append(args, "--server", c.server, "--token-file", c.tokenFile)
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// ok runs the CLI and fails the test unless it exits 0.
func (c *testCLI) ok(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	code, out, errOut := c.run(t, stdin, args...)
	if code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, errOut)
	}
	return out
}

func TestCommands(t *testing.T) {
	c := start(t)
	dir := t.TempDir()
	pdf := filepath.Join(dir, "invoice.pdf")
	pdfData := []byte("%PDF-1.4 not really\x00\xff")
	if err := os.WriteFile(pdf, pdfData, 0o600); err != nil {
		t.Fatal(err)
	}

	// send, with the body from stdin and an attachment from a file.
	var sent struct {
		MessageID string `json:"message_id"`
		SentID    string `json:"sent_id"`
	}
	out := c.ok(t, "Hi Bob. Here it is.", "send", "--to", testmail.Username, "--subject", "Invoice", "--body-file", "-", "--attach", pdf)
	if err := json.Unmarshal([]byte(out), &sent); err != nil || !strings.HasPrefix(sent.MessageID, "<") || !strings.HasPrefix(sent.SentID, "Sent/") {
		t.Fatalf("send printed %s (%v)", out, err)
	}

	// search, with flags.
	var found []mail.Row
	out = c.ok(t, "", "search", "--subject", "Invoice", "--unread", "--limit", "5")
	if err := json.Unmarshal([]byte(out), &found); err != nil || len(found) != 1 || found[0].Attachments != 1 {
		t.Fatalf("search printed %s (%v)", out, err)
	}
	id := found[0].ID

	// read: the text as JSON, the attachment and the source as bytes.
	var read struct{ Text string }
	out = c.ok(t, "", "read", id)
	if err := json.Unmarshal([]byte(out), &read); err != nil || !strings.Contains(read.Text, "Hi Bob. Here it is.") || !strings.Contains(read.Text, "invoice.pdf  application/pdf") {
		t.Errorf("read printed %s (%v)", out, err)
	}
	if out := c.ok(t, "", "read", id, "--attachment", "1"); out != string(pdfData) {
		t.Errorf("attachment = %q", out)
	}
	if out := c.ok(t, "", "read", "--format", "raw", id); !strings.Contains(out, "Subject: Invoice\r\n") {
		t.Errorf("raw = %q", out)
	}

	// update: flags after the id, as in "update ID --read --move-to Archive".
	var updated struct{ IDs map[string]string }
	out = c.ok(t, "", "update", id, "--read", "--flag", "--move-to", "Archive")
	if err := json.Unmarshal([]byte(out), &updated); err != nil || !strings.HasPrefix(updated.IDs[id], "Archive/") {
		t.Fatalf("update printed %s (%v)", out, err)
	}
	if out := c.ok(t, "", "search", "--mailbox", "Archive", "--read"); !strings.Contains(out, `"id":"`+updated.IDs[id]+`"`) {
		t.Errorf("Archive: %s", out)
	}
	if out := c.ok(t, "", "update", updated.IDs[id], "--unflag"); out != "{\"ids\":{}}\n" {
		t.Errorf("update without a move printed %s", out)
	}
}

func TestErrors(t *testing.T) {
	c := start(t)
	for _, tc := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"read", "not-an-id"}, 1, "bad id"},
		{[]string{"read"}, 2, "one mail id"},
		{[]string{"send", "--subject", "x"}, 2, "needs --to"},
		{[]string{"search", "--read", "--unread"}, 2, "exclude"},
		{[]string{"search", "--nope"}, 2, "not defined"},
	} {
		code, _, errOut := c.run(t, "", tc.args...)
		if code != tc.code || !strings.Contains(errOut, tc.msg) {
			t.Errorf("%v: exit %d, %q", tc.args, code, errOut)
		}
	}

	// A wrong token is refused.
	if err := os.WriteFile(c.tokenFile, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := c.run(t, "", "search"); code != 1 || !strings.Contains(errOut, "connect") {
		t.Errorf("wrong token: exit %d, %q", code, errOut)
	}
}
