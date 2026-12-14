package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "mail_password", "hunter2\n")
	write(t, dir, "token", "tok\n")
	write(t, dir, "tunnel_key", "sk-test\n")
	write(t, dir, "tunnel_id", "tunnel_123\n")
	yaml := strings.ReplaceAll(`
listen: 127.0.0.1:8765
token_file: DIR/token
state_file: DIR/state.json
imap:
  host: imap.example.com
  port: 993
  username: me@example.com
  password_file: DIR/mail_password
  sent_mailbox: Sent
  trash_mailbox: Trash
smtp:
  host: smtp.example.com
  port: 465
  username: me@example.com
  password_file: DIR/mail_password
  from_address: me@example.com
  from_name: Me
tunnel:
  id_file: DIR/tunnel_id
  key_file: DIR/tunnel_key
`, "DIR", dir)
	c, err := Load(write(t, dir, "config.yaml", yaml))
	if err != nil {
		t.Fatal(err)
	}
	if c.IMAP.Password != "hunter2" || c.SMTP.Password != "hunter2" || c.Token != "tok" || c.Tunnel.Key != "sk-test" || c.Tunnel.ID != "tunnel_123" {
		t.Errorf("secrets not read: %+v", c)
	}
	if c.MaxAttachmentBytes != DefaultMaxAttachmentBytes {
		t.Errorf("max_attachment_bytes = %d, want the default", c.MaxAttachmentBytes)
	}

	for name, bad := range map[string]string{
		"unknown key":      yaml + "extra: 1\n",
		"missing secret":   strings.ReplaceAll(yaml, "/token", "/nope"),
		"missing trash":    strings.ReplaceAll(yaml, "  trash_mailbox: Trash\n", ""),
		"tunnel, no state": strings.ReplaceAll(yaml, "state_file: "+dir+"/state.json\n", ""),
		"nothing to serve": strings.ReplaceAll(strings.ReplaceAll(yaml, "listen: 127.0.0.1:8765\n", ""), "  id_file: "+dir+"/tunnel_id\n", ""),
	} {
		bad = strings.ReplaceAll(bad, "DIR", dir)
		if _, err := Load(write(t, dir, "bad.yaml", bad)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// The example config in the repo root uses only known keys and is complete.
func TestExampleConfig(t *testing.T) {
	b, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	if err := c.check(); err != nil {
		t.Fatal(err)
	}
}

// The CLI reads listen and token_file and ignores the rest, so a full
// server config works without its mail secrets.
func TestLoadClient(t *testing.T) {
	dir := t.TempDir()
	token := write(t, dir, "token", "tok\n")
	full := "listen: 0.0.0.0:8765\ntoken_file: " + token + "\nimap:\n  password_file: /nope\n"
	c, err := LoadClient(write(t, dir, "config.yaml", full))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "0.0.0.0:8765" || c.Token != "tok" {
		t.Errorf("client = %+v", c)
	}
	for name, bad := range map[string]string{
		"no listen":     "token_file: " + token + "\n",
		"no token_file": "listen: 127.0.0.1:8765\n",
		"no token":      "listen: 127.0.0.1:8765\ntoken_file: " + dir + "/nope\n",
		"not yaml":      "listen: [\n",
	} {
		if _, err := LoadClient(write(t, dir, "bad.yaml", bad)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := LoadClient(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("missing file: no error")
	}
}
