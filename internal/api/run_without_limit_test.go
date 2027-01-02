package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/tsformat"
	"github.com/crewship-ai/crewship/internal/work"
)

// working gives the message's run the work item the server takes for it before
// it starts, through the server's own admission.
func working(t *testing.T, f *artifactPrincipalFixture) {
	t.Helper()
	_, _, err := work.NewStore(f.rig.db).BeginHostChat(t.Context(), work.HostChatRequest{RunID: f.a.RunID, WorkspaceID: f.a.WorkspaceID, AgentID: f.a.AgentID, CrewID: f.a.CrewID, ChatID: f.a.ChatID, UserID: f.a.HumanUserID, TriggerMessageID: f.a.MessageID})
	if err != nil {
		t.Fatal(err)
	}
}

func workingAndWaited(t *testing.T) func(*artifactPrincipalFixture) {
	return func(f *artifactPrincipalFixture) {
		waited(t)(f)
		working(t, f)
	}
}

// later moves every recorded end of a run's access d closer, as if d had passed.
// Leases stay: the server kept renewing them.
func later(t *testing.T, db *sql.DB, d time.Duration) {
	t.Helper()
	mustExec(t, db, `DROP TRIGGER IF EXISTS artifact_unattended_runs_immutable`)
	for table, column := range map[string]string{
		"artifact_run_principals": "expires_at", "artifact_run_principals ": "approval_expires_at",
		"artifact_project_run_consents": "expires_at", "document_creation_consents": "expires_at",
		"document_iteration_intents": "expires_at", "artifact_unattended_runs": "expires_at",
	} {
		rows, err := db.Query(`SELECT rowid,` + column + ` FROM ` + table + ` WHERE ` + column + `<>''`)
		if err != nil {
			t.Fatal(err)
		}
		moved := map[int64]string{}
		for rows.Next() {
			var id int64
			var stored string
			if err := rows.Scan(&id, &stored); err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse(time.RFC3339Nano, stored)
			if err != nil {
				t.Fatal(err)
			}
			if !at.Equal(artifactrun.NoEnd) {
				moved[id] = tsformat.Format(at.Add(-d))
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		for id, at := range moved {
			mustExec(t, db, `UPDATE `+table+` SET `+column+`=? WHERE rowid=?`, at, id)
		}
	}
}

const moreThanADay = 25 * time.Hour

func TestChatRunWorksForMoreThanADay(t *testing.T) {
	t.Run("document", func(t *testing.T) {
		r := newCraftCreateRig(t, workingAndWaited(t))
		page := r.create(t, "word", "Nabídka", "", "before").PageID
		later(t, r.db, moreThanADay)
		if w := r.write(r.a.RunID, page, 1, "change"); w.Code != 200 {
			t.Fatalf("change: %d %s", w.Code, w.Body)
		}
		if w := r.tryCreate("word", "after"); w.Code >= 400 {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
	})
	t.Run("sheet", func(t *testing.T) {
		r := newCraftCreateRig(t, workingAndWaited(t))
		r.m.config.AgentApply = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error) {
			return nil, nil
		}
		r.m.config.AgentInspect = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"result":{"values":[[null]]}}`), nil
		}
		r.create(t, "sheet", "Ceník", "", "before")
		later(t, r.db, moreThanADay)
		// Hours after the run registered the Sheet, registrations are looked over.
		r.m.mu.Lock()
		for _, e := range r.m.entries {
			e.chat.created = e.chat.created.Add(-moreThanADay)
		}
		kept := len(r.m.entries)
		r.m.mu.Unlock()
		if kept == 0 {
			t.Fatal("no registration")
		}
		if done := r.m.finishedChatRuns(t.Context()); len(done) != 0 {
			t.Fatal("a run at work lost its Sheet")
		}
		if w := r.sheetCall(`{"operation":"acquire"}`); w.Code != 200 {
			t.Fatalf("sheet: %d %s", w.Code, w.Body)
		}
		mustExec(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,crew_id,trace_id,entry_type,actor_type,summary,ts) VALUES('ended',?,?,?,?,'run.completed','orchestrator','done',?)`, r.a.WorkspaceID, r.a.AgentID, r.a.CrewID, r.a.RunID, tsformat.Format(time.Now()))
		if done := r.m.finishedChatRuns(t.Context()); len(done) != kept {
			t.Fatalf("%d of %d registrations of an ended run go", len(done), kept)
		}
	})
	t.Run("app", func(t *testing.T) {
		g := newRunScopeRig(t)
		workingAndWaited(t)(g.f)
		g.start(t)
		if w := g.tool("artifact_create", "long-app", `{"name":"Long",`+strings.TrimPrefix(artifactProjectBody(0, "Long"), "{")); w.Code != 201 {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		later(t, g.f.rig.db, moreThanADay)
		if w := g.tool("artifact_publish", "long-app", artifactProjectBody(1, "Changed")); w.Code != 200 {
			t.Fatalf("change: %d %s", w.Code, w.Body)
		}
	})
}

// A day into its work, each of these alone still stops the run at once.
func TestLongChatRunStopsWithItsPersonOrItsWork(t *testing.T) {
	now := tsformat.Format(time.Now())
	for name, end := range map[string]func(*testing.T, *craftCreateRig){
		"signed out":             sqlEnd(`UPDATE user_sessions SET revoked_at='` + now + `' WHERE user_id=?`),
		"account suspended":      sqlEnd(`UPDATE users SET suspended_at='` + now + `' WHERE id=?`),
		"account rights changed": sqlEnd(`UPDATE users SET authority_revision=authority_revision+1 WHERE id=?`),
		"left the workspace":     sqlEnd(`DELETE FROM workspace_members WHERE user_id=?`),
		"now a viewer":           sqlEnd(`UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`),
		"the chat is a group":    sqlEnd(`UPDATE chats SET visibility='group' WHERE created_by=?`),
		"stopped":                sqlEnd(`UPDATE work_attempts SET ended_at='` + now + `' WHERE ?<>''`),
		"its work item is gone":  sqlEnd(`DELETE FROM work_attempts WHERE ?<>''`),
		// A restarted server may find the agent still at work and keep renewing
		// its lease. Until its end is known, it changes nothing.
		"taken over after a restart": sqlEnd(`UPDATE work_items SET state='needs_reconciliation' WHERE authorized_by_user_id=?`),
		// Nobody wrote the run's end; its lease only ran out.
		"the server died": func(t *testing.T, r *craftCreateRig) {
			mustExec(t, r.db, `UPDATE work_attempts SET lease_expires_at=?`, tsformat.Format(time.Now().Add(-time.Second)))
			if _, err := work.NewStore(r.db).RecoverExpiredLeases(t.Context()); err != nil {
				t.Fatal(err)
			}
			if n := r.count(t, `SELECT count(*) FROM journal_entries WHERE trace_id=? AND entry_type<>'run.started' AND entry_type LIKE 'run.%'`, r.a.RunID); n != 0 {
				t.Fatalf("%d ends of the run in the journal", n)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, workingAndWaited(t))
			page := r.create(t, "word", "Nabídka", "", "before").PageID
			later(t, r.db, moreThanADay)
			if w := r.write(r.a.RunID, page, 1, "still"); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			end(t, r)
			if w := r.tryCreate("word", "after"); w.Code < 400 {
				t.Errorf("made a document: %d %s", w.Code, w.Body)
			}
			if w := r.write(r.a.RunID, page, 2, "change"); w.Code < 400 {
				t.Errorf("changed a document: %d %s", w.Code, w.Body)
			}
			if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, page); n != 2 {
				t.Errorf("version %d, want 2", n)
			}
		})
	}
}

// expireSession lets the person's session run out. Only time passes then: the
// stored row and with it the account's revision stay as they were.
func expireSession(t *testing.T, db *sql.DB, user string) {
	t.Helper()
	var revision int64
	if err := db.QueryRow(`SELECT authority_revision FROM users WHERE id=?`, user).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE user_sessions SET expires_at=? WHERE user_id=?`, time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), user)
	mustExec(t, db, `DROP TRIGGER mooring_user_authority_monotonic`)
	mustExec(t, db, `UPDATE users SET authority_revision=? WHERE id=?`, revision, user)
}

func sqlEnd(query string) func(*testing.T, *craftCreateRig) {
	return func(t *testing.T, r *craftCreateRig) { t.Helper(); mustExec(t, r.db, query, r.a.HumanUserID) }
}

// The session may run out while the agent works: the run finishes, but no other
// run starts with it. A new password ends it, expired or not.
func TestLongChatRunAfterItsSessionExpired(t *testing.T) {
	r := newCraftCreateRig(t, workingAndWaited(t))
	page := r.create(t, "word", "Nabídka", "", "before").PageID
	later(t, r.db, moreThanADay)
	expireSession(t, r.db, r.a.HumanUserID)
	if w := r.write(r.a.RunID, page, 1, "change"); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	source := r.f.receipt.OriginalCredential()
	other := &artifactRunAuthority{RunID: "another-run", HumanUserID: r.a.HumanUserID}
	for name, ctx := range map[string]func() error{
		"without a run": func() error {
			_, err := validateOriginalHumanCredential(t.Context(), r.db, source, scopeSelf)
			return err
		},
		"a waiting message": func() error {
			_, err := validateOriginalHumanCredential(withSessionSignIn(t.Context(), source), r.db, source, scopeSelf)
			return err
		},
		"another run": func() error {
			_, err := validateOriginalHumanCredential(withArtifactRunSignIn(t.Context(), other), r.db, source, scopeSelf)
			return err
		},
	} {
		if ctx() == nil {
			t.Errorf("%s: an expired session serves", name)
		}
	}
	if err := r.f.capture(httptest.NewRequest("POST", "/", nil), r.a.MessageID, r.f.receipt); err != nil {
		t.Fatalf("the running run: %v", err)
	}
	mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('current-session',?,?)`, r.a.HumanUserID, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	tx, err := r.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, _, err := sessions.NewDBStore(r.db).RevokeOthersTx(t.Context(), tx, r.a.HumanUserID, "current-session", sessions.ReasonPasswordChange)
	if err != nil || len(ids) != 1 || ids[0] != "original-session" {
		t.Fatalf("revoked %v: %v", ids, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if w := r.write(r.a.RunID, page, 2, "after"); w.Code < 400 {
		t.Fatalf("changed after a new password: %d %s", w.Code, w.Body)
	}
}

// A person who changes the password stays signed in on that device, and so does
// the work started from it. Work from another device ends, and a reset ends all.
func TestLongChatRunAfterANewPassword(t *testing.T) {
	for name, tc := range map[string]struct {
		keep  string
		works bool
	}{
		"changed on this device":    {keep: "original-session", works: true},
		"changed on another device": {keep: "current-session"},
		"reset":                     {},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, workingAndWaited(t))
			page := r.create(t, "word", "Nabídka", "", "before").PageID
			if tc.keep == "current-session" {
				mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('current-session',?,?)`, r.a.HumanUserID, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			}
			tx, err := r.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(t.Context(), `UPDATE users SET hashed_password='another' WHERE id=?`, r.a.HumanUserID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := sessions.NewDBStore(r.db).RevokeOthersTx(t.Context(), tx, r.a.HumanUserID, tc.keep, sessions.ReasonPasswordChange); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if w := r.write(r.a.RunID, page, 1, "after"); (w.Code == 200) != tc.works {
				t.Fatalf("after: %d %s", w.Code, w.Body)
			}
		})
	}
}

// An administrator may set a limit for the instance; there is none by default.
func TestInstanceLimitOfARun(t *testing.T) {
	for name, tc := range map[string]struct {
		value  string
		passed time.Duration
		works  bool
	}{
		"within":     {"120", 90 * time.Minute, true},
		"past":       {"120", 121 * time.Minute, false},
		"none":       {"0", moreThanADay, true},
		"unreadable": {"two hours", 61 * time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, func(f *artifactPrincipalFixture) {
				mustExec(t, f.rig.db, `INSERT INTO app_settings(key,value) VALUES(?,?)`, artifactrun.SettingMaxAccessMinutes, tc.value)
				workingAndWaited(t)(f)
			})
			later(t, r.db, tc.passed)
			if w := r.tryCreate("word", "late"); (w.Code < 400) != tc.works {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

// Only a run with a work item goes without a fixed end.
func TestRunWithoutAWorkItemKeepsItsBound(t *testing.T) {
	r := newCraftCreateRig(t, waited(t))
	later(t, r.db, 61*time.Minute)
	if w := r.tryCreate("word", "late"); w.Code < 400 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// A webhook or a scheduled run has a work item; a routine's step has none and
// keeps its bound.
func TestUnattendedRunWorksForMoreThanADay(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, source string
		end                   string
		works                 bool
	}{
		{"webhook", "WEBHOOK", "webhook", "", true},
		{"schedule", "SCHEDULED", "schedule", "", true},
		{"routine", "ROUTINE", "", "", false},
		{"ended", "WEBHOOK", "webhook", `UPDATE artifact_unattended_runs SET ended_at='2027-01-01T00:00:00Z'`, false},
		{"taken over after a restart", "WEBHOOK", "webhook", `UPDATE work_items SET state='needs_reconciliation'`, false},
		{"its work item is gone", "WEBHOOK", "webhook", `DELETE FROM work_attempts`, false},
		{"the server died", "WEBHOOK", "webhook", `UPDATE work_attempts SET lease_expires_at='2027-01-01T00:00:00.000000000Z'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRunScopeRig(t)
			g.standing(t, "ua-long", g.f.a.AgentID, "read", g.f.rig.adminID)
			if tc.source != "" {
				now := tsformat.Format(time.Now())
				mustExec(t, g.f.rig.db, `INSERT INTO work_items(id,workspace_id,source,agent_id,crew_id,state,generation,attempts,eligible_at,created_at,updated_at) VALUES('ua-work',?,?,?,?,'running',1,1,?,?,?)`, g.f.a.WorkspaceID, tc.source, g.f.a.AgentID, g.f.a.CrewID, now, now, now)
				mustExec(t, g.f.rig.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('ua-long-run','ua-work',1,1,'host',?,?,?)`, tsformat.Format(time.Now().Add(time.Minute)), now, now)
			}
			u := g.unattended(t, "ua-long-run", g.f.a.AgentID, tc.trigger)
			later(t, g.f.rig.db, moreThanADay)
			if tc.end != "" {
				mustExec(t, g.f.rig.db, tc.end)
				if _, err := work.NewStore(g.f.rig.db).RecoverExpiredLeases(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if w := u.tool(g, "artifact_versions", "ua-long", `{}`); (w.Code == 200) != tc.works {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}

// A person may answer a question the next morning, after its run has ended.
func TestConfirmedChangeTheNextMorning(t *testing.T) {
	r := newCraftConfirmRigFor(t, workingAndWaited(t))
	later(t, r.db, 20*time.Hour)
	mustExec(t, r.db, `UPDATE craft_agent_confirmations SET expires_at=expires_at-?`, int64(20*time.Hour/time.Second))
	mustExec(t, r.db, `UPDATE work_attempts SET ended_at=?`, tsformat.Format(time.Now()))
	mustExec(t, r.db, `UPDATE work_items SET state='succeeded'`)
	if code, v := r.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Version != 2 {
		t.Fatalf("confirm: %d %+v", code, v)
	}
	r.check(t, 2, false)
}
