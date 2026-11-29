package craftsession

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

const HostedGridcraftProfile = "gridcraft-hosted-v1"

const maxHostedArguments = 8 << 20
const maxHostedResult = 16 << 20

// HostedDocumentKey identifies the caller-authorized, immutable document base.
type HostedDocumentKey struct {
	WorkspaceID string
	PageID      string
	Version     int64
	EnginePin   string
}

// HostedWorkbookKey identifies a GridCraft document base.
type HostedWorkbookKey = HostedDocumentKey

func (key HostedDocumentKey) sessionKey() (string, bool) {
	if key.WorkspaceID == "" || key.PageID == "" || key.Version < 1 || key.EnginePin == "" {
		return "", false
	}
	encoded, err := json.Marshal(key)
	return string(encoded), err == nil
}

// AcquireHostedReader shares only readers of the same document and version.
func (m *Manager) AcquireHostedReader(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error)) (*Session, func(), error) {
	sessionKey, ok := key.sessionKey()
	if !m.cfg.HostedGridcraft || !ok {
		return nil, nil, ErrInvalid
	}
	if !m.hostedGate.TryRLock() {
		return nil, nil, ErrBusy
	}
	session, release, err := m.Acquire(ctx, "reader:"+sessionKey, load)
	if err != nil {
		m.hostedGate.RUnlock()
		return nil, nil, err
	}
	return session, sync.OnceFunc(func() {
		release()
		m.hostedGate.RUnlock()
	}), nil
}

// ReserveHostedExclusive drains idle hosted workers and excludes new hosted
// operations until release. It refuses an active operation without closing it.
func (m *Manager) ReserveHostedExclusive() (release func(), err error) {
	if !m.cfg.HostedGridcraft && !m.cfg.HostedWordcraft {
		return nil, ErrInvalid
	}
	if !m.hostedGate.TryLock() {
		return nil, ErrBusy
	}
	// Admission through another manager can also drain these workers. Serialize
	// their exit so admission cannot overlook a worker already removed.
	if b := m.cfg.WorkerBudget; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	m.closeIdle()
	return sync.OnceFunc(m.hostedGate.Unlock), nil
}

// OpenHostedWrite reserves an exclusive worker for one invocation and waits
// for it to exit before admitting another hosted operation.
func (m *Manager) OpenHostedWrite(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error)) (*Session, func(), error) {
	sessionKey, ok := key.sessionKey()
	if !ok {
		return nil, nil, ErrInvalid
	}
	releaseExclusive, err := m.ReserveHostedExclusive()
	if err != nil {
		return nil, nil, err
	}
	session, release, err := m.Acquire(ctx, "writer:"+sessionKey, load)
	if err != nil {
		releaseExclusive()
		return nil, nil, err
	}
	session.hostedWritable = true
	return session, sync.OnceFunc(func() {
		session.Close()
		release()
		releaseExclusive()
	}), nil
}

// HostedCall uses the private RPC channel of a GridCraft session. The caller
// binds the session to an authorized version and owns any write transaction.
func (s *Session) HostedCall(ctx context.Context, method string, args any) (json.RawMessage, error) {
	switch method {
	case "crewship.apply":
		if !s.hostedWritable {
			return nil, ErrRefused
		}
		return s.callHosted(ctx, method, args, maxHostedResult)
	case "crewship.info", "crewship.catalog", "crewship.read", "crewship.resource", "crewship.prepare":
		return s.callHosted(ctx, method, args, maxHostedResult)
	default:
		return nil, ErrRefused
	}
}

func (s *Session) callHosted(ctx context.Context, method string, args any, maxResult int) (json.RawMessage, error) {
	if !s.hosted {
		return nil, ErrRefused
	}
	payload, err := json.Marshal(args)
	if err != nil || len(payload) > maxHostedArguments {
		return nil, ErrRefused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken.Load() {
		return nil, ErrDiscarded
	}
	s.last = time.Now()
	res, err := s.w.Call(ctx, method, json.RawMessage(payload))
	if err != nil || len(res) > maxResult || !json.Valid(res) {
		s.Close()
		return nil, ErrLost
	}
	return res, nil
}

func (s *Session) hostedWorkbookSnapshot(ctx context.Context) (json.RawMessage, error) {
	raw, err := s.callHosted(ctx, "crewship.snapshot", struct{}{}, maxToolAnswer)
	if err != nil {
		return nil, err
	}
	var reply struct {
		OK       bool            `json:"ok"`
		Reason   string          `json:"reason"`
		Parts    json.RawMessage `json:"parts"`
		Snapshot json.RawMessage `json:"snapshot"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return nil, ErrInvalidOutput
	}
	if reply.OK && len(reply.Snapshot) != 0 && reply.Reason == "" && len(reply.Parts) == 0 {
		return reply.Snapshot, nil
	}
	if !reply.OK && reply.Reason == "fidelity_loss" && len(reply.Snapshot) == 0 {
		if parts, ok := fidelityParts([]byte(`{"parts":` + string(reply.Parts) + `}`)); ok && len(parts) != 0 {
			return nil, &FidelityLossError{Parts: parts}
		}
	}
	if !reply.OK && reply.Reason != "" && reply.Reason != "fidelity_loss" && len(reply.Snapshot) == 0 {
		return nil, ErrRefused
	}
	return nil, ErrInvalidOutput
}

// hostedReadTool extracts the same typed value as the workbook's ordinary
// range/cell API, through the restricted hosted read profile.
func (s *Session) hostedReadTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error) {
	raw, err := s.HostedCall(ctx, "crewship.read", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, err
	}
	var reply struct {
		OK     bool `json:"ok"`
		Result struct {
			IsError *bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &reply) != nil || !reply.OK || reply.Result.IsError == nil || *reply.Result.IsError ||
		len(reply.Result.Content) != 1 || reply.Result.Content[0].Type != "text" || !json.Valid([]byte(reply.Result.Content[0].Text)) {
		return nil, ErrRefused
	}
	return json.RawMessage(reply.Result.Content[0].Text), nil
}
