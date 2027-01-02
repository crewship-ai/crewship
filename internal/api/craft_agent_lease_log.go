package api

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
)

// One log line for every agent change refused because somebody else holds the
// document's edit lease. It names the document and the reason, never a person,
// an agent, a run or anything from the document.

// What the holder's editor answered a waiting agent (craftNativeLeaseBody.AgentAnswer).
const (
	craftLeaseAnswerUnsaved     = "unsaved"      // it has work that is not saved and asked the person
	craftLeaseAnswerSaving      = "saving"       // a save is on its way; it asked the person
	craftLeaseAnswerKeepEditing = "keep_editing" // the person chose Keep editing
	craftLeaseAnswerHandover    = "save_first"   // the person chose Save and hand over; the save is not in yet
)

func validCraftLeaseAnswer(answer string) bool {
	switch answer {
	case craftLeaseAnswerUnsaved, craftLeaseAnswerSaving, craftLeaseAnswerKeepEditing, craftLeaseAnswerHandover:
		return true
	}
	return false
}

// craftLeaseAges remembers since when an editor holds each document. The lease
// itself keeps no such time; after a restart the age is unknown until the next
// acquire. The zero value is ready.
type craftLeaseAges struct {
	mu sync.Mutex
	m  map[mooring.EditLeaseScope]craftLeaseAge
}

type craftLeaseAge struct {
	generation int64
	since      time.Time
}

// held records who holds the lease now; the same generation keeps its time.
func (a *craftLeaseAges) held(l mooring.EditLease) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l.Holder.ActorID == "" || l.Generation < 1 {
		delete(a.m, l.Scope)
		return
	}
	if a.m == nil {
		a.m = make(map[mooring.EditLeaseScope]craftLeaseAge)
	}
	if a.m[l.Scope].generation != l.Generation {
		a.m[l.Scope] = craftLeaseAge{l.Generation, time.Now()}
	}
}

func (a *craftLeaseAges) since(scope mooring.EditLeaseScope, generation int64) (time.Duration, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	age, ok := a.m[scope]
	if !ok || age.generation != generation {
		return 0, false
	}
	return time.Since(age.since), true
}

// craftLeaseHolder reads who holds the lease, as the store has it.
func (m *craftNativeHTTP) craftLeaseHolder(ctx context.Context, scope mooring.EditLeaseScope) mooring.EditLease {
	l := mooring.EditLease{Scope: scope}
	_ = m.pages.db.QueryRowContext(ctx, `SELECT actor_id, session_id, generation FROM mooring_edit_leases WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).
		Scan(&l.Holder.ActorID, &l.Holder.SessionID, &l.Generation)
	return l
}

// logLeaseRefusal writes the line. waiting is the request put to the holder's
// editor, nil when nobody was asked.
func (m *craftNativeHTTP) logLeaseRefusal(ctx context.Context, holder mooring.EditLease, waiting *craftAgentLeaseWanted, waited time.Duration) {
	kind := "unknown"
	switch {
	case strings.HasPrefix(holder.Holder.ActorID, "user:"):
		kind = "person"
	case strings.HasPrefix(holder.Holder.ActorID, "agent:"):
		kind = "agent"
	}
	attrs := []any{"page_id", holder.Scope.ArtifactID, "reason", "lease_held", "holder", kind}
	if age, ok := m.leaseAges.since(holder.Scope, holder.Generation); ok {
		attrs = append(attrs, "held_seconds", int(age/time.Second))
	} else {
		attrs = append(attrs, "held_seconds", "unknown")
	}
	if kind == "person" {
		m.mu.Lock()
		attrs = append(attrs, "editor_connected", m.live[holder.Holder.SessionID])
		m.mu.Unlock()
	}
	attrs = append(attrs, "asked", waiting != nil)
	if waiting != nil {
		answer := waiting.answer
		if answer == "" {
			answer = "none"
		}
		attrs = append(attrs, "request_sent", waiting.sent, "answer", answer, "waited_ms", waited.Milliseconds())
	}
	slog.InfoContext(ctx, "craft agent change refused: the document is being edited", attrs...)
}
