package chatqueue

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
)

func seedNetworkWait(t *testing.T) *sql.DB {
	t.Helper()
	db := queueTestDB(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('member','ws','alice','OWNER')`)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "chat", "alice", nil)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v %v", receipt, err)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO work_items(id,workspace_id,source,source_ref,domain_kind,agent_id,crew_id,session_id,authorized_by_user_id,state,eligible_at,created_at,updated_at) VALUES('work','ws','chat','trigger','host_chat_turn','agent','crew','chat','alice','running','now','now','now')`)
	exec(`INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('run','work',1,0,'worker','later','now','now')`)
	exec(`INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('request','crew','docs.example.org',443,'pending_idle','now','now')`)
	exec(`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority) VALUES('request','run','chat','agent',?)`, string(raw))
	return db
}

func TestNetworkWaitResumesOnceAfterReleaseAndActivation(t *testing.T) {
	db := seedNetworkWait(t)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int) {
		t.Helper()
		store := NewStore(db)
		chats, err := store.QueueReadyNetworkRuns(t.Context())
		if err != nil || len(chats) != want {
			t.Fatalf("wake=%v err=%v want=%d", chats, err, want)
		}
		items, err := store.List(t.Context(), "chat")
		if err != nil || len(items) != want {
			t.Fatalf("queue=%v err=%v", items, err)
		}
	}
	check(0)
	exec(`UPDATE crew_network_requests SET state='active'`)
	check(0)
	exec(`UPDATE work_items SET state='succeeded'`)
	exec(`UPDATE work_attempts SET ended_at='now'`)
	check(1)
	check(1)
}

func TestNetworkWaitFullChatDoesNotExhaustSweepBatch(t *testing.T) {
	ctx := t.Context()
	db := seedNetworkWait(t)
	store := NewStore(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE crew_network_requests SET state='active'`)
	for i := range MaxQueuedPerChat {
		// Paused messages also take up queue capacity.
		exec(`INSERT INTO chat_queued_messages(id,chat_id,user_id,content,position,state,created_at,updated_at)
			VALUES (?, 'chat', 'alice', 'ordinary message', ?, 'paused', 'now', 'now')`, fmt.Sprintf("message-%02d", i), i+1)
	}
	receipt, err := chataudience.CaptureTrusted(ctx, db, "other", "alice", nil)
	if err != nil || receipt == nil {
		t.Fatalf("receipt for other chat: %v, %v", receipt, err)
	}
	otherAuthority, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	// Fifty-one runs for the full chat sort before the run that can be queued.
	for i := range 52 {
		runID := fmt.Sprintf("run-%02d", i)
		chatID := "chat"
		if i == 51 {
			chatID = "other"
		}
		exec(`INSERT INTO work_items(id,workspace_id,source,source_ref,domain_kind,agent_id,crew_id,session_id,authorized_by_user_id,state,eligible_at,created_at,updated_at)
			VALUES (?, 'ws', 'chat', ?, 'host_chat_turn', 'agent', 'crew', ?, 'alice', 'succeeded', 'now', 'now', 'now')`, runID, runID, chatID)
		exec(`INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at)
			VALUES (?, ?, 1, 0, 'worker', 'later', 'now', 'now', 'now')`, runID, runID)
		if chatID == "other" {
			exec(`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority)
				VALUES ('request', ?, 'other', 'agent', ?)`, runID, string(otherAuthority))
		} else {
			exec(`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority)
				SELECT request_id, ?, chat_id, agent_id, wait_authority FROM crew_network_request_runs WHERE run_id='run'`, runID)
		}
	}
	sweep := func(want ...string) {
		t.Helper()
		got, err := store.QueueReadyNetworkRuns(ctx)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("wake=%v, err=%v, want %v", got, err, want)
		}
	}
	sweep("other")
	sweep("other")
	if err := store.Delete(ctx, "chat", "message-00"); err != nil {
		t.Fatal(err)
	}
	sweep("chat", "other")
	sweep("chat", "other")

	for chat, wantSize := range map[string]int{"chat": MaxQueuedPerChat, "other": 1} {
		items, err := store.List(ctx, chat)
		if err != nil || len(items) != wantSize {
			t.Fatalf("queue for %s: len=%d, err=%v, want %d", chat, len(items), err, wantSize)
		}
		continuations := 0
		for _, item := range items {
			if item.NetworkContinuation {
				continuations++
			}
		}
		if continuations != 1 {
			t.Fatalf("queue for %s has %d continuations, want 1", chat, continuations)
		}
	}
}

func TestNetworkWaitClosesWhenAttemptFails(t *testing.T) {
	for _, state := range []string{"failed", "expired", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			db := seedNetworkWait(t)
			if _, err := db.Exec(`UPDATE work_items SET state=?`, state); err != nil {
				t.Fatal(err)
			}
			chats, err := NewStore(db).QueueReadyNetworkRuns(t.Context())
			if err != nil || len(chats) != 0 {
				t.Fatal(chats, err)
			}
			var closed bool
			if err := db.QueryRow(`SELECT wait_closed_reason=? AND wait_authority IS NULL AND queued_message_id IS NULL FROM crew_network_request_runs`, state).Scan(&closed); err != nil || !closed {
				t.Fatal(closed, err)
			}
		})
	}
}

func TestNetworkWaitWakeBatchAdvancesPastBusyChats(t *testing.T) {
	ctx := t.Context()
	db := seedNetworkWait(t)
	store := NewStore(db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE crew_network_requests SET state='active'`)
	var chats []string
	for i := range 51 {
		chat := fmt.Sprintf("ready-%02d", i)
		exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin)
			VALUES (?, 'ws', 'agent', 'alice', 'CHAT', 'UI')`, chat)
		receipt, err := chataudience.CaptureTrusted(ctx, db, chat, "alice", nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt for %s: %v, %v", chat, receipt, err)
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		queuedItems := 1
		if i == 0 {
			queuedItems = 2 // Two continuations for one chat consume only one wake slot.
		}
		for position := range queuedItems {
			item, err := store.EnqueueWithAuthority(ctx, chat, "alice", "continue", nil, 0, string(raw))
			if err != nil {
				t.Fatal(err)
			}
			exec(`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority,queued_message_id)
				VALUES ('request', ?, ?, 'agent', ?, ?)`, fmt.Sprintf("%s-%d", chat, position), chat, string(raw), item.ID)
		}
		chats = append(chats, chat)
	}
	sweep := func(want []string) {
		t.Helper()
		got, err := store.QueueReadyNetworkRuns(ctx)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("wake=%v, err=%v, want %v", got, err, want)
		}
	}
	sweep(chats[:50])
	// Busy chats do not claim their notified items. Their rows are still queued
	// when the next sweep must let the first idle chat through.
	sweep(chats[50:])
	item, ok, err := store.ClaimNext(ctx, chats[50])
	if err != nil || !ok || !item.NetworkContinuation {
		t.Fatalf("claim for %s: %+v, %t, %v", chats[50], item, ok, err)
	}
	sweep(chats[:50])
	// Revocation keeps the queued messages from being woken after wrapping.
	exec(`UPDATE crew_network_requests SET state='revoked'`)
	sweep(nil)
}

func TestNetworkWaitRevocationBeforeClaim(t *testing.T) {
	db := seedNetworkWait(t)
	store := NewStore(db)
	for _, q := range []string{`UPDATE work_items SET state='succeeded'`, `UPDATE work_attempts SET ended_at='now'`, `UPDATE crew_network_requests SET state='active'`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if chats, err := store.QueueReadyNetworkRuns(t.Context()); err != nil || len(chats) != 1 {
		t.Fatal(chats, err)
	}
	// Simulate an existing queued row from an older process. The claim itself checks it.
	if _, err := db.Exec(`UPDATE crew_network_requests SET state='revoked'`); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimNext(t.Context(), "chat"); err != nil || ok {
		t.Fatal(ok, err)
	}
	if _, err := db.Exec(`UPDATE crew_network_requests SET state='active'`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := egresspolicy.UpdateRequestAvailability(t.Context(), tx, "crew", "restricted", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	items, err := store.List(t.Context(), "chat")
	if err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
	var reason string
	if err := db.QueryRow(`SELECT wait_closed_reason FROM crew_network_request_runs`).Scan(&reason); err != nil || reason != "revoked" {
		t.Fatal(reason, err)
	}
}

func TestNetworkWaitRestartPreservesContinuationAndPausesOrdinaryMessage(t *testing.T) {
	ctx := t.Context()
	db := seedNetworkWait(t)
	store := NewStore(db)
	for _, q := range []string{
		`UPDATE work_items SET state='succeeded'`, `UPDATE work_attempts SET ended_at='now'`,
		`UPDATE crew_network_requests SET state='active'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.QueueReadyNetworkRuns(ctx); err != nil {
		t.Fatal(err)
	}
	first, ok, err := store.ClaimNext(ctx, "chat")
	if err != nil || !ok || !first.NetworkContinuation {
		t.Fatalf("initial claim: %+v %t %v", first, ok, err)
	}
	ordinary, err := store.Enqueue(ctx, "chat", "alice", "ordinary message", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	restarted := NewStore(db)
	for range 2 {
		if err := restarted.PauseAllAfterRestart(ctx); err != nil {
			t.Fatal(err)
		}
		chats, err := restarted.QueueReadyNetworkRuns(ctx)
		if err != nil || len(chats) != 1 || chats[0] != "chat" {
			t.Fatalf("wake after restart = %v, %v", chats, err)
		}
		items, err := restarted.List(ctx, "chat")
		if err != nil || len(items) != 2 || items[0].ID != first.ID || items[0].State != StateQueued ||
			items[1].ID != ordinary.ID || items[1].State != StatePaused {
			t.Fatalf("queue after restart: %+v, %v", items, err)
		}
	}
}

// A run whose saved receipt no longer decodes is closed, and the chats
// behind it in the fixed sweep order still get their continuation.
func TestNetworkWaitInvalidRunDoesNotBlockOthers(t *testing.T) {
	ctx := t.Context()
	db := seedNetworkWait(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE crew_network_requests SET state='active'`)
	exec(`UPDATE work_items SET state='succeeded'`)
	exec(`UPDATE work_attempts SET ended_at='now'`)
	// "run" sorts after "broken", so the broken one is visited first.
	exec(`INSERT INTO work_items(id,workspace_id,source,source_ref,domain_kind,agent_id,crew_id,session_id,authorized_by_user_id,state,eligible_at,created_at,updated_at)
		VALUES ('broken-work','ws','chat','broken','host_chat_turn','agent','crew','chat-b','alice','succeeded','now','now','now')`)
	exec(`INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at)
		VALUES ('broken','broken-work',1,0,'worker','later','now','now','now')`)
	exec(`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority) VALUES('request','broken','chat-b','agent','{"not":"a receipt"}')`)
	store := NewStore(db)
	chats, _ := store.QueueReadyNetworkRuns(ctx)
	if !slices.Contains(chats, "chat") {
		t.Fatalf("the valid chat was held back by a broken run: %v", chats)
	}
	var reason sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT wait_closed_reason FROM crew_network_request_runs WHERE run_id='broken'`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason.String != "invalid" {
		t.Fatalf("broken wait was not closed: %v", reason)
	}
}
