package conversation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
)

func claimedNetworkContinuation(t *testing.T) (*Store, *chataudience.Receipt, *chatqueue.Store, chatqueue.Item, Message) {
	t.Helper()
	store, receipt, _, msg := creationStore(t)
	queue := chatqueue.NewStore(store.db)
	sql := []string{
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('network-crew','creation-ws','Crew','network-crew')`,
		`UPDATE agents SET crew_id='network-crew' WHERE id='creation-agent'`,
		`INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at)
			VALUES('first','network-crew','first.example.test',443,'active','now','now'),
			('second','network-crew','second.example.test',443,'active','now','now')`,
	}
	for _, stmt := range sql {
		if _, err := store.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	receipt, err := chataudience.CaptureTrusted(t.Context(), store.db, receipt.ChatID, receipt.UserID, nil)
	if err != nil || receipt == nil {
		t.Fatalf("capture authority after crew setup: %+v, %v", receipt, err)
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	item, err := queue.EnqueueWithAuthority(t.Context(), receipt.ChatID, receipt.UserID, msg.Content, nil, 0, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), `INSERT INTO crew_network_request_runs
		(request_id,run_id,chat_id,agent_id,wait_authority,queued_message_id)
		SELECT id,'origin',?,?,?,? FROM crew_network_requests`, receipt.ChatID, receipt.AgentID, string(raw), item.ID); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := queue.ClaimNext(t.Context(), receipt.ChatID)
	if err != nil || !ok || !claimed.NetworkContinuation || claimed.ID != item.ID {
		t.Fatalf("claim: %+v %t %v", claimed, ok, err)
	}
	msg.ID = NetworkContinuationMessageID(item.ID)
	msg.Metadata = nil
	return store, receipt, queue, claimed, msg
}

func TestNetworkContinuationRejectsRevocationAfterClaim(t *testing.T) {
	ctx := t.Context()
	s, receipt, queue, item, msg := claimedNetworkContinuation(t)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := egresspolicy.UpdateRequestAvailability(ctx, tx, "network-crew", "restricted", []string{"first.example.test"}, false); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := s.AppendNetworkContinuation(ctx, receipt.ChatID, item.ID, msg, receipt); !errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) {
		t.Fatalf("revoked continuation append: %v", err)
	}
	if err := queue.Release(ctx, item.ChatID, item.ID, chatqueue.StateQueued); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Get(ctx, item.ChatID, item.ID); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Fatalf("release restored revoked item: %v", err)
	}
	rows, err := s.Read(ctx, receipt.ChatID, 0, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("transcript includes revoked continuation: %+v, %v", rows, err)
	}
}

func TestNetworkContinuationRejectsAuthorityChangedAfterClaim(t *testing.T) {
	ctx := t.Context()
	s, receipt, queue, item, msg := claimedNetworkContinuation(t)
	if _, err := s.db.ExecContext(ctx, `UPDATE chats SET authority_revision=authority_revision+1 WHERE id=?`, receipt.ChatID); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendNetworkContinuation(ctx, receipt.ChatID, item.ID, msg, receipt); !errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) {
		t.Fatalf("stale authority append: %v", err)
	}
	current, err := chataudience.CaptureTrusted(ctx, s.db, receipt.ChatID, receipt.UserID, nil)
	if err != nil || current == nil || *current == *receipt {
		t.Fatalf("fresh authority: %+v, %v", current, err)
	}
	if err := s.AppendNetworkContinuation(ctx, receipt.ChatID, item.ID, msg, current); !errors.Is(err, chatqueue.ErrNetworkContinuationUnavailable) {
		t.Fatalf("fresh authority replaced original receipt: %v", err)
	}
	if err := queue.RetireNetworkContinuation(ctx, item.ChatID, item.ID); err != nil {
		t.Fatal(err)
	}
	if n := creationCount(t, s.db, `SELECT COUNT(*) FROM crew_network_request_runs WHERE queued_message_id=? AND wait_closed_reason='authority_changed'`, item.ID); n != 2 {
		t.Fatalf("retired waits = %d, want 2", n)
	}
	rows, err := s.Read(ctx, receipt.ChatID, 0, 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("transcript includes unauthorized continuation: %+v, %v", rows, err)
	}
}

func TestNetworkContinuationReconcilesSyncedTranscriptAfterRestart(t *testing.T) {
	ctx := t.Context()
	s, receipt, queue, item, msg := claimedNetworkContinuation(t)
	// Fail the SQL work after JSONL sync to exercise the crash window without
	// relying on timing or killing a server process.
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_continuation BEFORE INSERT ON conversation_messages
		BEGIN SELECT RAISE(ABORT,'interrupted before queue commit'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendNetworkContinuation(ctx, receipt.ChatID, item.ID, msg, receipt); err == nil || !strings.Contains(err.Error(), "interrupted before queue commit") {
		t.Fatalf("expected interruption after transcript sync: %v", err)
	}
	prior, err := s.Read(ctx, receipt.ChatID, 0, 0)
	if err != nil || len(prior) != 1 || prior[0].ID != msg.ID {
		t.Fatalf("interrupted transcript: %+v, %v", prior, err)
	}
	if n := creationCount(t, s.db, `SELECT COUNT(*) FROM conversation_messages WHERE id=?`, msg.ID); n != 0 {
		t.Fatalf("interrupted transaction left %d mirror rows", n)
	}
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER reject_continuation`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	restarted := NewStore(s.basePath, s.logger, WithDB(s.db))
	t.Cleanup(restarted.Close)
	if err := queue.PauseAllAfterRestart(ctx); err != nil {
		t.Fatal(err)
	}
	wake, err := queue.QueueReadyNetworkRuns(ctx)
	if err != nil || len(wake) != 1 || wake[0] != item.ChatID {
		t.Fatalf("restart wake: %v, %v", wake, err)
	}
	resumed, ok, err := queue.ClaimNext(ctx, item.ChatID)
	if err != nil || !ok || resumed.ID != item.ID {
		t.Fatalf("recovered claim: %+v %t %v", resumed, ok, err)
	}
	if err := restarted.AppendNetworkContinuation(ctx, receipt.ChatID, item.ID, msg, receipt); err != nil {
		t.Fatal(err)
	}
	rows, err := restarted.Read(ctx, receipt.ChatID, 0, 0)
	if err != nil || len(rows) != 1 || rows[0].ID != msg.ID || !rows[0].Timestamp.Equal(prior[0].Timestamp) {
		t.Fatalf("duplicate or changed transcript on retry: %+v, %v", rows, err)
	}
	if n := creationCount(t, s.db, `SELECT COUNT(*) FROM conversation_messages WHERE id=?`, msg.ID); n != 1 {
		t.Fatalf("recovered mirror rows = %d, want 1", n)
	}
	wake, err = queue.QueueReadyNetworkRuns(ctx)
	if err != nil || len(wake) != 0 {
		t.Fatalf("completed continuation was woken again: %v, %v", wake, err)
	}
}
