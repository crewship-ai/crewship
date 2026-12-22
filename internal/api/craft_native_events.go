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
	m.mu.Lock()
	if m.live[entry.id] {
		m.mu.Unlock()
		replyError(w, 409, "native connection already live")
		return
	}
	m.live[entry.id] = true
	if m.streamed == nil {
		m.streamed = make(map[string]bool)
	}
	m.streamed[entry.id] = true
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.live, entry.id); m.mu.Unlock() }()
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
	// live repeats the stream's authority immediately before one frame. A pass
	// may send several, with ledger reads and a slow client in between.
	live := func(event string, value any) bool {
		if _, e := m.bound(r); e != nil {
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
	if entry.chatID != "" {
		m.streamSheetPresence(r, entry, ticks, live, retire, agentVersions)
		return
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
		freshEntry, e = m.bound(r)
		if e != nil {
			retire()
			return
		}
		entry = freshEntry
		if !send("lease", view) {
			return
		}
		if !agentVersions.announce(r.Context(), live) {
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
// send repeats the reader's authority before every frame.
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
		fresh, err := m.bound(r)
		if err != nil {
			retire()
			return
		}
		if fresh.realtimeWrite && !m.realtimeLeaseView(r, fresh).CanWrite {
			if !send("session_retired", map[string]any{"delivery": "stopped", "reason": "write_revoked", "draft": "retain"}) {
				return
			}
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
		err = m.pages.db.QueryRowContext(r.Context(), `SELECT COALESCE(MAX(version),0) FROM craft_version_ops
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
