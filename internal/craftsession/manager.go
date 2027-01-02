package craftsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftengine"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// ErrBusy means every session slot is in use and none can be given up. An
// operation that waits for one (WaitForSlot) gets it only after its wait.
var ErrBusy = errors.New("craftsession: all sessions are busy")

// Launcher starts an engine worker that sees dir as its working directory and
// runs engineArgs (for example "mcp", "--in", "/work/doc.json").
type Launcher func(ctx context.Context, dir string, engineArgs []string) (*craftengine.Worker, error)

// Config bounds a Manager.
type Config struct {
	Launch Launcher
	// WorkerBudget limits all participating managers to one resident worker.
	WorkerBudget *WorkerBudget
	// HostedGridcraft selects the restricted GridCraft workbook RPC profile.
	HostedGridcraft bool
	// HostedGridcraftStructural adds the profile's structural tools (variant C2): official
	// commands whose change the engine's preserving writer saves in place (charts, column
	// widths, row heights). The engine lists only those; it needs a build with the profile.
	HostedGridcraftStructural bool
	// TempRoot holds one private directory per open document ("" uses the system temp directory).
	TempRoot string
	// MaxSessions caps open documents at once (default 2). A document held
	// open costs RSS: about 0.4 GiB for 200 000 cells, 2.3 GiB measured for a
	// real 235 000 cell workbook with 95 000 formulas, more while it serialises.
	MaxSessions int
	// IdleTTL closes a session nobody used (default 10 min).
	IdleTTL time.Duration
	// InputPolicy gates every cell the sessions write (default: plain values
	// only, no formulas).
	InputPolicy InputPolicy
	// MaxSnapshots caps snapshots running at once (default 1): the engine's
	// memory peaks to several times the held size while it serialises.
	MaxSnapshots int
	// OpenTimeout bounds loading a document into the engine (default 3 min).
	OpenTimeout time.Duration
	// OpenSavedValues opens a document that this server's engine wrote after recalculating
	// (see computedDocuments) with the values it holds instead of recalculating it (engine
	// option mcp --saved-values; off for an engine without it).
	OpenSavedValues bool
}

// Manager keeps at most MaxSessions documents open, one session per key.
type Manager struct {
	cfg        Config
	hostedGate sync.RWMutex
	queue      slotQueue // see slots
	mu         sync.Mutex
	open       map[string]*entry
	closed     bool
	acquiring  sync.WaitGroup
	lifetime   context.Context
	cancel     context.CancelFunc
	// computed holds the SHA-256 of documents this manager's engine wrote with every value
	// recalculated (oldest first, at most maxComputed); only those open with saved values.
	computed []([32]byte)
	snap     chan struct{}
	stop     chan struct{}
	wg       sync.WaitGroup
}

type entry struct {
	key   string
	ready chan struct{} // closed when opening ended
	sess  *Session
	err   error
	refs  int
}

// NewManager starts the idle reaper.
func NewManager(cfg Config) *Manager {
	if cfg.WorkerBudget != nil {
		cfg.MaxSessions = 1
	} else if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = 2
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 10 * time.Minute
	}
	if cfg.OpenTimeout <= 0 {
		cfg.OpenTimeout = 3 * time.Minute
	}
	if cfg.MaxSnapshots <= 0 {
		cfg.MaxSnapshots = 1
	}
	lifetime, cancel := context.WithCancel(context.Background())
	m := &Manager{cfg: cfg, open: map[string]*entry{}, snap: make(chan struct{}, cfg.MaxSnapshots), stop: make(chan struct{}), lifetime: lifetime, cancel: cancel}
	m.wg.Add(1)
	go m.reap()
	return m
}

// Acquire returns the open session for key, opening it from load() when there
// is none or the engine died. The caller must call release when done; a session
// in use is never closed to make room. load returns the last SAVED version of
// the document, so a lost session never loses anything saved.
func (m *Manager) Acquire(ctx context.Context, key string, load func() ([]byte, error)) (*Session, func(), error) {
	if m.cfg.HostedGridcraft {
		return nil, nil, ErrRefused
	}
	var session *Session
	var release func()
	err := m.inTurn(ctx, func(ctx context.Context) (err error) {
		session, release, err = m.acquireManaged(ctx, key, load)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return session, release, nil
}

func (m *Manager) acquireManaged(ctx context.Context, key string, load func() ([]byte, error)) (*Session, func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, ErrLost
	}
	m.acquiring.Add(1)
	m.mu.Unlock()
	defer m.acquiring.Done()
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.lifetime, cancel)
	defer stop()
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	admitRelease, err := m.cfg.WorkerBudget.acquire(m)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		admitRelease()
		return nil, nil, err
	}
	session, release, err := m.acquire(ctx, key, load)
	if err != nil {
		admitRelease()
		m.slots().freedUnlessBusy(err)
		return nil, nil, err
	}
	return session, sync.OnceFunc(func() {
		release()
		admitRelease()
		m.slots().freed()
	}), nil
}

func (m *Manager) acquire(ctx context.Context, key string, load func() ([]byte, error)) (s *Session, release func(), err error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		m.mu.Lock()
		var evicted *Session
		e := m.open[key]
		if e != nil {
			select {
			case <-e.ready:
				if e.err == nil && e.sess.Alive() {
					e.refs++
					m.mu.Unlock()
					release := m.releaser(e)
					if err := slotTurnOf(ctx).admitted(ctx); err != nil {
						release()
						return nil, nil, err
					}
					return e.sess, release, nil
				}
				delete(m.open, key)
				if m.cfg.WorkerBudget != nil {
					// A broken session might still be terminating. Publish
					// the opening entry below before waiting for its exit.
					evicted = e.sess
				}
			default:
				// somebody else is opening it: wait, then re-check
				m.mu.Unlock()
				if turn := slotTurnOf(ctx); turn != nil {
					turn.waited = true
					turn.leave()
				}
				select {
				case <-e.ready:
					continue
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			}
		}
		if len(m.open) >= m.cfg.MaxSessions {
			evicted = m.evictOneLocked()
			if evicted == nil {
				m.mu.Unlock()
				return nil, nil, ErrBusy
			}
		}
		e = &entry{key: key, ready: make(chan struct{}), refs: 1}
		m.open[key] = e
		m.mu.Unlock()
		if evicted != nil {
			if m.cfg.HostedGridcraft || m.cfg.WorkerBudget != nil {
				evicted.Close()
			} else {
				go evicted.Close()
			}
		}

		var sess *Session
		openErr := slotTurnOf(ctx).admitted(ctx)
		if openErr == nil {
			sess, openErr = m.openSession(ctx, key, load)
		}
		m.mu.Lock()
		e.sess, e.err = sess, openErr
		if openErr != nil {
			delete(m.open, key)
		}
		close(e.ready)
		m.mu.Unlock()
		if openErr != nil {
			return nil, nil, openErr
		}
		return sess, m.releaser(e), nil
	}
}

func (m *Manager) releaser(e *entry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			e.refs--
			m.mu.Unlock()
		})
	}
}

// evictOneLocked removes the least recently used session nobody holds.
func (m *Manager) evictOneLocked() *Session {
	var victim *entry
	for _, e := range m.open {
		select {
		case <-e.ready:
		default:
			continue
		}
		if e.refs > 0 || e.err != nil || e.sess == nil {
			continue
		}
		if victim == nil || e.sess.LastUsed().Before(victim.sess.LastUsed()) {
			victim = e
		}
	}
	if victim == nil {
		return nil
	}
	delete(m.open, victim.key)
	return victim.sess
}

func (m *Manager) openSession(ctx context.Context, key string, load func() ([]byte, error)) (*Session, error) {
	doc, err := load()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(m.cfg.TempRoot, "craft-session-")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Default().Error("Sheet session directory could not be removed", "error", err)
		}
	}
	// A Sheet kept as its workbook file opens as that file; anything else is the native document.
	format, name := "", "doc.json"
	if f, ferr := mooring.DetectWorkbook(doc); ferr == nil && (f == "xlsx" || f == "xlsm") {
		format, name = f, "doc."+f
	}
	if m.cfg.HostedGridcraft && format == "" {
		cleanup()
		return nil, ErrRefused
	}
	if err = os.WriteFile(filepath.Join(dir, name), doc, 0o600); err != nil {
		cleanup()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, m.cfg.OpenTimeout)
	defer cancel()
	args := []string{"mcp", "--in", craftengine.GuestRoot + "/" + name}
	if m.cfg.HostedGridcraft {
		args = append(args, "--crewship-hosted")
		if m.cfg.HostedGridcraftStructural {
			args = append(args, "--crewship-structural")
		}
	}
	saved := format == "" && m.cfg.OpenSavedValues && m.isComputed(doc)
	if saved {
		args = append(args, "--saved-values")
	}
	sum := sha256.Sum256(doc)
	m.mu.Lock()
	known := len(m.computed)
	m.mu.Unlock()
	slog.Default().Info("Sheet session opens", "doc_sha256", hex.EncodeToString(sum[:4]), "bytes", len(doc), "saved_values", saved, "option", m.cfg.OpenSavedValues, "computed_known", known)
	w, err := m.cfg.Launch(ctx, dir, args)
	if err != nil {
		cleanup()
		return nil, err
	}
	// The engine opens the document while answering the first request.
	if _, err = w.Call(ctx, "initialize", map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "crewship", "version": "1"}}); err != nil {
		w.Kill()
		_ = w.Close()
		cleanup()
		return nil, ErrLost
	}
	if m.cfg.HostedGridcraft {
		var info struct {
			Profile string `json:"profile"`
		}
		raw, callErr := w.Call(ctx, "crewship.info", map[string]any{})
		if callErr != nil || json.Unmarshal(raw, &info) != nil || info.Profile != HostedGridcraftProfile {
			w.Kill()
			_ = w.Close()
			cleanup()
			return nil, ErrLost
		}
	}
	var sess *Session
	sess = newSession(w, func() {
		cleanup()
		m.forget(sess.Key())
	}, m.cfg.InputPolicy, m.snap)
	sess.format = format
	sess.hosted = m.cfg.HostedGridcraft
	sess.openedDigest = sum
	if format == "" {
		sess.computed = m.Computed
	}
	sess.rekey(key)
	return sess, nil
}

// Retain files the engine under the hash of the snapshot it now holds.
// If a different engine already has that hash, the edited engine is removed
// from the old key before closing it, so an old-version read opens its bytes.
func (m *Manager) Retain(session *Session, newKey string) {
	m.mu.Lock()
	oldKey := session.Key()
	e := m.open[oldKey]
	if e != nil && e.sess == session && session.Alive() {
		if oldKey == newKey {
			m.mu.Unlock()
			return
		}
		delete(m.open, oldKey)
		if m.open[newKey] == nil {
			e.key = newKey
			m.open[newKey] = e
			session.rekey(newKey)
			m.mu.Unlock()
			return
		}
	}
	session.broken.Store(true)
	m.mu.Unlock()
	session.Close()
}

// forget drops a closed session from the table.
func (m *Manager) forget(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.open[key]; e != nil && e.sess != nil && !e.sess.Alive() {
		delete(m.open, key)
	}
}

func (m *Manager) reap() {
	defer m.wg.Done()
	tick := time.NewTicker(m.cfg.IdleTTL / 4)
	defer tick.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tick.C:
			m.reapIdle()
		}
	}
}

func (m *Manager) reapIdle() {
	if m.cfg.HostedGridcraft {
		if !m.hostedGate.TryRLock() {
			return
		}
		defer m.hostedGate.RUnlock()
	}
	if b := m.cfg.WorkerBudget; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		// A caller may have reserved the worker and not yet entered
		// m.acquire. Keep the entry visible until that reservation ends.
		if b.managers[m] > 0 {
			return
		}
	}
	m.mu.Lock()
	var idle []*Session
	for k, e := range m.open {
		select {
		case <-e.ready:
		default:
			continue
		}
		if e.err == nil && e.sess != nil && (!e.sess.Alive() || (e.refs == 0 && time.Since(e.sess.LastUsed()) > m.cfg.IdleTTL)) {
			idle = append(idle, e.sess)
			delete(m.open, k)
		}
	}
	m.mu.Unlock()
	for _, s := range idle {
		s.Close()
	}
}

// Len is the number of open (or opening) sessions.
func (m *Manager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.open)
}

// Close ends every session.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.cancel()
	close(m.stop)
	m.wg.Wait()
	m.acquiring.Wait()
	if b := m.cfg.WorkerBudget; b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.managers, m)
	}
	m.mu.Lock()
	var all []*Session
	for k, e := range m.open {
		if e.sess != nil {
			all = append(all, e.sess)
		}
		delete(m.open, k)
	}
	m.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
}

// maxComputed bounds the documents a manager remembers as computed by its own engine.
const maxComputed = 256

// Computed records doc as written by this server's engine with every value recalculated: an
// import (the engine recalculated the workbook when it opened it) or a snapshot taken in
// automatic calculation. A later open of exactly these bytes keeps their values (OpenSavedValues)
// instead of recalculating them. What a restart forgets is recalculated again.
func (m *Manager) Computed(doc []byte) {
	sum := sha256.Sum256(doc)
	slog.Default().Info("Sheet document recorded as computed", "doc_sha256", hex.EncodeToString(sum[:4]), "bytes", len(doc), "option", m.cfg.OpenSavedValues)
	if !m.cfg.OpenSavedValues {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.Contains(m.computed, sum) {
		return
	}
	if len(m.computed) >= maxComputed {
		m.computed = m.computed[1:]
	}
	m.computed = append(m.computed, sum)
}

// IsComputed reports whether doc is exactly a document this manager recorded as computed by its
// engine (Computed), e.g. for the validator to skip recalculating it (NativeCLIValidator.Trusted).
func (m *Manager) IsComputed(doc []byte) bool { return m.cfg.OpenSavedValues && m.isComputed(doc) }

func (m *Manager) isComputed(doc []byte) bool {
	sum := sha256.Sum256(doc)
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Contains(m.computed, sum)
}
