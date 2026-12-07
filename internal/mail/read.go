package mail

import (
	"context"
	"fmt"

	"github.com/emersion/go-imap/v2"
)

// Read returns the full source of one mail and marks it read: it fetches
// BODY[] without PEEK, so the server sets \Seen.
func (a *Account) Read(ctx context.Context, id ID) ([]byte, error) {
	c, done, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	if err := selectID(c, id, false); err != nil {
		return nil, err
	}
	section := &imap.FetchItemBodySection{}
	msgs, err := c.Fetch(imap.UIDSetNum(id.UID), &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{section},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", id, err)
	}
	if len(msgs) == 0 {
		return nil, fmt.Errorf("no mail with id %s; it may have been moved or deleted", id)
	}
	return msgs[0].FindBodySection(section), nil
}
