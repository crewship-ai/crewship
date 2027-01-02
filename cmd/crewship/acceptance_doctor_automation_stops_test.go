//go:build !clionly

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

func TestAcceptanceDoctorAutomationStops(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.db")
	markedDBAt(t, path, "audit-install")
	db, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	routine := func(slug, body string) {
		exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES(?,'ws',?,?,?,?)`, "p-"+slug, slug, slug, `{"dsl_version":"1.0","name":"`+slug+`",`+body+`}`, "h-"+slug)
	}
	rule := func(id, event, kind, action string, enabled int) {
		exec(`INSERT INTO automations(id,workspace_id,name,enabled,event_type,action_kind,action_config_json,created_at,updated_at) VALUES(?,'ws',?,?,?,?,?,'2026-12-26T00:00:00Z','2026-12-26T00:00:00Z')`, id, "Rule "+id, enabled, event, kind, action)
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','W','ws')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('c','ws','C','c')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug,schedule_enabled,schedule_cron,schedule_prompt) VALUES('planned','ws','c','Planned','planned',1,'0 9 * * *','SECRET_PLAN')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('asked','ws','c','Asked','asked')`)
	routine("tells", `"inputs":[{"name":"note","type":"string"}],"steps":[{"id":"tell","type":"agent_run","agent_slug":"planned","prompt":"SECRET_PROMPT {{ inputs.note }}"}]`)
	routine("calls", `"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"tells","inputs":{"note":"SECRET_NOTE"}}]`)
	routine("fixed", `"steps":[{"id":"tell","type":"agent_run","agent_slug":"planned","prompt":"SECRET_FIXED"}]`)
	routine("keeps", `"steps":[{"id":"tell","type":"agent_run","agent_slug":"planned","prompt":"SECRET_FIXED","state_write":{"last":"{{ steps.tell.output }}"}}]`)
	const said, status = "chat.agent_response", "mission.status_change"
	rule("tells", said, "routine", `{"routine_slug":"tells","inputs":{"note":"SECRET_INPUT"}}`, 1)
	rule("calls", said, "routine", `{"routine_slug":"calls"}`, 1)
	rule("keeps", said, "routine", `{"routine_slug":"keeps"}`, 1)
	rule("gone", said, "routine", `{"routine_slug":"gone"}`, 1)
	rule("opens", said, "issue", `{"issue":{"title":"SECRET_TITLE"}}`, 1)
	rule("fixed", said, "routine", `{"routine_slug":"fixed"}`, 1)
	rule("open", status, "routine", `{"routine_slug":"tells"}`, 1)
	rule("off", said, "routine", `{"routine_slug":"tells"}`, 0)
	for i, agent := range []string{"planned", "planned", "asked"} {
		exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,invoking_agent_id) VALUES(?,'ws','p-tells','tells','completed','2026-12-26T00:00:00Z',?)`, string(rune('a'+i)), agent)
	}
	exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	db.Close()

	cfg := filepath.Join(dir, "cli.yaml")
	if err := os.WriteFile(cfg, []byte("format: json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	list := func(args ...string) (report pipeline.StopAudit) {
		t.Helper()
		out, err := runLocalDBCLI(t, cfg, filepath.Join(dir, "unused"), []string{"DATABASE_URL=file:" + path}, append([]string{"doctor", "automation-stops", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if strings.Contains(out, "SECRET_") {
			t.Errorf("the list repeats what a rule or a routine says: %s", out)
		}
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return report
	}
	report, got := list(), map[string]string{}
	for _, r := range report.Automations {
		for _, f := range r.Findings {
			got[r.ID] += f.Effect + " " + f.Routine + "/" + f.Step + ";"
		}
	}
	want := map[string]string{"tells": "stops tells/tell;", "calls": "stops tells/tell;", "keeps": "stops keeps/tell;not_saved keeps/tell;", "gone": "unknown gone/;", "opens": "without_text /;"}
	if len(got) != len(want) || report.AutomationsTotal != len(want) || !report.ReadOnly || report.Truncated {
		t.Errorf("listed %v, want %v", got, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %q, want %q", id, got[id], w)
		}
	}
	if a := report.UnattendedAgents; len(a) != 1 || a[0].ID != "planned" || strings.Join(a[0].StartedBy, ",") != "schedule" || a[0].Routine != "tells" || len(a[0].Findings) != 1 {
		t.Errorf("agents: %+v", a)
	}
	if short := list("--limit", "1"); len(short.Automations) != 1 || short.AutomationsTotal != len(want) || !short.Truncated {
		t.Errorf("one: %+v", short)
	}
	if after, err := os.ReadFile(path); err != nil || string(before) != string(after) {
		t.Errorf("the database changed: %v", err)
	}
}
