package api

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// The clean-editor lease rule (KONTRAKT 7a). A person's open editor takes the
// edit lease when it opens and holds it while idle. When an agent's write
// finds the lease held by a person, the server asks that person's editor to
// hand over: the holder's event stream gets agent_waiting_for_lease, a clean
// editor (no unsaved work) releases at once and later takes the agent's
// version, a dirty one asks the person ("Save and hand over" / "Keep
// editing"). The agent waits at most craftAgentLeaseWait; a person who keeps
// editing answers holder_human with detail.asked, never a takeover.
var craftAgentLeaseWait = 15 * time.Second // a var for tests

const craftAgentLeasePoll = 250 * time.Millisecond

// craftAgentLeaseWanted is the data of agent_waiting_for_lease. It names the
// agent, never the request's content.
type craftAgentLeaseWanted struct {
	Type      string `json:"type"`
	PageID    string `json:"page_id"`
	AgentID   string `json:"agent_id"`
	AgentName string `json:"agent_name"`
	RunID     string `json:"run_id"`
	// Generation is the person's lease generation the request is for.
	Generation string `json:"generation"`
	// Until is when the agent stops waiting (RFC 3339); after it the editor
	// takes its prompt down.
	Until string `json:"until"`
}

const craftAgentLeaseWantedEvent = "agent_waiting_for_lease"

// acquireForAgent takes the edit lease for the bound agent, asking a person's
// editor to hand over first when they hold it.
func (m *craftNativeHTTP) acquireForAgent(ctx context.Context, e *craftNativeAgentEntry) (mooring.EditLease, error) {
	p := craftNativeAgentPrincipal(e)
	scope := e.grant.Scope
	lease, err := m.leases.Acquire(ctx, scope, p)
	if err == nil || !errors.Is(err, mooring.ErrEditLeaseBusy) {
		return lease, craftAgentLeaseErr(err)
	}
	var holder mooring.EditLease
	if tx, terr := m.pages.db.BeginTx(ctx, nil); terr == nil {
		_ = tx.QueryRowContext(ctx, `SELECT actor_id, session_id, generation FROM mooring_edit_leases WHERE page_id=? AND workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).
			Scan(&holder.Holder.ActorID, &holder.Holder.SessionID, &holder.Generation)
		_ = tx.Rollback()
	}
	if !strings.HasPrefix(holder.Holder.ActorID, "user:") {
		// Another agent or an unknown holder: nothing to ask.
		return mooring.EditLease{}, craftagent.Refuse(craftagent.ReasonHolderHuman, nil)
	}
	if err = m.leases.RequestHandoff(ctx, scope, p); err != nil {
		return mooring.EditLease{}, craftagent.Refuse(craftagent.ReasonHolderHuman, nil)
	}
	until := time.Now().Add(craftAgentLeaseWait)
	name := "Agent"
	_ = m.pages.db.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(name,''),'Agent') FROM agents WHERE id=? AND workspace_id=?`, e.grant.AgentID, scope.WorkspaceID).Scan(&name)
	m.agentWaiting.put(scope, craftAgentLeaseWanted{Type: "craft.agent_waiting_for_lease", PageID: scope.ArtifactID, AgentID: e.grant.AgentID, AgentName: name,
		RunID: e.attempt.runID, Generation: strconv.FormatInt(holder.Generation, 10), Until: until.UTC().Format(time.RFC3339)})
	defer m.agentWaiting.drop(scope, e.attempt.runID)
	m.agentVersions.signal(scope)
	poll := time.NewTicker(craftAgentLeasePoll)
	defer poll.Stop()
	deadline := time.NewTimer(time.Until(until))
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return mooring.EditLease{}, craftagent.Refuse(craftagent.ReasonHolderHuman, map[string]any{"asked": true})
		case <-deadline.C:
			return mooring.EditLease{}, craftagent.Refuse(craftagent.ReasonHolderHuman, map[string]any{"asked": true, "waited_seconds": int(craftAgentLeaseWait / time.Second)})
		case <-poll.C:
		}
		lease, err = m.leases.Acquire(ctx, scope, p)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, mooring.ErrEditLeaseBusy) {
			return mooring.EditLease{}, craftAgentLeaseErr(err)
		}
	}
}

func craftAgentLeaseErr(err error) error {
	if err == nil {
		return nil
	}
	return craftAgentStoreRefusal(err)
}

// craftAgentWaiting holds the agents waiting for a person's lease, per
// document. The zero value is ready.
type craftAgentWaiting struct {
	mu sync.Mutex
	m  map[mooring.EditLeaseScope]craftAgentLeaseWanted
}

func (w *craftAgentWaiting) put(k mooring.EditLeaseScope, v craftAgentLeaseWanted) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = make(map[mooring.EditLeaseScope]craftAgentLeaseWanted)
	}
	w.m[k] = v
}

func (w *craftAgentWaiting) drop(k mooring.EditLeaseScope, run string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if v, ok := w.m[k]; ok && v.RunID == run {
		delete(w.m, k)
	}
}

func (w *craftAgentWaiting) get(k mooring.EditLeaseScope) (craftAgentLeaseWanted, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.m[k]
	return v, ok
}

// live reports whether the agent still waits (before Until).
func (w craftAgentLeaseWanted) live() bool {
	until, err := time.Parse(time.RFC3339, w.Until)
	return err == nil && time.Now().Before(until)
}

// craftAgentHandoffRequestID names a waiting agent in the lease view's
// handoff_requested_by; POST craft/lease/handoff with it releases the lease.
func craftAgentHandoffRequestID(w craftAgentLeaseWanted) string {
	return "agent:" + w.RunID
}
