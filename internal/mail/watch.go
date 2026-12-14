package mail

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// NewMail is a mail that arrived in INBOX.
type NewMail struct {
	ID       ID
	From     string
	Subject  string
	Date     time.Time // from the Date header
	Received time.Time // when the server got the mail
}

// Watcher keeps the last mail Watch reported and gets the new ones.
type Watcher interface {
	// Last is the last reported mail, or a zero ID before the first start.
	Last() ID
	// Start sets the last mail without reporting it. Watch calls it on the
	// first start and when INBOX has a new UIDVALIDITY.
	Start(last ID) error
	// Report gets one new mail. After it returns nil, Last returns m.ID.
	Report(ctx context.Context, m NewMail) error
}

// watcherError is an error from the Watcher, which stops Watch.
type watcherError struct{ err error }

func (e *watcherError) Error() string { return e.err.Error() }
func (e *watcherError) Unwrap() error { return e.err }

// Watch reports every mail that arrives in INBOX to w, in UID order, until
// ctx ends. It waits for new mail with IDLE. After a start it first reports
// the mail that arrived since w.Last. A mail is reported until Report
// returns nil, so after a crash a mail may be reported twice, never skipped.
//
// On the first start, or when INBOX has a new UIDVALIDITY, it starts at the
// current end of INBOX: mail already there is not reported.
//
// Connection errors are retried. Watch returns an error when the server
// has no IDLE or when w fails.
func (a *Account) Watch(ctx context.Context, w Watcher) error {
	wait := time.Second
	for {
		started := time.Now()
		err := a.watchOnce(ctx, w)
		if ctx.Err() != nil {
			return nil
		}
		var fatal *watcherError
		if errors.As(err, &fatal) {
			return fatal.err
		}
		if time.Since(started) > time.Minute {
			wait = time.Second
		}
		log.Printf("watch INBOX: %v; reconnecting in %s", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

func (a *Account) watchOnce(ctx context.Context, w Watcher) error {
	changed := make(chan struct{}, 1)
	c, done, err := a.connectWith(ctx, &imapclient.UnilateralDataHandler{
		Mailbox: func(d *imapclient.UnilateralDataMailbox) {
			if d.NumMessages != nil {
				select {
				case changed <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		return err
	}
	defer done()
	if !c.Caps().Has(imap.CapIdle) {
		return &watcherError{errors.New("the IMAP server has no IDLE, which push on new mail needs")}
	}

	sel, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return fmt.Errorf("select INBOX: %w", err)
	}
	if last := w.Last(); last.UIDValidity != sel.UIDValidity {
		end, err := lastUID(c, sel)
		if err != nil {
			return err
		}
		if last.UIDValidity != 0 {
			log.Printf("watch INBOX: UIDVALIDITY changed from %d to %d; reporting mail from UID %d on", last.UIDValidity, sel.UIDValidity, end+1)
		}
		if err := w.Start(ID{Mailbox: "INBOX", UIDValidity: sel.UIDValidity, UID: end}); err != nil {
			return &watcherError{err}
		}
	}

	checkMail := true
	for {
		if checkMail {
			if err := reportNew(ctx, c, w); err != nil {
				return err
			}
		}
		idle, err := c.Idle()
		if err != nil {
			return fmt.Errorf("idle: %w", err)
		}
		select {
		case <-changed:
			checkMail = true
		case <-time.After(20 * time.Second):
			// Some connections drop after 30 seconds of silence. Renew
			// IDLE without searching the mailbox on each renewal.
			checkMail = false
		case <-ctx.Done():
		case <-c.Closed():
		}
		if err := idle.Close(); err != nil {
			return fmt.Errorf("idle: %w", err)
		}
		if err := idle.Wait(); err != nil {
			return fmt.Errorf("idle: %w", err)
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// lastUID is the highest UID in the selected mailbox, or 0 when it is empty.
func lastUID(c *imapclient.Client, sel *imap.SelectData) (imap.UID, error) {
	if sel.UIDNext > 0 {
		return sel.UIDNext - 1, nil
	}
	found, err := c.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return 0, fmt.Errorf("search: %w", err)
	}
	return slices.Max(append(found.AllUIDs(), 0)), nil
}

// reportNew reports the mail in INBOX with a UID above w.Last.
func reportNew(ctx context.Context, c *imapclient.Client, w Watcher) error {
	last := w.Last()
	var set imap.UIDSet
	set.AddRange(last.UID+1, 0) // 0 is *
	found, err := c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}
	// "n:*" also matches the last mail when its UID is below n, so the UIDs
	// are compared again here.
	var uids []imap.UID
	for _, uid := range found.AllUIDs() {
		if uid > last.UID {
			uids = append(uids, uid)
		}
	}
	if len(uids) == 0 {
		return nil
	}
	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{UID: true, Envelope: true, InternalDate: true}).Collect()
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	slices.SortFunc(msgs, func(x, y *imapclient.FetchMessageBuffer) int { return cmp.Compare(x.UID, y.UID) })
	for _, m := range msgs {
		nm := NewMail{ID: ID{Mailbox: "INBOX", UIDValidity: last.UIDValidity, UID: m.UID}, Date: m.InternalDate, Received: m.InternalDate}
		if e := m.Envelope; e != nil {
			nm.Subject = e.Subject
			if len(e.From) > 0 {
				nm.From = formatAddress(e.From[0].Name, e.From[0].Addr())
			}
			if !e.Date.IsZero() {
				nm.Date = e.Date
			}
		}
		if err := w.Report(ctx, nm); err != nil {
			return &watcherError{err}
		}
	}
	return nil
}
