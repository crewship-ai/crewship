package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/notify"
)

type runNoticeChannels []notify.Channel

func (c runNoticeChannels) ListEnabled(context.Context, string) ([]notify.Channel, error) {
	return c, nil
}

type runNoticeMail struct{ sent []mailer.Message }

func (m *runNoticeMail) Configured() bool { return true }
func (m *runNoticeMail) Send(_ context.Context, msg mailer.Message) error {
	m.sent = append(m.sent, msg)
	return nil
}

// A channel reaches people nobody checked, so the notice of a run from a
// person's chat names the run and says where to open it.
func TestRunNoticeOfAPrivateRunCarriesNoOutput(t *testing.T) {
	rig := newRunAudienceRig(t)
	rig.addRun(t, "ra-manual", "manual", "", "")
	var hook string
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		hook = string(raw)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(notify.SetWebhookTransportForTesting(http.DefaultTransport))
	events := []string{notify.EventRunCompleted}
	mail := &runNoticeMail{}
	d := notify.NewDispatcher(runNoticeChannels{
		{ID: "mail", Type: notify.ChannelEmail, To: "someone@example.com", Events: events},
		{ID: "hook", Type: notify.ChannelWebhook, URL: srv.URL, Secret: "test-signing-value", Events: events},
	}, mail, newTestLogger(), rig.h.db).WithPublicURL("https://crewship.example.com")
	audience := chataudience.RoutineRunIsPrivate(rig.h.db)
	for _, tc := range []struct {
		run      string
		audience func(context.Context, string, string) (bool, error)
		text     bool
	}{{rig.run, audience, false}, {"ra-manual", audience, true}, {"ra-manual", nil, false}} {
		d.SetPrivateRun(tc.audience)
		mail.sent, hook = nil, ""
		d.Dispatch(t.Context(), notify.NotificationEvent{Type: notify.EventRunCompleted, WorkspaceID: rig.workspace,
			RunID: tc.run, RoutineSlug: "private-origin", Status: "completed", OutputPreview: "MARK-OUTPUT"})
		if len(mail.sent) != 1 || hook == "" {
			t.Fatalf("%s: %d mails, webhook %q", tc.run, len(mail.sent), hook)
		}
		for where, got := range map[string]string{"mail": mail.sent[0].Text + mail.sent[0].HTML, "webhook": hook} {
			if strings.Contains(got, "MARK-OUTPUT") != tc.text {
				t.Errorf("%s of %s carries the output: %v, want %v", where, tc.run, !tc.text, tc.text)
			}
			if !strings.Contains(got, tc.run) || !strings.Contains(got, "private-origin") || !strings.Contains(got, "completed") {
				t.Errorf("%s of %s does not name the run: %s", where, tc.run, got)
			}
			if link := "https://crewship.example.com/activity?run=" + tc.run; !tc.text && !strings.Contains(got, link) {
				t.Errorf("%s of %s has no link: %s", where, tc.run, got)
			}
		}
	}
}
