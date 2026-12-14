package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/djosh34/simple-imap-mcp/internal/mail"
	"github.com/djosh34/simple-imap-mcp/internal/server"
	"github.com/djosh34/simple-imap-mcp/internal/testmail"
)

// testCLI runs the CLI against a test server and returns its exit code,
// stdout and stderr.
type testCLI struct {
	config, tokenFile string
}

// writeConfig writes a config with listen and token_file in dir, and keys
// the CLI ignores.
func writeConfig(t *testing.T, dir, listen, tokenFile string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	yaml := "listen: " + listen + "\ntoken_file: " + tokenFile + "\nimap:\n  password_file: /nope\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The server listens on 127.0.0.1; the config says all addresses, as
	// in a container, and the CLI calls loopback.
	_, port, err := net.SplitHostPort(strings.TrimPrefix(hs.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return &testCLI{config: writeConfig(t, dir, "0.0.0.0:"+port, tokenFile), tokenFile: tokenFile}
}

// run runs the CLI with --config after the arguments.
func (c *testCLI) run(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	return c.runArgs(t, stdin, append(args, "--config", c.config)...)
}

func (c *testCLI) runArgs(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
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

	// search, with flags, and --config before the command.
	var found []mail.Row
	code, out, errOut := c.runArgs(t, "", "--config="+c.config, "search", "--subject", "Invoice", "--unread", "--limit", "5")
	if err := json.Unmarshal([]byte(out), &found); code != 0 || err != nil || len(found) != 1 || found[0].Attachments != 1 {
		t.Fatalf("search: exit %d, printed %s (%v) %s", code, out, err, errOut)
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

	// --config before the command works too.
	if code, _, errOut := c.runArgs(t, "", "--config", c.config, "read"); code != 2 || !strings.Contains(errOut, "one mail id") {
		t.Errorf("--config first: exit %d, %q", code, errOut)
	}
	// A config without listen is an error.
	noListen := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(noListen, []byte("token_file: "+c.tokenFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := c.runArgs(t, "", "search", "--config", noListen); code != 1 || !strings.Contains(errOut, "no listen") {
		t.Errorf("no listen: exit %d, %q", code, errOut)
	}

	// A wrong token is refused.
	if err := os.WriteFile(c.tokenFile, []byte("wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := c.run(t, "", "search"); code != 1 || !strings.Contains(errOut, "connect") {
		t.Errorf("wrong token: exit %d, %q", code, errOut)
	}
}

// A server that never answers gives an error after the timeout.
func TestTimeout(t *testing.T) {
	stop := make(chan struct{})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-stop
	}))
	t.Cleanup(hs.Close)
	t.Cleanup(func() { close(stop) }) // runs before hs.Close
	old := timeout
	timeout = 200 * time.Millisecond
	t.Cleanup(func() { timeout = old })
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &testCLI{config: writeConfig(t, dir, strings.TrimPrefix(hs.URL, "http://"), tokenFile)}
	if code, _, errOut := c.run(t, "", "search"); code != 1 || !strings.Contains(errOut, "no answer from") {
		t.Errorf("exit %d, %q", code, errOut)
	}
}

func TestIsCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"search"}, true},
		{[]string{"--config", "x", "read", "ID"}, true},
		{[]string{"-config=x", "update"}, true},
		{[]string{"-config", "x"}, false},
		{[]string{"--config", "search"}, false},
		{[]string{"serve"}, false},
		{nil, false},
	} {
		if got := IsCommand(tc.args); got != tc.want {
			t.Errorf("IsCommand(%q) = %v", tc.args, got)
		}
	}
}
