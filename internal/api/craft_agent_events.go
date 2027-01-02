package api

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// craftAgentVersionEvent is the event name on the Craft native editor stream
// (GET .../craft/native/events) that tells an open editor an agent saved a
// version through the Craft agent tools. Its data is a craftagent.HandoffEvent
// (type "craft.agent_version"): metadata only, never document bytes. The
// stream repeats its own read authority (source credential, scope, Page read)
// before every delivery, so exactly the document's current audience gets it.
const craftAgentVersionEvent = "agent_version"

// craftAgentVersionAnnounceMax bounds the events one wake delivers; the rest
// follow on the next wake or heartbeat.
const craftAgentVersionAnnounceMax = 20

// craftAgentVersionSignal wakes the streams of one document: a version anyone
// saved, or a change of who edits or asks to edit. The zero value is ready. A waiter takes the channel before it reads the ledger, so a save that
// commits in between still wakes it.
type craftAgentVersionSignal struct {
	mu sync.Mutex
	ch map[mooring.EditLeaseScope]chan struct{}
}

func (s *craftAgentVersionSignal) wait(k mooring.EditLeaseScope) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ch == nil {
		s.ch = make(map[mooring.EditLeaseScope]chan struct{})
	}
	c, ok := s.ch[k]
	if !ok {
		c = make(chan struct{})
		s.ch[k] = c
	}
	return c
}

func (s *craftAgentVersionSignal) signal(k mooring.EditLeaseScope) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.ch[k]; ok {
		close(c)
		delete(s.ch, k)
	}
}

// craftAgentVersionCursor is one stream's position in the document's agent
// versions: it announces only versions committed after the stream opened (an
// editor that connects loads the head anyway), in version order, read from the
// durable ledger, so a missed wake is caught up on the next heartbeat.
type craftAgentVersionCursor struct {
	m         *craftNativeHTTP
	scope     mooring.EditLeaseScope
	announced int64
	ch        <-chan struct{}
	// holder is the stream's own lease principal; asked is the last
	// agent_waiting_for_lease it sent (run and deadline).
	holder mooring.EditLeasePrincipal
	asked  string
}

func (m *craftNativeHTTP) agentVersionCursor(ctx context.Context, scope mooring.EditLeaseScope, holder mooring.EditLeasePrincipal) *craftAgentVersionCursor {
	c := &craftAgentVersionCursor{m: m, scope: scope, holder: holder, ch: m.agentVersions.wait(scope)}
	if m.pages != nil && m.pages.db != nil {
		_ = m.pages.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM craft_agent_requests
			WHERE workspace_id=? AND page_id=? AND state='done' AND version IS NOT NULL`, scope.WorkspaceID, scope.ArtifactID).Scan(&c.announced)
	}
	return c
}

// arm takes the next wake. A stream arms before it reads the lease and the
// ledger, so a change that commits while it reads still wakes it.
func (c *craftAgentVersionCursor) arm() {
	if c != nil {
		c.ch = c.m.agentVersions.wait(c.scope)
	}
}

func (c *craftAgentVersionCursor) wake() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.ch
}

// announce sends every agent version committed since the last one announced.
// send repeats the stream's authority before each frame. It returns false only
// when the stream is gone or its authority ended.
func (c *craftAgentVersionCursor) announce(ctx context.Context, send func(string, any) bool) bool {
	if c == nil || c.m.pages == nil || c.m.pages.db == nil {
		return true
	}
	if !c.announceWaiting(ctx, send) {
		return false
	}
	rows, err := c.m.pages.db.QueryContext(ctx, `SELECT version, outcome FROM craft_agent_requests
		WHERE workspace_id=? AND page_id=? AND state='done' AND version > ? AND outcome IS NOT NULL
		ORDER BY version LIMIT ?`, c.scope.WorkspaceID, c.scope.ArtifactID, c.announced, craftAgentVersionAnnounceMax)
	if err != nil {
		return true
	}
	type found struct {
		version int64
		event   *craftagent.HandoffEvent
	}
	var list []found
	for rows.Next() {
		var (
			v   int64
			raw string
			out craftagent.Outcome
		)
		if rows.Scan(&v, &raw) != nil {
			continue
		}
		f := found{version: v}
		if json.Unmarshal([]byte(raw), &out) == nil && out.Status == craftagent.StatusSaved {
			f.event = out.Editor
		}
		list = append(list, f)
	}
	rows.Close()
	for _, f := range list {
		if f.event != nil && !send(craftAgentVersionEvent, f.event) {
			return false
		}
		c.announced = f.version
	}
	return true
}

// announceWaiting sends agent_waiting_for_lease once per waiting agent, and
// only to the stream whose editor holds the lease the agent waits for.
func (c *craftAgentVersionCursor) announceWaiting(ctx context.Context, send func(string, any) bool) bool {
	w, ok := c.m.agentWaiting.get(c.scope)
	if !ok || c.asked == w.RunID+"|"+w.Until {
		return true
	}
	var actor, session string
	if err := c.m.pages.db.QueryRowContext(ctx, `SELECT actor_id, session_id FROM mooring_edit_leases WHERE page_id=? AND workspace_id=?`,
		c.scope.ArtifactID, c.scope.WorkspaceID).Scan(&actor, &session); err != nil || actor != c.holder.ActorID || session != c.holder.SessionID {
		return true
	}
	c.asked = w.RunID + "|" + w.Until
	if !send(craftAgentLeaseWantedEvent, w) {
		return false
	}
	c.m.agentWaiting.note(c.scope, w.Generation, func(v *craftAgentLeaseWanted) { v.sent = true })
	return true
}
