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
	receiptOutput := "true"
	identity, e := opsIdentity(dir)
	if e != nil {
		t.Fatal(e)
	}
	verifiedBackup := false
	queued := true
	transcript := map[string]any{"messages": []any{map[string]string{"role": "user", "content": seeddata.DispatchPrompt}, map[string]string{"role": "assistant", "content": seeddata.DispatchReply}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == "/api/v1/workspaces/ws/pipelines/"+seeddata.OpsReceiver:
			fmt.Fprintf(w, `{"id":"pipeline","author_crew_id":"crew","status":"active","definition":%s}`, seeddata.OpsReceiptDefinition)
		case path == "/api/v1/workspaces/ws/pipeline-webhooks" && r.Method == "GET":
			fmt.Fprintf(w, `[{"id":"webhook","name":%q,"enabled":true,"target_pipeline_id":"pipeline","last_run_id":"run"}]`, seeddata.OpsWebhook)
		case path == "/api/v1/workspaces/ws/pipeline-runs/run":
			if queued {
				queued = false
				fmt.Fprintf(w, `{"id":"run","pipeline_slug":%q,"status":"QUEUED"}`, seeddata.OpsReceiver)
				return
			}
			fmt.Fprintf(w, `{"id":"run","pipeline_slug":%q,"triggered_via":"webhook","triggered_by_id":"webhook","outcome":"SUCCEEDED","status":"completed","output":%q}`, seeddata.OpsReceiver, receiptOutput)
		case path == "/api/v1/journal":
			if r.URL.Query().Get("cursor") == "" {
				io.WriteString(w, `{"entries":[],"next_cursor":"older"}`)
			} else {
				io.WriteString(w, `{"entries":[{"payload":{"pipeline_id":"pipeline","run_id":"older-run"}}]}`)
			}
		case path == "/api/v1/workspaces/ws/pipeline-runs/older-run":
			io.WriteString(w, `{"id":"older-run","status":"completed","outcome":"SUCCEEDED","output":"true","triggered_via":"automation","triggered_by_id":"rule"}`)
		case path == "/api/v1/admin/backups" && r.Method == "GET":
			io.WriteString(w, `{"data":[{"path":"demo-bundle","scope":"crew","encrypted":true}]}`)
		case path == "/api/v1/admin/backups/inspect":
			fmt.Fprintf(w, `{"contents":{"crews":[{"id":"crew"}]},"encryption":{"recipients":[%q]}}`, identity.Recipient().String())
		case path == "/api/v1/admin/backups/verify":
			io.WriteString(w, `{"valid":true,"size_bytes":100,"manifest":{"contents":{"crews":[{"id":"crew"}]},"checksums":{"payload_sha256":"fixture-checksum"}}}`)
		case path == "/api/v1/admin/backups/restore":
			var b struct {
				Dry      bool `json:"dry_run"`
				Identity string
			}
			if json.NewDecoder(r.Body).Decode(&b) != nil || !b.Dry || b.Identity != identity.String() {
				t.Error("invalid restore dry run")
			}
			verifiedBackup = true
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
		case strings.HasSuffix(path, "/behavior/run"):
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["crew_id"] != "crew" {
				t.Error("unscoped memory check")
			}
			reviews++
			io.WriteString(w, `{"request_id":"kpr_test"}`)
		case path == "/api/v1/admin/keeper/aux":
			io.WriteString(w, `{"slots":[{"slot":"behavior","model":{"value":"test"}}]}`)
		case path == "/api/v1/admin/keeper/requests":
			if reviews == 0 {
				io.WriteString(w, "[]")
			} else {
				io.WriteString(w, `[{"id":"kpr_test","crew_id":"crew","agent_id":"agent","intent":"F4.2 behavior check on demo.dispatch_receipt_review","request_type":"behavior","decision":"WARN"}]`)
			}
		default:
			t.Errorf("unexpected route %s", path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	d := opsDataset{ctx: context.Background(), c: cli.NewClient(srv.URL, "owner-token", ""), ws: "ws", crew: "crew", dir: dir, root: "/api/v1/workspaces/ws"}
	d.identity = identity
	if status, id, e := d.automationReceipt("EXISTING", "rule", "pipeline", boardRecord{Status: "BACKLOG", Identifier: "ENG-1"}); e != nil || status != "EXISTING" || id != "rule" {
		t.Fatal(status, id, e)
	}
	if status, _, e := d.automationReceipt("EXISTING", "other-rule", "pipeline", boardRecord{Status: "BACKLOG", Identifier: "ENG-1"}); e == nil || status != "MISSING" {
		t.Fatal("missing proof must preserve existing issue")
	}

	if status, id, e := d.backup(); e != nil || status != "EXISTING" || id != "fixture-checksum" || !verifiedBackup {
		t.Fatalf("backup verification: %s %s %v", status, id, e)
	}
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
	if status, id, e := d.webhook(); e != nil || status != "EXISTING" || id != "webhook" {
		t.Fatal("existing receipt", status, id, e)
	}
	receiptOutput = "false"
	if _, _, e := d.webhook(); e == nil {
		t.Fatal("unverified receipt")
	}
	if len(grants) != 1 || reviews != 1 || minted != 2 {
		t.Fatal("seed duplicated a grant or paid check")
	}
	info, e := os.Stat(filepath.Join(dir, "dispatch-share.json"))
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("share state must be private")
	}
}
