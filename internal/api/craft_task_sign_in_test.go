package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
	"github.com/crewship-ai/crewship/internal/work"
)

// agedTask is a task started from a document with an access token that has
// ended since, as its tools see it.
type agedTask struct {
	f    *artifactPrincipalFixture
	m    *craftNativeAgentManager
	e    *craftNativeAgentEntry
	call func(string) *httptest.ResponseRecorder
}

// The access token has this long left when the task starts.
const agedTaskToken = 1500 * time.Millisecond

func newAgedTask(t *testing.T, kind string) *agedTask {
	t.Helper()
	var ends time.Time
	f, m, _, call, _ := nativeAgentToolFixtureSignedIn(t, craftNativeAgentModeApply, nil, func(f *artifactPrincipalFixture, human context.Context) context.Context {
		ends = time.Now().Add(agedTaskToken)
		source := *auth.OriginalCredentialFromContext(human)
		user := &AuthUser{ID: source.UserID, SessionID: source.ID}
		if kind == AuthKindCLIToken {
			mustExec(t, f.rig.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,expires_at) VALUES('task-cli',?,'cli','hash','STANDARD',?)`, source.UserID, ends.UTC().Format(time.RFC3339Nano))
			snapshot, err := loadOriginalCredential(t.Context(), f.rig.db, source.UserID, kind, "task-cli")
			if err != nil {
				t.Fatal(err)
			}
			source, user = snapshot.reference, &AuthUser{ID: source.UserID, TokenID: "task-cli"}
		}
		source.ExpiresAt = ends.UTC().Format(time.RFC3339Nano)
		user.OriginalCredential = &source
		return auth.WithOriginalCredential(context.WithValue(context.WithValue(human, ctxUser, user), ctxAuthKind, kind), source)
	})
	r := &agedTask{f: f, m: m, e: m.runs[f.a.RunID], call: call}
	if w := call(`{"operation":"acquire"}`); w.Code != 200 {
		t.Fatalf("before the token ended: %d %s", w.Code, w.Body)
	}
	time.Sleep(time.Until(ends) + 20*time.Millisecond)
	return r
}

func (r *agedTask) change(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	w := r.call(`{"operation":"acquire"}`)
	var lease struct {
		Generation string `json:"generation"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lease) != nil {
		return w
	}
	return r.call(`{"operation":"apply","generation":"` + lease.Generation + `","base_version":"1","request_id":"aged","commands":[{"command":"text.insert","params":{"text":"late"}}]}`)
}

func (r *agedTask) version(t *testing.T) (n int) {
	t.Helper()
	if err := r.f.rig.db.QueryRow(`SELECT max(version) FROM artifact_versions WHERE page_id='native-agent-page'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// end is when the task's work item expires, if it does.
func (r *agedTask) end(t *testing.T) (at sql.NullString) {
	t.Helper()
	if err := r.f.rig.db.QueryRow(`SELECT deadline_at FROM work_items WHERE id=?`, r.e.workID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func TestCraftTaskOutlivesItsAccessToken(t *testing.T) {
	r := newAgedTask(t, AuthKindSession)
	// A day later by the server's clock: the task has no end of its own.
	if n := r.end(t); n.Valid {
		t.Fatalf("the task ends %s", n.String)
	}
	r.m.human.clock = &collaborationAdmissionTestClock{boot: r.e.grant.Boot, now: 24 * time.Hour}
	// The server takes the attempt before it records the person, the fixture after.
	end, err := artifactrun.AccessEnd(t.Context(), r.f.rig.db, r.f.a.RunID, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, r.f.rig.db, `UPDATE artifact_run_principals SET expires_at=? WHERE run_id=?`, tsformat.Format(end), r.f.a.RunID)
	later(t, r.f.rig.db, moreThanADay)
	expireSession(t, r.f.rig.db, r.f.a.HumanUserID)
	if w := r.change(t); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	if n := r.version(t); n != 2 {
		t.Fatalf("version %d, want 2", n)
	}
}

func TestCraftTaskStopsWithItsPerson(t *testing.T) {
	run := func(name, kind string, end func(*testing.T, *agedTask)) {
		t.Run(name, func(t *testing.T) {
			r := newAgedTask(t, kind)
			end(t, r)
			if w := r.change(t); w.Code < 400 {
				t.Fatalf("changed: %d %s", w.Code, w.Body)
			}
			if n := r.version(t); n != 1 {
				t.Fatalf("version %d, want 1", n)
			}
		})
	}
	for name, sql := range map[string]string{
		"signed out":             `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`,
		"account suspended":      `UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`,
		"account rights changed": `UPDATE users SET authority_revision=authority_revision+1 WHERE id=?`,
		"left the workspace":     `DELETE FROM workspace_members WHERE user_id=?`,
		"now a viewer":           `UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`,
		"the chat is a group":    `UPDATE chats SET visibility='group' WHERE created_by=?`,
	} {
		run(name, AuthKindSession, func(t *testing.T, r *agedTask) { mustExec(t, r.f.rig.db, sql, r.f.a.HumanUserID) })
	}
	run("another start of the server", AuthKindSession, func(_ *testing.T, r *agedTask) {
		r.m.human.clock = &collaborationAdmissionTestClock{boot: "another-boot", now: time.Hour}
	})
	run("another session of the person", AuthKindSession, func(t *testing.T, r *agedTask) {
		ctx := withSessionSignIn(t.Context(), r.e.grant.Source)
		other := r.e.grant.Source
		other.ID = "other-session"
		if _, ok := artifactRunSignInLimit(ctx, r.f.rig.db, other); ok {
			t.Error("the grant covers another session")
		}
		mustExec(t, r.f.rig.db, `DELETE FROM user_sessions WHERE user_id=?`, r.f.a.HumanUserID)
	})
	run("an expired command line token", AuthKindCLIToken, func(t *testing.T, r *agedTask) {
		if !r.end(t).Valid {
			t.Error("the task outlives its command line token")
		}
	})
}

// A Design run changes its Design after the access token it started with has
// ended, until its person signs out.
func TestDesignRunOutlivesItsAccessToken(t *testing.T) {
	t.Setenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "false")
	f := artifactProjectOriginalRunFixture(t)
	f.receipt = artifactRunFreshReceipt(t, f)
	const master = "synthetic-design-waited-master"
	f.pages.artifactMasterToken = master
	r := pagesRequest(t, "POST", "/api/v1/pages/waited-design/design", f.a.WorkspaceID, f.a.HumanUserID, "MEMBER", `{"slug":"waited-design","name":"Waited"}`)
	r.Header.Set("Authorization", "Bearer "+mintTokenFor(t, f.rig.db, f.a.HumanUserID, "design-waited-human"))
	r = r.WithContext(context.WithValue(r.Context(), ctxAuthKind, AuthKindCLIToken))
	r.SetPathValue("slug", "waited-design")
	created := httptest.NewRecorder()
	f.pages.CreateDesign(created, r)
	if created.Code != 201 {
		t.Fatalf("create %d %s", created.Code, created.Body)
	}
	var page string
	if err := f.rig.db.QueryRow(`SELECT id FROM pages WHERE slug='waited-design'`).Scan(&page); err != nil {
		t.Fatal(err)
	}
	intent := artifacts.ProjectIntent{Kind: "design", SubmissionID: "waited-design-original", PageID: page, BaseVersion: 1}
	if err := f.pages.RecordArtifactProjectIntent(t.Context(), f.receipt, f.a.MessageID, intent); err != nil {
		t.Fatal(err)
	}
	// Its admission still needs a current token; the run then works past it.
	ends := time.Now().Add(agedTaskToken)
	f.receipt.SourceCredentialExpiresAt = ends.UTC().Format(time.RFC3339Nano)
	writer := journal.NewWriter(f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte("synthetic-design-waited-chain"), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	host := NewInternalHandler(f.rig.db, master, newTestLogger())
	host.SetJournal(writer)
	f.pages.SetJournal(writer)
	raw, _ := json.Marshal(map[string]any{"id": f.a.RunID, "workspace_id": f.a.WorkspaceID, "agent_id": f.a.AgentID, "chat_id": f.a.ChatID, "trigger_type": "USER", "human_authority": f.receipt, "trigger_message_id": f.a.MessageID, "artifact_project_intent": intent})
	admitted := httptest.NewRecorder()
	host.CreateRun(admitted, httptest.NewRequest("POST", "/api/v1/internal/runs", bytes.NewReader(raw)))
	if admitted.Code != 201 {
		t.Fatalf("the run was not admitted: %d %s", admitted.Code, admitted.Body)
	}
	token := internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(master, f.a.WorkspaceID, f.a.CrewID), f.a.WorkspaceID, f.a.AgentID, f.a.RunID)
	edit := func(node string) *httptest.ResponseRecorder {
		payload := `{"operations":[{"op":"upsert","node":{"id":"` + node + `","type":"frame","name":"Frame","x":0,"y":0,"width":100,"height":100,"fill":"#fff"}}]}`
		raw, _ := json.Marshal(map[string]any{"operation": "design_apply", "slug": page, "payload": json.RawMessage(payload)})
		req := httptest.NewRequest("POST", "/api/v1/internal/pages/design-tool", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		f.pages.DesignTool(w, req.WithContext(context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, f.a.WorkspaceID), ctxInternalTokenCrew, f.a.CrewID)))
		return w
	}
	time.Sleep(time.Until(ends) + 20*time.Millisecond)
	if w := edit("one"); w.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.rig.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session'`)
	if w := edit("two"); w.Code < 400 {
		t.Fatalf("edited after signing out: %d %s", w.Code, w.Body)
	}
}

// A change the person confirms is made with the run's recorded sign-in, whose
// access token ended long ago.
func TestConfirmedChangeOfAWaitedMessage(t *testing.T) {
	t.Run("made", func(t *testing.T) {
		r := newCraftConfirmRigFor(t, waited(t))
		if code, v := r.answer(r.a.HumanUserID, "confirm"); code != 200 || v.State != "used" || v.Version != 2 || v.Reason != "" {
			t.Fatalf("confirm: %d %+v", code, v)
		}
		r.check(t, 2, false)
	})
	for name, sql := range map[string]string{
		"signed out":     `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`,
		"now a viewer":   `UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`,
		"the run's hour": `UPDATE artifact_run_principals SET expires_at='` + tsformat.Format(time.Now().Add(-time.Minute)) + `' WHERE human_user_id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftConfirmRigFor(t, waited(t))
			mustExec(t, r.db, sql, r.a.HumanUserID)
			if _, v := r.answer(r.a.HumanUserID, "confirm"); v.Version == 2 {
				t.Fatalf("made: %+v", v)
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=?`, r.page); n != 1 {
				t.Fatalf("%d versions, want 1", n)
			}
		})
	}
}

// A task may wait for its agent longer than an access token lasts.
func TestCraftTaskStartsAfterItWaited(t *testing.T) {
	for name, signedOut := range map[string]bool{"starts": false, "its person signed out": true} {
		t.Run(name, func(t *testing.T) {
			f, m, human := nativeAgentAdmissionFixture(t)
			mustExec(t, f.rig.db, `PRAGMA synchronous=FULL`)
			ends := time.Now().Add(agedTaskToken)
			source := *auth.OriginalCredentialFromContext(human)
			source.ExpiresAt = ends.UTC().Format(time.RFC3339Nano)
			human = auth.WithOriginalCredential(context.WithValue(human, ctxUser, &AuthUser{ID: source.UserID, SessionID: source.ID, OriginalCredential: &source}), source)
			accepted, err := m.produceTask(human, "@native-agent-page", craftNativeAgentTaskRequest{f.a.ChatID, f.a.MessageID, true, craftNativeAgentModeApply})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Until(ends) + 20*time.Millisecond)
			if signedOut {
				mustExec(t, f.rig.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id=?`, source.ID)
			}
			stamp := tsformat.Format(time.Now())
			mustExec(t, f.rig.db, `UPDATE work_items SET state='starting',generation=1,attempts=1 WHERE id=?`, accepted.WorkID)
			mustExec(t, f.rig.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at) VALUES('waited-task-run',?,1,1,'fixture-host',?,?,?)`, accepted.WorkID, tsformat.Format(time.Now().Add(time.Minute)), stamp, stamp)
			item, err := work.NewStore(f.rig.db).Get(t.Context(), accepted.WorkID)
			if err != nil {
				t.Fatal(err)
			}
			a := dispatch.Assignment{Item: item, RunID: "waited-task-run", Generation: 1, Attempt: 1}
			_, err = m.Authorize(t.Context(), a)
			if err == nil {
				err = (&craftNativeAgentRuntime{manager: m}).capturePrincipal(t.Context(), m.entries[accepted.WorkID], a, false)
			}
			if (err != nil) != signedOut {
				t.Fatalf("start: %v", err)
			}
			var runs int
			if err := f.rig.db.QueryRow(`SELECT count(*) FROM artifact_run_principals WHERE run_id='waited-task-run'`).Scan(&runs); err != nil || (runs == 1) == signedOut {
				t.Fatalf("%d records of the run: %v", runs, err)
			}
		})
	}
}
