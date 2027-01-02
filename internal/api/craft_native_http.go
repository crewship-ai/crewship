package api

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// Dormant native-only human session/lease HTTP adapter. Router wiring remains
// explicit and disabled until native engine and rights lifecycle qualification.
type craftNativeSession struct {
	id                    string
	tokenHash             [32]byte
	source                auth.OriginalCredential
	scope                 mooring.EditLeaseScope
	application, memberID string
	memberRevision        int64
	chatID                string
	realtimeWrite         bool
	realtimeRestore       bool // may write, whatever the state of the Sheet's results
	realtimeDeadline      time.Duration
	pin                   craftNativeDocumentPin
	// Author-relevant user/Page generations, not the broad workspace epoch.
	generations craftNativeGenerations
	boot        string
	deadline    time.Duration
	// editor names the editor this admission belongs to when it continues an
	// earlier one, as after a lost connection. Read it through editorID.
	editor string
}

func (s *craftNativeSession) editorID() string {
	if s.editor != "" {
		return s.editor
	}
	return s.id
}

type craftNativeRequest struct {
	id, target string
	generation int64
}
type craftNativeHTTP struct {
	// released runs after a person gave the edit lease back and must not wait;
	// nil without documents.
	released func(scope mooring.EditLeaseScope, app string)
	agents   *craftNativeAgentManager
	apps     *craftAppsGate
	// editorState says why a document's editor cannot open; nil in tests
	// without a router (craft_native_editor_state.go).
	editorCode     func(app string, pin craftNativeDocumentPin) string
	editorState    func(ctx context.Context, apps *craftAppsGate, app string, pin craftNativeDocumentPin) string
	pages          *PageHandler
	enabled        bool
	clock          mooring.OwnerClock
	unsupported    bool // Word and Sheet cannot run on this operating system
	clockFailed    bool // they could, but this server could not read its clock
	leases         *mooring.EditLeaseStore
	mu             sync.Mutex
	sessionsByHash map[[sha256.Size]byte]*craftNativeSession
	sessionsByID   map[string]*craftNativeSession
	requests       map[string]craftNativeRequest
	live           map[string]bool
	// streamed records the sessions that opened their event stream at least
	// once. Together with live it tells an editor whose stream closed
	// (streamed, no longer live) from one still connecting (never streamed).
	streamed map[string]bool
	// streamStops ends a session's open event stream (craft_native_end.go).
	streamStops map[string]context.CancelFunc
	// writing counts the requests that may still write in a session's name.
	writing map[string]int
	// ended records since when a session is over by its own signal.
	ended         map[string]time.Duration
	sheetPresence craftSheetPresence
	// agentVersions wakes a document's open event streams when an agent
	// saves a version through the Craft agent tools (craft_agent_events.go).
	agentVersions craftAgentVersionSignal
	// recalculations knows which Sheets wait for their formula results.
	recalculations *sheetRecalculations
	// agentWaiting names the agent waiting for a person's lease on a document
	// (craft_agent_lease_wait.go); the holder's stream announces it.
	agentWaiting craftAgentWaiting
	// leaseAges is since when somebody edits a document, for the log.
	leaseAges craftLeaseAges
}

func newCraftNativeHTTP(pages *PageHandler, enabled bool, clock mooring.OwnerClock) *craftNativeHTTP {
	m := &craftNativeHTTP{pages: pages, enabled: enabled, clock: clock, sessionsByHash: make(map[[sha256.Size]byte]*craftNativeSession), sessionsByID: make(map[string]*craftNativeSession), requests: make(map[string]craftNativeRequest), live: make(map[string]bool), streamed: make(map[string]bool)}
	if pages != nil {
		m.leases = mooring.NewEditLeaseStore(pages.db, mooring.EditLeaseConfig{Enabled: enabled, Clock: clock, TTL: 15 * time.Second, Authority: m.leaseAuthority})
	}
	return m
}
func (m *craftNativeHTTP) sessions(w http.ResponseWriter, r *http.Request) {
	m.issue(w, r)
}

// Explicit fresh-authentication renewal never adopts a new identity or epoch.
func (m *craftNativeHTTP) reauthorize(w http.ResponseWriter, r *http.Request) {
	renewed, err := m.renewAdmission(r)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, craftNativeRenewalResponse{Renewed: renewed})
}

// sessionGone says whether a lease holder's editor session provably ended on
// this server: it said so itself (endSession), its admission is no longer
// registered, or it expired or belongs to an earlier boot. Only then may the same person take the lease over before
// it lapses. A closed event stream alone is NOT proof: a short network drop
// closes it too, and taking over then would interrupt active work on another
// machine. Such a lease is not renewed without its stream, so it lapses at its
// expires_at and an ordinary acquire takes it then.
func (m *craftNativeHTTP) sessionGone(holder mooring.EditLeasePrincipal) bool {
	m.mu.Lock()
	entry := m.sessionsByID[holder.SessionID]
	live := m.live[holder.SessionID]
	_, ended := m.ended[holder.SessionID]
	m.mu.Unlock()
	// Its own signal ended it. Its stream may take a moment more to close.
	if ended {
		return true
	}
	if live {
		return false
	}
	if entry == nil {
		return true
	}
	if m.clock == nil {
		return false
	}
	boot, now, err := m.clock.Now()
	if err != nil || boot == "" {
		return false
	}
	return entry.boot != boot || now >= entry.deadline
}

// sessionConnected says whether a lease holder's editor session has its event
// stream open, or has not opened it yet (a tab still loading). False means the
// stream closed: the session may come back after a short drop, or its lease
// lapses at expires_at.
func (m *craftNativeHTTP) sessionConnected(holder mooring.EditLeasePrincipal) bool {
	if m.sessionGone(holder) {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.live[holder.SessionID] || !m.streamed[holder.SessionID]
}
