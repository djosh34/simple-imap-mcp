package mail

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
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

// snippetBytes is how much of each mail search fetches for the snippet.
const snippetBytes = 64 << 10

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

	section := &imap.FetchItemBodySection{Peek: true, Partial: &imap.SectionPartial{Offset: 0, Size: snippetBytes}}
	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID:           true,
		Flags:         true,
		Envelope:      true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	byUID := make(map[imap.UID]Row, len(msgs))
	for _, m := range msgs {
		id := ID{Mailbox: q.Mailbox, UIDValidity: sel.UIDValidity, UID: m.UID}
		row := Row{ID: id.String(), Unread: !slices.Contains(m.Flags, imap.FlagSeen)}
		date := m.InternalDate
		if m.Envelope != nil {
			row.Subject = m.Envelope.Subject
			if len(m.Envelope.From) > 0 {
				f := m.Envelope.From[0]
				row.From = formatAddress(f.Name, f.Addr())
			}
			if !m.Envelope.Date.IsZero() {
				date = m.Envelope.Date
			}
		}
		row.Date = date.Format(time.RFC3339)
		if m.BodyStructure != nil {
			row.Attachments = countAttachments(m.BodyStructure)
		}
		// The fetched bytes are cut off after snippetBytes, so a parse error
		// only means less text for the snippet.
		if parsed, err := parse(m.FindBodySection(section), true); err == nil {
			row.Snippet = firstSentences(parsed.Text(), 2)
		}
		byUID[m.UID] = row
	}
	rows := make([]Row, 0, len(uids))
	for _, uid := range uids {
		if row, ok := byUID[uid]; ok {
			rows = append(rows, row)
		}
	}
	return rows, nil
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
