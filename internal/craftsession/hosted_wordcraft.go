package craftsession

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
)

const wordCraftReadRoot = "--automation-read-root"

func openHostedWordCraft(ctx context.Context, worker *craftengine.Worker, path string) error {
	if err := worker.Notify(ctx, "notifications/initialized"); err != nil {
		return ErrLost
	}
	return wordCraftMCPTool(ctx, worker, "open_document", map[string]string{"path": path})
}

func wordCraftMCPTool(ctx context.Context, worker *craftengine.Worker, name string, arguments any) error {
	raw, err := worker.Call(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments})
	var opened struct {
		IsError *bool             `json:"isError"`
		Content []json.RawMessage `json:"content"`
	}
	if err != nil || json.Unmarshal(raw, &opened) != nil || opened.IsError == nil || *opened.IsError || len(opened.Content) == 0 {
		return ErrLost
	}
	return nil
}

// AcquireHostedWordCraftReader shares readers only for the same immutable, authorized base.
func (m *Manager) AcquireHostedWordCraftReader(ctx context.Context, key HostedDocumentKey, load func() ([]byte, error)) (*Session, func(), error) {
	sessionKey, ok := key.sessionKey()
	if !m.cfg.HostedWordcraft || !ok {
		return nil, nil, ErrInvalid
	}
	if !m.hostedGate.TryRLock() {
		return nil, nil, ErrBusy
	}
	session, release, err := m.Acquire(ctx, "word-reader:"+sessionKey, load)
	if err != nil {
		m.hostedGate.RUnlock()
		return nil, nil, err
	}
	return session, sync.OnceFunc(func() {
		release()
		m.hostedGate.RUnlock()
	}), nil
}

// HostedWordCraftRead calls only document reads and supplies no upstream document selector.
func (s *Session) HostedWordCraftRead(ctx context.Context, name string) (json.RawMessage, error) {
	if !s.hostedWordCraft || (name != "get_text" && name != "inspect_document") {
		return nil, ErrRefused
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken.Load() {
		return nil, ErrDiscarded
	}
	s.last = time.Now()
	raw, err := s.w.Call(ctx, "tools/call", map[string]any{"name": name, "arguments": struct{}{}})
	if err != nil || len(raw) > maxHostedResult || !json.Valid(raw) {
		s.Close()
		return nil, ErrLost
	}
	return raw, nil
}
