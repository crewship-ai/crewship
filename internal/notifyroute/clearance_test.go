package notifyroute

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/notify"
)

const noticeMark = "ZEBRA7731"

// flakyReceiver refuses every delivery until it is up, and keeps the last one.
type flakyReceiver struct {
	*httptest.Server
	up    atomic.Bool
	sends atomic.Int64
	last  atomic.Value
}

type noticeCase struct {
	*testing.T
	r      *Router
	server *flakyReceiver
	ch     notify.Channel
}

func newNoticeCase(t *testing.T) *noticeCase {
	t.Helper()
	db := newRouteTestDB(t)
	f := &flakyReceiver{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		f.last.Store(string(body))
		f.sends.Add(1)
		if !f.up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(f.Close)
	c := &noticeCase{T: t, r: newTestRouter(db, nil, nil), server: f, ch: seedWebhookChannel(t, db, f.URL)}
	c.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('private-agent','ws1','Agent','private-agent')`)
	c.exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('private-crew','ws1','Crew','private-crew')`)
	c.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('private-chat','ws1','private-agent','u_owner','group')`)
	c.exec(`INSERT INTO chat_participants(chat_id,user_id) VALUES('private-chat','u_member'),('private-chat','u_manager')`)
	c.exec(`INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,source_run_id,created_at) VALUES('private-source','ws1','private-crew','private-chat','private-agent','q','TEXT','verified-run','2026-10-16T12:00:00Z')`)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "private-chat", "u_owner", nil)
	if err != nil || receipt == nil {
		t.Fatalf("capture source admission: %v %v", receipt, err)
	}
	proof, err := json.Marshal(map[string]any{"trigger_type": "USER", "chat_id": "private-chat", "trigger_message_id": "m", "human_authority": receipt})
	if err != nil {
		t.Fatal(err)
	}
	c.exec(`INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('private-run-start','ws1','private-agent','verified-run','run.started','orchestrator','run',?)`, string(proof))
	return c
}

func (c *noticeCase) exec(q string, args ...any) {
	c.Helper()
	if _, err := c.r.db.Exec(q, args...); err != nil {
		c.Fatal(err)
	}
}

// inboxItem writes the durable item and returns it as its producer routes it.
func (c *noticeCase) inboxItem(kind, source, user, role string, payload map[string]any) inbox.Item {
	c.Helper()
	raw, _ := json.Marshal(payload)
	c.exec(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,body_md,state,priority,target_user_id,target_role,payload_json) VALUES(?,'ws1',?,?,?,?,'unread','high',NULLIF(?,''),NULLIF(?,''),?)`,
		"ibx-"+source, kind, source, "title "+noticeMark, "body "+noticeMark, user, role, string(raw))
	return inbox.Item{WorkspaceID: "ws1", Kind: kind, SourceID: source, Title: "title " + noticeMark, BodyMD: "body " + noticeMark, Priority: "high", TargetUserID: user, TargetRole: role, Payload: payload}
}

// journalEntry writes an entry and returns its notification.
func (c *noticeCase) journalEntry(e journal.Entry, category string) inbox.Item {
	c.Helper()
	e.WorkspaceID, e.Severity = "ws1", journal.SeverityError
	payload, _ := json.Marshal(e.Payload)
	refs, _ := json.Marshal(e.Refs)
	c.exec(`INSERT INTO journal_entries(id,workspace_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id) VALUES(?,'ws1','2026-12-20T10:00:00.000Z',?,'error','system',?,?,?,NULLIF(?,''))`,
		e.ID, string(e.Type), e.Summary, string(payload), string(refs), e.TraceID)
	return journalItem(e, category)
}

func (c *noticeCase) route(category, user string, item inbox.Item) {
	c.Helper()
	if err := c.r.prefs.Set(c.Context(), "ws1", user, []PrefCell{{Category: category, ChannelID: c.ch.ID, State: "immediate"}}); err != nil {
		c.Fatal(err)
	}
	c.r.route(c.Context(), category, item)
}

// sweep is a restart after the grace period.
func (c *noticeCase) sweep() (attempted, sent int) {
	c.exec(`UPDATE notification_deliveries SET updated_at='2020-01-01T00:00:00.000Z'`)
	return newTestRouter(c.r.db, nil, nil).RecoverStuckDeliveries(c.Context())
}

// due makes a postponed check fall due.
func (c *noticeCase) due() {
	c.exec(`UPDATE notification_deliveries SET error=replace(error,substr(error,-25,24),'2020-01-01T00:00:00.000Z') WHERE substr(error,1,?)=?`, len(waitingPrefix), waitingPrefix)
}

func (c *noticeCase) status() (status string, attempts int) {
	c.Helper()
	if err := c.r.db.QueryRow(`SELECT status,attempts FROM notification_deliveries`).Scan(&status, &attempts); err != nil {
		c.Fatal(err)
	}
	return
}

// What a person may be told is asked again before every attempt. Losing it in
// between closes the delivery, and nothing is handed to the sender.
func TestNoticeIsNotSentAfterAccessIsLost(t *testing.T) {
	escalation := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategoryAgentsEscalation, "u_manager", c.inboxItem(inbox.KindEscalation, "private-source", "", "MANAGER", nil)
	}
	reply := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategoryChatReplies, "u_member", c.inboxItem(inbox.KindMessage, "chat_reply_private-chat_u_member", "u_member", "", map[string]any{"chat_id": "private-chat", "chat_url": "/chat/private-agent?session=private-chat"})
	}
	replyWithoutLink := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategoryChatReplies, "u_member", c.inboxItem(inbox.KindMessage, "chat_reply_private-chat_u_member", "u_member", "", map[string]any{"chat_id": "private-chat"})
	}
	approval := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategoryAgentsApproval, "u_manager", c.inboxItem(inbox.KindWaitpoint, "wp", "", "MANAGER", nil)
	}
	quotingEntry := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategorySecurity, "u_manager", c.journalEntry(journal.Entry{ID: "quoting", Type: journal.EntryGuardrailInput, Summary: noticeMark, Refs: map[string]any{"escalation_id": "private-source"}}, notify.CategorySecurity)
	}
	openEntry := func(c *noticeCase) (string, string, inbox.Item) {
		return notify.CategoryRoutinesCompleted, "u_member", c.journalEntry(journal.Entry{ID: "open", Type: journal.EntryPipelineRunCompleted, Summary: noticeMark}, notify.CategoryRoutinesCompleted)
	}
	leaveChat := `DELETE FROM chat_participants WHERE chat_id='private-chat'`
	for name, tc := range map[string]struct {
		source func(*noticeCase) (string, string, inbox.Item)
		change string
	}{
		"escalation, left the chat but not the workspace": {escalation, leaveChat},
		"escalation, lost the role":                       {escalation, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='u_manager'`},
		"escalation, removed from the workspace":          {escalation, `DELETE FROM workspace_members WHERE user_id='u_manager'`},
		"reply, left the chat":                            {reply, leaveChat},
		"reply, removed from the workspace":               {reply, `DELETE FROM workspace_members WHERE user_id='u_member'`},
		"reply, guest whose access ended":                 {reply, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='u_member'`},
		"reply, chat closed for others":                   {reply, `UPDATE chats SET private_artifact_author_user_id='u_owner' WHERE id='private-chat'`},
		"reply, chat deleted":                             {reply, `DELETE FROM chats WHERE id='private-chat'`},
		"reply without a link, left the chat":             {replyWithoutLink, leaveChat},
		"approval, lost the role":                         {approval, `UPDATE workspace_members SET role='MEMBER' WHERE user_id='u_manager'`},
		"approval, account suspended":                     {approval, `UPDATE users SET suspended_at='2026-12-20T00:00:00Z' WHERE id='u_manager'`},
		"approval, workspace deleted":                     {approval, `UPDATE workspaces SET deleted_at='2026-12-20T00:00:00Z' WHERE id='ws1'`},
		"approval, channel disabled":                      {approval, `UPDATE notification_channels SET enabled=0`},
		"approval, channel deleted":                       {approval, `UPDATE notification_channels SET deleted_at='2026-12-20T00:00:00Z'`},
		"approval, category turned off":                   {approval, `UPDATE user_notification_prefs SET state='off'`},
		"journal, left the chat":                          {quotingEntry, leaveChat},
		"journal, removed from the workspace":             {openEntry, `DELETE FROM workspace_members WHERE user_id='u_member'`},
		"journal, became a guest":                         {openEntry, `UPDATE workspace_members SET access_mode='restricted' WHERE user_id='u_member'`},
		"journal, channel disabled":                       {openEntry, `UPDATE notification_channels SET enabled=0`},
	} {
		t.Run(name, func(t *testing.T) {
			// The change comes between a failed attempt and its retry.
			c := newNoticeCase(t)
			category, user, item := tc.source(c)
			c.route(category, user, item)
			if status, _ := c.status(); status != StatusFailed || c.server.sends.Load() != 1 {
				t.Fatalf("first attempt: %q after %d sends", status, c.server.sends.Load())
			}
			c.server.up.Store(true)
			c.server.sends.Store(0)
			c.exec(tc.change)
			attempted, sent := c.sweep()
			if status, _ := c.status(); attempted != 1 || sent != 0 || status != StatusDroppedPref {
				t.Errorf("retry: attempted %d, sent %d, status %q", attempted, sent, status)
			}
			if attempted, _ := c.sweep(); attempted != 0 || c.server.sends.Load() != 0 {
				t.Errorf("after the refusal: attempted %d, handed to the sender %d times", attempted, c.server.sends.Load())
			}

			// The same change before the first attempt.
			c = newNoticeCase(t)
			c.server.up.Store(true)
			category, user, item = tc.source(c)
			if err := c.r.prefs.Set(t.Context(), "ws1", user, []PrefCell{{Category: category, ChannelID: c.ch.ID, State: "immediate"}}); err != nil {
				t.Fatal(err)
			}
			c.exec(tc.change)
			if _, ok, err := c.r.clear(t.Context(), category, item, user, c.ch.ID); ok || err != nil {
				t.Errorf("first attempt cleared: %v %v", ok, err)
			}
			_ = c.r.deliverToChannel(t.Context(), category, item, user, c.ch, "first")
			if c.server.sends.Load() != 0 {
				t.Error("first attempt handed to the sender")
			}
		})
	}
}

// A check that fails is no answer: nothing is sent, and the delivery waits.
func TestNoticeWaitsWhileItCannotBeChecked(t *testing.T) {
	for name, live := range map[string]bool{"first attempt": true, "retry": false} {
		t.Run(name, func(t *testing.T) {
			c := newNoticeCase(t)
			item := c.inboxItem(inbox.KindEscalation, "private-source", "", "MANAGER", nil)
			c.server.up.Store(live)
			if !live {
				c.route(notify.CategoryAgentsEscalation, "u_manager", item)
				c.server.up.Store(true)
				c.server.sends.Store(0)
			}
			c.exec(`ALTER TABLE chat_participants RENAME TO unavailable_participants`)
			if live {
				c.route(notify.CategoryAgentsEscalation, "u_manager", item)
			}
			before, attempts := c.status()
			// Each check waits for its own time, the next one twice as long.
			if !live {
				if attempted, _ := c.sweep(); attempted != 1 {
					t.Fatal("not checked again")
				}
			}
			var last time.Duration
			for check := 1; check <= recoveryMaxAttempts+6; check++ {
				if attempted, _ := c.sweep(); attempted != 0 {
					t.Fatalf("check %d: asked again before its time", check)
				}
				var note string
				if err := c.r.db.QueryRow(`SELECT error FROM notification_deliveries`).Scan(&note); err != nil {
					t.Fatal(err)
				}
				next, err := time.Parse(waitingTime, note[max(0, len(note)-25):len(note)-1])
				if wait := time.Until(next).Round(time.Minute); err != nil || !strings.HasPrefix(note, fmt.Sprintf("%s (check %d, next ", waitingPrefix, check)) || wait != min(max(2*last, recoveryInterval), recoveryMaxWait) {
					t.Fatalf("check %d: %q after %v, %v", check, note, last, err)
				} else {
					last = wait
				}
				c.due()
				if attempted, sent := c.sweep(); attempted != 1 || sent != 0 {
					t.Fatalf("unchecked: attempted %d, sent %d", attempted, sent)
				}
			}
			if status, n := c.status(); status != before || n != attempts || c.server.sends.Load() != 0 {
				t.Fatalf("unchecked: %q %d, handed to the sender %d times", status, n, c.server.sends.Load())
			}
			var title string
			if err := c.r.db.QueryRow(`SELECT COALESCE(title,'') FROM notification_deliveries`).Scan(&title); err != nil || (live && title != "") {
				t.Errorf("unchecked title kept: %q %v", title, err)
			}
			c.exec(`ALTER TABLE unavailable_participants RENAME TO chat_participants`)
			c.due()
			if _, sent := c.sweep(); sent != 1 || c.server.sends.Load() != 1 || !strings.Contains(c.server.last.Load().(string), "Something needs your review") || strings.Contains(c.server.last.Load().(string), noticeMark) {
				t.Errorf("checked again: sent %d, %v", sent, c.server.last.Load())
			}
			var note string
			if err := c.r.db.QueryRow(`SELECT COALESCE(error,'') FROM notification_deliveries`).Scan(&note); err != nil || strings.HasPrefix(note, waitingPrefix) {
				t.Errorf("sent but still shown as waiting: %q %v", note, err)
			}
		})
	}
}

// A notification from the journal says what its reader may read there, in the
// title, the text and the variables of a template.
func TestJournalNoticeLeavesOutWithheldText(t *testing.T) {
	for user, reads := range map[string]bool{"u_member": false, "u_manager": true} {
		c := newNoticeCase(t)
		item := c.journalEntry(journal.Entry{ID: "run-end", Type: journal.EntryPipelineRunCompleted, Summary: "Pipeline nightly completed", TraceID: "unknown-run",
			Payload: map[string]any{"pipeline_slug": "nightly", "run_id": "unknown-run", "output_preview": noticeMark}}, notify.CategoryRoutinesCompleted)
		for _, template := range []bool{false, true} {
			if template {
				seedTemplate(t, c.r.db, notify.CategoryRoutinesCompleted, "", "{{ vars.output_preview }} {{ vars.pipeline_slug }}", "{{ vars.output_preview }} {{ vars.pipeline_slug }}")
			}
			c.exec(`DELETE FROM notification_deliveries`)
			c.server.up.Store(false)
			c.route(notify.CategoryRoutinesCompleted, user, item)
			first := c.server.last.Load().(string)
			c.server.up.Store(true)
			if _, sent := c.sweep(); sent != 1 {
				t.Fatalf("%s: not sent again", user)
			}
			for attempt, body := range map[string]string{"first": first, "retry": c.server.last.Load().(string)} {
				if strings.Contains(body, noticeMark) != reads || !strings.Contains(body, "nightly") {
					t.Errorf("%s, template %v, %s attempt: %s", user, template, attempt, body)
				}
			}
			var title string
			if err := c.r.db.QueryRow(`SELECT title FROM notification_deliveries`).Scan(&title); err != nil || (!reads && strings.Contains(title, noticeMark)) {
				t.Errorf("%s: recorded title %q %v", user, title, err)
			}
		}
	}
}

// An entry of another workspace is not the source of a delivery.
func TestJournalNoticeStaysInItsWorkspace(t *testing.T) {
	c := newNoticeCase(t)
	c.server.up.Store(true)
	c.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws2','Other','ws2')`)
	c.exec(`INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary) VALUES('theirs','ws2','pipeline.run.completed','system',?)`, noticeMark)
	insertStuckDelivery(t, c.r, c.ch, "journal:pipeline.run.completed", "theirs", notify.CategoryRoutinesCompleted, StatusPending)
	if _, sent := c.sweep(); sent != 0 || c.server.sends.Load() != 0 {
		t.Errorf("sent %d, handed to the sender %d times", sent, c.server.sends.Load())
	}
}
