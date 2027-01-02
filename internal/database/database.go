package database

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/writerlease"
)

// DB wraps sql.DB with the resolved database file path. It uses the "sqlite"
// driver from modernc.org/sqlite with WAL mode and foreign keys enabled.
type DB struct {
	writerLease *writerlease.Lease
	*sql.DB
	path string
	// managedWAL records that this handle was opened with WithManagedWAL,
	// i.e. SQLite's inline autocheckpoint is OFF and a StartCheckpointer
	// goroutine is responsible for folding the WAL back. Read by
	// ManagedWAL() so the boot-wiring test can assert the pairing.
	managedWAL bool
	// synchronous records the `synchronous` pragma this handle was opened
	// with, so a caller can assert it rather than trust the default.
	synchronous string
}

// Option customises Open. The defaults are the safe configuration every
// short-lived caller (CLI commands, migrations, tests) should use: FULL
// durability and a 30-second busy timeout.
type Option func(*openOptions)

type openOptions struct {
	queryOnly       bool
	managedWAL      bool
	exclusiveWriter bool
	synchronous     string
	busyTimeout     time.Duration
	// sharedCheckpointer: see WithSharedCheckpointer.
	sharedCheckpointer bool
	// background: see OpenBackgroundWriter.
	background bool
	// metrics overrides the collector the options would select. Tests only.
	metrics *handleMetrics
}

// Synchronous levels. FULL fsyncs the WAL at every commit; NORMAL does not,
// which is why a NORMAL commit survives a process crash but can vanish after an
// OS crash or a power cut. See https://www.sqlite.org/pragma.html#pragma_synchronous.
const (
	SynchronousFull   = "FULL"
	SynchronousNormal = "NORMAL"
)

// WithManagedWAL disables SQLite's inline autocheckpoint
// (`wal_autocheckpoint=0`) so that no request-serving write transaction
// ever pays to fold the WAL back into the database.
//
// This is ONLY safe for a process that also runs StartCheckpointer: with
// autocheckpoint off, that goroutine becomes the only thing reclaiming the
// WAL, and without it the -wal file grows until the disk fills. Long-lived
// daemon only — see the measurements in checkpoint.go for why it is worth
// the coupling (p99 write latency at 100 concurrent agents: 26.1ms → 8.9ms).
//
// This daemon-only option also holds an exclusive local-file writer lease
// until Close. A second server fails before opening SQLite or migrating it.
// Network filesystems and in-memory server databases are not supported.
//
// The pragma has to be set here rather than by the checkpointer itself
// because `wal_autocheckpoint` is per-connection state and the pool holds
// several connections; only the DSN reaches all of them.
func WithManagedWAL() Option {
	return func(o *openOptions) {
		o.managedWAL = true
		o.exclusiveWriter = true
	}
}

// WithSharedCheckpointer is for a second long-lived handle on the file a
// WithManagedWAL handle already owns. While a StartCheckpointer loop runs on
// that file in this process, the handle's commits do not checkpoint inline;
// whenever none runs, SQLite's autocheckpoint is back on. Unlike
// WithManagedWAL it takes no writer lease and needs no checkpointer of its own.
func WithSharedCheckpointer() Option { return func(o *openOptions) { o.sharedCheckpointer = true } }

// WithSynchronous sets the `synchronous` pragma. The default is FULL, because
// the durable-work contract requires an accepted webhook to survive an OS crash,
// not merely a process crash — and NORMAL in WAL mode explicitly does not
// promise that (https://www.sqlite.org/pragma.html#pragma_synchronous).
//
// Measured cost on crewship-dev (12 vCPU, ext4, non-rotational), 200 commits,
// under the managed-WAL configuration the daemon actually runs: a two-statement
// acceptance transaction goes from 288 microseconds at NORMAL to 21488 at FULL,
// p95 539 to 55770. That is ~21 ms of fsync per commit and a ceiling near 42
// commits per second on the single writer — the number the capacity report has
// to carry. In absolute terms it is 55.8 ms at p95 against a 500 ms acceptance
// budget, so the headroom is an order of magnitude, not two.
//
// An earlier measurement said 6.4 ms and ~150 commits/s. It was taken with
// SQLite's inline autocheckpoint, which this daemon never uses; with
// autocheckpoint off the WAL grows between checkpointer ticks, so each commit's
// fsync flushes more. The numbers and the harness are in
// docs/decisions/ADR-QUEUE-RIVER-SQLITE-2026-09-10.md.
//
// Pass SynchronousNormal only where losing the last few commits to a power cut
// is genuinely acceptable — a rebuildable index, a throwaway fixture — and say
// which in the call. It is not a performance knob for the main database.
func WithSynchronous(mode string) Option {
	return func(o *openOptions) { o.synchronous = mode }
}

// WithExclusiveWriter is for offline mutating operations. Managed-WAL server
// handles take the same lifetime ownership automatically.
func WithExclusiveWriter() Option { return func(o *openOptions) { o.exclusiveWriter = true } }

// WithQueryOnly is for offline commands that only read. They take no writer
// ownership, so they work beside a running server, and SQLite refuses any
// write through the handle (PRAGMA query_only).
func WithQueryOnly() Option { return func(o *openOptions) { o.queryOnly = true } }

// VerifyWriterLease is the backup's source-ownership guard.
func (d *DB) VerifyWriterLease() error { return d.writerLease.Verify() }

// Close releases ownership only after SQLite connections have closed.
func (d *DB) Close() error {
	if err := d.DB.Close(); err != nil {
		return err
	}
	if d.writerLease != nil && d.DB.Stats().OpenConnections != 0 {
		return fmt.Errorf("database writer ownership retained: SQLite connections are still open")
	}
	return d.writerLease.Close()
}

// Synchronous reports the level this handle was opened with.
func (d *DB) Synchronous() string { return d.synchronous }

// WithBusyTimeout overrides `busy_timeout`, which is 30 s by default.
//
// A shorter one is the only way to bound how long a write can block, because a
// context deadline does not: modernc.org/sqlite passes context.Background() into
// Commit and Rollback (tx.go:36,50,58), so only statement execution is
// interruptible. Measured: a 500 ms context against a write lock held for 5 s
// returned after 5036 ms. An HTTP path with an acceptance budget therefore needs
// a handle whose busy_timeout is smaller than that budget — see
// internal/work's acceptance handle.
func WithBusyTimeout(d time.Duration) Option {
	return func(o *openOptions) { o.busyTimeout = d }
}

// ManagedWAL reports whether this handle was opened with WithManagedWAL.
func (d *DB) ManagedWAL() bool { return d.managedWAL }

// Open parses the given database URL (e.g. "file:/path/to/db"), creates the
// parent directory if needed, and opens an SQLite connection with WAL mode,
// foreign keys, synchronous=FULL and a 30-second busy timeout. Override the
// last two with WithSynchronous and WithBusyTimeout.
func Open(databaseURL string, opts ...Option) (*DB, error) {
	o := openOptions{
		// FULL by default: a commit that survives only a process crash is not
		// durable enough for accepted work. Opt out explicitly, per handle.
		synchronous: SynchronousFull,
		busyTimeout: 30 * time.Second,
	}
	for _, fn := range opts {
		fn(&o)
	}
	switch o.synchronous {
	case SynchronousFull, SynchronousNormal:
	default:
		return nil, fmt.Errorf("open sqlite: unsupported synchronous mode %q", o.synchronous)
	}
	if o.busyTimeout <= 0 {
		return nil, fmt.Errorf("open sqlite: busy timeout must be positive, got %s", o.busyTimeout)
	}

	path, err := parseDSN(databaseURL)
	if err != nil {
		return nil, err
	}

	if dir := filepath.Dir(path); dir != "." {
		// 0700: the data directory holds the SQLite file plus WAL/SHM sidecars,
		// which contain encrypted credentials and bcrypt hashes. No other local
		// user has business reading it.
		//
		// os.MkdirAll only applies its mode to directories it CREATES — if
		// the directory already exists (e.g. an upgrade from an earlier build
		// that created it at 0755), MkdirAll is a no-op and the loose perms
		// stick around. Follow up with an explicit Chmod so both fresh
		// installs and upgrades end up at 0700. Chmod is idempotent.
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, fmt.Errorf("chmod database directory: %w", err)
		}
	}

	var owner *writerlease.Lease
	keepOwner := false
	if o.exclusiveWriter {
		filePath := path
		if i := strings.IndexByte(filePath, '?'); i >= 0 {
			filePath = filePath[:i]
		}
		if filePath == ":memory:" || strings.Contains(path, "mode=memory") {
			return nil, fmt.Errorf("server writer requires a persistent local database")
		}
		owner, err = writerlease.Acquire(filePath)
		if err != nil {
			return nil, fmt.Errorf("acquire database writer ownership: %w", err)
		}
		defer func() {
			if !keepOwner {
				_ = owner.Close()
			}
		}()
	}

	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	// cache_size(-65536) = 64 MiB per-connection page cache. SetMaxOpenConns
	// caps the pool at 5 (see below). The "~320 MiB worst case" this comment
	// used to quote was wrong in both directions, corrected under #1817 by
	// measurement: while the database fits inside mmap_size below, reads come
	// off the mapping and the cache stays nearly empty (5 connections, 15 MiB
	// physical); past the mmap window the cache does fill, and 64 MiB nominal
	// costs ~145 MiB resident, because modernc.org/memory rounds each ~4 KiB
	// cache page up to an 8 KiB slab. Five connections on a 548 MiB database
	// measured at 725 MiB. 64 MiB keeps the hot working set of
	// journal_entries + agents + missions resident through dashboard polls
	// instead of round-tripping page reads from disk on every refresh.
	// Bumping further (e.g. 256 MiB) buys diminishing returns unless the
	// DB grows past ~500 MiB.
	// busy_timeout(30000) bumped from 5s after the 2026-05-25 DR
	// validation surfaced a real "login fails with SQLITE_BUSY"
	// scenario: port_expose_registry purge (runs every 30s) holds
	// the writer lock long enough that a concurrent login lockout
	// check (which writes failed_login_count / locked_until on
	// users) blew past the 5s limit and surfaced as "Invalid email
	// or password" in the UI — a confusing message for what is
	// actually a transient lock contention. 30s matches the
	// background purge period so a worst-case login retry waits
	// out one full cycle instead of dying mid-cycle.
	dsn := path + sep + fmt.Sprintf("_pragma=busy_timeout(%d)", o.busyTimeout.Milliseconds()) +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=synchronous(" + o.synchronous + ")" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=cache_size(-65536)" +
		"&_pragma=temp_store(MEMORY)" +
		"&_pragma=mmap_size(268435456)" +
		"&_txlock=immediate"
	if o.queryOnly {
		if o.exclusiveWriter {
			return nil, fmt.Errorf("open sqlite: a query-only handle cannot own the writer")
		}
		dsn += "&_pragma=query_only(ON)"
	}
	if o.managedWAL {
		// See WithManagedWAL and the measurements at the top of
		// checkpoint.go. Must be in the DSN: wal_autocheckpoint is
		// per-connection and the pool opens up to five of them.
		dsn += "&_pragma=wal_autocheckpoint(0)"
	}
	base, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	connector := &instrumentedConnector{Connector: base, metrics: otherMetrics}
	switch {
	case o.managedWAL:
		connector.metrics = mainMetrics
	case o.background:
		connector.metrics = backgroundMetrics
		connector.checkpointers = checkpointersOf(path)
	case o.sharedCheckpointer:
		connector.metrics = acceptanceMetrics
		connector.checkpointers = checkpointersOf(path)
	}
	if o.metrics != nil {
		connector.metrics = o.metrics
	}
	db := sql.OpenDB(connector)

	// SQLite supports one concurrent writer, but WAL mode (enabled
	// above) lets readers run alongside the writer without blocking.
	// The previous cap of 2 connections forced even read-only API
	// hits to serialize against any in-flight write, which manifested
	// as request stalls under modest concurrent dashboard load
	// (4–5 simultaneous tabs polling /api/v1/missions etc).
	//
	// 5 connections gives ~4 concurrent readers + 1 writer, which is
	// what WAL is designed for. Going higher buys no extra writer
	// throughput (writers still serialize via busy_timeout) and just
	// pads memory; lower than 5 reintroduces the dashboard-tab stall.
	// busy_timeout(30000ms) applies per-connection via the DSN pragma
	// above, so it stays in effect at any pool size.
	db.SetMaxOpenConns(5)

	// Idle must match the open cap, or three of those five connections are
	// torn down the moment a burst drains and reopened on the next one.
	// database/sql defaults MaxIdleConns to 2 and this call was missing until
	// #1817, so that is exactly what production did.
	//
	// Measured on an M4, 235 MiB corpus, 5 concurrent readers (benchmarks in
	// pool_test.go, numbers in PR #1821):
	//
	//   - One reopen costs 386 µs: a fresh file open plus the seven DSN
	//     pragmas above, WAL handshake and mmap window included, against
	//     16 µs for the same statement on a warm connection.
	//   - Bursty load — the several-dashboard-tabs-polling pattern this pool
	//     is sized for — ran 2.6x faster warm: 435 µs vs 169 µs per 5-query
	//     burst, 11.5k vs 29.6k queries/s. Under *sustained* saturation the
	//     gap narrows to ~1.2x, because database/sql hands a released
	//     connection straight to a waiting goroutine and never consults the
	//     idle pool. The churn only bites when a burst drains.
	//
	// The obvious objection is memory: cache_size(-65536) is 64 MiB per
	// connection, so five warm connections look like 320 MiB on a self-hosted
	// box. Measured, they are not:
	//
	//   - While the database fits inside mmap_size (256 MiB), SQLite serves
	//     reads straight from the mapping and barely touches the pager cache.
	//     Five warm connections cost 15.3 MiB of physical footprint against
	//     13.2 MiB for two — 0.7 MiB per extra connection. RSS reads ~1.2 GiB
	//     because it counts the same file mapped five times; those pages are
	//     clean, file-backed, shared by the kernel and reclaimed under
	//     pressure. RSS is the wrong number here.
	//   - Past the mmap window the pager cache does fill: on a 548 MiB
	//     database five warm connections held 725 MiB. But that peak belongs
	//     to SetMaxOpenConns, not to this line — any five-way burst opens five
	//     connections and fills five caches whatever the idle cap says. When
	//     the burst drained at idle 2, closing three connections returned
	//     21 MiB of the 725 (704 MiB vs 724 MiB at idle 5): modernc.org/memory
	//     does not hand freed slabs back to the OS. The low idle cap buys ~3%
	//     of the memory it appears to and pays 2.6x on burst latency for it.
	//
	// SetConnMaxLifetime and SetConnMaxIdleTime stay unset, deliberately. The
	// usual reasons to cap connection lifetime — load balancers cutting idle
	// connections, server-side timeouts, rebalancing onto a new replica — all
	// describe a database reached over a network. This one is a file on the
	// local disk: nothing expires it, and recycling would only re-pay the
	// 386 µs open. ConnMaxIdleTime would be the one candidate, as a valve to
	// give the pager cache back on a quiet box, but the release measurement
	// above shows there is almost nothing to give back. If large-database
	// memory becomes a real problem, the lever is cache_size or mmap_size, not
	// connection expiry.
	db.SetMaxIdleConns(5)
	if o.background {
		// See OpenBackgroundWriter: one connection, never shared with the
		// request pool, so its writer never queues behind pooled readers.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	// Tighten permissions on the DB file itself (and its WAL/SHM sidecars if
	// present). Chmod is a no-op if the file already has the desired mode, so
	// this is safe to run on every boot. We only attempt it when the path
	// points to a real filesystem entry — in-memory and shared-cache paths
	// (":memory:", "file::memory:?cache=shared", etc.) are left alone.
	//
	// parseDSN only strips "file:"/"//" prefixes, so path may still carry a
	// query string (e.g. "./foo.db?cache=shared"). Strip it before stat/chmod
	// or we'd silently skip the chmod on any DSN with parameters.
	filePath := path
	if i := strings.IndexByte(filePath, '?'); i >= 0 {
		filePath = filePath[:i]
	}
	if _, statErr := os.Stat(filePath); statErr == nil {
		_ = os.Chmod(filePath, 0600)
		_ = os.Chmod(filePath+"-wal", 0600)
		_ = os.Chmod(filePath+"-shm", 0600)
	}

	if owner != nil {
		if err = owner.Verify(); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	keepOwner = true
	return &DB{DB: db, path: path, managedWAL: o.managedWAL, synchronous: o.synchronous, writerLease: owner}, nil
}

// OpenBackgroundWriter opens a second handle on the server's database file with
// exactly one connection, for writers whose callers already serialise
// themselves in process (internal/groupchat's write admission). It exists
// because the main pool is shared by every HTTP read: under load (dev1, 500
// users, 17 Dec 2026) 36-46 callers waited for one of its five connections on
// average, so a writer that had already won its turn still queued behind
// reads, and the conversation notification dispatcher fell minutes behind.
//
// The handle is like the acceptance handle in internal/work: FULL
// synchronous, the default 30 s busy_timeout, and the shared checkpointer, so
// a commit here never folds the WAL back inline while the daemon's
// checkpointer runs. It takes no writer lease. SQLite still arbitrates the
// write lock between this connection and the main pool exactly as it does
// between two pooled connections, so this changes who waits for a Go
// connection, not who may write. Its statements are reported under
// HandleBackground.
//
// The caller must never hold this handle's connection while waiting for
// another of its connections: there is only one.
func OpenBackgroundWriter(path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("open background writer: empty database path")
	}
	return Open("file:"+path, func(o *openOptions) { o.background = true })
}

// Path returns the resolved filesystem path of the SQLite database file.
func (d *DB) Path() string {
	return d.path
}

func parseDSN(dsn string) (string, error) {
	if dsn == "" {
		return "", fmt.Errorf("DATABASE_URL is empty")
	}
	dsn = strings.TrimPrefix(dsn, "file:")
	dsn = strings.TrimPrefix(dsn, "//")
	if dsn == "" {
		return "", fmt.Errorf("DATABASE_URL has no path after 'file:'")
	}
	return dsn, nil
}
