// Package testmail runs an in-memory IMAP server (go-imap's imapmemserver) and
// SMTP server (go-smtp) over TLS for tests. Mail sent over SMTP lands in the
// INBOX, so a test can send mail and read it back.
package testmail

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"github.com/djosh34/simple-imap-mcp/internal/config"
)

const (
	Username = "me@example.com"
	Password = "secret"
)

type Env struct {
	IMAPAddr string
	SMTPAddr string
	CAFile   string
	User     *imapmemserver.User

	hang      bool
	dataReply int
	stop      chan struct{} // closed when the test ends

	mu        sync.Mutex
	delivered [][]byte
}

// Options change the servers. Caps are the IMAP capabilities; nil means
// IMAP4rev1 with MOVE, UIDPLUS and IDLE.
type Options struct {
	Caps imap.CapSet
	// HangAfterData makes the SMTP server take the whole mail and then never
	// answer, as when a connection drops at the end of a send.
	HangAfterData bool
	// DataReply, when set, is the code the SMTP server answers a mail with
	// after taking it, such as 299 or 554.
	DataReply int
}

// Start runs both servers until the test ends. The user has the mailboxes
// INBOX, Sent, Trash and Archive.
func Start(t *testing.T, opts Options) *Env {
	t.Helper()
	cert, caFile := makeCert(t)
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}}

	user := imapmemserver.NewUser(Username, Password)
	for _, name := range []string{"INBOX", "Sent", "Trash", "Archive"} {
		if err := user.Create(name, nil); err != nil {
			t.Fatal(err)
		}
	}
	mem := imapmemserver.New()
	mem.AddUser(user)
	caps := opts.Caps
	if caps == nil {
		caps = imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapMove: {}, imap.CapUIDPlus: {}, imap.CapIdle: {}}
	}
	imapSrv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		Caps:   caps,
		Logger: discardLogger{},
	})
	imapLn := listen(t, tlsConfig)
	go func() { _ = imapSrv.Serve(imapLn) }() // returns when the listener closes
	t.Cleanup(func() { _ = imapSrv.Close() })

	env := &Env{IMAPAddr: imapLn.Addr().String(), CAFile: caFile, User: user, hang: opts.HangAfterData, dataReply: opts.DataReply, stop: make(chan struct{})}
	t.Cleanup(func() { close(env.stop) })
	smtpSrv := smtp.NewServer(smtp.BackendFunc(func(*smtp.Conn) (smtp.Session, error) {
		return &session{env: env}, nil
	}))
	smtpSrv.Domain = "localhost"
	smtpSrv.MaxMessageBytes = 64 << 20
	smtpSrv.ReadTimeout = 30 * time.Second
	smtpSrv.WriteTimeout = 30 * time.Second
	smtpLn := listen(t, tlsConfig)
	go func() { _ = smtpSrv.Serve(smtpLn) }()
	t.Cleanup(func() { _ = smtpSrv.Close() })
	env.SMTPAddr = smtpLn.Addr().String()
	return env
}

// Config returns a server config for this account. The secrets go in files
// in a temp dir.
func (e *Env) Config(t *testing.T) *config.Config {
	t.Helper()
	imapHost, imapPort := splitAddr(t, e.IMAPAddr)
	smtpHost, smtpPort := splitAddr(t, e.SMTPAddr)
	return &config.Config{
		MaxAttachmentBytes: config.DefaultMaxAttachmentBytes,
		IMAP: config.IMAP{
			Host: imapHost, Port: imapPort, Username: Username, Password: Password, CAFile: e.CAFile,
			SentMailbox: "Sent", TrashMailbox: "Trash",
		},
		SMTP: config.SMTP{
			Host: smtpHost, Port: smtpPort, Username: Username, Password: Password, CAFile: e.CAFile,
			FromAddress: Username, FromName: "Me",
		},
	}
}

// Delivered returns every mail the SMTP server accepted, in order.
func (e *Env) Delivered() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.delivered...)
}

// Append puts a raw mail into a mailbox.
func (e *Env) Append(t *testing.T, mailbox string, raw []byte, flags ...imap.Flag) {
	t.Helper()
	if _, err := e.User.Append(mailbox, literal{bytes.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{Flags: flags}); err != nil {
		t.Fatal(err)
	}
}

type literal struct {
	*bytes.Reader
	size int64
}

func (l literal) Size() int64 { return l.size }

type session struct {
	env *Env
}

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *session) Auth(string) (sasl.Server, error) {
	return sasl.NewPlainServer(func(_, username, password string) error {
		if username != Username || password != Password {
			return errors.New("bad credentials")
		}
		return nil
	}), nil
}

func (s *session) Mail(string, *smtp.MailOptions) error { return nil }
func (s *session) Rcpt(string, *smtp.RcptOptions) error { return nil }
func (s *session) Reset()                               {}
func (s *session) Logout() error                        { return nil }

func (s *session) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if s.env.hang {
		<-s.env.stop
		return errors.New("test over")
	}
	s.env.mu.Lock()
	s.env.delivered = append(s.env.delivered, raw)
	s.env.mu.Unlock()
	if _, err := s.env.User.Append("INBOX", literal{bytes.NewReader(raw), int64(len(raw))}, &imap.AppendOptions{}); err != nil {
		return err
	}
	if s.env.dataReply != 0 {
		return &smtp.SMTPError{Code: s.env.dataReply, Message: "test reply"}
	}
	return nil
}

type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}

func listen(t *testing.T, cfg *tls.Config) net.Listener {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

func splitAddr(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	p, err := net.LookupPort("tcp", port)
	if err != nil {
		t.Fatal(err)
	}
	return host, p
}

// makeCert makes a self-signed certificate for 127.0.0.1 and writes it as a
// PEM CA file.
func makeCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "testmail"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		DNSNames:              []string{"localhost"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, caFile
}
