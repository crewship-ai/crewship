package groupchat

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"time"
)

type writerAdmission struct {
	token chan struct{}
	refs  int // holder plus waiters, including canceled callers until they leave
}

var writerAdmissions = struct {
	sync.Mutex
	databases map[*sql.DB]*writerAdmission
}{databases: make(map[*sql.DB]*writerAdmission)}

// AcquireWriteAdmission queues before taking a pooled connection. Release is
// idempotent and must run only after the transaction and connection are closed. SQLite's busy handler does not
// provide writer fairness: several waiting BEGINs can occupy the whole pool,
// starving both readers and a writer repeatedly overtaken by inbox projection.
// Admissions are shared by independent Store/Dispatcher instances for this DB;
// idle entries are removed so test/temporary databases are not retained forever.
func AcquireWriteAdmission(ctx context.Context, db *sql.DB) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	writerAdmissions.Lock()
	admission := writerAdmissions.databases[db]
	if admission == nil {
		admission = &writerAdmission{token: make(chan struct{}, 1)}
		writerAdmissions.databases[db] = admission
	}
	admission.refs++
	writerAdmissions.Unlock()
	unref := func() {
		writerAdmissions.Lock()
		admission.refs--
		if admission.refs == 0 {
			delete(writerAdmissions.databases, db)
		}
		writerAdmissions.Unlock()
	}
	select {
	case admission.token <- struct{}{}:
		release := sync.OnceFunc(func() { <-admission.token; unref() })
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}

// writerRoutes maps a database to the dedicated connection handle its
// admitted writers use (see RouteWrites). Absent an entry, writers take a
// connection from the database's own pool, as they always did.
var writerRoutes = struct {
	sync.RWMutex
	writers map[*sql.DB]*sql.DB
}{writers: make(map[*sql.DB]*sql.DB)}

// RouteWrites makes every WithWriteTransaction on db run on writer, a handle on
// the same database file with its own connection (database.OpenBackgroundWriter).
// Admission stays keyed by db, so writers are serialised exactly as before;
// only the connection they write on changes. One admitted writer at a time
// means one connection is enough, and the admitted writer no longer waits for
// db's pool behind request reads while every other conversation writer waits
// for it.
//
// The returned function removes the route under the admission token, so when
// it returns no writer is still using writer and the caller may close it.
func RouteWrites(db, writer *sql.DB) (unroute func()) {
	if db == nil || writer == nil || db == writer {
		return func() {}
	}
	writerRoutes.Lock()
	writerRoutes.writers[db] = writer
	writerRoutes.Unlock()
	return sync.OnceFunc(func() {
		// A canceled context cannot be used here: the route must go even
		// during shutdown. The wait is bounded by one write transaction.
		release, err := AcquireWriteAdmission(context.Background(), db)
		writerRoutes.Lock()
		if writerRoutes.writers[db] == writer {
			delete(writerRoutes.writers, db)
		}
		writerRoutes.Unlock()
		if err == nil {
			release()
		}
	})
}

// writerFor is read only while holding db's admission, which RouteWrites'
// removal also takes; a writer obtained here stays open until release.
func writerFor(db *sql.DB) *sql.DB {
	writerRoutes.RLock()
	defer writerRoutes.RUnlock()
	if w := writerRoutes.writers[db]; w != nil {
		return w
	}
	return db
}

// WithWriteTransaction coordinates conversation storage and durable inbox
// projection. The callback runs exactly once inside BEGIN IMMEDIATE; callbacks
// must use the provided connection and must not nest another admission.
// SQLite still arbitrates writers from other processes/subsystems normally.
// The connection comes from the handle RouteWrites registered for db, if any.
func WithWriteTransaction(ctx context.Context, db *sql.DB, fn func(*sql.Conn) error) error {
	release, err := AcquireWriteAdmission(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	c, err := writerFor(db).Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, rollbackErr := c.ExecContext(cleanup, "ROLLBACK"); rollbackErr != nil {
			// Never return a potentially open transaction to the shared pool.
			_ = c.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	if err = fn(c); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "COMMIT")
	committed = err == nil
	return err
}

// outboxWakes holds, per database, the channel a notification dispatcher
// listens on. A committed outbox insert sends on it without blocking, so a
// burst of messages coalesces into one wake-up.
var outboxWakes = struct {
	sync.Mutex
	chans map[*sql.DB]chan struct{}
}{chans: make(map[*sql.DB]chan struct{})}

// OutboxWake returns a channel that receives after a conversation message and
// its outbox row commit on db, and a function that stops it. One listener per
// database: a second call replaces the first.
func OutboxWake(db *sql.DB) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	outboxWakes.Lock()
	outboxWakes.chans[db] = ch
	outboxWakes.Unlock()
	return ch, sync.OnceFunc(func() {
		outboxWakes.Lock()
		if outboxWakes.chans[db] == ch {
			delete(outboxWakes.chans, db)
		}
		outboxWakes.Unlock()
	})
}

// signalOutbox is called after the commit, never inside the transaction: a
// dispatcher woken earlier would not yet see the row.
func signalOutbox(db *sql.DB) {
	outboxWakes.Lock()
	ch := outboxWakes.chans[db]
	outboxWakes.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}
