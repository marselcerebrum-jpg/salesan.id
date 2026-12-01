package wa

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/salesan/omnichannel/backend/internal/realtime"
	"github.com/salesan/omnichannel/backend/internal/repository"
)

// Label sync states surfaced to the UI.
const (
	LabelSyncIdle    = "idle"
	LabelSyncSyncing = "syncing"
	LabelSyncSynced  = "synced"
	LabelSyncFailed  = "failed"
	// LabelSyncPartial is a number whose labels are usable but not proven.
	//
	// Neither of the other two fits, and forcing one lies in a direction. A
	// number reading labels from a snapshot nothing vouched for is not synced,
	// because a label changed here will not reach the phone while the stored
	// version sits at zero. It is not failed either, because the labels are on
	// screen and being worked with.
	LabelSyncPartial = "partial"
)

// waLabelPalette approximates the fixed colour wheel WhatsApp Business offers
// for labels. The wire format is a palette index, not a colour value, so the
// index is what round-trips; these hexes are only for rendering.
var waLabelPalette = []string{
	"#FF9485", "#64C4FF", "#FFD429", "#DB6FDF", "#7CCFAD",
	"#5AB6F5", "#FF8B8B", "#C4A2FF", "#93CE7A", "#FFB347",
	"#8FD7E8", "#F5A3C7", "#B4B4FF", "#FFCC80", "#A5D6A7",
	"#EF9A9A", "#CE93D8", "#80DEEA", "#D4C36A", "#BCAAA4",
}

func waLabelColor(index int32) string {
	if index < 0 {
		index = 0
	}
	return waLabelPalette[int(index)%len(waLabelPalette)]
}

// waLabelColorIndex maps a hex colour back onto WhatsApp's palette. An unknown
// colour falls back to the first slot: the exact shade matters far less than
// the label existing on both sides.
func waLabelColorIndex(hex string) int32 {
	for i, c := range waLabelPalette {
		if c == hex {
			return int32(i)
		}
	}
	return 0
}

// --- inbound: phone -> web ---------------------------------------------------

// handleLabelEdit mirrors a label definition created, renamed, recoloured or
// deleted on the phone.
func (s *Session) handleLabelEdit(evt *events.LabelEdit) {
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()

	name := sanitizeDisplayName(evt.Action.GetName())
	deleted := evt.Action.GetDeleted()

	// Idempotency: the same mutation is replayed on reconnect, on snapshot
	// recovery, and as an echo of a change this app pushed. The key folds in
	// the timestamp so a genuinely new edit is never mistaken for a replay.
	key := fmt.Sprintf("edit:%s:%d:%s:%t", evt.LabelID, evt.Timestamp.UnixMilli(), name, deleted)
	fresh, err := s.mgr.repo.ClaimLabelEvent(ctx, s.AccountID, key)
	if err != nil {
		s.log.Warn("claim label event", "err", err)
	} else if !fresh {
		s.log.Debug("label edit already applied, skipping", "label_id", evt.LabelID)
		return
	}

	if name == "" && !deleted {
		// WhatsApp ships unnamed built-ins; a placeholder keeps chats carrying
		// that label from losing their tag.
		name = "Label " + evt.LabelID
	}

	colorIndex := int(evt.Action.GetColor())
	label, changed, err := s.mgr.repo.UpsertWALabel(ctx, repository.UpsertWALabelInput{
		WorkspaceID: s.WorkspaceID,
		AccountID:   s.AccountID,
		WALabelID:   evt.LabelID,
		Name:        name,
		Color:       waLabelColor(evt.Action.GetColor()),
		ColorIndex:  colorIndex,
		Deleted:     deleted,
		Timestamp:   evt.Timestamp,
	})
	if err != nil {
		s.log.Warn("apply label definition", "label_id", evt.LabelID, "err", err)
		return
	}
	if !changed {
		// A newer mutation is already stored; WhatsApp's latest wins.
		s.log.Debug("label edit is older than stored state, ignored", "label_id", evt.LabelID)
		return
	}

	s.log.Info("label from phone applied",
		"label_id", evt.LabelID, "name", name, "deleted", deleted)

	// The history records only genuine changes: `changed` is false for a replay
	// or an older mutation, and both returned above. admin_id stays null —
	// this came from the phone, and WhatsApp does not say who was holding it.
	if label != nil || deleted {
		eventType := repository.LabelEventUpdated
		if deleted {
			eventType = repository.LabelEventDeleted
		}
		if err := s.recordPhoneLabelDefinition(ctx, evt.LabelID, eventType, evt.Timestamp); err != nil {
			s.log.Warn("record label definition history", "label_id", evt.LabelID, "err", err)
		}
	}

	if !deleted && label != nil {
		s.drainPendingLabels(ctx, evt.LabelID)
	}
	s.broadcastLabels(ctx, "label.changed")
}

// recordPhoneLabelDefinition appends a definition change made on the phone.
//
// The label is looked up by its WhatsApp id rather than passed in, because a
// deletion returns no row: the tombstone is still there and still carries the
// name the history needs to freeze.
func (s *Session) recordPhoneLabelDefinition(
	ctx context.Context,
	waLabelID, eventType string,
	at time.Time,
) error {
	label, err := s.mgr.repo.GetLabelByWAID(ctx, s.AccountID, waLabelID)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return nil
		}
		return err
	}
	_, err = s.mgr.repo.RecordLabelEvent(ctx, repository.LabelEventInput{
		AccountID:  s.AccountID,
		EventType:  eventType,
		ToLabelID:  &label.ID,
		Source:     repository.ChangeSourceWhatsApp,
		OccurredAt: at,
		EventKey:   fmt.Sprintf("def:%s:%s:%d", eventType, waLabelID, at.UnixMilli()),
	})
	return err
}

// handleLabelAssociation attaches or detaches a label on a chat, as done on the
// phone.
func (s *Session) handleLabelAssociation(evt *events.LabelAssociationChat) {
	ctx, cancel := context.WithTimeout(context.Background(), eventTimeout)
	defer cancel()

	chat := evt.JID.ToNonAD().String()
	labeled := evt.Action.GetLabeled()

	key := fmt.Sprintf("assoc:%s:%s:%d:%t", evt.LabelID, chat, evt.Timestamp.UnixMilli(), labeled)
	fresh, err := s.mgr.repo.ClaimLabelEvent(ctx, s.AccountID, key)
	if err != nil {
		s.log.Warn("claim label association event", "err", err)
	} else if !fresh {
		return
	}

	applied, err := s.mgr.repo.SetChatLabelByWAID(ctx, s.AccountID, chat, evt.LabelID, labeled)
	if err != nil {
		s.log.Warn("apply label association", "label_id", evt.LabelID, "err", err)
		return
	}
	if !applied {
		// The definition or the chat has not arrived yet; park it for replay.
		if labeled {
			s.parkPendingLabel(evt.LabelID, chat)
		}
		s.log.Debug("label association parked", "label_id", evt.LabelID, "chat", chat)
		return
	}
	s.broadcastConversation(ctx, chat)
}

// parkPendingLabel remembers a chat awaiting its label definition.
func (s *Session) parkPendingLabel(waLabelID, chatJID string) {
	existing, _ := s.pendingLabels.LoadOrStore(waLabelID, []string{})
	queued, _ := existing.([]string)
	for _, jid := range queued {
		if jid == chatJID {
			return
		}
	}
	s.pendingLabels.Store(waLabelID, append(queued, chatJID))
}

// drainPendingLabels applies every association that was waiting on this label.
func (s *Session) drainPendingLabels(ctx context.Context, waLabelID string) {
	raw, ok := s.pendingLabels.LoadAndDelete(waLabelID)
	if !ok {
		return
	}
	queued, _ := raw.([]string)

	applied := 0
	for _, chat := range queued {
		ok, err := s.mgr.repo.SetChatLabelByWAID(ctx, s.AccountID, chat, waLabelID, true)
		if err != nil {
			s.log.Warn("replay label association", "label_id", waLabelID, "chat", chat, "err", err)
			continue
		}
		if ok {
			applied++
			s.broadcastConversation(ctx, chat)
		}
	}
	if applied > 0 {
		s.log.Info("replayed parked label associations",
			"label_id", waLabelID, "applied", applied, "queued", len(queued))
	}
}

// broadcastLabels pushes the account's current label set to the browser.
func (s *Session) broadcastLabels(ctx context.Context, reason string) {
	labels, err := s.mgr.repo.ListLabels(ctx, s.WorkspaceID, &s.AccountID)
	if err != nil {
		s.log.Warn("list labels for broadcast", "err", err)
		return
	}
	s.mgr.hub.Broadcast(s.WorkspaceID, realtime.EventLabelsUpdated, map[string]any{
		"account_id": s.AccountID,
		"reason":     reason,
		"labels":     labels,
	})
}

// --- outbound: web -> phone --------------------------------------------------

// LabelPush reports whether a change made in this app reached WhatsApp.
type LabelPush struct {
	// PushedToPhone is false when the change is stored locally but WhatsApp
	// does not know about it — the account is offline, or the patch failed.
	PushedToPhone bool   `json:"pushed_to_phone"`
	Reason        string `json:"reason,omitempty"`
}

func offline(reason string) *LabelPush { return &LabelPush{Reason: reason} }

// wedgedCollection reports whether a write failed because the collection's
// stored state no longer matches WhatsApp's, rather than for any of the
// ordinary reasons a write can fail.
//
// WhatsApp answers such a write with `409 conflict` and, in the same breath,
// fails to apply the patches it sends back. Both halves appear in one error
// string, which is the only place the two are reported together, so this reads
// them from the text. Matching on the code alone would catch conflicts that a
// retry genuinely fixes, and repairing the whole collection for one of those
// would cost the phone a full dump it did not need.
func wedgedCollection(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, `code="409"`) && strings.Contains(text, "LTHash")
}

// writeLanded reports whether a failed SendAppState had, in fact, already
// succeeded.
//
// whatsmeow does two things under one call: it sends the patch, and then reads
// the collection back. The send is judged first, and a genuine rejection comes
// back wrapped in ErrAppStateUpdate — that is the 409. Anything after that
// point happened to a patch WhatsApp had already accepted, and on a collection
// whose chain fails verification the read-back is exactly what fails:
//
//	failed to fetch app state after sending update: failed to decode app state
//	regular patches: failed to verify patch v298: mismatching LTHash
//
// We were treating that as a refusal. The label was on WhatsApp, the operator
// was told it was rejected, and the local row was deliberately not written —
// producing precisely the divergence that writing WhatsApp first is meant to
// prevent, in the opposite direction.
//
// The stored versions say it plainly: CEREBRUM 20753 sits at v305 while its
// chain fails at v298, and TIM PEMBIMBING at v713 against v703. Both are past
// the broken link, which only happens if write after write landed.
func writeLanded(err error) bool {
	return err != nil &&
		!errors.Is(err, whatsmeow.ErrAppStateUpdate) &&
		strings.Contains(err.Error(), "failed to fetch app state after sending update")
}

// repairAndRetryLabelWrite clears the collection, waits for WhatsApp to send it
// back, and runs the write once more.
//
// An operator tagging a chat is the same signal as pressing Sinkron: somebody
// is at the screen and the phone is presumed reachable. So this forces the
// repair immediately rather than waiting out the backoff that protects a phone
// nobody is watching.
//
// The retry is deliberately single. If the collection is still not writable
// after a fresh copy has landed, trying again in the same request only makes
// the operator wait longer for the same answer.
func (s *Session) repairAndRetryLabelWrite(
	ctx context.Context,
	send func() error,
) error {
	s.log.Warn("label write refused because the collection is out of step; repairing it now")

	if _, err := s.requestAppStateRecovery(ctx, appstate.WAPatchRegular, true); err != nil {
		return fmt.Errorf("meminta WhatsApp mengirim ulang label: %w", err)
	}
	if err := s.waitAppStateWritable(ctx, appstate.WAPatchRegular, labelWriteWait); err != nil {
		return err
	}
	return send()
}

// labelWedgedMessage is what the operator is told when even the repair did not
// make the collection writable.
//
// Deliberately not the library's own words. "server returned error updating app
// state (regular): <error code=409 ...> mismatching LTHash" tells somebody
// tagging a chat nothing they can act on, and the one thing they can act on —
// open WhatsApp on that phone — is not in it anywhere.
const labelWedgedMessage = "Daftar label di HP nomor ini sedang tidak sinkron, jadi WhatsApp menolak perubahannya. " +
	"Buka WhatsApp di HP tersebut dan biarkan terhubung sebentar, lalu tekan Sinkron pada nomor ini dan coba lagi."

// wedgedWriteMessage is what a label write on a wedged number answers with.
//
// No patch version and no claim about what has been tried: the admin reading it
// can do one thing, and the sentence says what that is.
const wedgedWriteMessage = "Label untuk nomor ini sedang bermasalah dari sisi WhatsApp, jadi belum bisa diubah dari salesan. " +
	"Sementara, ubah label langsung di aplikasi WhatsApp Business di HP. Salesan akan normal kembali dengan sendirinya."

// labelWriteWait bounds how long a write waits for a collection being
// recovered. Recovery normally completes in two to three seconds; beyond this
// the operator is better served by a clear failure than a hanging request.
const labelWriteWait = 20 * time.Second

// awaitWritable holds a label write until WhatsApp will accept patches for the
// `regular` collection.
//
// Recovery clears the local version, and the server rejects any patch built on
// a version it does not recognise with `409 conflict`. Without this wait, a
// label change made in the seconds after connecting fails for a reason that has
// nothing to do with the change itself.
func (s *Session) awaitWritable(ctx context.Context) error {
	return s.waitAppStateWritable(ctx, appstate.WAPatchRegular, labelWriteWait)
}

// session returns the connected session for an account, or a reason it is not
// usable.
func (m *Manager) connectedSession(accountID uuid.UUID) (*Session, string) {
	s, ok := m.Session(accountID)
	if !ok || !s.IsConnected() {
		return nil, "Akun WhatsApp tidak terhubung — perubahan tersimpan di sini, belum dikirim ke HP."
	}
	return s, ""
}

// PushLabelDefinition creates, renames or deletes a label on WhatsApp.
//
// A label created in this app has no WhatsApp id until this runs; the id it is
// given here becomes its shared identity from then on.
func (m *Manager) PushLabelDefinition(
	ctx context.Context,
	workspaceID, labelID uuid.UUID,
	accountID uuid.UUID,
	deleted bool,
) (*LabelPush, error) {
	label, err := m.repo.GetLabel(ctx, workspaceID, labelID)
	if err != nil && !deleted {
		return nil, err
	}

	s, reason := m.connectedSession(accountID)
	if s == nil {
		return offline(reason), nil
	}
	if err := s.awaitWritable(ctx); err != nil {
		return offline("Label sedang disinkronkan dari HP, coba lagi sebentar."), nil
	}

	waID := ""
	name, colorIndex := "", int32(0)
	if label != nil {
		name = label.Name
		if label.ColorIndex != nil {
			colorIndex = int32(*label.ColorIndex)
		} else {
			colorIndex = waLabelColorIndex(label.Color)
		}
		if label.WALabelID != nil {
			waID = *label.WALabelID
		}
	}

	if waID == "" {
		if deleted {
			// Never existed on the phone; nothing to remove there.
			return &LabelPush{PushedToPhone: true}, nil
		}
		allocated, err := m.repo.NextWALabelID(ctx, accountID)
		if err != nil {
			return offline("Gagal mengalokasikan ID label: " + err.Error()), nil
		}
		waID = allocated
	}

	send := func() error {
		return s.sendAppState(ctx, appstate.BuildLabelEdit(waID, name, colorIndex, deleted))
	}
	if err := send(); err != nil {
		// Creating a label is the first write most operators make, so it is
		// also where a collection that fell out of step is first noticed. Same
		// treatment as tagging a chat: repair it and write once more.
		if writeLanded(err) {
			s.log.Info("label definition landed; only reading it back failed",
				"label", name, "err", err)
		} else if wedgedCollection(err) {
			if err = s.repairAndRetryLabelWrite(ctx, send); err != nil {
				s.log.Warn("push label definition still refused after repair",
					"label", name, "err", err)
				return offline(labelWedgedMessage), nil
			}
			s.log.Info("label definition pushed after repairing the collection", "label", name)
		} else {
			s.log.Warn("push label definition", "label", name, "err", err)
			return offline("WhatsApp menolak perubahan: " + err.Error()), nil
		}
	}

	if !deleted {
		if err := m.repo.AdoptWALabelID(ctx, labelID, accountID, waID, int(colorIndex)); err != nil {
			s.log.Warn("record adopted label id", "err", err)
		}
	}

	s.log.Info("label definition pushed to phone",
		"wa_label_id", waID, "name", name, "deleted", deleted)
	return &LabelPush{PushedToPhone: true}, nil
}

// PushChatLabel attaches or detaches a label on a chat, on WhatsApp.
func (m *Manager) PushChatLabel(
	ctx context.Context,
	workspaceID, conversationID, labelID uuid.UUID,
	labeled bool,
) (*LabelPush, error) {
	conv, err := m.repo.GetConversation(ctx, workspaceID, conversationID)
	if err != nil {
		return nil, err
	}
	label, err := m.repo.GetLabel(ctx, workspaceID, labelID)
	if err != nil {
		return nil, err
	}

	s, reason := m.connectedSession(conv.AccountID)
	if s == nil {
		return offline(reason), nil
	}
	if err := s.awaitWritable(ctx); err != nil {
		return offline("Label sedang disinkronkan dari HP, coba lagi sebentar."), nil
	}

	chatJID, err := types.ParseJID(conv.ChatJID)
	if err != nil {
		return nil, fmt.Errorf("invalid chat jid %q: %w", conv.ChatJID, err)
	}

	// A label belonging to another account cannot be pushed here: label ids are
	// per-account, and reusing one would tag the wrong chat on the wrong phone.
	if label.AccountID != nil && *label.AccountID != conv.AccountID {
		return offline("Label ini milik akun WhatsApp lain."), nil
	}

	waID := ""
	if label.WALabelID != nil {
		waID = *label.WALabelID
	}
	if waID == "" {
		// First use of a locally created label: define it on the phone first.
		push, err := m.PushLabelDefinition(ctx, workspaceID, labelID, conv.AccountID, false)
		if err != nil {
			return nil, err
		}
		if !push.PushedToPhone {
			return push, nil
		}
		refreshed, err := m.repo.GetLabel(ctx, workspaceID, labelID)
		if err != nil {
			return nil, err
		}
		if refreshed.WALabelID == nil {
			return offline("Label belum memperoleh ID dari WhatsApp."), nil
		}
		waID = *refreshed.WALabelID
	}

	// Pushed under both of the chat's addresses, when it has two.
	//
	// A person is addressed by phone number and by LID, and a conversation here
	// is keyed by whichever form happened to arrive first. The phone indexes its
	// label associations by one of them, and from this side there is no way to
	// know which: the inbound handler already matches on `chat_jid or pn_jid`
	// precisely because either is what turns up.
	//
	// So sending only the form our row carries is a coin flip, and a lost flip
	// is silent in the worst way: WhatsApp accepts the patch and stores it under
	// a key the phone never reads, so the web shows the label, the phone shows
	// nothing, and no error is raised anywhere. One extra mutation removes the
	// guess. The unused key is an orphan entry in app state and nothing more.
	for _, jid := range s.labelChatAddresses(ctx, chatJID) {
		send := func() error {
			return s.sendAppState(ctx, appstate.BuildLabelChat(jid, waID, labeled))
		}

		err := send()
		if writeLanded(err) {
			// Accepted by WhatsApp; the error belongs to the read-back. Treated
			// as the success it is, and the collection is read again on the
			// next reconciliation pass like any other.
			s.log.Info("chat label landed; only reading it back failed",
				"wa_label_id", waID, "chat", jid.String(), "labeled", labeled, "err", err)
			continue
		}
		if wedgedCollection(err) {
			// Except when the repair is already known not to work.
			//
			// The repair clears the stored version and asks the phone for a
			// fresh copy. On a collection wedged at a patch WhatsApp itself
			// cannot serve consistently, that answer never comes — CEREBRUM
			// UTAMA was asked four times and replied none — so the sequence is:
			// throw away a usable version, wait twenty seconds, fail the write
			// anyway, and leave the account unable to write labels at all until
			// the ninety second gate expires and puts the version back.
			//
			// Every part of that is worse than saying so immediately.
			if w, ok := s.wedgedAt(appstate.WAPatchRegular); ok && w.patch > 0 {
				// The refusal itself is logged, not just the fact of it. Without
				// it there is no way to tell a 409 that means "you are behind"
				// from one that means something else, and that was the question
				// standing between a wedged number and working labels.
				s.log.Warn("not repairing a collection wedged at a known patch; the phone does not answer",
					"wa_label_id", waID, "chat", jid.String(), "wedged_at", w.patch, "err", err)
				// Not labelWedgedMessage, which ends in "tekan Sinkron": that is
				// the instruction this account has already disproved, and
				// routing a wedged number to it would be the third time the same
				// wrong advice reached somebody from a different place.
				//
				// Written for the admin at the screen, who needs what to do now
				// rather than the patch version; that is in the log line above.
				return offline(wedgedWriteMessage), nil
			}

			// The collection is out of step rather than the write being wrong.
			// Repair it and try the same write once more, so the operator's
			// action lands instead of being handed back to them.
			err = s.repairAndRetryLabelWrite(ctx, send)
			if writeLanded(err) {
				s.log.Info("chat label landed on the retry; only reading it back failed",
					"wa_label_id", waID, "chat", jid.String(), "err", err)
				continue
			}
			if wedgedCollection(err) || err != nil {
				s.log.Warn("push chat label still refused after repair",
					"wa_label_id", waID, "chat", jid.String(), "err", err)
				return offline(labelWedgedMessage), nil
			}
			s.log.Info("chat label pushed after repairing the collection",
				"wa_label_id", waID, "chat", jid.String())
		} else if err != nil {
			s.log.Warn("push chat label", "wa_label_id", waID, "chat", jid.String(), "err", err)
			return offline("WhatsApp menolak perubahan: " + err.Error()), nil
		} else {
			s.log.Info("chat label pushed to phone",
				"wa_label_id", waID, "chat", jid.String(), "labeled", labeled)
		}
	}
	return &LabelPush{PushedToPhone: true}, nil
}

// labelChatAddresses lists every address this chat answers to.
//
// One entry for a group, which has only ever had one address. Up to two for a
// person: the form the conversation is stored under, and the other form
// whatsmeow's own mapping knows about.
func (s *Session) labelChatAddresses(ctx context.Context, chat types.JID) []types.JID {
	out := []types.JID{chat.ToNonAD()}
	add := func(other types.JID) {
		if other.IsEmpty() || other.ToNonAD() == out[0] {
			return
		}
		out = append(out, other.ToNonAD())
	}

	switch chat.Server {
	case types.DefaultUserServer, types.LegacyUserServer:
		if lid, err := s.client.Store.LIDs.GetLIDForPN(ctx, chat.ToNonAD()); err == nil {
			add(lid)
		}
	case types.HiddenUserServer:
		if pn, err := s.client.Store.LIDs.GetPNForLID(ctx, chat.ToNonAD()); err == nil {
			add(pn)
		}
	}
	return out
}

// --- keeping the phone's side live ------------------------------------------

// appStateRetryCooldown throttles automatic recovery requests. A wedged
// collection fails on every notification, and each recovery costs the phone a
// full plaintext dump of the collection.
const appStateRetryCooldown = 20 * time.Second

// appStateForceAfter is how many consecutive decode failures on one collection
// are treated as wedged rather than unlucky.
//
// Below this the repair stays polite, because clearing the stored version
// blocks label writes until the snapshot lands and a collection that merely
// fell behind does not need that. At this point politeness has stopped being a
// kindness: HP UTAMA on JADISEKDIN failed on the same patch thirty-three times
// in two hours, and every label written from salesan was refused by WhatsApp
// with `409 conflict` throughout. Three is enough to be sure and short enough
// that nobody spends an afternoon unable to label a chat.
const appStateForceAfter = 3

// appStateForceBackoff is the least time between two forced re-reads of one
// collection.
//
// A forced re-read costs the phone a full plaintext dump and only repairs
// anything if the phone answers. When it does not answer, the collection stays
// wedged and the failures resume, so without a floor the repair becomes a loop
// that asks a silent phone over and over. Fifteen minutes is long enough that a
// phone which is merely busy gets its turn, and short enough that one which
// comes back is repaired within the hour.
const appStateForceBackoff = 15 * time.Minute

// handleAppStateSyncError reacts to a live app-state notification that failed
// to decode.
//
// On accounts whose LTHash is permanently broken this fires on every label
// change made from the phone, and whatsmeow discards the mutations — so without
// this, a label added on the phone would stay invisible until someone pressed
// Sinkron. Requesting the plaintext copy turns that into a couple of seconds.
func (s *Session) handleAppStateSyncError(evt *events.AppStateSyncError) {
	patch, wedged := wedgedPatch(evt.Error)
	s.log.Warn("app state sync failed",
		"patch", evt.Name, "full_sync", evt.FullSync, "wedged_at", patch, "err", evt.Error)

	ctx, cancel := context.WithTimeout(s.mgr.rootCtx, eventTimeout)
	defer cancel()

	// A collection stuck at a patch version we have already watched fail gets
	// left alone until its turn comes round.
	//
	// Nothing on this side moves that number. The snapshot is WhatsApp's, the
	// MAC inside it is WhatsApp's, and reading it again fetches the same bytes
	// to be refused for the same reason. What used to happen instead was a read
	// every time the phone touched a label, plus the ten minute safety net,
	// for as long as the account stayed wedged — which on one number was weeks.
	//
	// The version is the whole mechanism. When it moves, WhatsApp has rebuilt
	// the snapshot and the next read is worth making immediately; noteWedge
	// resets the interval on its own in that case, so nothing here has to
	// notice.
	if wedged {
		now := time.Now()
		w, act := s.noteWedge(evt.Name, patch, now)
		if evt.Name == appstate.WAPatchRegular {
			if err := s.mgr.repo.SaveLabelWedge(ctx, s.AccountID, repository.LabelWedge{
				Patch: w.patch, Since: w.since, LastTry: w.lastTry, Attempts: w.attempts,
			}); err != nil {
				s.log.Warn("could not record the label wedge", "patch", evt.Name, "err", err)
			}
		}
		if !act {
			s.log.Info("collection still wedged at the same patch; not reading it again yet",
				"patch", evt.Name, "wedged_at", w.patch, "attempts", w.attempts,
				"next_in", w.wait(now).Round(time.Second).String())
			return
		}
	}

	// Repaired whichever collection failed; announced only for the one that
	// holds labels, since that is what the badge names.
	labels := evt.Name == appstate.WAPatchRegular
	if labels {
		_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncSyncing, "")
		s.broadcastSyncState(ctx, LabelSyncSyncing, "")
	}

	// Polite first, forceful once politeness has demonstrably failed.
	//
	// A recovery that keeps the stored version asks the phone to resend, and
	// the resent patches are then verified against the version we already
	// hold. When that version is the problem, every resend fails at the same
	// place, and the account is left unable to read labels from the phone or
	// write them to it. Counting the failures is what turns that endless loop
	// into a repair.
	failures := s.countAppStateFailure(evt.Name)

	// Except when the read that just failed was already a full one.
	//
	// A full read starts from version zero and verifies WhatsApp's snapshot on
	// its own. The version we store took no part in it, so clearing that
	// version cannot be what fixes this — it only makes the collection
	// unwritable until the phone answers, and spends one of the three forced
	// attempts on a question whose answer is already known. Checked before
	// mayForceAppState is called, because that call is what books the attempt.
	force := false
	if clearingCouldHelp(failures, evt.FullSync) {
		force = s.mayForceAppState(evt.Name)
	} else if evt.FullSync && failures == appStateForceAfter {
		s.log.Info("full sync failed, so the stored version is not the cause; not clearing it",
			"patch", evt.Name, "failures", failures)
	}
	if force {
		s.log.Warn("collection has failed repeatedly; clearing stored state and re-reading it whole",
			"patch", evt.Name, "failures", failures)
	}

	sent, err := s.requestAppStateRecovery(ctx, evt.Name, force)
	if err != nil {
		s.log.Warn("automatic app state recovery failed", "patch", evt.Name, "err", err)
		if labels {
			_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncFailed, err.Error())
			s.broadcastSyncState(ctx, LabelSyncFailed, err.Error())
		}
		return
	}
	if labels {
		// Whether or not a request went out just now, "syncing" needs an end.
		s.labelRecoverySince.CompareAndSwap(0, time.Now().Unix())
		s.settleAfterGrace("app_state_error")
	}
	if sent {
		s.log.Info("automatic app state recovery requested", "patch", evt.Name, "forced", force)
		if force {
			// Cleared, so the next failure starts a fresh count rather than
			// forcing again on the very next notification.
			s.resetAppStateFailures(evt.Name)
		}
	}
}

// countAppStateFailure records one decode failure and returns the run length.
func (s *Session) countAppStateFailure(name appstate.WAPatchName) int {
	v, _ := s.appStateFailures.LoadOrStore(string(name), new(atomic.Int32))
	n, ok := v.(*atomic.Int32)
	if !ok {
		return 1
	}
	return int(n.Add(1))
}

// resetAppStateFailures forgets the run of decode failures.
//
// It deliberately leaves appStateForcedAt alone. Clearing that here was what
// made the fifteen-minute floor unreachable: the count is zeroed the moment a
// forced re-read is sent, so deleting the timestamp in the same breath meant
// the next three failures — about half an hour on a wedged collection — were
// enough to clear the version again. The floor only means anything if the
// thing it is measuring from survives.
//
// The timestamp is cleared where it belongs, in appStateRecovered, which runs
// when a collection actually decodes.
func (s *Session) resetAppStateFailures(name appstate.WAPatchName) {
	if v, ok := s.appStateFailures.Load(string(name)); ok {
		if n, ok := v.(*atomic.Int32); ok {
			n.Store(0)
		}
	}
}

// appStateRecovered forgets everything this connection learned about a
// collection failing, which one that has just decoded has earned.
func (s *Session) appStateRecovered(name appstate.WAPatchName) {
	s.resetAppStateFailures(name)
	s.appStateForcedAt.Delete(string(name))
	if v, ok := s.appStateForceCount.Load(string(name)); ok {
		if n, ok := v.(*atomic.Int32); ok {
			n.Store(0)
		}
	}
}

// mayForceAppState reports whether enough time has passed to clear and re-read
// this collection again, and records the attempt when it says yes.
//
// The answer is no far more often than the failure count alone would suggest,
// and deliberately so: a phone that ignored the last request will ignore the
// next one, and asking anyway costs it a full dump each time while leaving the
// collection exactly as wedged. The account keeps reporting its labels as out
// of sync, which is the truth, until either the phone answers or someone
// presses Sinkron.
func (s *Session) mayForceAppState(name appstate.WAPatchName) bool {
	key := string(name)

	// A phone that has ignored this question several times running is not going
	// to answer the next one, and the asking is not free: each attempt clears
	// the stored version, shuts the write gate for ninety seconds, and bills the
	// phone for a full dump of the collection. Across the fleet it ran at five
	// hundred requests a day for three answers.
	//
	// So the attempts are budgeted. Past the budget the collection is left
	// exactly as it is — behind, but readable and writable — and the indicator
	// says so, which is the one thing that gets a human to open the phone.
	if v, ok := s.appStateForceCount.Load(key); ok {
		if n, ok := v.(*atomic.Int32); ok && n.Load() >= appStateForceBudget {
			s.log.Debug("forced re-reads for this collection are spent; waiting for the operator",
				"patch", name, "spent", n.Load())
			return false
		}
	}

	if last, ok := s.appStateForcedAt.Load(key); ok {
		if at, _ := last.(time.Time); time.Since(at) < appStateForceBackoff {
			s.log.Debug("already cleared this collection recently; leaving it to the phone",
				"patch", name, "since", time.Since(at).Round(time.Second))
			return false
		}
	}

	s.appStateForcedAt.Store(key, time.Now())
	v, _ := s.appStateForceCount.LoadOrStore(key, new(atomic.Int32))
	if n, ok := v.(*atomic.Int32); ok {
		n.Add(1)
	}
	return true
}

// appStateForceSpent reports whether this connection has used up its forced
// re-reads of a collection without one landing.
func (s *Session) appStateForceSpent(name appstate.WAPatchName) bool {
	v, ok := s.appStateForceCount.Load(string(name))
	if !ok {
		return false
	}
	n, ok := v.(*atomic.Int32)
	return ok && n.Load() >= appStateForceBudget
}

// appStateForceBudget is how many forced re-reads of one collection this
// connection will spend before it stops asking.
//
// Three, because the evidence says the answer does not change: five hundred and
// twenty-five requests across the fleet in a day produced three snapshots, none
// of them for the collection that holds labels. A phone that is going to answer
// answers within seconds; one that has stayed silent through three full dumps is
// not being slow, and the fourth attempt only takes the collection apart again.
//
// The budget is per connection, so reconnecting an account — or pressing
// Sinkron, which takes its own path — starts the attempts over.
const appStateForceBudget = 3

// --- reconciliation ----------------------------------------------------------

// labelReconcileInterval is how often each connected account re-reads its label
// set from WhatsApp.
//
// Live mutations are the fast path and normally arrive within a second or two;
// this is the safety net for the cases they cannot cover — a mutation dropped
// while the socket was down, an app-state notification that failed silently, or
// a phone that never announced a change at all.
const labelReconcileInterval = 10 * time.Minute

// reconcileLabels re-reads the account's app state and republishes the result.
//
// WhatsApp is the source of truth: whatever it reports replaces what we hold,
// with the newest mutation timestamp winning any conflict. Running it is
// idempotent, so a scheduled pass and a manual Sinkron can overlap harmlessly.
func (s *Session) reconcileLabels(ctx context.Context, reason string) {
	if !s.IsConnected() {
		return
	}

	_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncSyncing, "")
	s.broadcastSyncState(ctx, LabelSyncSyncing, "")

	// Never forced: an automatic pass must not clear app-state versions, which
	// would leave the collection unwritable while it waits on the phone.
	outcome := s.syncAppState(ctx, false)

	// Record what happened to the collection labels live in, before deciding
	// what the badge should say about it. These two answer different questions
	// and the account needs both: the badge is what the operator glances at,
	// and this is what a health check can be built on without being lied to.
	s.recordLabelReadability(ctx, outcome)

	// A wedge that has outlasted the confirmation window is healed here rather
	// than waiting for somebody to notice it, because nobody was: a number sat
	// unable to sync labels for a day while the warning box said so on a page
	// that is not the page anyone works in.
	s.healProvenWedge(ctx, reason)

	// The badge says "label", so only the collection labels live in may move
	// it. See labelOnly.
	outcome = labelOnly(outcome)

	switch {
	case len(outcome.Errors) > 0:
		detail := errorsJoin(outcome.Errors)
		s.log.Warn("label reconciliation failed", "reason", reason, "err", detail)
		_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncFailed, detail)
		s.broadcastSyncState(ctx, LabelSyncFailed, detail)

	case len(outcome.Recovering) > 0:
		// Recovery is in flight; AppStateSyncComplete flips the state to synced
		// once the phone answers.
		//
		// Except it may never answer. Nothing was written here at all, which
		// left the badge reading "Menyinkronkan label" with no error and no end:
		// six minutes, an hour, until the process restarted. That is the worst
		// thing an indicator can do, because the labels on screen were correct
		// and usable the whole time and it said otherwise.
		//
		// So the wait is bounded. Past the grace period the badge settles to
		// synced, which is the honest reading: what is on screen is the set
		// WhatsApp last gave us, and a refresh is still outstanding. The
		// timestamp is deliberately NOT cleared here, so every later pass that
		// still finds recovery outstanding settles immediately instead of
		// flapping between the two states every ten minutes.
		s.log.Info("label reconciliation awaiting phone recovery",
			"reason", reason, "patches", outcome.Recovering)

		since := s.labelRecoverySince.Load()
		if since == 0 {
			s.labelRecoverySince.Store(time.Now().Unix())
			s.settleAfterGrace(reason)
			break
		}
		waited := time.Since(time.Unix(since, 0))
		if waited < labelRecoveryGrace {
			break
		}
		s.settleLabelRecovery(ctx, reason, waited)

	case len(outcome.Wedged) > 0:
		// Skipped on purpose, because the collection is stuck at a patch
		// version already watched fail and its turn has not come round.
		//
		// This branch did not exist when the skip was added, so the pass fell
		// through to `default` and announced a clean sync — which is how a
		// number with no labels at all came to read "synced" with nothing in it.
		s.log.Info("label reconciliation skipped a wedged collection",
			"reason", reason, "patches", outcome.Wedged)
		s.settleLabelIndicator(ctx)

	case len(outcome.Stale) > 0:
		// Could not refresh, but the stored state is intact and writable.
		// Synced rather than failed, so the badge does not cry wolf on every
		// pass — unless there is no stored state to be intact, which
		// settleLabelIndicator is what checks.
		s.log.Info("label reconciliation kept existing state",
			"reason", reason, "patches", outcome.Stale)
		s.labelRecoverySince.Store(0)
		s.settleLabelIndicator(ctx)

	default:
		s.labelRecoverySince.Store(0)
		_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncSynced, "")
		s.broadcastSyncState(ctx, LabelSyncSynced, "")
		s.broadcastLabels(ctx, "reconcile:"+reason)
	}
}

// recordLabelReadability writes down whether `regular` could be read this pass.
//
// Only `regular` is consulted. The other collections carry read state, archive
// flags and contact names: worth syncing, but a number whose labels are current
// is not unhealthy because its mute list is behind, and folding them together
// would put six numbers on a warning list that only three belong on.
func (s *Session) recordLabelReadability(ctx context.Context, outcome appStateOutcome) {
	name := string(appstate.WAPatchRegular)

	if slices.Contains(outcome.OK, name) {
		if err := s.mgr.repo.MarkLabelCollectionRead(ctx, s.AccountID); err != nil {
			s.log.Warn("could not record that labels were read", "err", err)
		}
		return
	}

	var wedged *wedgeState
	if w, ok := s.wedgedAt(appstate.WAPatchRegular); ok && w.patch > 0 {
		wedged = &w
	}

	// Stale means the stored set is intact and still usable, which is a real
	// difference from Recovering or a hard error — but it is still a pass that
	// did not read anything, and six days of those is what blindness looks like
	// from the inside.
	reason := "koleksi label tidak dapat dibaca dari WhatsApp"
	switch {
	// Said before the others, and worded the way it is, because the two
	// sentences it replaces sent somebody to re-pair a phone for nothing.
	//
	// "menunggu HP mengirim ulang" is an instruction to wait for the phone, and
	// on this failure the phone is not the problem and never answers: the
	// snapshot WhatsApp serves fails its own MAC. CEREBRUM UTAMA was paired
	// again on 13 October with a new device and new keys, and the same patch
	// v1176 was refused within seconds. Naming the patch version is what lets
	// anyone recognise the second occurrence as the same one.
	case wedged != nil:
		reason = wedgeDetail(*wedged)
	case len(outcome.Errors) > 0:
		reason = errorsJoin(outcome.Errors)
	case slices.Contains(outcome.Recovering, name):
		reason = "menunggu HP mengirim ulang koleksi label"
	case slices.Contains(outcome.Stale, name):
		reason = "koleksi label tidak dapat disegarkan; set lama masih dipakai"
	case slices.Contains(outcome.Wedged, name):
		// Reached only when the wedge is recorded but its patch version is
		// unknown, since the case above handles every wedge we can name.
		reason = "koleksi label tersangkut di data WhatsApp; menunggu jeda berikutnya"
	default:
		// `regular` is neither OK nor named anywhere: nothing to say about it.
		return
	}

	if err := s.mgr.repo.MarkLabelCollectionStale(ctx, s.AccountID, reason); err != nil {
		s.log.Warn("could not record that labels went stale", "err", err)
	}
}

// labelOnly narrows a pass's outcome to the collection labels live in.
//
// A pass also reads contact names (regular_high) and read state and archive
// flags (regular_low). Those still matter and are still repaired, but the
// indicator reads "Menyinkronkan label", and it was following all three: on
// 1 Dec nine numbers showed it for a whole ten minutes, waiting on the phone to
// resend read state while their labels had already been read.
//
// An error that names neither of the other two collections is kept, since a
// cancelled or expired pass did not read the labels either.
func labelOnly(o appStateOutcome) appStateOutcome {
	label := string(appstate.WAPatchRegular)
	keep := func(names []string) []string {
		if slices.Contains(names, label) {
			return []string{label}
		}
		return nil
	}
	out := appStateOutcome{
		OK:         keep(o.OK),
		Recovering: keep(o.Recovering),
		Stale:      keep(o.Stale),
		Wedged:     keep(o.Wedged),
	}
	for _, err := range o.Errors {
		text := err.Error()
		if strings.HasPrefix(text, string(appstate.WAPatchRegularLow)+":") ||
			strings.HasPrefix(text, string(appstate.WAPatchRegularHigh)+":") {
			continue
		}
		out.Errors = append(out.Errors, err)
	}
	return out
}

// settleAfterGrace ends the "syncing" claim once the grace period is up, if the
// phone still has not answered. Left to the periodic pass, that took ten
// minutes.
func (s *Session) settleAfterGrace(reason string) {
	time.AfterFunc(labelRecoveryGrace, func() {
		since := s.labelRecoverySince.Load()
		if since == 0 || !s.IsConnected() {
			return // answered, or the connection this was about is gone
		}
		select {
		case <-s.done:
			return
		default:
		}
		ctx, cancel := context.WithTimeout(s.mgr.rootCtx, eventTimeout)
		defer cancel()
		s.settleLabelRecovery(ctx, reason, time.Since(time.Unix(since, 0)))
	})
}

// settleLabelRecovery decides what the badge says when the phone has not sent
// the labels back in time.
//
// There are two different situations wearing one badge, and collapsing them is
// what let this rot for days: thirty-eight numbers all reading "synced" while
// seven could not read their labels at all and two held none whatsoever.
//
// While attempts remain, settling to synced is honest — the set on screen is
// the last one WhatsApp gave us and a refresh is merely outstanding. Once they
// are spent, nothing further will happen without a person, and a badge that
// says "synced" is the only thing standing between that person and the thirty
// seconds it takes to fix.
func (s *Session) settleLabelRecovery(ctx context.Context, reason string, waited time.Duration) {
	if s.appStateForceSpent(appstate.WAPatchRegular) {
		const detail = "Label tidak bisa dibaca dari HP. Buka WhatsApp di HP nomor ini, " +
			"biarkan terbuka, lalu tekan Sinkron."
		s.log.Warn("forced re-reads spent and the phone has not answered; asking for the operator",
			"reason", reason, "waited", waited.Round(time.Second))
		_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, LabelSyncFailed, detail)
		s.broadcastSyncState(ctx, LabelSyncFailed, detail)
		return
	}

	s.log.Warn("phone has not answered the label recovery; settling the indicator",
		"reason", reason, "waited", waited.Round(time.Second))
	s.settleLabelIndicator(ctx)
}

// labelRecoveryGrace is how long the indicator may claim to be syncing while
// waiting for the phone to resend its app state.
//
// Short, because the phone normally answers within seconds. Passing it does not
// mean anything is broken; it means the wait has stopped being news, and the
// badge is settled then.
const labelRecoveryGrace = 2 * time.Minute

func errorsJoin(errs []error) string {
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		parts = append(parts, e.Error())
	}
	return strings.Join(parts, "; ")
}

// startLabelReconciler runs periodic reconciliation for the lifetime of the
// session.
func (s *Session) startLabelReconciler() {
	s.mgr.wg.Add(1)
	go func() {
		defer s.mgr.wg.Done()

		// What the last session learned, before this one reads anything.
		//
		// Otherwise every reconnect and every deploy hands a number that has
		// been wedged for weeks a fresh full-speed schedule, and the backoff
		// never gets past its first step. The cause outlives the process, so
		// the record of it has to.
		func() {
			ctx, cancel := context.WithTimeout(s.mgr.rootCtx, 15*time.Second)
			defer cancel()
			w, err := s.mgr.repo.LoadLabelWedge(ctx, s.AccountID)
			if err != nil {
				s.log.Warn("could not read the recorded label wedge", "err", err)
				return
			}
			if w.Patch == 0 && w.Since.IsZero() {
				return
			}
			s.loadWedge(appstate.WAPatchRegular, wedgeState{
				patch: w.Patch, since: w.Since, attempts: w.Attempts, lastTry: w.LastTry,
			})
			s.log.Info("label collection was already wedged when we last looked",
				"wedged_at", w.Patch, "since", w.Since, "attempts", w.Attempts)
		}()

		ticker := time.NewTicker(labelReconcileInterval)
		defer ticker.Stop()

		for {
			select {
			case <-s.done:
				return
			case <-s.mgr.rootCtx.Done():
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(s.mgr.rootCtx, 3*time.Minute)
				s.reconcileLabels(ctx, "periodic")
				cancel()
			}
		}
	}()
}

// broadcastSyncState pushes the label sync indicator to the browser.
func (s *Session) broadcastSyncState(_ context.Context, state, detail string) {
	s.mgr.hub.Broadcast(s.WorkspaceID, realtime.EventLabelSyncState, map[string]any{
		"account_id": s.AccountID,
		"state":      state,
		"detail":     detail,
	})
}

// ResetLabelCollection asks WhatsApp to throw away the account's label
// collection and build it again from scratch.
//
// This is the only lever that reaches the server, and it exists because nothing
// on our side can: two numbers were unlinked, re-paired from a fresh QR, and
// failed again at the very same patch version their previous device failed at —
// v994 and v2665. A device that was created minutes earlier cannot have
// inherited a local fault, so the broken patch lives in WhatsApp's own record of
// the account. Re-reading it, politely or by force, only reads the same broken
// patch again.
//
// The cost is in whatsmeow's own words: "This will cause all linked devices to
// be logged out." Every linked device, not only ours — any WhatsApp Web the team
// has open on that number goes too, and the number needs a fresh QR afterwards.
// That is why this is never automatic and never a retry: a person decides, for
// one number, having been told.
//
// There is no reply to wait for. The notification is sent and the connection
// ends, so a caller that gets nil here has sent it, not had it confirmed.
func (m *Manager) ResetLabelCollection(ctx context.Context, accountID uuid.UUID) error {
	s, ok := m.Session(accountID)
	if !ok {
		return ErrSessionNotFound
	}
	if !s.IsConnected() {
		return ErrNotConnected
	}

	s.log.Warn("resetting the label collection on WhatsApp; every linked device will be logged out",
		"patch", appstate.WAPatchRegular)

	if _, err := s.client.SendPeerMessage(ctx,
		whatsmeow.BuildFatalAppStateExceptionNotification(appstate.WAPatchRegular)); err != nil {
		return fmt.Errorf("kirim perintah reset koleksi label: %w", err)
	}

	// The account is about to be logged out by WhatsApp, so the labels it holds
	// are a record of a collection that no longer exists. Saying so now is
	// kinder than letting the next screen imply the old set is still live.
	if err := m.repo.MarkLabelCollectionStale(ctx, accountID,
		"koleksi label sedang dibangun ulang oleh HP; nomor ini perlu scan QR lagi"); err != nil {
		s.log.Warn("could not record the reset", "err", err)
	}
	return nil
}

// clearingCouldHelp reports whether throwing away the stored version is even
// capable of fixing this failure.
//
// Two conditions, and the second is the one that was missing. Enough failures
// to be sure it is wedged rather than unlucky, and a read that actually used
// the stored version — because a full read starts from version zero, verifies
// WhatsApp's snapshot on its own, and leaves our version out of it entirely. A
// full read that fails has already proved the version is not the cause, so
// deleting it buys nothing and costs a collection that cannot be written to
// until the phone answers a question whose answer is already known.
func clearingCouldHelp(failures int, fullSync bool) bool {
	return failures >= appStateForceAfter && !fullSync
}

// settleLabelIndicator ends a pass that did not read the labels.
//
// "Synced" is a defensible thing to say about a number whose label set is on
// screen and merely a refresh behind. It is not defensible for a number that
// has never held a label, and until now one branch settled both: CEREBRUM UTAMA
// read "synced" with labels_read_at null, zero labels stored, and a collection
// wedged at v1176 — the exact lie labels_read_at was added to expose, told by
// the badge that column was meant to keep honest.
//
// So the claim is checked against the two facts that decide it: whether the
// collection is wedged, and whether it has ever been read at all.
func (s *Session) settleLabelIndicator(ctx context.Context) {
	var wedged *wedgeState
	if w, ok := s.wedgedAt(appstate.WAPatchRegular); ok && w.patch > 0 {
		wedged = &w
	}

	// Unknown counts as read. Inventing a failure out of a database error would
	// put a red badge on a number that is probably fine.
	facts := repository.LabelReadFacts{EverRead: true}
	if got, err := s.mgr.repo.LabelReadFacts(ctx, s.AccountID); err != nil {
		s.log.Warn("could not read how this number's labels were last obtained", "err", err)
	} else {
		facts = got
	}

	state, detail := labelIndicatorState(wedged, facts, time.Now())
	_ = s.mgr.repo.SetLabelSyncState(ctx, s.AccountID, state, detail)
	s.broadcastSyncState(ctx, state, detail)
}

// labelIndicatorState decides what the badge may claim after a pass that did
// not read the labels.
//
// Separated from the writing of it so the rule can be tested, because the rule
// is what was wrong: one branch settled both "your label set is a refresh
// behind" and "this number has never held a label" to the same cheerful word.
func labelIndicatorState(
	wedged *wedgeState, facts repository.LabelReadFacts, now time.Time,
) (state, detail string) {
	switch {
	// Wedged, but somebody has read the collection the lenient way since. The
	// labels are usable, so "failed" is wrong; nothing vouched for them and a
	// change here will not reach the phone, so "synced" is wrong too. Checked
	// before the plain wedge case, otherwise the next reconciliation pass would
	// overwrite partial with failed ten minutes after every bypass read.
	case wedged != nil && facts.UnverifiedAt != nil:
		return LabelSyncPartial, unverifiedDetail(*wedged, facts.UnverifiedCount, *facts.UnverifiedAt)

	// Recorded, but not yet shown to be more than weather. A mismatch that has
	// been there under half an hour falls through to the ordinary rules, which
	// for a number holding a label set means synced: it is, and the retry is
	// already scheduled.
	case wedged != nil && wedgeIsProven(facts.StaleSince, now):
		return LabelSyncFailed, wedgeDetail(*wedged)
	case !facts.EverRead:
		return LabelSyncFailed, "Label belum pernah berhasil dibaca dari nomor ini. " +
			"Buka WhatsApp di HP nomor ini, biarkan terbuka, lalu tekan Sinkron."
	default:
		// A set is on screen and a refresh is merely outstanding. Saying failed
		// here would cry wolf on every pass for an account that works.
		return LabelSyncSynced, ""
	}
}

// healRetryAfter is how long before a wedge that survived one lenient read is
// offered another.
//
// Long enough that a second attempt on an unchanged collection is not reading
// the same bytes minutes later. Short enough that nothing is ever stuck for a
// working day: the collection does change — WhatsApp rebuilds snapshots and
// patches accumulate — so an attempt that could not cross this morning may
// cross this afternoon. Twelve attempts a day catches that without grinding.
const healRetryAfter = 2 * time.Hour

// healProvenWedge reads a long-wedged label collection the lenient way.
//
// The condition is deliberately narrow, because this is the one path that
// accepts data WhatsApp will not vouch for:
//
//   - the labels collection is wedged at a patch version we know,
//   - the run of failed reads has outlasted wedgeConfirmAfter, so it is not
//     the ordinary weather that clears itself within minutes,
//   - and no lenient read has happened since this wedge began, so a collection
//     that stays wedged afterwards is not read this way over and over.
//
// The last condition is what keeps it to one attempt per wedge. If WhatsApp
// later rebuilds its snapshot and breaks at a new version, that is a new wedge
// with a later `since`, and it earns one attempt of its own.
func (s *Session) healProvenWedge(ctx context.Context, reason string) {
	w, ok := s.wedgedAt(appstate.WAPatchRegular)
	if !ok || w.patch == 0 {
		return
	}

	facts, err := s.mgr.repo.LabelReadFacts(ctx, s.AccountID)
	if err != nil {
		s.log.Warn("could not check whether this wedge is worth healing", "err", err)
		return
	}
	if !wedgeIsProven(facts.StaleSince, time.Now()) {
		return
	}
	// One attempt per wedge, but never a permanent stop.
	//
	// The first version of this rule was "once per wedge" alone, and it locked
	// CEREBRUM UTAMA out after an attempt that moved the version from 1226 to
	// 1226 — a no-op, recorded as if it had been a go. A rule meant to prevent a
	// loop had instead guaranteed a stall, which is the worse of the two.
	if facts.UnverifiedAt != nil &&
		!facts.UnverifiedAt.Before(w.since) &&
		time.Since(*facts.UnverifiedAt) < healRetryAfter {
		return
	}

	s.log.Warn("wedge has outlasted the confirmation window; reading the labels leniently",
		"reason", reason, "wedged_at", w.patch, "since", w.since)

	res, err := s.mgr.ReadLabelsUnverified(ctx, s.WorkspaceID, s.AccountID)
	if err != nil {
		s.log.Warn("lenient read of a proven wedge failed", "wedged_at", w.patch, "err", err)
		return
	}
	s.log.Warn("labels recovered from a proven wedge",
		"wedged_at", w.patch, "mutations", res.Mutations, "labels", res.Labels)
}
