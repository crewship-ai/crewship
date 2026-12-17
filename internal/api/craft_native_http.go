package api

import (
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
	realtimeDeadline      time.Duration
	pin                   craftNativeDocumentPin
	// Author-relevant user/Page generations, not the broad workspace epoch.
	generations craftNativeGenerations
	boot        string
	deadline    time.Duration
}
type craftNativeRequest struct {
	id, target string
	generation int64
}
type craftNativeHTTP struct {
	agents         *craftNativeAgentManager
	apps           *craftAppsGate
	pages          *PageHandler
	enabled        bool
	clock          mooring.OwnerClock
	leases         *mooring.EditLeaseStore
	mu             sync.Mutex
	sessionsByHash map[[sha256.Size]byte]*craftNativeSession
	sessionsByID   map[string]*craftNativeSession
	requests       map[string]craftNativeRequest
	live           map[string]bool
	// streamed records the sessions that opened their event stream at least
	// once. Together with live it tells an editor that ended (streamed, no
	// longer live) from one still connecting (never streamed yet).
	streamed      map[string]bool
	sheetPresence craftSheetPresence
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
// this server: it is no longer registered, or it opened its event stream and
// that stream is closed now. A session that never connected its stream yet
// counts as live, so a tab that is still opening is never taken over.
func (m *craftNativeHTTP) sessionGone(holder mooring.EditLeasePrincipal) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[holder.SessionID] {
		return false
	}
	if m.sessionsByID[holder.SessionID] == nil {
		return true
	}
	return m.streamed[holder.SessionID]
}
