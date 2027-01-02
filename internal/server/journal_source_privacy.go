package server

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A workspace journal channel cannot carry a private chat source projection.
// The existing source handler emits its data-free authorized chat hint; allowed
// readers still retrieve the journal row through its current audience fence.
// This read runs in the existing bridge drain, never on the commit observer.
func newJournalWSBridgeForSources(db *sql.DB, hub *ws.Hub, logger *slog.Logger) *journalWSBridge {
	return newJournalWSBridgeProjected(hub, logger, func(entry journal.Entry) (journal.Entry, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if approvalID, _ := entry.Refs["approval_id"].(string); approvalID != "" {
			supported, chat, err := chataudience.RunApprovalJournalSource(ctx, db, entry.WorkspaceID, approvalID)
			if err != nil {
				return entry, false
			}
			if supported {
				if chat != "" {
					goapi.BroadcastSourceEntityHint(ctx, hub, chat)
				}
				return entry, false
			}
		}
		return broadcastEntry(ctx, db, entry)
	})
}

func journalText(entry journal.Entry) chataudience.JournalText {
	return chataudience.JournalText{WorkspaceID: entry.WorkspaceID, EntryType: string(entry.Type), TraceID: entry.TraceID,
		MissionID: entry.MissionID, Summary: entry.Summary, Refs: entry.Refs, Payload: entry.Payload}
}

// broadcastEntry is the entry as everybody on the workspace channel may see it,
// and whether it goes there at all. What was said in a person's chat goes only
// to its readers, who get it from the journal API.
func broadcastEntry(ctx context.Context, db *sql.DB, entry journal.Entry) (journal.Entry, bool) {
	if (entry.Type == journal.EntryApprovalSourceRetired || entry.Type == journal.EntryEscalationSourceClassified) && entry.ActorType == journal.ActorSystem {
		return entry, false
	}
	if approvalID, _ := entry.Refs["approval_id"].(string); approvalID != "" {
		supported, _, err := chataudience.RunApprovalJournalSource(ctx, db, entry.WorkspaceID, approvalID)
		if err != nil || supported {
			return entry, false
		}
	}
	open, text, err := journalText(entry).IsOpen(ctx, db)
	if err != nil || !open {
		return entry, false
	}
	named, err := journalText(entry).NamesClosedChat(ctx, db)
	if err != nil {
		return entry, false
	}
	if !text || named {
		entry = journal.WithholdText(entry)
	}
	sourceID, _ := entry.Refs["escalation_id"].(string)
	if sourceID == "" {
		return entry, true
	}
	supported, err := chataudience.VerifiedTextJournalSource(ctx, db, entry.WorkspaceID, sourceID)
	return entry, err == nil && !supported
}
