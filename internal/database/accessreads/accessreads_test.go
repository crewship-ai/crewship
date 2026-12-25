package accessreads

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"modernc.org/sqlite"
)

type connector struct {
	driver.Connector
	opened, closed, direct atomic.Int32
	reject                 atomic.Bool
}
type connection struct {
	driver.Conn
	c *connector
}
type statement struct {
	driver.Stmt
	c *connector
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &connection{conn, c}, nil
}
func (c *connection) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	if c.c.reject.Load() {
		return nil, errors.New("prepare disabled")
	}
	s, err := c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
	if err != nil {
		return nil, err
	}
	c.c.opened.Add(1)
	return &statement{s, c.c}, nil
}
func (c *connection) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.c.direct.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}
func (s *statement) Close() error { s.c.closed.Add(1); return s.Stmt.Close() }
func openDB(t *testing.T) (*sql.DB, *connector) {
	base, err := sqlite.NewConnector(filepath.Join(t.TempDir(), "reads.db"))
	if err != nil {
		t.Fatal(err)
	}
	c := &connector{Connector: base}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(5)
	return db, c
}

func TestConcurrentReads(t *testing.T) {
	db, c := openDB(t)
	var queries [8]Query
	for i := range queries {
		queries[i] = Query(fmt.Sprintf("SELECT %d", i))
	}
	p := New(db, queries)
	defer p.Close()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			ctx := p.Context(t.Context(), db)
			for i, q := range queries {
				var n int
				if err := q.Row(ctx, db).Scan(&n); err != nil || n != i {
					t.Errorf("read %d: %d %v", i, n, err)
				}
			}
		})
	}
	wg.Wait()
	ctx := p.Context(t.Context(), db)
	// Hold five transactions simultaneously so every connection sees every query.
	for range 5 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		defer Bind(ctx, db, tx)()
		for i, q := range queries {
			var n int
			if err := q.Row(ctx, tx).Scan(&n); err != nil || n != i {
				t.Fatalf("tx read %d: %d %v", i, n, err)
			}
		}
	}
	if db.Stats().OpenConnections != 5 || c.opened.Load() != 40 || c.direct.Load() != 0 {
		t.Fatalf("connections %d prepared %d direct %d", db.Stats().OpenConnections, c.opened.Load(), c.direct.Load())
	}
}
func TestReadLifecycle(t *testing.T) {
	db, c := openDB(t)
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE grants(id INTEGER)")
	exec("INSERT INTO grants VALUES(1)")
	const allowed Query = "SELECT EXISTS(SELECT 1 FROM grants)"
	const shape Query = "SELECT * FROM grants"
	p := New(db, [8]Query{allowed, shape})
	defer p.Close()
	ctx = p.Context(ctx, db)
	check := func(row *sql.Row, want int) {
		t.Helper()
		var n int
		if err := row.Scan(&n); err != nil || n != want {
			t.Fatalf("want %d got %d: %v", want, n, err)
		}
	}
	check(allowed.Row(ctx, db), 1)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	release := Bind(ctx, db, tx)
	check(allowed.Row(ctx, tx), 1)
	if _, err := tx.ExecContext(ctx, "DELETE FROM grants"); err != nil {
		t.Fatal(err)
	}
	check(allowed.Row(ctx, tx), 0)
	check(tx.QueryRowContext(ctx, string(allowed)), 0)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	release()
	check(allowed.Row(ctx, db), 1)
	check(shape.Row(ctx, db), 1)
	exec("ALTER TABLE grants ADD COLUMN label TEXT DEFAULT 'new'")
	var n int
	var label string
	if err := shape.Row(ctx, db).Scan(&n, &label); err != nil || label != "new" {
		t.Fatalf("schema: %v %q", err, label)
	}
	exec("DELETE FROM grants")
	check(allowed.Row(ctx, db), 0)
	exec("DROP TABLE grants")
	before := c.direct.Load()
	if err := allowed.Row(ctx, db).Scan(&n); err == nil || before != c.direct.Load() {
		t.Fatal("failed read must not retry")
	}
	p.Close()
	if db.Stats().WaitCount != 0 {
		t.Fatal(db.Stats())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db.Stats().OpenConnections != 0 || c.opened.Load() != c.closed.Load() {
		t.Fatalf("leaked connections or statements: %v %d %d", db.Stats(), c.opened.Load(), c.closed.Load())
	}
}
func TestDirectFallback(t *testing.T) {
	db, c := openDB(t)
	other, c2 := openDB(t)
	const q Query = "SELECT 1"
	p := New(db, [8]Query{q})
	defer p.Close()
	ctx := p.Context(t.Context(), db)
	type wrapper struct{ *sql.DB }
	var n int
	for _, row := range []*sql.Row{q.Row(ctx, wrapper{db}), q.Row(ctx, other), q.Row(t.Context(), db)} {
		if err := row.Scan(&n); err != nil || n != 1 {
			t.Fatal(err)
		}
	}
	c.reject.Store(true)
	bad := New(db, [8]Query{q})
	defer bad.Close()
	if err := q.Row(bad.Context(t.Context(), db), db).Scan(&n); err != nil || c.direct.Load() != 3 || c2.direct.Load() != 1 {
		t.Fatalf("fallback: %v %d %d", err, c.direct.Load(), c2.direct.Load())
	}
}

func TestCanceledFirstRequest(t *testing.T) {
	db, c := openDB(t)
	const q Query = "SELECT 1"
	p := New(db, [8]Query{q})
	defer p.Close()
	first, cancel := context.WithCancel(t.Context())
	cancel()
	var value int
	if err := q.Row(p.Context(first, db), db).Scan(&value); !errors.Is(err, context.Canceled) {
		t.Fatalf("first read: %v", err)
	}
	if err := q.Row(p.Context(t.Context(), db), db).Scan(&value); err != nil || value != 1 || c.opened.Load() != 1 || c.direct.Load() != 0 {
		t.Fatalf("second read: %v value=%d prepares=%d direct=%d", err, value, c.opened.Load(), c.direct.Load())
	}
}

func TestCloseDuringRequest(t *testing.T) {
	db, c := openDB(t)
	const q Query = "SELECT 1"
	p := New(db, [8]Query{q})
	ctx := p.Context(t.Context(), db)
	var value int
	if err := q.Row(ctx, db).Scan(&value); err != nil || value != 1 {
		t.Fatal(err)
	}
	// Hold an active reader so Close overlaps a request between access checks.
	rows, err := q.Rows(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	<-done
	if err := q.Row(ctx, db).Scan(&value); err == nil {
		t.Fatal("allowed after shutdown")
	}
	if rows, err := q.Rows(ctx, db); err == nil {
		rows.Close()
		t.Fatal("listed after shutdown")
	}
	if c.direct.Load() != 0 {
		t.Fatal("retried directly")
	}
}

func TestUnboundTransactionSeesRevocation(t *testing.T) {
	db, c := openDB(t)
	const q Query = "SELECT EXISTS(SELECT 1 FROM grants)"
	if _, err := db.Exec("CREATE TABLE grants(id INTEGER); INSERT INTO grants VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	p := New(db, [8]Query{q})
	defer p.Close()
	ctx := p.Context(t.Context(), db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var allowed bool
	if err := q.Row(ctx, tx).Scan(&allowed); err != nil || !allowed {
		t.Fatalf("initial: %v %v", allowed, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM grants"); err != nil {
		t.Fatal(err)
	}
	if err := q.Row(ctx, tx).Scan(&allowed); err != nil || allowed || c.direct.Load() != 2 {
		t.Fatalf("revoked: %v %v direct=%d", allowed, err, c.direct.Load())
	}
}
