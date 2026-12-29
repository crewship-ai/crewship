package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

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
)

type schedulerRuntime struct{ networkResumeRuntime }

func (*schedulerRuntime) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{State: "running"}, nil
}

type schedulerAdmission struct {
	chat, run string
	err       error
}
type schedulerResolver struct {
	*networkResumeResolver
	admissions chan schedulerAdmission
}

func (r *schedulerResolver) CreateRun(ctx context.Context, run, agent, chat, workspace, trigger string, meta map[string]any) error {
	err := r.IPCResolver.CreateRun(ctx, run, agent, chat, workspace, trigger, meta)
	r.admissions <- schedulerAdmission{chat, run, err}
	if err != nil {
		return err
	}
	return errNetworkResumeAdmitted
}

func TestNetworkContinuationSchedulerRecoversTornRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cut    int
		revoke bool
	}{{"missing newline", 1, false}, {"revoked after torn body", 8, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h, workspace, agent := covIRunFixture(t)
			wireTestJournalForHandler(t, h.db, h)
			var user string
			if err := h.db.QueryRowContext(ctx, "SELECT user_id FROM workspace_members WHERE workspace_id=? LIMIT 1", workspace).Scan(&user); err != nil {
				t.Fatal(err)
			}
			const crew = "sweep-crew"
			execOrFatal(t, h.db, "INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Crew','sweep-crew')", crew, workspace)
			execOrFatal(t, h.db, "UPDATE agents SET crew_id=? WHERE id=?", crew, agent)
			queue := chatqueue.NewStore(h.db)
			// Observe committed claims, including ones too short to sample from another goroutine.
			execOrFatal(t, h.db, "CREATE TABLE observed_claims(item_id TEXT)")
			execOrFatal(t, h.db, "CREATE TRIGGER observe_claim AFTER UPDATE OF state ON chat_queued_messages WHEN NEW.state='starting' AND OLD.state<>'starting' BEGIN INSERT INTO observed_claims VALUES(NEW.id); END")
			// A sweep can reclaim the item before the next poll and exhaust
			// all retries. Record each committed return to the queue.
			execOrFatal(t, h.db, "CREATE TABLE observed_retries(item_id TEXT)")
			execOrFatal(t, h.db, `CREATE TRIGGER observe_retry AFTER UPDATE OF state ON chat_queued_messages
				WHEN OLD.state='starting' AND NEW.state='queued'
				BEGIN INSERT INTO observed_retries VALUES(NEW.id); END`)
			count := func(sql string, args ...any) int {
				t.Helper()
				var n int
				if err := h.db.QueryRowContext(ctx, sql, args...).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			addChat := func(chat string) chatqueue.Item {
				t.Helper()
				execOrFatal(t, h.db, "INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,?,?,'private')", chat, workspace, agent, user)
				receipt, err := chataudience.CaptureTrusted(ctx, h.db, chat, user, nil)
				if err != nil || receipt == nil {
					t.Fatalf("capture authority: %v", err)
				}
				raw, err := json.Marshal(receipt)
				if err != nil {
					t.Fatal(err)
				}
				item, err := queue.EnqueueWithAuthority(ctx, chat, user, "continue "+chat, nil, 0, string(raw))
				if err != nil {
					t.Fatal(err)
				}
				execOrFatal(t, h.db, "INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES(?,?,?,443,'active','now','now')", chat, crew, chat+".example")
				execOrFatal(t, h.db, "INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority,queued_message_id) VALUES(?,?,?,?,?,?)", chat, "origin-"+chat, chat, agent, string(raw), item.ID)
				return item
			}
			damaged := addChat("damaged")
			dir := t.TempDir()
			logger := newTestLogger()
			fixture := conversation.NewStore(dir, logger)
			message := conversation.Message{ID: conversation.NetworkContinuationMessageID(damaged.ID), AgentID: agent, Role: conversation.RoleUser, AuthorUserID: user, Content: damaged.Content}
			if err := fixture.Append(ctx, damaged.ChatID, message); err != nil {
				t.Fatal(err)
			}
			fixture.Close()
			path := filepath.Join(dir, "conversations", damaged.ChatID+".jsonl")
			full, err := os.ReadFile(path)
			if err != nil || len(full) <= tc.cut {
				t.Fatalf("read fixture: %v", err)
			}
			torn := full[:len(full)-tc.cut]
			if err := os.Truncate(path, int64(len(torn))); err != nil {
				t.Fatal(err)
			}

			mux := http.NewServeMux()
			mux.Handle("POST /api/v1/internal/runs", h.requireInternal(http.HandlerFunc(h.CreateRun)))
			server := httptest.NewServer(mux)
			defer server.Close()
			resolver := &schedulerResolver{networkResumeResolver: &networkResumeResolver{IPCResolver: chatbridge.NewIPCResolver(server.URL, "tok", logger), db: h.db, info: chatbridge.ChatInfo{
				LLMProvider: "ANTHROPIC",
				Credentials: []orchestrator.Credential{{ID: "test", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: "fixture", Type: "API_KEY", Provider: "ANTHROPIC"}},
				AgentID:     agent, AgentSlug: "sweeper", CrewID: crew, CrewSlug: crew, WorkspaceID: workspace, CLIAdapter: "CLAUDE_CODE", Visibility: "private", CachedImage: "crewship-cache:ready", CachedRequirements: &devcontainer.AggregatedRequirements{AdapterBinaries: []string{"claude"}, AdapterReleasePolicy: devcontainer.AdapterReleasePolicy([]string{"claude"})},
			}}, admissions: make(chan schedulerAdmission, 16)}
			store := conversation.NewStore(dir, logger, conversation.WithDB(h.db))
			defer store.Close()
			runtime := &schedulerRuntime{}
			bridge := chatbridge.New(orchestrator.New(runtime, nil, logger), runtime, store, logcollector.NewWriter(dir, logger), resolver, chatbridge.BridgeConfig{}, logger)
			bridge.SetChatQueue(queue, nil)
			bridge.StartCredentialWaitSweeper(ctx)
			defer cancel()
			wakeUntil := func(note string, done func() bool) {
				t.Helper()
				until := time.Now().Add(10 * time.Second)
				for !done() {
					if time.Now().After(until) {
						t.Fatalf("timeout waiting for %s", note)
					}
					bridge.PokeCredentialWaits()
					time.Sleep(10 * time.Millisecond)
				}
			}
			claims := func() int { return count("SELECT COUNT(*) FROM observed_claims WHERE item_id=?", damaged.ID) }
			wakeUntil("first retry", func() bool {
				return count(`SELECT EXISTS (
					SELECT 1 FROM observed_retries JOIN observed_claims USING (item_id) WHERE item_id=?
				)`, damaged.ID) == 1
			})
			healthy := addChat("healthy")
			assertStart := func(chat string) {
				t.Helper()
				var got schedulerAdmission
				wakeUntil("admission of "+chat, func() bool {
					select {
					case got = <-resolver.admissions:
						return true
					default:
						return false
					}
				})
				if got.chat != chat || got.err != nil {
					t.Fatalf("unexpected start: %+v", got)
				}
				ledger := work.NewStore(h.db)
				if _, ok, err := ledger.HostChatAttempt(ctx, got.run); err != nil || !ok {
					t.Fatalf("durable admission for %s: %t %v", chat, ok, err)
				}
				// The fixture stops before agent execution, so finish the admitted
				// attempt before the next chat competes for the same agent.
				if err := ledger.FinishHostChat(ctx, got.run, work.HostChatResult{Status: "CANCELLED"}); err != nil {
					t.Fatal(err)
				}
			}
			assertStart(healthy.ChatID)
			wakeUntil("damaged request to pause", func() bool {
				row, err := queue.Get(ctx, damaged.ChatID, damaged.ID)
				return err == nil && row.State == chatqueue.StatePaused
			})
			before := claims()
			t.Logf("damaged continuation paused after %d claims", before)
			if before < 2 {
				t.Fatalf("expected bounded repeated claims, got %d", before)
			}
			checkDamaged := func() {
				t.Helper()
				if n := count("SELECT COUNT(*) FROM conversation_messages WHERE id=?", message.ID); n != 0 {
					t.Fatalf("damaged request has %d accepted rows", n)
				}
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, torn) {
					t.Fatalf("damaged transcript changed: %v", err)
				}
			}
			checkDamaged()
			// Observe a later admission while the damaged chat remains paused.
			sentinel := addChat("sentinel")
			assertStart(sentinel.ChatID)
			// CreateRun reports admission before the bridge releases the agent.
			// Repairing the request while the sentinel still owns it would
			// count retries for a busy agent as retries of the repaired request.
			wakeUntil("sentinel to release the agent", func() bool {
				return !bridge.AgentRunLock().InFlight(agent)
			})
			if claims() != before {
				t.Fatal("paused continuation was retried")
			}
			if err := os.WriteFile(path, full, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.revoke {
				tx, err := h.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if err := egresspolicy.UpdateRequestAvailability(ctx, tx, crew, "restricted", []string{"healthy.example", "sentinel.example"}, false); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if _, err := bridge.SendQueuedNow(ctx, damaged.ChatID, damaged.ID, user); !errors.Is(err, chatqueue.ErrNotFound) {
					t.Fatalf("revoked send: %v", err)
				}
			} else {
				// A concurrent sweep can claim the promoted item before SendQueuedNow.
				if _, err := bridge.SendQueuedNow(ctx, damaged.ChatID, damaged.ID, user); err != nil {
					t.Fatalf("resume: %v", err)
				}
				assertStart(damaged.ChatID)
			}
			last := addChat("last")
			assertStart(last.ChatID)
			if _, err := queue.Get(ctx, damaged.ChatID, damaged.ID); !errors.Is(err, chatqueue.ErrNotFound) {
				t.Fatalf("settled row: %v", err)
			}
			want := 1
			if tc.revoke {
				want = 0
			}
			if n := count("SELECT COUNT(*) FROM conversation_messages WHERE id=?", message.ID); n != want {
				t.Fatalf("accepted copies: %d want %d", n, want)
			}
			rows, err := store.ReadTranscriptForRecovery(ctx, damaged.ChatID)
			if err != nil {
				t.Fatal(err)
			}
			users := 0
			for _, m := range rows {
				if m.Role == conversation.RoleUser {
					users++
					if m.ID != message.ID || m.Content != message.Content || m.AuthorUserID != user {
						t.Fatalf("changed turn: %+v", m)
					}
				}
			}
			if users != 1 {
				t.Fatalf("got %d user turns", users)
			}
			if n := count("SELECT COUNT(*) FROM work_attempts a JOIN work_items w ON w.id=a.work_id WHERE w.session_id=? AND w.source_ref=?", damaged.ChatID, message.ID); n != want {
				t.Fatalf("durable starts: %d want %d", n, want)
			}
			if after := claims(); after != before+want {
				t.Fatalf("post-repair claims: %d want %d", after-before, want)
			}
			if wakes, err := queue.QueueReadyNetworkRuns(ctx); err != nil || len(wakes) != 0 {
				t.Fatalf("outstanding network wakes: %v, %v", wakes, err)
			}
		})
	}
}
