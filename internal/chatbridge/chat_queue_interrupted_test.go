package chatbridge

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stepDB opens the database file of db again and calls before in front of
// every statement, with its own context, and after behind every write. The
// database itself stays healthy: a test ends the caller's time or request at
// one exact step.
func stepDB(t *testing.T, db *sql.DB, before func(ctx context.Context, query string) error, after func(query string) error) *sql.DB {
	t.Helper()
	var seq int
	var name, file string
	if err := db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &file); err != nil || file == "" {
		t.Fatalf("database file %q: %v", file, err)
	}
	step := sql.OpenDB(&stepConnector{driver: db.Driver(), before: before, after: after,
		dsn: file + "?_pragma=busy_timeout(30000)&_pragma=foreign_keys(1)&_txlock=immediate"})
	t.Cleanup(func() { _ = step.Close() })
	return step
}

type stepConnector struct {
	driver driver.Driver
	dsn    string
	before func(context.Context, string) error
	after  func(string) error
}

func (c *stepConnector) Driver() driver.Driver { return c.driver }

func (c *stepConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &stepConn{sqliteConn: conn.(sqliteConn), c: c}, nil
}

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
}

type stepConn struct {
	sqliteConn
	c *stepConnector
}

func (s *stepConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if s.c.before != nil {
		if err := s.c.before(ctx, query); err != nil {
			return nil, err
		}
	}
	res, err := s.sqliteConn.ExecContext(ctx, query, args)
	if err == nil && s.c.after != nil {
		err = s.c.after(query)
	}
	return res, err
}

func (s *stepConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if s.c.before != nil {
		if err := s.c.before(ctx, query); err != nil {
			return nil, err
		}
	}
	return s.sqliteConn.QueryContext(ctx, query, args)
}

func enqueueForTest(t *testing.T, b *Bridge, text string) string {
	t.Helper()
	b.tryMarkRunStart(queueChat)
	defer b.markRunEnd(queueChat)
	ctx := context.Background()
	q, err := b.enqueueMessage(ctx, "user-1", queueChat, "agent-1", text, ws.ChatMessageOption{HumanAuthority: b.currentAuthority(ctx, "user-1", queueChat, nil)}, false)
	if err != nil {
		t.Fatal(err)
	}
	return q.ItemID
}

// The author's connection closes right after "Send now" claimed the message.
// The message runs once, without a restart and without the sweep.
func TestQueue_InterruptedClaimStillRuns(t *testing.T) {
	t.Parallel()
	b, store, _, ctr, conv, db := queueBridgeDB(t, queueChatInfo())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var claims atomic.Int32
	b.SetChatQueue(chatqueue.NewStore(stepDB(t, db, nil, func(query string) error {
		if strings.Contains(query, "SET state = 'starting'") && claims.Add(1) == 1 {
			cancel()
		}
		return nil
	})), nil)
	id := enqueueForTest(t, b, "sent now")
	t.Cleanup(func() {
		if it, err := store.Get(context.Background(), queueChat, id); t.Failed() && err == nil {
			t.Logf("the message was left %s", it.State)
		}
	})
	if started, err := b.SendQueuedNow(ctx, queueChat, id, "user-1"); started || err == nil {
		t.Fatalf("send now = %v, %v, want the interrupted claim to fail", started, err)
	}
	waitForWithin(t, 15*time.Second, "the message to run", func() bool { return userTurns(t, conv, "sent now") == 1 && !b.runInFlight(queueChat) })
	time.Sleep(300 * time.Millisecond)
	if n, starts := userTurns(t, conv, ""), ctr.starts.Load(); n != 1 || starts != 1 {
		t.Fatalf("%d messages saved and %d runs started, want one each", n, starts)
	}
}

// The time runs out while a claimed message is read. The claim is undone, so
// the sweep finds the message, and it runs once.
func TestQueue_TimedOutClaimIsUndone(t *testing.T) {
	t.Parallel()
	b, store, _, ctr, conv, db := queueBridgeDB(t, queueChatInfo())
	id := enqueueForTest(t, b, "waits")
	var claimed, reads atomic.Int32
	b.SetChatQueue(chatqueue.NewStore(stepDB(t, db, func(ctx context.Context, query string) error {
		if claimed.Load() > 0 && strings.HasPrefix(query, "SELECT id, chat_id") && reads.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}, func(query string) error {
		if strings.Contains(query, "SET state = 'starting'") {
			claimed.Add(1)
		}
		return nil
	})), nil)
	ctx := context.Background()
	if _, err := db.Exec(`UPDATE chat_queued_messages SET agent_id = ''`); err != nil {
		t.Fatal(err)
	}
	b.drainQueue(queueChat)
	if it, err := store.Get(ctx, queueChat, id); err != nil || it.State != chatqueue.StateQueued || reads.Load() != 1 {
		t.Fatalf("after the timed out claim: %+v, %v, %d reads, want queued", it, err, reads.Load())
	}
	b.drainStrandedChats(ctx, 0)
	waitForWithin(t, 15*time.Second, "the message to run", func() bool { return userTurns(t, conv, "waits") == 1 && !b.runInFlight(queueChat) })
	time.Sleep(300 * time.Millisecond)
	if n, starts := userTurns(t, conv, ""), ctr.starts.Load(); n != 1 || starts != 1 {
		t.Fatalf("%d messages saved and %d runs started, want one each", n, starts)
	}
}
