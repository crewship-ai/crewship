package backup_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// scheduledAgent seeds alice's own schedule, saved by a manager, and returns
// the workspace.
func scheduledAgent(t *testing.T, db *sql.DB) string {
	t.Helper()
	ws := seedWorkspace(t, db)
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u_sched','sched@e2e.test','Scheduler')`,
		`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m_sched','` + ws + `','u_sched','MANAGER')`,
		`UPDATE agents SET schedule_cron='0 9 * * *',schedule_prompt='Report',schedule_enabled=1,
 schedule_set_by_user_id='u_sched',schedule_set_by_member_id='m_sched',schedule_set_at='2026-12-01T00:00:00Z',schedule_set_config_sha256='setup',
 webhook_secret_set_by_user_id='u_sched',webhook_secret_set_by_member_id='m_sched',webhook_secret_set_at='2026-12-01T00:00:00Z',webhook_secret_set_config_sha256='setup' WHERE id='a_alice'`,
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl_vouch','` + ws + `','vouch','Vouch','{}','h')`,
		`INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,creator_kind,creator_user_id,creator_member_id,creator_set_at,creator_setup_sha256)
 VALUES('ps_vouch','` + ws + `','vouched','pl_vouch','0 9 * * *','human','u_sched','m_sched','2026-12-01T00:00:00Z','h')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	if got := scheduleStopped(t, db, ws); got != "" {
		t.Fatalf("the source's schedule: %q, want artifact access", got)
	}
	return ws
}

// scheduleStopped checks that alice's schedule itself survived in ws and says
// why its runs reach no artifacts, "" when they do.
func scheduleStopped(t *testing.T, db *sql.DB, ws string) string {
	t.Helper()
	c := pipeline.ScheduleCreator{Kind: pipeline.ScheduleCreatorHuman, RunsAs: func(context.Context) (string, error) { return "setup", nil }}
	if err := db.QueryRowContext(t.Context(), `SELECT COALESCE(schedule_set_by_user_id,''),COALESCE(schedule_set_by_member_id,''),COALESCE(schedule_set_at,''),COALESCE(schedule_set_config_sha256,'')
 FROM agents WHERE workspace_id=? AND slug='alice' AND schedule_cron='0 9 * * *' AND schedule_prompt='Report'`, ws).Scan(&c.UserID, &c.MemberID, &c.SetAt, &c.SavedAs); err != nil {
		t.Fatalf("the schedule in %s: %v", ws, err)
	}
	stopped, err := pipeline.NewScheduleAccess(db, ws).Stopped(t.Context(), c, "")
	if err != nil {
		t.Fatal(err)
	}
	return stopped
}

// A backup taken before the author columns existed restores the schedule with
// nobody vouching for it.
func TestAgentScheduleAuthor_OlderBackupRestoresNone(t *testing.T) {
	source := openMigratedDB(t)
	ws := scheduledAgent(t, source)
	dump, err := backup.DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range dump.Tables["agents"] {
		for _, column := range []string{"schedule_set_by_user_id", "schedule_set_by_member_id", "schedule_set_at", "schedule_set_config_sha256", "webhook_secret_set_by_user_id"} {
			if _, ok := row[column]; !ok {
				t.Fatalf("the current backup lacks %s", column)
			}
			delete(row, column)
		}
	}
	target := openMigratedDB(t)
	if err := backup.RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	if got := scheduleStopped(t, target, ws); got != pipeline.ScheduleStoppedCreatorUnknown {
		t.Fatalf("restored from an older backup: %q", got)
	}
}

// A copy of the workspace keeps the schedule, but nobody vouches for it there:
// the author's membership belongs to the source.
func TestAgentScheduleAuthor_WorkspaceCopyReachesNothing(t *testing.T) {
	db := openMigratedDB(t)
	ws := scheduledAgent(t, db)
	const passphrase = "schedule-author-copy-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	res, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor, AsWorkspace: "schedule-author-copy"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RestoredWorkspaceID == "" || res.RestoredWorkspaceID == ws {
		t.Fatalf("no copy was made: %q", res.RestoredWorkspaceID)
	}
	if got := scheduleStopped(t, db, res.RestoredWorkspaceID); got != pipeline.ScheduleStoppedCreatorUnknown {
		t.Fatalf("the copy's schedule: %q, want nobody recorded", got)
	}
	vouching := func(ws string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM agents WHERE workspace_id=?1 AND COALESCE(schedule_set_by_user_id,schedule_set_by_member_id,schedule_set_at,schedule_set_config_sha256,webhook_secret_set_by_user_id,webhook_secret_set_by_member_id,webhook_secret_set_at,webhook_secret_set_config_sha256) IS NOT NULL)
 + (SELECT count(*) FROM pipeline_schedules WHERE workspace_id=?1 AND COALESCE(creator_kind,creator_user_id,creator_member_id,creator_set_at,creator_setup_sha256) IS NOT NULL)`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := vouching(res.RestoredWorkspaceID); n != 0 {
		t.Fatalf("%d rows of the copy still name who vouches", n)
	}
	var copied int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM pipeline_schedules WHERE workspace_id=? AND name='vouched'`, res.RestoredWorkspaceID).Scan(&copied); err != nil || copied != 1 {
		t.Fatalf("the routine's schedule was not copied: %d %v", copied, err)
	}
	if n := vouching(ws); n != 2 {
		t.Fatalf("the source lost who vouches: %d rows", n)
	}
	if got := scheduleStopped(t, db, ws); got != "" {
		t.Fatalf("copying stopped the source's schedule: %q", got)
	}
}

// What a person did to an agent's schedule holds after a restore, in the same
// workspace and in a copy, where nobody is known to have made the schedule.
func TestAgentSchedule_ARestoreKeepsWhatAPersonDid(t *testing.T) {
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	for _, q := range []string{
		`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl_edited','` + ws + `','edited','E','{"dsl_version":"1.0","name":"e","steps":[]}','h'),('pl_deleted','` + ws + `','deleted','D','{"dsl_version":"1.0","name":"d","steps":[]}','h')`,
		`INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,creator_kind,creator_setup_sha256,deleted_at,enabled)
 VALUES('ps_edited','` + ws + `','edited','pl_edited','0 9 * * *','agent','person',NULL,1),('ps_deleted','` + ws + `','deleted','pl_deleted','0 9 * * *','agent',NULL,'2026-12-01T00:00:00.000Z',0)`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	const passphrase = "agent-schedule-copy-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(t.Context(), db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: ws, OutputDir: t.TempDir(), Actor: actor, Passphrase: passphrase})
	if err != nil {
		t.Fatal(err)
	}
	res, err := backup.RestoreConfirmed(t.Context(), db, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor, AsWorkspace: "agent-schedule-copy"})
	if err != nil {
		t.Fatal(err)
	}
	dump, err := backup.DumpWorkspace(t.Context(), db, ws)
	if err != nil {
		t.Fatal(err)
	}
	same := openMigratedDB(t)
	if err := backup.RestoreDump(t.Context(), same, dump); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		db *sql.DB
		ws string
	}{"copy": {db, res.RestoredWorkspaceID}, "same": {same, ws}} {
		edited := pipeline.ScheduleKeptPerson
		if name == "copy" {
			edited = pipeline.ScheduleKeptOff // a restore switches it off
		}
		for slug, want := range map[string]string{"edited": edited, "deleted": pipeline.ScheduleKeptDeleted} {
			store := pipeline.NewStore(c.db)
			p, err := store.GetBySlug(t.Context(), c.ws, slug)
			if err != nil {
				t.Fatal(name, slug, err)
			}
			now, none := time.Now().UTC(), ""
			trigger := &pipeline.TriggerInput{Kind: pipeline.TriggerKindSchedule, CronExpr: "*/5 * * * *", CreatorKind: pipeline.ScheduleCreatorAgent, Agent: &pipeline.ScheduleAgent{Crew: p.AuthorCrewID}}
			_, _, err = store.SaveWithTrigger(t.Context(), pipeline.SaveInput{WorkspaceID: c.ws, Slug: slug, Name: slug, OwnerCrewID: &none,
				DefinitionJSON: `{"dsl_version":"1.0","name":"r","steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}]}`,
				Author:         pipeline.AuthorMeta{UserID: "u_admin", Via: pipeline.AuthoredViaUser}, LastTestRunAt: &now, LastTestRunPassed: true}, trigger)
			if err != nil || trigger.Kept == nil || trigger.Kept.Reason != want {
				t.Errorf("%s, %s: %+v %v", name, slug, trigger.Kept, err)
			}
			if slug != "deleted" {
				continue
			}
			// A person plans it again right there, and the refusal is over.
			schedules := pipeline.NewScheduleStore(c.db)
			if _, err := c.db.ExecContext(t.Context(), `INSERT OR IGNORE INTO workspace_members(id,workspace_id,user_id,role) VALUES('m_again_`+name+`',?,'u_admin','OWNER')`, c.ws); err != nil {
				t.Fatal(err)
			}
			if _, err := schedules.SaveValidated(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: c.ws, Name: "again", TargetPipelineID: p.ID, CronExpr: "0 9 * * *", Enabled: true, CreatorKind: pipeline.ScheduleCreatorHuman, CreatorUserID: "u_admin"}); err != nil {
				t.Fatal(name, err)
			}
			if _, err := schedules.SaveValidated(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: c.ws, Name: "beside", TargetPipelineID: p.ID, CronExpr: "0 10 * * *", Enabled: true, CreatorKind: pipeline.ScheduleCreatorAgent, Agent: &pipeline.ScheduleAgent{Crew: p.AuthorCrewID}}); err != nil {
				t.Errorf("%s: after a person planned it again: %v", name, err)
			}
		}
	}
}
