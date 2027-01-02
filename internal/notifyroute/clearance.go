package notifyroute

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/notify"
)

// errChannelUnusable is a channel whose stored settings cannot be used. Asking
// again does not repair it, so the attempt counts.
var errChannelUnusable = errors.New("channel unavailable")

// clearance is the answer for one notification, one person and one channel: what
// may be sent, and where.
type clearance struct {
	item inbox.Item
	ch   notify.Channel
}

// clear is asked right before every hand-over to the sender, the first one and
// every retry, because all of it can change in between: the person may have left
// the workspace or the chat, turned the category off, or lost the role, and the
// channel may be disabled.
//
// ok is false when it must not be sent, now or later. An error means that the
// question could not be answered: it is not sent now and stays for later.
func (r *Router) clear(ctx context.Context, category string, item inbox.Item, uid, channelID string) (clearance, bool, error) {
	person, ok, err := r.currentRecipient(ctx, item.WorkspaceID, uid)
	if err != nil || !ok {
		return clearance{}, false, err
	}
	if (item.TargetUserID != "" && item.TargetUserID != uid) || (item.TargetUserID == "" && item.TargetRole != "" && item.TargetRole != person.role) {
		return clearance{}, false, nil
	}
	ch, ok, err := r.currentChannel(ctx, item.WorkspaceID, channelID)
	if err != nil || !ok {
		return clearance{}, false, err
	}
	private := sourceKindOf(item) == privateWorkFailureSource
	if (ch.Scope == notify.ScopeUser || private) && (ch.Scope != notify.ScopeUser || ch.OwnerUserID != uid) {
		return clearance{}, false, nil
	}
	cells, err := r.prefs.Get(ctx, item.WorkspaceID, uid)
	if err != nil {
		return clearance{}, false, err
	}
	prefs := indexCells(cells)
	if !ch.AllowsCategory(category) || prefs.state(category, ch.ID) != "immediate" || prefs.muted(ch.ID) ||
		notify.PriorityRank(item.Priority) < notify.PriorityRank(ch.MinPriority) {
		return clearance{}, false, nil
	}
	item, ok, err = r.clearSource(ctx, item, uid, person.trusted)
	return clearance{item: item, ch: ch}, ok, err
}

type recipient struct {
	role string
	// trusted is a member who is a guest nowhere, as the journal asks of its
	// readers.
	trusted bool
}

// currentRecipient is a member of the workspace with an active account.
func (r *Router) currentRecipient(ctx context.Context, workspace, uid string) (recipient, bool, error) {
	var p recipient
	err := r.db.QueryRowContext(ctx, `SELECT wm.role,wm.access_mode='trusted' AND NOT EXISTS(
 SELECT 1 FROM workspace_members other WHERE other.user_id=wm.user_id AND other.access_mode='restricted')
 FROM workspace_members wm
 JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
 JOIN workspaces w ON w.id=wm.workspace_id AND w.deleted_at IS NULL
 WHERE wm.workspace_id=? AND wm.user_id=?`, workspace, uid).Scan(&p.role, &p.trusted)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, fmt.Errorf("check recipient: %w", err)
	}
	return p, true, nil
}

// currentChannel is a channel that exists and is enabled.
func (r *Router) currentChannel(ctx context.Context, workspace, id string) (notify.Channel, bool, error) {
	ch, err := r.channels.GetForDispatch(ctx, workspace, id)
	if errors.Is(err, notify.ErrNotFound) {
		return ch, false, nil
	}
	if errors.Is(err, notify.ErrUnusable) {
		return ch, false, fmt.Errorf("%w: %w", errChannelUnusable, err)
	}
	if err != nil {
		return ch, false, fmt.Errorf("check channel: %w", err)
	}
	return ch, ch.Enabled, nil
}

// clearSource asks what the notification is about whether this person may read
// it, and takes out the text that is not theirs.
func (r *Router) clearSource(ctx context.Context, item inbox.Item, uid string, trusted bool) (inbox.Item, bool, error) {
	switch {
	case sourceKindOf(item) == privateWorkFailureSource:
		ok, err := r.canDeliverRunFailure(ctx, item.WorkspaceID, item.SourceID, uid)
		return item, ok, err
	case strings.HasPrefix(item.Kind, journalKindPrefix):
		if !trusted {
			return item, false, nil
		}
		release := chataudience.NewJournalRelease(r.db)
		defer release.Close()
		readable, err := release.Read(ctx, item.WorkspaceID, uid, chataudience.SurfaceNotification, []string{item.SourceID})
		if err != nil {
			return item, false, err
		}
		withText, ok := readable[item.SourceID]
		if ok && !withText {
			item = withholdJournalText(item)
		}
		return item, ok, nil
	}
	may, err := r.clearText(ctx, item, uid, trusted)
	if may == sendPrompt {
		item = promptOnly(item)
	}
	return item, may != sendNothing, err
}

// withholdJournalText is journal.WithholdText for an entry that journalItem has
// already turned into a notification.
func withholdJournalText(item inbox.Item) inbox.Item {
	e := journal.WithholdText(journal.Entry{Type: journal.EntryType(strings.TrimPrefix(item.Kind, journalKindPrefix)), Summary: item.Title, Payload: item.Payload})
	item.Title, item.Payload = e.Summary, e.Payload
	facts := maps.Clone(e.Payload)
	delete(facts, "entry_type")
	item.BodyMD = journalBody(facts)
	return item
}

// sourceKindOf is what the outbox records an item under.
func sourceKindOf(item inbox.Item) string {
	if item.Payload["subkind"] == privateWorkFailureSource {
		return privateWorkFailureSource
	}
	return item.Kind
}

// compose writes the message for an item, the same for the first attempt and
// for a retry.
func (r *Router) compose(ctx context.Context, category string, item inbox.Item, channelID string) notify.CategoryMessage {
	if item.Payload[withheldKey] == true {
		return r.applyTemplate(ctx, promptMessage(category, item), channelID)
	}
	links, vars := notificationFacts(item.Kind, item.Payload)
	return r.applyTemplate(ctx, notify.CategoryMessage{
		WorkspaceID: item.WorkspaceID,
		Category:    category,
		Title:       item.Title,
		Body:        item.BodyMD,
		Priority:    item.Priority,
		SourceKind:  item.Kind,
		SourceID:    item.SourceID,
		Links:       links,
		Vars:        vars,
	}, channelID)
}
