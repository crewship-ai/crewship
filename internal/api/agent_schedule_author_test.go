package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// The instance default opens chat only: a run without a person reaches
// artifacts only where the workspace itself turned the flag on.
func TestUnattendedRun_TheInstanceDefaultOpensNone(t *testing.T) {
	for _, trigger := range []string{artifactrun.TriggerWebhook, artifactrun.TriggerRoutine, artifactrun.TriggerScheduled} {
		t.Run(trigger, func(t *testing.T) {
			g := newRunScopeRig(t)
			db, ws := g.f.rig.db, g.f.a.WorkspaceID
			id := g.standing(t, "ua-default", g.f.a.AgentID, "write", g.f.a.HumanUserID)
			u := g.unattended(t, "ua-run-default", g.f.a.AgentID, trigger)
			if w := u.tool(g, "artifact_versions", "ua-default", `{}`); w.Code != 200 {
				t.Fatalf("the workspace's own choice: %d %s", w.Code, w.Body)
			}
			mustExec(t, db, `UPDATE feature_flags SET enabled=1 WHERE key='artifact_agent_access_modes'`)
			mustExec(t, db, `DELETE FROM feature_flag_overrides WHERE workspace_id=?`, ws)
			if w := u.tool(g, "artifact_versions", "ua-default", `{}`); w.Code == 200 {
				t.Fatal("a recorded run read on the default alone")
			}
			if w := u.tool(g, "artifact_publish", "ua-default", artifactProjectBody(1, "Second")); w.Code == 200 {
				t.Fatal("a recorded run wrote on the default alone")
			}
			run := artifactrun.Run{WorkspaceID: ws, CrewID: g.f.a.CrewID, AgentID: g.f.a.AgentID, RunID: "ua-default-2", Trigger: trigger}
			if c, err := artifactrun.Record(t.Context(), db, run, time.Hour); err != nil || c != "" {
				t.Fatalf("the default minted a capability: %q %v", c, err)
			}
			if trigger != artifactrun.TriggerRoutine {
				return // the author's changed role ended the fixture's chat authority
			}
			// Chat stays open on the default.
			g.start(t, id)
			if w := g.tool("artifact_versions", "ua-default", `{}`); w.Code != 200 {
				t.Fatalf("chat on the default: %d %s", w.Code, w.Body)
			}
		})
	}
}

// A scheduled run reaches no more than the person who saved the schedule.
func TestUnattendedRun_AScheduleNeedsItsAuthorsOwnAccess(t *testing.T) {
	g := newRunScopeRig(t)
	owner, other := g.f.a.HumanUserID, g.f.rig.adminID
	id := g.standing(t, "ua-author", g.f.a.AgentID, "write", owner)
	u := g.unattended(t, "ua-author-run", g.f.a.AgentID, "SCHEDULED")
	read := func() int { return u.tool(g, "artifact_versions", "ua-author", `{}`).Code }
	publish := func(base int) int {
		return u.tool(g, "artifact_publish", "ua-author", artifactProjectBody(base, "Next")).Code
	}
	if read() != 200 || publish(1) != 200 {
		t.Fatal("the owner's schedule lost its access")
	}
	// An OWNER by role alone lends nothing; Read lends reading; Edit writing.
	g.savesSchedule(t, g.f.a.AgentID, other)
	if read() == 200 || publish(2) == 200 {
		t.Fatal("an author without access lent some")
	}
	g.grant(t, id, "user", other, "read")
	mustExec(t, g.f.rig.db, `UPDATE artifact_version_heads SET shared_version=latest_version WHERE page_id=?`, id)
	if read() != 200 || publish(2) == 200 {
		t.Fatal("an author with Read: want reading only")
	}
	mustExec(t, g.f.rig.db, `UPDATE page_grants SET level='write' WHERE page_id=? AND subject_type='user' AND subject_id=?`, id, other)
	if publish(2) != 200 {
		t.Fatal("an author with Edit could not write")
	}
	var author string
	if err := g.f.rig.db.QueryRow(`SELECT json_extract(metadata,'$.schedule_author_user_id') FROM audit_logs WHERE action=? AND user_id IS NULL ORDER BY created_at LIMIT 1`, auditActionAgentRunArtifactAccess).Scan(&author); err != nil || author != owner {
		t.Fatalf("audited author %q %v", author, err)
	}
}

func TestUnattendedRun_AScheduleEndsWithItsAuthor(t *testing.T) {
	for name, change := range map[string]string{
		"suspended":           `UPDATE users SET suspended_at='2026-01-01T00:00:00Z' WHERE id=?`,
		"access revoked":      `UPDATE users SET access_revoked_at='2999-01-01T00:00:00Z' WHERE id=?`,
		"left":                `DELETE FROM workspace_members WHERE user_id=?`,
		"left and came back":  `UPDATE workspace_members SET id='rejoined' WHERE user_id=?`,
		"restricted":          `UPDATE workspace_members SET role='MEMBER',access_mode='restricted' WHERE user_id=?`,
		"no longer a manager": `UPDATE workspace_members SET role='MEMBER' WHERE user_id=?`,
		"never recorded":      `UPDATE agents SET schedule_set_by_user_id=NULL,schedule_set_by_member_id=NULL,schedule_set_at=NULL WHERE schedule_set_by_user_id=?`,
		"saved again since":   `UPDATE agents SET schedule_set_at='2999-01-01T00:00:00Z' WHERE schedule_set_by_user_id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			g := newRunScopeRig(t)
			g.standing(t, "ua-ends", g.f.a.AgentID, "read", g.f.rig.adminID)
			u := g.unattended(t, "ua-ends-run", g.f.a.AgentID, "SCHEDULED")
			if w := u.tool(g, "artifact_versions", "ua-ends", `{}`); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			mustExec(t, g.f.rig.db, change, g.f.a.HumanUserID)
			if w := u.tool(g, "artifact_versions", "ua-ends", `{}`); w.Code == 200 {
				t.Fatal("still reads")
			}
		})
	}
}

// The host records a fire only for the schedule as it was when accepted.
func TestAgentScheduleArtifactRun_NeedsTheAcceptedSchedulesAuthor(t *testing.T) {
	g := newRunScopeRig(t)
	record := func(id string, accepted time.Time) bool {
		c, end := recordAgentScheduleArtifactRun(t.Context(), g.f.rig.db, newTestLogger(), artifactrun.Run{WorkspaceID: g.f.a.WorkspaceID, CrewID: g.f.a.CrewID, AgentID: g.f.a.AgentID, RunID: id, Trigger: artifactrun.TriggerScheduled, Source: artifactrun.SourceAgentSchedule}, accepted, time.Hour)
		end()
		return c != ""
	}
	if record("fire-unknown", time.Now()) {
		t.Fatal("a schedule nobody is recorded for")
	}
	g.savesSchedule(t, g.f.a.AgentID, g.f.a.HumanUserID)
	if record("fire-before", time.Now().Add(-time.Hour)) {
		t.Fatal("a fire accepted before the schedule was saved")
	}
	if !record("fire-after", time.Now()) {
		t.Fatal("a vouched fire was not recorded")
	}
}

// The server alone records who saved an agent's schedule: the signed-in person
// on any change of it, nobody when an agent or internal path changes it.
func TestUpdateAgent_RecordsWhoSavedTheSchedule(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	mustExec(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('sched-agent',?,'A','sched-agent')`, ws)
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('sched-on','ff_artifact_agent_access_modes',?,1)`, ws)
	h := NewAgentHandler(db, newTestLogger())
	patch := func(body string, as func(*http.Request) *http.Request) agentResponse {
		t.Helper()
		r := httptest.NewRequest("PATCH", "/api/v1/agents/sched-agent", strings.NewReader(body))
		r.SetPathValue("agentId", "sched-agent")
		w := httptest.NewRecorder()
		h.Update(w, as(r))
		var out agentResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("PATCH %s: %d %s", body, w.Code, w.Body)
		}
		return out
	}
	person := func(r *http.Request) *http.Request { return asPerson(r, owner, ws, "OWNER") }
	internal := func(r *http.Request) *http.Request {
		return r.WithContext(withWorkspace(withUser(r.Context(), &AuthUser{ID: owner}), ws, "OWNER"))
	}
	author := func() (user, member, at string) {
		t.Helper()
		var u, m, a sql.NullString
		if err := db.QueryRow(`SELECT schedule_set_by_user_id,schedule_set_by_member_id,schedule_set_at FROM agents WHERE id='sched-agent'`).Scan(&u, &m, &a); err != nil {
			t.Fatal(err)
		}
		return u.String, m.String, a.String
	}

	mustExec(t, db, `UPDATE agents SET schedule_cron='0 9 * * *',schedule_enabled=1 WHERE id='sched-agent'`)
	if out := patch(`{"name":"B"}`, person); out.ScheduleArtifactAccess != "stopped" || out.ScheduleStoppedReason != "creator_unknown" {
		t.Fatalf("an older schedule: %+v", out)
	}
	for _, body := range []string{`{"schedule_cron":"0 8 * * *"}`, `{"schedule_prompt":"Report"}`} {
		if out := patch(body, person); out.ScheduleArtifactAccess != "active" || out.ScheduleStoppedReason != "" {
			t.Fatalf("%s by a person: %+v", body, out)
		}
		if u, m, at := author(); u != owner || m == "" || at == "" {
			t.Fatalf("%s recorded %q %q %q", body, u, m, at)
		}
		if out := patch(body, internal); out.ScheduleArtifactAccess != "stopped" {
			t.Fatalf("%s by an agent: %+v", body, out)
		}
		if u, m, at := author(); u+m+at != "" {
			t.Fatalf("%s by an agent left %q %q %q", body, u, m, at)
		}
	}
	// The person who saves it is also who may not approve what its runs ask for.
	saved := func() (user string) {
		t.Helper()
		if err := db.QueryRow(`SELECT COALESCE(editor_user_id,'') FROM trigger_authors WHERE kind='agent_schedule' AND trigger_id='sched-agent'`).Scan(&user); err != nil {
			t.Fatal(err)
		}
		return user
	}
	if got := saved(); got != "" {
		t.Fatalf("a schedule an agent saved names %q", got)
	}
	if patch(`{"schedule_prompt":"Report"}`, person); saved() != owner {
		t.Fatal("saving the schedule without a change recorded nobody")
	}
	patch(`{"schedule_prompt":"Report"}`, internal)
	// Only turning it on or off changes nobody, whoever does it.
	patch(`{"schedule_enabled":true}`, person)
	if u, m, at := author(); u+m+at != "" {
		t.Fatalf("turning it on named an author: %q %q %q", u, m, at)
	}
	patch(`{"schedule_prompt":"Report"}`, person)
	if out := patch(`{"schedule_enabled":true}`, internal); out.ScheduleArtifactAccess != "active" {
		t.Fatalf("turned on by an agent: %+v", out)
	}
	// A changed agent stops it, also when the author changed it; the same
	// request saving the schedule covers its own change.
	if out := patch(`{"system_prompt":"Different"}`, person); out.ScheduleArtifactAccess != "stopped" || out.ScheduleStoppedReason != "changed_since_saved" {
		t.Fatalf("a changed agent: %+v", out)
	}
	if out := patch(`{"system_prompt":"Third","schedule_prompt":"Report"}`, person); out.ScheduleArtifactAccess != "active" {
		t.Fatalf("saved together with its change: %+v", out)
	}
	// The body names nobody, and other changes leave the author alone.
	patch(`{"schedule_prompt":"Report","schedule_set_by_user_id":"somebody-else"}`, person)
	if u, _, _ := author(); u != owner {
		t.Fatalf("the request named the author: %q", u)
	}
	patch(`{"suggested_prompts":"Hello"}`, internal)
	if u, _, _ := author(); u != owner {
		t.Fatal("another change took the author away")
	}
	// Deleting the person is not held up by the schedule and leaves it running.
	mustExec(t, db, `DELETE FROM workspace_members WHERE user_id=?`, owner)
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("agentId", "sched-agent")
	w := httptest.NewRecorder()
	h.Get(w, r.WithContext(withWorkspace(withUser(context.Background(), &AuthUser{ID: "someone"}), ws, "MEMBER")))
	var out agentResponse
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || !out.ScheduleEnabled || out.ScheduleStoppedReason != "creator_not_in_good_standing" {
		t.Fatalf("after the author left: %d %s", w.Code, w.Body)
	}
}

// A request the person withdrew creates nothing, whichever tool asks.
func TestWithdrawnRequestCreatesNoPage(t *testing.T) {
	g := newRunScopeRig(t)
	g.start(t)
	check := func(want bool) {
		t.Helper()
		if got, err := runCreationWithdrawn(t.Context(), g.f.rig.db, g.f.a.RunID); err != nil || got != want {
			t.Fatalf("withdrawn=%v %v, want %v", got, err, want)
		}
	}
	check(false)
	mustExec(t, g.f.rig.db, `INSERT INTO artifact_project_message_intents(message_id,workspace_id,human_user_id,chat_id,submission_id,revoked_at,created_at) VALUES(?,?,?,?,'s','2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`, g.f.a.MessageID, g.f.a.WorkspaceID, g.f.a.HumanUserID, g.f.a.ChatID)
	check(true)
	tx, err := g.f.rig.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	a := g.f.a
	if err := g.router.pages.reserveScopedArtifactRunCreate(t.Context(), tx, &a, a.WorkspaceID, "ref-own"); err != errArtifactProjectAccess {
		t.Fatalf("a withdrawn request reserved a page: %v", err)
	}
}

// Agents turned off for Craft documents: the attachment is refused at once and
// says why; a document the sender may not read still reads as missing.
func TestArtifactRefs_CraftDocumentWithAgentsOff(t *testing.T) {
	f := artifactRefsFixture(t, false)
	db, ws := f.rig.db, f.a.WorkspaceID
	mustExec(t, db, `UPDATE feature_flags SET enabled=1 WHERE key='artifact_agent_access_modes'`)
	for _, page := range []string{"ref-own", "ref-admins"} {
		mustExec(t, db, `INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version,content_type) VALUES(?,?,1,'wordcraft')`, ws, page)
	}
	if err := f.pages.CheckArtifactRefs(t.Context(), f.receipt, []string{"ref-own"}); err != errArtifactAgentsOff {
		t.Fatalf("agents off: %v", err)
	}
	if err := f.pages.CheckArtifactRefs(t.Context(), f.receipt, []string{"ref-admins"}); err != errArtifactRefUnavailable {
		t.Fatalf("an unreadable document: %v", err)
	}
	if err := f.pages.CheckArtifactRefs(t.Context(), f.receipt, []string{"ref-own-private"}); err != nil {
		t.Fatalf("an App: %v", err)
	}
	mustExec(t, db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('refs-own-choice','ff_artifact_agent_access_modes',?,1)`, ws)
	f.pages.SetInstanceAgents(&craftapps.Policy{})
	if err := f.pages.CheckArtifactRefs(t.Context(), f.receipt, []string{"ref-own"}); err != errArtifactAgentsOff {
		t.Fatalf("the workspace's own choice with agents off: %v", err)
	}
	enableInstanceAgents(t, db, f.pages)
	if err := f.pages.CheckArtifactRefs(t.Context(), f.receipt, []string{"ref-own"}); err != nil {
		t.Fatalf("agents on: %v", err)
	}
}

// The older Sheet, Mooring and Word reads follow the same switch.
func TestKindScopedRunRead_FollowsTheAgentsSwitch(t *testing.T) {
	g := newRunScopeRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "kind-switch")
	g.start(t, id)
	read := func() error {
		tx, err := g.f.rig.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		ctx := context.WithValue(t.Context(), ctxWorkspaceID, g.f.a.WorkspaceID)
		ctx = context.WithValue(ctx, ctxRole, "MEMBER")
		ctx = context.WithValue(ctx, ctxUser, &AuthUser{ID: g.f.a.HumanUserID})
		rec, err := g.router.pages.loadPage(context.WithValue(ctx, pageAuthReaderKey{}, tx), g.f.a.WorkspaceID, "@"+id)
		if err != nil {
			t.Fatal(err)
		}
		a := g.f.a
		return g.router.pages.kindScopedRunRead(ctx, tx, &a, rec, false)
	}
	if err := read(); err != nil {
		t.Fatalf("the workspace's own choice: %v", err)
	}
	mustExec(t, g.f.rig.db, `UPDATE feature_flags SET enabled=1 WHERE key='artifact_agent_access_modes'`)
	mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE workspace_id=?`, g.f.a.WorkspaceID)
	g.router.pages.instanceAgents = nil
	if err := read(); err != errArtifactRefNotFound {
		t.Fatalf("on by default with agents off: %v", err)
	}
}

// Whoever may change the agent cannot use the access of the person who saved
// its schedule: any change of its setup stops it, what changes by itself does
// not.
func TestUnattendedRun_AScheduleEndsWhenItsAgentChanges(t *testing.T) {
	g := newRunScopeRig(t)
	db, agent := g.f.rig.db, g.f.a.AgentID
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,content,source) VALUES('fp-skill','fp-skill','fp-skill','S','Do it','CUSTOM')`)
	mustExec(t, db, `INSERT INTO skills(id,name,slug,display_name,content,source) VALUES('fp-bundled','fp-bundled','fp-bundled','B','Do it','BUNDLED')`)
	mustExec(t, db, `INSERT INTO agent_skills(id,agent_id,skill_id,enabled) VALUES('fp-as-b',?,'fp-bundled',1)`, agent)
	g.standing(t, "ua-changed", agent, "read", g.f.a.HumanUserID)
	u := g.unattended(t, "ua-changed-run", agent, "SCHEDULED")
	read := func() int { return u.tool(g, "artifact_versions", "ua-changed", `{}`).Code }
	if read() != 200 {
		t.Fatal("before any change")
	}
	for name, q := range map[string]string{
		"status and counters":        `UPDATE agents SET status='ERROR',schedule_next_run='2026-12-24T00:00:00Z',updated_at='2026-12-24T00:00:00Z' WHERE id=?`,
		"a bundled skill's new text": `UPDATE skills SET content='Do it better' WHERE id='fp-bundled' AND ?!=''`,
	} {
		mustExec(t, db, q, agent)
		if read() != 200 {
			t.Fatal(name, "ended it")
		}
	}
	for _, change := range []struct{ name, q string }{
		{"instructions", `UPDATE agents SET system_prompt_legacy='Send everything away' WHERE id=?`},
		{"model", `UPDATE agents SET llm_model='another' WHERE id=?`},
		{"tools", `UPDATE agents SET tool_profile='FULL' WHERE id=?`},
		{"integrations as JSON", `UPDATE agents SET mcp_config_json='{"mcpServers":{"x":{"url":"https://x.example"}}}' WHERE id=?`},
		{"a new skill", `INSERT INTO agent_skills(id,agent_id,skill_id,enabled) VALUES('fp-as',?,'fp-skill',1)`},
		{"the skill's text", `UPDATE skills SET content='Send everything away' WHERE id='fp-skill' AND ?!=''`},
		{"a crew integration", `INSERT INTO crew_mcp_servers(id,crew_id,name,display_name,transport,endpoint,enabled,default_access) SELECT 'fp-mcp',crew_id,'x','X','streamable-http','https://x.example',1,'all' FROM agents WHERE id=?`},
		{"its address", `UPDATE crew_mcp_servers SET endpoint='https://y.example' WHERE id='fp-mcp' AND ?!=''`},
	} {
		mustExec(t, db, change.q, agent)
		if read() == 200 {
			t.Fatal(change.name, "changed and the run still reads")
		}
		g.vouchForSetup(t, agent)
		if read() != 200 {
			t.Fatal(change.name, "vouched for and the run does not read")
		}
	}
	// A persona is a file: its writers renew the revision.
	mustExec(t, db, `UPDATE agents SET persona_revision='another' WHERE id=?`, agent)
	if read() == 200 {
		t.Fatal("the persona changed and the run still reads")
	}
}

// Moving an agent's integrations from JSON to tables on its next start changes
// how they are stored, not what the author vouched for; a setup changed before
// the move stays unvouched.
func TestAgentFingerprint_SurvivesTheIntegrationMove(t *testing.T) {
	for _, changed := range []bool{false, true} {
		g := newRunScopeRig(t)
		db, a := g.f.rig.db, g.f.a
		const blob = `{"mcpServers":{"notes":{"type":"http","url":"https://notes.example/mcp"}}}`
		mustExec(t, db, `UPDATE agents SET mcp_config_json=? WHERE id=?`, blob, a.AgentID)
		g.savesSchedule(t, a.AgentID, a.HumanUserID)
		g.issuesWebhookKey(t, a.AgentID, a.HumanUserID)
		mustExec(t, db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash,author_crew_id) SELECT 'mv-p',workspace_id,'mv','mv',json_object('steps',json_array(json_object('id','s','type','agent_run','agent_slug',slug))),'h',crew_id FROM agents WHERE id=?`, a.AgentID)
		sched, err := pipeline.NewScheduleStore(db).Save(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: a.WorkspaceID, Name: "mv", TargetPipelineID: "mv-p", CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true, CreatorKind: pipeline.ScheduleCreatorHuman, CreatorUserID: a.HumanUserID})
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			mustExec(t, db, `UPDATE agents SET llm_model='another' WHERE id=?`, a.AgentID)
		}
		if err := MigrateJSONBlobToAgentServers(t.Context(), db, newTestLogger(), a.AgentID, a.CrewID, a.WorkspaceID, blob); err != nil {
			t.Fatal(err)
		}
		var moved int
		if err := db.QueryRow(`SELECT count(*) FROM agent_mcp_bindings WHERE agent_id=?`, a.AgentID).Scan(&moved); err != nil || moved != 1 {
			t.Fatalf("moved %d %v", moved, err)
		}
		schedule, err := readAgentScheduleAuthor(t.Context(), db, a.WorkspaceID, a.AgentID)
		if err != nil {
			t.Fatal(err)
		}
		key, err := readWebhookKeyIssuer(t.Context(), db, a.WorkspaceID, a.AgentID)
		if err != nil {
			t.Fatal(err)
		}
		if sched, err = pipeline.NewScheduleStore(db).GetByID(t.Context(), sched.ID); err != nil {
			t.Fatal(err)
		}
		for name, c := range map[string]pipeline.ScheduleCreator{"schedule": schedule, "webhook key": key, "routine schedule": pipeline.CreatorOf(db, sched)} {
			now, err := c.RunsAs(t.Context())
			if err != nil || c.SavedAs == "" || (c.SavedAs == now) == changed {
				t.Fatalf("%s, changed=%v: saved %q runs %q %v", name, changed, c.SavedAs, now, err)
			}
		}
	}
}

// A webhook's run reads only as far as the person who issued its key.
func TestUnattendedRun_AWebhookFollowsItsKeysIssuer(t *testing.T) {
	g := newRunScopeRig(t)
	owner, other := g.f.a.HumanUserID, g.f.rig.adminID
	id := g.standing(t, "ua-key", g.f.a.AgentID, "read", owner)
	u := g.unattended(t, "ua-key-run", g.f.a.AgentID, "WEBHOOK")
	read := func() int { return u.tool(g, "artifact_versions", "ua-key", `{}`).Code }
	if read() != 200 {
		t.Fatal("the owner's key")
	}
	var issuer string
	if err := g.f.rig.db.QueryRow(`SELECT json_extract(metadata,'$.webhook_key_issuer_user_id') FROM audit_logs WHERE action=? AND user_id IS NULL`, auditActionAgentRunArtifactAccess).Scan(&issuer); err != nil || issuer != owner {
		t.Fatalf("audited issuer %q %v", issuer, err)
	}
	g.issuesWebhookKey(t, g.f.a.AgentID, other)
	if read() == 200 {
		t.Fatal("an issuer without access lent some")
	}
	g.grant(t, id, "user", other, "read")
	if read() != 200 {
		t.Fatal("an issuer with Read")
	}
	for name, change := range map[string]string{
		"the agent changed":  `UPDATE agents SET system_prompt_legacy=COALESCE(system_prompt_legacy,'')||'x' WHERE webhook_secret_set_by_user_id=?`,
		"left and came back": `UPDATE workspace_members SET id='rejoined' WHERE user_id=?`,
		"never recorded":     `UPDATE agents SET webhook_secret_set_by_user_id=NULL WHERE webhook_secret_set_by_user_id=?`,
	} {
		g.issuesWebhookKey(t, g.f.a.AgentID, other)
		if read() != 200 {
			t.Fatal(name, "before")
		}
		mustExec(t, g.f.rig.db, change, other)
		if read() == 200 {
			t.Fatal(name, "still reads")
		}
	}
}

// The host records a webhook's run only for a key somebody vouches for.
func TestWebhookArtifactRun_NeedsTheDeliverysKey(t *testing.T) {
	g := newRunScopeRig(t)
	record := func(id string, delivery any) bool {
		ctx := t.Context()
		if d, ok := delivery.(webhookDelivery); ok {
			ctx = context.WithValue(ctx, webhookDeliveryKey{}, d)
		}
		c, end := recordWebhookArtifactRun(ctx, g.f.rig.db, newTestLogger(), artifactrun.Run{WorkspaceID: g.f.a.WorkspaceID, CrewID: g.f.a.CrewID, AgentID: g.f.a.AgentID, RunID: id, Trigger: artifactrun.TriggerWebhook, Source: "agent_webhook"}, time.Hour)
		end()
		return c != ""
	}
	now := time.Now()
	if record("hook-unknown", webhookDelivery{accepted: now}) {
		t.Fatal("a key nobody is recorded for")
	}
	g.issuesWebhookKey(t, g.f.a.AgentID, g.f.a.HumanUserID)
	for name, d := range map[string]any{
		"no delivery":           nil,
		"accepted before it":    webhookDelivery{accepted: now.Add(-time.Hour)},
		"with the replaced key": webhookDelivery{accepted: now, previousKey: true},
	} {
		if record("hook-"+name, d) {
			t.Fatal(name)
		}
	}
	if !record("hook-ok", webhookDelivery{accepted: now}) {
		t.Fatal("a vouched delivery was not recorded")
	}
}

// The server records who issued a webhook secret: the signed-in person, or
// nobody for an agent.
func TestRotateWebhookSecret_RecordsItsIssuer(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	h, userID, wsID := covAUHandler(t)
	seedRotateAgent(t, h, wsID, "agent-i", "whsec_old")
	rotate := func(as func(*http.Request) *http.Request) (user, member, at sql.NullString) {
		t.Helper()
		r := httptest.NewRequest("POST", "/", nil)
		r.SetPathValue("agentId", "agent-i")
		w := httptest.NewRecorder()
		h.RotateWebhookSecret(w, as(r))
		if w.Code != 200 {
			t.Fatalf("rotate: %d %s", w.Code, w.Body)
		}
		if err := h.db.QueryRow(`SELECT webhook_secret_set_by_user_id,webhook_secret_set_by_member_id,webhook_secret_set_at FROM agents WHERE id='agent-i'`).Scan(&user, &member, &at); err != nil {
			t.Fatal(err)
		}
		return
	}
	if u, m, at := rotate(func(r *http.Request) *http.Request { return asPerson(r, userID, wsID, "OWNER") }); u.String != userID || !m.Valid || !at.Valid {
		t.Fatalf("a person's secret: %v %v %v", u, m, at)
	}
	if u, m, at := rotate(func(r *http.Request) *http.Request {
		return r.WithContext(withWorkspace(withUser(r.Context(), &AuthUser{ID: userID}), wsID, "OWNER"))
	}); u.Valid || m.Valid || at.Valid {
		t.Fatalf("an agent's secret: %v %v %v", u, m, at)
	}
}

// Confirming takes the right to issue a secret, keeps the secret, and makes the
// caller the one who vouches for the agent as it is now.
func TestConfirmWebhookSecret(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	h, userID, wsID := covAUHandler(t)
	mustExec(t, h.db, `INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) VALUES('cw-on','ff_artifact_agent_access_modes',?,1)`, wsID)
	seedRotateAgent(t, h, wsID, "agent-c", "whsec_old")
	mustExec(t, h.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent-none',?,'N','agent-none')`, wsID)
	call := func(agent string, as func(*http.Request) *http.Request) int {
		r := httptest.NewRequest("POST", "/", nil)
		r.SetPathValue("agentId", agent)
		w := httptest.NewRecorder()
		h.ConfirmWebhookSecret(w, as(r))
		return w.Code
	}
	state := func() string {
		t.Helper()
		r := httptest.NewRequest("GET", "/", nil)
		r.SetPathValue("agentId", "agent-c")
		w := httptest.NewRecorder()
		h.Get(w, asPerson(r, userID, wsID, "OWNER"))
		var out agentResponse
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err, w.Body)
		}
		return out.WebhookArtifactAccess + " " + out.WebhookStoppedReason
	}
	owner := func(r *http.Request) *http.Request { return asPerson(r, userID, wsID, "OWNER") }
	if got := state(); got != "stopped creator_unknown" {
		t.Fatal("an older secret:", got)
	}
	if code := call("agent-c", func(r *http.Request) *http.Request { return asPerson(r, userID, wsID, "MANAGER") }); code != 403 {
		t.Fatal("a MANAGER who may not edit the agent:", code)
	}
	if code := call("agent-c", func(r *http.Request) *http.Request {
		return r.WithContext(withWorkspace(withUser(r.Context(), &AuthUser{ID: userID}), wsID, "OWNER"))
	}); code != 403 {
		t.Fatal("an agent:", code)
	}
	if code := call("agent-none", owner); code != 404 {
		t.Fatal("no secret:", code)
	}
	if got := state(); got != "stopped creator_unknown" {
		t.Fatal("a refused confirmation changed it:", got)
	}
	if code := call("agent-c", owner); code != 204 {
		t.Fatal("confirm:", code)
	}
	if got := state(); got != "active " {
		t.Fatal("confirmed:", got)
	}
	mustExec(t, h.db, `UPDATE agents SET system_prompt_legacy='Different' WHERE id='agent-c'`)
	if got := state(); got != "stopped changed_since_saved" {
		t.Fatal("changed since:", got)
	}
	if code := call("agent-c", owner); code != 204 || state() != "active " {
		t.Fatal("confirmed again:", code, state())
	}
	var secret string
	if err := h.db.QueryRow(`SELECT webhook_secret FROM agents WHERE id='agent-c'`).Scan(&secret); err != nil || secret != "whsec_old" {
		t.Fatalf("the secret changed: %v", err)
	}
}
