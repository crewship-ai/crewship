package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// A Stop is remembered so a viewer who comes back reads "stopped" rather than
// "interrupted". The memory is bounded: an entry expires after
// restrictedStoppedTTL (by then the history and journal tell the story), and
// at most restrictedStoppedMax are kept, the oldest dropped first.
const (
	restrictedStoppedTTL = 30 * time.Minute
	restrictedStoppedMax = 4096
)

// Restricted runs outlive their viewer (chat recovery, PRD 6.0 O4).
//
// A restricted chat streams its reply over the POST that started the run. The
// run used to execute in that request's context, so switching conversation,
// navigating away or reloading the page cancelled the run and revoked its
// attempt: the agent "disappeared" and nothing was saved. The owner's decision
// is that the run continues and its result is saved; only an explicit Stop
// cancels it. Revoked access still ends it: the runtime rechecks the attempt
// and the live chat audience before every output event, and a credential that
// is revoked while its viewer is attached stops the run as before.
//
// This registry is the explicit-Stop half: one entry per (workspace, chat,
// user) run in flight on this server, cancelled by the stop route and read by
// the restricted history to report "running".

// errRestrictedRunStopped is the cancel cause of an explicit Stop.
var errRestrictedRunStopped = errors.New("restricted run stopped by its owner")

type restrictedRunKey struct{ workspace, chat, user string }

type restrictedRunEntry struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

type restrictedRunRegistry struct {
	mu   sync.Mutex
	runs map[restrictedRunKey]*restrictedRunEntry
	// stopped remembers the chats whose latest run ended by an explicit Stop
	// on this server, so a returning viewer reads "stopped", not "interrupted".
	// Value: when the Stop happened. Bounded, see restrictedStoppedTTL.
	stopped map[restrictedRunKey]time.Time
	// now is the clock; nil means time.Now (tests set it).
	now func() time.Time
}

func (r *restrictedRunRegistry) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// rememberStop records a Stop and keeps the memory bounded. Caller holds mu.
func (r *restrictedRunRegistry) rememberStop(key restrictedRunKey) {
	now := r.clock()
	for k, at := range r.stopped {
		if now.Sub(at) >= restrictedStoppedTTL {
			delete(r.stopped, k)
		}
	}
	for len(r.stopped) >= restrictedStoppedMax {
		var oldest restrictedRunKey
		var oldestAt time.Time
		first := true
		for k, at := range r.stopped {
			if first || at.Before(oldestAt) {
				oldest, oldestAt, first = k, at, false
			}
		}
		delete(r.stopped, oldest)
	}
	r.stopped[key] = now
}

// begin registers a run. It refuses a second run of the same person in the
// same chat while the first is in flight.
func (r *restrictedRunRegistry) begin(key restrictedRunKey, cancel context.CancelCauseFunc) (*restrictedRunEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs == nil {
		r.runs = make(map[restrictedRunKey]*restrictedRunEntry)
		r.stopped = make(map[restrictedRunKey]time.Time)
	}
	if _, busy := r.runs[key]; busy {
		return nil, false
	}
	entry := &restrictedRunEntry{cancel: cancel, done: make(chan struct{})}
	r.runs[key] = entry
	delete(r.stopped, key)
	return entry, true
}

func (r *restrictedRunRegistry) end(key restrictedRunKey, entry *restrictedRunEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runs[key] == entry {
		delete(r.runs, key)
	}
	close(entry.done)
}

// stop cancels the caller's own run in chat and reports whether there was one.
func (r *restrictedRunRegistry) stop(key restrictedRunKey) (*restrictedRunEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.runs[key]
	if !ok {
		return nil, false
	}
	r.rememberStop(key)
	entry.cancel(errRestrictedRunStopped)
	return entry, true
}

// chatState reports whether any run is in flight in chat and whether user's
// latest run there ended by an explicit Stop.
func (r *restrictedRunRegistry) chatState(workspace, chat, user string) (running, stopped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.runs {
		if key.workspace == workspace && key.chat == chat {
			return true, false
		}
	}
	key := restrictedRunKey{workspace, chat, user}
	at, ok := r.stopped[key]
	if ok && r.clock().Sub(at) >= restrictedStoppedTTL {
		delete(r.stopped, key)
		ok = false
	}
	return false, ok
}

// restrictedRunStop is POST /api/v1/chats/{chatId}/restricted-run/stop: the
// explicit Stop for the caller's own run in this chat. Leaving the chat never
// stops a run; this does. 204 when a run was stopped, 404 when the caller has
// none in flight (also for a chat the caller cannot see).
func (r *Router) restrictedRunStop(w http.ResponseWriter, req *http.Request) {
	user := UserFromContext(req.Context())
	workspace := WorkspaceIDFromContext(req.Context())
	if user == nil || workspace == "" {
		replyError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	entry, ok := r.restrictedRuns.stop(restrictedRunKey{workspace, req.PathValue("chatId"), user.ID})
	if !ok {
		replyError(w, http.StatusNotFound, "no run in progress")
		return
	}
	// Answer once the run has ended, so a following history read already
	// reflects the stop. Bounded by the caller's request.
	select {
	case <-entry.done:
	case <-req.Context().Done():
	}
	w.WriteHeader(http.StatusNoContent)
}
