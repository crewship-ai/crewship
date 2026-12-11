package database

// A thin wrapper around the modernc.org/sqlite connection that times what the
// process-wide pool cannot show: waiting for the writer lock, holding it, and
// slow statements.
//
// The wrapped values are embedded as interfaces listing EVERY exported method
// of the driver's own types, so anything not overridden here, including the
// extensions reached through sql.Conn.Raw (online backup, serialize, hooks), is
// the driver's method. Nothing the driver does not implement is added: a
// NamedValueChecker, for example, would change how database/sql converts
// arguments. TestInstrumentedDriverForwardsEveryMethod compares both method
// sets, so a driver upgrade cannot silently lose one. Errors and results are
// returned untouched.

import (
	"context"
	"database/sql/driver"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
)

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Execer  //nolint:staticcheck // forwarded because the driver has it
	driver.Queryer //nolint:staticcheck // forwarded because the driver has it
	driver.Pinger
	driver.SessionResetter
	driver.Validator

	sqlite.AuthorizerRegisterer
	sqlite.DBStatus
	sqlite.FileControl
	NewBackup(dstURI string) (*sqlite.Backup, error)
	NewRestore(srcURI string) (*sqlite.Backup, error)
	Serialize() ([]byte, error)
	Deserialize(buf []byte) error
	ColumnInfo(query string) ([]sqlite.ColumnInfo, error)
	IsReadOnly(schema string) (bool, error)
	RegisterPreUpdateHook(sqlite.PreUpdateHookFn)
	RegisterCommitHook(sqlite.CommitHookFn)
	RegisterRollbackHook(sqlite.RollbackHookFn)
}

type sqliteStmt interface {
	driver.Stmt
	driver.StmtExecContext
	driver.StmtQueryContext
}

type sqliteRows interface {
	driver.RowsColumnScanner
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

type instrumentedConnector struct {
	driver.Connector
	metrics *handleMetrics
	// checkpointers is non-nil for a handle opened with WithSharedCheckpointer.
	checkpointers *atomic.Int32
}

func (c *instrumentedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	inner, ok := raw.(sqliteConn)
	if !ok {
		// An unmeasured connection is better than one that lost a method.
		return raw, nil
	}
	conn := &instrumentedConn{sqliteConn: inner, metrics: c.metrics, checkpointers: c.checkpointers}
	if err := conn.followCheckpointer(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

type instrumentedConn struct {
	sqliteConn
	metrics *handleMetrics

	// writing and writeBegan describe the open write transaction, if any.
	// database/sql never uses a connection from two goroutines at once.
	writing    bool
	writeBegan time.Duration

	checkpointers     *atomic.Int32
	autocheckpointOff bool
}

// Unwrap lets the driver's own helpers (sqlite.Limit) find their connection.
func (c *instrumentedConn) Unwrap() driver.Conn { return c.sqliteConn }

func (c *instrumentedConn) ResetSession(ctx context.Context) error {
	c.writing = false
	if err := c.sqliteConn.ResetSession(ctx); err != nil {
		return err
	}
	return c.followCheckpointer()
}

func (c *instrumentedConn) Close() error {
	err := c.sqliteConn.Close()
	c.writeEnded()
	return err
}

func (c *instrumentedConn) writeStarted(asked time.Duration, err error) {
	now := monotonic()
	c.metrics.writeWait.observe(now - asked)
	if err == nil {
		c.writing, c.writeBegan = true, now
	}
}

func (c *instrumentedConn) writeEnded() {
	if c.writing {
		c.writing = false
		c.metrics.writeHeld.observe(monotonic() - c.writeBegan)
	}
}

func (c *instrumentedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		// The driver begins these deferred: no writer lock is taken.
		return c.sqliteConn.BeginTx(ctx, opts)
	}
	start := monotonic()
	tx, err := c.sqliteConn.BeginTx(ctx, opts)
	c.writeStarted(start, err)
	if err != nil {
		return nil, err
	}
	return &instrumentedTx{Tx: tx, conn: c}, nil
}

func (c *instrumentedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	control := txControlOf(query)
	start := monotonic()
	res, err := c.sqliteConn.ExecContext(ctx, query, args)
	if control == txBeginWrite {
		c.writeStarted(start, err)
		return res, err
	}
	if control == txEnd && err == nil {
		c.writeEnded()
	}
	c.metrics.statement(query, monotonic()-start, "")
	return res, err
}

func (c *instrumentedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	start := monotonic()
	rows, err := c.sqliteConn.QueryContext(ctx, query, args)
	return c.metrics.rows(query, start, rows, err)
}

func (c *instrumentedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.sqliteConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	if inner, ok := stmt.(sqliteStmt); ok {
		return &instrumentedStmt{sqliteStmt: inner, metrics: c.metrics, query: query}, nil
	}
	return stmt, nil
}

type instrumentedTx struct {
	driver.Tx
	conn *instrumentedConn
}

func (t *instrumentedTx) Commit() error {
	start := monotonic()
	// The driver rolls back a COMMIT that failed, so the lock is gone either way.
	err := t.Tx.Commit()
	t.conn.writeEnded()
	t.conn.metrics.statement("COMMIT", monotonic()-start, "")
	return err
}

func (t *instrumentedTx) Rollback() error {
	err := t.Tx.Rollback()
	t.conn.writeEnded()
	return err
}

type instrumentedStmt struct {
	sqliteStmt
	metrics *handleMetrics
	query   string
}

func (s *instrumentedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	start := monotonic()
	res, err := s.sqliteStmt.ExecContext(ctx, args)
	s.metrics.statement(s.query, monotonic()-start, "")
	return res, err
}

func (s *instrumentedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	start := monotonic()
	rows, err := s.sqliteStmt.QueryContext(ctx, args)
	return s.metrics.rows(s.query, start, rows, err)
}

// instrumentedRows times a query from being issued until its rows are closed.
// The time the caller takes between rows is included: the open cursor occupies
// a pooled connection and pins a WAL snapshot all that while.
type instrumentedRows struct {
	sqliteRows
	metrics *handleMetrics
	query   string
	start   time.Duration
	// caller is set early when Query alone was slow: Close can run on a
	// database/sql goroutine that does not have the caller on its stack.
	caller string
	closed bool
}

func (m *handleMetrics) rows(query string, start time.Duration, rows driver.Rows, err error) (driver.Rows, error) {
	inner, ok := rows.(sqliteRows)
	if err != nil || !ok {
		m.statement(query, monotonic()-start, "")
		return rows, err
	}
	r := &instrumentedRows{sqliteRows: inner, metrics: m, query: query, start: start}
	if m.log && monotonic()-start >= m.threshold {
		r.caller = statementCaller()
	}
	return r, nil
}

// NextRow and ScanColumn run per row and per column. Left to promotion from the
// embedded interface they made a cheap scan up to half slower; see
// BenchmarkInstrumentedDriver.
func (r *instrumentedRows) NextRow() error { return r.sqliteRows.NextRow() }

func (r *instrumentedRows) ScanColumn(scanCtx driver.ScanContext, index int, dest any) error {
	return r.sqliteRows.ScanColumn(scanCtx, index, dest)
}

func (r *instrumentedRows) Close() error {
	err := r.sqliteRows.Close()
	if !r.closed {
		r.closed = true
		r.metrics.statement(r.query, monotonic()-r.start, r.caller)
	}
	return err
}

type txControl int

const (
	txNone txControl = iota
	txBeginWrite
	txEnd
)

// txControlOf recognises transactions driven by hand on a *sql.Conn. Only a
// lone statement counts; a script that begins and commits is one statement to
// this wrapper.
func txControlOf(query string) txControl {
	const longest = 40
	if len(query) == 0 || len(query) > longest {
		return txNone
	}
	query = strings.TrimSpace(strings.TrimRight(query, "; \t\r\n"))
	if query == "" {
		return txNone
	}
	switch query[0] | 0x20 {
	case 'b', 'c', 'e', 'r':
	default:
		return txNone
	}
	switch strings.TrimSuffix(strings.ToUpper(query), " TRANSACTION") {
	case "BEGIN IMMEDIATE", "BEGIN EXCLUSIVE":
		return txBeginWrite
	case "COMMIT", "END", "ROLLBACK":
		return txEnd
	}
	return txNone
}

// runningCheckpointers counts the live StartCheckpointer loops per database
// file, keyed by resolved path because that is what names the -wal file.
var runningCheckpointers sync.Map // string -> *atomic.Int32

// checkpointersOf returns the counter for the file, or nil when it has no
// resolvable path.
func checkpointersOf(path string) *atomic.Int32 {
	file := (&DB{path: path}).filePath()
	if file == "" {
		return nil
	}
	file, err := filepath.EvalSymlinks(file)
	if err != nil {
		return nil
	}
	if file, err = filepath.Abs(file); err != nil {
		return nil
	}
	n, _ := runningCheckpointers.LoadOrStore(file, new(atomic.Int32))
	return n.(*atomic.Int32)
}

// followCheckpointer turns SQLite's inline autocheckpoint off while a
// checkpointer runs on the same file and back on once none does. It runs each
// time the pool hands the connection out, so the WAL is never left to a loop
// that has stopped for longer than one use.
func (c *instrumentedConn) followCheckpointer() error {
	if c.checkpointers == nil {
		return nil
	}
	off := c.checkpointers.Load() > 0
	if off == c.autocheckpointOff {
		return nil
	}
	pragma := "PRAGMA wal_autocheckpoint(1000)" // SQLite's default
	if off {
		pragma = "PRAGMA wal_autocheckpoint(0)"
	}
	if _, err := c.sqliteConn.ExecContext(context.Background(), pragma, nil); err != nil {
		return driver.ErrBadConn
	}
	c.autocheckpointOff = off
	return nil
}
