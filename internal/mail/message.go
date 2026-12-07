package mail

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
)

// Message is a parsed mail. The text is the first inline text/plain and the
// first inline text/html part; every other leaf part is an attachment.
type Message struct {
	Header      mail.Header
	Plain       string
	HTML        string
	Attachments []Attachment
}

type Attachment struct {
	Name string
	Type string
	Data []byte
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

// Parse reads a full mail. Transfer encodings and charsets are decoded.
func Parse(raw []byte) (*Message, error) {
	return parse(raw, false)
}

// parse with partial set accepts a mail cut off after its first bytes, as
// search fetches it: it returns what it got before the cut.
func parse(raw []byte, partial bool) (*Message, error) {
	r, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("parse mail: %w", err)
	}
	m := &Message{Header: r.Header}
	var pick textPicker
	for {
		p, err := r.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !message.IsUnknownCharset(err) {
			if partial {
				break
			}
			return nil, fmt.Errorf("parse mail: %w", err)
		}
		data, readErr := io.ReadAll(p.Body)
		var mediaType, name string
		attachment := false
		switch h := p.Header.(type) {
		case *mail.InlineHeader:
			mediaType, _, _ = h.ContentType()
			_, params, _ := h.ContentDisposition()
			name = params["filename"]
		case *mail.AttachmentHeader:
			attachment = true
			mediaType, _, _ = h.ContentType()
			name, _ = h.Filename()
		}
		if mediaType == "" {
			mediaType = "text/plain"
		}
		if readErr != nil && !partial {
			return nil, fmt.Errorf("read part %s: %w", mediaType, readErr)
		}
		switch {
		case !pick.isText(mediaType, attachment):
			m.Attachments = append(m.Attachments, Attachment{Name: name, Type: mediaType, Data: data})
		case mediaType == "text/plain":
			m.Plain = string(data)
		default:
			m.HTML = string(data)
		}
		if readErr != nil {
			break // partial mail: the cut was inside this part
		}
	}
	return m, nil
}

// Text is the mail text: the text/plain part when it is not empty, else the
// HTML part converted to text. Links are kept at full length.
func (m *Message) Text() string {
	if strings.TrimSpace(m.Plain) != "" {
		return strings.TrimSpace(m.Plain)
	}
	if m.HTML != "" {
		return HTMLToText(m.HTML)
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

// firstSentences returns the first n sentences of text, at most 400 bytes.
func firstSentences(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	end := len(text)
	for i := 0; i < len(text); i++ {
		c := text[i]
		if (c == '.' || c == '!' || c == '?') && (i+1 == len(text) || text[i+1] == ' ') {
			if n--; n == 0 {
				end = i + 1
				break
			}
		}
	}
	const maxLen = 400
	if end > maxLen {
		end = maxLen
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		return text[:end] + "…"
	}
	return text[:end]
}

// countAttachments counts attachments from an IMAP BODYSTRUCTURE with the
// same rule as Parse, so search and read agree.
func countAttachments(bs imap.BodyStructure) int {
	var pick textPicker
	var count func(imap.BodyStructure) int
	count = func(bs imap.BodyStructure) int {
		switch p := bs.(type) {
		case *imap.BodyStructureMultiPart:
			n := 0
			for _, c := range p.Children {
				n += count(c)
			}
			return n
		case *imap.BodyStructureSinglePart:
			d := p.Disposition()
			attachment := d != nil && strings.EqualFold(d.Value, "attachment")
			if pick.isText(strings.ToLower(p.MediaType()), attachment) {
				return 0
			}
			return 1
		}
		return 0
	}
	return count(bs)
}
