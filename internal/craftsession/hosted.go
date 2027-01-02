package craftsession

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"
)

const HostedGridcraftProfile = "gridcraft-hosted-v1"

const maxHostedArguments = 8 << 20
const maxHostedResult = 16 << 20

// HostedWorkbookKey identifies the caller-authorized, immutable workbook base.
type HostedWorkbookKey struct {
	WorkspaceID string
	PageID      string
	Version     int64
	EnginePin   string
}

func (key HostedWorkbookKey) sessionKey() (string, bool) {
	if key.WorkspaceID == "" || key.PageID == "" || key.Version < 1 || key.EnginePin == "" {
		return "", false
	}
	encoded, err := json.Marshal(key)
	return string(encoded), err == nil
}

// HostedReader grants access only for the lifetime of one read borrow.
type HostedReader struct{ borrow *hostedReadBorrow }

type hostedReadBorrow struct {
	mu      sync.Mutex
	session *Session
}

func (r HostedReader) HostedCall(ctx context.Context, method string, args any) (json.RawMessage, error) {
	r.borrow.mu.Lock()
	defer r.borrow.mu.Unlock()
	if r.borrow.session == nil {
		return nil, ErrDiscarded
	}
	return r.borrow.session.HostedCall(ctx, method, args)
}

func (r HostedReader) ReadRangeWith(ctx context.Context, rng string, options ReadOptions) (*Values, error) {
	r.borrow.mu.Lock()
	defer r.borrow.mu.Unlock()
	if r.borrow.session == nil {
		return nil, ErrDiscarded
	}
	return r.borrow.session.ReadRangeWith(ctx, rng, options)
}

func (r HostedReader) GetCell(ctx context.Context, cell string) (*Cell, error) {
	r.borrow.mu.Lock()
	defer r.borrow.mu.Unlock()
	if r.borrow.session == nil {
		return nil, ErrDiscarded
	}
	return r.borrow.session.GetCell(ctx, cell)
}

func (r HostedReader) Alive() bool {
	r.borrow.mu.Lock()
	defer r.borrow.mu.Unlock()
	return r.borrow.session != nil && r.borrow.session.Alive()
}

// AcquireHostedReader shares only readers of the same document and version.
// Releasing a borrow revokes its handle before another call can take the worker.
func (m *Manager) AcquireHostedReader(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error)) (*HostedReader, func(), error) {
	sessionKey, ok := key.sessionKey()
	if !m.cfg.HostedGridcraft || !ok {
		return nil, nil, ErrInvalid
	}
	var reader *HostedReader
	var release func()
	err := m.inTurn(ctx, func(ctx context.Context) (err error) {
		reader, release, err = m.acquireHostedReader(ctx, sessionKey, load)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return reader, release, nil
}

func (m *Manager) acquireHostedReader(ctx context.Context, sessionKey string, load func() ([]byte, error)) (*HostedReader, func(), error) {
	if !m.hostedGate.TryRLock() {
		return nil, nil, ErrBusy
	}
	session, release, err := m.acquireManaged(ctx, "reader:"+sessionKey, load)
	if err != nil {
		m.hostedGate.RUnlock()
		m.slots().freedUnlessBusy(err)
		return nil, nil, err
	}
	reader := &HostedReader{borrow: &hostedReadBorrow{session: session}}
	return reader, sync.OnceFunc(func() {
		reader.borrow.mu.Lock()
		reader.borrow.session = nil
		reader.borrow.mu.Unlock()
		release()
		m.hostedGate.RUnlock()
		m.slots().freed()
	}), nil
}

// ReserveHostedExclusive drains idle hosted workers and excludes new hosted
// operations until release. It refuses an active operation without closing it.
func (m *Manager) ReserveHostedExclusive() (release func(), err error) {
	return m.ReserveHostedExclusiveWithin(context.Background())
}

// ReserveHostedExclusiveWithin waits for the active operation to end as
// WaitForSlot(ctx) asks. What the holder runs next takes WithReservation.
func (m *Manager) ReserveHostedExclusiveWithin(ctx context.Context) (release func(), err error) {
	err = m.inTurn(ctx, func(ctx context.Context) (err error) {
		if release, err = m.takeHostedGate(); err != nil {
			return err
		}
		if err = slotTurnOf(ctx).admitted(ctx); err != nil {
			release()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	m.drainHostedIdle("", [sha256.Size]byte{})
	return release, nil
}

func (m *Manager) lockHostedGate() error {
	if !m.cfg.HostedGridcraft {
		return ErrInvalid
	}
	if !m.hostedGate.TryLock() {
		return ErrBusy
	}
	return nil
}

func (m *Manager) takeHostedGate() (func(), error) {
	if err := m.lockHostedGate(); err != nil {
		return nil, err
	}
	return sync.OnceFunc(func() {
		m.hostedGate.Unlock()
		m.slots().freed()
	}), nil
}

func (m *Manager) drainHostedIdle(keepKey string, digest [sha256.Size]byte) {
	// Peer admission must wait for workers removed here to exit.
	if b := m.cfg.WorkerBudget; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
	}
	m.closeIdleExcept(keepKey, digest)
}

// HostedWriter owns the exclusive borrow. The write capability is on this
// handle, so transferring a worker cannot upgrade any earlier reader.
type HostedWriter struct{ *Session }

func (w *HostedWriter) HostedCall(ctx context.Context, method string, args any) (json.RawMessage, error) {
	if method == "crewship.apply" {
		return w.callHosted(ctx, method, args, maxHostedResult)
	}
	return w.Session.HostedCall(ctx, method, args)
}

// OpenHostedWrite uses a fresh worker, including for Undo.
func (m *Manager) OpenHostedWrite(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error)) (*HostedWriter, func(), error) {
	return m.openHostedWrite(ctx, key, load, false)
}

// OpenHostedWriteFromRead can take over an idle reader of the exact base in a
// capped manager. The caller must freshly authorize the write, validate a
// read receipt for key, and fence the base again during publication.
func (m *Manager) OpenHostedWriteFromRead(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error)) (*HostedWriter, func(), error) {
	return m.openHostedWrite(ctx, key, load, true)
}

func (m *Manager) openHostedWrite(ctx context.Context, key HostedWorkbookKey, load func() ([]byte, error), reuseRead bool) (*HostedWriter, func(), error) {
	sessionKey, ok := key.sessionKey()
	if !ok {
		return nil, nil, ErrInvalid
	}
	var writer *HostedWriter
	var release func()
	err := m.inTurn(ctx, func(ctx context.Context) (err error) {
		writer, release, err = m.tryHostedWrite(ctx, sessionKey, load, reuseRead)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return writer, release, nil
}

func (m *Manager) tryHostedWrite(ctx context.Context, sessionKey string, load func() ([]byte, error), reuseRead bool) (*HostedWriter, func(), error) {
	if err := m.lockHostedGate(); err != nil {
		return nil, nil, err
	}
	refused := func(err error) (*HostedWriter, func(), error) {
		m.hostedGate.Unlock()
		m.slots().freedUnlessBusy(err)
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return refused(err)
	}
	base, err := load()
	if err != nil {
		return refused(err)
	}
	keepKey, openKey := "", "writer:"+sessionKey
	if reuseRead && m.cfg.WorkerBudget != nil {
		keepKey = "reader:" + sessionKey
		openKey = keepKey
	}
	m.drainHostedIdle(keepKey, sha256.Sum256(base))
	session, release, err := m.acquireManaged(ctx, openKey, func() ([]byte, error) { return base, nil })
	if err != nil {
		return refused(err)
	}
	return &HostedWriter{Session: session}, sync.OnceFunc(func() {
		// The worker exits before releasing the cap, even after partial mutation.
		session.Close()
		release()
		m.hostedGate.Unlock()
		m.slots().freed()
	}), nil
}

// HostedCall invokes a read or plan RPC on a hosted session. Mutation requires
// the exclusive HostedWriter handle.
func (s *Session) HostedCall(ctx context.Context, method string, args any) (json.RawMessage, error) {
	switch method {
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

func (s *Session) hostedWorkbookSnapshot(ctx context.Context) (*workbookSnapshot, error) {
	raw, err := s.callHosted(ctx, "crewship.snapshot", struct{}{}, maxWorkbookAnswer)
	if err != nil {
		return nil, err
	}
	var reply struct {
		OK       bool              `json:"ok"`
		Reason   string            `json:"reason"`
		Parts    json.RawMessage   `json:"parts"`
		Snapshot *workbookSnapshot `json:"snapshot"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return nil, ErrInvalidOutput
	}
	if reply.OK && reply.Snapshot != nil && reply.Reason == "" && len(reply.Parts) == 0 {
		return reply.Snapshot, nil
	}
	if !reply.OK && reply.Reason == "fidelity_loss" && reply.Snapshot == nil {
		if parts, ok := fidelityParts([]byte(`{"parts":` + string(reply.Parts) + `}`)); ok && len(parts) != 0 {
			return nil, &FidelityLossError{Parts: parts}
		}
	}
	if !reply.OK && reply.Reason != "" && reply.Reason != "fidelity_loss" && reply.Snapshot == nil {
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
