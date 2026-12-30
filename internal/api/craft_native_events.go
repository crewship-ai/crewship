package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
)

// craftNativeEventInterval is the server's authority recheck cadence on an open
// metadata stream: on a healthy connection read loss reaches the client within
// one interval plus delivery.
const craftNativeEventInterval = 5 * time.Second

// retirementFinding says why a stream ends and whether the browser may erase its
// draft. Erasing needs proof that this still signed-in person lost read of the
// Page, and the proof is the one draft-key gives, localDraftRead, so the two cannot
// disagree. Losing Edit alone is no such proof, even down to Comment: it takes
// latest away, and Read and Comment keep the same shared version. Neither is a
// refusal by native admission or application eligibility. An ended, revoked or
// missing credential says nothing about the Page either, and the browser keeps
// its draft through it (docs/specs/pages.md, Private browser draft recovery). A
// moved user revision alone is no proof, it also moves for other workspaces, so
// the Page is judged on the current revision.
func (m *craftNativeHTTP) retirementFinding(ctx context.Context, entry *craftNativeSession) (draft, reason string) {
	draft, reason = "retain", "authority_changed"
	tx, err := m.pages.db.BeginTx(ctx, nil)
	if err != nil {
		return draft, reason
	}
	defer tx.Rollback()
	source := entry.source
	current, err := loadOriginalCredential(ctx, tx, source.UserID, source.Kind, source.ID)
	if err != nil || current.reference.Binding != source.Binding {
		return draft, reason
	}
	if expiry, _ := source.Expiry(); !expiry.IsZero() && !time.Now().Before(expiry) {
		return draft, reason
	}
	source.UserAuthorityRevision = current.reference.UserAuthorityRevision
	if _, err = validateOriginalHumanCredential(ctx, tx, source, "pages:read"); err != nil {
		return draft, reason
	}
	read := context.WithValue(context.WithValue(ctx, pageAuthReaderKey{}, tx), ctxUser, &AuthUser{ID: source.UserID})
	err = m.pages.localDraftRead(read, artifacts.VersionKey{WorkspaceID: entry.scope.WorkspaceID, PageID: entry.scope.ArtifactID}, tx)
	if errors.Is(err, errLocalDraftReadDenied) {
		return "purge", reason
	}
	if err == nil {
		// Read still holds but Page write is explicitly denied (#4348). The
		// reason only lets the client explain itself and ask for a FRESH read
		// admission; this admission and its lease generation stay retired.
		if _, denied := m.pageAuthority(ctx, tx, source, entry.scope, true); errors.Is(denied, errCraftNativeAccess) {
			reason = "write_revoked"
		}
	}
	return draft, reason
}

// events is an authenticated server heartbeat. It never depends on browser
// visibility, never acquires custody, and renews only this exact live holder.
func (m *craftNativeHTTP) events(w http.ResponseWriter, r *http.Request) {
	m.eventsOnTick(w, r, nil)
}

// eventsOnTick shares the complete stream boundary with deterministic tests.
// Only events is routed; a nil clock uses the production heartbeat cadence.
func (m *craftNativeHTTP) eventsOnTick(w http.ResponseWriter, r *http.Request, ticks <-chan time.Time) {
	entry, err := m.bound(r)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), craftNativeStreamKey{}, entry.id))
	ctx, closeStream, ok := m.openStream(r.Context(), entry.id)
	if !ok {
		replyError(w, 409, "native connection already live")
		return
	}
	defer closeStream()
	r = r.WithContext(ctx)
	controller := http.NewResponseController(w)
	if err = controller.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		replyError(w, 503, "bounded native stream unavailable")
		return
	}
	defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(event string, value any) bool {
		raw, e := json.Marshal(value)
		if e != nil {
			return false
		}
		if controller.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil {
			return false
		}
		if _, e = w.Write(append([]byte("event: "+event+"\ndata: "), append(raw, []byte("\n\n")...)...)); e != nil {
			return false
		}
		return controller.Flush() == nil
	}
	retire := func() {
		draft, reason := m.retirementFinding(r.Context(), entry)
		send("session_retired", map[string]any{"delivery": "stopped", "reason": reason, "draft": draft})
	}
	// Repeat Edit immediately before each editor-only frame. A pass
	// may send several, with ledger reads and a slow client in between.
	editorFrame := func(event string, value any) bool {
		if _, e := m.boundForDelivery(r, true, nil); e != nil {
			retire()
			return false
		}
		return send(event, value)
	}
	if ticks == nil {
		ticker := time.NewTicker(craftNativeEventInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	agentVersions := m.agentVersionCursor(r.Context(), entry.scope, craftNativePrincipal(entry))
	var shown int64
	// Recheck the version after any preceding frame. The shared pin can move
	// independently of the session's permission generation.
	refreshReader := func() bool {
		var version int64
		if _, err := m.boundForDelivery(r, false, &version); err != nil {
			retire()
			return false
		}
		if version > 0 && version != shown && !send("document_version", map[string]string{"version": strconv.FormatInt(version, 10)}) {
			return false
		}
		shown = version
		return true
	}
	if entry.chatID != "" {
		if entry.realtimeWrite {
			m.streamSheetPresence(r, entry, ticks, editorFrame, retire, agentVersions)
			return
		}
		// The empty snapshot establishes the workbook connection. A preview
		// follows the visible head, independent of who last changed the file.
		if _, err := m.bound(r); err != nil {
			retire()
			return
		}
		if !send("sheet_agent_presence_snapshot", craftSheetPresenceSnapshot{Operations: []craftSheetPresenceEvent{}}) {
			return
		}
		for {
			agentVersions.arm()
			if !refreshReader() {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-ticks:
			case <-agentVersions.wake():
			}
		}
	}
	for {
		agentVersions.arm()
		// Repeat original-source, scope and current Page read authority immediately
		// before each metadata delivery. No document bytes flow through this stream.
		freshEntry, e := m.bound(r)
		if e != nil {
			retire()
			return
		}
		entry = freshEntry
		lease, e := m.leases.Read(r.Context(), entry.scope, craftNativePrincipal(entry))
		if e != nil {
			retire()
			return
		}
		readonly := false
		// A closed application stops renewing: the lease lapses and the
		// editor keeps its draft, as when the lease is lost for any reason.
		if lease.Holder == craftNativePrincipal(entry) && !m.apps.allows(r.Context(), entry.application, craftapps.OpContinue) {
			readonly = true
		} else if lease.Holder == craftNativePrincipal(entry) {
			renewed, e := m.leases.Renew(r.Context(), lease)
			if e != nil {
				readonly = true
			} else {
				lease = renewed
			}
		}
		view := m.leaseView(r, entry, lease)
		if readonly {
			view.CanWrite = false
			view.Draft = "retain"
		}
		var version int64
		var reader *int64
		if !view.CanEdit {
			reader = &version
		}
		freshEntry, e = m.boundForDelivery(r, view.CanEdit, reader)
		if e != nil {
			retire()
			return
		}
		entry = freshEntry
		if !send("lease", view) {
			return
		}
		if reader == nil {
			if !agentVersions.announce(r.Context(), editorFrame) {
				return
			}
		} else if version != shown && !refreshReader() {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticks:
		case <-agentVersions.wake():
		}
	}
}

// streamSheetPresence runs only for admissions with verified private read of
// the page and its chat. It uses the heartbeat to repeat both reader and run
// authorization and to refresh the expiry displayed in a connected editor.
// send repeats the editor's authority before every frame.
func (m *craftNativeHTTP) streamSheetPresence(r *http.Request, entry *craftNativeSession, ticks <-chan time.Time, send func(string, any) bool, retire func(), agentVersions *craftAgentVersionCursor) {
	scope := craftSheetPresenceScope{page: entry.scope, chat: entry.chatID}
	var previous map[string]craftSheetPresenceEvent
	var announced int64
	for {
		agentVersions.arm()
		pending, wake := m.sheetPresence.observe(scope)
		operations := make([]craftSheetPresenceEvent, 0, len(pending))
		current := make(map[string]craftSheetPresenceEvent, len(pending))
		for _, op := range pending {
			if m.agents.toolAuthority(op.ctx, op.entry) == nil {
				event := op.event
				operations = append(operations, event)
				current[event.OpID] = event
			}
		}
		if _, err := m.boundForDelivery(r, true, nil); err != nil {
			retire()
			return
		}
		if previous != nil {
			for _, event := range operations {
				if _, known := previous[event.OpID]; known {
					event.Phase = "updated"
				}
				if !send("sheet_agent_presence", event) {
					return
				}
			}
			for id, event := range previous {
				if _, active := current[id]; active {
					continue
				}
				event.Phase, event.Ranges, event.TTL, event.Truncated = "ended", []craftSheetRange{}, 0, false
				if !send("sheet_agent_presence", event) {
					return
				}
			}
		}
		// Version operations are written in the same transaction as the workbook.
		// Read the durable history on wake, heartbeat, and initial connection
		// so a missing tool result or reconnect cannot hide a committed change.
		var committed int64
		err := m.pages.db.QueryRowContext(r.Context(), `SELECT COALESCE(MAX(version),0) FROM craft_version_ops
			WHERE workspace_id=? AND page_id=? AND chat_id=? AND actor_kind='agent'`,
			scope.page.WorkspaceID, scope.page.ArtifactID, scope.chat).Scan(&committed)
		if previous == nil || (err == nil && committed > announced) {
			snapshot := craftSheetPresenceSnapshot{Operations: operations}
			if err == nil && committed > 0 {
				snapshot.CommittedVersion = strconv.FormatInt(committed, 10)
			}
			started := time.Now()
			sent := send("sheet_agent_presence_snapshot", snapshot)
			if sent && previous != nil && committed > announced {
				slog.InfoContext(r.Context(), "sheet write phase", "phase", "sse_flush", "count", 1, "ms", float64(time.Since(started))/float64(time.Millisecond))
			}
			if !sent {
				return
			}
			announced = committed
		}
		previous = current
		if !agentVersions.announce(r.Context(), send) {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticks:
		case <-wake:
		case <-agentVersions.wake():
		}
	}
}
