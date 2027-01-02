package chatbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stoppedCreation is stopped after the creation of its agent was admitted.
type stoppedCreation struct {
	*scriptedContainer
	stop  func()
	fails func() error
}

func (c *stoppedCreation) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		c.stop()
		return nil, c.fails()
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

// A stop during the creation of the agent's process used to leave the turn
// without an outcome: the agent refused the next message for good, and the
// person was told that it may still be running.
func TestStopWhileTheProcessIsCreated(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		known bool
	}{
		{"it never started", errors.Join(provider.ErrExecNotStarted, context.Canceled), true},
		{"nobody knows", &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var finish *hostChatProof
			status := ""
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					ID     string         `json:"id"`
					Status string         `json:"status"`
					Proof  *hostChatProof `json:"host_chat_proof"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
				}
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					_ = json.NewEncoder(w).Encode(map[string]string{"id": request.ID, "host_chat_work": "v1"})
					return
				}
				if request.Status != "RUNNING" {
					finish, status = request.Proof, request.Status
					if finish == nil || !finish.NotStarted {
						w.WriteHeader(http.StatusConflict)
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"id": path.Base(r.URL.Path), "status": request.Status})
			}))
			defer server.Close()
			info := baseInfo()
			info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: "stopped-creation", WorkspaceID: info.WorkspaceID, AgentID: info.AgentID}
			resolver := &hostChatOutcomeResolver{&ipcOutcomeResolver{capResolver: &capResolver{info: info}, ipc: NewIPCResolver(server.URL, "synthetic-host-token", slog.Default())}}
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			bridge := testBridgeWithContainer(t, resolver, &stoppedCreation{scriptedContainer: &scriptedContainer{}, fails: func() error { return tc.err }, stop: func() {
				if err := stop.Request(); err != nil {
					t.Error(err)
				}
			}})
			err := bridge.HandleChatMessage(ctx, "user-1", "stopped-creation", "hi", func(e ws.ChatEvent) {
				if e.Type == "error" {
					t.Errorf("the person is told of a failure: %s", e.Content)
				}
			})
			mu.Lock()
			defer mu.Unlock()
			if finish == nil || finish.NotStarted != tc.known || finish.ObservedExit != nil || (status == "CANCELLED") != tc.known {
				t.Fatalf("told the server %s, %+v; answer %v", status, finish, err)
			}
			msgs, readErr := bridge.convStore.Read(t.Context(), "stopped-creation", 0, 0)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !tc.known {
				if !errors.Is(err, ws.ErrStopUnconfirmed) || len(msgs) != 1 {
					t.Fatalf("an unknown start is told as %v, chat %+v", err, msgs)
				}
				return
			}
			if !errors.Is(err, ws.ErrRunCancelled) || errors.Is(err, ws.ErrCommandMayFinish) {
				t.Fatalf("the stop is not confirmed: %v", err)
			}
			if len(msgs) != 2 || msgs[1].Content != "" || !strings.Contains(fmt.Sprint(msgs[1].Metadata), InterruptedMetadataKey+":true") {
				t.Fatalf("after a reload the chat holds %+v", msgs)
			}
		})
	}
}
