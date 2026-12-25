// Package accessreads reuses fixed SQL statements for Craft access checks.
// Every call still reads the supplied database or transaction.
package accessreads

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"time"
)

// Query is the unchanged text of a fixed read. Only the eight queries named
// when the pool is opened can acquire a statement.
type Query string

type Pool struct {
	db           *sql.DB
	queries      [8]Query
	once         sync.Once
	closed       atomic.Bool
	stmts        map[Query]*sql.Stmt
	transactions sync.Map // active *sql.Tx opened on db, removed on return
}

func New(db *sql.DB, queries [8]Query) *Pool {
	return &Pool{db: db, queries: queries}
}

type contextKey struct{}

// Context runs at the request boundary before any transaction. Preparing
// through db inside a transaction can deadlock a one-connection pool.
func (p *Pool) Context(ctx context.Context, db *sql.DB) context.Context {
	if p == nil || db == nil || db != p.db {
		return ctx
	}
	p.once.Do(func() {
		// One canceled caller must not disable reuse for the pool lifetime.
		prep, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		p.stmts = make(map[Query]*sql.Stmt, len(p.queries))
		for _, q := range p.queries {
			if q == "" || p.stmts[q] != nil {
				continue
			}
			if s, err := db.PrepareContext(prep, string(q)); err == nil {
				p.stmts[q] = s
			}
		}
	})
	return context.WithValue(ctx, contextKey{}, p)
}

func (p *Pool) Close() {
	if p == nil || p.closed.Swap(true) {
		return
	}
	p.once.Do(func() {})
	for _, s := range p.stmts {
		s.Close()
	}
}

// Bind records the transaction's pool at BeginTx. A callback can carry
// the original request context even when its caller opened the transaction.
// Never infer ownership from the request or unwrap a counting reader.
func Bind(ctx context.Context, db *sql.DB, tx *sql.Tx) func() {
	p, _ := ctx.Value(contextKey{}).(*Pool)
	if p == nil || p.db != db {
		return func() {}
	}
	p.transactions.Store(tx, struct{}{})
	return func() { p.transactions.Delete(tx) }
}

func (q Query) statement(ctx context.Context, reader any) (*sql.Stmt, context.Context) {
	p, _ := ctx.Value(contextKey{}).(*Pool)
	if p == nil {
		return nil, ctx
	}
	// Do not turn shutdown into a direct read on a still-open database.
	if p.closed.Load() {
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		return nil, stopped
	}
	s := p.stmts[q]
	if s == nil {
		return nil, ctx
	}
	switch r := reader.(type) {
	case *sql.DB:
		if r == p.db {
			return s, ctx
		}
	case *sql.Tx:
		if _, ok := p.transactions.Load(r); ok {
			// database/sql closes the bound statement on commit or rollback.
			return r.StmtContext(ctx, s), ctx
		}
	}
	return nil, ctx
}

// Fall back only before execution. A failed read is final.
func (q Query) Row(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, args ...any) *sql.Row {
	s, ctx := q.statement(ctx, reader)
	if s != nil {
		return s.QueryRowContext(ctx, args...)
	}
	return reader.QueryRowContext(ctx, string(q), args...)
}

func (q Query) Rows(ctx context.Context, reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, args ...any) (*sql.Rows, error) {
	s, ctx := q.statement(ctx, reader)
	if s != nil {
		return s.QueryContext(ctx, args...)
	}
	return reader.QueryContext(ctx, string(q), args...)
}
