package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/hooks"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSeedDatasetOperations(t *testing.T) {
	t.Run("tool-only response", func(t *testing.T) {
		for _, tc := range []struct {
			parts            string
			complete, failed bool
		}{
			{`[{"type":"tool_call","tool_id":"a"},{"type":"tool_result","tool_id":"a"}]`, true, false},
			{`[{"type":"tool_call","tool_id":"a"}]`, false, false},
			{`[{"type":"tool_call","tool_id":"a"},{"type":"tool_result","tool_id":"a","metadata":{"is_error":true}}]`, false, true},
			{`[{"type":"tool_call","tool_id":"a"},{"type":"tool_result","tool_id":"a"},{"type":"error"}]`, false, true},
		} {
			var transcript dispatchTranscript
			raw := fmt.Sprintf(`{"messages":[{"role":"user","content":%q},{"role":"assistant","parts":%s}]}`, seeddata.DispatchPrompt, tc.parts)
			if err := json.Unmarshal([]byte(raw), &transcript); err != nil {
				t.Fatal(err)
			}
			ok, text, _, err := transcript.check()
			if ok != tc.complete || (err == errDispatchTurnFailed) != tc.failed || (ok && (len(text) != 1 || text[0] != "user\n"+seeddata.DispatchPrompt)) {
				t.Fatal(ok, text, err)
			}
		}
	})
	t.Run("one summary after an error", func(t *testing.T) {
		var tr dispatchTranscript
		start := fmt.Sprintf(`{"role":"user","content":%q},{"role":"assistant","parts":[{"type":"error"}]}`, seeddata.DispatchPrompt)
		summary := fmt.Sprintf(`,{"role":"user","content":%q}`, dispatchSummaryPrompt)
		for i, tail := range []string{"", summary, summary + fmt.Sprintf(`,{"role":"assistant","content":%q}`, seeddata.DispatchReply), summary + `,{"role":"assistant","parts":[{"type":"error"}]}`} {
			if err := json.Unmarshal([]byte(`{"messages":[`+start+tail+`]}`), &tr); err != nil {
				t.Fatal(err)
			}
			retry, done, projection, _, err := tr.summaryState()
			if retry != (i == 0) || done != (i == 2) || (err != nil) != (i == 3) || (done && len(projection) != 3) {
				t.Fatal(i, retry, done, err)
			}
		}
	})
	t.Run("summary recovery with terminal run", func(t *testing.T) {
		msgs := []map[string]any{}
		runStatus := "RUNNING"
		reads := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/chats/chat/messages":
				json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
			case "/api/v1/agents/agent/runs":
				json.NewEncoder(w).Encode([]any{})
			case "/api/v1/runs/final":
				reads++
				if reads == 2 {
					runStatus = "COMPLETED"
				}
				json.NewEncoder(w).Encode(map[string]any{"id": "final", "agent_id": "agent", "status": runStatus})
			default:
				t.Error("unexpected request")
				w.WriteHeader(404)
			}
		}))
		defer srv.Close()
		d := opsDataset{c: cli.NewClient(srv.URL, "fixture", ""), dir: t.TempDir()}
		send := func(prompt string) error {
			msgs = append(msgs, map[string]any{"role": "user", "content": prompt})
			switch len(msgs) {
			case 1:
				msgs = append(msgs, map[string]any{"role": "assistant", "parts": []any{map[string]string{"type": "error"}}})
			case 3:
				msgs = append(msgs, map[string]any{"role": "assistant", "content": seeddata.DispatchReply, "run_id": "final"})
			default:
				t.Fatal("duplicate prompt")
			}
			return nil
		}
		if out, err := d.awaitDispatch(context.Background(), "chat", "agent", send, time.Millisecond); err != nil || len(out) != 3 || len(msgs) != 4 || reads != 2 {
			t.Fatal(err, reads)
		}
		runStatus = "CANCELLED"
		if _, err := d.awaitDispatch(context.Background(), "chat", "agent", send, time.Millisecond); err != errDispatchTurnFailed {
			t.Fatal("canceled run accepted", err)
		}
	})
	t.Run("run belongs to accepted reply", func(t *testing.T) {
		var tr dispatchTranscript
		raw := fmt.Sprintf(`{"messages":[{"role":"user","content":%q},{"role":"assistant","parts":[{"type":"tool_call","tool_id":"x"},{"type":"tool_result","tool_id":"x"}],"run_id":"cancelled"},{"role":"assistant","parts":[{"type":"thinking"}],"run_id":"unrelated"}]}`, seeddata.DispatchPrompt)
		if err := json.Unmarshal([]byte(raw), &tr); err != nil {
			t.Fatal(err)
		}
		_, ok, _, run, err := tr.summaryState()
		if !ok || err != nil || run != "cancelled" {
			t.Fatal(ok, run, err)
		}
	})
	t.Run("summary reservation at submission", func(t *testing.T) {
		d := opsDataset{dir: t.TempDir()}
		attempts := 0
		send := func(connected bool) error {
			if !connected {
				return errors.New("subscribe failed")
			}
			return d.submitDispatch("chat", dispatchSummaryPrompt, func() error { attempts++; return io.ErrUnexpectedEOF })
		}
		if err := send(false); err == nil {
			t.Fatal("unexpected subscription")
		}
		if err := send(true); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		if err := send(true); !errors.Is(err, os.ErrExist) || attempts != 1 {
			t.Fatal(err, attempts)
		}
	})
	t.Run("automation only moves the original issue revision", func(t *testing.T) {
		for _, tc := range []struct {
			name, actor         string
			latest, patchStatus int
			wantPatch, wantOK   bool
			later               string
		}{
			{"pristine", "creator", 1, 200, true, true, ""}, {"manual change", "creator", 2, 200, false, false, ""}, {"unknown actor", "other", 1, 200, false, false, ""}, {"foreign creator", "foreign", 1, 200, false, false, ""}, {"concurrent change", "creator", 1, 409, true, false, ""},
			{"agent comment keeps disposition", "creator", 2, 200, true, true, `,{"seq":2,"mission_id":"issue","actor_type":"agent","actor_id":"alex","action":"commented"}`},
			{"owner comment", "creator", 2, 200, false, false, `,{"seq":2,"mission_id":"issue","actor_type":"user","actor_id":"creator","action":"commented"}`},
			{"agent status change", "creator", 2, 200, false, false, `,{"seq":2,"mission_id":"issue","actor_type":"agent","actor_id":"alex","action":"status_changed"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				patched := false
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/api/v1/workspaces/ws/members":
						io.WriteString(w, `[{"user_id":"creator","email":"demo@crewship.ai","role":"OWNER"}]`)
					case r.URL.Path == "/api/v1/projects/project":
						fmt.Fprintf(w, `{"id":"project","name":%q,"description":%q}`, seeddata.BoardProject, seeddata.BoardDescription)
					case r.URL.Path == "/api/v1/projects/project/milestones":
						fmt.Fprintf(w, `[{"id":"milestone","name":%q,"description":%q}]`, seeddata.BoardMilestone, seeddata.BoardDescription)
					case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/events"):
						fmt.Fprintf(w, `{"latest_seq":%d,"events":[{"seq":1,"mission_id":"issue","actor_type":"user","actor_id":%q,"action":"created"}%s]}`, tc.latest, tc.actor, tc.later)
					case r.Method == "GET":
						creator := "creator"
						if tc.actor == "foreign" {
							creator = tc.actor
						}
						fmt.Fprintf(w, `{"id":"issue","identifier":"ENG-1","crew_id":"crew","project_id":"project","milestone_id":"milestone","project_name":%q,"title":%q,"description":%q,"status":"BACKLOG","priority":"none","revision":2,"authored_via":"user_api","created_by":{"id":%q,"type":"user"}}`, seeddata.BoardProject, seeddata.BoardIssue, seeddata.BoardDescription, creator)
					case r.Method == "PATCH":
						var patch map[string]any
						if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || patch["expected_revision"] != float64(2) || patch["status"] != "TODO" {
							t.Error(patch, err)
						}
						patched = true
						w.WriteHeader(tc.patchStatus)
					default:
						t.Error(r.Method)
					}
				}))
				defer srv.Close()
				d := opsDataset{crew: "crew", ws: "ws"}
				err := d.transitionDispatch(cli.NewClient(srv.URL, "fixture", ""), BoardRecord{ID: "issue", Identifier: "ENG-1", ProjectID: "project", MilestoneID: "milestone"})
				if (err == nil) != tc.wantOK || patched != tc.wantPatch {
					t.Fatal(err, patched)
				}
			})
		}
	})
	t.Run("notification", testDatasetNotification)
	dir := t.TempDir()
	grants := map[string]string{}
	minted, reviews := 0, 0
	var unavailable, pinned bool
	receiptOutput := "true"
	identity, e := opsIdentity(dir)
	if e != nil {
		t.Fatal(e)
	}
	keyed := opsDataset{identity: identity}
	rawKeeper := `{"decision":"WARN"}`
	verifiedBackup := false
	queued := true
	transcript := map[string]any{"messages": []any{map[string]string{"role": "user", "content": seeddata.DispatchPrompt}, map[string]string{"role": "assistant", "content": seeddata.DispatchReply, "run_id": "run-chat"}}}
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
			fmt.Fprintf(w, `{"contents":{"crews":[{"id":"crew"}]},"encryption":{"recipients":[%q]}}`, keyed.recipient())
		case path == "/api/v1/admin/backups/verify":
			io.WriteString(w, `{"valid":true,"size_bytes":100,"manifest":{"contents":{"crews":[{"id":"crew"}]},"checksums":{"payload_sha256":"fixture-checksum"}}}`)
		case path == "/api/v1/admin/backups/restore":
			var b struct {
				Dry      bool `json:"dry_run"`
				Identity string
			}
			if json.NewDecoder(r.Body).Decode(&b) != nil || !b.Dry || b.Identity != keyed.key() {
				t.Error("invalid restore dry run")
			}
			verifiedBackup = true
		case path == "/api/v1/runs/run-chat":
			io.WriteString(w, `{"id":"run-chat","agent_id":"agent","status":"COMPLETED","exit_code":0}`)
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
			if unavailable {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"behavior evaluator not configured"}`)
				return
			}
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["crew_id"] != "crew" {
				t.Error("unscoped memory check")
			}
			reviews++
			io.WriteString(w, `{"request_id":"kpr_test"}`)
		case path == "/api/v1/admin/keeper/aux":
			fmt.Fprintf(w, `{"slots":[{"slot":"behavior","overridden":%t,"model":{"value":"test"}}]}`, pinned)
		case path == "/api/v1/admin/keeper/requests":
			if reviews == 0 {
				io.WriteString(w, "[]")
			} else {
				fmt.Fprintf(w, `[{"ollama_raw_response":%q,"id":"kpr_test","crew_id":"crew","agent_id":"agent","intent":"Behavior check on orders.check_delivery_receipt","request_type":"behavior","decision":"WARN"}]`, rawKeeper)
			}
		default:
			t.Errorf("unexpected route %s", path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	d := opsDataset{ctx: context.Background(), c: cli.NewClient(srv.URL, "owner-token", ""), ws: "ws", crew: "crew", dir: dir, root: "/api/v1/workspaces/ws"}
	d.identity = identity
	unavailable = true
	for _, want := range []string{"SKIP", "MISSING"} {
		pinned = want == "MISSING"
		if status, _, err := d.keeper(); status != want || err == nil {
			t.Fatalf("unavailable evaluator: got %s, want %s", status, want)
		}
	}
	unavailable = false
	if status, id, e := d.automationReceipt("EXISTING", "rule", "pipeline", BoardRecord{Status: "BACKLOG", Identifier: "ENG-1"}); e != nil || status != "EXISTING" || id != "rule" {
		t.Fatal(status, id, e)
	}
	if status, _, e := d.automationReceipt("EXISTING", "other-rule", "pipeline", BoardRecord{Status: "BACKLOG", Identifier: "ENG-1"}); e == nil || status != "MISSING" {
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
	rawKeeper = ""
	if status, _, err := d.keeper(); status != "MISSING" || err == nil {
		t.Fatal("audit without provider evidence")
	}
	if len(grants) != 1 || reviews != 1 || minted != 2 {
		t.Fatal("seed duplicated a grant or paid check")
	}
	info, e := os.Stat(filepath.Join(dir, "dispatch-share.json"))
	if e != nil || info.Mode().Perm() != 0600 {
		t.Fatal("share state must be private")
	}
}

func testDatasetNotification(t *testing.T) {
	for _, name := range []string{"SEED_NOTIFY_KIND", "SEED_NOTIFY_TARGET", "SEED_NOTIFY_SECRET"} {
		t.Setenv(name, "")
	}
	if status, _, err := (opsDataset{}).notification(); status != "SKIP" || err == nil || err.Error() != "owner notification credential not provided" {
		t.Fatal("missing owner credential must skip")
	}
	for _, kind := range []string{"email", "webhook", "ntfy", "telegram", "slack", "discord"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			identity, err := opsIdentity(dir)
			if err != nil {
				t.Fatal(err)
			}
			target := "fixture-target"
			t.Setenv("SEED_NOTIFY_KIND", kind)
			t.Setenv("SEED_NOTIFY_TARGET", target)
			t.Setenv("SEED_NOTIFY_SECRET", "fixture:secret")
			var channels []map[string]any
			tests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/v1/hooks":
					w.WriteHeader(503)
					json.NewEncoder(w).Encode(map[string]string{"error": hooks.PausedMessage})
				case r.Method == "GET":
					json.NewEncoder(w).Encode(map[string]any{"channels": channels})
				case r.URL.Path == "/api/v1/notification-channels":
					var b map[string]any
					if json.NewDecoder(r.Body).Decode(&b) != nil || b["personal"] != true {
						t.Error("invalid channel request")
					}
					ch := map[string]any{"id": "channel", "scope": "user", "enabled": true, "type": b["type"], "provider": b["provider"], "to": b["to"], "url": b["url"]}
					switch kind {
					case "email":
						if b["to"] != target {
							t.Error("email target missing")
						}
					case "webhook":
						if b["url"] != target || b["secret"] != "fixture:secret" {
							t.Error("webhook settings missing")
						}
					default:
						if b["type"] != "shoutrrr" || b["provider"] != kind || b["fields"] == nil {
							t.Error("provider form missing")
						}
					}
					channels = append(channels, ch)
					json.NewEncoder(w).Encode(ch)
				case r.URL.Path == "/api/v1/notification-channels/channel/test":
					tests++
					if tests == 1 {
						http.Error(w, "fixture:secret", 502)
						return
					}
					io.WriteString(w, `{"ok":true,"channel_id":"channel"}`)
				default:
					t.Errorf("unexpected notification route")
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			d := opsDataset{dir: dir, identity: identity, c: cli.NewClient(srv.URL, "fixture", "")}
			if status, _, e := d.hook(); status != "POLICY" || e == nil {
				t.Fatal("release pause must report policy")
			}
			if _, _, e := d.notification(); e == nil || strings.Contains(e.Error(), "fixture:secret") {
				t.Fatal("delivery failure must be reported safely")
			}
			for range 2 {
				if status, id, e := d.notification(); e != nil || id != "channel" || status != "EXISTING" {
					t.Fatal(status, id, e)
				}
			}
			if tests != 2 || len(channels) != 1 {
				t.Fatal("repeated seed duplicated a channel or a successful test send")
			}
		})
	}
}
