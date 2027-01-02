package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/chataudience"
)

// otherCredentials gives the person a second browser and a second CLI token.
func otherCredentials(t *testing.T, r *craftCreateRig) {
	t.Helper()
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('elsewhere',?,?)`, r.a.HumanUserID, later)
	mustExec(t, r.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,expires_at) VALUES('other-token',?,'other','other-hash','STANDARD',?)`, r.a.HumanUserID, later)
}

// Signing out one device, or revoking one token, ends only what was started
// with it. Everything that takes access from the person still ends all of it.
func TestSignOutEndsOnlyItsOwnWork(t *testing.T) {
	for name, tc := range map[string]struct {
		query string
		ends  bool
	}{
		"another browser signs out":    {`UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='elsewhere' AND user_id=?`, false},
		"another token is revoked":     {`UPDATE cli_tokens SET revoked_at='2027-01-01T00:00:00Z' WHERE id='other-token' AND user_id=?`, false},
		"this browser signs out":       {`UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session' AND user_id=?`, true},
		"every browser signs out":      {`UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE user_id=?`, true},
		"this session is removed":      {`DELETE FROM user_sessions WHERE id='original-session' AND user_id=?`, true},
		"access is taken away":         {`UPDATE users SET access_revoked_at='2027-01-01T00:00:00Z' WHERE id=?`, true},
		"the account is suspended":     {`UPDATE users SET suspended_at='2027-01-01T00:00:00Z' WHERE id=?`, true},
		"the person leaves the office": {`DELETE FROM workspace_members WHERE user_id=?`, true},
	} {
		t.Run(name, func(t *testing.T) {
			r, page := laterMessage{}.start(t, "word", nil)
			otherCredentials(t, r)
			if w := r.write("later-run", page, 1, "before"); w.Code != 200 {
				t.Fatalf("before: %d %s", w.Code, w.Body)
			}
			mustExec(t, r.db, tc.query, r.a.HumanUserID)
			if w := r.write("later-run", page, 2, "after"); (w.Code != 200) != tc.ends {
				t.Errorf("change: %d %s", w.Code, w.Body)
			}
			receipt, err := NewInternalHandler(r.db, "synthetic-chatrun-master", newTestLogger()).originalHumanChatReceipt(t.Context(), r.a.ChatID, r.a.HumanUserID, r.f.receipt, nil)
			if err != nil || (receipt == nil) != tc.ends {
				t.Errorf("a waiting message: %v %v", receipt, err)
			}
			run := *r.a
			run.RunID, run.MessageID = "later-run", "later-message"
			if err := r.f.pages.checkArtifactRunPrincipal(t.Context(), &run); (err != nil) != tc.ends {
				t.Errorf("the run's person: %v", err)
			}
		})
	}
}

// The chat fence alone knows the credential a message was sent with.
func TestReceiptEndsWithItsOwnCredential(t *testing.T) {
	r, _ := laterMessage{}.start(t, "word", nil)
	otherCredentials(t, r)
	capture := func(source auth.OriginalCredential) *chataudience.Receipt {
		t.Helper()
		if err := r.db.QueryRow(`SELECT CAST(authority_revision AS TEXT) FROM users WHERE id=?`, r.a.HumanUserID).Scan(&source.UserAuthorityRevision); err != nil {
			t.Fatal(err)
		}
		source.UserID, source.Binding = r.a.HumanUserID, "sha256:"+strings.Repeat("a", 64)
		receipt, err := chataudience.CaptureTrusted(auth.WithOriginalCredential(t.Context(), source), r.db, r.a.ChatID, r.a.HumanUserID, nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %v %v", receipt, err)
		}
		return receipt
	}
	later := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	session := capture(auth.OriginalCredential{Kind: AuthKindSession, ID: "elsewhere", ExpiresAt: later})
	token := capture(auth.OriginalCredential{Kind: AuthKindCLIToken, ID: "other-token", ExpiresAt: later})
	stands := func(receipt *chataudience.Receipt) bool {
		t.Helper()
		got, err := chataudience.CaptureTrusted(t.Context(), r.db, r.a.ChatID, r.a.HumanUserID, receipt)
		if err != nil {
			t.Fatal(err)
		}
		return got != nil
	}
	mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='elsewhere'`)
	if stands(session) || !stands(token) {
		t.Errorf("after the sign-out: session %t, token %t", stands(session), stands(token))
	}
	mustExec(t, r.db, `UPDATE cli_tokens SET revoked_at='2027-01-01T00:00:00Z' WHERE id='other-token'`)
	if stands(token) {
		t.Error("the revoked token still stands")
	}
	// Given back, neither revives what was started before.
	mustExec(t, r.db, `UPDATE user_sessions SET revoked_at=NULL WHERE id='elsewhere'`)
	mustExec(t, r.db, `UPDATE cli_tokens SET revoked_at=NULL WHERE id='other-token'`)
	if stands(session) || stands(token) {
		t.Errorf("revived: session %t, token %t", stands(session), stands(token))
	}
}

// An agent in a shared document: its own sign-out is a definite loss of access,
// another device's only makes everything open be checked again.
func TestSignOutInASharedDocument(t *testing.T) {
	for session, want := range map[string]collaborationAgentDecisionKind{"elsewhere": collaborationAgentAllowed, "original-session": collaborationAgentCanonicalPermissionChanged} {
		t.Run(session, func(t *testing.T) {
			x, captured := captureCollaborationAgentDecisionFixture(t)
			db := x.f.rig.db
			mustExec(t, db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('elsewhere',?,'2099-01-01T00:00:00Z')`, x.f.a.HumanUserID)
			revision := func() (n int) {
				if err := db.QueryRow(`SELECT authority_revision FROM workspaces WHERE id=?`, x.f.a.WorkspaceID).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := revision()
			mustExec(t, db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id=?`, session)
			if revision() == before {
				t.Error("what is open is not checked again")
			}
			checkCollaborationAgentDecision(t, x, captured, x.key, want)
		})
	}
}

// An agent started with a command line token works until that token is revoked.
func TestRevokedTokenEndsOnlyItsOwnAgent(t *testing.T) {
	for revoked, ends := range map[string]bool{"other-token": false, "this-token": true} {
		t.Run(revoked, func(t *testing.T) {
			f := newArtifactPrincipalFixture(t)
			for id, bearer := range map[string]string{"this-token": "crewship_cli_synthetic-this", "other-token": "crewship_cli_synthetic-other"} {
				mustExec(t, f.rig.db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,scopes) VALUES(?,?,?,?,'STANDARD','["*"]')`, id, f.a.HumanUserID, id, hashStandard(bearer))
			}
			source, err := captureOriginalHumanCredential(t.Context(), f.rig.db, &AuthUser{ID: f.a.HumanUserID, TokenID: "this-token"}, AuthKindCLIToken, "crewship_cli_synthetic-this")
			if err != nil {
				t.Fatal(err)
			}
			f.receipt, err = NewInternalHandler(f.rig.db, "synthetic-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, f.a.HumanUserID, nil, source)
			if err != nil || f.receipt == nil {
				t.Fatal(f.receipt, err)
			}
			f.admit(t)
			if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); err != nil {
				t.Fatal("before:", err)
			}
			mustExec(t, f.rig.db, `UPDATE cli_tokens SET revoked_at='2027-01-01T00:00:00Z' WHERE id=?`, revoked)
			if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); (err != nil) != ends {
				t.Errorf("after: %v", err)
			}
		})
	}
}

// A new password ends everything the person started, also from the browser that
// changes it and with a command line token that keeps working.
func TestPasswordChangeEndsAllWork(t *testing.T) {
	for name, tc := range map[string]struct{ kind, id, without string }{
		"from another browser":                     {AuthKindSession, "another", ""},
		"from this browser":                        {AuthKindSession, "this", ""},
		"from this browser, the only one":          {AuthKindSession, "this", "DELETE FROM user_sessions WHERE id!='this'"},
		"with a token":                             {AuthKindCLIToken, "token", ""},
		"with a token, no other browser signed in": {AuthKindCLIToken, "token", "DELETE FROM user_sessions WHERE id!='this'"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newArtifactPrincipalFixture(t)
			db, bearer := f.rig.db, ""
			hash, err := bcrypt.GenerateFromPassword([]byte("oldpassword1"), bcrypt.MinCost)
			if err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, `UPDATE users SET email='me@example.com',hashed_password=? WHERE id=?`, string(hash), f.a.HumanUserID)
			later := time.Now().Add(time.Hour).UTC()
			for _, id := range []string{"this", "another"} {
				mustExec(t, db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES(?,?,?)`, id, f.a.HumanUserID, later.Format(time.RFC3339))
			}
			mustExec(t, db, `INSERT INTO cli_tokens(id,user_id,name,token_hash,tier,scopes) VALUES('token',?,'t',?,'STANDARD','["*"]')`, f.a.HumanUserID, hashStandard("crewship_cli_synthetic-password"))
			if tc.without != "" {
				mustExec(t, db, tc.without)
			}
			user := &AuthUser{ID: f.a.HumanUserID, CredentialExpiresAt: later, SessionID: tc.id}
			if tc.kind == AuthKindCLIToken {
				user, bearer = &AuthUser{ID: f.a.HumanUserID, TokenID: tc.id}, "crewship_cli_synthetic-password"
			}
			source, err := captureOriginalHumanCredential(t.Context(), db, user, tc.kind, bearer)
			if err != nil {
				t.Fatal(err)
			}
			f.receipt, err = NewInternalHandler(db, "synthetic-master", newTestLogger()).originalHumanChatReceipt(t.Context(), f.a.ChatID, f.a.HumanUserID, nil, source)
			if err != nil || f.receipt == nil {
				t.Fatal(f.receipt, err)
			}
			f.admit(t)
			if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); err != nil {
				t.Fatal("before:", err)
			}
			w := httptest.NewRecorder()
			NewUserProfileHandler(db, newTestLogger(), sessions.NewDBStore(db)).ChangePassword(w, selfReq(t, "POST", "/api/v1/users/me/password",
				map[string]string{"current_password": "oldpassword1", "new_password": "brandnew123"}, f.a.HumanUserID, "this"))
			if w.Code != 200 {
				t.Fatalf("change: %d %s", w.Code, w.Body)
			}
			if err := f.pages.checkArtifactRunPrincipal(t.Context(), &f.a); err == nil {
				t.Error("the agent goes on after the password change")
			}
		})
	}
}
