package mail

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

// Message is a parsed mail. The text is the first inline text/plain and the
// first inline text/html part; every other leaf part is an attachment.
//
// A part that does not decode, such as broken base64, keeps its error in
// PlainErr, HTMLErr or Attachment.Err, so the other parts stay readable.
type Message struct {
	Header      mail.Header
	Plain       string
	HTML        string
	PlainErr    error
	HTMLErr     error
	Attachments []Attachment
}

type Attachment struct {
	Name string
	Type string
	Data []byte
	Err  error
}

// textPicker applies the rule above while walking the parts in order.
type textPicker struct{ plain, html bool }

func (p *textPicker) isText(mediaType string, attachment bool) bool {
	if attachment {
		return false
	}
	switch {
	case mediaType == "text/plain" && !p.plain:
		p.plain = true
		return true
	case mediaType == "text/html" && !p.html:
		p.html = true
		return true
	}
	return false
}

// Parse reads a full mail. Transfer encodings are decoded everywhere;
// charsets only in the text parts, so attachments keep their exact bytes.
func Parse(raw []byte) (*Message, error) {
	r := bufio.NewReader(bytes.NewReader(raw))
	h, err := textproto.ReadHeader(r)
	if err != nil {
		return nil, fmt.Errorf("parse mail header: %w", err)
	}
	m := &Message{Header: mail.Header{Header: message.Header{Header: h}}}
	var pick textPicker
	if err := m.addPart(h, r, &pick); err != nil {
		return nil, fmt.Errorf("parse mail: %w", err)
	}
	return m, nil
}

// addPart adds one MIME part, and for a multipart every part inside it, in order.
func (m *Message) addPart(h textproto.Header, body io.Reader, pick *textPicker) error {
	header := message.Header{Header: h.Copy()}
	mediaType, params, _ := header.ContentType()
	if mediaType == "" {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := textproto.NewMultipartReader(body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := m.addPart(p.Header, p, pick); err != nil {
				return err
			}
		}
	}

	disposition, _, _ := header.ContentDisposition()
	isText := pick.isText(mediaType, strings.EqualFold(disposition, "attachment"))
	if !isText {
		// Without a charset, message.New leaves the bytes as they are.
		delete(params, "charset")
		header.SetContentType(mediaType, params)
	}
	// An unknown charset leaves the text as it is. An unknown transfer
	// encoding or a broken body is this part's error.
	var data []byte
	enc := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	header.Set("Content-Transfer-Encoding", enc)
	err := checkEncoding(enc)
	if err == nil {
		var e *message.Entity
		e, err = message.New(header, body)
		if err == nil || message.IsUnknownCharset(err) {
			data, err = io.ReadAll(e.Body)
		}
	}
	if err != nil {
		data = nil
		err = fmt.Errorf("decode %s part: %w", mediaType, err)
	}
	switch {
	case !isText:
		name, _ := (&mail.AttachmentHeader{Header: header}).Filename()
		m.Attachments = append(m.Attachments, Attachment{Name: name, Type: mediaType, Data: data, Err: err})
	case mediaType == "text/plain":
		m.Plain, m.PlainErr = string(data), err
	default:
		m.HTML, m.HTMLErr = string(data), err
	}
	return nil
}

// Text is the mail text: the text/plain part when it is not empty, else the
// HTML part converted to text. Links are kept at full length.
func (m *Message) Text() string {
	if strings.TrimSpace(m.Plain) != "" {
		return strings.TrimSpace(strings.ReplaceAll(m.Plain, "\r\n", "\n"))
	}
	if m.HTML != "" {
		return HTMLToText(m.HTML)
	}
	if err := errors.Join(m.PlainErr, m.HTMLErr); err != nil {
		return "(the text could not be decoded: " + err.Error() + ")"
	}
	return ""
}

// Clean is the default read view: header details, the attachment list and the text.
func (m *Message) Clean(id ID) string {
	h := m.Header
	subject, err := h.Subject()
	if err != nil {
		subject = h.Get("Subject")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "id: %s\n", id)
	fmt.Fprintf(&b, "from: %s\n", addresses(h, "From"))
	if h.Has("Reply-To") {
		fmt.Fprintf(&b, "reply_to: %s\n", addresses(h, "Reply-To"))
	}
	fmt.Fprintf(&b, "to: %s\n", addresses(h, "To"))
	fmt.Fprintf(&b, "cc: %s\n", addresses(h, "Cc"))
	fmt.Fprintf(&b, "date: %s\n", headerDate(h))
	fmt.Fprintf(&b, "subject: %s\n", subject)
	fmt.Fprintf(&b, "message_id: %s\n", strings.TrimSpace(h.Get("Message-Id")))
	if h.Has("In-Reply-To") {
		fmt.Fprintf(&b, "in_reply_to: %s\n", strings.TrimSpace(h.Get("In-Reply-To")))
	}
	if len(m.Attachments) == 0 {
		b.WriteString("attachments: none\n")
	} else {
		b.WriteString("attachments (read one with attachment=N):\n")
		for i, a := range m.Attachments {
			if a.Err != nil {
				fmt.Fprintf(&b, "  %d. %s  %s  could not be decoded: %v\n", i+1, a.Name, a.Type, a.Err)
				continue
			}
			fmt.Fprintf(&b, "  %d. %s  %s  %d bytes\n", i+1, a.Name, a.Type, len(a.Data))
		}
	}
	b.WriteString("\n")
	b.WriteString(m.Text())
	b.WriteString("\n")
	return b.String()
}

func headerDate(h mail.Header) string {
	t, err := h.Date()
	if err != nil || t.IsZero() {
		return strings.TrimSpace(h.Get("Date"))
	}
	return t.Format(time.RFC3339)
}

// addresses formats an address header as "Name <addr>, addr". The name is
// decoded; mail.Address.String would MIME-encode it again.
func addresses(h mail.Header, key string) string {
	list, err := h.AddressList(key)
	if err != nil {
		return strings.TrimSpace(h.Get(key))
	}
	s := make([]string, len(list))
	for i, a := range list {
		s[i] = formatAddress(a.Name, a.Address)
	}
	return strings.Join(s, ", ")
}

func formatAddress(name, addr string) string {
	if name == "" {
		return addr
	}
	return name + " <" + addr + ">"
}

// firstSentences returns the first n sentences of text. With fewer sentence
// ends it returns the whole text, cut 400 bytes after the last sentence end,
// so a row never holds a whole unpunctuated mail.
func firstSentences(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	lastEnd := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c == '.' || c == '!' || c == '?') && (i+1 == len(text) || text[i+1] == ' ') {
			lastEnd = i + 1
			if n--; n == 0 {
				return text[:lastEnd]
			}
		}
	}
	maxLen := lastEnd + 400
	if len(text) <= maxLen {
		return text
	}
	end := maxLen
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

// structure applies the rule of Parse to an IMAP BODYSTRUCTURE, so search
// and read agree on what is text and what is an attachment.
type structure struct {
	plain, html *imap.BodyStructureSinglePart
	plainPath   []int
	htmlPath    []int
	attachments int
}

func readStructure(bs imap.BodyStructure) structure {
	var s structure
	var pick textPicker
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		p, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true // a multipart: walk into its children
		}
		d := p.Disposition()
		attachment := d != nil && strings.EqualFold(d.Value, "attachment")
		switch {
		case !pick.isText(p.MediaType(), attachment):
			s.attachments++
		case p.MediaType() == "text/plain":
			s.plain, s.plainPath = p, slices.Clone(path)
		default:
			s.html, s.htmlPath = p, slices.Clone(path)
		}
		return false
	})
	return s
}

// decodePart decodes the body of one part fetched by its section path, with
// the transfer encoding and charset that BODYSTRUCTURE gives for it.
func decodePart(p *imap.BodyStructureSinglePart, body []byte) (string, error) {
	enc := strings.ToLower(strings.TrimSpace(p.Encoding))
	if err := checkEncoding(enc); err != nil {
		return "", fmt.Errorf("decode %s part: %w", p.MediaType(), err)
	}
	var h message.Header
	h.SetContentType(p.MediaType(), p.Params)
	h.Set("Content-Transfer-Encoding", enc)
	e, err := message.New(h, bytes.NewReader(body))
	if err != nil && !message.IsUnknownCharset(err) {
		return "", fmt.Errorf("decode %s part: %w", p.MediaType(), err)
	}
	b, err := io.ReadAll(e.Body)
	if err != nil {
		return "", fmt.Errorf("decode %s part: %w", p.MediaType(), err)
	}
	return string(b), nil
}

// checkEncoding fails for a transfer encoding go-message cannot decode. It is
// checked on its own because an unknown charset hides this error. enc must
// already be trimmed and lower case, as go-message gets it.
func checkEncoding(enc string) error {
	switch enc {
	case "", "7bit", "8bit", "binary", "base64", "quoted-printable":
		return nil
	}
	return fmt.Errorf("unknown transfer encoding %q", enc)
}
