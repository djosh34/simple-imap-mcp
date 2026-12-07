package mail

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// ID names one mail: <mailbox>/<uidvalidity>/<uid>. The mailbox may itself
// contain slashes, so the last two parts are split off from the right.
// UIDVALIDITY makes an old id fail instead of opening the wrong mail.
type ID struct {
	Mailbox     string
	UIDValidity uint32
	UID         imap.UID
}

func (id ID) String() string {
	return fmt.Sprintf("%s/%d/%d", id.Mailbox, id.UIDValidity, id.UID)
}

func ParseID(s string) (ID, error) {
	bad := fmt.Errorf("bad id %q: want <mailbox>/<uidvalidity>/<uid> as returned by search", s)
	i := strings.LastIndexByte(s, '/')
	if i < 0 {
		return ID{}, bad
	}
	j := strings.LastIndexByte(s[:i], '/')
	if j <= 0 {
		return ID{}, bad
	}
	validity, err := strconv.ParseUint(s[j+1:i], 10, 32)
	if err != nil {
		return ID{}, bad
	}
	uid, err := strconv.ParseUint(s[i+1:], 10, 32)
	if err != nil || uid == 0 {
		return ID{}, bad
	}
	return ID{Mailbox: s[:j], UIDValidity: uint32(validity), UID: imap.UID(uid)}, nil
}
