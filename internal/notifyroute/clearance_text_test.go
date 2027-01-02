package notifyroute

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/notify"
)

// A damaged source no longer says whose text it holds. A message is closed, a
// kind that is about something to decide leaves as a prompt.
func TestNoticeWithDamagedSource(t *testing.T) {
	for name, tc := range map[string]struct {
		kind, source, payload string
		sent                  int
	}{
		"reply, broken JSON":     {inbox.KindMessage, "chat_reply_private-chat_u_member", `{"chat_id":`, 0},
		"reply, no chat":         {inbox.KindMessage, "chat_reply_private-chat_u_member", `{}`, 0},
		"reply, chat of no name": {inbox.KindMessage, "chat_reply_private-chat_u_member", `{"chat_id":7}`, 0},
		"message, broken JSON":   {inbox.KindMessage, "other", `[`, 0},
		"approval, broken JSON":  {inbox.KindWaitpoint, "wp", `[`, 1},
	} {
		t.Run(name, func(t *testing.T) {
			c := newNoticeCase(t)
			c.server.up.Store(true)
			c.inboxItem(tc.kind, tc.source, "u_member", "", nil)
			c.exec(`UPDATE inbox_items SET payload_json=?`, tc.payload)
			category := notify.CategoryChatReplies
			if tc.kind == inbox.KindWaitpoint {
				category = notify.CategoryAgentsApproval
			}
			if err := c.r.prefs.Set(t.Context(), "ws1", "u_member", []PrefCell{{Category: category, ChannelID: c.ch.ID, State: "immediate"}}); err != nil {
				t.Fatal(err)
			}
			insertStuckDelivery(t, c.r, c.ch, tc.kind, tc.source, category, StatusPending)
			c.exec(`UPDATE notification_deliveries SET user_id='u_member'`)
			if _, sent := c.sweep(); sent != tc.sent || int(c.server.sends.Load()) != tc.sent {
				t.Fatalf("sent %d, handed to the sender %d times", sent, c.server.sends.Load())
			}
			if body, _ := c.server.last.Load().(string); strings.Contains(body, noticeMark) {
				t.Errorf("text of a damaged source: %s", body)
			}
			if status, _ := c.status(); tc.sent == 0 && status != StatusDroppedPref {
				t.Errorf("status %q", status)
			}
		})
	}
}

// Text needs a source that says who reads it. Without one the person gets a
// prompt, on the first attempt, on a retry and through a template.
func TestNoticeTextNeedsAProvenSource(t *testing.T) {
	run := func(id string) map[string]any {
		return map[string]any{"pipeline_run_id": id, "run_id": id, "subkind": "routine_update", "secret": noticeMark}
	}
	with := func(payload map[string]any, key string, value any) map[string]any {
		payload[key] = value
		return payload
	}
	asks := func(run string) map[string]any { return map[string]any{"context": map[string]any{"run": run}} }
	secret := func() map[string]any { return map[string]any{"secret": noticeMark, "chat_title": noticeMark} }
	for name, tc := range map[string]struct {
		kind, source, user, role string
		payload                  map[string]any
		want                     string // the prompt, "" for the text itself, "-" for nothing at all
	}{
		"reply in a readable chat":             {inbox.KindMessage, "chat_reply_private-chat_u_manager", "u_manager", "", map[string]any{"chat_id": "private-chat"}, ""},
		"reply that names another chat":        {inbox.KindMessage, "chat_reply_foreign-chat_u_manager", "u_manager", "", map[string]any{"chat_id": "private-chat"}, "-"},
		"message naming a readable chat":       {inbox.KindMessage, "m0", "u_manager", "", map[string]any{"chat_id": "private-chat"}, "You have a new notification"},
		"message naming a foreign chat":        {inbox.KindMessage, "m0", "u_manager", "", map[string]any{"chat_id": "foreign-chat"}, "-"},
		"approval of a shared run":             {inbox.KindWaitpoint, "wp_a", "", "MANAGER", run("shared-run"), ""},
		"approval of a shared run from a chat": {inbox.KindWaitpoint, "wp_g", "", "MANAGER", with(run("shared-run"), "chat_id", "private-chat"), "An approval is waiting for you"},
		"approval of a run from a chat":        {inbox.KindWaitpoint, "wp_b", "", "MANAGER", run("chat-run"), "An approval is waiting for you"},
		"approval of a run that is gone":       {inbox.KindWaitpoint, "wp_c", "", "MANAGER", run("gone"), "An approval is waiting for you"},
		"approval for one person":              {inbox.KindWaitpoint, "wp_d", "u_manager", "", run("shared-run"), "An approval is waiting for you"},
		"approval for one person from a chat":  {inbox.KindWaitpoint, "wp_h", "u_manager", "", map[string]any{"chat_id": "private-chat"}, "An approval is waiting for you"},
		"approval without a run":               {inbox.KindWaitpoint, "created", "", "MANAGER", secret(), "An approval is waiting for you"},
		"approval naming a readable chat":      {inbox.KindWaitpoint, "wp_e", "", "MANAGER", map[string]any{"chat_id": "private-chat"}, "An approval is waiting for you"},
		"approval naming a foreign chat":       {inbox.KindWaitpoint, "wp_f", "", "MANAGER", map[string]any{"chat_id": "foreign-chat"}, "-"},
		"routine message of a shared run":      {inbox.KindMessage, "m1", "u_manager", "", run("shared-run"), ""},
		"routine message of a run from chat":   {inbox.KindMessage, "m2", "u_manager", "", run("chat-run"), "You have a new notification"},
		"other message with a shared run":      {inbox.KindMessage, "m4", "u_manager", "", with(run("shared-run"), "subkind", "other"), "You have a new notification"},
		"message of an unknown producer":       {inbox.KindMessage, "m3", "u_manager", "", secret(), "You have a new notification"},
		"mention":                              {inbox.KindMessage, "mention_x_y", "u_manager", "", secret(), "There is an update about a mention"},
		"issue to review":                      {inbox.KindMessage, "issue_review_m", "", "MANAGER", secret(), "An issue is ready for review"},
		"client":                               {inbox.KindMessage, "client-message:a:u", "u_manager", "", secret(), "A client sent a message"},
		"provider login":                       {inbox.KindMessage, "provider-login-relogin:c", "u_manager", "", secret(), "A provider login needs to be renewed"},
		"page":                                 {inbox.KindMessage, "page-push-no-live-run:p:x", "u_manager", "", secret(), "A page needs attention"},
		"backup":                               {inbox.KindMessage, "backup_incident:i:u", "u_manager", "", secret(), "Backup needs attention"},
		"digest":                               {inbox.KindMessage, "d", "", "", map[string]any{"subkind": inbox.DigestSubkind, "succeeded": 3, "no_change": 4, "secret": noticeMark}, "7 routine runs completed quietly"},
		"question with a verified source":      {inbox.KindEscalation, "private-source", "", "MANAGER", map[string]any{"chat_id": "private-chat"}, "Something needs your review"},
		"question that names another chat":     {inbox.KindEscalation, "private-source", "", "MANAGER", map[string]any{"chat_id": "foreign-chat"}, "-"},
		"question without a source":            {inbox.KindEscalation, "keeper", "", "MANAGER", secret(), "Something needs your review"},
		"alarm about the Keeper":               {inbox.KindEscalation, "keeperhealth_ws1_x_1", "", "MANAGER", secret(), "The Keeper needs attention"},
		"shared run needs a person":            {inbox.KindRunNeedsHuman, "shared-run", "", "MANAGER", asks("shared-run"), ""},
		"card a run from a chat joined":        {inbox.KindRunNeedsHuman, "shared-run", "", "MANAGER", asks("chat-run"), "A run needs your input"},
		"card that names no run":               {inbox.KindRunNeedsHuman, "shared-run", "", "MANAGER", nil, "A run needs your input"},
		"run from a chat needs a person":       {inbox.KindRunNeedsHuman, "chat-run", "", "MANAGER", asks("chat-run"), "A run needs your input"},
		"failed shared run":                    {inbox.KindFailedRun, "shared-run", "", "MANAGER", run("shared-run"), ""},
		"failed run from a chat":               {inbox.KindFailedRun, "chat-run", "", "MANAGER", run("chat-run"), "A routine run failed"},
		"memory":                               {inbox.KindMemoryConsolidation, "p", "", "MANAGER", secret(), "There is an update about agent memory"},
		"missed schedule":                      {inbox.KindScheduleMissed, "s", "", "MANAGER", secret(), "A schedule missed its time"},
		"paused schedule":                      {inbox.KindScheduleCircuitBreakerTripped, "s", "", "MANAGER", secret(), "A schedule was paused after repeated failures"},
		"webhook":                              {inbox.KindWebhookFireFailed, "w", "", "MANAGER", secret(), "A webhook keeps failing to start its routine"},
		"automation that could not start":      {inbox.KindAutomationEnqueueFailed, "a", "", "MANAGER", secret(), "An automation could not start its routine"},
		"unknown kind":                         {"added_later", "n", "", "MANAGER", secret(), "You have a new notification"},
		"unknown kind naming a readable chat":  {"added_later", "n", "", "MANAGER", map[string]any{"chat_id": "private-chat"}, "You have a new notification"},
		"unknown kind with a shared run":       {"added_later", "n", "", "MANAGER", run("shared-run"), "You have a new notification"},
	} {
		for _, template := range []bool{false, true} {
			c := newNoticeCase(t)
			c.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('foreign-chat','ws1','private-agent','u_owner','private')`)
			c.exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p1','ws1','p1','p1','{}','h')`)
			c.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,triggered_via,started_at) VALUES
 ('shared-run','ws1','p1','p1','RUNNING','webhook','2026-12-20T10:00:00Z'),('chat-run','ws1','p1','p1','RUNNING','call_pipeline','2026-12-20T10:00:00Z')`)
			if template {
				seedTemplate(t, c.r.db, notify.CategoryAgentsApproval, "", "Look: {{ vars.secret }}", "Look: {{ vars.secret }}")
			}
			item := inbox.Item{WorkspaceID: "ws1", Kind: tc.kind, SourceID: tc.source, Title: "title " + noticeMark, BodyMD: "body " + noticeMark, Priority: "high", TargetUserID: tc.user, TargetRole: tc.role, Payload: tc.payload}
			stored := tc.kind != "added_later" // the inbox does not take it
			if stored {
				item = c.inboxItem(tc.kind, tc.source, tc.user, tc.role, tc.payload)
			}
			c.route(notify.CategoryAgentsApproval, "u_manager", item)
			if tc.want == "-" {
				insertStuckDelivery(t, c.r, c.ch, tc.kind, tc.source, notify.CategoryAgentsApproval, StatusPending)
				c.exec(`UPDATE notification_deliveries SET user_id='u_manager'`)
				attempted, _ := c.sweep()
				if status, _ := c.status(); attempted != 1 || c.server.sends.Load() != 0 || status != StatusDroppedPref {
					t.Errorf("%s: %q, handed to the sender %d times", name, status, c.server.sends.Load())
				}
				continue
			}
			first, _ := c.server.last.Load().(string)
			bodies := map[string]string{"first": first}
			if stored {
				c.server.up.Store(true)
				if _, sent := c.sweep(); sent != 1 {
					t.Fatalf("%s: not sent again", name)
				}
				bodies["retry"] = c.server.last.Load().(string)
			}
			for attempt, body := range bodies {
				switch has := strings.Contains(body, noticeMark); {
				case tc.want != "" && (has || !template && !strings.Contains(body, tc.want)),
					tc.want == "" && !has && !template:
					t.Errorf("%s, template %v, %s attempt: %s", name, template, attempt, body)
				}
			}
			var title string
			if err := c.r.db.QueryRow(`SELECT title FROM notification_deliveries`).Scan(&title); err != nil || tc.want != "" && strings.Contains(title, noticeMark) {
				t.Errorf("%s: recorded title %q %v", name, title, err)
			}
		}
	}
}

// A card about text from a chat follows the person it is for. Another person,
// or the same one without the workspace, gets nothing, not even the prompt.
func TestNoticeForOnePersonAfterThePersonChanged(t *testing.T) {
	for name, change := range map[string]string{
		"given to another person": `UPDATE inbox_items SET target_user_id='u_owner'`,
		"left the workspace":      `DELETE FROM workspace_members WHERE user_id='u_manager'`,
	} {
		c := newNoticeCase(t)
		c.route(notify.CategoryAgentsApproval, "u_manager", c.inboxItem(inbox.KindWaitpoint, "wp_card", "u_manager", "", map[string]any{"pipeline_run_id": "r"}))
		if body := c.server.last.Load().(string); strings.Contains(body, noticeMark) || !strings.Contains(body, "An approval is waiting for you") {
			t.Errorf("%s: the card says %s", name, body)
		}
		c.server.up.Store(true)
		c.server.sends.Store(0)
		c.exec(change)
		if _, sent := c.sweep(); sent != 0 || c.server.sends.Load() != 0 {
			t.Errorf("%s: still sent", name)
		}
	}
}

// Broken settings of a channel do not mend by asking, so they count as attempts.
// A database that does not answer says nothing about the settings.
func TestNoticeChannelErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		broken, mended string
		attempts       int
		status         string
	}{
		"settings that cannot be read": {`UPDATE notification_channels SET config_json='{'`, "", 2, StatusFailed},
		"secret that cannot be read":   {`UPDATE notification_channels SET secret_enc='broken'`, "", 2, StatusFailed},
		"database error":               {`ALTER TABLE notification_channels RENAME TO away`, `ALTER TABLE away RENAME TO notification_channels`, 1, StatusFailed},
	} {
		t.Run(name, func(t *testing.T) {
			c := newNoticeCase(t)
			c.route(notify.CategoryAgentsEscalation, "u_manager", c.inboxItem(inbox.KindEscalation, "private-source", "", "MANAGER", nil))
			c.server.up.Store(true)
			c.server.sends.Store(0)
			c.exec(tc.broken)
			c.sweep()
			if status, attempts := c.status(); status != tc.status || attempts != tc.attempts || c.server.sends.Load() != 0 {
				t.Fatalf("%q after %d attempts, handed to the sender %d times", status, attempts, c.server.sends.Load())
			}
			if tc.mended == "" {
				return
			}
			c.exec(tc.mended)
			c.due()
			if _, sent := c.sweep(); sent != 1 {
				t.Error("not sent after the database answered")
			}
		})
	}
}
