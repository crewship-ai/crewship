package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/notifyroute"
	"github.com/crewship-ai/crewship/internal/ws"
)

// setupExecClient runs nothing: the crew's own setup command fails with output,
// everything else succeeds.
type setupExecClient struct{ output string }

func (c setupExecClient) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	if strings.Contains(strings.Join(o.Cmd, " "), "MARK-COMMAND") {
		return client.ExecCreateResult{ID: "fails"}, nil
	}
	return client.ExecCreateResult{ID: "works"}, nil
}

func (c setupExecClient) ExecAttach(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	here, there := net.Pipe()
	go func() {
		if id == "fails" {
			_, _ = there.Write([]byte(c.output))
		}
		_ = there.Close()
	}()
	return client.ExecAttachResult{HijackedResponse: client.NewHijackedResponse(here, "application/vnd.docker.raw-stream")}, nil
}

func (c setupExecClient) ExecInspect(_ context.Context, id string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if id == "fails" {
		return client.ExecInspectResult{ExitCode: 7}, nil
	}
	return client.ExecInspectResult{}, nil
}

func (setupExecClient) CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	return client.CopyToContainerResult{}, nil
}

// One real failure of a setup command, from the command to everything that tells
// people about it. The text of the command and its output is in none of them.
func TestFailedSetupCommandIsNeverRepeated(t *testing.T) {
	for name, tc := range map[string]struct{ output, kind, advice string }{
		"unknown": {"MARK-OUTPUT", "the cause is not shown because it may contain private data", "devcontainer"},
		"disk":    {"MARK-OUTPUT: no space left on device", "the server does not have enough free disk space", "disk"},
	} {
		t.Run(name, func(t *testing.T) {
			const cfg = `{"image":"` + covLocalRef + `","postCreateCommand":["true","setup --key MARK-COMMAND"]}`
			h, wsID, crewID := covProvRig(t, nil, cfg)
			var logs lockedBuffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			h.logger = logger
			h.provisioner = devcontainer.NewProvisioner(&covCommitClient{}, devcontainer.NewInstaller(setupExecClient{tc.output}, logger), devcontainer.NewFeatureDownloader(t.TempDir(), logger), logger)
			hub := ws.NewHub(logger, nil, ws.NopValidatorForTests, ws.NopSessionsForTests)
			h.wsHub = hub
			hubCtx, stopHub := context.WithCancel(context.Background())
			defer stopHub()
			go hub.Run(hubCtx)
			writer := journal.NewWriter(h.db, logger, journal.WriterOptions{})
			t.Cleanup(func() { _ = writer.Close() })
			h.SetJournal(writer)
			sent := notifyOfSetupFailures(t, h.db, wsID, writer, logger)
			live := hub.AddObserver("workspace:"+wsID, "reader", 256)
			defer hub.RemoveObserver("workspace:"+wsID, live)
			chat := hub.AddObserver("session:chat-1", "user-1", 8)
			defer hub.RemoveObserver("session:chat-1", chat)

			job := covJob(crewID)
			h.jobs[crewID] = job
			if !h.AttachPendingMessage(crewID, chatbridge.PendingChatMessage{UserID: "user-1", ChatID: "chat-1", Content: "hi"}) {
				t.Fatal("the message was not attached")
			}
			h.runProvisioning(crewID, wsID, cfg, "", "", job)

			want := "environment setup failed at step postCreateCommand, command 2 of 2, exit code 7: " + tc.kind
			if job.Status != "failed" || job.Error != want {
				t.Fatalf("status %q, error %q", job.Status, job.Error)
			}
			said := nextChatEvent(t, chat)
			noSetupMarks(t, "the chat", said.Content)
			if !strings.Contains(said.Content, want) || !strings.Contains(strings.ToLower(said.Content), tc.advice) {
				t.Errorf("the chat says %q", said.Content)
			}
			var frames bytes.Buffer
			for {
				select {
				case raw := <-live.Frames():
					frames.Write(raw)
					continue
				case <-time.After(200 * time.Millisecond):
				}
				break
			}
			noSetupMarks(t, "a live event", frames.String())
			if !strings.Contains(frames.String(), "provision.failed") || !strings.Contains(frames.String(), "exit code 7") {
				t.Errorf("live events: %s", frames.String())
			}
			if err := writer.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			var stored string
			if err := h.db.QueryRow(`SELECT group_concat(entry_type||' '||summary||' '||payload, char(10)) FROM journal_entries`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			noSetupMarks(t, "the stored journal", stored)
			if !strings.Contains(stored, "provisioning.failed") || !strings.Contains(stored, want) {
				t.Errorf("stored journal: %s", stored)
			}
			post := waitForPost(t, sent)
			noSetupMarks(t, "the notification", post)
			if !strings.Contains(post, journal.SetupFailedSummary) || !strings.Contains(post, want) {
				t.Errorf("the notification says %s", post)
			}
			noSetupMarks(t, "the server log", logs.text())
			if err := h.EnsureProvisioned(context.Background(), crewID, wsID, time.Second); err != nil {
				noSetupMarks(t, "a start of the crew", err.Error())
			}
			for _, restarted := range []bool{false, true} {
				if restarted {
					h.mu.Lock()
					delete(h.jobs, crewID)
					h.mu.Unlock()
				}
				for _, role := range []string{"VIEWER", "MEMBER", "MANAGER", "ADMIN", "OWNER"} {
					req := httptest.NewRequest(http.MethodGet, "/", nil)
					req.SetPathValue("crewId", crewID)
					req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: "reader"}), wsID, role))
					rr := httptest.NewRecorder()
					h.ProvisionStatus(rr, req)
					var got map[string]any
					err := json.Unmarshal(rr.Body.Bytes(), &got)
					if role == "ADMIN" || role == "OWNER" {
						// They set the command up, so they get it back, only there.
						if config, _ := got["devcontainer_config"].(string); !strings.Contains(config, "MARK-COMMAND") {
							t.Errorf("%s does not see the configuration: %v", role, got)
						}
						delete(got, "devcontainer_config")
					}
					noSetupMarks(t, role, fmt.Sprint(got))
					if err != nil || rr.Code != http.StatusOK || got["status"] != "failed" || got["error"] != want {
						t.Errorf("%s, restarted %v: %d %s %v", role, restarted, rr.Code, rr.Body, err)
					}
				}
			}
		})
	}
}

// notifyOfSetupFailures connects notifications to the journal as the server does
// and returns what a person's webhook receives.
func notifyOfSetupFailures(t *testing.T, db *sql.DB, wsID string, writer *journal.Writer, logger *slog.Logger) <-chan string {
	t.Helper()
	sent := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent <- string(body)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(notify.SetWebhookTransportForTesting(http.DefaultTransport))
	channels := notify.NewChannelStore(db)
	channel, err := channels.Create(t.Context(), notify.ChannelInput{WorkspaceID: wsID, Type: notify.ChannelWebhook, URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := db.QueryRow(`SELECT user_id FROM workspace_members WHERE workspace_id=?`, wsID).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := notifyroute.NewPrefStore(db).Set(t.Context(), wsID, userID, []notifyroute.PrefCell{{Category: notify.CategoryAgentsError, ChannelID: channel.ID, State: "immediate"}}); err != nil {
		t.Fatal(err)
	}
	writer.AddCommitObserver(notifyroute.NewRouter(db, notify.NewDispatcher(channels, nil, logger, db), nil, nil, logger).ObserveJournal)
	return sent
}

func waitForPost(t *testing.T, sent <-chan string) string {
	t.Helper()
	select {
	case post := <-sent:
		return post
	case <-time.After(10 * time.Second):
		t.Fatal("no notification was sent")
		return ""
	}
}

func noSetupMarks(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, "MARK-") {
		t.Errorf("%s repeats the command or its output: %s", where, text)
	}
}
