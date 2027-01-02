// Package craftagenttest holds in-memory implementations of the craftagent
// host interfaces, so an application adapter can be tested through the real
// Service pipeline without a database or a server.
package craftagenttest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Store keeps versions in memory. Authors[v] is "agent" or "human".
type Store struct {
	mu       sync.Mutex
	Versions [][]byte // Versions[0] is version 1
	Authors  []string
	Records  []craftagent.AuditRecord
	// FailSave makes the next Save fail with this error once.
	FailSave error
}

// NewStore starts a document with one human version.
func NewStore(first []byte) *Store {
	return &Store{Versions: [][]byte{first}, Authors: []string{"human"}}
}

// HumanSave appends a version as the person.
func (s *Store) HumanSave(b []byte) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Versions = append(s.Versions, b)
	s.Authors = append(s.Authors, "human")
	return int64(len(s.Versions))
}

func (s *Store) Head(_ context.Context, _ craftagent.Binding) (int64, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.Versions)
	return int64(n), s.Versions[n-1], nil
}

func (s *Store) ReadVersion(_ context.Context, _ craftagent.Binding, v int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v < 1 || int(v) > len(s.Versions) {
		return nil, craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	return s.Versions[v-1], nil
}

func (s *Store) Save(_ context.Context, _ craftagent.Binding, _ craftagent.LeaseToken, base int64, b []byte, rec craftagent.AuditRecord) (craftagent.Saved, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.FailSave; err != nil {
		s.FailSave = nil
		return craftagent.Saved{}, err
	}
	if int(base) != len(s.Versions) {
		return craftagent.Saved{}, craftagent.Refuse(craftagent.ReasonVersionMoved, nil)
	}
	s.Versions = append(s.Versions, b)
	s.Authors = append(s.Authors, "agent")
	v := int64(len(s.Versions))
	rec.Version = v
	s.Records = append(s.Records, rec)
	sum := sha256.Sum256(b)
	return craftagent.Saved{Version: v, ContentHash: hex.EncodeToString(sum[:]), AuditID: "audit-" + hex.EncodeToString(sum[:4])}, nil
}

func (s *Store) HumanChangedSince(_ context.Context, _ craftagent.Binding, from, to int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for v := from + 1; v <= to && int(v) <= len(s.Authors); v++ {
		if s.Authors[v-1] != "agent" {
			return true, nil
		}
	}
	return false, nil
}

// Leases refuses holder_human while HumanHolds is set.
type Leases struct {
	mu         sync.Mutex
	HumanHolds bool
	// OnAcquire runs when the lease is granted: a person's editor that
	// saves while it hands the lease over.
	OnAcquire func()
	Held      int
	gen       int64
}

func (l *Leases) Acquire(_ context.Context, _ craftagent.Binding, _ craftagent.HandoffMode) (craftagent.LeaseToken, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.HumanHolds {
		return craftagent.LeaseToken{}, craftagent.Refuse(craftagent.ReasonHolderHuman, nil)
	}
	l.gen++
	l.Held++
	if l.OnAcquire != nil {
		l.OnAcquire()
	}
	return craftagent.LeaseToken{Generation: l.gen, Holder: "agent"}, nil
}

func (l *Leases) Release(context.Context, craftagent.LeaseToken) {
	l.mu.Lock()
	l.Held--
	l.mu.Unlock()
}

// Ledger is the production in-memory ledger.
type Ledger = craftagent.MemoryLedger

// Auditor collects records.
type Auditor struct {
	mu      sync.Mutex
	Records []craftagent.AuditRecord
}

func (a *Auditor) Record(_ context.Context, rec craftagent.AuditRecord) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Records = append(a.Records, rec)
	return "read-audit", nil
}

// Notifier collects hand-off events.
type Notifier struct {
	mu     sync.Mutex
	Events []craftagent.HandoffEvent
}

func (n *Notifier) Publish(_ context.Context, _ craftagent.Binding, ev craftagent.HandoffEvent) {
	n.mu.Lock()
	n.Events = append(n.Events, ev)
	n.mu.Unlock()
}

// Service wires a Service over fresh fakes with app's flag on.
func Service(app string, first []byte) (*craftagent.Service, *Store, *Leases, *Notifier, *Auditor) {
	st, le, no, au := NewStore(first), &Leases{}, &Notifier{}, &Auditor{}
	return &craftagent.Service{Flags: craftagent.StaticFlags{app: true}, Store: st, Leases: le, Ledger: &Ledger{}, Auditor: au, Notifier: no}, st, le, no, au
}

// Confirmations keeps the person's answers in memory. Answer sets one. Own is
// the last version of a document only the agent has worked on.
type Confirmations struct {
	Own  int64
	mu   sync.Mutex
	rows map[string]*confirmation
	n    int
}

type confirmation struct {
	requestID string
	b         craftagent.Binding
	tool      string
	sha       string
	state     string // pending, confirmed, declined, used
}

func (c *Confirmations) OwnDocument(_ context.Context, _ craftagent.Binding, version int64) (bool, error) {
	return version <= c.Own, nil
}

func (c *Confirmations) Ask(_ context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call, sha, summary string) (craftagent.Confirmation, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rows == nil {
		c.rows = map[string]*confirmation{}
	}
	c.n++
	id := "conf-" + string(rune('0'+c.n))
	c.rows[id] = &confirmation{requestID: call.RequestID, b: b, tool: t.Name, sha: sha, state: "pending"}
	return craftagent.Confirmation{ID: id, Summary: summary, Tool: t.Name, PageID: b.Document.PageID, BaseVersion: call.BaseVersion, ExpiresAt: "2099-01-01T00:00:00Z"}, nil
}

// Answer records the person's yes (true) or no.
func (c *Confirmations) Answer(id string, yes bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.rows[id]; r != nil && r.state == "pending" {
		r.state = map[bool]string{true: "confirmed", false: "declined"}[yes]
	}
}

func (c *Confirmations) Consume(_ context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call, sha string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.rows[call.ConfirmationID]
	switch {
	case r == nil || r.tool != t.Name || r.sha != sha || r.b.RunID != b.RunID || r.b.UserID != b.UserID || r.b.Document.PageID != b.Document.PageID || r.requestID != call.RequestID:
		return craftagent.Refuse(craftagent.ReasonConfirmInvalid, nil)
	case r.state == "pending":
		return craftagent.Refuse(craftagent.ReasonConfirmPending, nil)
	case r.state == "declined":
		return craftagent.Refuse(craftagent.ReasonConfirmDeclined, nil)
	}
	r.state = "used"
	return nil
}
