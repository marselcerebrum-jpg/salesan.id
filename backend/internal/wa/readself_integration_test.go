package wa

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/salesan/omnichannel/backend/internal/realtime"
	"github.com/salesan/omnichannel/backend/internal/repository"
)

// A chat must not turn read because the phone reports an older read again, or
// reports one salesan cannot place. Runs against SALESAN_TEST_DATABASE_URL,
// like the repository's integration tests, and is skipped without it.
func TestIntegrationReadElsewhereLeavesNewerMessagesUnread(t *testing.T) {
	dsn := os.Getenv("SALESAN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SALESAN_TEST_DATABASE_URL is not set; skipping database integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := repository.New(pool)
	suffix := uuid.NewString()[:8]
	chat := "628111@s.whatsapp.net"
	var workspaceID, accountID, conversationID uuid.UUID

	scan := func(dest any, sql string, args ...any) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql, args...).Scan(dest); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	scan(&workspaceID, `insert into public.workspaces (name, slug) values ($1, $1) returning id`, "read-"+suffix)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `delete from public.workspaces where id = $1`, workspaceID)
	})
	scan(&accountID, `insert into public.whatsapp_accounts (workspace_id, name, device_id)
		values ($1, 'Test', $2) returning id`, workspaceID, "D-"+suffix[:6])
	scan(&conversationID, `insert into public.conversations (workspace_id, account_id, chat_jid, type)
		values ($1, $2, $3, 'personal') returning id`, workspaceID, accountID, chat)

	s := &Session{
		AccountID:   accountID,
		WorkspaceID: workspaceID,
		log:         log,
		mgr:         &Manager{repo: repo, hub: realtime.NewHub(log), log: log},
	}

	start := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	incoming := func(waID string, at time.Time) {
		t.Helper()
		body := waID
		if _, _, err := repo.InsertMessage(ctx, repository.InsertMessageInput{
			WorkspaceID: workspaceID, AccountID: accountID, ConversationID: conversationID,
			WAMessageID: waID, Type: "text", Body: &body, Status: "delivered", Timestamp: at,
		}); err != nil {
			t.Fatalf("insert %s: %v", waID, err)
		}
	}
	// want checks both what the badge counts and what the rows say.
	want := func(step string, badge, unreadRows int) {
		t.Helper()
		var gotBadge, gotRows int
		scan(&gotBadge, `select unread_count from public.conversations where id = $1`, conversationID)
		scan(&gotRows, `select count(*) from public.messages
			where conversation_id = $1 and not from_me and read_at is null`, conversationID)
		if gotBadge != badge || gotRows != unreadRows {
			t.Errorf("%s: badge %d and %d unread rows, want %d and %d", step, gotBadge, gotRows, badge, unreadRows)
		}
	}

	incoming("harga", start)
	s.applyReadSelf(ctx, []string{"harga"}, chat, start.Add(time.Minute))
	want("first read on the phone", 0, 0)

	incoming("jadi-beli", start.Add(5*time.Minute))
	want("a new message", 1, 1)

	// The phone reports the old read again.
	s.applyReadSelf(ctx, []string{"harga"}, chat, start.Add(6*time.Minute))
	want("the same read reported again", 1, 1)

	// A read naming something salesan never stored, made before the new
	// message arrived.
	s.applyReadSelf(ctx, []string{"not-stored"}, chat, start.Add(2*time.Minute))
	want("an older read of an unstored message", 1, 1)

	// The same through the app-state route, which is how "mark as read" on the
	// phone arrives.
	if err := repo.SetConversationReadState(ctx, accountID, chat, true, start.Add(2*time.Minute)); err != nil {
		t.Fatalf("older mark as read: %v", err)
	}
	want("an older mark-as-read", 1, 1)

	// And a genuine one still clears the chat.
	s.applyReadSelf(ctx, []string{"not-stored-either"}, chat, start.Add(7*time.Minute))
	want("a read made after the message", 0, 0)

	incoming("lagi", start.Add(8*time.Minute))
	s.applyReadSelf(ctx, []string{"lagi"}, chat, start.Add(9*time.Minute))
	want("reading the named message", 0, 0)
}
