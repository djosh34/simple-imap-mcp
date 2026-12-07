package mail

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Query holds the search filters. Empty fields match everything.
type Query struct {
	Mailbox string
	From    string
	To      string
	Subject string
	Text    string
	Since   time.Time // day precision, inclusive
	Before  time.Time // day precision, exclusive
	Unread  *bool     // nil matches read and unread mail
	Limit   int
}

// Row is one search result.
type Row struct {
	ID          string `json:"id"`
	Date        string `json:"date"`
	From        string `json:"from"`
	Subject     string `json:"subject"`
	Unread      bool   `json:"unread"`
	Attachments int    `json:"attachments"`
	Snippet     string `json:"snippet"`
}

// Search returns matching mail, newest first by UID. It never marks mail read.
func (a *Account) Search(ctx context.Context, q Query) ([]Row, error) {
	c, done, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	sel, err := c.Select(q.Mailbox, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", q.Mailbox, err)
	}
	found, err := c.UIDSearch(criteria(q), nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	uids := found.AllUIDs()
	slices.SortFunc(uids, func(x, y imap.UID) int { return cmp.Compare(y, x) })
	if len(uids) > q.Limit {
		uids = uids[:q.Limit]
	}
	if len(uids) == 0 {
		return []Row{}, nil
	}

	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	byUID := make(map[imap.UID]*imapclient.FetchMessageBuffer, len(msgs))
	for _, m := range msgs {
		byUID[m.UID] = m
	}

	// Fetch the text parts of each mail for its snippet. The commands are
	// sent all at once and their answers read after.
	type pending struct {
		s     structure
		fetch *imapclient.FetchCommand
	}
	var rows []Row
	var texts []pending
	for _, uid := range uids {
		m, ok := byUID[uid]
		if !ok {
			continue // expunged since the search
		}
		rows = append(rows, row(ID{Mailbox: q.Mailbox, UIDValidity: sel.UIDValidity, UID: uid}, m))
		var s structure
		if m.BodyStructure != nil {
			s = readStructure(m.BodyStructure)
		}
		rows[len(rows)-1].Attachments = s.attachments
		var sections []*imap.FetchItemBodySection
		for _, path := range [][]int{s.plainPath, s.htmlPath} {
			if path != nil {
				sections = append(sections, &imap.FetchItemBodySection{Part: path, Peek: true})
			}
		}
		texts = append(texts, pending{s, c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: sections})})
	}
	for i, p := range texts {
		got, err := p.fetch.Collect()
		if err != nil {
			return nil, fmt.Errorf("fetch text: %w", err)
		}
		if len(got) == 0 {
			continue
		}
		text, err := snippetText(p.s, got[0])
		if err != nil {
			text = fmt.Sprintf("(text not readable: %v)", err)
		}
		rows[i].Snippet = firstSentences(text, 2)
	}
	if rows == nil {
		rows = []Row{}
	}
	return rows, nil
}

func row(id ID, m *imapclient.FetchMessageBuffer) Row {
	r := Row{ID: id.String(), Unread: !slices.Contains(m.Flags, imap.FlagSeen)}
	date := m.InternalDate
	if m.Envelope != nil {
		r.Subject = m.Envelope.Subject
		if len(m.Envelope.From) > 0 {
			f := m.Envelope.From[0]
			r.From = formatAddress(f.Name, f.Addr())
		}
		if !m.Envelope.Date.IsZero() {
			date = m.Envelope.Date
		}
	}
	r.Date = date.Format(time.RFC3339)
	return r
}

// snippetText is the text of a mail as Message.Text gives it, from the
// fetched text parts.
func snippetText(s structure, m *imapclient.FetchMessageBuffer) (string, error) {
	var msg Message
	var err error
	if s.plain != nil {
		body := m.FindBodySection(&imap.FetchItemBodySection{Part: s.plainPath, Peek: true})
		if msg.Plain, err = decodePart(s.plain, body); err != nil {
			return "", err
		}
	}
	if s.html != nil {
		body := m.FindBodySection(&imap.FetchItemBodySection{Part: s.htmlPath, Peek: true})
		if msg.HTML, err = decodePart(s.html, body); err != nil {
			return "", err
		}
	}
	return msg.Text(), nil
}

func criteria(q Query) *imap.SearchCriteria {
	c := &imap.SearchCriteria{Since: q.Since, Before: q.Before}
	header := func(key, value string) {
		if value != "" {
			c.Header = append(c.Header, imap.SearchCriteriaHeaderField{Key: key, Value: value})
		}
	}
	header("From", q.From)
	header("To", q.To)
	header("Subject", q.Subject)
	if q.Text != "" {
		c.Text = []string{q.Text}
	}
	if q.Unread != nil {
		if *q.Unread {
			c.NotFlag = []imap.Flag{imap.FlagSeen}
		} else {
			c.Flag = []imap.Flag{imap.FlagSeen}
		}
	}
	return c
}
