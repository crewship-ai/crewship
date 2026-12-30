package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func withMetrics(m *handleMetrics) Option { return func(o *openOptions) { o.metrics = m } }

// instrumentedTestDB counts no statement as slow until the case sets its own
// threshold: on a busy machine creating the database is slow as well, and its
// line would take the only one of the interval.
func instrumentedTestDB(t *testing.T, opts ...Option) (*DB, *handleMetrics) {
	t.Helper()
	m := newHandleMetrics("test", true)
	m.threshold = time.Hour
	return checkpointTestDB(t, append(opts, withMetrics(m))...), m
}

// A wrapper that drops an optional interface makes database/sql fall back to
// another code path without an error, and one that adds an interface changes
// argument handling. Both directions are compared against the real driver.
func TestInstrumentedDriverForwardsEveryMethod(t *testing.T) {
	m := newHandleMetrics("test", false)
	base, err := sqlite.NewConnector(filepath.Join(t.TempDir(), "methods.db"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := (&instrumentedConnector{Connector: base, metrics: m}).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	wrapped, ok := conn.(*instrumentedConn)
	if !ok {
		t.Fatalf("connection is %T: the driver no longer satisfies sqliteConn", conn)
	}
	stmt, err := wrapped.PrepareContext(t.Context(), `SELECT 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	rows, err := wrapped.QueryContext(t.Context(), `SELECT 1`, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tx, err := wrapped.BeginTx(t.Context(), driver.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	for _, pair := range []struct {
		name         string
		raw, wrapper any
		extra        string
	}{
		{"conn", wrapped.sqliteConn, conn, "Unwrap"},
		{"stmt", stmt.(*instrumentedStmt).sqliteStmt, stmt, ""},
		{"rows", rows.(*instrumentedRows).sqliteRows, rows, ""},
		{"tx", tx.(*instrumentedTx).Tx, tx, ""},
	} {
		raw, wrapper := reflect.TypeOf(pair.raw), reflect.TypeOf(pair.wrapper)
		for method := range raw.Methods() {
			// Promoted from the mutex embedded in the driver's connection.
			if method.Name == "Lock" || method.Name == "Unlock" || method.Name == "TryLock" {
				continue
			}
			if _, ok := wrapper.MethodByName(method.Name); !ok {
				t.Errorf("%s: driver method %s is hidden by the wrapper", pair.name, method.Name)
			}
		}
		for method := range wrapper.Methods() {
			if _, ok := raw.MethodByName(method.Name); !ok && method.Name != pair.extra {
				t.Errorf("%s: wrapper adds %s, which the driver does not implement", pair.name, method.Name)
			}
		}
	}
}

func TestInstrumentedConnKeepsRawAccessAndDriverErrors(t *testing.T) {
	db, _ := instrumentedTestDB(t)
	if _, err := db.Exec(`INSERT INTO t (id, blob) VALUES ('a', 'x')`); err != nil {
		t.Fatal(err)
	}

	snapshot, err := SnapshotToMemory(t.Context(), db.DB)
	if err != nil {
		t.Fatalf("online backup through Raw: %v", err)
	}
	defer snapshot.Close()
	var n int
	if err := snapshot.DB.QueryRow(`SELECT COUNT(*) FROM t`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("snapshot rows = %d, %v", n, err)
	}

	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if limit, err := sqlite.Limit(conn, sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, -1); err != nil || limit <= 0 {
		t.Errorf("sqlite.Limit = %d, %v", limit, err)
	}

	const duplicate = `INSERT INTO t (id, blob) VALUES (?, 'y')`
	stmt, err := conn.PrepareContext(t.Context(), duplicate)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	_, execErr := conn.ExecContext(t.Context(), duplicate, "a")
	_, stmtErr := stmt.Exec("a")
	queryErr := conn.QueryRowContext(t.Context(), duplicate+` RETURNING id`, "a").Scan(new(string))
	for name, err := range map[string]error{"exec": execErr, "stmt": stmtErr, "query": queryErr} {
		var native *sqlite.Error
		if !errors.As(err, &native) || native.Code() != sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY {
			t.Errorf("%s: error %v (%T) is not the driver's constraint error", name, err, err)
		}
	}
}

func TestWriteTransactionsRecordWaitAndHold(t *testing.T) {
	db, m := instrumentedTestDB(t)
	counts := func() (wait, held uint64) {
		return m.writeWait.snapshot().Count, m.writeHeld.snapshot().Count
	}
	expect := func(step string, wait, held uint64) {
		t.Helper()
		if w, h := counts(); w != wait || h != held {
			t.Errorf("%s: waits = %d, holds = %d; want %d, %d", step, w, h, wait, held)
		}
	}

	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	expect("open transaction", 1, 0)

	// A refused writer waited as well; its whole busy_timeout must show.
	const patience = 60 * time.Millisecond
	contender := newHandleMetrics("contender", false)
	second, err := Open("file:"+db.Path(), WithBusyTimeout(patience), withMetrics(contender))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.BeginTx(t.Context(), nil); err == nil {
		t.Fatal("a second writer began while the first held the lock")
	}
	if wait := contender.writeWait.snapshot(); wait.Count != 1 || wait.Seconds < patience.Seconds()/2 {
		t.Errorf("refused writer recorded %+v, want one wait near %s", wait, patience)
	}
	if held := contender.writeHeld.snapshot(); held.Count != 0 {
		t.Errorf("refused writer recorded %d holds", held.Count)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect("commit", 1, 1)

	if tx, err = db.BeginTx(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	expect("rollback", 2, 2)

	if tx, err = db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	expect("read-only transaction", 2, 2)

	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, query := range []string{"BEGIN IMMEDIATE", "COMMIT", "begin immediate transaction;", "ROLLBACK", "BEGIN", "END"} {
		if _, err := conn.ExecContext(t.Context(), query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	expect("hand-driven transactions", 4, 4)

	// Discarding the connection is how callers get rid of a transaction they
	// could not roll back. The lock is released by the close.
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	expect("discarded connection", 5, 5)
}

// allowSlowLog lets the next slow statement write a line, whatever was logged
// a moment ago.
func (m *handleMetrics) allowSlowLog() { m.lastLog.Store(-int64(time.Hour)) }

func captureDefaultLog(t *testing.T) *checkpointLogCapture {
	t.Helper()
	logs := &checkpointLogCapture{}
	previous := slog.Default()
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func TestSlowStatementsAreCountedAndLoggedWithoutContent(t *testing.T) {
	db, m := instrumentedTestDB(t)
	m.threshold = 0
	logs := captureDefaultLog(t)

	m.allowSlowLog()
	const secret = "customer-secret"
	if _, err := db.Exec(`INSERT INTO t (id, blob) VALUES ('literal-secret', ?)`, secret); err != nil {
		t.Fatal(err)
	}
	m.allowSlowLog()
	if err := WithTx(t.Context(), db.DB, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	m.allowSlowLog()
	if err := db.QueryRow(`SELECT blob FROM t WHERE blob = ?`, secret).Scan(new(string)); err != nil {
		t.Fatal(err)
	}

	slow := m.snapshot().Slow
	for op, want := range map[string]uint64{"insert": 1, "commit": 1, "select": 1, "update": 0} {
		if slow[op] != want {
			t.Errorf("slow[%s] = %d, want %d", op, slow[op], want)
		}
	}
	if len(logs.records) != 3 {
		t.Fatalf("logged %d lines, want 3", len(logs.records))
	}
	for i, op := range []string{"insert", "commit", "select"} {
		attrs := map[string]string{}
		logs.records[i].Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		if attrs["op"] != op || !strings.HasPrefix(attrs["caller"], "internal/database.TestSlowStatements") {
			t.Errorf("line %d = %v, want op %s from this test", i, attrs, op)
		}
		text := logs.records[i].Message + fmt.Sprint(attrs)
		for _, leak := range []string{"secret", "VALUES", "FROM"} {
			if strings.Contains(text, leak) {
				t.Errorf("line %d leaks %q: %s", i, leak, text)
			}
		}
	}

	// Inside the interval the line is dropped, but neither the count nor the
	// number of dropped lines is lost.
	m.lastLog.Store(int64(monotonic() + time.Hour))
	for range 2 {
		if _, err := db.Exec(`DELETE FROM t`); err != nil {
			t.Fatal(err)
		}
	}
	if len(logs.records) != 3 || m.snapshot().Slow["delete"] != 2 {
		t.Errorf("lines = %d, deletes = %d; want 3 and 2", len(logs.records), m.snapshot().Slow["delete"])
	}
	m.allowSlowLog()
	if _, err := db.Exec(`DELETE FROM t`); err != nil {
		t.Fatal(err)
	}
	var suppressed int64
	logs.records[len(logs.records)-1].Attrs(func(a slog.Attr) bool {
		if a.Key == "suppressed" {
			suppressed = a.Value.Int64()
		}
		return true
	})
	if suppressed != 2 {
		t.Errorf("suppressed = %d, want 2", suppressed)
	}
}

// SQLite does most of the work of a streaming query between rows, after Query
// has already returned.
func TestSlowStatementsLastUntilRowsAreClosed(t *testing.T) {
	db, m := instrumentedTestDB(t)
	logs := captureDefaultLog(t)
	rows, err := db.Query(`SELECT 1 UNION ALL SELECT (
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 300000) SELECT COUNT(*) FROM n)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal(rows.Err())
	}
	if got := m.snapshot().Slow["select"]; got != 0 {
		t.Errorf("an open query was already counted: %d", got)
	}
	m.allowSlowLog()
	m.threshold = 5 * time.Millisecond
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := m.snapshot().Slow["select"]; got != 1 {
		t.Errorf("slow selects = %d, want 1", got)
	}
	if len(logs.records) != 1 {
		t.Errorf("logged %d lines, want 1", len(logs.records))
	}
}

func TestOfflineHandlesDoNotLogSlowStatements(t *testing.T) {
	if otherMetrics.log || !mainMetrics.log || !acceptanceMetrics.log {
		t.Fatalf("log flags: other=%v main=%v acceptance=%v", otherMetrics.log, mainMetrics.log, acceptanceMetrics.log)
	}
}

func TestCheckpointRecordsModeDurationAndBusy(t *testing.T) {
	db := checkpointTestDB(t, WithBusyTimeout(20*time.Millisecond))
	fillWAL(t, db, 10)
	passive, truncate := CheckpointMetrics()[0], CheckpointMetrics()[1]

	if _, err := Checkpoint(t.Context(), db, CheckpointPassive); err != nil {
		t.Fatal(err)
	}
	if got := CheckpointMetrics()[0]; got.OK != passive.OK+1 || got.Duration.Count != passive.Duration.Count+1 {
		t.Errorf("passive = %+v, before %+v", got, passive)
	}

	// A reader pinned to an old snapshot keeps TRUNCATE from finishing.
	reader, err := db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	if err := reader.QueryRow(`SELECT COUNT(*) FROM t`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM t`); err != nil {
		t.Fatal(err)
	}
	res, err := Checkpoint(t.Context(), db, CheckpointTruncate)
	if err != nil || !res.Busy {
		t.Fatalf("truncate beside a reader = %+v, %v; want busy", res, err)
	}
	if got := CheckpointMetrics()[1]; got.Busy != truncate.Busy+1 || got.OK != truncate.OK || got.Duration.Count != truncate.Duration.Count+1 {
		t.Errorf("truncate = %+v, before %+v", got, truncate)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Checkpoint(ctx, db, CheckpointTruncate); err == nil {
		t.Fatal("a cancelled checkpoint succeeded")
	}
	if got := CheckpointMetrics()[1]; got.Failed != truncate.Failed+1 {
		t.Errorf("failed = %d, want %d", got.Failed, truncate.Failed+1)
	}
}

func TestSharedCheckpointerFollowsTheFileNotItsSpelling(t *testing.T) {
	db := checkpointTestDB(t, WithManagedWAL())
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(db.Path()), link); err != nil {
		t.Fatal(err)
	}
	shared, err := Open("file:"+filepath.Join(link, filepath.Base(db.Path())), WithSharedCheckpointer())
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	other := checkpointTestDB(t, WithSharedCheckpointer())
	frames := func(d *DB) (n int) {
		t.Helper()
		if err := d.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if got := frames(shared); got != 1000 {
		t.Errorf("before the checkpointer: %d frames, want SQLite's 1000", got)
	}
	stop := StartCheckpointerAsync(db, quietLogger(), CheckpointerConfig{Interval: time.Hour})
	defer stop()
	if got := frames(shared); got != 0 {
		t.Errorf("beside the checkpointer: %d frames, want 0", got)
	}
	if got := frames(other); got != 1000 {
		t.Errorf("a different file followed this checkpointer: %d frames", got)
	}
	stop()
	if got := frames(shared); got != 1000 {
		t.Errorf("after the checkpointer stopped: %d frames, want 1000", got)
	}
}

// BenchmarkInstrumentedDriver compares the wrapper with the bare driver on the
// same DSN. "point" is the worst case: the cheapest statement there is.
func BenchmarkInstrumentedDriver(b *testing.B) {
	for _, wrapped := range []bool{false, true} {
		name := "bare"
		if wrapped {
			name = "instrumented"
		}
		dsn := filepath.Join(b.TempDir(), name+".db") + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
		connector, err := sqlite.NewConnector(dsn)
		if err != nil {
			b.Fatal(err)
		}
		if wrapped {
			connector = &instrumentedConnector{Connector: connector, metrics: newHandleMetrics("bench", false)}
		}
		db := sql.OpenDB(connector)
		b.Cleanup(func() { db.Close() })
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT);
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 1000)
			INSERT INTO t SELECT i, 'value' FROM n`); err != nil {
			b.Fatal(err)
		}
		var id int
		var v string
		b.Run("point/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := db.QueryRow(`SELECT id, v FROM t WHERE id = ?`, 500).Scan(&id, &v); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("scan1000/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rows, err := db.Query(`SELECT id, v FROM t`)
				if err != nil {
					b.Fatal(err)
				}
				for rows.Next() {
					if err := rows.Scan(&id, &v); err != nil {
						b.Fatal(err)
					}
				}
				if err := rows.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("write/"+name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if err := WithTx(b.Context(), db, func(tx *sql.Tx) error {
					_, err := tx.Exec(`UPDATE t SET v = 'other' WHERE id = ?`, 500)
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
