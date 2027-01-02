package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/journal"
)

// waitedProject is a message sent from an App or a Design, resumed after the
// crew's environment was built: its intent is recorded and its run admitted
// only then, with the receipt it was sent with.
type waitedProject struct {
	f      *artifactPrincipalFixture
	h      *InternalHandler
	intent artifacts.ProjectIntent
}

func newWaitedProject(t *testing.T, kind string) *waitedProject {
	t.Helper()
	t.Setenv("CREWSHIP_ARTIFACTS_DESIGN_ENABLED", "true")
	t.Setenv("CREWSHIP_ARTIFACT_PROJECTS_ENABLED", "true")
	f := artifactProjectOriginalRunFixture(t)
	f.receipt = artifactRunFreshReceipt(t, f)
	path, body, create := "/api/v1/pages/waited/design", `{"slug":"waited","name":"Waited"}`, f.pages.CreateDesign
	if kind == "" {
		path, body, create = "/api/v1/pages/artifacts", `{"slug":"waited","name":"Waited",`+artifactProjectBody(0, "First")[1:], f.pages.CreateArtifactProject
	}
	r := pagesRequest(t, "POST", path, f.a.WorkspaceID, f.a.HumanUserID, "MEMBER", body)
	r.Header.Set("Authorization", "Bearer "+mintTokenFor(t, f.rig.db, f.a.HumanUserID, "waited-project"))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("slug", "waited")
	w := httptest.NewRecorder()
	create(w, r.WithContext(context.WithValue(r.Context(), ctxAuthKind, AuthKindCLIToken)))
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	p := &waitedProject{f: f, intent: artifacts.ProjectIntent{Kind: kind, SubmissionID: "waited-project", BaseVersion: 1}}
	if err := f.rig.db.QueryRow(`SELECT id FROM pages WHERE slug='waited'`).Scan(&p.intent.PageID); err != nil {
		t.Fatal(err)
	}
	writer := journal.NewWriter(f.rig.db, newTestLogger(), journal.WriterOptions{ChainKey: []byte("synthetic-waited-project-chain"), FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	p.h = NewInternalHandler(f.rig.db, "synthetic-waited-project", newTestLogger())
	p.h.SetJournal(writer)
	return p
}

func (p *waitedProject) record(t *testing.T) error {
	t.Helper()
	return p.f.pages.RecordArtifactProjectIntent(t.Context(), p.f.receipt, p.f.a.MessageID, p.intent)
}

func (p *waitedProject) start(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"id": p.f.a.RunID, "workspace_id": p.f.a.WorkspaceID, "agent_id": p.f.a.AgentID, "chat_id": p.f.a.ChatID, "trigger_type": "USER", "human_authority": p.f.receipt, "trigger_message_id": p.f.a.MessageID, "artifact_project_intent": p.intent})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	p.h.CreateRun(w, httptest.NewRequest(http.MethodPost, "/api/v1/internal/runs", bytes.NewReader(raw)))
	return w
}

// create makes the message ask for a new App instead of a change.
func (p *waitedProject) create() {
	p.intent = artifacts.ProjectIntent{SubmissionID: "waited-project"}
}

// comment makes the message answer a comment sent to the agent.
func (p *waitedProject) comment(t *testing.T) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	p.intent.CommentID = "waited-comment"
	mustExec(t, p.f.rig.db, `INSERT INTO artifact_project_comments(id,workspace_id,page_id,version,path,selector,quote,text,author,task_id,created_at) VALUES('waited-comment',?,?,1,'index.html','#hero','First','Change it',?,'waited-task',?)`, p.f.a.WorkspaceID, p.intent.PageID, p.f.a.HumanUserID, now)
	mustExec(t, p.f.rig.db, `INSERT INTO artifact_project_comment_tasks(id,comment_id,workspace_id,page_id,base_version,created_at) VALUES('waited-task','waited-comment',?,?,1,?)`, p.f.a.WorkspaceID, p.intent.PageID, now)
}

func TestWaitedMessageFromAnAppOrADesignStarts(t *testing.T) {
	for name, kind := range map[string]string{"app": "", "design": "design"} {
		for _, purpose := range []string{"create", "change", "comment"} {
			if kind == "design" && purpose == "create" {
				continue // a Design message always names its Design
			}
			for _, when := range []string{"before it was recorded", "before its run"} {
				t.Run(name+"/"+purpose+"/"+when, func(t *testing.T) {
					p := newWaitedProject(t, kind)
					switch purpose {
					case "create":
						p.create()
					case "comment":
						p.comment(t)
					}
					if when == "before it was recorded" {
						waited(t)(p.f)
					}
					if err := p.record(t); err != nil {
						t.Fatalf("record: %v", err)
					}
					if when == "before its run" {
						waited(t)(p.f)
					}
					if w := p.start(t); w.Code != 201 {
						t.Fatalf("start: %d %s", w.Code, w.Body)
					}
				})
			}
		}
	}
}

// What ended while the message waited still refuses it, before its intent is
// recorded and between that and the run.
func TestWaitedMessageFromAnAppStopsWithItsPerson(t *testing.T) {
	statement := func(sql string) func(*testing.T, *waitedProject) {
		return func(t *testing.T, p *waitedProject) { mustExec(t, p.f.rig.db, sql, p.f.a.HumanUserID) }
	}
	for name, end := range map[string]func(*testing.T, *waitedProject){
		"signed out":             statement(`UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`),
		"session expired":        statement(`UPDATE user_sessions SET expires_at='2027-01-01T00:00:00Z' WHERE user_id=?`),
		"account suspended":      statement(`UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`),
		"account rights changed": statement(`UPDATE users SET authority_revision=authority_revision+1 WHERE id=?`),
		"left the workspace":     statement(`DELETE FROM workspace_members WHERE user_id=?`),
		"now a viewer":           statement(`UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`),
		"the chat is a group":    statement(`UPDATE chats SET visibility='group' WHERE created_by=?`),
		"no longer the owner":    statement(`UPDATE pages SET owner_user_id=(SELECT id FROM users WHERE id<>?1 LIMIT 1) WHERE owner_user_id=?1 AND slug='waited'`),
		"another person's receipt": func(_ *testing.T, p *waitedProject) {
			other := *p.f.receipt
			other.UserID = p.f.rig.adminID
			p.f.receipt = &other
		},
		"another session's receipt": func(_ *testing.T, p *waitedProject) {
			other := *p.f.receipt
			other.SourceCredentialID = "another-session"
			p.f.receipt = &other
		},
		"another binding": func(_ *testing.T, p *waitedProject) {
			other := *p.f.receipt
			other.SourceCredentialBinding = "sha256:" + string(bytes.Repeat([]byte("a"), 64))
			p.f.receipt = &other
		},
		"an expired command line token": func(t *testing.T, p *waitedProject) {
			mustExec(t, p.f.rig.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier) VALUES('waited-cli',?,'cli','hash','STANDARD')`, p.f.a.HumanUserID)
			snapshot, err := loadOriginalCredential(t.Context(), p.f.rig.db, p.f.a.HumanUserID, AuthKindCLIToken, "waited-cli")
			if err != nil {
				t.Fatal(err)
			}
			other := *p.f.receipt
			other.SourceCredentialKind, other.SourceCredentialID, other.SourceCredentialBinding = AuthKindCLIToken, "waited-cli", snapshot.reference.Binding
			other.SourceCredentialExpiresAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
			p.f.receipt = &other
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := newWaitedProject(t, "")
			waited(t)(before.f)
			end(t, before)
			if before.record(t) == nil {
				t.Error("the intent was recorded")
			}
			after := newWaitedProject(t, "")
			waited(t)(after.f)
			if err := after.record(t); err != nil {
				t.Fatal(err)
			}
			end(t, after)
			if w := after.start(t); w.Code < 400 {
				t.Errorf("the run started: %d %s", w.Code, w.Body)
			}
			var runs int
			if err := after.f.rig.db.QueryRow(`SELECT count(*) FROM artifact_run_principals WHERE run_id=?`, after.f.a.RunID).Scan(&runs); err != nil || runs != 0 {
				t.Errorf("a refused run left its record: %d %v", runs, err)
			}
		})
	}
}
