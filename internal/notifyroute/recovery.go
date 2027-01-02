package notifyroute

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Recovery tuning. A delivery is retried at most recoveryMaxAttempts times
// (InsertPending starts at attempts=0; each MarkSent/MarkFailed bumps it),
// a check that could not be made is not one of them and waits longer each time,
// and only once it has sat untouched for recoveryGraceSecs so a still-in-
// flight first attempt is never double-fired.
const (
	recoveryMaxAttempts = 5
	recoveryGraceSecs   = 60
	recoverySweepLimit  = 200
	recoveryInterval    = 2 * time.Minute
	recoveryMaxWait     = 6 * time.Hour
)

// RecoverStuckDeliveries makes the delivery outbox actually survive a
// restart (the durability the v161 outbox was built for but never wired):
// it re-attempts rows left 'pending' by a crash between InsertPending and
// the terminal mark, plus 'failed' rows from a transient dispatch error.
//
// The message body/priority/deep-link are NOT stored on the delivery row,
// so each retry re-derives them from the still-durable inbox_items source
// (same (kind, source_id) the row was minted from) and cleared again for its
// recipient. A row whose source or
// channel is gone is marked failed so its attempt count climbs and it ages
// out of the sweep rather than being retried forever.
//
// Returns (attempted, sent). Best-effort: per-row errors are logged and
// skipped, never propagated.
func (r *Router) RecoverStuckDeliveries(ctx context.Context) (attempted, sent int) {
	if r == nil || r.db == nil {
		return 0, 0
	}
	stuck, err := r.deliveries.ListRecoverable(ctx, recoveryMaxAttempts, recoveryGraceSecs, recoverySweepLimit)
	if err != nil {
		r.logger.Warn("notifyroute: recovery: list stuck deliveries", "error", err)
		return 0, 0
	}
	for _, d := range stuck {
		// Each re-delivery (and the status it records) is one writer in the
		// backup's quiet window barrier. Once a window starts closing the
		// rest of the sweep waits for the next pass.
		wr, ok := quiesce.Enter(ctx)
		if !ok {
			break
		}
		attempted++
		if r.recoverOne(ctx, d) {
			sent++
		}
		wr.Leave()
	}
	if attempted > 0 {
		r.logger.Info("notifyroute: recovery sweep", "attempted", attempted, "sent", sent)
	}
	return attempted, sent
}

// recoverOne re-attempts a single stuck delivery. Returns true iff it was
// delivered this pass.
func (r *Router) recoverOne(ctx context.Context, d Delivery) bool {
	if derive, ok := sourceDeriverFor(d.SourceKind); ok {
		return r.recoverDerived(ctx, d, derive)
	}
	workFailure := d.SourceKind == privateWorkFailureSource
	item, err := r.loadSource(ctx, d)
	if errors.Is(err, errSourceUnreadable) {
		return r.stillWanted(ctx, d, false, nil)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Source inbox item is gone — nothing left to render. Bump the
			// attempt count so the row ages out instead of looping forever.
			// Named per producer: telling someone an inbox item is gone
			// when the delivery never had one makes the loss
			// unattributable.
			source := "inbox item"
			if strings.HasPrefix(d.SourceKind, journalKindPrefix) {
				source = "journal entry"
			}
			_ = r.deliveries.MarkFailed(ctx, d.ID, "recovery: source "+source+" no longer exists")
		} else {
			r.stillWanted(ctx, d, false, err)
		}
		return false
	}
	cleared, ok, err := r.clear(ctx, d.Category, item, d.UserID, d.ChannelID)
	if !r.stillWanted(ctx, d, ok, err) {
		return false
	}

	msg := r.compose(ctx, d.Category, cleared.item, cleared.ch.ID)
	if err := r.dispatcher.DeliverCategoryMessage(ctx, cleared.ch, msg); err != nil {
		reason := err.Error()
		if workFailure {
			reason = "personal notification delivery failed"
		}
		if merr := r.deliveries.MarkFailed(ctx, d.ID, reason); merr != nil {
			r.logger.Warn("notifyroute: recovery: mark failed", "error", merr, "delivery_id", d.ID)
		}
		return false
	}
	if err := r.deliveries.MarkSent(ctx, d.ID); err != nil {
		r.logger.Warn("notifyroute: recovery: mark sent", "error", err, "delivery_id", d.ID)
	}
	return true
}

// stillWanted settles a retry that is not cleared. A refusal closes it for good;
// a question that could not be answered is asked again, later each time.
func (r *Router) stillWanted(ctx context.Context, d Delivery, ok bool, err error) bool {
	switch {
	case errors.Is(err, errChannelUnusable):
		_ = r.deliveries.MarkFailed(ctx, d.ID, "recovery: "+err.Error())
	case err != nil:
		r.logger.Warn("notifyroute: recovery: check recipient, source and channel", "error", err, "delivery_id", d.ID, "source_kind", d.SourceKind)
		if err := r.deliveries.postpone(ctx, d, time.Now()); err != nil {
			r.logger.Warn("notifyroute: recovery: postpone delivery", "error", err, "delivery_id", d.ID)
		}
	case !ok:
		if err := r.deliveries.markSourceUnavailable(ctx, d.ID); err != nil {
			r.logger.Warn("notifyroute: recovery: close refused delivery", "error", err, "delivery_id", d.ID)
		}
	}
	return ok && err == nil
}

// recoverDerived is recoverOne for a producer that registered its own
// SourceDeriver: the message comes from the producer's durable record, the
// channel and the delivery log are handled exactly as for every other row.
func (r *Router) recoverDerived(ctx context.Context, d Delivery, derive SourceDeriver) bool {
	msg, err := derive(ctx, r.db, d)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = r.deliveries.MarkFailed(ctx, d.ID, "recovery: "+err.Error())
		} else {
			r.stillWanted(ctx, d, false, err)
		}
		return false
	}
	ch, ok, err := r.currentChannel(ctx, d.WorkspaceID, d.ChannelID)
	if ok && err == nil && d.UserID != "" {
		_, ok, err = r.currentRecipient(ctx, d.WorkspaceID, d.UserID)
	}
	if !r.stillWanted(ctx, d, ok, err) {
		return false
	}
	if msg.Title == "" {
		msg.Title = d.Title
	}
	if msg.WorkspaceID == "" {
		msg.WorkspaceID = d.WorkspaceID
	}
	if msg.Category == "" {
		msg.Category = d.Category
	}
	if msg.SourceKind == "" {
		msg.SourceKind, msg.SourceID = d.SourceKind, d.SourceID
	}
	if err := r.dispatcher.DeliverCategoryMessage(ctx, ch, msg); err != nil {
		if merr := r.deliveries.MarkFailed(ctx, d.ID, err.Error()); merr != nil {
			r.logger.Warn("notifyroute: recovery: mark failed", "error", merr, "delivery_id", d.ID)
		}
		return false
	}
	if err := r.deliveries.MarkSent(ctx, d.ID); err != nil {
		r.logger.Warn("notifyroute: recovery: mark sent", "error", err, "delivery_id", d.ID)
	}
	return true
}

// errSourceUnreadable is a source that no longer says whose text it holds.
var errSourceUnreadable = errors.New("source cannot be read")

// loadSource rebuilds the item of a delivery from its durable source, as its
// producer made it. Returns sql.ErrNoRows if the source is gone.
func (r *Router) loadSource(ctx context.Context, d Delivery) (inbox.Item, error) {
	// The journal bridge is a producer with NO inbox row — journalItem says
	// so in its own comment — so re-deriving it from inbox_items could only
	// ever return sql.ErrNoRows. Every observational category was therefore
	// non-durable: one transient receiver failure lost the notification for
	// good, while approvals and escalations retried, and the delivery log
	// recorded a reason ("source inbox item no longer exists") that was not
	// true of those rows. The journal is durable by construction; reading it
	// is just reading the source the bridge actually used.
	if strings.HasPrefix(d.SourceKind, journalKindPrefix) {
		return r.loadJournalSource(ctx, d)
	}

	kind := d.SourceKind
	if kind == privateWorkFailureSource {
		kind = inbox.KindFailedRun
	}
	item := inbox.Item{WorkspaceID: d.WorkspaceID, Kind: kind, SourceID: d.SourceID}
	var payloadJSON string
	// Workspace-scoped like every inbox lookup since the dedupe key was
	// scoped (#2274): an unscoped (kind, source_id) row pick could read
	// another workspace's item.
	err := r.db.QueryRowContext(ctx,
		`SELECT title, COALESCE(body_md,''), priority, COALESCE(payload_json,'{}'), COALESCE(target_user_id,''), COALESCE(target_role,'')
		 FROM inbox_items WHERE workspace_id = ? AND kind = ? AND source_id = ?`,
		d.WorkspaceID, kind, d.SourceID).Scan(&item.Title, &item.BodyMD, &item.Priority, &payloadJSON, &item.TargetUserID, &item.TargetRole)
	if err != nil {
		return item, err
	}
	if kind == inbox.KindFailedRun {
		item.BodyMD = setupfail.RunText(item.BodyMD)
	}
	if err := json.Unmarshal([]byte(payloadJSON), &item.Payload); err != nil {
		r.logger.Warn("notifyroute: recovery: source payload not JSON",
			"error", err, "kind", kind, "source_id", d.SourceID)
		// Only the payload says whether a message comes from a chat. The other
		// kinds lose the proof for their text and leave as a prompt.
		if kind == inbox.KindMessage {
			return item, errSourceUnreadable
		}
		item.Payload = nil
	}
	if d.SourceKind == privateWorkFailureSource && sourceKindOf(item) != privateWorkFailureSource {
		// The row was recorded as private. It stays so whatever the source says.
		item.Payload = map[string]any{"subkind": privateWorkFailureSource}
	}
	return item, nil
}

// loadJournalSource rebuilds a journal-sourced notification from its entry with
// journalItem, which built it in the first place.
//
// sql.ErrNoRows here means the entry has been archived or pruned, which the
// caller ages out exactly as it does for a vanished inbox item; the message it
// records names the journal, because naming an inbox item this delivery never
// had made the loss unattributable.
func (r *Router) loadJournalSource(ctx context.Context, d Delivery) (inbox.Item, error) {
	e := journal.Entry{ID: d.SourceID, WorkspaceID: d.WorkspaceID}
	var payloadJSON string
	err := r.db.QueryRowContext(ctx,
		`SELECT entry_type, severity, summary, COALESCE(payload,'{}'), COALESCE(crew_id,''), COALESCE(agent_id,''), COALESCE(mission_id,'')
		 FROM journal_entries WHERE workspace_id = ? AND id = ?`,
		d.WorkspaceID, d.SourceID).Scan(&e.Type, &e.Severity, &e.Summary, &payloadJSON, &e.CrewID, &e.AgentID, &e.MissionID)
	if err != nil {
		// %w, not a bare return: recoverOne distinguishes sql.ErrNoRows (the
		// entry is gone — age the row out) from a transient read failure
		// (leave it for the next sweep), and wrapping keeps that check
		// working while naming what was being read.
		return inbox.Item{}, fmt.Errorf("read journal entry %q: %w", d.SourceID, err)
	}
	if err := json.Unmarshal([]byte(payloadJSON), &e.Payload); err != nil {
		r.logger.Warn("notifyroute: recovery: journal payload not JSON",
			"error", err, "entry_id", d.SourceID)
		e.Payload = nil
	}
	return journalItem(journal.ReadableEntry(e), d.Category), nil
}

// RunRecoveryLoop drives RecoverStuckDeliveries on a ticker until ctx is
// cancelled. Wire once at boot (cmd_start.go). One immediate sweep on start
// catches deliveries orphaned by the previous process's crash.
//
// isLeader gates each sweep the same way the cron loops are gated (#1376):
// in a multi-replica deploy only the leader re-delivers, so two replicas
// can't both pick up and double-send the same stuck row (there is no
// per-row claim/lock). A nil predicate means "always sweep" — correct for a
// single replica or when leader election is disabled. Leadership is
// re-checked every tick, so a fail-over promotes the new leader's loop
// without a restart.
func (r *Router) RunRecoveryLoop(ctx context.Context, isLeader func() bool) {
	if r == nil {
		return
	}
	r.recoverySweep(ctx, isLeader)
	t := time.NewTicker(recoveryInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.recoverySweep(ctx, isLeader)
		}
	}
}

// recoverySweep is the single leader-gated sweep step, extracted out of
// RunRecoveryLoop's ticker loop so it can be exercised directly by a test —
// a nil/false isLeader must skip the sweep entirely, a true one must run it
// — without waiting on the 2-minute ticker or a background goroutine.
func (r *Router) recoverySweep(ctx context.Context, isLeader func() bool) {
	if isLeader != nil && !isLeader() {
		return
	}
	r.RecoverStuckDeliveries(ctx)
}
