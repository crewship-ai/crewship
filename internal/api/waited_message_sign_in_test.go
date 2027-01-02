package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// waited makes the receipt of a message that was kept for two days: for a model
// account, for a busy agent or for the crew's environment. All three start the
// run with the receipt the message was sent with.
func waited(t *testing.T) func(*artifactPrincipalFixture) {
	return func(f *artifactPrincipalFixture) {
		kept := *f.receipt
		kept.SourceCredentialExpiresAt = time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339Nano)
		// What the server asks when the kept message is about to run.
		receipt, err := NewInternalHandler(f.rig.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, f.a.HumanUserID, &kept, nil)
		if err != nil || receipt == nil {
			t.Fatalf("the kept message may not run: %v", err)
		}
		f.receipt = receipt
	}
}

// sheetCall is the agent's own call on the Sheet of its chat.
func (r *craftCreateRig) sheetCall(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/craft-native/chat-run", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(r.f.pages.artifactMasterToken, r.a.WorkspaceID, r.a.CrewID), r.a.WorkspaceID, r.a.AgentID, r.a.RunID))
	w := httptest.NewRecorder()
	r.m.chatRunTool(w, req.WithContext(context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, r.a.WorkspaceID), ctxInternalTokenCrew, r.a.CrewID)))
	return w
}

func (r *craftCreateRig) tryCreate(app, request string) *httptest.ResponseRecorder {
	return r.tools(r.a.RunID, map[string]any{"op": "create", "app": app, "name": "Nabídka", "request_id": request})
}

func TestWaitedMessageMakesAndChangesADocument(t *testing.T) {
	r := newCraftCreateRig(t, waited(t))
	word := r.create(t, "word", "Nabídka", "", "word")
	if w := r.write(r.a.RunID, word.PageID, 1, "change"); w.Code != 200 {
		t.Fatalf("the Word document was not changed: %d %s", w.Code, w.Body)
	}
	if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, word.PageID); n != 2 {
		t.Fatalf("version %d, want 2", n)
	}
}

// The same for a Sheet, taken for editing and filled as a run does it.
func TestWaitedMessageFillsASheet(t *testing.T) {
	r := newCraftCreateRig(t, waited(t))
	filled := craftTestWorkbook(t, "xlsx", "filled")
	r.m.config.AgentApply = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) ([]byte, error) {
		return filled, nil
	}
	r.m.config.AgentInspect = func(context.Context, CraftNativeDocumentProfile, []byte, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"result":{"values":[[null]]}}`), nil
	}
	made := r.create(t, "sheet", "Ceník", "", "one")
	call := r.sheetCall
	var lease struct {
		Generation string `json:"generation"`
	}
	if w := call(`{"operation":"acquire"}`); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &lease) != nil {
		t.Fatalf("acquire: %d %s", w.Code, w.Body)
	}
	fill := func(base, request string) *httptest.ResponseRecorder {
		return call(`{"operation":"apply","generation":"` + lease.Generation + `","base_version":"` + base + `","request_id":"` + request + `","commands":[{"command":"cell.set","params":{"sheet":"L","cell":"A1","input":"filled"}}]}`)
	}
	if w := fill("1", "fill"); w.Code != 200 {
		t.Fatalf("fill: %d %s", w.Code, w.Body)
	}
	mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session'`)
	if w := fill("2", "signed-out"); w.Code < 400 {
		t.Fatalf("filled after signing out: %d %s", w.Code, w.Body)
	}
	if n := r.count(t, `SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, made.PageID); n != 2 {
		t.Fatalf("version %d, want 2", n)
	}
}

// The same through the server's own door, for an App.
func TestWaitedMessageMakesAndChangesAnApp(t *testing.T) {
	g := newRunScopeRig(t)
	waited(t)(g.f)
	g.start(t)
	body := `{"name":"Waited",` + strings.TrimPrefix(artifactProjectBody(0, "Waited"), "{")
	if w := g.tool("artifact_create", "waited-app", body); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w := g.tool("artifact_publish", "waited-app", artifactProjectBody(1, "Changed")); w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body)
	}
	mustExec(t, g.f.rig.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session'`)
	if w := g.tool("artifact_publish", "waited-app", artifactProjectBody(2, "Signed out")); w.Code < 400 {
		t.Fatalf("changed after signing out: %d %s", w.Code, w.Body)
	}
}

// Each of these ended while the run worked, and each alone stops it.
func TestWaitedMessageStopsWithItsPerson(t *testing.T) {
	now := tsformat.Format(time.Now())
	for name, end := range map[string]string{
		"signed out":             `UPDATE user_sessions SET revoked_at='` + now + `' WHERE id='original-session' AND ?1<>''`,
		"account suspended":      `UPDATE users SET suspended_at='` + now + `' WHERE id=?1`,
		"account rights changed": `UPDATE users SET authority_revision=authority_revision+1 WHERE id=?1`,
		"left the workspace":     `DELETE FROM workspace_members WHERE user_id=?1`,
		"now a viewer":           `UPDATE workspace_members SET role='VIEWER' WHERE user_id=?1`,
		"the chat is a group":    `UPDATE chats SET visibility='group' WHERE created_by=?1`,
		"the run's own hour":     `UPDATE artifact_run_principals SET expires_at='2027-01-01T00:00:00Z' WHERE human_user_id=?1`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newCraftCreateRig(t, waited(t))
			page := r.create(t, "word", "Nabídka", "", "before").PageID
			mustExec(t, r.db, end, r.a.HumanUserID)
			if w := r.tryCreate("word", "after"); w.Code < 400 {
				t.Errorf("made a document: %d %s", w.Code, w.Body)
			}
			if w := r.write(r.a.RunID, page, 1, "change"); w.Code < 400 {
				t.Errorf("changed a document: %d %s", w.Code, w.Body)
			}
			if n := r.count(t, `SELECT count(*) FROM artifact_versions`); n != r.count(t, `SELECT count(*) FROM artifact_versions WHERE page_id=? OR page_id='sheet-own'`, page) {
				t.Error("something was saved")
			}
		})
	}
	t.Run("the run ended", func(t *testing.T) {
		r := newCraftCreateRig(t, waited(t))
		mustExec(t, r.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,crew_id,trace_id,entry_type,actor_type,summary,ts) VALUES('ended',?,?,?,?,'run.completed','orchestrator','done',?)`, r.a.WorkspaceID, r.a.AgentID, r.a.CrewID, r.a.RunID, now)
		if w := r.tryCreate("word", "after"); w.Code < 400 {
			t.Fatalf("made a document: %d %s", w.Code, w.Body)
		}
	})
}

// A message may wait longer than its session lasts. It then starts no run: not
// when the server asks whether it may, and not when the run is first recorded.
// A run recorded before is not affected (TestLongChatRunAfterItsSessionExpired).
func TestWaitedMessageStartsNothingAfterItsSession(t *testing.T) {
	r := newCraftCreateRig(t, waited(t))
	expireSession(t, r.db, r.a.HumanUserID)
	h := NewInternalHandler(r.db, "synthetic-chatrun-master", newTestLogger())
	if receipt, err := h.originalHumanChatReceipt(t.Context(), r.a.ChatID, r.a.HumanUserID, r.f.receipt, nil); err != nil || receipt != nil {
		t.Errorf("the kept message may run: %v %v", receipt, err)
	}
	capture := func(run string) error {
		return captureArtifactChatPrincipalContextQuery(t.Context(), r.db, run, r.a.WorkspaceID, r.a.AgentID, r.a.CrewID, r.a.ChatID, r.a.MessageID, r.f.receipt)
	}
	if capture("after-the-session") == nil {
		t.Error("a new run was recorded")
	}
	if n := r.count(t, `SELECT count(*) FROM artifact_run_principals WHERE run_id='after-the-session'`); n != 0 {
		t.Error("the refused run has a record")
	}
	if err := capture(r.a.RunID); err != nil {
		t.Errorf("the running run: %v", err)
	}
}

// The rule is for the marked run and its own session only.
func TestRunSignInCoversOnlyItsRun(t *testing.T) {
	r := newCraftCreateRig(t, waited(t))
	source := r.f.receipt.OriginalCredential()
	other := *r.a
	other.HumanUserID = r.f.rig.adminID
	elsewhere := *r.a
	elsewhere.RunID = "another-run"
	nobody := *r.a
	nobody.Unattended = true
	check := func(ctx context.Context, source auth.OriginalCredential) error {
		_, err := validateOriginalHumanCredential(ctx, r.db, source, "pages:write")
		return err
	}
	if err := check(withArtifactRunSignIn(t.Context(), r.a), source); err != nil {
		t.Fatalf("the run itself: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"a browser or a connection": t.Context(),
		"another person":            withArtifactRunSignIn(t.Context(), &other),
		"another run":               withArtifactRunSignIn(t.Context(), &elsewhere),
		"a run without a person":    withArtifactRunSignIn(t.Context(), &nobody),
		"the run's key alone":       context.WithValue(t.Context(), artifactRunKey{}, r.a),
	} {
		if check(ctx, source) == nil {
			t.Errorf("%s: the access token's end no longer counts", name)
		}
	}
	// A command line token keeps its own end, also inside a run.
	mustExec(t, r.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier) VALUES('cli',?,'cli','hash','STANDARD')`, r.a.HumanUserID)
	snapshot, err := loadOriginalCredential(t.Context(), r.db, r.a.HumanUserID, AuthKindCLIToken, "cli")
	if err != nil {
		t.Fatal(err)
	}
	if err := check(withArtifactRunSignIn(t.Context(), r.a), snapshot.reference); err != nil {
		t.Fatalf("a current token: %v", err)
	}
	snapshot.reference.ExpiresAt = source.ExpiresAt
	if check(withArtifactRunSignIn(t.Context(), r.a), snapshot.reference) == nil {
		t.Error("an expired command line token was accepted")
	}
	// The answer never reaches past the run's own limit.
	var limit string
	if err := r.db.QueryRow(`SELECT expires_at FROM artifact_run_principals WHERE run_id=?`, r.a.RunID).Scan(&limit); err != nil {
		t.Fatal(err)
	}
	end, _ := time.Parse(time.RFC3339Nano, limit)
	if got, err := validateOriginalHumanCredential(withArtifactRunSignIn(t.Context(), r.a), r.db, source, scopeSelf); err != nil || got.After(end) {
		t.Errorf("valid until %v, the run ends %v (%v)", got, end, err)
	}
}

// A run whose person signed out is told that, and what helps. It is not told
// that no person stands behind it, or that the chat is the problem.
func TestCraftCreateSaysTheSignInEnded(t *testing.T) {
	r := newCraftCreateRig(t, nil)
	mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session'`)
	w := r.tryCreate("word", "one")
	var out struct {
		Refusal struct {
			Reason, Hint string
			Detail       struct{ Why string }
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if w.Code != 403 || out.Refusal.Reason != craftagent.ReasonCreateDenied || out.Refusal.Detail.Why != "sign_in" ||
		!strings.Contains(out.Refusal.Hint, "send the message again") || strings.Contains(out.Refusal.Hint, "private chat") {
		t.Fatalf("answer %d %s", w.Code, w.Body)
	}
}

// A change the person approves gives the run an hour of its own. The same
// session serves it to the end of that hour and no longer, and signing out or
// losing rights ends it at once there too.
func TestApprovedRunKeepsItsPersonsSignIn(t *testing.T) {
	second := func(t *testing.T, left time.Duration) (*craftCreateRig, string) {
		r := newCraftCreateRig(t, waited(t))
		page := r.create(t, "word", "Nabídka", "", "before").PageID
		mustExec(t, r.db, `UPDATE artifact_run_principals SET expires_at=?, approval_expires_at=? WHERE run_id=?`,
			tsformat.Format(time.Now().Add(-time.Minute)), tsformat.Format(time.Now().Add(left)), r.a.RunID)
		return r, page
	}
	t.Run("the second hour", func(t *testing.T) {
		r, page := second(t, 30*time.Minute)
		if w := r.write(r.a.RunID, page, 1, "change"); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	t.Run("its end", func(t *testing.T) {
		r, page := second(t, -time.Second)
		if w := r.write(r.a.RunID, page, 1, "change"); w.Code < 400 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
	for name, end := range map[string]string{
		"signed out":      `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`,
		"session expired": `UPDATE user_sessions SET expires_at='2027-01-01T00:00:00Z' WHERE user_id=?`,
		"now a viewer":    `UPDATE workspace_members SET role='VIEWER' WHERE user_id=?`,
		"left":            `DELETE FROM workspace_members WHERE user_id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			r, page := second(t, 30*time.Minute)
			mustExec(t, r.db, end, r.a.HumanUserID)
			if w := r.write(r.a.RunID, page, 1, "change"); w.Code < 400 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		})
	}
}
