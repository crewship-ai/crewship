package chatqueue

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

func TestNetworkWaitResumesOnceAfterReleaseAndActivation(t *testing.T) {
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
