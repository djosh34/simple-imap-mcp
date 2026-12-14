// Package config reads the one YAML config file into one struct.
// Secrets and the tunnel id are never in the YAML; it only holds paths to
// files with them.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

// DefaultMaxAttachmentBytes is the attachment budget per send when the config sets none.
const DefaultMaxAttachmentBytes = 25 << 20

type Config struct {
	// Listen is the address of the HTTP listener for the CLI, for example 127.0.0.1:8765.
	// Empty means no listener.
	Listen    string `yaml:"listen"`
	TokenFile string `yaml:"token_file"`

	// MaxAttachmentBytes caps the total size of all attachments of one send,
	// downloaded or inline.
	MaxAttachmentBytes int64 `yaml:"max_attachment_bytes"`

	// StateFile keeps the event subscriptions and the last mail reported
	// as new, so both survive a restart. Needed with the tunnel.
	StateFile string `yaml:"state_file"`

	IMAP   IMAP   `yaml:"imap"`
	SMTP   SMTP   `yaml:"smtp"`
	Tunnel Tunnel `yaml:"tunnel"`

	// Token is read from TokenFile.
	Token string `yaml:"-"`
}

type IMAP struct {
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"` // implicit TLS, usually 993
	Username     string `yaml:"username"`
	PasswordFile string `yaml:"password_file"`
	// CAFile is an optional PEM file with the CA that signed the server
	// certificate. Empty means the system roots.
	CAFile string `yaml:"ca_file"`
	// SentMailbox gets a copy of every sent mail.
	SentMailbox string `yaml:"sent_mailbox"`
	// TrashMailbox is where delete moves mail to.
	TrashMailbox string `yaml:"trash_mailbox"`

	Password string `yaml:"-"`
}

type SMTP struct {
	Host         string `yaml:"host"`
	Port         int    `yaml:"port"`
	StartTLS     bool   `yaml:"starttls"` // false: implicit TLS (465), true: STARTTLS (587)
	Username     string `yaml:"username"`
	PasswordFile string `yaml:"password_file"`
	CAFile       string `yaml:"ca_file"`
	FromAddress  string `yaml:"from_address"`
	FromName     string `yaml:"from_name"`

	Password string `yaml:"-"`
}

// Tunnel is the OpenAI Secure MCP Tunnel. Empty IDFile means no tunnel.
type Tunnel struct {
	IDFile  string `yaml:"id_file"`
	KeyFile string `yaml:"key_file"`

	ID  string `yaml:"-"`
	Key string `yaml:"-"`
}

// Load reads and checks the config at path and reads every secret file it names.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.MaxAttachmentBytes == 0 {
		c.MaxAttachmentBytes = DefaultMaxAttachmentBytes
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if c.IMAP.Password, err = readSecret(c.IMAP.PasswordFile); err != nil {
		return nil, err
	}
	if c.SMTP.Password, err = readSecret(c.SMTP.PasswordFile); err != nil {
		return nil, err
	}
	if c.Listen != "" {
		if c.Token, err = readSecret(c.TokenFile); err != nil {
			return nil, err
		}
	}
	if c.Tunnel.IDFile != "" {
		if c.Tunnel.ID, err = readSecret(c.Tunnel.IDFile); err != nil {
			return nil, err
		}
		if c.Tunnel.Key, err = readSecret(c.Tunnel.KeyFile); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func (c *Config) check() error {
	var missing []string
	need := func(name, v string) {
		if v == "" {
			missing = append(missing, name)
		}
	}
	need("imap.host", c.IMAP.Host)
	need("imap.username", c.IMAP.Username)
	need("imap.password_file", c.IMAP.PasswordFile)
	need("imap.sent_mailbox", c.IMAP.SentMailbox)
	need("imap.trash_mailbox", c.IMAP.TrashMailbox)
	need("smtp.host", c.SMTP.Host)
	need("smtp.username", c.SMTP.Username)
	need("smtp.password_file", c.SMTP.PasswordFile)
	need("smtp.from_address", c.SMTP.FromAddress)
	if c.IMAP.Port == 0 {
		missing = append(missing, "imap.port")
	}
	if c.SMTP.Port == 0 {
		missing = append(missing, "smtp.port")
	}
	if c.Listen != "" {
		need("token_file", c.TokenFile)
	}
	if c.Tunnel.IDFile != "" {
		need("tunnel.key_file", c.Tunnel.KeyFile)
		need("state_file", c.StateFile)
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	if c.Listen == "" && c.Tunnel.IDFile == "" {
		return errors.New("set listen, tunnel.id_file or both, or nothing can reach the server")
	}
	if c.MaxAttachmentBytes < 0 {
		return errors.New("max_attachment_bytes must be positive")
	}
	return nil
}

func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("secret file %s is empty", path)
	}
	return s, nil
}

// Client is the part of the config the CLI uses: the listener address and
// the token file. The CLI reads only these keys, so it needs none of the
// mail secrets.
type Client struct {
	Listen    string `yaml:"listen"`
	TokenFile string `yaml:"token_file"`

	// Token is read from TokenFile.
	Token string `yaml:"-"`
}

// LoadClient reads listen and token_file from the config at path, ignores
// every other key, and reads the token.
func LoadClient(path string) (*Client, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Client
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Listen == "" {
		return nil, fmt.Errorf("config %s has no listen: the CLI calls the server's listener", path)
	}
	if c.TokenFile == "" {
		return nil, fmt.Errorf("config %s: missing token_file", path)
	}
	if c.Token, err = readSecret(c.TokenFile); err != nil {
		return nil, err
	}
	return &c, nil
}
