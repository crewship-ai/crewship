package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

var errNetworkResumeAdmitted = errors.New("stop test after durable admission")

type networkResumeResolver struct {
	*chatbridge.IPCResolver
	db   *sql.DB
	info chatbridge.ChatInfo
	run  string
}

func (r *networkResumeResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*chatbridge.ChatInfo, error) {
	info := r.info
	var err error
	info.HumanAuthority, err = chataudience.CaptureTrusted(ctx, r.db, chat, user, chataudience.ReceiptFromContext(ctx))
	return &info, err
}

func (r *networkResumeResolver) CreateRun(ctx context.Context, run, agent, chat, workspace, trigger string, meta map[string]any) error {
	r.run = run
	if err := r.IPCResolver.CreateRun(ctx, run, agent, chat, workspace, trigger, meta); err != nil {
		return err
	}
	return errNetworkResumeAdmitted
}

type networkResumeRuntime struct{ provider.ContainerProvider }

func (*networkResumeRuntime) EnsureCrewRuntime(context.Context, provider.CrewConfig) (string, error) {
	return "network-resume-test-runtime", nil
}

type networkResumeBuild struct {
	pending chatbridge.PendingChatMessage
}

func (*networkResumeBuild) EnqueueForCrew(context.Context, string, string) (chatbridge.ProvisioningEnqueueResult, error) {
	return chatbridge.ProvisioningEnqueueResult{Started: true}, nil
}

func (b *networkResumeBuild) AttachPendingMessage(_ string, msg chatbridge.PendingChatMessage) bool {
	b.pending = msg
	return true
}

func TestNetworkContinuationRevalidatesAfterDeferredBuild(t *testing.T) {
	for _, tt := range []struct {
		name   string
		revoke bool
		cut    int
	}{
		{name: "still active"}, {name: "revoked while building", revoke: true},
		{name: "missing newline", cut: 1}, {name: "torn body then revoked", cut: 8, revoke: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			h, workspace, agent := covIRunFixture(t)
			wireTestJournalForHandler(t, h.db, h)
			const crew, chat = "resume-crew", "resume-chat"
			var user string
			if err := h.db.QueryRowContext(ctx, `SELECT user_id FROM workspace_members WHERE workspace_id=? LIMIT 1`, workspace).Scan(&user); err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, h.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Crew','resume-crew')`, crew, workspace)
			execOrFatal(t, h.db, `UPDATE agents SET crew_id=? WHERE id=?`, crew, agent)
			execOrFatal(t, h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,?,?,'private')`, chat, workspace, agent, user)
			receipt, err := chataudience.CaptureTrusted(ctx, h.db, chat, user, nil)
			if err != nil || receipt == nil {
				t.Fatalf("capture authority: %+v, %v", receipt, err)
			}
			raw, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			queue := chatqueue.NewStore(h.db)
			const content = "The requested network access is active. Continue the work that was waiting for it."
			item, err := queue.EnqueueWithAuthority(ctx, chat, user, content, nil, 0, string(raw))
			if err != nil {
				t.Fatal(err)
			}
			for _, host := range []string{"kept.example", "revoke.example"} {
				execOrFatal(t, h.db, `INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES(?,?,?,443,'active','now','now')`, host, crew, host)
				execOrFatal(t, h.db, `INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority,queued_message_id) VALUES(?,'original-run',?,?,?,?)`, host, chat, agent, string(raw), item.ID)
			}
			if _, claimed, err := queue.ClaimNext(ctx, chat); err != nil || !claimed {
				t.Fatalf("claim continuation: %t, %v", claimed, err)
			}

			mux := http.NewServeMux()
			mux.Handle("POST /api/v1/internal/runs", h.requireInternal(http.HandlerFunc(h.CreateRun)))
			server := httptest.NewServer(mux)
			defer server.Close()
			logger := newTestLogger()
			resolver := &networkResumeResolver{
				IPCResolver: chatbridge.NewIPCResolver(server.URL, "tok", logger), db: h.db,
				info: chatbridge.ChatInfo{AgentID: agent, AgentSlug: "resume-agent", CrewID: crew, CrewSlug: "resume-crew",
					WorkspaceID: workspace, CLIAdapter: "CLAUDE_CODE", Visibility: "private"},
			}
			dir := t.TempDir()
			opts := ws.ChatMessageOption{NetworkContinuation: true, QueuedItemID: item.ID, HumanAuthority: receipt}
			if tt.cut > 0 {
				// Model a write interrupted before the SQLite claim was consumed.
				store := conversation.NewStore(dir, logger)
				if err := store.Append(ctx, chat, conversation.Message{ID: conversation.NetworkContinuationMessageID(item.ID), Role: conversation.RoleUser, AgentID: agent, AuthorUserID: user, Content: content}); err != nil {
					t.Fatal(err)
				}
				store.Close()
				path := filepath.Join(dir, "conversations", chat+".jsonl")
				full, err := os.ReadFile(path)
				if err != nil || len(full) <= tt.cut || full[len(full)-1] != '\n' {
					t.Fatalf("read complete fixture: %v", err)
				}
				torn := full[:len(full)-tt.cut]
				if err := os.Truncate(path, int64(len(torn))); err != nil {
					t.Fatal(err)
				}
				for restart := range 2 {
					queue := chatqueue.NewStore(h.db)
					if err := queue.PauseAllAfterRestart(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := queue.QueueReadyNetworkRuns(ctx); err != nil {
						t.Fatal(err)
					}
					if claim, ok, err := queue.ClaimNext(ctx, chat); err != nil || !ok || claim.ID != item.ID {
						t.Fatalf("restart %d claim: %+v, %v", restart, claim, err)
					}
					store := conversation.NewStore(dir, logger, conversation.WithDB(h.db))
					runtime := &networkResumeRuntime{}
					bridge := chatbridge.New(orchestrator.New(runtime, nil, logger), runtime, store, logcollector.NewWriter(dir, logger), resolver, chatbridge.BridgeConfig{}, logger)
					build := &networkResumeBuild{}
					bridge.SetProvisioningEnqueuer(build)
					err := bridge.HandleChatMessage(ctx, user, chat, content, func(ws.ChatEvent) {}, opts)
					store.Close()
					if err == nil || errors.Is(err, ws.ErrCrewProvisioning) || build.pending.ChatID != "" || resolver.run != "" {
						t.Fatalf("restart %d admitted damaged turn: err=%v, pending=%q, run=%q", restart, err, build.pending.ChatID, resolver.run)
					}
					if kept, err := queue.Get(ctx, chat, item.ID); err != nil || kept.State != chatqueue.StateStarting {
						t.Fatalf("restart %d lost claim: %+v, %v", restart, kept, err)
					}
					if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, torn) {
						t.Fatalf("restart %d changed damaged transcript: %v", restart, err)
					}
					var mirrors int
					if err := h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM conversation_messages WHERE session_id=?", chat).Scan(&mirrors); err != nil || mirrors != 0 {
						t.Fatalf("restart %d mirrored damaged record: %d, %v", restart, mirrors, err)
					}
				}
				if err := os.WriteFile(path, full, 0600); err != nil {
					t.Fatal(err)
				}
			}
			transcript := conversation.NewStore(dir, logger, conversation.WithDB(h.db))
			runtime := &networkResumeRuntime{}
			bridge := chatbridge.New(orchestrator.New(runtime, nil, logger), runtime, transcript, logcollector.NewWriter(dir, logger), resolver, chatbridge.BridgeConfig{}, logger)
			build := &networkResumeBuild{}
			bridge.SetProvisioningEnqueuer(build)
			emit := func(ws.ChatEvent) {}
			err = bridge.HandleChatMessage(ctx, user, chat, content, emit, opts)
			if !errors.Is(err, ws.ErrCrewProvisioning) || !build.pending.Opts.UserMessagePersisted || resolver.run != "" {
				t.Fatalf("defer provision: %v, options=%+v, admitted run=%q", err, build.pending.Opts, resolver.run)
			}
			if _, err := queue.Get(ctx, chat, item.ID); !errors.Is(err, chatqueue.ErrNotFound) {
				t.Fatalf("original queue row persisted: %v", err)
			}
			saved, err := transcript.ReadTranscriptForRecovery(ctx, chat)
			if err != nil || len(saved) != 1 {
				t.Fatalf("transcript before resume: %d messages, err=%v", len(saved), err)
			}
			if m := saved[0]; m.ID != conversation.NetworkContinuationMessageID(item.ID) || m.Role != conversation.RoleUser || m.AuthorUserID != user || m.Content != content {
				t.Fatalf("unexpected continuation saved before resume: %+v", m)
			}
			if tt.revoke {
				tx, err := h.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := egresspolicy.UpdateRequestAvailability(ctx, tx, crew, "restricted", []string{"kept.example"}, false); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			resolver.info.CachedImage = "crewship-cache:ready"
			resolver.info.CachedRequirements = &devcontainer.AggregatedRequirements{
				AdapterBinaries: []string{"claude"}, AdapterReleasePolicy: devcontainer.AdapterReleasePolicy([]string{"claude"}),
			}
			pending := build.pending
			pending.Opts.HumanResume = true
			err = bridge.HandleChatMessage(ctx, pending.UserID, pending.ChatID, pending.Content, emit, pending.Opts)
			wantErr := errNetworkResumeAdmitted
			if tt.revoke {
				wantErr = chatqueue.ErrNetworkContinuationUnavailable
			}
			if !errors.Is(err, wantErr) || resolver.run == "" {
				t.Fatalf("resume: %v, want %v from durable admission", err, wantErr)
			}
			if _, owned, err := work.NewStore(h.db).HostChatAttempt(ctx, resolver.run); err != nil || owned == tt.revoke {
				t.Fatalf("durable attempt owned=%t, err=%v, revoked=%t", owned, err, tt.revoke)
			}
			var turns int
			if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversation_messages WHERE session_id=? AND role='user' AND id=?`,
				chat, conversation.NetworkContinuationMessageID(item.ID)).Scan(&turns); err != nil || turns != 1 {
				t.Fatalf("saved user continuation count=%d, err=%v", turns, err)
			}
			messages, err := transcript.Read(ctx, chat, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			turns = 0
			for _, message := range messages {
				if message.Role == conversation.RoleUser {
					turns++
				}
			}
			if turns != 1 {
				t.Fatalf("saved user turns=%d, want one", turns)
			}
		})
	}
}
