package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
	"golang.org/x/net/websocket"
)

func TestSeedDatasetGateRefresh(t *testing.T) {
	const agent, crew, ws = "agent", "crew", "workspace"
	root := datasetGateChatID(ws, agent, "open")
	next := datasetGateChatID(ws, agent, "open/after/first")
	created := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	var submitted atomic.Int32
	var exists atomic.Bool
	mux := http.NewServeMux()
	mux.Handle("/ws", websocket.Handler(func(conn *websocket.Conn) {
		for {
			var msg cli.WSMessage
			if err := websocket.JSON.Receive(conn, &msg); err != nil {
				return
			}
			if msg.Type == "send_message" {
				var payload struct {
					Session string `json:"session_id"`
					Content string
				}
				if err := json.Unmarshal(msg.Payload, &payload); err != nil || payload.Session != next || payload.Content != gatePrompt {
					t.Error("unexpected renewal turn")
				}
				submitted.Add(1)
				return
			}
		}
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		write := func(v any) {
			if err := json.NewEncoder(w).Encode(v); err != nil {
				t.Error(err)
			}
		}
		path := r.URL.Path
		switch {
		case path == "/api/v1/agents/agent/chats":
			if r.Method == "GET" {
				if r.URL.Query().Get("chat_id") != next {
					t.Error("unexpected successor lookup")
				}
				if exists.Load() {
					write([]any{map[string]string{"id": next}})
				} else {
					write([]any{})
				}
			} else {
				var b struct {
					ID string `json:"session_id"`
				}
				json.NewDecoder(r.Body).Decode(&b)
				if b.ID == next {
					exists.Store(true)
				}
				write(map[string]string{"id": b.ID})
			}
		case strings.HasPrefix(path, "/api/v1/chats/"):
			chat := strings.Split(path, "/")[4]
			id := "first"
			status := "expired"
			if chat == next {
				id = "second"
				status = "pending"
			} else if chat != root {
				t.Error("unexpected chat")
			}
			switch {
			case strings.HasSuffix(path, "/decisions"):
				var refs []any
				if chat == root || submitted.Load() > 0 {
					refs = append(refs, map[string]any{"anchor": map[string]string{"run_id": "run-" + id, "trigger_message_id": "msg-" + id}, "decision": map[string]any{"source": map[string]string{"type": "run_approval", "id": id, "version": "v1"}, "expires_at": created.Add(time.Hour), "status": status}})
				}
				write(map[string]any{"refs": refs})
			case strings.HasSuffix(path, "/messages"):
				var msgs []any
				if chat == root || submitted.Load() > 0 {
					msgs = append(msgs, map[string]string{"id": "msg-" + id, "role": "user", "content": gatePrompt})
				}
				write(map[string]any{"messages": msgs})
			case strings.HasSuffix(path, "/run-preflight"):
				write(map[string]any{"agent_id": agent, "gate": map[string]bool{"blocking": true, "rule_matches": true}})
			default:
				t.Error(path)
				http.NotFound(w, r)
			}
		case strings.HasPrefix(path, "/api/v1/runs/"):
			id := strings.TrimPrefix(path, "/api/v1/runs/")
			chat := root
			if id == "run-second" {
				chat = next
			}
			write(map[string]string{"id": id, "workspace_id": ws, "chat_id": chat, "kind": "agent", "agent_id": agent})
		case strings.HasPrefix(path, "/api/v1/approvals/"):
			id := strings.TrimPrefix(path, "/api/v1/approvals/")
			status := "timeout"
			if id == "second" {
				status = "pending"
			}
			write(map[string]any{"id": id, "kind": "tool_call", "agent_id": agent, "crew_id": crew, "workspace_id": ws, "created_at": created, "timeout_at": created.Add(time.Hour), "status": status})
		case path == "/api/v1/ws-token":
			write(map[string]string{"token": "fixture"})
		default:
			t.Error(path)
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	p := inboxProducer{c: cli.NewClient(srv.URL, "fixture", ""), ws: ws, dir: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		refresh    bool
		status, id string
		sends      int32
	}{{false, "POLICY", "first", 0}, {true, "CREATED", "second", 1}, {false, "EXISTING", "second", 1}, {true, "EXISTING", "second", 1}} {
		r, err := p.gateGenerations(ctx, agent, crew, "open", tc.refresh)
		if err != nil || r.Status != tc.status || r.ID != tc.id || submitted.Load() != tc.sends {
			t.Fatal(r, err, submitted.Load())
		}
		if r.Status == "POLICY" && (r.Detail != gateExpiryPolicy || exists.Load()) {
			t.Fatal("default seed started renewal")
		}
	}
}
func TestSeedDatasetGateExpiryProof(t *testing.T) {
	start := time.Now().UTC()
	for _, tc := range []struct {
		status                   string
		ttl, elapsed, projection time.Duration
		want                     bool
	}{
		{"timeout", time.Hour, time.Hour, time.Hour, true}, {"pending", time.Hour, 2 * time.Hour, time.Hour, true}, {"denied", time.Hour, 2 * time.Hour, time.Hour, false}, {"pending", time.Hour, time.Minute, time.Hour, false}, {"timeout", time.Minute, 2 * time.Hour, time.Minute, false}, {"timeout", time.Hour, 2 * time.Hour, time.Minute, false},
	} {
		row := gateApproval{Created: start, Deadline: start.Add(tc.ttl), Status: tc.status}
		if got := row.defaultExpiry(start.Add(tc.projection), start.Add(tc.elapsed)); got != tc.want {
			t.Fatal(tc, got)
		}
	}
}

func TestSeedDatasetGateFlagRequiresFull(t *testing.T) {
	flag := seedCmd.Flags().Lookup("refresh-expired-gate")
	original, changed := flag.Value.String(), flag.Changed
	defer func() { _ = flag.Value.Set(original); flag.Changed = changed }()
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; w.WriteHeader(500) }))
	defer srv.Close()
	for _, tc := range []struct {
		args     []string
		executed bool
	}{{[]string{"--refresh-expired-gate"}, false}, {[]string{"--refresh-expired-gate", "--dataset", "other"}, false}, {[]string{"--refresh-expired-gate", "--dataset", "full"}, true}} {
		ran := false
		cmd := &cobra.Command{Use: "seed", PreRunE: seedCmd.PreRunE, RunE: func(*cobra.Command, []string) error {
			ran = true
			if !tc.executed {
				resp, err := http.Post(srv.URL, "application/json", nil)
				if err == nil {
					resp.Body.Close()
				}
			}
			return nil
		}}
		cmd.Flags().AddFlag(flag)
		cmd.Flags().String("dataset", "", "")
		cmd.SetArgs(tc.args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		err := cmd.Execute()
		if (err == nil) != tc.executed || ran != tc.executed || requests != 0 {
			t.Fatal(tc.args, err, ran, requests)
		}
	}
}
