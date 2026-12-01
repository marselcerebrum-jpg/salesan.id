package repository

import (
	"context"
	"strings"

	"github.com/google/uuid"
)

// ContactIndex is one number's address book as it is already stored, read once
// so a directory sync can tell which entries would change anything.
//
// A sync used to write every entry it was given, one lookup and one update
// each, on every reconnect of every number: about 177 million updates between
// September and December, nearly all rewriting a row with what it already
// held. After a restart the numbers did this at once and 26 of 38 ran out of
// time before reaching the end.
type ContactIndex struct {
	byJID, byLID, byPhone map[string]*storedContact
}

type storedContact struct {
	jid, lid, phone, name, pushName, businessName string
	isBusiness                                    bool
}

// LoadContactIndex reads the stored contacts of one number.
func (r *Repo) LoadContactIndex(ctx context.Context, accountID uuid.UUID) (*ContactIndex, error) {
	rows, err := r.pool.Query(ctx, `
		select jid, coalesce(lid_jid, ''), coalesce(phone_number, ''), coalesce(name, ''),
		       coalesce(push_name, ''), coalesce(business_name, ''), is_business
		  from public.contacts
		 where account_id = $1`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	idx := &ContactIndex{
		byJID:   map[string]*storedContact{},
		byLID:   map[string]*storedContact{},
		byPhone: map[string]*storedContact{},
	}
	for rows.Next() {
		c := &storedContact{}
		if err := rows.Scan(&c.jid, &c.lid, &c.phone, &c.name,
			&c.pushName, &c.businessName, &c.isBusiness); err != nil {
			return nil, err
		}
		idx.byJID[c.jid] = c
		if c.lid != "" {
			idx.byLID[c.lid] = c
		}
		if c.phone != "" {
			idx.byPhone[c.phone] = c
		}
	}
	return idx, rows.Err()
}

// Unchanged reports whether UpsertContact would leave the stored row exactly as
// it is. It follows that function's own rules: the row is found by JID, then by
// LID, then by number; blank values erase nothing; and a number or LID already
// on the row is never replaced. Anything it is unsure of is reported as a
// change, which only costs the write that used to happen anyway.
func (i *ContactIndex) Unchanged(in UpsertContactInput) bool {
	if i == nil {
		return false
	}
	isLID := strings.HasSuffix(in.JID, "@lid")
	c := i.byJID[in.JID]
	if c == nil && isLID {
		c = i.byLID[in.JID]
	}
	if c == nil && in.PhoneNumber != "" {
		c = i.byPhone[in.PhoneNumber]
	}
	if c == nil {
		return false
	}
	fills := func(incoming, stored string) bool { return incoming != "" && incoming != stored }
	switch {
	case in.PhoneNumber != "" && c.phone == "",
		isLID && c.lid == "",
		fills(in.Name, c.name),
		fills(in.PushName, c.pushName),
		fills(in.BusinessName, c.businessName),
		in.IsBusiness && !c.isBusiness:
		return false
	}
	return true
}
