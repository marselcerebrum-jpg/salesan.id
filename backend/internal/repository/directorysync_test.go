package repository

import (
	"context"
	"testing"

	"github.com/salesan/omnichannel/backend/internal/models"
)

// The batched member write must behave as writing them one at a time did.
func TestIntegrationUpsertGroupMembersBatch(t *testing.T) {
	f := newFixture(t, models.ConversationTypeGroup)
	ctx := context.Background()

	list := func() map[string]string {
		t.Helper()
		rows, err := f.repo.pool.Query(ctx, `
			select jid, coalesce(phone_number,'-') || '/' || coalesce(display_name,'-') || '/' || is_admin
			  from public.conversation_members where conversation_id = $1`, f.conversationID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		return out
	}
	put := func(m ...GroupMember) {
		t.Helper()
		if err := f.repo.UpsertGroupMembers(ctx, f.conversationID, m); err != nil {
			t.Fatalf("upsert members: %v", err)
		}
	}
	want := func(step string, expected map[string]string) {
		t.Helper()
		got := list()
		if len(got) != len(expected) {
			t.Fatalf("%s: got %v, want %v", step, got, expected)
		}
		for k, v := range expected {
			if got[k] != v {
				t.Errorf("%s: %s = %q, want %q", step, k, got[k], v)
			}
		}
	}
	version := func(jid string) (v string) {
		t.Helper()
		if err := f.repo.pool.QueryRow(ctx, `select xmin::text from public.conversation_members
			where conversation_id = $1 and jid = $2`, f.conversationID, jid).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	put(
		GroupMember{JID: "a@lid", PhoneNumber: "628001", DisplayName: "Ani", IsAdmin: true},
		GroupMember{JID: "b@lid"},
		GroupMember{JID: "b@lid", DisplayName: "Budi"},
	)
	want("first sync, with a repeated entry", map[string]string{
		"a@lid": "628001/Ani/true", "b@lid": "-/Budi/false",
	})

	before := version("a@lid")
	// Blank values erase nothing; someone leaves, someone joins.
	put(GroupMember{JID: "a@lid", IsAdmin: true}, GroupMember{JID: "c@lid", DisplayName: "Cici"})
	want("second sync", map[string]string{"a@lid": "628001/Ani/true", "c@lid": "-/Cici/false"})
	if version("a@lid") != before {
		t.Error("an unchanged member was rewritten")
	}

	put(GroupMember{JID: "a@lid", DisplayName: "Ani S"}, GroupMember{JID: "c@lid", PhoneNumber: "628003"})
	want("changes", map[string]string{"a@lid": "628001/Ani S/false", "c@lid": "628003/Cici/false"})
}

// An entry is skipped only when writing it would change nothing.
func TestContactIndexUnchanged(t *testing.T) {
	row := &storedContact{jid: "628001@s.whatsapp.net", phone: "628001", name: "Ani", pushName: "ani"}
	lidRow := &storedContact{jid: "77@lid", lid: "77@lid"}
	idx := &ContactIndex{
		byJID:   map[string]*storedContact{row.jid: row, lidRow.jid: lidRow},
		byLID:   map[string]*storedContact{"77@lid": lidRow},
		byPhone: map[string]*storedContact{"628001": row},
	}
	base := UpsertContactInput{JID: row.jid, PhoneNumber: "628001", Name: "Ani", PushName: "ani"}
	with := func(change func(*UpsertContactInput)) UpsertContactInput {
		in := base
		change(&in)
		return in
	}
	for _, c := range []struct {
		name string
		in   UpsertContactInput
		same bool
	}{
		{"identical", base, true},
		{"blank name erases nothing", with(func(i *UpsertContactInput) { i.Name = "" }), true},
		{"other address, same number", with(func(i *UpsertContactInput) { i.JID = "628001@c.us" }), true},
		{"renamed", with(func(i *UpsertContactInput) { i.Name = "Ani S" }), false},
		{"new push name", with(func(i *UpsertContactInput) { i.PushName = "x" }), false},
		{"became a business", with(func(i *UpsertContactInput) { i.IsBusiness = true }), false},
		{"unknown person", UpsertContactInput{JID: "628999@s.whatsapp.net", PhoneNumber: "628999"}, false},
		{"number learned for a LID row", UpsertContactInput{JID: "77@lid", PhoneNumber: "628777"}, false},
		{"nothing new on a LID row", UpsertContactInput{JID: "77@lid"}, true},
	} {
		if got := idx.Unchanged(c.in); got != c.same {
			t.Errorf("%s: Unchanged = %v, want %v", c.name, got, c.same)
		}
	}
	var none *ContactIndex
	if none.Unchanged(base) {
		t.Error("with no index every entry must be written")
	}
}
