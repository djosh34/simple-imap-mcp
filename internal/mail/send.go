package mail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	gmtextproto "github.com/emersion/go-message/textproto"
)

// Outgoing is a plain-text mail to send.
type Outgoing struct {
	To, Cc, Bcc []string
	Subject     string
	Body        string
	ReplyTo     *ID // sets In-Reply-To and References; the original is not quoted
	Attachments []Attachment
}

// Sent is the outcome of a send that reached the SMTP server.
type Sent struct {
	MessageID string
	// SentID is the id of the copy in the Sent mailbox, if the server reported it.
	SentID string
	// CopyErr is set when SMTP accepted the mail but saving the Sent copy failed.
	// The mail did go out: do not send it again.
	CopyErr error
}

// UnsureError means the connection failed after the whole mail was handed
// to the SMTP server but before it answered: the mail may have gone out.
type UnsureError struct {
	MessageID string
	Err       error
}

func (e *UnsureError) Error() string {
	return "no answer after the mail was handed over: " + e.Err.Error()
}
func (e *UnsureError) Unwrap() error { return e.Err }

// Send builds the mail, sends it over SMTP and saves a copy to the Sent
// mailbox. An error means nothing was sent, except an *UnsureError.
func (a *Account) Send(ctx context.Context, out Outgoing) (*Sent, error) {
	if len(out.To) == 0 {
		return nil, errors.New("to is empty")
	}
	to, err := parseAddresses(out.To)
	if err != nil {
		return nil, err
	}
	cc, err := parseAddresses(out.Cc)
	if err != nil {
		return nil, err
	}
	bcc, err := parseAddresses(out.Bcc)
	if err != nil {
		return nil, err
	}
	var rcpts []string
	for _, a := range slices.Concat(to, cc, bcc) {
		rcpts = append(rcpts, a.Address)
	}

	var refs []string
	if out.ReplyTo != nil {
		if refs, err = a.references(ctx, *out.ReplyTo); err != nil {
			return nil, err
		}
	}
	raw, msgID, err := a.build(to, cc, out, refs)
	if err != nil {
		return nil, err
	}
	sent := &Sent{MessageID: "<" + msgID + ">"}
	if err := a.submit(ctx, rcpts, raw); err != nil {
		var unsure *UnsureError
		if errors.As(err, &unsure) {
			unsure.MessageID = sent.MessageID
		}
		return nil, err
	}

	sent.SentID, sent.CopyErr = a.saveCopy(ctx, raw)
	return sent, nil
}

// references returns the References of a reply to id: the original's
// References plus its Message-ID, which is last.
func (a *Account) references(ctx context.Context, id ID) ([]string, error) {
	c, done, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if err := selectID(c, id, true); err != nil {
		return nil, err
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	msgs, err := c.Fetch(imap.UIDSetNum(id.UID), &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", id, err)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("no mail with id %s to reply to", id)
	}
	th, err := gmtextproto.ReadHeader(bufio.NewReader(bytes.NewReader(msgs[0].FindBodySection(section))))
	if err != nil {
		return nil, fmt.Errorf("parse header of %s: %w", id, err)
	}
	h := mail.Header{Header: message.Header{Header: th}}
	refs, err := h.MsgIDList("References")
	if err != nil {
		refs = nil // a broken References header is dropped, not fatal
	}
	orig, err := h.MessageID()
	if err != nil || orig == "" {
		return nil, fmt.Errorf("mail %s has no Message-ID to reply to", id)
	}
	return append(refs, orig), nil
}

func (a *Account) build(to, cc []*mail.Address, out Outgoing, refs []string) (raw []byte, msgID string, err error) {
	var h mail.Header
	h.SetDate(time.Now())
	h.SetAddressList("From", []*mail.Address{{Name: a.cfg.SMTP.FromName, Address: a.cfg.SMTP.FromAddress}})
	h.SetAddressList("To", to)
	if len(cc) > 0 {
		h.SetAddressList("Cc", cc)
	}
	h.SetSubject(out.Subject)
	_, domain, _ := strings.Cut(a.cfg.SMTP.FromAddress, "@")
	if err := h.GenerateMessageIDWithHostname(domain); err != nil {
		return nil, "", err
	}
	msgID, err = h.MessageID()
	if err != nil {
		return nil, "", err
	}
	if len(refs) > 0 {
		h.SetMsgIDList("In-Reply-To", refs[len(refs)-1:])
		h.SetMsgIDList("References", refs)
	}

	var buf bytes.Buffer
	var textHeader mail.InlineHeader
	textHeader.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	textHeader.Set("Content-Transfer-Encoding", "quoted-printable")

	if len(out.Attachments) == 0 {
		h.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
		h.Set("Content-Transfer-Encoding", "quoted-printable")
		w, err := mail.CreateSingleInlineWriter(&buf, h)
		if err != nil {
			return nil, "", err
		}
		if _, err := w.Write([]byte(out.Body)); err != nil {
			return nil, "", err
		}
		if err := w.Close(); err != nil {
			return nil, "", err
		}
		return buf.Bytes(), msgID, nil
	}

	// With attachments the parts are written with go-message's textproto
	// writer, which writes each header as given. go-message's mail writer
	// would refuse an attachment labelled with a charset other than UTF-8.
	mw := gmtextproto.NewMultipartWriter(&buf)
	h.SetContentType("multipart/mixed", map[string]string{"boundary": mw.Boundary()})
	h.Set("MIME-Version", "1.0")
	if err := gmtextproto.WriteHeader(&buf, h.Header.Header); err != nil {
		return nil, "", err
	}
	tw, err := mw.CreatePart(textHeader.Header.Header)
	if err != nil {
		return nil, "", err
	}
	qp := quotedprintable.NewWriter(tw)
	if _, err := qp.Write([]byte(out.Body)); err != nil {
		return nil, "", err
	}
	if err := qp.Close(); err != nil {
		return nil, "", err
	}
	for _, at := range out.Attachments {
		var ah mail.AttachmentHeader
		typ, params, err := mime.ParseMediaType(at.Type)
		// A multipart part may not be base64 encoded (RFC 2045 6.4), so such
		// a file goes out as plain bytes.
		if err != nil || strings.HasPrefix(typ, "multipart/") {
			typ, params = "application/octet-stream", nil
		}
		ah.SetContentType(typ, params)
		ah.SetFilename(at.Name)
		ah.Set("Content-Transfer-Encoding", "base64")
		aw, err := mw.CreatePart(ah.Header.Header)
		if err != nil {
			return nil, "", err
		}
		if err := writeBase64(aw, at.Data); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), msgID, nil
}

func parseAddresses(list []string) ([]*mail.Address, error) {
	out := make([]*mail.Address, len(list))
	for i, s := range list {
		a, err := netmail.ParseAddress(s)
		if err != nil {
			return nil, fmt.Errorf("bad address %q: %w", s, err)
		}
		out[i] = &mail.Address{Name: a.Name, Address: a.Address}
	}
	return out, nil
}

// submit hands the mail to the SMTP server with stdlib net/smtp.
func (a *Account) submit(ctx context.Context, rcpts []string, raw []byte) error {
	cfg := a.cfg.SMTP
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	var conn net.Conn
	var err error
	if cfg.StartTLS {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = (&tls.Dialer{Config: a.smtpTLS}).DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp connect: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("smtp: %w", err)
	}
	defer c.Close()
	if cfg.StartTLS {
		if err := c.StartTLS(a.smtpTLS); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if err := c.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
		return fmt.Errorf("smtp auth: %w", err)
	}
	if err := c.Mail(cfg.FromAddress); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("smtp RCPT TO %s: %w", r, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(raw); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		// net/smtp wants 250. Any 2xx is still a yes, 4xx and 5xx a clear
		// no, and anything else, such as a lost connection, leaves it open.
		var reply *textproto.Error
		switch {
		case errors.As(err, &reply) && reply.Code/100 == 2:
			log.Printf("smtp: mail accepted with reply %d", reply.Code)
		case errors.As(err, &reply) && (reply.Code/100 == 4 || reply.Code/100 == 5):
			return fmt.Errorf("smtp: mail not accepted: %w", err)
		default:
			return &UnsureError{Err: err}
		}
	}
	// The mail is accepted once DATA ends with 2xx. A failing QUIT does not undo that.
	if err := c.Quit(); err != nil {
		log.Printf("smtp quit after the mail was accepted: %v", err)
	}
	return nil
}

// saveCopy appends the sent mail to the Sent mailbox, marked read.
func (a *Account) saveCopy(ctx context.Context, raw []byte) (string, error) {
	c, done, err := a.connect(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	mailbox := a.cfg.IMAP.SentMailbox
	cmd := c.Append(mailbox, int64(len(raw)), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
	if _, err := cmd.Write(raw); err != nil {
		return "", fmt.Errorf("append to %s: %w", mailbox, err)
	}
	if err := cmd.Close(); err != nil {
		return "", fmt.Errorf("append to %s: %w", mailbox, err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return "", fmt.Errorf("append to %s: %w", mailbox, err)
	}
	if data.UID == 0 {
		return "", nil
	}
	return ID{Mailbox: mailbox, UIDValidity: data.UIDValidity, UID: data.UID}.String(), nil
}

// writeBase64 writes data as base64 in lines of 76 characters.
func writeBase64(w io.Writer, data []byte) error {
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 0 {
		n := min(76, len(enc))
		if _, err := io.WriteString(w, enc[:n]+"\r\n"); err != nil {
			return err
		}
		enc = enc[n:]
	}
	return nil
}
