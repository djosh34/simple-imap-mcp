package mail

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// Change says what update does. Nil fields stay as they are.
type Change struct {
	Read    *bool
	Flagged *bool
	MoveTo  string
	Delete  bool // moves to the Trash mailbox
}

// Moved is one moved mail. To is empty when the server did not report the new UID.
type Moved struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

// Update changes flags and moves mail. It first checks that every id and the
// destination mailbox exist, so a typo in either changes nothing.
func (a *Account) Update(ctx context.Context, ids []ID, ch Change) ([]Moved, error) {
	if ch.Delete && ch.MoveTo != "" {
		return nil, errors.New("set move_to or delete, not both")
	}
	dest := ch.MoveTo
	if ch.Delete {
		dest = a.cfg.IMAP.TrashMailbox
	}
	if ch.Read == nil && ch.Flagged == nil && dest == "" {
		return nil, errors.New("nothing to change: set read, flagged, move_to or delete")
	}

	c, done, err := a.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer done()

	if dest != "" {
		if _, err := c.Status(dest, &imap.StatusOptions{NumMessages: true}).Wait(); err != nil {
			return nil, fmt.Errorf("mailbox %s: %w; nothing was changed", dest, err)
		}
	}
	groups := groupByMailbox(ids)
	for _, g := range groups {
		if err := checkExist(c, g); err != nil {
			return nil, err
		}
	}
	var moved []Moved
	for _, g := range groups {
		if err := selectID(c, g[0], false); err != nil {
			return moved, err
		}
		uids := imap.UIDSetNum(uidsOf(g)...)
		if err := setFlag(c, uids, imap.FlagSeen, ch.Read); err != nil {
			return moved, err
		}
		if err := setFlag(c, uids, imap.FlagFlagged, ch.Flagged); err != nil {
			return moved, err
		}
		if dest == "" {
			continue
		}
		// go-imap's Move uses MOVE, or COPY + STORE \Deleted + EXPUNGE when
		// the server lacks MOVE.
		data, err := c.Move(uids, dest).Wait()
		if err != nil {
			return moved, fmt.Errorf("move %s to %s: %w", g[0].Mailbox, dest, err)
		}
		moved = append(moved, movedIDs(g, dest, data)...)
	}
	return moved, nil
}

// groupByMailbox groups ids by mailbox and UIDVALIDITY, in first-seen order.
func groupByMailbox(ids []ID) [][]ID {
	var groups [][]ID
	for _, id := range ids {
		i := slices.IndexFunc(groups, func(g []ID) bool {
			return g[0].Mailbox == id.Mailbox && g[0].UIDValidity == id.UIDValidity
		})
		if i < 0 {
			groups = append(groups, []ID{id})
		} else {
			groups[i] = append(groups[i], id)
		}
	}
	return groups
}

func uidsOf(ids []ID) []imap.UID {
	uids := make([]imap.UID, len(ids))
	for i, id := range ids {
		uids[i] = id.UID
	}
	return uids
}

func checkExist(c *imapclient.Client, g []ID) error {
	if err := selectID(c, g[0], true); err != nil {
		return err
	}
	msgs, err := c.Fetch(imap.UIDSetNum(uidsOf(g)...), &imap.FetchOptions{UID: true}).Collect()
	if err != nil {
		return fmt.Errorf("fetch %s: %w", g[0].Mailbox, err)
	}
	for _, id := range g {
		if !slices.ContainsFunc(msgs, func(m *imapclient.FetchMessageBuffer) bool { return m.UID == id.UID }) {
			return fmt.Errorf("no mail with id %s; nothing was changed", id)
		}
	}
	return nil
}

func setFlag(c *imapclient.Client, uids imap.UIDSet, flag imap.Flag, on *bool) error {
	if on == nil {
		return nil
	}
	op := imap.StoreFlagsDel
	if *on {
		op = imap.StoreFlagsAdd
	}
	err := c.Store(uids, &imap.StoreFlags{Op: op, Silent: true, Flags: []imap.Flag{flag}}, nil).Close()
	if err != nil {
		return fmt.Errorf("set %s: %w", flag, err)
	}
	return nil
}

// movedIDs pairs old and new ids. The server reports new UIDs only with
// UIDPLUS or IMAP4rev2.
func movedIDs(g []ID, dest string, data *imapclient.MoveData) []Moved {
	newUID := map[imap.UID]imap.UID{}
	src, okSrc := data.SourceUIDs.(imap.UIDSet)
	dst, okDst := data.DestUIDs.(imap.UIDSet)
	if okSrc && okDst {
		from, ok1 := src.Nums()
		to, ok2 := dst.Nums()
		if ok1 && ok2 && len(from) == len(to) {
			for i := range from {
				newUID[from[i]] = to[i]
			}
		}
	}
	moved := make([]Moved, len(g))
	for i, id := range g {
		moved[i].From = id.String()
		if uid, ok := newUID[id.UID]; ok {
			moved[i].To = ID{Mailbox: dest, UIDValidity: data.UIDValidity, UID: uid}.String()
		}
	}
	return moved
}
