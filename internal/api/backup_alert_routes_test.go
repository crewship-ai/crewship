package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backupplan"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/notifyroute"
)

// A backup incident leaves by two routes: the channels an instance admin put on
// the alert route, and an admin's own notification preferences. Neither carries
// what the storage service answered or what the plan is called, on the first
// attempt or when a restart sends it again. The app keeps both.
func TestBackupIncidentLeavesWithoutDetailOnBothRoutes(t *testing.T) {
	const mark = "ZEBRA7731"
	t.Setenv(encryption.KeyEnvVar("v1"), strings.Repeat("c9", 32))
	t.Setenv(encryption.KeyVersionEnvVar, "")
	t.Cleanup(notify.SetWebhookTransportForTesting(http.DefaultTransport))
	f := newInstanceFixture(t)
	mustExec(t, f.db, `UPDATE users SET instance_role = 'ADMIN' WHERE id = 'boss'`)
	ctx := context.Background()

	var mu sync.Mutex
	posts, up := map[string][]string{}, false
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		posts[r.URL.Path] = append(posts[r.URL.Path], fmt.Sprint(r.Header)+string(body))
		if !up {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(hook.Close)
	channel := func(workspace, path string) string {
		ch, err := notify.NewChannelStore(f.db).Create(ctx, notify.ChannelInput{WorkspaceID: workspace, Type: notify.ChannelWebhook, URL: hook.URL + path})
		if err != nil {
			t.Fatal(err)
		}
		return ch.ID
	}
	wantCode(t, f.do(f.boss, "PUT", "/api/v1/admin/instance/backups/settings", `{"channels":["`+channel("ws-new", "/route")+`"]}`), http.StatusOK, "route the channel")
	if err := notifyroute.NewPrefStore(f.db).Set(ctx, "ws-old", "boss", []notifyroute.PrefCell{{Category: notify.CategorySystemHealth, ChannelID: channel("ws-old", "/personal"), State: "immediate"}}); err != nil {
		t.Fatal(err)
	}
	dispatcher := notify.NewDispatcher(notify.NewChannelStore(f.db), nil, newTestLogger(), f.db)
	router := notifyroute.NewRouter(f.db, dispatcher, nil, nil, newTestLogger())
	t.Cleanup(inbox.SetExternalNotifierForTesting(router))

	now := time.Now().UTC()
	mustExec(t, f.db, `INSERT INTO backup_runs (id, trigger, scope, status, started_at, error) VALUES (?, 'schedule', 'workspaces', 'failed', ?, ?)`, "br_"+mark, now.Format(time.RFC3339), "s3: "+mark)
	inc, opened, err := backupplan.RaiseIncident(ctx, f.db, "bp_"+mark, backupplan.IncidentOffsite, "The upload to "+mark+" failed.", "br_"+mark, now, true)
	if err != nil || !opened {
		t.Fatalf("raise: %v %v", opened, err)
	}
	alerter := backupIncidentAlerter{db: f.db, logger: newTestLogger(), channels: backupplan.NewChannelAlerter(f.db, dispatcher, newTestLogger())}
	alerter.Raised(ctx, inc, true, "s3: "+mark)

	settled := func(status string) {
		t.Helper()
		var rows int
		for range 200 {
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries WHERE status=?`, status).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows == 2 {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("%d deliveries are %s, want 2", rows, status)
	}
	settled("failed")
	mu.Lock()
	up = true
	mu.Unlock()
	mustExec(t, f.db, `UPDATE notification_deliveries SET updated_at='2020-01-01T00:00:00.000Z'`)
	router.RecoverStuckDeliveries(ctx)
	settled("sent")

	mu.Lock()
	defer mu.Unlock()
	for path, want := range map[string]string{"/route": "A backup has no verified off-site copy.", "/personal": "Open Crewship to read it."} {
		if len(posts[path]) != 2 {
			t.Errorf("%s: %d posts, want the first attempt and the retry", path, len(posts[path]))
		}
		for i, sent := range posts[path] {
			if strings.Contains(sent, mark) || strings.Contains(sent, inc.ID) || !strings.Contains(sent, backupplan.AlertTitleRaised) || !strings.Contains(sent, want) {
				t.Errorf("%s, attempt %d: %s", path, i+1, sent)
			}
		}
	}
	var body, payload string
	if err := f.db.QueryRow(`SELECT body_md,payload_json FROM inbox_items WHERE target_user_id='boss' AND source_id LIKE 'backup_incident:%'`).Scan(&body, &payload); err != nil {
		t.Fatal(err)
	}
	if !json.Valid([]byte(payload)) || !strings.Contains(body, "s3: "+mark) || !strings.Contains(payload, "br_"+mark) {
		t.Errorf("the app lost the detail: %s %s", body, payload)
	}
}
