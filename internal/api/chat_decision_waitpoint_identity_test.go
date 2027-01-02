package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

func TestChatDecisionWaitpointIdentityNeverGrantsCallbackAuthority(t *testing.T) {
	d := newWaitpointCardRig(t, nil)
	card := d.read(t)
	if d.id == d.token || card.Entity.ID != d.id || card.Decision.Source.ID != d.id {
		t.Fatalf("capability used as card identity %+v", card)
	}
	encoded, _ := json.Marshal(card)
	if strings.Contains(string(encoded), d.token) {
		t.Fatal("serialized card leaks callback capability")
	}
	upper, err := d.r.waitpointDecisionAdapter().Upper(t.Context(), d.a)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.r.waitpointDecisionAdapter().Scan(t.Context(), d.a, 0, upper, 100)
	if err != nil || len(rows) != 1 || rows[0].ID != d.id {
		t.Fatalf("source list %v %v", rows, err)
	}
	if d.read(t).Decision.Source.ID != d.id {
		t.Fatal("source identity changed on reload")
	}
	req := httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("token", d.id)
	rr := httptest.NewRecorder()
	d.r.PipelinesHandler.CompleteWaitpointToken(rr, req)
	if rr.Code != 409 || d.read(t).Decision.Status != "pending" {
		t.Fatalf("card ID grants callback authority %d %s", rr.Code, rr.Body.String())
	}
	if _, err := d.r.waitpointDecision(t.Context(), d.a, d.token); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("bearer accepted as E2 ID %v", err)
	}
	// The waitpoint id is not a callback capability either (#1910) …
	req = httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("token", d.token)
	rr = httptest.NewRecorder()
	d.r.PipelinesHandler.CompleteWaitpointToken(rr, req)
	if rr.Code != 409 || d.read(t).Decision.Status != "pending" {
		t.Fatalf("waitpoint id grants callback authority %d %s", rr.Code, rr.Body.String())
	}
	// … only a minted secret is, and it never reaches the card.
	store := d.r.PipelinesHandler.waitpoints.(*pipeline.SQLWaitpointStore)
	secret, _, err := store.MintCallbackToken(t.Context(), d.f.workspace, d.token, d.f.user)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if encoded, _ := json.Marshal(d.read(t)); secret == d.id || strings.Contains(string(encoded), secret) {
		t.Fatal("the callback secret reached the chat card")
	}
	req = httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("token", secret)
	rr = httptest.NewRecorder()
	d.r.PipelinesHandler.CompleteWaitpointToken(rr, req)
	if rr.Code != 200 {
		t.Fatalf("minted callback broken %d %s", rr.Code, rr.Body.String())
	}
}

func TestChatDecisionWaitpointKnownCapabilityCannotEchoInCardOrReceipt(t *testing.T) {
	for _, field := range []string{"prompt", "label", "option", "action", "answer", "unknown-key", "key"} {
		t.Run(field, func(t *testing.T) {
			form := waitpointCardForm()
			form.Fields = append(form.Fields, pipeline.InputSpec{Name: "note", Type: "string"})
			d := newWaitpointCardRig(t, form)
			version := d.read(t).Decision.Source.Version
			if field == "prompt" {
				execOrFatal(t, d.f.h.db, `UPDATE pipeline_waitpoints SET prompt=? WHERE token=?`, "https://example.invalid/waitpoint-tokens/"+d.token, d.token)
			} else if field == "label" || field == "option" || field == "action" {
				switch field {
				case "label":
					form.Fields[0].Label = d.token
				case "option":
					form.Fields[0].Options = []string{d.token, "later"}
				case "action":
					form.Actions[0].Label = d.token
				}
				raw, _ := json.Marshal(form)
				execOrFatal(t, d.f.h.db, `UPDATE pipeline_waitpoints SET decision_form_json=? WHERE token=?`, string(raw), d.token)
			} else {
				answer, op := d.answer(version, "safe-key", "ship")
				if field == "key" {
					op.Key = d.token
				} else if field == "unknown-key" {
					answer.Values[d.token] = decisionString("value")
				} else {
					answer.Values["note"] = decisionString(d.token)
				}
				if err := d.resolve(t, answer, op); err == nil {
					t.Fatal("callback capability persisted in new chat intent")
				}
				if d.read(t).Decision.Status != "pending" {
					t.Fatal("credential answer changed source")
				}
				return
			}
			if _, err := d.r.waitpointDecision(t.Context(), d.a, d.id); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("known capability exposed through %s: %v", field, err)
			}
		})
	}
}

func TestChatDecisionWaitpointBundleRestoreIdentity(t *testing.T) {
	d := newWaitpointCardRig(t, waitpointCardForm())
	answer, op := d.answer(d.read(t).Decision.Source.Version, "restore-once", "ship")
	if err := d.resolve(t, answer, op); err != nil {
		t.Fatal(err)
	}
	tx, err := d.f.h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := runauthority.CaptureOrigin(t.Context(), tx, d.f.run, d.f.agent, d.f.workspace)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, d.f.h.db, `UPDATE pipeline_runs SET chat_origin_id=? WHERE id='card-pipeline-run'`, origin.ID)
	// A backup refuses an agent at work, so the run that asked has to be over.
	host := NewInternalHandler(d.f.h.db, "host", newTestLogger())
	wireTestJournalForHandler(t, d.f.h.db, host)
	endOpenRuns(t, d.f.h.db, host, d.f.agent)
	actor := backup.Actor{UserID: d.f.user, Role: "ADMIN"}
	recipients, identities := restoreFixtureKeys(t)
	created, err := backup.CreateBackup(t.Context(), d.f.h.db, backup.CreateOptions{Scope: backup.ScopeWorkspace, WorkspaceID: d.f.workspace, OutputDir: t.TempDir(), Actor: actor, Recipients: recipients})
	if err != nil {
		t.Fatal(err)
	}
	target := setupTestDB(t)
	var address string
	if err := d.f.h.db.QueryRow(`SELECT email FROM users WHERE id=?`, d.f.user).Scan(&address); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, target, `INSERT INTO users(id,email) VALUES(?,?)`, d.f.user, address)
	execOrFatal(t, target, `INSERT INTO workspaces(id,name,slug) VALUES(?,'Restored','restored-waitpoint')`, d.f.workspace)
	execOrFatal(t, target, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-restored',?,?,'OWNER')`, d.f.workspace, d.f.user)
	for attempt := range 2 {
		_, err := restoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: created.Path, Identities: identities, Actor: actor})
		if err != nil {
			t.Fatalf("restore attempt%d: %v", attempt, err)
		}
	}
	h := NewPipelineHandler(target, newTestLogger(), nil, nil)
	store := pipeline.NewSQLWaitpointStore(target)
	t.Cleanup(store.Close)
	h.SetWaitpointStore(store)
	r := &Router{db: target, PipelinesHandler: h, logger: newTestLogger()}
	current, err := chataudience.CaptureTrusted(t.Context(), target, d.f.chat, d.f.user, nil)
	if err != nil || current == nil {
		t.Fatalf("restored current audience %v %v", current, err)
	}
	op.Audience = *current
	req := withWorkspaceUser(httptest.NewRequest("POST", "/", nil), d.f.user, d.f.workspace, "OWNER")
	if err := r.resolveWaitpointDecision(req, op, answer); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("restored stale-generation retry %v", err)
	}
	if _, err := r.waitpointDecision(t.Context(), *current, d.id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("restore revived original invocation generation: %v", err)
	}
	var preservedAlias, preservedToken, preservedStatus, preservedKey, preservedHash string
	if err := target.QueryRow(`SELECT chat_source_id,token,status,answer_operation_key,answer_operation_hash FROM pipeline_waitpoints WHERE workspace_id=?`, d.f.workspace).Scan(&preservedAlias, &preservedToken, &preservedStatus, &preservedKey, &preservedHash); err != nil || preservedAlias != d.id || preservedToken != d.token || preservedStatus != "approved" || preservedKey != op.Key || preservedHash != op.Hash {
		t.Fatalf("restore lost source receipt: %v", err)
	}
	var count int
	if err := target.QueryRow(`SELECT COUNT(*) FROM pipeline_waitpoints WHERE workspace_id=?`, d.f.workspace).Scan(&count); err != nil || count != 1 {
		t.Fatalf("restore duplicates=%d %v", count, err)
	}
	if _, err := restoreConfirmed(t.Context(), d.f.h.db, backup.RestoreOptions{Path: created.Path, Identities: identities, Actor: actor, AsWorkspace: "waitpoint-fork"}); !errors.Is(err, backup.ErrRestorePostponed) {
		t.Fatalf("a copy of the workspace: %v", err)
	}
}

func TestChatDecisionWaitpointRecreatedChatGenerationCannotReadOrAnswer(t *testing.T) {
	d := newWaitpointCardRig(t, waitpointCardForm())
	version := d.read(t).Decision.Source.Version
	original := d.a.ChatGeneration
	execOrFatal(t, d.f.h.db, `DELETE FROM chats WHERE id=?`, d.f.chat)
	execOrFatal(t, d.f.h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,?,?,'private')`, d.f.chat, d.f.workspace, d.f.agent, d.f.user)
	live, err := chataudience.CaptureTrusted(t.Context(), d.f.h.db, d.f.chat, d.f.user, nil)
	if err != nil || live == nil || live.ChatGeneration == original {
		t.Fatalf("fresh generation %v %v", live, err)
	}
	d.a = *live
	if _, err := d.r.waitpointDecision(t.Context(), d.a, d.id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("recreated chat read original source: %v", err)
	}
	answer, op := d.answer(version, "recreated-chat", "ship")
	if err := d.resolve(t, answer, op); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("recreated chat answered original source: %v", err)
	}
	var status, key string
	if err := d.f.h.db.QueryRow(`SELECT status,COALESCE(answer_operation_key,'') FROM pipeline_waitpoints WHERE token=?`, d.token).Scan(&status, &key); err != nil || status != "pending" || key != "" {
		t.Fatalf("old source changed status=%q key=%q err=%v", status, key, err)
	}
}

func TestChatDecisionWaitpointAnotherCurrentAuthorizedHumanCanAnswer(t *testing.T) {
	d := newWaitpointCardRig(t, waitpointCardForm())
	execOrFatal(t, d.f.h.db, `INSERT INTO users(id,email) VALUES('waitpoint-other-user','waitpoint-other@example.invalid')`)
	execOrFatal(t, d.f.h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('waitpoint-other-member',?,'waitpoint-other-user','ADMIN')`, d.f.workspace)
	live, err := chataudience.CaptureTrusted(t.Context(), d.f.h.db, d.f.chat, "waitpoint-other-user", nil)
	if err != nil || live == nil {
		t.Fatalf("other current audience %v %v", live, err)
	}
	d.a = *live
	d.f.user = "waitpoint-other-user"
	answer, op := d.answer(d.read(t).Decision.Source.Version, "another-current-human", "ship")
	if err := d.resolve(t, answer, op); err != nil {
		t.Fatal(err)
	}
	if card := d.read(t).Decision; card.Status != "approved" || card.Resolution.AnsweredBy != d.f.user {
		t.Fatalf("current human denied %+v", card)
	}
}
