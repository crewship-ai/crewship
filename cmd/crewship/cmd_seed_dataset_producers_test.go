package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetInboxProducers(t *testing.T) {
	t.Run("resume signed deliveries and preserve history", func(t *testing.T) {
		created, interrupted := false, false
		count := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ws/pipeline-webhooks":
				if r.Method == "GET" {
					if created {
						fmt.Fprint(w, `[{"id":"hook","name":"example","target_pipeline_id":"pipe","enabled":true}]`)
					} else {
						fmt.Fprint(w, "[]")
					}
					return
				}
				if created {
					t.Error("duplicate webhook")
				}
				created = true
				fmt.Fprint(w, `{"id":"hook","token":"fixture","signing_secret":"fixture-secret"}`)
			case "/api/v1/inbox":
				if count < 3 {
					fmt.Fprint(w, `{"rows":[]}`)
				} else {
					fmt.Fprint(w, `{"rows":[{"id":"card","kind":"webhook_fire_failed","workspace_id":"ws","state":"resolved","source_id":"hook","payload":{"pipeline_id":"pipe"}}]}`)
				}
			case "/api/v1/webhooks/fixture":
				if count == 1 && !interrupted {
					interrupted = true
					w.WriteHeader(503)
					return
				}
				if r.Header.Get("X-Crewship-Signature") == "" || r.Header.Get("Authorization") != "" {
					t.Error("invalid delivery authentication")
				}
				count++
				w.WriteHeader(400)
			default:
				t.Error("unexpected request")
				w.WriteHeader(404)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), root: "/ws", ws: "ws", dir: t.TempDir()}
		if _, err := p.webhookFailures(context.Background(), "example", "pipe"); err == nil || count != 1 {
			t.Fatal(err, count)
		}
		st, err := os.Stat(filepath.Join(p.dir, "example.json"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0600 {
			t.Fatal("unsafe credentials")
		}
		for i := 0; i < 2; i++ {
			if id, err := p.webhookFailures(context.Background(), "example", "pipe"); err != nil || id != "hook" || count != 3 {
				t.Fatal(id, err, count)
			}
		}
	})
	t.Run("changed routine cannot start or supply evidence", func(t *testing.T) {
		expected := strings.Repeat("a", 64)
		hasHistory := false
		starts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "POST":
				var b struct {
					Hash string `json:"expected_definition_hash"`
				}
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Hash != expected {
					starts++
					t.Error("missing definition pin")
				}
				w.WriteHeader(409)
			case strings.HasSuffix(r.URL.Path, "/runs"):
				if hasHistory {
					fmt.Fprint(w, `[{"run_id":"other","pipeline_id":"pipe"}]`)
				} else {
					fmt.Fprint(w, "[]")
				}
			default:
				fmt.Fprint(w, `{"id":"other","pipeline_id":"pipe","status":"completed","outcome":"NEEDS_HUMAN","idempotency_key":"full-demo-human-review-v1","definition_hash":"other"}`)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), dir: t.TempDir()}
		if _, err := p.humanRun(context.Background(), "demo", "pipe", expected, "history"); err != opsHTTPError(409) {
			t.Fatal(err)
		}
		hasHistory = true
		if _, err := p.humanRun(context.Background(), "demo", "pipe", expected, "history"); err == nil || starts != 0 {
			t.Fatal(err, starts)
		}
	})
	t.Run("one additional run only after resolution", func(t *testing.T) {
		const previous = "full-demo-human-review-v1"
		const current = "full-demo-human-review-open-v1"
		started := 0
		resolved := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/pipelines/demo/runs":
				if started == 0 {
					fmt.Fprint(w, `[{"pipeline_id":"pipe","run_id":"old"}]`)
				} else {
					fmt.Fprint(w, `[{"pipeline_id":"pipe","run_id":"new"},{"pipeline_id":"pipe","run_id":"old"}]`)
				}
			case "/pipeline-runs/old", "/pipeline-runs/new":
				id, key := "old", previous
				if strings.HasSuffix(r.URL.Path, "/new") {
					id, key = "new", current
				}
				fmt.Fprintf(w, `{"id":%q,"idempotency_key":%q,"pipeline_id":"pipe","definition_hash":"hash","status":"completed","outcome":"NEEDS_HUMAN"}`, id, key)
			case "/api/v1/inbox":
				state := "unread"
				if resolved {
					state = "resolved"
				}
				fmt.Fprintf(w, `{"rows":[{"id":"card","workspace_id":"ws","kind":"run_needs_human","source_id":"old","state":%q}]}`, state)
			case "/pipelines/demo/run":
				var body struct {
					Hash string `json:"expected_definition_hash"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Hash != "hash" || r.Header.Get("Idempotency-Key") != current {
					t.Error("missing open-copy pin")
				}
				started++
				fmt.Fprint(w, `{"run_id":"new"}`)
			default:
				t.Error(r.URL.Path)
				w.WriteHeader(404)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), ws: "ws", dir: t.TempDir()}
		if _, err := p.humanRun(context.Background(), "demo", "pipe", "hash", "open"); err == nil || started != 0 {
			t.Fatal(err, started)
		}
		resolved = true
		for i := 0; i < 2; i++ {
			if id, err := p.humanRun(context.Background(), "demo", "pipe", "hash", "open"); err != nil || id != "new" || started != 1 {
				t.Fatal(id, err, started)
			}
		}
	})
	t.Run("missed occurrence uses a disabled pinned schedule", func(t *testing.T) {
		enables, disables := 0, 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ws/pipelines/example/versions/1":
				fmt.Fprint(w, `{"definition_hash":"expected","version":1}`)
			case "/ws/pipeline-schedules":
				fmt.Fprint(w, `[{"id":"sched","name":"example","target_pipeline_id":"pipe","target_pipeline_version":1,"enabled":false,"timezone":"UTC","cron_expr":"* * * * *","catchup_policy":"skip","max_consecutive_failures":1,"next_run_at":"2020-01-01T00:00:00Z"}]`)
			case "/ws/pipeline-schedules/sched":
				var b struct{ Enabled bool }
				if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
					t.Error(err)
					return
				}
				if b.Enabled {
					enables++
				} else {
					disables++
				}
			case "/api/v1/inbox":
				fmt.Fprint(w, `{"rows":[{"id":"card","workspace_id":"ws","kind":"schedule_missed","source_id":"sched:2020-01-01T00:00:00Z","payload":{"schedule_id":"sched","missed_count":2,"catchup_policy":"skip"}}]}`)
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
				w.WriteHeader(404)
			}
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), root: "/ws", ws: "ws"}
		if _, err := p.missedSchedule(context.Background(), "example", "pipe", "expected", nil); err != nil {
			t.Fatal(err)
		}
		cards, err := p.cards("schedule_missed")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = p.missedSchedule(context.Background(), "example", "pipe", "expected", cards); err != nil {
			t.Fatal(err)
		}
		if enables != 1 || disables != 1 {
			t.Fatal(enables, disables)
		}
	})
	t.Run("ambiguous paid submission cannot be repeated", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				fmt.Fprint(w, "[]")
				return
			}
			calls++
			w.WriteHeader(503)
		}))
		defer srv.Close()
		p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), dir: t.TempDir()}
		for i := 0; i < 2; i++ {
			if _, err := p.humanRun(context.Background(), "demo", "pipe", strings.Repeat("a", 64), "history"); err == nil {
				t.Fatal("expected failure")
			}
		}
		if calls != 1 {
			t.Fatal(calls)
		}
	})
}

func TestSeedDatasetInboxActions(t *testing.T) {
	t.Setenv("HOME", seedStateTempDir(t))
	t.Setenv("XDG_CONFIG_HOME", seedStateTempDir(t))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/crews" {
			fmt.Fprint(w, `[{"id":"crew","slug":"engineering"}]`)
			return
		}
		w.WriteHeader(503)
	}))
	defer srv.Close()
	rows, err := seedDatasetInboxProducers(context.Background(), cli.NewClient(srv.URL, "test", covWorkspaceIDCli1), io.Discard)
	if err == nil {
		t.Fatal("missing producer failures")
	}
	for _, kind := range []string{"question", "link", "routine_update", "routine_proposal", "credential_request", "hire"} {
		for _, copy := range []string{"history", "open"} {
			key := "inbox." + kind + "." + copy
			found := false
			for _, r := range rows {
				expected := "MISSING"
				if kind == "hire" {
					expected = "FAILED"
				}
				if r.Step == key && r.Status == expected && r.Detail != "" {
					found = true
				}
			}
			if !found {
				t.Errorf("missing failure for %s: %v", key, err)
			}
		}
	}
}

func TestSeedDatasetHireRequiresGuided(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/api/v1/inbox":
				fmt.Fprint(w, `{"rows":[]}`)
				return
			case "/api/v1/crews/crew":
				fmt.Fprint(w, `{"id":"crew","slug":"engineering"}`)
				return
			case "/api/v1/crews/crew/policy":
				fmt.Fprint(w, `{"crew_id":"crew","autonomy_level":"trusted"}`)
				return
			}
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(500)
	}))
	defer srv.Close()
	p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), crew: "crew", dir: t.TempDir()}
	for _, copy := range []string{"open", "history"} {
		r, err := p.hireExample(copy, storyFor("hire", copy))
		if err != nil || r.Status != "PREREQ" {
			t.Fatal(r, err)
		}
	}
}

func TestSeedDatasetAgentWithoutReceiptFails(t *testing.T) {
	t.Setenv("HOME", seedStateTempDir(t))
	t.Setenv("XDG_CONFIG_HOME", seedStateTempDir(t))
	var definition any
	hash := strings.Repeat("b", 64)
	ws := covWorkspaceIDCli1
	root := "/api/v1/workspaces/" + ws
	slug := storyFor("skill_proposal", "open").Slug()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/crews":
			fmt.Fprint(w, `[{"id":"demo","slug":"engineering"}]`)
		case "/api/v1/crews/demo/policy":
			fmt.Fprint(w, `{"crew_id":"demo","autonomy_level":"guided"}`)
		case "/api/v1/inbox":
			fmt.Fprint(w, `{"rows":[]}`)
		case root + "/pipelines/" + slug:
			if definition == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "pipe", "description": producerMarker, "author_crew_id": "demo", "status": "active", "definition": definition, "definition_hash": hash})
		case root + "/pipelines/save":
			var b struct {
				Definition any
				Slug       string
			}
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
			}
			if b.Slug != slug {
				w.WriteHeader(503)
				return
			}
			definition = b.Definition
			fmt.Fprint(w, "{}")
		case root + "/pipelines/" + slug + "/runs":
			fmt.Fprint(w, `[{"pipeline_id":"pipe","run_id":"already-ran"}]`)
		case root + "/pipeline-runs/already-ran":
			json.NewEncoder(w).Encode(map[string]any{"id": "already-ran", "pipeline_id": "pipe", "idempotency_key": "full-inbox-v1-" + slug, "definition_hash": hash, "status": "completed", "output": "looks good"})
		default:
			w.WriteHeader(503)
		}
	}))
	defer srv.Close()
	rows, err := seedDatasetInboxProducers(context.Background(), cli.NewClient(srv.URL, "test", ws), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "completed agent run has no matching inbox card") {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Step == "inbox.skill_proposal.open" && row.Status == "MISSING" {
			return
		}
	}
	t.Fatal("missing skill proposal reported as success")
}

func TestSeedDatasetIssueReviewReplacedRun(t *testing.T) {
	started := false
	var definition any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws/pipelines/demo":
			if definition == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "routine", "definition": definition, "author_crew_id": "crew", "status": "active", "description": producerMarker, "definition_hash": strings.Repeat("b", 64)})
		case "/ws/pipelines/save":
			var b struct{ Definition any }
			json.NewDecoder(r.Body).Decode(&b)
			definition = b.Definition
			fmt.Fprint(w, "{}")
		case "/api/v1/issues", "/api/v1/crews/crew/issues/ENG-1":
			issue := map[string]any{"title": "demo", "description": "Context: Reason. Acceptance criterion: the linked routine run completed successfully. Check only that run. If it completed, the criterion is met; the shop owner signs off in the inbox, so do not ask for a human decision.", "crew_id": "crew", "routine_id": "routine", "id": "issue", "identifier": "ENG-1", "status": "BACKLOG", "client_review_required": true}
			if started {
				issue["status"] = "REVIEW"
				issue["execution"] = map[string]string{"id": "execution", "routine_run_id": "B"}
			}
			if r.URL.Path == "/api/v1/issues" {
				json.NewEncoder(w).Encode([]any{issue})
			} else {
				json.NewEncoder(w).Encode(issue)
			}
		case "/ws/pipelines/demo/runs":
			fmt.Fprint(w, "[]")
		case "/api/v1/crews/crew/issues/ENG-1/start":
			var body struct {
				Inputs  map[string]any `json:"routine_inputs"`
				Routine string         `json:"expected_routine_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Inputs == nil || body.Routine != "routine" {
				t.Error("invalid bound start")
				w.WriteHeader(400)
				return
			}
			started = true
			fmt.Fprint(w, `{"run_id":"A"}`)
		default:
			t.Error("unexpected request after receipt changed", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	t.Setenv("SEED_DEV_ISSUE_REVIEW_SERVER", srv.URL)
	p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), ws: "ws", crew: "crew", root: "/ws", dir: t.TempDir()}
	_, err := p.issueReview(context.Background(), "open", inboxStory{Name: "demo", Reason: "Reason."})
	if !started || err == nil || !strings.Contains(err.Error(), "replaced") {
		t.Fatal(started, err)
	}
}

func TestSeedDatasetGatePreservesOperatorTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v1/chats/ours/messages" {
			t.Error("unexpected access", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		fmt.Fprint(w, `{"messages":[{"id":"operator","role":"user","content":"Please investigate my invoice"}]}`)
	}))
	defer srv.Close()
	p := inboxProducer{c: cli.NewClient(srv.URL, "test", "")}
	var card toolGateCard
	card.Decision.Status = "pending"
	card.Anchor.Trigger = "operator"
	if changed, err := p.verifyAndDecideGate("ours", "agent", "crew", "history", card); changed || err == nil {
		t.Fatal(changed, err)
	}
}

func TestSeedDatasetRejectedCredentialMustBeRetired(t *testing.T) {
	for _, status := range []string{"PENDING_APPROVAL", "ACTIVE", "REJECTED", "deleted"} {
		t.Run(status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/credentials/credential":
					if status == "deleted" {
						w.WriteHeader(404)
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"id": "credential", "type": "SECRET", "provider": "NONE", "status": status, "name": "demo-proposal"})
				case "/api/v1/crews/crew/escalations":
					fmt.Fprint(w, `[{"id":"esc","action":"reject","credential_id":"credential","type":"CREDENTIAL","reason":"demo-proposal"}]`)
				default:
					t.Error(r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), crew: "crew"}
			err := p.checkCredentialProposal(actionItem{State: "resolved", Source: "esc", Payload: map[string]any{"credential_id": "credential"}}, inboxStory{Name: "demo-proposal", Reason: "demo-proposal"})
			if (err == nil) != (status == "REJECTED" || status == "deleted") {
				t.Fatal(status, err)
			}
		})
	}
}

func TestSeedDatasetGateStopsDependentSubmission(t *testing.T) {
	gateCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/crews" && r.Method == "POST" {
			gateCalls++
		}
		w.WriteHeader(503)
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := inboxProducer{c: cli.NewClient(srv.URL, "test", ""), crew: "crew", dir: dir}
	rows, err := p.moreActions(context.Background(), io.Discard)
	if err == nil || gateCalls != 1 {
		t.Fatal(err, gateCalls)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	var blocked, following bool
	for _, r := range rows {
		if r.Step == "inbox.gate.tool_call.open" && r.Status == "MISSING" && strings.Contains(r.Detail, "historical gate") {
			blocked = true
		}
		if r.Step == "inbox.credential_approval.open" {
			following = true
		}
	}
	if !blocked || !following {
		t.Fatal("gate dependency or following independent producer missing")
	}
}

func TestSeedDatasetHirePreflight(t *testing.T) {
	for _, tc := range []struct {
		name           string
		template, post int
		status, detail string
	}{
		{"missing", 404, 0, "PREREQ", "crew template api-integrations not installed"},
		{"template read failure", 503, 0, "FAILED", "HTTP 503"},
		{"confirmed rejection", 200, 404, "FAILED", "rejected"},
		{"unknown outcome", 200, 500, "FAILED", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/inbox":
					fmt.Fprint(w, `{"rows":[]}`)
				case "/api/v1/crews/crew":
					fmt.Fprintf(w, `{"id":"crew","slug":"engineering","workspace_id":%q}`, covWorkspaceIDCli1)
				case "/api/v1/crews/crew/policy":
					fmt.Fprint(w, `{"crew_id":"crew","autonomy_level":"guided"}`)
				case "/api/v1/crew-templates/api-integrations":
					w.WriteHeader(tc.template)
					fmt.Fprint(w, `{"id":"t","slug":"api-integrations"}`)
				case "/api/v1/agents":
					fmt.Fprint(w, `[{"slug":"alex","id":"lead"}]`)
				case "/api/v1/agents/hire":
					posts++
					w.WriteHeader(tc.post)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			p := inboxProducer{c: cli.NewClient(srv.URL, "token", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, crew: "crew", dir: t.TempDir()}
			for i := 0; i < 2; i++ {
				row, err := p.hireExample("open", storyFor("hire", "open"))
				if row.Status != tc.status || (err != nil) != (tc.status == "FAILED") {
					t.Fatal(row, err)
				}
				detail := row.Detail
				if err != nil {
					detail = err.Error()
				}
				if (i == 1 || tc.post == 0) && !strings.Contains(detail, tc.detail) {
					t.Fatal(detail)
				}
			}
			files, err := os.ReadDir(p.dir)
			if err != nil || (tc.post == 0 && (posts != 0 || len(files) != 0)) || (tc.post != 0 && (posts != 1 || len(files) != 1)) {
				t.Fatal(posts, files, err)
			}
		})
	}
}

func TestSeedDatasetIssueReviewOptIn(t *testing.T) {
	for _, value := range []string{"", "https://other.invalid"} {
		t.Setenv("SEED_DEV_ISSUE_REVIEW_SERVER", value)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/api/v1/issues" {
				t.Error(r.Method, r.URL.Path)
			}
			fmt.Fprint(w, "[]")
		}))
		p := inboxProducer{c: cli.NewClient(srv.URL, "token", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, crew: "crew", dir: t.TempDir()}
		row, err := p.issueReview(context.Background(), "open", inboxStory{Name: "demo", Reason: "Reason."})
		srv.Close()
		if err != nil || row.Status != "SKIP" || !strings.Contains(row.Detail, "SEED_DEV_ISSUE_REVIEW_SERVER") {
			t.Fatal(row, err)
		}
	}
}

func TestSeedDatasetExistingHireBeforeTemplate(t *testing.T) {
	for _, tc := range []struct{ copy, state, status string }{
		{"open", "unread", "PENDING_REVIEW"},
		{"history", "resolved", "IDLE"},
	} {
		t.Run(tc.copy, func(t *testing.T) {
			reason := storyFor("hire", tc.copy).Reason
			card := actionItem{ID: "card", Kind: "waitpoint", State: tc.state, Source: "agent", Workspace: covWorkspaceIDCli1, Body: "\n\n**Reason:** " + reason, Payload: map[string]any{"agent_id": "agent", "crew_id": "crew", "kind": "hire"}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error(r.Method)
				}
				switch r.URL.Path {
				case "/api/v1/inbox":
					json.NewEncoder(w).Encode(map[string]any{"rows": []actionItem{card}})
				case "/api/v1/inbox/card":
					json.NewEncoder(w).Encode(card)
				case "/api/v1/agents/agent":
					json.NewEncoder(w).Encode(map[string]any{"id": "agent", "crew_id": "crew", "ephemeral": true, "status": tc.status, "hire_reason": "[2026-05-21T11:00:00Z] hire: " + reason})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()
			p := inboxProducer{c: cli.NewClient(srv.URL, "token", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, crew: "crew", dir: t.TempDir()}
			row, err := p.hireExample(tc.copy, storyFor("hire", tc.copy))
			if err != nil || row.Status != "EXISTING" || row.ID != "card" {
				t.Fatal(row, err)
			}
		})
	}
}

func TestSeedDatasetIssueReviewMissingRoutineWithoutOptIn(t *testing.T) {
	t.Setenv("SEED_DEV_ISSUE_REVIEW_SERVER", "")
	lookups := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/issues":
			fmt.Fprint(w, `[{"id":"issue","title":"demo","crew_id":"crew"}]`)
		case r.Method == "GET" && r.URL.Path == "/ws/pipelines/demo":
			lookups++
			w.WriteHeader(404)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	p := inboxProducer{c: cli.NewClient(srv.URL, "token", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, crew: "crew", root: "/ws", dir: t.TempDir()}
	_, err := p.issueReview(context.Background(), "open", inboxStory{Name: "demo", Reason: "Reason."})
	if err != opsHTTPError(404) || lookups != 1 {
		t.Fatal(err, lookups)
	}
}

func TestSeedDatasetRejectsUnverifiedHireReason(t *testing.T) {
	reason := storyFor("hire", "open").Reason
	const stamp = "[2026-05-21T11:00:00Z]"
	for _, audit := range []string{
		reason, "[not-a-date] hire: " + reason, stamp + " rehire: " + reason,
		stamp + " hire: " + reason + " suffix", stamp + " hire: " + reason + "\n" + stamp + " rehire: operator changed the assignment",
		stamp + " hire: another agent\n" + stamp + " hire: " + reason,
	} {
		if matchesInitialHireReason(audit, reason) {
			t.Errorf("accepted unexpected audit line %q", audit)
		}
	}
}
