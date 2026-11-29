package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSeedDatasetOperations(t *testing.T) {
	dir := t.TempDir()
	grants := map[string]string{}
	minted, reviews := 0, 0
	transcript := map[string]any{"messages": []any{map[string]string{"role": "user", "content": seeddata.DispatchPrompt}, map[string]string{"role": "assistant", "content": seeddata.DispatchReply}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/v1/agents":
			json.NewEncoder(w).Encode([]any{map[string]string{"id": "agent", "agent_role": "LEAD", "crew_id": "crew"}})
		case path == "/api/v1/agents/agent/chats":
			io.WriteString(w, "{}")
		case strings.HasPrefix(path, "/api/v1/chats/"):
			json.NewEncoder(w).Encode(transcript)
		case strings.HasSuffix(path, "/shares") && r.Method == "POST":
			minted++
			id := fmt.Sprintf("grant-%d", minted)
			token := "cshr_" + id
			grants[id] = token
			json.NewEncoder(w).Encode(map[string]any{"share": map[string]string{"id": id}, "token": token})
		case strings.HasPrefix(path, "/api/v1/shared-chats/"):
			id := strings.Split(path, "/")[4]
			if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "Bearer cshr_"+id {
				t.Error("public projection used workspace credentials or query")
			}
			if grants[id] == "" {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(transcript)
		case r.Method == "DELETE":
			delete(grants, filepath.Base(path))
			w.WriteHeader(204)
		case strings.HasSuffix(path, "/memory-health/run"):
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["crew_id"] != "crew" {
				t.Error("unscoped memory check")
			}
			reviews++
			io.WriteString(w, `{"request_id":"kpr_test"}`)
		case strings.HasSuffix(path, "/kpr_test/events"):
			io.WriteString(w, `[{"requesting_crew_id":"crew","request_type":"memory_health","state":"ESCALATE"}]`)
		default:
			t.Errorf("unexpected route %s", path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	d := opsDataset{ctx: context.Background(), c: cli.NewClient(srv.URL, "owner-token", ""), ws: "ws", crew: "crew", dir: dir}
	for _, want := range []string{"CREATED", "EXISTING"} {
		status, id, e := d.share()
		if e != nil || status != want || id != "grant-2" {
			t.Fatalf("share %s %s %v", status, id, e)
		}
		status, id, e = d.keeper()
		if e != nil || status != want || id != "kpr_test" {
			t.Fatalf("keeper %s %s %v", status, id, e)
		}
	}
	if len(grants) != 1 || reviews != 1 || minted != 2 {
		t.Fatal("seed duplicated a grant or paid check")
	}
	info, e := os.Stat(filepath.Join(dir, "dispatch-share.json"))
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("share state must be private")
	}
}
