package journal

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Emitter is the minimal write surface exposed to the rest of the codebase.
// Call sites depend on this interface so tests can substitute an in-memory
// recorder without touching the DB. The production implementation is
// *Writer below.
type Emitter interface {
	Emit(ctx context.Context, e Entry) (string, error)
	Flush(ctx context.Context) error
}

// Writer is the production Emitter. It buffers entries in a channel and a
// background goroutine drains the channel, batching writes up to flushSize
// rows or flushInterval, whichever comes first. The buffered+batched
// pattern keeps the hot path (agent request, tool call, LLM return) off
// the DB write lock — a single entry enqueue is a channel send plus a
// JSON marshal, which are both microsecond-scale.
//
// If the queue is full (slow DB or bursty caller) the Emit call blocks
// briefly, then falls back to a synchronous write. That fallback preserves
// durability at the cost of tail latency; it's the right trade because
// dropping journal entries silently would undermine the entire
// audit-source-of-truth contract.
// Writer fields. Flush uses an in-queue barrier sentinel (an Entry
// with flushBarrierAck set) rather than a separate channel, so the
// worker naturally processes every prior queue element before
// signalling — no race where Flush could ack while earlier entries
// were still buffered.
type Writer struct {
	db       *sql.DB
	logger   *slog.Logger
	queue    chan Entry
	wg       sync.WaitGroup
	flushN   int
	flushDur time.Duration
	closed   chan struct{}
	closeMu  sync.Mutex

	// writeMu serializes persistBatch across the batch worker and any
	// synchronous fallback (saturated queue, shutdown drain). The
	// hash-chain reads each workspace's current head then extends it; two
	// concurrent transactions could otherwise read the same head and mint
	// duplicate seq values, which the UNIQUE(workspace_id, seq) index would
	// reject — dropping an audit entry. One writer at a time keeps the
	// chain append well-defined without relying on SQLite lock timing.
	writeMu sync.Mutex

	// chainKey retains raw-key fixture compatibility. Production writers use
	// the immutable signingKeys snapshot, never signing keys stored in the DB.
	chainKey        []byte
	signingKeys     *SigningKeys
	signingKeyError error

	// notifyMu guards notifyCh, the flush-broadcast channel for Notify (see
	// below). Separate from writeMu: readers must never block on a DB write.
	notifyMu sync.Mutex
	notifyCh chan struct{}

	// commitMu guards downstream automation/notification observers and
	// read-only live-feed observers. Audit-only stops reach only readers.
	//
	// Every observer MUST be cheap and non-blocking (they run on the write
	// path) and MUST consume the slice synchronously — the backing array is
	// reused after they return.
	commitMu  sync.RWMutex
	commitObs []func([]Entry)
	readObs   []func([]Entry)

	// chainBreakMu guards the chain-break observer and its per-workspace
	// rate limit (emit_held.go).
	chainBreakMu  sync.Mutex
	chainBreakObs func(context.Context, string, error)
	chainBreakAt  map[string]time.Time
	heldRetry     time.Duration
}

// AddCommitObserver registers fn to be called after each durable commit with
// the entries that landed, excluding audit-only recovered stops. Safe to
// call at any time; observers run in
// registration order.
//
// This is additive on purpose. It was a single slot until the journal→notify
// bridge needed one too, and a second SetCommitObserver call would have
// silently unregistered the WebSocket bridge — the realtime journal feed
// would have gone quiet with nothing to indicate why.
//
// Each observer runs inline on the persist path, so it must not block or
// retain the slice past the call.
func (w *Writer) AddCommitObserver(fn func([]Entry)) {
	if fn == nil {
		return
	}
	w.commitMu.Lock()
	w.commitObs = append(w.commitObs, fn)
	w.commitMu.Unlock()
}

// AddReadObserver registers a read-only live-feed projection. Unlike outcome
// consumers registered by AddCommitObserver, readers receive audit-only stops.
// It must not launch work or send external notifications. The same synchronous,
// non-blocking slice-lifetime rules apply as for AddCommitObserver.
func (w *Writer) AddReadObserver(fn func([]Entry)) {
	if fn == nil {
		return
	}
	w.commitMu.Lock()
	w.readObs = append(w.readObs, fn)
	w.commitMu.Unlock()
}

// SetCommitObserver replaces downstream observers with fn (nil clears
// them all). Kept for tests that need a known-empty observer set; production
// wiring uses AddCommitObserver.
func (w *Writer) SetCommitObserver(fn func([]Entry)) {
	w.commitMu.Lock()
	if fn == nil {
		w.commitObs = nil
	} else {
		w.commitObs = []func([]Entry){fn}
	}
	w.commitMu.Unlock()
}

// notifyObserver hands the just-committed entries to every registered
// observer. A panic in one must never corrupt the journal write path NOR
// prevent the others from running, so each call is contained separately.
func (w *Writer) notifyObserver(committed []Entry) {
	w.commitMu.RLock()
	readers, obs := w.readObs, w.commitObs
	w.commitMu.RUnlock()
	notifyJournalObservers(readers, committed)
	// Audit-only stops wake readers, but must never dispatch automations,
	// approvals or other outcome consumers. Keep the original backing array
	// untouched: the batcher reuses it, including during poison isolation.
	for _, e := range committed {
		if e.Type == EntryRunRecoveredStop {
			ordinary := make([]Entry, 0, len(committed))
			for _, candidate := range committed {
				if candidate.Type != EntryRunRecoveredStop {
					ordinary = append(ordinary, candidate)
				}
			}
			committed = ordinary
			break
		}
	}
	notifyJournalObservers(obs, committed)
}

func notifyJournalObservers(observers []func([]Entry), entries []Entry) {
	if len(entries) == 0 {
		return
	}
	for _, fn := range observers {
		func() { defer func() { _ = recover() }(); fn(entries) }()
	}
}

// afterCommit is the single post-commit fan-out: wake the SSE Notify
// listeners AND push the committed entries to the observer. Call it at each
// site that fully commits a set of entries.
func (w *Writer) afterCommit(committed []Entry) {
	w.wakeNotify()
	w.notifyObserver(committed)
}

// Notify returns a channel that closes the next time one or more entries
// durably commit (batch write, poison-isolation retry, or the synchronous
// fallback path in Emit). Used by the journal SSE stream (#1411) to poll
// promptly on new data instead of only on a fixed tick.
//
// The returned channel is single-use: after it closes, call Notify again to
// get the next one. Safe to call from multiple goroutines — each gets its
// own handle to the same underlying broadcast.
func (w *Writer) Notify() <-chan struct{} {
	w.notifyMu.Lock()
	defer w.notifyMu.Unlock()
	return w.notifyCh
}

// wakeNotify closes the current notify channel (waking every current
// listener) and installs a fresh one for the next round. Call after a
// successful commit, never on a no-op or a fully-failed attempt — a wake
// with nothing new to see just costs the listeners a wasted poll.
func (w *Writer) wakeNotify() {
	w.notifyMu.Lock()
	old := w.notifyCh
	w.notifyCh = make(chan struct{})
	w.notifyMu.Unlock()
	close(old)
}

// DB exposes the underlying *sql.DB for callers that need to run a
// scoped lookup before emitting (e.g. resolving a workspace from a
// crew_id when the hot path doesn't carry it). Read-only intent —
// callers must not run schema changes through this handle.
func (w *Writer) DB() *sql.DB {
	if w == nil {
		return nil
	}
	return w.db
}

// LookupWorkspaceForCrew returns the workspace_id that owns the given
// crew. Used by emit-side helpers (file watcher, port scanner) that
// only know the crew on the hot path. Empty crewID or missing row
// returns "" and a nil error so callers can treat it as a soft-skip.
func LookupWorkspaceForCrew(ctx context.Context, db *sql.DB, crewID string) (string, error) {
	if db == nil || crewID == "" {
		return "", nil
	}
	var ws sql.NullString
	err := db.QueryRowContext(ctx, `SELECT workspace_id FROM crews WHERE id = ?`, crewID).Scan(&ws)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("lookup workspace for crew %q: %w", crewID, err)
	}
	return ws.String, nil
}

// WriterOptions tunes the batcher. Zero values pick sensible defaults.
type WriterOptions struct {
	QueueSize     int           // buffered channel capacity (default 1024)
	FlushSize     int           // write when this many pending (default 64)
	FlushInterval time.Duration // write at least this often (default 100ms)
	// ChainKey overrides the HMAC key for the hash-chain. Nil (the
	// production default) uses SigningKeys or the configured keyring.
	// Set explicitly only in legacy-format tests that need a known key.
	ChainKey    []byte
	SigningKeys *SigningKeys
	// HeldRetryInterval is how often entries held by a broken chain tail are
	// retried (default 30s; see emit_held.go).
	HeldRetryInterval time.Duration
}

// NewWriter builds a Writer bound to db. Callers MUST call Close before
// process shutdown so buffered entries flush; Close is idempotent.
func NewWriter(db *sql.DB, logger *slog.Logger, opts WriterOptions) *Writer {
	if opts.QueueSize <= 0 {
		opts.QueueSize = 1024
	}
	if opts.FlushSize <= 0 {
		opts.FlushSize = 64
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = 100 * time.Millisecond
	}
	if logger == nil {
		logger = slog.Default()
	}
	if opts.HeldRetryInterval <= 0 {
		opts.HeldRetryInterval = defaultHeldRetryInterval
	}
	keys := opts.SigningKeys
	var keyErr error
	if keys == nil {
		if opts.ChainKey != nil {
			keys = LegacySigningKeys(opts.ChainKey)
		} else {
			keys, keyErr = LoadSigningKeysFromEnv()
		}
	}
	var chainKey []byte
	if keyErr == nil {
		_, _, chainKey, keyErr = keys.active()
	}
	w := &Writer{
		db:              db,
		logger:          logger,
		queue:           make(chan Entry, opts.QueueSize),
		flushN:          opts.FlushSize,
		flushDur:        opts.FlushInterval,
		closed:          make(chan struct{}),
		chainKey:        chainKey,
		signingKeys:     keys,
		signingKeyError: keyErr,
		notifyCh:        make(chan struct{}),
		heldRetry:       opts.HeldRetryInterval,
	}
	w.wg.Add(1)
	go w.run()
	return w
}

// SigningKeySnapshot supplies the same immutable boot keys to request audits.
func (w *Writer) SigningKeySnapshot() (*SigningKeys, error) { return w.signingKeys, w.signingKeyError }

// Emit queues the entry for asynchronous write and returns the generated
// ID. Validation errors come back synchronously. If the queue is saturated
// the write degrades to synchronous so callers still get back-pressure
// rather than silently losing events.
func (w *Writer) Emit(ctx context.Context, e Entry) (string, error) {
	e, err := prepareEntry(ctx, e)
	if err != nil {
		return "", err
	}

	select {
	case <-w.closed:
		// Writer is shutting down; persist inline so we don't drop the entry.
		perr := w.persistOne(ctx, e)
		if perr == nil {
			w.afterCommit([]Entry{e})
		}
		return e.ID, perr
	default:
	}

	select {
	case w.queue <- e:
		return e.ID, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(25 * time.Millisecond):
		// Fall back to a synchronous write so durability trumps latency.
		w.logger.Warn("journal queue saturated, writing synchronously",
			"entry_type", e.Type, "workspace_id", e.WorkspaceID)
		perr := w.persistOne(ctx, e)
		if perr == nil {
			w.afterCommit([]Entry{e})
		}
		return e.ID, perr
	}
}

// prepareEntry runs the validation + defaulting prologue every write path
// shares: validate, mint an id, stamp the timestamp, and inherit trace /
// mission context from ctx when the caller left them unset.
//
// Extracted from Emit so EmitSync (emit_sync.go) cannot drift from it. The
// two paths differ ONLY in how the prepared entry reaches disk — batched vs.
// inline — and a divergence in the prologue would mean an audit-critical
// synchronous entry lands with a different shape than the same entry emitted
// asynchronously.
func prepareEntry(ctx context.Context, e Entry) (Entry, error) {
	if err := e.Validate(); err != nil {
		return Entry{}, err
	}
	if e.ID == "" {
		e.ID = newID()
	}
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	}
	// Extract trace context if caller didn't set it explicitly. Run-id
	// (set via WithRunID) wins over OTel trace context: a journal entry
	// belonging to an agent run must share trace_id == run.id so the
	// Runs aggregation view (GROUP BY trace_id) finds it. We still let
	// OTel populate the SpanID so span hierarchy survives.
	if e.TraceID == "" {
		if rid := RunIDFromContext(ctx); rid != "" {
			e.TraceID = rid
		}
	}
	// Default mission_id from ctx (set via WithMission) when the caller
	// didn't set it explicitly. ONLY a non-empty ctx value is applied: an
	// explicit Entry.MissionID wins, and a chat-only run (no mission on ctx)
	// keeps mission_id empty so nullable() persists NULL and the missions FK
	// is never tripped.
	if e.MissionID == "" {
		if mid := MissionFromContext(ctx); mid != "" {
			e.MissionID = mid
		}
	}
	if key, origin := routineChatFromContext(ctx); origin != "" {
		payload := make(map[string]any, len(e.Payload)+1)
		for k, v := range e.Payload {
			payload[k] = v
		}
		payload[key] = origin
		e.Payload = payload
	}
	if e.TraceID == "" || e.SpanID == "" {
		if t, s, ok := traceFromContext(ctx); ok {
			if e.TraceID == "" {
				e.TraceID = t
			}
			if e.SpanID == "" {
				e.SpanID = s
			}
		}
	}
	return e, nil
}

// Flush forces pending entries to disk and waits for the drain to
// complete. The barrier travels through the same entry queue (wrapped
// in an Entry with a special sentinel marker on the run loop), so the
// worker naturally processes every prior entry before it reaches the
// flush marker and closes req.ack. Without the in-queue barrier an
// earlier implementation could close ack after only the current batch
// was drained — entries still buffered in w.queue would still be
// pending and "all emits so far are durable" was a lie.
func (w *Writer) Flush(ctx context.Context) error {
	ack := make(chan struct{})
	barrier := Entry{flushBarrierAck: ack}

	select {
	case w.queue <- barrier:
	case <-ctx.Done():
		return ctx.Err()
	case <-w.closed:
		// Writer already stopped; whatever was queued has either been
		// drained or written inline via persistOne, so nothing to do.
		return nil
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-w.closed:
		// Closed while the barrier was in flight. The first select can
		// win the queue send even when w.closed is already closed (select
		// picks randomly among ready cases), and after the worker exits
		// nobody will ever ack — without this case the caller hangs
		// forever. The shutdown drain persisted everything buffered
		// before the barrier, so the durability promise holds.
		return nil
	}
}

// Close stops the writer goroutine and flushes remaining entries. Safe to
// call multiple times.
// Close signals the worker goroutine to drain and exit. Does NOT close
// w.queue — a concurrent Emit that already passed the `<-w.closed` check
// but hasn't reached `w.queue <- e` would panic with send-on-closed-
// channel. The worker treats `<-w.closed` as "drain and return", and
// anything queued after the close signal is still drainable because
// the channel stays open; any Emit arriving after the signal takes the
// inline persistOne path via the `case <-w.closed:` branch in Emit.
func (w *Writer) Close() error {
	w.closeMu.Lock()
	select {
	case <-w.closed:
		w.closeMu.Unlock()
		return nil
	default:
		close(w.closed)
	}
	w.closeMu.Unlock()
	w.wg.Wait()
	return nil
}

func (w *Writer) run() {
	defer w.wg.Done()
	batch := make([]Entry, 0, w.flushN)
	ticker := time.NewTicker(w.flushDur)
	defer ticker.Stop()

	// Exponential backoff for failed persist attempts. The journal is
	// the canonical audit stream — dropping entries on a transient DB
	// error would violate the core contract. Instead we keep the
	// batch and retry next tick, with an upper bound on the batch
	// size so a long DB outage doesn't grow the buffer unboundedly
	// (at that point we start logging and dropping oldest).
	const maxBatchRetryBytes = 64 * 1024 * 1024 // ~64 MB of buffered entries
	var persistFailures int
	// held: entries a broken chain tail refused (emit_held.go). Retried on
	// the ticker, never dropped as poison; lost only at shutdown or past cap.
	var held []Entry
	lastHeldRetry := time.Now()
	defer func() {
		if len(held) > 0 {
			w.logger.Error("journal entries held by a broken audit chain were not written before shutdown", "n", len(held))
		}
	}()
	retry := func() {
		if len(held) == 0 || time.Since(lastHeldRetry) < w.heldRetry {
			return
		}
		lastHeldRetry = time.Now()
		var committed []Entry
		held, committed = w.retryHeld(held)
		if len(committed) > 0 {
			w.afterCommit(committed)
		}
	}
	drain := func() {
		if len(batch) == 0 {
			return
		}
		// A repaired tail can accept appends before the held retry tick.
		// Queue fresh background entries behind that workspace's older held
		// entries instead of letting them overtake the backlog.
		if len(held) > 0 {
			blocked := make(map[string]bool)
			for _, e := range held {
				blocked[e.WorkspaceID] = true
			}
			var waiting []Entry
			ready := batch[:0]
			for _, e := range batch {
				if blocked[e.WorkspaceID] {
					waiting = append(waiting, e)
				} else {
					ready = append(ready, e)
				}
			}
			held = w.hold(held, waiting)
			batch = ready
			if len(batch) == 0 {
				return
			}
		}
		err := w.persistBatch(context.Background(), batch)
		if err == nil {
			persistFailures = 0
			// Capture before the reslice reuses the backing array — afterCommit
			// consumes the slice synchronously, so no copy is needed.
			committed := batch
			batch = batch[:0]
			w.afterCommit(committed)
			return
		}
		// A permanent error (constraint violation, un-marshalable payload)
		// will fail identically on every retry. Because the batch commits
		// as ONE transaction, a single poison entry rolls back — and thus
		// blocks — every other entry in the batch, forever: the retry loop
		// then spams an ERROR each tick and never drains, wedging the whole
		// audit stream and filling the disk. Isolate the poison by retrying
		// entry-by-entry: the good rows commit, and only the row(s) that
		// fail permanently are dropped (loudly, with identity). Transient
		// failures (DB locked/busy) fall through to the retain-and-retry
		// path below unchanged, so the durability contract still holds for
		// recoverable outages.
		if isPermanentDBError(err) {
			var kept, committed, suspects []Entry
			dropped := 0
			// One workspace at a time first: a broken chain tail refuses its
			// whole workspace (held, not dropped) without blocking the others.
			for _, group := range groupByWorkspace(batch) {
				gerr := w.persistBatch(context.Background(), group)
				switch {
				case gerr == nil:
					committed = append(committed, group...)
				case isChainAdmissionError(gerr):
					held = w.hold(held, group)
				case isPermanentDBError(gerr):
					suspects = append(suspects, group...)
				default:
					kept = append(kept, group...)
				}
			}
			for _, e := range suspects {
				perr := w.persistOne(context.Background(), e)
				switch {
				case perr == nil:
					committed = append(committed, e)
				case isChainAdmissionError(perr):
					held = w.hold(held, []Entry{e})
				case isPermanentDBError(perr):
					w.logger.Error("journal entry permanently rejected — dropping to unblock the stream",
						"err", perr, "entry_id", e.ID, "entry_type", e.Type,
						"workspace_id", e.WorkspaceID, "mission_id", e.MissionID)
					dropped++
				default:
					// transient for this specific entry — keep for retry
					kept = append(kept, e)
				}
			}
			// Any row that isn't in kept either committed or was dropped as
			// poison — either way, forward progress happened and durable
			// state changed, so waiting SSE listeners should re-poll. Only the
			// rows that actually committed are pushed to the observer.
			if len(kept) != len(batch) {
				w.wakeNotify()
			}
			w.notifyObserver(committed)
			batch = kept
			// Dropping the poison is forward progress: reset the failure
			// counter so a later transient blip starts its own backoff.
			if dropped > 0 {
				persistFailures = 0
			}
			return
		}

		persistFailures++
		w.logger.Error("journal batch write failed — retaining batch for retry",
			"err", err, "n", len(batch), "consecutive_failures", persistFailures)
		// Hard cap so a permanently broken DB doesn't OOM the
		// process. 64 MB worth of Entry structs is ~30k rows;
		// far beyond that we start dropping oldest with a loud
		// error so the failure is still observable.
		if estimateBatchBytes(batch) > maxBatchRetryBytes {
			w.logger.Error("journal batch exceeded retry cap — dropping oldest half",
				"n", len(batch))
			batch = batch[len(batch)/2:]
		}
	}

	for {
		select {
		case e, ok := <-w.queue:
			if !ok {
				drain()
				return
			}
			// Flush barrier: drain everything before the barrier
			// (guaranteed durable because the barrier couldn't have
			// landed here until every earlier queue element was
			// consumed), then close the ack so the Flush caller
			// returns. The barrier entry itself is not persisted.
			if e.flushBarrierAck != nil {
				drain()
				close(e.flushBarrierAck)
				continue
			}
			batch = append(batch, e)
			if len(batch) >= w.flushN {
				drain()
			}
		case <-ticker.C:
			drain()
			retry()
		case <-w.closed:
			// Shutdown signal from Close(). Drain anything already
			// buffered in the channel so Close->Wait doesn't race
			// with in-flight writers, then exit. Inline persistOne
			// handles any new Emit that lands after this point.
			for {
				select {
				case e := <-w.queue:
					// A flush barrier caught in shutdown must be acked,
					// not persisted — appending it to batch would both
					// hang the Flush caller and write the sentinel row.
					if e.flushBarrierAck != nil {
						drain()
						close(e.flushBarrierAck)
						continue
					}
					batch = append(batch, e)
					if len(batch) >= w.flushN {
						drain()
					}
				default:
					drain()
					return
				}
			}
		}
	}
}

// persistOne writes a single entry without going through the batch path.
// Used as the fallback for saturated queues and for synchronous callers
// during shutdown.
func (w *Writer) persistOne(ctx context.Context, e Entry) error {
	return w.persistBatch(ctx, []Entry{e})
}

// isPermanentDBError reports whether err will fail identically on every
// retry, so retrying it can never succeed and only wedges the batch.
//
// Permanent: SQLite constraint violations (FOREIGN KEY / UNIQUE / NOT NULL
// / CHECK — all surface as "constraint failed" from modernc.org/sqlite) and
// a payload/refs value that won't marshal ("journal: marshal …"). Everything
// else — "database is locked"/"busy", context deadline, a dropped connection
// — is treated as transient and retained for retry, so a recoverable outage
// never drops an audit entry. Classify conservatively: only errors we are
// confident are deterministic count as permanent. Chain-admission refusals
// are permanent for the batch (they route it to per-workspace isolation) but
// their entries are held and retried, never dropped (emit_held.go).
func isPermanentDBError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return errors.Is(err, ErrRecoveredStopConflict) || errors.Is(err, ErrChainIntegrity) || errors.Is(err, ErrSigningKeyUnavailable) || strings.Contains(s, "constraint failed") ||
		strings.Contains(s, "journal: marshal")
}

// insertSQL writes `priority` twice: once into the mutable column every reader
// (and the operator pin control) uses, and once into priority_at_emit — the
// IMMUTABLE value the hash-chain commits to (#1369). They are identical at emit
// and may diverge later, when an OWNER/ADMIN pins or un-pins the entry; keeping
// the chain anchored to the emit-time value is what stops that authorised edit
// from permanently breaking verification.
const insertSQL = `INSERT INTO journal_entries
	(id, workspace_id, crew_id, agent_id, mission_id, ts, entry_type, severity, priority,
	 actor_type, actor_id, summary, payload, refs, trace_id, span_id, expires_at,
	 seq, prev_hash, entry_hash, priority_at_emit)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// chainHeadSQL fetches the current tip (highest seq, its entry_hash) of a
// workspace's chain so a new entry can extend it. A workspace with no rows
// yet returns no rows → genesis.
const chainHeadSQL = `SELECT seq, entry_hash FROM journal_entries
	WHERE workspace_id = ? ORDER BY seq DESC LIMIT 1`

// withTx begins a transaction, runs fn, and commits. Any error — from
// begin, fn, or commit — leaves the transaction rolled back via the
// deferred Rollback (a no-op after a successful Commit). Local rather
// than database.WithTx so the "journal:"-prefixed begin error that the
// retry classifier and tests observe stays byte-identical.
func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("journal: begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// chainHead tracks the tip of one workspace's hash-chain as a batch is
// applied, so consecutive entries in the same batch extend each other in
// memory without re-querying the DB per row.
type chainHead struct {
	seq      int64
	prevHash string
}

func (w *Writer) persistBatch(ctx context.Context, batch []Entry) error {
	// Serialize all writers (worker + synchronous fallback): the chain
	// read-then-extend below must not interleave, or two txns mint the same
	// seq and the UNIQUE(workspace_id, seq) index rejects one write.
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	return withTx(ctx, w.db, func(tx *sql.Tx) error {
		return w.persistBatchTx(ctx, tx, batch, false)
	})
}

// persistBatchTx extends the chain inside the caller's write transaction.
func (w *Writer) persistBatchTx(ctx context.Context, tx *sql.Tx, batch []Entry, checked bool) error {
	if w.signingKeyError != nil {
		return w.signingKeyError
	}
	keys := w.signingKeys
	if keys == nil {
		keys = LegacySigningKeys(w.chainKey)
	}
	keyID, macVersion, _, err := keys.active()
	if err != nil {
		return err
	}
	versioned, err := keyColumns(ctx, tx, "journal_entries")
	if err != nil {
		return err
	}
	query := insertSQL
	if macVersion == 2 {
		if !versioned {
			return errors.New("journal: versioned audit migration required")
		}
		query = strings.Replace(insertSQL, "priority_at_emit)", "priority_at_emit,chain_key_id,chain_mac_version)", 1)
		query = strings.Replace(query, "?, ?, ?, ?, ?)", "?, ?, ?, ?, ?, ?, ?)", 1)
	}
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return fmt.Errorf("journal: prepare: %w", err)
	}
	defer stmt.Close()

	// Per-workspace chain heads, lazily loaded from the DB the first
	// time a workspace appears in this batch.
	heads := make(map[string]*chainHead, 4)
	starts := make(map[string]appendStart, 4)

	for _, e := range batch {
		if err := checkRecoveredStopWrite(ctx, tx, e); err != nil {
			return err
		}
		payload, err := e.payloadJSON()
		if err != nil {
			return fmt.Errorf("journal: marshal payload: %w", err)
		}
		refs, err := e.refsJSON()
		if err != nil {
			return fmt.Errorf("journal: marshal refs: %w", err)
		}
		tsStr := e.TS.UTC().Format("2006-01-02T15:04:05.000Z")
		var expires sql.NullString
		expiresStr := ""
		if e.ExpiresAt != nil {
			expiresStr = e.ExpiresAt.UTC().Format(time.RFC3339Nano) // tsformat:allow: pre-existing stored format; retention sweep compares against rows already written as RFC3339Nano
			expires = sql.NullString{String: expiresStr, Valid: true}
		}

		if e.replay {
			receiptID, receiptVersion := ActiveSigningIdentity(keys)
			_, _, receiptKey, err := keys.active()
			if err != nil {
				return err
			}
			fingerprint, err := replayFingerprintForKey(receiptKey, receiptID, receiptVersion, e, payload, refs, expiresStr)
			if err != nil {
				return err
			}
			exitCode, err := terminalReplayExitCode(e.Type, payload)
			if err != nil {
				return err
			}
			receiptQuery := `INSERT INTO journal_replay_receipts(id,fingerprint,workspace_id,agent_id,trace_id,entry_type,terminal_exit_code) VALUES(?,?,?,?,?,?,?)`
			receiptArgs := []any{e.ID, fingerprint, e.WorkspaceID, e.AgentID, e.TraceID, string(e.Type), exitCode}
			if receiptID.Valid {
				receiptQuery = `INSERT INTO journal_replay_receipts(id,fingerprint,workspace_id,agent_id,trace_id,entry_type,terminal_exit_code,chain_key_id,chain_mac_version) VALUES(?,?,?,?,?,?,?,?,?)`
				receiptArgs = append(receiptArgs, receiptID, receiptVersion)
			}
			if _, err := tx.ExecContext(ctx, receiptQuery, receiptArgs...); err != nil {
				return fmt.Errorf("journal: insert replay receipt: %w", err)
			}
		}

		head, ok := heads[e.WorkspaceID]
		if !ok {
			if e.reseal {
				head, err = loadChainHead(ctx, tx, e.WorkspaceID)
			} else {
				head, err = loadChainHeadWithKeys(ctx, tx, e.WorkspaceID, keys)
			}
			if err != nil {
				if isChainAdmissionError(err) {
					w.reportChainBreak(e.WorkspaceID, err)
				}
				return err
			}
			heads[e.WorkspaceID] = head
			starts[e.WorkspaceID] = appendStart{seq: head.seq, hash: head.prevHash, trusted: e.reseal}
		}

		seq := head.seq + 1
		prevHash := head.prevHash
		fields := ChainFields{
			Seq:       seq,
			ID:        e.ID,
			Workspace: e.WorkspaceID,
			CrewID:    e.CrewID,
			AgentID:   e.AgentID,
			MissionID: e.MissionID,
			TS:        tsStr,
			EntryType: string(e.Type),
			Severity:  string(e.Severity),
			Priority:  priorityOrNormal(e.Priority),
			ActorType: string(e.ActorType),
			ActorID:   e.ActorID,
			Summary:   e.Summary,
			Payload:   payload,
			Refs:      refs,
			TraceID:   e.TraceID,
			SpanID:    e.SpanID,
			ExpiresAt: expiresStr,
		}
		if macVersion == 2 {
			fields.KeyID = sql.NullString{String: keyID, Valid: true}
			fields.MACVersion = sql.NullInt64{Int64: 2, Valid: true}
		}
		entryHash, err := chainHashForKeys(keys, prevHash, fields)
		if err != nil {
			return err
		}

		insertArgs := []any{
			e.ID,
			e.WorkspaceID,
			nullable(e.CrewID),
			nullable(e.AgentID),
			nullable(e.MissionID),
			tsStr,
			string(e.Type),
			string(e.Severity),
			priorityOrNormal(e.Priority),
			string(e.ActorType),
			nullable(e.ActorID),
			e.Summary,
			payload,
			refs,
			nullable(e.TraceID),
			nullable(e.SpanID),
			expires,
			seq,
			prevHash,
			entryHash,
			// priority_at_emit — the same value the hash above committed to.
			priorityOrNormal(e.Priority),
		}
		if macVersion == 2 {
			insertArgs = append(insertArgs, keyID, int64(2))
		}
		insertResult, err := stmt.ExecContext(ctx, insertArgs...)
		if err != nil {
			return fmt.Errorf("journal: insert %s: %w", e.Type, err)
		}
		affected, err := insertResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("journal: acknowledge insert %s: %w", e.Type, err)
		}
		if affected != 1 {
			return fmt.Errorf("journal: insert %s affected %d rows, want 1", e.Type, affected)
		}

		if checked {
			if err := acknowledgeTxInsert(ctx, tx, insertArgs); err != nil {
				return err
			}
		}

		head.seq = seq
		head.prevHash = entryHash
	}
	// Re-read the tail in this same writer snapshot, after native insert
	// triggers: the previous tail, its link, and every row this batch wrote.
	// Never the whole chain — that is the on-demand verifier's job, and a walk
	// here would make every audited write cost O(history) under the lock.
	for workspace, head := range heads {
		if err := verifyAppendTail(ctx, tx, workspace, keys, starts[workspace], head.seq); err != nil {
			if isChainAdmissionError(err) {
				w.reportChainBreak(workspace, err)
			}
			return err
		}
	}
	return nil
}

// loadChainHead reads the current tip of a workspace's chain inside the
// write transaction. No rows yet → genesis (seq 0, GenesisPrevHash), so the
// first entry lands at seq 1 chaining onto the genesis prev_hash.
func loadChainHead(ctx context.Context, tx *sql.Tx, workspaceID string) (*chainHead, error) {
	head := &chainHead{seq: 0, prevHash: GenesisPrevHash}
	var seq sql.NullInt64
	var hash sql.NullString
	err := tx.QueryRowContext(ctx, chainHeadSQL, workspaceID).Scan(&seq, &hash)
	switch {
	case err == sql.ErrNoRows:
		return head, nil
	case err != nil:
		return nil, fmt.Errorf("journal: read chain head: %w", err)
	}
	if seq.Valid {
		head.seq = seq.Int64
	}
	if hash.Valid {
		head.prevHash = hash.String
	}
	return head, nil
}

// estimateBatchBytes is a rough size estimate used to cap the retry
// buffer when the DB is unreachable. Not load-bearing for correctness —
// 256 B/entry is a reasonable average for summary + payload — so a
// fixed multiplier is cheaper than marshalling every entry twice.
func estimateBatchBytes(batch []Entry) int {
	total := 0
	for _, e := range batch {
		total += 256 + len(e.Summary)
		for k, v := range e.Payload {
			total += len(k)
			if s, ok := v.(string); ok {
				total += len(s)
			} else {
				total += 32
			}
		}
	}
	return total
}

// nullable turns an empty string into sql.NullString{Valid:false} so the
// row stores NULL instead of the empty string, keeping the indexed
// "agent_id IS NULL" queries cheap.
// priorityOrNormal returns the string form of p, falling back to
// "normal" when the zero value slips through. Keeping the coercion
// centralised means the DB CHECK constraint never sees an empty
// string even if a caller builds an Entry without setting Priority.
func priorityOrNormal(p Priority) string {
	if p == "" {
		return string(PriorityNormal)
	}
	return string(p)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// newID generates a short random identifier for journal entries. Not a
// UUID v7: we just need collision-free within a workspace and small enough
// to not bloat indexes. 16 random hex chars (64 bits) gives 2^32 entries
// before birthday collision probability hits 1e-9.
func newID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return "j_" + hex.EncodeToString(b[:])
}

// runIDCtxKey is a private type used as the ctx.WithValue key so callers
// can't accidentally collide with us. Using an unexported zero-size type
// is the standard Go pattern for context keys.
type runIDCtxKey struct{}

// WithRunID stamps runID on ctx so any subsequent journal.Emit call that
// inherits the same context inherits trace_id == runID. Used to thread
// the run identity through goroutines that emit run-scoped entries (LLM
// calls, exec commands, network egress, etc.) without every Emit call
// site having to set Entry.TraceID manually.
//
// Empty runID is a no-op (returns ctx unchanged) so callers can pass
// through optionally-set values without branching.
//
// Run-id beats OTel trace context in Emit — see the comment there.
func WithRunID(ctx context.Context, runID string) context.Context {
	if runID == "" {
		return ctx
	}
	return context.WithValue(ctx, runIDCtxKey{}, runID)
}

// WithoutRunID explicitly removes an inherited run attribution while keeping
// cancellation, deadlines and other request context. WithRunID's empty-value
// no-op contract remains unchanged.
func WithoutRunID(ctx context.Context) context.Context {
	return context.WithValue(ctx, runIDCtxKey{}, "")
}

// RunIDFromContext returns the runID stamped on ctx via WithRunID, or
// "" if none was set.
func RunIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v := ctx.Value(runIDCtxKey{})
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

type routineChatCtxKey struct{}

// WithRoutineChat records the chat whose readers decide about a routine run
// in the payload field key of every entry emitted under ctx, so
// readers can apply that chat's audience. No chat is a no-op.
func WithRoutineChat(ctx context.Context, key, chat string) context.Context {
	if key == "" || chat == "" {
		return ctx
	}
	return context.WithValue(ctx, routineChatCtxKey{}, [2]string{key, chat})
}

func routineChatFromContext(ctx context.Context) (key, chat string) {
	if ctx == nil {
		return "", ""
	}
	v, _ := ctx.Value(routineChatCtxKey{}).([2]string)
	return v[0], v[1]
}

// missionIDCtxKey is a private context key for the mission id, following the
// same unexported-zero-size-type pattern as runIDCtxKey.
type missionIDCtxKey struct{}

// WithMission stamps missionID on ctx so any subsequent journal.Emit call that
// inherits the same context inherits mission_id == missionID. Used to thread
// a mission (issue) identity through an issue-originated agent run so every
// run-scoped entry (run.started, exec.command, llm.call, network.egress,
// run.completed/failed) anchors on the mission and a client can fetch the
// full run timeline via `GET /api/v1/journal?mission_id={missionID}`.
//
// Mirrors WithRunID. Empty missionID is a no-op (returns ctx unchanged) so a
// chat-only run — which has no missions row — never stamps a mission id and
// therefore never trips the missions FK (empty mission_id persists as NULL).
func WithMission(ctx context.Context, missionID string) context.Context {
	if missionID == "" {
		return ctx
	}
	return context.WithValue(ctx, missionIDCtxKey{}, missionID)
}

// MissionFromContext returns the missionID stamped on ctx via WithMission, or
// "" if none was set.
func MissionFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v := ctx.Value(missionIDCtxKey{})
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// traceFromContext is a thin shim so the journal package doesn't import
// OpenTelemetry directly. The telemetry package registers a resolver at
// startup via SetTraceResolver. If nothing is registered the function
// returns ok=false and the entry records empty trace/span.
//
// Stored as an atomic.Pointer (not a mutex-guarded var) because the
// resolver is read on every Emit but written only once at process
// startup — paying RLock/RUnlock per emit just to read a pointer that
// effectively never changes is wasted work, and a hypothetical late
// SetTraceResolver caller would briefly starve concurrent emits under
// the RWMutex's writer-preference. atomic.Pointer.Load is a single
// atomic read with no blocking.
type traceResolverFunc func(ctx context.Context) (traceID, spanID string, ok bool)

var traceResolver atomic.Pointer[traceResolverFunc]

func SetTraceResolver(fn func(ctx context.Context) (string, string, bool)) {
	if fn == nil {
		traceResolver.Store(nil)
		return
	}
	typed := traceResolverFunc(fn)
	traceResolver.Store(&typed)
}

func traceFromContext(ctx context.Context) (string, string, bool) {
	fn := traceResolver.Load()
	if fn == nil {
		return "", "", false
	}
	return (*fn)(ctx)
}
