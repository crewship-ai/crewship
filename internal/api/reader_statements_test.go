package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/url"
	"testing"

	"modernc.org/sqlite"
)

// Audience matrices execute the same large predicates for many different
// people. Keep only the compiled statements on each SQLite connection. Each
// request binds its own parameters and reads the live rows of this test's
// private file, including changes made between requests by the fixture.
func readerDB(t *testing.T, fixture *sql.DB) *sql.DB {
	t.Helper()
	return preparedFixtureDB(t, fixture, "mode=ro&_pragma=query_only(ON)")
}

// Journal and routine reads record oversight. Keep their real writes on the
// test's private file and run those readers in the original serial order.
func auditedReaderDB(t *testing.T, fixture *sql.DB) *sql.DB {
	t.Helper()
	return preparedFixtureDB(t, fixture, "mode=rw&_txlock=immediate")
}

func preparedFixtureDB(t *testing.T, fixture *sql.DB, mode string) *sql.DB {
	t.Helper()
	var path string
	if err := fixture.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil || path == "" {
		t.Fatalf("reader fixture needs a private database file: %v", err)
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: mode + "&_pragma=foreign_keys(ON)&_pragma=busy_timeout(30000)"}
	base, err := sqlite.NewConnector(u.String())
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(readerConnector{base})
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(5)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

type readerConnector struct{ driver.Connector }

func (c readerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &readerConn{readerDriver: conn.(readerDriver), idle: make(map[string]readerStmt)}, nil
}

// Expose the standard PrepareContext path to database/sql for both direct
// queries and explicit prepares. It serializes access to a driver connection
// and closes the statement after its rows. Never lend out an in-use handle.
type readerDriver interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
	driver.SessionResetter
	driver.Validator
}

type readerConn struct {
	readerDriver
	idle map[string]readerStmt
}

type readerStmt interface {
	driver.Stmt
	driver.StmtQueryContext
	driver.StmtExecContext
}

func (c *readerConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt := c.idle[query]
	if stmt == nil {
		raw, err := c.readerDriver.(driver.ConnPrepareContext).PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		stmt = raw.(readerStmt)
	} else {
		delete(c.idle, query)
	}
	return &borrowedReaderStmt{stmt, c, query}, nil
}

type borrowedReaderStmt struct {
	readerStmt
	conn  *readerConn
	query string
}

func (s *borrowedReaderStmt) Close() error {
	if len(s.conn.idle) >= 64 || s.conn.idle[s.query] != nil {
		return s.readerStmt.Close()
	}
	s.conn.idle[s.query] = s.readerStmt
	return nil
}

func (c *readerConn) Close() error {
	var err error
	for _, stmt := range c.idle {
		err = errors.Join(err, stmt.Close())
	}
	return errors.Join(err, c.readerDriver.Close())
}

func TestReaderStatementsRebindAndSeeChanges(t *testing.T) {
	writer := setupTestDB(t)
	mustExec(t, writer, "CREATE TABLE reader_fixture(id INTEGER PRIMARY KEY, label TEXT)")
	mustExec(t, writer, "INSERT INTO reader_fixture VALUES(1,'first'),(2,'second')")
	reader := readerDB(t, writer)
	reader.SetMaxOpenConns(1)
	check := func(id int, want string) {
		t.Helper()
		var got string
		if err := reader.QueryRowContext(t.Context(), "SELECT label FROM reader_fixture WHERE id=?", id).Scan(&got); err != nil || got != want {
			t.Fatalf("read %d: got %q, want %q, error %v", id, got, want, err)
		}
	}
	check(1, "first")
	check(2, "second")
	if _, err := reader.ExecContext(t.Context(), "DELETE FROM reader_fixture"); err == nil {
		t.Fatal("reader changed the fixture")
	}
	mustExec(t, writer, "UPDATE reader_fixture SET label='changed' WHERE id=1")
	check(1, "changed")
}
