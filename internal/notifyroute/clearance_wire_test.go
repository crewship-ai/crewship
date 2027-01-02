package notifyroute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/notify"
)

// wire refuses the first send of every transport and keeps all that was handed
// to it: the headers and body of a webhook, a whole e-mail, a whole chat message.
type wire struct {
	sent []string
	up   bool
}

func (w *wire) take(parts ...any) error {
	raw, _ := json.Marshal(parts)
	w.sent = append(w.sent, string(raw))
	if !w.up {
		return errors.New("down")
	}
	return nil
}

func (w *wire) Configured() bool { return true }
func (w *wire) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if w.take(r.URL.String(), r.Header, string(body)) != nil {
		rw.WriteHeader(http.StatusServiceUnavailable)
	}
}

type wireMailer struct{ *wire }

func (w wireMailer) Send(_ context.Context, m mailer.Message) error { return w.take(m) }

type wireProvider struct{ *wire }

func (w wireProvider) Send(_ context.Context, url, message string, params map[string]string) error {
	return w.take(url, message, params)
}

// A prompt carries nothing its producer wrote, in any field that leaves: not the
// identifiers either, which name chats, clients, pages and people.
func TestPromptCarriesNothingOfItsSource(t *testing.T) {
	payload := map[string]any{"nested": map[string]any{noticeMark: noticeMark}, noticeMark: "key"}
	for _, key := range []string{"chat_url", "view_url", "url", "agent_id", "mission_id", "run_id", "pipeline_run_id", "conversation_id",
		"issue_identifier", "page_slug", "crew_id", "client_id", "reason", "error", "title", "actor_id", "dedup_key", "subkind"} {
		payload[key] = noticeMark
	}
	kinds := []string{inbox.KindMessage}
	for kind := range kindPrompts {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	sources := map[string]string{}
	for _, kind := range kinds {
		sources[kind+"/wp_"+kind+noticeMark] = kind
	}
	for _, p := range sourcePrompts {
		sources["message/"+p.prefix+noticeMark] = inbox.KindMessage
	}
	sources["added_"+noticeMark+"/"+noticeMark] = "added_" + noticeMark // the inbox does not take it

	for _, transport := range []notify.ChannelType{notify.ChannelWebhook, notify.ChannelEmail, notify.ChannelShoutrrr} {
		for _, template := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, template %v", transport, template), func(t *testing.T) {
				c, w := newNoticeCase(t), &wire{}
				server := httptest.NewServer(w)
				t.Cleanup(server.Close)
				t.Cleanup(notify.SetProviderForTesting(wireProvider{w}))
				ch, err := notify.NewChannelStore(c.r.db).Create(t.Context(), map[notify.ChannelType]notify.ChannelInput{
					notify.ChannelWebhook:  {WorkspaceID: "ws1", Type: transport, URL: server.URL},
					notify.ChannelEmail:    {WorkspaceID: "ws1", Type: transport, To: "someone@example.com"},
					notify.ChannelShoutrrr: {WorkspaceID: "ws1", Type: transport, Provider: "slack", ShoutrrrURL: "slack://hook:T@webhook"},
				}[transport])
				if err != nil {
					t.Fatal(err)
				}
				c.ch = ch
				router := func() *Router {
					return NewRouter(c.r.db, notify.NewDispatcher(notify.NewChannelStore(c.r.db), wireMailer{w}, quietLogger(), c.r.db), nil, nil, quietLogger())
				}
				c.r = router()
				if template {
					all := "Look"
					for _, ref := range []string{"vars.reason", "vars.nested." + noticeMark, "source.title", "source.body", "source.kind"} {
						all += " {{ " + ref + " }}"
					}
					seedTemplate(t, c.r.db, notify.CategoryAgentsApproval, "", all, all)
				}
				for name, kind := range sources {
					_, source, _ := strings.Cut(name, "/")
					w.sent, w.up = nil, false
					item := inbox.Item{WorkspaceID: "ws1", Kind: kind, SourceID: source, Title: noticeMark, BodyMD: noticeMark, Payload: payload, TargetUserID: "u_manager"}
					stored := !strings.HasPrefix(kind, "added_")
					if stored {
						item = c.inboxItem(kind, source, "u_manager", "", payload)
					}
					item.Priority = noticeMark
					item.SenderID, item.SenderName, item.SenderType = noticeMark, noticeMark, noticeMark
					c.route(notify.CategoryAgentsApproval, "u_manager", item)
					want := 1
					if stored {
						want, w.up = 2, true
						c.exec(`UPDATE notification_deliveries SET updated_at='2020-01-01T00:00:00.000Z'`)
						router().RecoverStuckDeliveries(t.Context())
					}
					if len(w.sent) != want {
						var status, reason string
						_ = c.r.db.QueryRow(`SELECT status,COALESCE(error,'') FROM notification_deliveries`).Scan(&status, &reason)
						t.Fatalf("%s: handed over %d times, want %d (%s: %s)", name, len(w.sent), want, status, reason)
					}
					for i, sent := range w.sent {
						if strings.Contains(sent, noticeMark) {
							t.Errorf("%s, attempt %d: %s", name, i+1, sent)
						}
						if !strings.Contains(sent, "Open Crewship to read it.") {
							t.Errorf("%s, attempt %d is not the prompt: %s", name, i+1, sent)
						}
					}
					// The outbox keeps the identifier, or a retry could not find its source.
					var kept string
					if err := c.r.db.QueryRow(`SELECT source_id FROM notification_deliveries`).Scan(&kept); err != nil || kept != source {
						t.Errorf("%s: outbox source %q %v", name, kept, err)
					}
					c.exec(`DELETE FROM notification_deliveries`)
				}
			})
		}
	}
}

// The verified question of a chat is a prompt too, and names neither.
func TestPromptOfAQuestionNamesNoChat(t *testing.T) {
	c := newNoticeCase(t)
	c.route(notify.CategoryAgentsEscalation, "u_manager", c.inboxItem(inbox.KindEscalation, "private-source", "", "MANAGER", map[string]any{"chat_id": "private-chat", "agent_id": "private-agent"}))
	c.server.up.Store(true)
	first, _ := c.server.last.Load().(string)
	if _, sent := c.sweep(); sent != 1 {
		t.Fatal("not sent again")
	}
	for _, body := range []string{first, c.server.last.Load().(string)} {
		if !strings.Contains(body, "Something needs your review") || strings.Contains(body, "private-") {
			t.Errorf("the question leaves as %s", body)
		}
	}
}
