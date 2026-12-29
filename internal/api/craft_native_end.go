package api

import (
	"context"
	"crypto/sha256"
	"net/http"
	"time"
)

// craftNativeEndedKept outlives every lease an ended session can still hold
// (the lease TTL is 15 s). After that the record answers nothing.
const craftNativeEndedKept = time.Minute

type craftNativeEndResponse struct {
	Ended bool `json:"ended"`
}

// endSession ends exactly the editor session whose token the request carries:
// a page that is closing while it still has unsaved work says so. It retires
// the admission, its event stream and with them its lease renewals. It neither
// releases nor moves the lease and restores nothing: whoever asks for the lease
// next is decided by acquire, and only the same person may have it before it
// lapses. The token names one admission, so a repeated or late signal is
// refused and cannot reach the session that came after it.
//
// A session with a write under way is not ended: nothing may say it is over
// while its save can still commit. Its lease then lapses as without a signal.
func (m *craftNativeHTTP) endSession(w http.ResponseWriter, r *http.Request) {
	entry, err := m.bound(r)
	if err != nil {
		craftNativeHTTPError(w, err)
		return
	}
	if entry.chatID != "" {
		replyCode(w, http.StatusConflict, "realtime_session", "this Sheet session uses concurrent editing")
		return
	}
	_, now, err := m.clock.Now()
	if err != nil {
		replyError(w, http.StatusServiceUnavailable, "native Craft unavailable")
		return
	}
	m.mu.Lock()
	current := m.sessionsByID[entry.id]
	if current == nil || current.tokenHash != entry.tokenHash {
		m.mu.Unlock()
		craftNativeHTTPError(w, errCraftNativeAccess)
		return
	}
	if m.writing[entry.id] > 0 {
		m.mu.Unlock()
		replyCode(w, http.StatusConflict, "write_under_way", "this editor session is still saving")
		return
	}
	delete(m.sessionsByHash, entry.tokenHash)
	delete(m.sessionsByID, entry.id)
	delete(m.streamed, entry.id)
	stop := m.streamStops[entry.id]
	if m.ended == nil {
		m.ended = make(map[string]time.Duration)
	}
	for id, at := range m.ended {
		if now-at > craftNativeEndedKept || now < at {
			delete(m.ended, id)
		}
	}
	m.ended[entry.id] = now
	m.mu.Unlock()
	if stop != nil {
		stop()
	}
	// The same person's other open window learns it now, not at the next heartbeat.
	m.agentVersions.signal(entry.scope)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, craftNativeEndResponse{Ended: true})
}

// sessionEnded says whether this session was ended by its own signal.
func (m *craftNativeHTTP) sessionEnded(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ended := m.ended[id]
	return ended
}

// whileWriting counts a request that may write the document as a write under
// way in its session, from before its first check until it has answered. A
// session that already ended is not counted; the handler refuses it.
func (m *craftNativeHTTP) whileWriting(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hash := sha256.Sum256([]byte(r.Header.Get("X-Craft-Session")))
		m.mu.Lock()
		entry := m.sessionsByHash[hash]
		if entry != nil {
			if m.writing == nil {
				m.writing = make(map[string]int)
			}
			m.writing[entry.id]++
		}
		m.mu.Unlock()
		if entry != nil {
			defer func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.writing[entry.id]--; m.writing[entry.id] <= 0 {
					delete(m.writing, entry.id)
				}
			}()
		}
		next(w, r)
	}
}

// openStream registers the session's one event stream and returns its context,
// which ends with the session. False: the session has a stream or has ended.
func (m *craftNativeHTTP) openStream(ctx context.Context, id string) (context.Context, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.live[id] || m.sessionsByID[id] == nil {
		return ctx, nil, false
	}
	ctx, stop := context.WithCancel(ctx)
	if m.streamed == nil {
		m.streamed = make(map[string]bool)
	}
	if m.streamStops == nil {
		m.streamStops = make(map[string]context.CancelFunc)
	}
	m.live[id], m.streamed[id], m.streamStops[id] = true, true, stop
	return ctx, func() {
		stop()
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.live, id)
		delete(m.streamStops, id)
	}, true
}
