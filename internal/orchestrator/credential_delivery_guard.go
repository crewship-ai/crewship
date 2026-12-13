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
//     only THEN asks whether each one may still be delivered to the agent (not
//     deleted, not revoked, not withheld by its approved hosts). What may not
//     is not written. The hold lasts until the writes have landed.
//
//   - A removal takes the credential exclusively AFTER the delete, revoke or
//     approved-hosts change is committed, and removes the files while it holds
//     it.
//
// Either the removal gets the credential first, and the delivery that comes
// after it sees the committed delete and writes nothing; or the delivery gets
// it first, and the removal waits for the write to land and then removes it.
// No timing makes a write land after the removal.
//
// A removal that cannot get the hold before its deadline has not removed
// anything and says so; its caller reports the removal as unfinished.
//
// The holds are in-process. The API handlers and the orchestrator are one
// process, and the containers are reached only from it.

import (
	"context"
	"slices"
	"sync"
)

// CredentialLiveness reports which of ids may still be delivered to agentID:
// not deleted, not revoked, and not withheld by the credential's approved
// hosts. Ids missing from the result are not delivered. A non-nil error means
// the answer is unknown; the caller delivers nothing.
type CredentialLiveness func(ctx context.Context, agentID string, ids []string) (map[string]bool, error)

// credentialGuardEntry is the lock state of one credential id. It exists only
// while someone holds or waits for it (refs).
type credentialGuardEntry struct {
	readers        int
	writer         bool
	writersWaiting int
	refs           int
}

// credentialGuard is a reader/writer lock per credential id whose waits end
// with their context. sync.RWMutex cannot do that, and a removal has to be able
// to give up and say so rather than hold a request open indefinitely.
//
// A waiting writer keeps new readers out, so a stream of run starts cannot
// starve a removal. Readers take their ids in sorted order and writers take
// one id and hold nothing while they wait, so no cycle of waits can form.
type credentialGuard struct {
	mu      sync.Mutex
	entries map[string]*credentialGuardEntry
	// changed is closed, and replaced, whenever any entry's state changes.
	changed chan struct{}
}

func newCredentialGuard() *credentialGuard {
	return &credentialGuard{entries: map[string]*credentialGuardEntry{}, changed: make(chan struct{})}
}

var credentialDeliveryGuard = newCredentialGuard()

func (g *credentialGuard) entryLocked(id string) *credentialGuardEntry {
	e := g.entries[id]
	if e == nil {
		e = &credentialGuardEntry{}
		g.entries[id] = e
	}
	e.refs++
	return e
}

func (g *credentialGuard) unrefLocked(id string, e *credentialGuardEntry) {
	e.refs--
	if e.refs == 0 {
		delete(g.entries, id)
	}
	close(g.changed)
	g.changed = make(chan struct{})
}

// wait blocks until ok() holds (checked under g.mu, which is held on return
// when the error is nil) or ctx ends (g.mu not held).
func (g *credentialGuard) waitLocked(ctx context.Context, ok func() bool) error {
	for !ok() {
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
		g.mu.Lock()
	}
	return nil
}

func (g *credentialGuard) acquireShared(ctx context.Context, id string) error {
	g.mu.Lock()
	e := g.entryLocked(id)
	if err := g.waitLocked(ctx, func() bool { return !e.writer && e.writersWaiting == 0 }); err != nil {
		g.mu.Lock()
		g.unrefLocked(id, e)
		g.mu.Unlock()
		return err
	}
	e.readers++
	g.mu.Unlock()
	return nil
}

func (g *credentialGuard) releaseShared(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e := g.entries[id]; e != nil {
		e.readers--
		g.unrefLocked(id, e)
	}
}

// holdShared takes every id for a delivery, in sorted order.
func (g *credentialGuard) holdShared(ctx context.Context, ids []string) (func(), error) {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	held := make([]string, 0, len(ids))
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			g.releaseShared(held[i])
		}
	}
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := g.acquireShared(ctx, id); err != nil {
			release()
			return nil, err
		}
		held = append(held, id)
	}
	var once sync.Once
	return func() { once.Do(release) }, nil
}

// holdExclusive takes one id for a removal.
func (g *credentialGuard) holdExclusive(ctx context.Context, id string) (func(), error) {
	if id == "" {
		return func() {}, nil
	}
	g.mu.Lock()
	e := g.entryLocked(id)
	e.writersWaiting++
	if err := g.waitLocked(ctx, func() bool { return !e.writer && e.readers == 0 }); err != nil {
		g.mu.Lock()
		e.writersWaiting--
		g.unrefLocked(id, e) // wakes readers that waited behind this writer
		g.mu.Unlock()
		return nil, err
	}
	e.writersWaiting--
	e.writer = true
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			e.writer = false
			g.unrefLocked(id, e)
		})
	}, nil
}

// HoldCredentialDelivery is taken by everything that writes the values of ids
// into a container, before it checks that they may still be delivered, and
// released once the writes have landed. It fails only when ctx ends first.
// Calling the release twice is safe.
func HoldCredentialDelivery(ctx context.Context, ids []string) (func(), error) {
	return credentialDeliveryGuard.holdShared(ctx, ids)
}

// HoldCredentialRemoval is taken by the removal of a credential's files from
// running containers, after the change that withdrew it is committed. It
// waits for deliveries that already hold the credential, so their writes have
// landed when it returns and the removal that follows reaches them. It fails
// when ctx ends first: the removal has then not run and must be reported as
// unfinished. Calling the release twice is safe.
func HoldCredentialRemoval(ctx context.Context, credentialID string) (func(), error) {
	return credentialDeliveryGuard.holdExclusive(ctx, credentialID)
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
