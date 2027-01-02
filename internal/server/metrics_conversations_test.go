package server

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/groupchatnotify"
)

func conversationFixture(t *testing.T, db *sql.DB) (*groupchat.Store, groupchat.Conversation) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO workspaces(id,name,slug) VALUES('w','Workspace','workspace')`,
		`INSERT INTO users(id,email,full_name) VALUES('one','one@example.test','One'),('two','two@example.test','Two')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm-one','w','one','MEMBER'),('wm-two','w','two','MEMBER')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	store := groupchat.New(db)
	c, err := store.Create(t.Context(), "w", "one", groupchat.CreateInput{Title: "Room", Kind: "group", MemberIDs: []string{"two"}})
	if err != nil {
		t.Fatal(err)
	}
	return store, c
}

func TestConversationNotifyMetrics(t *testing.T) {
	s := newTestServerWithDeps(t)
	store, c := conversationFixture(t, s.db)
	if _, _, err := store.Send(t.Context(), "w", "one", c.ID, groupchat.SendInput{ClientID: "m1", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Minute).UTC().Format("2006-01-02T15:04:05.000Z")
	if _, err := s.db.Exec(`UPDATE workspace_conversation_outbox SET created_at=?`, old); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	s.collectConversationNotifyMetrics(t.Context(), &b, "h")
	body := b.String()
	if got := databaseMetricValue(t, body, "crewshipd_conversation_outbox_pending"); got != 1 {
		t.Errorf("pending = %v, want 1", got)
	}
	if got := databaseMetricValue(t, body, "crewshipd_conversation_outbox_oldest_pending_seconds"); got < 600 || got > 3600 {
		t.Errorf("oldest pending age = %v, want about 600", got)
	}
	before := groupchatnotify.Metrics()

	if err := groupchatnotify.New(s.db, nil, nil).Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	s.collectConversationNotifyMetrics(t.Context(), &b, "h")
	body = b.String()
	if got := databaseMetricValue(t, body, "crewshipd_conversation_outbox_pending"); got != 0 {
		t.Errorf("pending after drain = %v, want 0", got)
	}
	if got := databaseMetricValue(t, body, "crewshipd_conversation_outbox_oldest_pending_seconds"); got != 0 {
		t.Errorf("oldest pending age after drain = %v, want 0", got)
	}
	if got := databaseMetricValue(t, body, "crewshipd_conversation_notify_events_total"); got < float64(before.Events+1) {
		t.Errorf("events_total = %v, was %d: the projection was not counted", got, before.Events)
	}
	if got := databaseMetricValue(t, body, "crewshipd_conversation_notify_passes_total", `result="ok"`); got < float64(before.PassesOK+1) {
		t.Errorf("passes ok = %v, was %d", got, before.PassesOK)
	}
	for _, name := range []string{
		"crewshipd_conversation_notify_last_batch_events{",
		`crewshipd_conversation_notify_broadcasts_total{hostname="h",outcome="coalesced"}`,
		`crewshipd_conversation_notify_broadcasts_total{hostname="h",outcome="sent"}`,
		`crewshipd_conversation_notify_pass_seconds_bucket{dispatcher="conversation",hostname="h",le="+Inf"}`,
		"# TYPE crewshipd_conversation_notify_pass_seconds histogram",
	} {
		if !strings.Contains(body, name) {
			t.Errorf("missing %s in:\n%s", name, body)
		}
	}
}

func TestMetricsExposeWebSocketDroppedFrames(t *testing.T) {
	s := newTestServerWithDeps(t)
	body := scrapeMetrics(t, s)
	if !strings.Contains(body, "# TYPE crewshipd_ws_dropped_frames_total counter") ||
		!strings.Contains(body, "crewshipd_ws_dropped_frames_total{") {
		t.Fatal("crewshipd_ws_dropped_frames_total missing from /metrics")
	}
	if !strings.Contains(body, "crewshipd_conversation_outbox_pending{") {
		t.Fatal("conversation outbox depth missing from /metrics")
	}
}

// The server runs conversation writes on a dedicated connection while the
// dispatcher runs, delivers a sent message without waiting for the tick, and
// returns writes to the pool before closing that connection.
func TestConversationNotificationsRouteWritesAndUnrouteOnStop(t *testing.T) {
	s := newTestServerWithDeps(t)
	store, c := conversationFixture(t, s.db)
	ctx, cancel := context.WithCancel(t.Context())
	s.startConversationNotifications(ctx)
	// bgWg also holds the goroutines New started; StopBackground cancels
	// those and joins everything, the dispatcher included once ctx is done.
	t.Cleanup(cancel)
	if _, _, err := store.Send(t.Context(), "w", "one", c.ID, groupchat.SendInput{ClientID: "m1", Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pending int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM workspace_conversation_outbox WHERE delivered_at IS NULL`).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		var items int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE target_user_id='two'`).Scan(&items); err != nil {
			t.Fatal(err)
		}
		if items == 1 && pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not delivered: inbox=%d pending=%d", items, pending)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	s.StopBackground()
	// The dedicated connection is closed now; a write still routed to it
	// would fail with "database is closed".
	if _, _, err := store.Send(t.Context(), "w", "one", c.ID, groupchat.SendInput{ClientID: "m2", Content: "after stop"}); err != nil {
		t.Fatalf("send after dispatcher stop: %v", err)
	}
}
