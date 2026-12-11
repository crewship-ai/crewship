package orchestrator

// Ordering between writing a credential into a container and removing it.
//
// A run reads its credentials from the database while it is being accepted and
// writes the file-delivered ones into the container later, at preflight. A
// credential deleted or revoked in between used to be removed from running
// containers BEFORE that run got to write it, and the run then wrote the old
// value back. Nothing removed it again: the agent could read it for the rest of
// the container's life.
//
// Two rules close that window, and each needs the other:
//
//   - A delivery holds every credential it is about to write (shared), and
//     only THEN asks whether each one is still live. What is no longer live is
//     not written. The hold lasts until the writes have landed.
//
//   - A removal takes the credential exclusively AFTER its delete or revoke is
//     committed, and removes the files while it holds it.
//
// Either the removal gets the credential first, and the delivery that comes
// after it sees the committed delete and writes nothing; or the delivery gets
// it first, and the removal waits for the write to land and then removes it.
// No timing makes a write land after the removal.
//
// The holds are in-process. The API handlers and the orchestrator are one
// process, and the containers are reached only from it.

import (
	"context"
	"slices"
	"sync"
)

// CredentialLiveness reports which of ids may still be delivered: not deleted
// and not revoked. Ids missing from the result are treated as removed. A
// non-nil error means the answer is unknown; the caller delivers nothing.
type CredentialLiveness func(ctx context.Context, ids []string) (map[string]bool, error)

type credentialGuardEntry struct {
	rw   sync.RWMutex
	refs int
}

// credentialGuard is a reader/writer lock per credential id. Entries exist only
// while someone holds or waits for them.
type credentialGuard struct {
	mu      sync.Mutex
	entries map[string]*credentialGuardEntry
}

var credentialDeliveryGuard = &credentialGuard{entries: map[string]*credentialGuardEntry{}}

func (g *credentialGuard) ref(id string) *credentialGuardEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[id]
	if e == nil {
		e = &credentialGuardEntry{}
		g.entries[id] = e
	}
	e.refs++
	return e
}

func (g *credentialGuard) unref(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[id]
	if e == nil {
		return
	}
	e.refs--
	if e.refs == 0 {
		delete(g.entries, id)
	}
}

// holdShared takes every id for a delivery. The ids are taken in sorted order,
// so two deliveries can never wait on each other while a removal waits on both.
func (g *credentialGuard) holdShared(ids []string) func() {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	held := make([]string, 0, len(ids))
	entries := make([]*credentialGuardEntry, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		e := g.ref(id)
		e.rw.RLock()
		held = append(held, id)
		entries = append(entries, e)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for i := len(held) - 1; i >= 0; i-- {
				entries[i].rw.RUnlock()
				g.unref(held[i])
			}
		})
	}
}

// holdExclusive takes one id for a removal.
func (g *credentialGuard) holdExclusive(id string) func() {
	if id == "" {
		return func() {}
	}
	e := g.ref(id)
	e.rw.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.rw.Unlock()
			g.unref(id)
		})
	}
}

// HoldCredentialDelivery is taken by everything that writes the values of ids
// into a container, before it checks that they are still live, and released
// once the writes have landed. Returns the release; calling it twice is safe.
func HoldCredentialDelivery(ids []string) func() {
	return credentialDeliveryGuard.holdShared(ids)
}

// HoldCredentialRemoval is taken by the removal of a deleted or revoked
// credential's files, after the delete or revoke is committed. It waits for
// deliveries that already hold the credential, so their writes have landed
// when it returns and the removal that follows reaches them. Returns the
// release; calling it twice is safe.
func HoldCredentialRemoval(credentialID string) func() {
	return credentialDeliveryGuard.holdExclusive(credentialID)
}

// SetCredentialLiveness installs the check a run asks, under its delivery hold,
// right before it writes credentials into the container. nil skips the check.
func (o *Orchestrator) SetCredentialLiveness(check CredentialLiveness) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.credentialLive = check
}

func (o *Orchestrator) credentialLiveness() CredentialLiveness {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.credentialLive
}

// deliveredCredentialIDs is every credential id whose value this request may
// write into the container: its credentials and its MCP servers' credentials.
func deliveredCredentialIDs(req AgentRunRequest) []string {
	var ids []string
	for _, c := range req.Credentials {
		if c.ID != "" {
			ids = append(ids, c.ID)
		}
	}
	for _, s := range req.MCPServers {
		if s.Credential != nil && s.Credential.CredentialID != "" {
			ids = append(ids, s.Credential.CredentialID)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// withoutRemovedCredentials returns req without the credentials live does not
// name, and the ids it dropped. The input's slices are not modified.
func withoutRemovedCredentials(req AgentRunRequest, live map[string]bool) (AgentRunRequest, []string) {
	var dropped []string
	creds := make([]Credential, 0, len(req.Credentials))
	for _, c := range req.Credentials {
		if c.ID != "" && !live[c.ID] {
			dropped = append(dropped, c.ID)
			continue
		}
		creds = append(creds, c)
	}
	req.Credentials = creds
	if len(req.MCPServers) > 0 {
		servers := make([]MCPServerConfig, len(req.MCPServers))
		copy(servers, req.MCPServers)
		for i, s := range servers {
			if s.Credential != nil && s.Credential.CredentialID != "" && !live[s.Credential.CredentialID] {
				dropped = append(dropped, s.Credential.CredentialID)
				servers[i].Credential = nil
			}
		}
		req.MCPServers = servers
	}
	slices.Sort(dropped)
	return req, slices.Compact(dropped)
}
