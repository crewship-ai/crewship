package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestAcceptance_SeedDatasetReadOnly(t *testing.T) {
	t.Setenv("HOME", seedStateTempDir(t))
	t.Setenv("SEED_NOTIFY_KIND", "")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.ContentLength > 0 {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(405)
			return
		}
		var data any
		switch r.URL.Path {
		case "/api/v1/workspaces/ws/access/me":
			data = verifyObject{"membership_id": "admin-member"}
		case "/api/v1/workspaces/ws/members":
			data = []any{verifyObject{"id": "admin-member", "user_id": "bootstrap"}, verifyObject{"id": "demo-member", "user_id": "demo", "role": "OWNER", "user": verifyObject{"email": "demo@crewship.ai"}}}
		case "/api/v1/crews":
			data = []any{verifyObject{"slug": "engineering", "id": "crew"}}
		case "/api/v1/memory/export":
			data = verifyObject{"documents": []any{verifyObject{"path": "daily/2026-10-01.md", "body": "Jantar47"}, verifyObject{"path": "notes/2026-10-02.md", "body": "another record"}}}
		case "/api/v1/inbox":
			row := verifyObject{"id": "ibx_s:2026-11-30T00:01:00Z", "workspace_id": "ws", "source_id": "s:2026-11-30T00:01:00Z", "state": "unread", "kind": "schedule_missed", "payload": verifyObject{"schedule_id": "s", "missed_count": 2, "catchup_policy": "skip"}}
			if r.URL.Query().Get("state") != "all" {
				t.Errorf("verify omitted history")
			}
			if r.URL.Query().Get("cursor") == "" {
				data = verifyObject{"rows": []any{row}, "has_more": true, "next_cursor": "next"}
			} else {
				row["id"] = "ibx_h:2026-11-29T00:01:00Z"
				row["state"] = "resolved"
				data = verifyObject{"rows": []any{row}}
			}
		case "/api/v1/inbox/ibx_s:2026-11-30T00:01:00Z", "/api/v1/inbox/ibx_h:2026-11-29T00:01:00Z":
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/inbox/")
			state := "unread"
			if id == "ibx_h:2026-11-29T00:01:00Z" {
				state = "resolved"
			}
			data = verifyObject{"id": id, "workspace_id": "ws", "kind": "schedule_missed", "source_id": "s:2026-11-30T00:01:00Z", "state": state, "payload": verifyObject{"schedule_id": "s", "missed_count": 2, "catchup_policy": "skip"}}
		case "/api/v1/workspaces/ws/pipeline-schedules":
			data = []any{verifyObject{"id": "s"}}
		case "/api/v1/approvals":
			data = verifyObject{"rows": []any{}}
		case "/api/v1/documents/status":
			data = verifyObject{"enabled": false, "wordcraft_native": false, "gridcraft_native": false, "applications": verifyObject{"wordcraft": "closed", "gridcraft": "closed"}}
		default:
			if strings.Contains(r.URL.Path, "/agents/") && strings.Contains(r.URL.Path, "/chats") {
				t.Error("bootstrap read another user's chats")
			}
			w.WriteHeader(404)
			return
		}
		if e := json.NewEncoder(w).Encode(data); e != nil {
			t.Error(e)
		}
	}))
	defer server.Close()
	var previous string
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		e := verifyFullDataset(cli.NewClient(server.URL, "x", "ws"), &out, false)
		if e == nil {
			t.Fatal("missing rows must fail")
		}
		text := out.String()
		for _, want := range []string{"memory.record OK 1 " + verifyMemoryID("crew", "daily/2026-10-01.md"), "memory.entries OK 2", "users.demo-owner OK 1 demo", "inbox.missed_schedule OK 1 ibx_s:2026-11-30T00:01:00Z", "inbox.history.resolved OK 1 ibx_h:2026-11-29T00:01:00Z", "chat.reply POLICY 0", "showcase.first-week PREREQ 0", "inbox.dm SKIP 0"} {
			if !strings.Contains(strings.Join(strings.Fields(text), " "), want) {
				t.Errorf("missing %q", want)
			}
		}
		if i == 1 && previous != text {
			t.Fatal("second read changed result")
		}
		previous = text
	}
	if calls == 0 {
		t.Fatal("no API reads")
	}
}
func TestSeedVerifyDataset(t *testing.T) {
	for _, status := range []string{"OK", "MISSING", "FAILED", "POLICY", "PREREQ", "SKIP"} {
		t.Run(status, func(t *testing.T) {
			v := datasetVerifier{}
			v.row("test", status, "id", "id", "private/value")
			var out bytes.Buffer
			err := v.print(&out)
			if (err != nil) != (status == "MISSING" || status == "FAILED") || strings.Contains(out.String(), "private") {
				t.Fatal(out.String(), err)
			}
		})
	}
	messages := []verifyObject{{"role": "user", "metadata": verifyObject{"ask_submission": verifyObject{"form_id": "check-form", "submission_id": "id", "values": verifyObject{"record": "FORM-103"}}}}}
	if kinds := verifyTranscriptKinds(messages, "sheet"); kinds["chat.ask-pending"] || kinds["chat.ask-answered"] {
		t.Fatal("submission alone is not a pending draft or answer")
	}
	messages = append(messages, verifyObject{"role": "assistant", "content": "FORM-103", "run_id": "r", "parts": []any{verifyObject{"type": "tool_call", "tool_name": "read"}}})
	kinds := verifyTranscriptKinds(messages, "sheet")
	if !kinds["chat.ask-answered"] || kinds["chat.tool"] || !kinds["chat.reply"] {
		t.Fatal(fmt.Sprint(kinds))
	}
}

func TestSeedVerifyDatasetDispatchGrant(t *testing.T) {
	const ws, actor, agent = "ws", "owner", "alex-id"
	dedicated := verifyDispatchChat(ws, agent)
	for _, tc := range []struct{ name, id, first, second string }{
		{"unrelated", "unrelated", "MISSING", "MISSING"},
		{"dedicated-tool-only", dedicated, "OK", "MISSING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grantsRead := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.URL.Path {
				case "/api/v1/agents":
					data = []any{verifyObject{"slug": "alex", "id": agent}}
				case "/api/v1/agents/alex-id/chats":
					data = []any{verifyObject{"id": tc.id, "agent_id": agent, "created_by_caller": true}}
				case "/api/v1/chats/" + tc.id + "/messages":
					data = verifyObject{"messages": []any{verifyObject{"role": "user", "content": verifyDispatchPrompt}, verifyObject{"role": "assistant", "parts": []any{verifyObject{"type": "tool_call", "tool_name": "search"}}}}}
				case "/api/v1/agents/alex-id/chats/" + tc.id + "/shares":
					grantsRead++
					data = verifyObject{"shares": []any{verifyObject{"id": "g", "chat_id": tc.id, "workspace_id": ws, "agent_id": agent, "issued_by_user_id": actor, "expires_at": "2099-01-01T00:00:00Z"}}}
				default:
					data = []any{}
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			v := datasetVerifier{ws: ws, actor: actor, owner: actor}
			v.reader = cli.NewClient(server.URL, "x", "")
			v.chats()
			for _, row := range v.rows {
				if row.area == "chat.shared" && row.status != tc.first || row.area == "ops.direct-share" && row.status != tc.second {
					t.Errorf("%s %s", row.area, row.status)
				}
			}
			if (grantsRead > 0) != (tc.id == dedicated) {
				t.Fatalf("unexpected grant reads: %d", grantsRead)
			}
		})
	}
}

func TestSeedVerifyDatasetAutomationHistory(t *testing.T) {
	rule := verifyObject{"enabled": true, "event_type": "mission.status_change", "matcher": verifyObject{"mission_ids": []any{"issue"}}, "action": verifyObject{"routine_slug": "order-confirmation"}}
	if !verifyDispatchRule(rule, "issue") || verifyDispatchRule(rule, "other") {
		t.Fatal("issue matcher scope")
	}
	rule["matcher"].(verifyObject)["crew_ids"] = []any{"edited"}
	if verifyDispatchRule(rule, "issue") {
		t.Fatal("changed rule matched")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch {
		case r.URL.Path == "/api/v1/journal" && r.URL.Query().Get("cursor") == "":
			data = verifyObject{"entries": []any{verifyObject{"payload": verifyObject{"pipeline_id": "other"}}}, "next_cursor": "older"}
		case r.URL.Path == "/api/v1/journal" && r.URL.Query().Get("cursor") == "older":
			data = verifyObject{"entries": []any{verifyObject{"payload": verifyObject{"pipeline_id": "receiver", "run_id": "run"}}}}
		case r.URL.Path == "/workspace/pipeline-runs/run":
			data = verifyObject{"id": "run", "pipeline_slug": "order-confirmation", "triggered_via": "automation", "triggered_by_id": "rule", "status": "completed", "outcome": "SUCCEEDED", "output": "true"}
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer server.Close()
	v := datasetVerifier{reader: cli.NewClient(server.URL, "", "")}
	id, e := v.automationReceipt("/workspace", "receiver", "rule")
	if e != nil || id != "rule" {
		t.Fatal(id, e)
	}
}

func TestSeedVerifyDatasetDispatchOutcomes(t *testing.T) {
	user := verifyObject{"role": "user", "content": verifyDispatchPrompt}
	summary := verifyObject{"role": "user", "content": verifyDispatchSummary}
	fail := verifyObject{"role": "assistant", "content": "flattened private diagnostic", "parts": []any{verifyObject{"type": "error", "content": "private"}}}
	reply := verifyObject{"role": "assistant", "run_id": "r", "content": "private flattened tool trace", "parts": []any{verifyObject{"type": "text", "content": "Order confirmed."}}}
	call := verifyObject{"type": "tool_call", "tool_id": "t"}
	result := verifyObject{"type": "tool_result", "tool_id": "t"}
	for _, tc := range []struct {
		name string
		rows []verifyObject
		want string
	}{
		{"summary", []verifyObject{user, fail, summary, reply}, "r"},
		{"completed-tools", []verifyObject{user, {"role": "assistant", "run_id": "r", "parts": []any{call, result}}}, "r"},
		{"unmatched-tool", []verifyObject{user, {"role": "assistant", "run_id": "r", "parts": []any{result}}}, ""},
		{"failed-tool", []verifyObject{user, {"role": "assistant", "run_id": "r", "parts": []any{call, verifyObject{"type": "tool_result", "tool_id": "t", "metadata": verifyObject{"is_error": true}}}}}, ""},
		{"flattened-does-not-override-text", []verifyObject{user, {"role": "assistant", "run_id": "r", "content": "Order confirmed.", "parts": []any{verifyObject{"type": "text", "content": "different"}}}}, ""},
		{"without-run", []verifyObject{user, {"role": "assistant", "content": "Order confirmed."}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := verifyDispatchRunID(tc.rows); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		agent, status string
		exit          int
		ok            bool
	}{{"a", "COMPLETED", 0, true}, {"other", "COMPLETED", 0, false}, {"a", "CANCELLED", 0, false}, {"a", "COMPLETED", 1, false}} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(verifyObject{"id": "r", "agent_id": tc.agent, "status": tc.status, "exit_code": tc.exit})
		}))
		v := datasetVerifier{reader: cli.NewClient(server.URL, "", "")}
		ok, err := v.completedDispatch([]verifyObject{user, reply}, "a")
		server.Close()
		if ok != tc.ok || err != nil {
			t.Fatalf("%v: %t %v", tc, ok, err)
		}
	}
}
func TestSeedVerifyDatasetCancelledRun(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := []any{verifyObject{"status": "CANCELLED", "kind": "agent", "agent_id": "a", "chat_id": "other"}}
		if r.URL.Query().Get("page") == "2" {
			rows = []any{verifyObject{"status": "CANCELLED", "kind": "agent", "agent_id": "a", "chat_id": "demo"}}
		}
		_ = json.NewEncoder(w).Encode(verifyObject{"data": rows, "pagination": verifyObject{"total_pages": 2}})
	}))
	defer server.Close()
	v := datasetVerifier{reader: cli.NewClient(server.URL, "", "")}
	prompt := []verifyObject{{"role": "user", "content": "stop"}}
	for _, tc := range []struct {
		chat     string
		messages []verifyObject
		ok       bool
	}{{"demo", prompt, true}, {"unrelated", prompt, false}, {"demo", append(prompt, verifyObject{"role": "user", "content": "later edit"}), false}} {
		ok, e := v.stoppedChat(tc.messages, "a", tc.chat, "stop")
		if ok != tc.ok || e != nil {
			t.Fatal(ok, e)
		}
	}
}

func TestSeedVerifyDatasetNeedsHumanSources(t *testing.T) {
	for _, tc := range []struct {
		name          string
		ctx           verifyObject
		slug, outcome string
		ok            bool
	}{
		{"issue", verifyObject{"run": "run", "issue": "ENG-2", "mission_id": "m"}, "", "", true},
		{"routine", verifyObject{"run": "run", "routine": "needs-review"}, "needs-review", "NEEDS_HUMAN", true},
		{"other-routine", verifyObject{"run": "run", "routine": "needs-review"}, "unrelated", "NEEDS_HUMAN", false},
		{"other-outcome", verifyObject{"run": "run", "routine": "needs-review"}, "needs-review", "SUCCEEDED", false},
		{"other-source", verifyObject{"run": "different", "routine": "needs-review"}, "needs-review", "NEEDS_HUMAN", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			card := verifyObject{"id": "item", "workspace_id": "ws", "source_id": "run", "kind": "run_needs_human", "state": "resolved", "payload": verifyObject{"context": tc.ctx}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/inbox/item":
					_ = json.NewEncoder(w).Encode(card)
				case "/api/v1/workspaces/ws/pipeline-runs/run":
					_ = json.NewEncoder(w).Encode(verifyObject{"id": "run", "pipeline_slug": tc.slug, "outcome": tc.outcome})
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			v := datasetVerifier{reader: cli.NewClient(server.URL, "", ""), ws: "ws"}
			ok, e := v.inboxSource(verifyInboxKind{key: "run_needs_input"}, card)
			if e != nil || ok != tc.ok {
				t.Fatal(ok, e)
			}
		})
	}
}

func TestSeedVerifyDatasetResolvedSkill(t *testing.T) {
	for _, tc := range []struct {
		action, file string
		ok           bool
	}{{"approved", "skill-demo.md", true}, {"rejected", "skill-demo.md", true}, {"approved", "skill-other.md", false}, {"rejected", "skill-other.md", false}} {
		t.Run(tc.action+"/"+tc.file, func(t *testing.T) {
			card := verifyObject{"id": "i", "kind": "escalation", "workspace_id": "ws", "source_id": "skillprop:crew:skill-demo.md", "state": "resolved", "resolved_action": tc.action, "resolved_by_user_id": "user", "payload": verifyObject{"kind": "skill_proposal", "crew_id": "crew", "file_name": "skill-demo.md", "slug": "demo"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.URL.Path {
				case "/api/v1/inbox/i":
					data = card
				case "/api/v1/skills/proposed":
					data = []any{}
				case "/api/v1/journal":
					data = verifyObject{"entries": []any{verifyObject{"entry_type": "memory.skill_" + tc.action, "crew_id": "crew", "actor_id": "user", "actor_type": "user", "payload": verifyObject{"skill_id": "skill", "slug": "demo", "file_name": tc.file, "skill_path": "/staging/" + tc.file}}}}
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(404)
					return
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			v := datasetVerifier{reader: cli.NewClient(server.URL, "", ""), ws: "ws"}
			ok, e := v.inboxSource(verifyInboxKind{key: "skill_proposal"}, card)
			if e != nil || ok != tc.ok {
				t.Fatalf("%t %v", ok, e)
			}
		})
	}
}

func TestSeedVerifyDatasetAttestedPrerequisite(t *testing.T) {
	for _, code := range []int{404, 405, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" && r.URL.Path == "/api/v1/workspaces" {
					_ = json.NewEncoder(w).Encode([]verifyObject{{"id": "c00000000000000000001", "slug": "ws"}})
					return
				}
				if r.Method != "GET" || r.URL.Path != "/api/v1/demo/scenarios" {
					t.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(code)
			}))
			defer server.Close()
			v := datasetVerifier{reader: cli.NewClient(server.URL, "x", "ws")}
			v.row("inbox.missed_schedule", "OK", "ibx_s:2026-11-30T00:01:00Z")
			v.scenarioEvidence("inbox.gate.custom", nil, false)
			v.row("inbox.question", "MISSING")
			v.row("inbox.digest", "FAILED")
			v.scenarioEvidence("inbox.paused_schedule", nil, false)
			v.scenarioEvidence("inbox.memory_proposal", nil, true)
			v.scenarioEvidence("inbox.system_notice", datasetHTTPStatus(404), false)
			v.checkScenarioPrerequisite()
			want := "MISSING"
			if code == 404 {
				want = "PREREQ"
			}
			if v.rows[0].status != "OK" || v.rows[1].status != want || v.rows[2].status != "MISSING" || v.rows[3].status != "FAILED" || v.rows[4].status != "MISSING" || v.rows[5].status != "MISSING" || v.rows[6].status != "MISSING" || (len(v.rows) == 8) != (code == 500) {
				t.Fatal(v.rows)
			}
		})
	}
}

func TestSeedVerifyDatasetReadBlockingIsStillOpen(t *testing.T) {
	card := verifyObject{"id": "item", "kind": "run_needs_human", "workspace_id": "ws", "source_id": "run", "state": "read", "blocking": true, "payload": verifyObject{"context": verifyObject{"run": "run", "mission_id": "mission", "issue": "D-1"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/inbox":
			_ = json.NewEncoder(w).Encode(verifyObject{"rows": []any{card}})
		case "/api/v1/inbox/item":
			_ = json.NewEncoder(w).Encode(card)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		name, actor, want string
	}{
		{"demo owner reads", "owner", "inbox.history.read OK 1 item"},
		// Read markers are per person; the seed sets this one as the owner.
		{"another owner reads", "operator", "inbox.history.read POLICY"},
	} {
		v := datasetVerifier{reader: cli.NewClient(server.URL, "x", "ws"), ws: "ws", actor: tc.actor, owner: "owner"}
		v.inbox()
		var out bytes.Buffer
		_ = v.print(&out)
		report := strings.Join(strings.Fields(out.String()), " ")
		if !strings.Contains(report, "inbox.run_needs_input OK 1 item") || !strings.Contains(report, "inbox.run_needs_input.history MISSING 0") || !strings.Contains(report, tc.want) {
			t.Fatalf("%s: %s", tc.name, report)
		}
	}
}

func TestSeedVerifyDatasetAttestedCustomApprovals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		correlation verifyObject
		want        string
	}{
		{"ordinary", verifyObject{}, "PREREQ"}, {"wrong source", verifyObject{"demo_sample": "other"}, "MISSING"}, {"missing detail", verifyObject{"demo_sample": "a"}, "MISSING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Errorf("unexpected %s", r.Method)
				}
				switch r.URL.Path {
				case "/api/v1/approvals":
					_ = json.NewEncoder(w).Encode(verifyObject{"rows": []any{verifyObject{"id": "a", "kind": "custom", "status": "pending", "payload": verifyObject{"correlation": tc.correlation}}}})
				case "/api/v1/inbox":
					_ = json.NewEncoder(w).Encode(verifyObject{"rows": []any{}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			v := datasetVerifier{reader: cli.NewClient(server.URL, "x", "ws"), ws: "ws"}
			v.inbox()
			v.checkScenarioPrerequisite()
			for _, row := range v.rows {
				if (row.area == "inbox.gate.custom" || row.area == "inbox.history.custom") && row.status != tc.want {
					t.Fatal(row)
				}
			}
		})
	}
}

func TestSeedVerifyDatasetDenialProof(t *testing.T) {
	for _, reason := range []string{"Keeper not configured", "Policy rejected"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" {
				t.Error("unexpected mutation")
				return
			}
			slug := storyFor("credential_request", "open").Slug()
			if strings.Contains(r.URL.Path, storyFor("credential_request", "history").Slug()) || strings.Contains(r.URL.Path, "run-"+storyFor("credential_request", "history").Slug()) {
				slug = storyFor("credential_request", "history").Slug()
			}
			if strings.Contains(r.URL.Path, "/pipelines/") {
				json.NewEncoder(w).Encode(verifyObject{"id": "pipeline-" + slug, "slug": slug, "author_user_id": "owner", "description": producerMarker, "definition_hash": "pin", "last_recorded_run_id": "run-" + slug})
				return
			}
			output, _ := json.Marshal(verifyObject{"decision": "deny", "status": "DENIED", "reason": reason, "credential_name": storyBySlug(slug).Name, "keeper_judged": true})
			json.NewEncoder(w).Encode(verifyObject{"id": "run-" + slug, "pipeline_id": "pipeline-" + slug, "workspace_id": covWorkspaceIDCli1, "pipeline_slug": slug, "idempotency_key": "full-inbox-v1-" + slug, "definition_hash": "pin", "status": "completed", "step_outputs": verifyObject{"sample": string(output)}, "definition": verifyObject{"steps": []verifyObject{{"id": "sample", "type": "crewship", "action": "escalation.create", "args": verifyObject{"type": "CREDENTIAL"}}}}})
		}))
		v := datasetVerifier{reader: cli.NewClient(server.URL, "", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, owner: "owner"}
		ids := v.keeperDenials()
		server.Close()
		if (len(ids) == 2) != (reason == "Keeper not configured") {
			t.Fatalf("reason %q: %v", reason, ids)
		}
	}
}

func TestSeedVerifyDatasetMissingMentionPrerequisite(t *testing.T) {
	for _, tc := range []struct {
		author string
		route  int
		state  string
		want   string
	}{
		{"sender", 404, "", "PREREQ"}, {"another", 404, "", "MISSING"}, {"sender", 405, "", "MISSING"}, {"sender", 404, "unread", "FAILED"}, {"sender", 404, "read", "MISSING"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/inbox":
				room := "unrelated"
				if tc.state != "" {
					room = "room"
				}
				json.NewEncoder(w).Encode(verifyObject{"rows": []verifyObject{{"id": "card", "state": tc.state, "workspace_id": covWorkspaceIDCli1, "target_user_id": "owner", "kind": "message", "source_id": "mention_" + room + "_owner", "payload": verifyObject{"subkind": "mention", "conversation_id": room}}}})
			case "/api/v1/crews", "/api/v1/agents":
				fmt.Fprint(w, "[]")
			case "/api/v1/inbox/card":
				if tc.state == "read" {
					json.NewEncoder(w).Encode(verifyObject{"id": "card", "state": "read", "workspace_id": covWorkspaceIDCli1, "kind": "message", "source_id": "mention_room_owner", "target_user_id": "owner", "payload": verifyObject{"conversation_id": "room", "subkind": "mention"}})
				} else {
					http.NotFound(w, r)
				}
			case "/api/v1/documents/status":
				fmt.Fprint(w, `{"enabled":false}`)
			case "/api/v1/crew-templates/api-integrations":
				http.NotFound(w, r)
			case "/api/v1/approvals":
				fmt.Fprint(w, `{"rows":[]}`)
			case "/api/v1/workspaces/" + covWorkspaceIDCli1 + "/pipelines/" + storyFor("credential_request", "history").Slug():
				http.NotFound(w, r)
			case "/api/v1/demo/scenarios":
				w.WriteHeader(tc.route)
			case "/api/v1/admin/instance/audit":
				fmt.Fprint(w, `{"rows":[]}`)
			case "/api/v1/admin/users":
				http.NotFound(w, r)
			case "/api/v1/conversations":
				json.NewEncoder(w).Encode(verifyObject{"conversations": []verifyObject{{"id": "room", "workspace_id": covWorkspaceIDCli1, "kind": "channel", "title": "Team lounge"}}})
			case "/api/v1/conversations/room":
				fmt.Fprint(w, `{"id":"room"}`)
			case "/api/v1/conversations/room/messages":
				fmt.Fprintf(w, `{"messages":[{"id":"msg","client_id":"team-chat-demo-mention-owner","conversation_id":"room","author_user_id":%q,"content":"@demo@crewship.ai hello"}]}`, tc.author)
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
			}
		}))
		v := datasetVerifier{reader: cli.NewClient(server.URL, "", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, actor: "owner", owner: "owner", mentionAuthor: "sender"}
		v.inbox()
		v.checkScenarioPrerequisite()
		server.Close()
		got := ""
		for _, row := range v.rows {
			if tc.state == "read" && row.area == "inbox.history.read" && row.status != "OK" {
				t.Fatalf("read history: %+v", row)
			}
			if row.area == "inbox.mention" {
				got = row.status
			}
		}
		if got != tc.want {
			t.Fatalf("%+v: %s", tc, got)
		}
	}
}

func TestSeedVerifyDatasetGridAvailability(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		enabled bool
		want    string
	}{
		{"closed", false, "PREREQ"}, {"open", false, "FAILED"}, {"", false, "FAILED"}, {"open", true, "OK"},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/documents/status":
				json.NewEncoder(w).Encode(verifyObject{"enabled": false, "gridcraft_native": tc.enabled, "applications": verifyObject{"gridcraft": tc.mode}})
			case "/api/v1/pages/cenova-nabidka":
				fmt.Fprint(w, `{"id":"sheet","native_craft_application":"gridcraft"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		v := datasetVerifier{reader: cli.NewClient(api.URL, "", covWorkspaceIDCli1)}
		v.showcase()
		api.Close()
		got := ""
		for _, r := range v.rows {
			if r.area == "showcase.cenova-nabidka" {
				got = r.status
			}
		}
		if got != tc.want {
			t.Fatalf("%+v => %s", tc, got)
		}
	}
}

func TestSeedVerifyDatasetGateExpiry(t *testing.T) {
	now := time.Now().UTC()
	gateChat := func(copy string) string {
		sum := sha256.Sum256([]byte(covWorkspaceIDCli1 + "/agent/dispatch-gate/" + copy))
		return "c" + hex.EncodeToString(sum[:12])
	}
	root, next := gateChat("open"), gateChat("open/after/first")
	for _, tc := range []struct {
		name, state, approval  string
		ttl                    time.Duration
		wrongAnchor, successor bool
		want                   string
	}{
		{"expired", "expired", "timeout", time.Hour, false, false, "POLICY"},
		{"before sweep", "expired", "pending", time.Hour, false, false, "POLICY"},
		{"wrong decision deadline", "expired", "timeout", time.Hour, false, false, "MISSING"},
		{"missing decision deadline", "expired", "timeout", time.Hour, false, false, "MISSING"},
		{"different deadline", "expired", "timeout", 30 * time.Minute, false, false, "MISSING"},
		{"wrong anchor", "expired", "timeout", time.Hour, true, false, "MISSING"},
		{"manual denial", "rejected", "denied", time.Hour, false, false, "MISSING"},
		{"successor", "expired", "timeout", time.Hour, false, true, "OK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error("unexpected mutation")
				}
				chat := root
				id := "first"
				state, approval := tc.state, tc.approval
				created := now.Add(-2 * time.Hour)
				if strings.Contains(r.URL.Path, next) || strings.HasSuffix(r.URL.Path, "/second") {
					chat, id, state, approval, created = next, "second", "pending", "pending", now
				}
				var data any
				switch {
				case r.URL.Path == "/api/v1/agents/agent/chats":
					chat = r.URL.Query().Get("chat_id")
					if chat == root || chat == next && tc.successor {
						data = []verifyObject{{"id": chat, "agent_id": "agent", "workspace_id": covWorkspaceIDCli1, "created_by_caller": true}}
					} else {
						data = []verifyObject{}
					}
				case strings.HasSuffix(r.URL.Path, "/decisions"):
					trigger := "prompt"
					if tc.wrongAnchor {
						trigger = "other"
					}
					expiry := created.Add(tc.ttl).Format(time.RFC3339Nano)
					if tc.name == "wrong decision deadline" {
						expiry = created.Format(time.RFC3339Nano)
					}
					if tc.name == "missing decision deadline" {
						expiry = ""
					}
					data = verifyObject{"snapshot_complete": true, "refs": []verifyObject{{"anchor": verifyObject{"run_id": id, "trigger_message_id": trigger}, "decision": verifyObject{"expires_at": expiry, "status": state, "source": verifyObject{"type": "run_approval", "id": id, "version": "v"}}}}}
				case strings.HasSuffix(r.URL.Path, "/messages"):
					data = verifyObject{"messages": []verifyObject{{"id": "prompt", "role": "user", "content": gatePrompt}}}
				case strings.Contains(r.URL.Path, "/runs/"):
					data = verifyObject{"id": id, "agent_id": "agent", "workspace_id": covWorkspaceIDCli1, "chat_id": chat, "kind": "agent"}
				case strings.Contains(r.URL.Path, "/approvals/"):
					data = verifyObject{"id": id, "kind": "tool_call", "agent_id": "agent", "crew_id": "crew", "workspace_id": covWorkspaceIDCli1, "status": approval, "created_at": created, "timeout_at": created.Add(tc.ttl)}
				default:
					t.Errorf("unknown %s", r.URL.Path)
				}
				json.NewEncoder(w).Encode(data)
			}))
			defer api.Close()
			v := datasetVerifier{reader: cli.NewClient(api.URL, "", covWorkspaceIDCli1), ws: covWorkspaceIDCli1}
			status, _, err := v.gateGeneration("crew", "agent", "open", now)
			if err != nil || status != tc.want {
				t.Fatalf("got %s, %v", status, err)
			}
		})
	}
}

func TestSeedVerifyDatasetChatMissingSheet(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		native any
		want   string
	}{
		{"closed", false, "PREREQ"}, {"open", false, "FAILED"}, {"", false, "FAILED"}, {"closed", nil, "FAILED"}, {"closed", true, "FAILED"},
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/agents":
				fmt.Fprint(w, `[]`)
			case "/api/v1/documents/status":
				json.NewEncoder(w).Encode(verifyObject{"gridcraft_native": tc.native, "applications": verifyObject{"gridcraft": tc.mode}})
			default:
				http.NotFound(w, r)
			}
		}))
		v := datasetVerifier{reader: cli.NewClient(api.URL, "", covWorkspaceIDCli1), owner: "demo", actor: "demo"}
		v.chats()
		api.Close()
		count := 0
		for _, row := range v.rows {
			if row.area == "chat.sheet" || row.area == "chat.tool" {
				count++
				if row.status != tc.want || (tc.want == "PREREQ" && row.detail != "Sheet app closed on this instance") {
					t.Errorf("%+v: %+v", tc, row)
				}
			}
		}
		if count != 2 {
			t.Fatalf("got %d rows", count)
		}
	}
}

func TestVerifyInboxProducerPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name, card, optIn                        string
		listStatus, detailStatus, templateStatus int
		hire, issue                              string
		probe                                    bool
	}{
		{"unconfigured", "unrelated", "", 200, 200, 404, "PREREQ", "SKIP", true},
		{"malformed-issue", "malformed-issue", "", 200, 200, 404, "PREREQ", "MISSING", true},
		{"configured", "", "selected", 200, 200, 200, "MISSING", "MISSING", true},
		{"different-server", "", "other", 200, 200, 403, "FAILED", "SKIP", true},
		{"template-unavailable", "", "", 200, 200, 500, "FAILED", "SKIP", true},
		{"list-unavailable", "", "", 404, 200, 404, "FAILED", "FAILED", false},
		{"existing", "both", "", 200, 200, 404, "OK", "OK", false},
		{"stale", "both", "", 200, 404, 404, "MISSING", "MISSING", false},
		{"detail-unavailable", "both", "", 200, 403, 404, "FAILED", "FAILED", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const selected = "https://example.test"
			opt := tc.optIn
			if opt == "selected" {
				opt = selected
			}
			t.Setenv("SEED_DEV_ISSUE_REVIEW_SERVER", opt)
			hire := verifyObject{"id": "hire", "workspace_id": "ws", "kind": "waitpoint", "source_id": "agent", "state": "unread", "payload": verifyObject{"kind": "hire", "agent_id": "agent"}}
			issue := verifyObject{"id": "review", "workspace_id": "ws", "kind": "message", "source_id": "issue_review_task", "state": "unread", "payload": verifyObject{"mission_id": "task", "issue_identifier": "ENG-1", "new_status": "REVIEW"}}
			templateReads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected %s", r.Method)
				}
				var body any
				switch r.URL.Path {
				case "/api/v1/inbox":
					rows := []verifyObject{}
					switch tc.card {
					case "both":
						rows = append(rows, hire, issue)
					case "malformed-issue":
						issue["source_id"] = "another"
						delete(vfObject(issue, "payload"), "new_status")
						rows = append(rows, issue)
					case "unrelated":
						rows = append(rows, verifyObject{"workspace_id": "ws", "kind": "message", "source_id": "another"})
					}
					w.WriteHeader(tc.listStatus)
					body = verifyObject{"rows": rows}
				case "/api/v1/inbox/hire", "/api/v1/inbox/review":
					w.WriteHeader(tc.detailStatus)
					body = issue
					if r.URL.Path == "/api/v1/inbox/hire" {
						body = hire
					}
				case "/api/v1/crew-templates/api-integrations":
					templateReads++
					w.WriteHeader(tc.templateStatus)
					body = verifyObject{"id": "tmpl", "slug": "api-integrations"}
				case "/api/v1/agents/agent":
					body = verifyObject{"id": "agent"}
				case "/api/v1/documents/status":
					body = verifyObject{"enabled": false}
				case "/api/v1/approvals":
					body = verifyObject{"rows": []any{}}
				default:
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer server.Close()
			v := datasetVerifier{ws: "ws", server: selected, reader: cli.NewClient(server.URL, "x", "ws")}
			v.inbox()
			if (templateReads == 1) != tc.probe || templateReads > 1 {
				t.Errorf("template GETs %d", templateReads)
			}
			want := map[string]string{"inbox.hire": tc.hire, "inbox.issue_ready": tc.issue}
			for _, row := range v.rows {
				status, ok := want[row.area]
				if !ok {
					continue
				}
				delete(want, row.area)
				if row.status != status {
					t.Errorf("%s = %s, want %s", row.area, row.status, status)
				}
				if status == "PREREQ" && !strings.Contains(row.detail, "api-integrations") || status == "SKIP" && !strings.Contains(row.detail, "SEED_DEV_ISSUE_REVIEW_SERVER") {
					t.Errorf("%s missing reason: %q", row.area, row.detail)
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing rows %v", want)
			}
			// Without a resolved history card the history copy is held to the
			// seed's criterion: MISSING after a verified open card, otherwise
			// the open card's own status.
			for _, main := range []struct{ area, status string }{{"inbox.hire", tc.hire}, {"inbox.issue_ready", tc.issue}} {
				wantHistory := main.status
				if wantHistory == "OK" {
					wantHistory = "MISSING"
				}
				found := false
				for _, row := range v.rows {
					if row.area == main.area+".history" {
						found = true
						if row.status != wantHistory {
							t.Errorf("%s.history = %s, want %s", main.area, row.status, wantHistory)
						}
					}
				}
				if !found {
					t.Errorf("%s.history row missing", main.area)
				}
			}
		})
	}
}

func TestSeedVerifyDatasetFileAvailability(t *testing.T) {
	const apps = `{"applications":[` +
		`{"id":"cadcraft","desired":"enabled","component":{"reason":"component_install_failed"}},` +
		`{"id":"figcraft","desired":"disabled","locked":true,"component":{"reason":"component_not_installed"}},` +
		`{"id":"pdfcraft","desired":"disabled","component":{"reason":"component_missing"}},` +
		`{"id":"deckcraft","desired":"disabled","component":{"reason":"component_missing"}}]}`
	for _, tc := range []struct {
		name, files string
		want        map[string]string
		adminReads  int
	}{
		// A missing package is a prerequisite; offered editors need their file.
		{"offered", `{"cadcraft":true,"figcraft":true,"pdfcraft":false,"deckcraft":false}`,
			map[string]string{"harbour-office-plan": "OK", "crewship-on-your-phone": "MISSING", "crewship-on-one-page": "PREREQ", "meet-crewship-presentation": "PREREQ"}, 1},
		// An editor turned on that failed to install is a failure; a locked-off
		// editor and a missing package are prerequisites.
		{"install failed", `{"cadcraft":false,"figcraft":false,"pdfcraft":false}`,
			map[string]string{"harbour-office-plan": "FAILED", "crewship-on-your-phone": "PREREQ", "crewship-on-one-page": "PREREQ", "meet-crewship-presentation": "PREREQ"}, 1},
		// Older servers omit craft_files.
		{"older server", "",
			map[string]string{"harbour-office-plan": "PREREQ", "crewship-on-your-phone": "PREREQ", "crewship-on-one-page": "PREREQ", "meet-crewship-presentation": "PREREQ"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adminReads := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/documents/status":
					if tc.files == "" {
						fmt.Fprint(w, `{"enabled":false}`)
						return
					}
					fmt.Fprintf(w, `{"enabled":false,"craft_files":%s}`, tc.files)
				case datasetCraftAppsPath:
					adminReads++
					fmt.Fprint(w, apps)
				case "/api/v1/pages/harbour-office-plan":
					fmt.Fprint(w, `{"id":"drawing","native_craft_application":"cadcraft"}`)
				case "/api/v1/pages/crewship-on-one-page":
					t.Error("looked up an unavailable PDF")
					http.NotFound(w, r)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			v := datasetVerifier{reader: cli.NewClient(api.URL, "", covWorkspaceIDCli1)}
			v.showcase()
			got := map[string]string{}
			for _, r := range v.rows {
				got[r.area] = r.status
			}
			for slug, want := range tc.want {
				if status := got["showcase."+slug]; status != want {
					t.Errorf("%s = %s, want %s", slug, status, want)
				}
			}
			if adminReads != tc.adminReads {
				t.Errorf("instance application reads = %d, want %d", adminReads, tc.adminReads)
			}
		})
	}
}
