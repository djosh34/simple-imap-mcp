// Package mail talks to one mail account: IMAP over TLS for reading and
// changing mail, SMTP for sending. Every call opens its own IMAP connection,
// so there is no shared state to go stale.
package mail

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding/charmap"

	"github.com/djosh34/simple-imap-mcp/internal/config"
)

func init() {
	// Like browsers: a part labelled ISO-8859-1 is read as windows-1252, so a
	// stray 0x80 becomes € instead of a control character.
	charset.RegisterEncoding("iso-8859-1", charmap.Windows1252)
}

type Account struct {
	cfg     *config.Config
	imapTLS *tls.Config
	smtpTLS *tls.Config
}

func New(cfg *config.Config) (*Account, error) {
	imapTLS, err := tlsConfig(cfg.IMAP.Host, cfg.IMAP.CAFile)
	if err != nil {
		return nil, err
	}
	imapTLS.NextProtos = []string{"imap"} // as imapclient.DialTLS sets it
	smtpTLS, err := tlsConfig(cfg.SMTP.Host, cfg.SMTP.CAFile)
	if err != nil {
		return nil, err
	}
	return &Account{cfg: cfg, imapTLS: imapTLS, smtpTLS: smtpTLS}, nil
}

func tlsConfig(host, caFile string) (*tls.Config, error) {
	c := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return c, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	c.RootCAs = x509.NewCertPool()
	if !c.RootCAs.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no PEM certificate in %s", caFile)
	}
	return c, nil
}

// connect opens a logged-in IMAP connection. The connection is closed when
// ctx ends. Call done when finished.
func (a *Account) connect(ctx context.Context) (*imapclient.Client, func(), error) {
	return a.connectWith(ctx, nil)
}

// connectWith is connect with a handler for mailbox changes the server
// reports on its own, as during IDLE.
func (a *Account) connectWith(ctx context.Context, unilateral *imapclient.UnilateralDataHandler) (*imapclient.Client, func(), error) {
	addr := net.JoinHostPort(a.cfg.IMAP.Host, strconv.Itoa(a.cfg.IMAP.Port))
	// The 30 second limit is the one imapclient.DialTLS used; ctx can end
	// the dial sooner.
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 30 * time.Second}, Config: a.imapTLS}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("imap connect: %w", err)
	}
	c := imapclient.New(conn, &imapclient.Options{
		WordDecoder:           &mime.WordDecoder{CharsetReader: charset.Reader},
		UnilateralDataHandler: unilateral,
	})
	stop := context.AfterFunc(ctx, func() { closeQuietly(c) })
	if err := c.Login(a.cfg.IMAP.Username, a.cfg.IMAP.Password).Wait(); err != nil {
		stop()
		closeQuietly(c)
		return nil, nil, fmt.Errorf("imap login: %w", err)
	}
	return c, func() {
		// Log out while ctx can still close the connection, so a server
		// that never answers LOGOUT does not keep the call waiting.
		if ctx.Err() == nil {
			if err := c.Logout().Wait(); err != nil && ctx.Err() == nil {
				log.Printf("imap logout: %v", err)
			}
		}
		if !stop() {
			return // ctx ended and closed the connection
		}
		closeQuietly(c)
	}, nil
}

func closeQuietly(c *imapclient.Client) {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("imap close: %v", err)
	}
}

// selectID selects the mailbox of id and checks that id is not stale.
func selectID(c *imapclient.Client, id ID, readOnly bool) error {
	data, err := c.Select(id.Mailbox, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return fmt.Errorf("select %s: %w", id.Mailbox, err)
	}
	if data.UIDValidity != id.UIDValidity {
		return fmt.Errorf("id %s is stale: mailbox %s was reset (UIDVALIDITY is now %d); search again", id, id.Mailbox, data.UIDValidity)
	}
	return nil
}
