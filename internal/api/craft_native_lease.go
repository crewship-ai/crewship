package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
)

type craftNativeAvailabilityResponse struct {
	Enabled        bool `json:"enabled"`
	CanEdit        bool `json:"can_edit"`
	PreviewEnabled bool `json:"preview_enabled"`
	AgentsEnabled  bool `json:"agents_enabled"`
	// AgentsRefusal is set when agents are on and the caller could hand a
	// document over, but not this one: "chat_only" for a Sheet, whose agent
	// tools belong to a chat run. agents_enabled is then false.
	AgentsRefusal string `json:"agents_refusal,omitempty"`
	// Applications is each application's mode set by the instance
	// administrator: "open", "draining" (finish and save only) or "closed"
	// (read only). Absent when Craft documents are unavailable.
	Applications map[string]craftapps.Mode `json:"applications,omitempty"`
	// Application is this document's application ("wordcraft" or
	// "gridcraft"), present when the caller may open it.
	Application string `json:"application,omitempty"`
	// EditRefusal is set when the caller has Edit but the administrator's
	// setting for Application refuses starting to edit ("app_draining" or
	// "app_disabled", the reason lease/acquire answers with). can_edit is
	// then false.
	EditRefusal craftapps.Reason `json:"edit_refusal,omitempty"`
	// ServerUnsupported says that Word and Sheet cannot run on this server's
	// operating system at all, so asking again later does not help.
	ServerUnsupported bool `json:"server_unsupported,omitempty"`
	// ServerFailed says that Word and Sheet could not start on this server,
	// though they run on its operating system. Only an administrator is told why.
	ServerFailed bool `json:"server_failed,omitempty"`
	// EditorState is set while this server cannot open the document's editor:
	// "preparing" (it is being installed), "failed" (an administrator has to
	// finish the installation) or "off" (turned off). Ask again to learn that
	// it is ready; the reason itself is only in Admin.
	EditorState string `json:"editor_state,omitempty"`
	EditorCode  string `json:"editor_code,omitempty"`
}
type craftNativeRenewalResponse struct {
	Renewed bool `json:"renewed"`
}
type craftNativeHolderResponse struct {
	ActorID     string `json:"actor_id"`
	DisplayName string `json:"display_name"`
	Kind        string `json:"kind"`
	AgentID     string `json:"agent_id,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	// Live is set only when the holder is the caller in another editor
	// session: true while its event stream is open or still opening, false
	// when that stream closed or the session ended. A closed stream is not
	// proof the session ended; its lease lapses at expires_at unless it
	// reconnects, and lease/acquire takes it then.
	Live *bool `json:"live,omitempty"`
	// Ended is set, to the same caller only, when that session ended by its own
	// signal: nothing of it is left to wait for. It grants nothing; acquire
	// decides again.
	Ended bool `json:"ended,omitempty"`
}
type craftNativeRequestResponse struct {
	RequestID   string `json:"request_id"`
	ActorID     string `json:"actor_id"`
	DisplayName string `json:"display_name"`
	Kind        string `json:"kind"`
}
type craftNativeLeaseResponse struct {
	RealtimeSheet        bool                         `json:"realtime_sheet,omitempty"`
	CanStopAgent         bool                         `json:"can_stop_agent"`
	Draft                string                       `json:"draft,omitempty"`
	Holder               *craftNativeHolderResponse   `json:"holder"`
	Mine                 bool                         `json:"mine"`
	Generation           *string                      `json:"generation"`
	ExpiresAt            *string                      `json:"expires_at"`
	CanEdit              bool                         `json:"can_edit"`
	CanWrite             bool                         `json:"can_write"`
	CanShare             bool                         `json:"can_share"`
	AcquiredAt           *string                      `json:"acquired_at"`
	HandoffRequestedKind *string                      `json:"handoff_requested_kind"`
	HandoffRequestedBy   []craftNativeRequestResponse `json:"handoff_requested_by"`
}

type craftNativeLeaseBody struct {
	Generation string `json:"generation"`
	RequestID  string `json:"request_id"`
	// Purpose "restore" acquires the lease of a Sheet that cannot be edited
	// because it could not be calculated. Only a restore or an import goes through.
	Purpose string `json:"purpose"`
	// AgentAnswer, on renew only, is why this editor keeps the lease an agent
	// waits for (craftLeaseAnswer*). It goes to the log and changes nothing.
	AgentAnswer string `json:"agent_answer"`
}

const craftNativeAgentsChatOnly = "chat_only"

func craftNativeGeneration(raw string) (int64, error) {
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 || strconv.FormatInt(v, 10) != raw {
		return 0, errCraftNativeAccess
	}
	return v, nil
}
func (m *craftNativeHTTP) availability(w http.ResponseWriter, r *http.Request) {
	enabled := false
	canEdit := false
	previewEnabled := false
	agentsEnabled := false
	agentsRefusal := ""
	application := ""
	var refusal craftapps.Reason
	editorState, editorCode := "", ""
	apps := m.apps
	if m.enabled && m.pages != nil {
		source, err := craftNativeHuman(r.Context())
		if err == nil {
			// It only reads. ReadOnly keeps it from taking the write lock.
			tx, e := m.pages.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
			if e == nil {
				defer tx.Rollback()
				apps = m.apps.in(tx)
				ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
				ws := WorkspaceIDFromContext(ctx)
				rec, e := m.pages.loadPageForRead(ctx, ws, r.PathValue("slug"))
				if e == nil {
					proof, e := m.pageAuthority(ctx, tx, source, mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}, false)
					enabled = e == nil
					if enabled {
						application = proof.application
					}
					shared, previewErr := m.pageAuthorityForView(ctx, tx, source, mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}, false, true)
					previewEnabled = previewErr == nil
					if !enabled {
						proof = shared
					}
					if m.editorState != nil && (enabled || previewEnabled) {
						editorState = m.editorState(ctx, apps, proof.application, proof.pin)
					}
					_, writeErr := m.pageAuthority(ctx, tx, source, mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}, true)
					canEdit = writeErr == nil && m.checkChatSheetWrite(ctx, tx, mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: rec.ID}, application) == nil
					// Never offer editing that lease/acquire would refuse (#5381).
					if canEdit && application != "" && !apps.allows(r.Context(), application, craftLeaseOperation("acquire")) {
						canEdit = false
						refusal = apps.reason(r.Context(), application)
					}
					if enabled && proof.privateRead && canEdit && editorState == "" && m.editorCode != nil && (application == craftapps.Sheet || application == craftapps.Word) {
						editorCode = m.editorCode(application, proof.pin)
					}
					agentsEnabled = enabled && canEdit && m.agents != nil && m.agents.runtimeReady()
					if agentsEnabled && m.agents.documents != nil {
						if profile, ok := m.agents.documents.application(application); ok && profile.Store.Format == mooring.NativeFormatWorkbook {
							agentsEnabled, agentsRefusal = false, craftNativeAgentsChatOnly
						}
					}
				}
			}
		}
	}
	var modes map[string]craftapps.Mode
	if m.enabled {
		modes = make(map[string]craftapps.Mode, len(craftapps.Applications))
		for _, app := range craftapps.Applications {
			modes[app] = apps.mode(r.Context(), app)
		}
		if apps.mode(r.Context(), craftapps.Agents) != craftapps.ModeOpen {
			agentsEnabled, agentsRefusal = false, ""
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, craftNativeAvailabilityResponse{Enabled: enabled, CanEdit: canEdit, PreviewEnabled: previewEnabled, AgentsEnabled: agentsEnabled, AgentsRefusal: agentsRefusal, Applications: modes, Application: application, EditRefusal: refusal, ServerUnsupported: m.unsupported, ServerFailed: m.clockFailed, EditorState: editorState, EditorCode: editorCode})
}

// CraftLeaseChanged is the sentence of the 409 for a lease somebody else holds
// or that has moved on. It is exported for the CLI, which tells it from other
// conflicts.
const CraftLeaseChanged = "native editor lease changed"

func craftNativeHTTPError(w http.ResponseWriter, err error) {
	if artifactStorageRefusal(w, err) {
		return
	}
	var notCalculated *sheetNotCalculated
	if errors.As(err, &notCalculated) {
		replySheetNotCalculated(w, notCalculated)
		return
	}
	var refusal craftNativeChatRefusal
	if errors.As(err, &refusal) && (refusal.reason == CraftSheetReasonEditsOff || refusal.reason == CraftSheetReasonQuestion) {
		replyChatSheetRefusal(w, 403, refusal.reason)
		return
	}
	if errors.Is(err, mooring.ErrEditLeaseBusy) || errors.Is(err, mooring.ErrEditLeaseStale) {
		replyError(w, 409, CraftLeaseChanged)
		return
	}
	replyError(w, 403, "native Craft access denied")
}
func (m *craftNativeHTTP) leaseView(r *http.Request, entry *craftNativeSession, l mooring.EditLease) craftNativeLeaseResponse {
	var holder *craftNativeHolderResponse
	if l.Holder.ActorID != "" {
		var name string
		if strings.HasPrefix(l.Holder.ActorID, "agent:") {
			agent := strings.TrimPrefix(l.Holder.ActorID, "agent:")
			name = "Agent"
			_ = m.pages.db.QueryRowContext(r.Context(), `SELECT COALESCE(NULLIF(name,''),'Agent') FROM agents WHERE id=? AND workspace_id=?`, agent, l.Scope.WorkspaceID).Scan(&name)
			holder = &craftNativeHolderResponse{ActorID: l.Holder.ActorID, DisplayName: name, Kind: "agent", AgentID: agent, RunID: strings.TrimPrefix(l.Holder.SessionID, "native-agent:")}
		} else {
			_ = m.pages.db.QueryRowContext(r.Context(), `SELECT COALESCE(NULLIF(full_name,''),'User') FROM users WHERE id=?`, strings.TrimPrefix(l.Holder.ActorID, "user:")).Scan(&name)
			holder = &craftNativeHolderResponse{ActorID: l.Holder.ActorID, DisplayName: name, Kind: "human"}
			if l.Holder.ActorID == "user:"+entry.source.UserID && l.Holder.SessionID != entry.id {
				live := m.sessionConnected(l.Holder)
				holder.Live = &live
				holder.Ended = m.sessionEnded(l.Holder.SessionID)
			}
		}
	}
	mine := l.Holder == craftNativePrincipal(entry)
	requests := make([]craftNativeRequestResponse, 0)
	type candidate struct {
		request craftNativeRequest
		target  *craftNativeSession
	}
	var candidates []candidate
	m.mu.Lock()
	for _, request := range m.requests {
		target := m.sessionsByID[request.target]
		if mine && target != nil && target.scope == entry.scope && request.generation == l.Generation {
			candidates = append(candidates, candidate{request, target})
		}
	}
	m.mu.Unlock()
	for _, candidate := range candidates {
		request, target := candidate.request, candidate.target
		boot, now, err := m.clock.Now()
		if err != nil || target.boot != boot || now >= target.deadline {
			continue
		}
		var name string
		err = m.pages.db.QueryRowContext(r.Context(), `SELECT COALESCE(NULLIF(u.full_name,''),'User') FROM users u WHERE u.id=? AND EXISTS(SELECT 1 FROM mooring_edit_lease_requests WHERE page_id=? AND actor_id=? AND session_id=? AND generation=?)`, target.source.UserID, entry.scope.ArtifactID, "user:"+target.source.UserID, target.id, l.Generation).Scan(&name)
		if err != nil {
			continue
		}
		requests = append(requests, craftNativeRequestResponse{RequestID: request.id, ActorID: "user:" + target.source.UserID, DisplayName: name, Kind: "human"})
	}
	var expiry, generation *string
	if !l.ExpiresAt.IsZero() {
		value := l.ExpiresAt.UTC().Format(time.RFC3339Nano)
		expiry = &value
	}
	if l.Generation > 0 {
		value := strconv.FormatInt(l.Generation, 10)
		generation = &value
	}
	var requestedKind *string
	if len(requests) > 0 {
		value := "human"
		requestedKind = &value
	}
	// An agent waiting for this lease (the clean-editor rule,
	// craft_agent_lease_wait.go) is listed to the holder as kind "agent"; its
	// handoff releases the lease for the agent.
	if wanted, ok := m.agentWaiting.get(entry.scope); ok && mine && wanted.Generation == strconv.FormatInt(l.Generation, 10) && wanted.live() {
		requests = append(requests, craftNativeRequestResponse{RequestID: craftAgentHandoffRequestID(wanted), ActorID: "agent:" + wanted.AgentID, DisplayName: wanted.AgentName, Kind: "agent"})
		if requestedKind == nil {
			value := "agent"
			requestedKind = &value
		}
	}
	// The lease core has no durable acquisition timestamp. Renewal time would
	// falsely describe custody age, so the dormant API reports unknown explicitly.
	// Edit permission is distinct from current custody. Observers must not be
	// offered takeover/handoff controls even when the lease happens to be free.
	// A Sheet without results cannot be edited, but who may edit it still takes
	// its lease to restore or replace it.
	mayHold, canEdit, canShare := false, false, false
	if tx, err := m.pages.db.BeginTx(r.Context(), nil); err == nil {
		_, err = m.checkEntry(context.WithValue(r.Context(), sheetCalculationBypassKey{}, true), tx, entry, true)
		mayHold = err == nil
		proof, err := m.checkEntry(r.Context(), tx, entry, true)
		canEdit = err == nil
		canShare = canEdit && craftNativeMayShare(proof, entry)
		_ = tx.Rollback()
	}
	// GET, mutation receipts and the event stream share this projection.
	if !mayHold {
		return craftNativeLeaseResponse{HandoffRequestedBy: []craftNativeRequestResponse{}}
	}
	canStop := canEdit && m.agents != nil && m.agents.canStop(r.Context(), entry, l)
	return craftNativeLeaseResponse{Holder: holder, Mine: mine, Generation: generation, ExpiresAt: expiry, CanEdit: canEdit, CanWrite: mine && canEdit, CanShare: canShare, HandoffRequestedKind: requestedKind, HandoffRequestedBy: requests, CanStopAgent: canStop}
}
func (m *craftNativeHTTP) lease(w http.ResponseWriter, r *http.Request) {
	entry, err := m.bound(r)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	if entry.chatID != "" {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, m.realtimeLeaseView(r, entry))
		return
	}
	l, err := m.leases.Read(r.Context(), entry.scope, craftNativePrincipal(entry))
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, m.leaseView(r, entry, l))
}
func (m *craftNativeHTTP) realtimeLeaseView(r *http.Request, entry *craftNativeSession) craftNativeLeaseResponse {
	view := craftNativeLeaseResponse{RealtimeSheet: true, HandoffRequestedBy: []craftNativeRequestResponse{}}
	if !entry.realtimeWrite || !m.apps.allows(r.Context(), entry.application, craftapps.OpContinue) {
		return view
	}
	tx, err := m.pages.db.BeginTx(r.Context(), nil)
	if err != nil {
		return view
	}
	defer tx.Rollback()
	proof, err := m.checkEntry(r.Context(), tx, entry, true)
	if err == nil && craftNativePersonalSpace(proof.record, entry.source.UserID) {
		generation := craftRealtimeGeneration
		view.Generation, view.CanEdit, view.CanWrite = &generation, true, true
	}
	return view
}

func (m *craftNativeHTTP) mutateLease(w http.ResponseWriter, r *http.Request, operation string) {
	if !m.enabled {
		replyError(w, 503, "native Craft unavailable")
		return
	}
	entry, err := m.bound(r)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	if entry.chatID != "" {
		replyCode(w, http.StatusConflict, "realtime_session", "this Sheet session uses concurrent editing")
		return
	}
	if !m.apps.allows(r.Context(), entry.application, craftLeaseOperation(operation)) {
		m.apps.refuse(w, r.Context(), entry.application)
		return
	}
	var body craftNativeLeaseBody
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	d.DisallowUnknownFields()
	if err = d.Decode(&body); err != nil {
		replyError(w, 400, "invalid native lease request")
		return
	}
	p := craftNativePrincipal(entry)
	var l mooring.EditLease
	if operation != "acquire" && operation != "request" {
		generation, e := craftNativeGeneration(body.Generation)
		if e != nil {
			replyError(w, 400, "invalid generation")
			return
		}
		l = mooring.EditLease{Scope: entry.scope, Holder: p, Generation: generation}
	}
	if body.Purpose != "" && (body.Purpose != "restore" || operation != "acquire") {
		replyError(w, 400, "invalid native lease request")
		return
	}
	if body.AgentAnswer != "" && (operation != "renew" || !validCraftLeaseAnswer(body.AgentAnswer)) {
		replyError(w, 400, "invalid native lease request")
		return
	}
	ctx := r.Context()
	if body.Purpose == "restore" {
		if ctx, err = m.recalculations.replacing(ctx, entry.scope, sheetPersonOf(entry)); err != nil {
			craftNativeHTTPError(w, err)
			return
		}
	} else if operation == "acquire" || operation == "request" {
		if err = m.recalculations.gate(r.Context(), entry.scope, sheetPersonOf(entry)); err != nil {
			craftNativeHTTPError(w, err)
			return
		}
	}
	switch operation {
	case "acquire":
		// The same person's earlier editor whose admission ended is replaced
		// at the next generation. One whose stream only closed stays busy
		// until its lease lapses, then this is an ordinary acquire.
		l, err = m.leases.AcquireReplacingGone(ctx, entry.scope, p, m.sessionGone)
	case "renew":
		l, err = m.leases.Renew(r.Context(), l)
		if err == nil && body.AgentAnswer != "" {
			m.agentWaiting.note(entry.scope, body.Generation, func(v *craftAgentLeaseWanted) { v.answer = body.AgentAnswer })
		}
	case "release":
		err = m.leases.Release(r.Context(), l)
		if err == nil {
			l, err = m.leases.Read(r.Context(), entry.scope, p)
		}
	case "request":
		l, err = m.leases.Read(r.Context(), entry.scope, p)
		if err != nil {
			break
		}
		err = m.leases.RequestHandoff(r.Context(), entry.scope, p)
		if err != nil {
			break
		}
		id, e := craftNativeOpaque()
		if e != nil {
			err = e
			break
		}
		request := craftNativeRequest{id: id, target: entry.id, generation: l.Generation}
		m.mu.Lock()
		for key, old := range m.requests {
			if old.target == entry.id {
				delete(m.requests, key)
			}
		}
		m.requests[id] = request
		m.mu.Unlock()
		// The holder sees the request now, not at the next heartbeat.
		m.agentVersions.signal(entry.scope)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 201, map[string]any{"request_id": id, "generation": strconv.FormatInt(l.Generation, 10)})
		return
	case "handoff":
		if wanted, ok := m.agentWaiting.get(entry.scope); ok && body.RequestID == craftAgentHandoffRequestID(wanted) {
			// Hand over to the waiting agent: release; its wait takes the lease.
			if wanted.Generation != strconv.FormatInt(l.Generation, 10) || !wanted.live() {
				err = errCraftNativeAccess
				break
			}
			if err = m.leases.Release(r.Context(), l); err == nil {
				l = mooring.EditLease{Scope: entry.scope}
			}
			break
		}
		m.mu.Lock()
		request, ok := m.requests[body.RequestID]
		target := m.sessionsByID[request.target]
		m.mu.Unlock()
		if !ok || target == nil || target.scope != entry.scope || target.application != entry.application || request.generation != l.Generation {
			err = errCraftNativeAccess
			break
		}
		l, err = m.leases.Handoff(r.Context(), l, craftNativePrincipal(target))
		if err == nil {
			m.mu.Lock()
			for key, old := range m.requests {
				if registered := m.sessionsByID[old.target]; registered != nil && registered.scope == entry.scope && old.generation == request.generation {
					delete(m.requests, key)
				}
			}
			m.mu.Unlock()
		}
	default:
		err = errCraftNativeAccess
	}
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	if operation != "renew" {
		m.leaseAges.held(l)
		// Who edits changed: every open editor of the document shows it now.
		m.agentVersions.signal(entry.scope)
	}
	if operation == "release" && m.released != nil {
		m.released(entry.scope, entry.application)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, m.leaseView(r, entry, l))
}
func (m *craftNativeHTTP) acquire(w http.ResponseWriter, r *http.Request) {
	m.mutateLease(w, r, "acquire")
}
func (m *craftNativeHTTP) renew(w http.ResponseWriter, r *http.Request) { m.mutateLease(w, r, "renew") }
func (m *craftNativeHTTP) release(w http.ResponseWriter, r *http.Request) {
	m.mutateLease(w, r, "release")
}
func (m *craftNativeHTTP) requestHandoff(w http.ResponseWriter, r *http.Request) {
	m.mutateLease(w, r, "request")
}
func (m *craftNativeHTTP) handoff(w http.ResponseWriter, r *http.Request) {
	m.mutateLease(w, r, "handoff")
}
