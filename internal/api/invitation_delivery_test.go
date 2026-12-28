package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/mailer"
)

// mailedInvitationCode gives an invitation a code the test knows, in place of
// the one that only the mail to the invited person carries.
func mailedInvitationCode(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	raw, err := generateToken()
	if err != nil {
		t.Fatal(err)
	}
	code := "wi1_" + raw
	res, err := db.Exec(`UPDATE workspace_invitations SET token=? WHERE id=? AND token LIKE 'sha256:v1:%'`, invitationTokenHash(code), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("invitation %s has no code to replace", id)
	}
	return code
}

type mailbox chan mailer.Message

func (m mailbox) Configured() bool { return true }
func (m mailbox) Send(_ context.Context, msg mailer.Message) error {
	m <- msg
	return nil
}

// secondWorkspace is a workspace of somebody who does not administer the
// instance: the first one, made by the rig, names its owner for that.
func secondWorkspace(t *testing.T, h *WorkspaceHandler) (owner, workspace string) {
	t.Helper()
	owner, workspace = "u-other-owner", "ws-other"
	execOrFatal(t, h.db, `INSERT INTO users(id,email,full_name,hashed_password) VALUES(?,'other-owner@example.com','Other Owner','synthetic-hash')`, owner)
	execOrFatal(t, h.db, `INSERT INTO workspaces(id,name,slug,created_at) VALUES(?,'Other','other','2099-01-01T00:00:00Z')`, workspace)
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-other',?,?,'OWNER')`, workspace, owner)
	return owner, workspace
}

func invitationCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func acceptInvitationAs(t *testing.T, h *WorkspaceHandler, userID, body string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/invitation/accept", strings.NewReader(body))
	NewAuthHandler(h.db, newTestLogger(), nil, nil, false).AcceptInvitation(rr, req.WithContext(context.WithValue(req.Context(), ctxUser, &AuthUser{ID: userID})))
	return rr
}

func setupToken(t *testing.T, link string) string {
	t.Helper()
	_, token, ok := strings.Cut(link, "token=")
	if !ok || token == "" {
		t.Fatalf("no setup link: %q", link)
	}
	return token
}

func redeemSetup(t *testing.T, h *WorkspaceHandler, token string) int {
	t.Helper()
	rr := httptest.NewRecorder()
	NewRecoveryHandler(h.db, newTestLogger(), &stubMailer{}, sessions.NewDBStore(h.db)).Reset(rr, httptest.NewRequest(http.MethodPost, "/api/v1/auth/reset",
		strings.NewReader(`{"token":"`+token+`","new_password":"chosen-by-somebody"}`)))
	return rr.Code
}

// Whoever runs a workspace never gets a way into an account, whichever
// workspace was first, and never disturbs what another one has arranged.
func TestProvision_WorkspaceOwnerNeverGetsIntoAnAccount(t *testing.T) {
	for _, account := range []string{"unknown", "waiting", "active"} {
		t.Run(account, func(t *testing.T) {
			h, admin, first := provisionRig(t)
			owner, other := secondWorkspace(t, h)
			var link string
			switch account {
			case "waiting":
				link = decodeProvision(t, provisionReq(t, h, admin, first, "OWNER", `{"email":"victim@example.com","role":"ADMIN"}`)).SetupURL
			case "active":
				execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('victim','victim@example.com','synthetic-hash')`)
			}
			accounts, tokens := invitationCount(t, h.db, `SELECT COUNT(*) FROM users`), invitationCount(t, h.db, `SELECT COUNT(*) FROM verification_tokens`)

			rr := provisionReq(t, h, owner, other, "OWNER", `{"email":"victim@example.com","role":"MEMBER"}`)
			if rr.Code != http.StatusAccepted {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
			}
			for _, leak := range []string{"wi1_", "setup_url", "token", "created_user", "user_id"} {
				if strings.Contains(rr.Body.String(), leak) {
					t.Errorf("answer contains %q: %s", leak, rr.Body.String())
				}
			}
			if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE workspace_id=?`, other); n != 1 {
				t.Errorf("members of the workspace = %d, want only its owner", n)
			}
			if a, k := invitationCount(t, h.db, `SELECT COUNT(*) FROM users`), invitationCount(t, h.db, `SELECT COUNT(*) FROM verification_tokens`); a != accounts || k != tokens {
				t.Errorf("accounts %d to %d, links %d to %d", accounts, a, tokens, k)
			}
			if link != "" {
				if code := redeemSetup(t, h, setupToken(t, link)); code != http.StatusOK {
					t.Errorf("the link of the first workspace stopped working: %d", code)
				}
			}
		})
	}
}

// The three answers above are the same but for the invitation's own id, date
// and address, so they do not tell who has an account.
func TestProvision_AnswerDoesNotTellWhoHasAnAccount(t *testing.T) {
	h, _, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('known','known@example.com','synthetic-hash')`)
	seen := map[string]string{}
	for _, email := range []string{"known@example.com", "nobody@example.com"} {
		for _, body := range []string{`{"email":"` + email + `"}`, `{"email":"` + email + `","create_only":true}`} {
			rr := provisionReq(t, h, owner, other, "OWNER", body)
			var out map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			for _, own := range []string{"invitation_id", "expires_at", "email"} {
				delete(out, own)
			}
			rest, _ := json.Marshal(out)
			seen[email] += http.StatusText(rr.Code) + string(rest)
		}
	}
	if seen["known@example.com"] != seen["nobody@example.com"] {
		t.Errorf("answers differ:\n%s\n%s", seen["known@example.com"], seen["nobody@example.com"])
	}
}

func TestInvitation_AdminRoleNeedsConfirmation(t *testing.T) {
	h, _, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	rr := provisionReq(t, h, owner, other, "OWNER", `{"email":"boss@example.com","role":"ADMIN"}`)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "admin_confirmation_required") {
		t.Fatalf("unconfirmed: %d %s", rr.Code, rr.Body.String())
	}
	if rr = provisionReq(t, h, owner, other, "OWNER", `{"email":"boss@example.com","role":"ADMIN","confirm_admin":true}`); rr.Code != http.StatusAccepted {
		t.Fatalf("confirmed: %d %s", rr.Code, rr.Body.String())
	}
}

// With mail the code reaches the invited address and nobody else.
func TestInvitation_CodeGoesOnlyToTheInvitedAddress(t *testing.T) {
	h, _, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	box := make(mailbox, 1)
	h.mail = box
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('invited','invited@example.com','synthetic-hash'),('stranger','stranger@example.com','synthetic-hash')`)

	rr := provisionReq(t, h, owner, other, "OWNER", `{"email":"invited@example.com","role":"MANAGER"}`)
	if rr.Code != http.StatusAccepted || !strings.Contains(rr.Body.String(), `"delivery":"email"`) || strings.Contains(rr.Body.String(), "wi1_") {
		t.Fatalf("answer: %d %s", rr.Code, rr.Body.String())
	}
	mail := <-box
	if mail.To != "invited@example.com" || !strings.Contains(mail.Text, "Manager") || !strings.Contains(mail.Text, `"Other"`) {
		t.Fatalf("mail: %+v", mail)
	}
	_, rest, ok := strings.Cut(mail.Text, "https://crewship.example.com/join#invitation_token=")
	if !ok {
		t.Fatalf("no link in the mail: %s", mail.Text)
	}
	code, _, _ := strings.Cut(rest, "\n")
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM journal_entries WHERE instr(payload,?)>0 OR instr(summary,?)>0`, code, code); n != 0 {
		t.Error("the code is in the journal")
	}

	body := `{"token":"` + code + `"}`
	if rr := acceptInvitationAs(t, h, "stranger", body); rr.Code != http.StatusNotFound {
		t.Errorf("another account accepted: %d", rr.Code)
	}
	if rr := acceptInvitationAs(t, h, owner, body); rr.Code != http.StatusNotFound {
		t.Errorf("the issuer accepted: %d", rr.Code)
	}
	if rr := acceptInvitationAs(t, h, "invited", body); rr.Code != http.StatusOK {
		t.Fatalf("the invited person: %d %s", rr.Code, rr.Body.String())
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE workspace_id=? AND user_id='invited' AND role='MANAGER'`, other); n != 1 {
		t.Error("not a member after accepting")
	}
}

func approveInvitation(t *testing.T, h *WorkspaceHandler, admin, id, body string) (*httptest.ResponseRecorder, approveInvitationResponse) {
	t.Helper()
	inst := NewInstanceAdminHandler(h.db, newTestLogger(), sessions.NewDBStore(h.db), nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.SetPathValue("invitationId", id)
	rr := httptest.NewRecorder()
	inst.ApproveInvitation(rr, req.WithContext(context.WithValue(req.Context(), ctxUser, &AuthUser{ID: admin})))
	var out approveInvitationResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr, out
}

// Without mail the invitation waits for an instance administrator, and the
// person still joins only by accepting it themselves.
func TestInvitation_WithoutMailWaitsForAnInstanceAdministrator(t *testing.T) {
	h, admin, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	rr := provisionReq(t, h, owner, other, "OWNER", `{"email":"new@example.com","role":"MEMBER"}`)
	var invited provisionInvited
	if err := json.Unmarshal(rr.Body.Bytes(), &invited); err != nil || invited.Delivery != invitationByAdministrator || len(invited.Contacts) == 0 {
		t.Fatalf("answer: %s", rr.Body.String())
	}
	id := invited.InvitationID
	good := `{"workspace_id":"` + other + `","email":"new@example.com","role":"MEMBER"}`

	// An account of that address made by somebody else gets nothing yet.
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('squatter','new@example.com','synthetic-hash')`)
	if rr := acceptInvitationAs(t, h, "squatter", `{"invitation_id":"`+id+`"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("accepted before the approval: %d", rr.Code)
	}
	if list, err := openInvitations(t.Context(), h.db, "squatter"); err != nil || len(list) != 0 {
		t.Fatalf("listed before the approval: %v %v", list, err)
	}
	execOrFatal(t, h.db, `DELETE FROM users WHERE id='squatter'`)

	for _, changed := range []string{
		`{"workspace_id":"` + other + `","email":"new@example.com","role":"ADMIN"}`,
		`{"workspace_id":"` + other + `","email":"else@example.com","role":"MEMBER"}`,
		`{"workspace_id":"ws-none","email":"new@example.com","role":"MEMBER"}`,
	} {
		if rr, _ := approveInvitation(t, h, admin, id, changed); rr.Code != http.StatusConflict {
			t.Errorf("approved %s: %d", changed, rr.Code)
		}
	}
	rr, approved := approveInvitation(t, h, admin, id, good)
	if rr.Code != http.StatusOK || approved.SetupURL == "" {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE user_id=?`, approved.UserID); n != 0 {
		t.Fatal("approval alone made them a member")
	}
	if code := redeemSetup(t, h, setupToken(t, approved.SetupURL)); code != http.StatusOK {
		t.Fatalf("setup: %d", code)
	}
	list, err := openInvitations(t.Context(), h.db, approved.UserID)
	if err != nil || len(list) != 1 || list[0].ID != id || list[0].WorkspaceName != "Other" {
		t.Fatalf("own invitations: %v %v", list, err)
	}
	for i := 0; i < 2; i++ { // a repeated request gets the same answer
		if rr := acceptInvitationAs(t, h, approved.UserID, `{"invitation_id":"`+id+`"}`); rr.Code != http.StatusOK {
			t.Fatalf("accept %d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE user_id=? AND workspace_id=? AND role='MEMBER'`, approved.UserID, other); n != 1 {
		t.Fatal("not a member after accepting")
	}
}

// An approval never touches the sign-in of an account somebody uses.
func TestInvitation_ApprovalGivesNoLinkToAUsedAccount(t *testing.T) {
	h, admin, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('used','used@example.com','synthetic-hash')`)
	var invited provisionInvited
	_ = json.Unmarshal(provisionReq(t, h, owner, other, "OWNER", `{"email":"used@example.com"}`).Body.Bytes(), &invited)
	rr, out := approveInvitation(t, h, admin, invited.InvitationID, `{"workspace_id":"`+other+`","email":"used@example.com","role":"MEMBER"}`)
	if rr.Code != http.StatusOK || out.SetupURL != "" || out.UserID != "used" {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	if rr := acceptInvitationAs(t, h, "used", `{"invitation_id":"`+invited.InvitationID+`"}`); rr.Code != http.StatusOK {
		t.Fatalf("accept: %d", rr.Code)
	}
}

// Sending an invitation again asks for a new approval.
func TestInvitation_ReissueEndsTheApproval(t *testing.T) {
	h, admin, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('used','used@example.com','synthetic-hash')`)
	var invited provisionInvited
	_ = json.Unmarshal(provisionReq(t, h, owner, other, "OWNER", `{"email":"used@example.com"}`).Body.Bytes(), &invited)
	if rr, _ := approveInvitation(t, h, admin, invited.InvitationID, `{"workspace_id":"`+other+`","email":"used@example.com","role":"MEMBER"}`); rr.Code != http.StatusOK {
		t.Fatal(rr.Code)
	}
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", nil), owner, other, "OWNER")
	req.SetPathValue("invitationId", invited.InvitationID)
	rr := httptest.NewRecorder()
	h.ReissueInvitation(rr, req)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "wi1_") {
		t.Fatalf("reissue: %d %s", rr.Code, rr.Body.String())
	}
	if rr := acceptInvitationAs(t, h, "used", `{"invitation_id":"`+invited.InvitationID+`"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("the old approval still counts: %d", rr.Code)
	}
}

// The list has no workspace to be scoped by: whoever asks gets the approved
// invitations for their own address, whatever they name or administer.
func TestInvitation_ListHoldsOnlyTheCallersOwn(t *testing.T) {
	f := newInstanceFixture(t)
	seedInstanceUser(t, f.db, "invited", "invited@ex.com", "", "")
	seedInstanceUser(t, f.db, "stranger", "stranger@ex.com", "", "")
	for _, row := range [][]any{
		{"mine", "Invited@ex.com", "pending:mine", "2026-01-01T00:00:00Z", "2999-01-01T00:00:00Z"},
		{"unapproved", "invited@ex.com", "pending:unapproved", nil, "2999-01-01T00:00:00Z"},
		{"revoked", "invited@ex.com", "revoked:one", "2026-01-01T00:00:00Z", "2999-01-01T00:00:00Z"},
		{"expired", "invited@ex.com", "pending:expired", "2026-01-01T00:00:00Z", "2020-01-01T00:00:00Z"},
	} {
		mustExec(t, f.db, `INSERT INTO workspace_invitations(id,workspace_id,email,role,invited_by,token,approved_at,expires_at) VALUES(?1,'ws-new',?2,'MEMBER','carol',?3,?4,?5)`, row...)
	}
	list := func(token string) string {
		t.Helper()
		rr := f.do(token, http.MethodGet, "/api/v1/auth/invitations?workspace_id=ws-new&user_id=invited", "")
		var got []openInvitation
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil {
			t.Fatalf("list: %d %s", rr.Code, rr.Body)
		}
		ids := []string{}
		for _, one := range got {
			ids = append(ids, one.ID)
		}
		return strings.Join(ids, ",")
	}
	invited := mintTokenFor(t, f.db, "invited", "invitelistinvited00000000000")
	if got := list(invited); got != "mine" {
		t.Errorf("own invitations: %q", got)
	}
	for name, token := range map[string]string{
		"stranger":                    mintTokenFor(t, f.db, "stranger", "inviteliststranger0000000000"),
		"owner of the workspace":      mintTokenFor(t, f.db, "carol", "invitelistowner0000000000000"),
		"administrator of the server": f.boss,
	} {
		if got := list(token); got != "" {
			t.Errorf("%s sees %q", name, got)
		}
	}
	mustExec(t, f.db, `UPDATE users SET suspended_at='2026-01-02T00:00:00Z' WHERE id='invited'`)
	if rr := f.do(invited, http.MethodGet, "/api/v1/auth/invitations", ""); rr.Code != http.StatusUnauthorized {
		t.Errorf("suspended: %d %s", rr.Code, rr.Body)
	}
}

func TestRevokedInvitationCannotBeRedeemed(t *testing.T) {
	h, admin, _ := provisionRig(t)
	owner, ws := secondWorkspace(t, h)
	execOrFatal(t, h.db, `INSERT INTO users(id,email) VALUES('invited','invited@example.com')`)
	const marker = "revoked:upgrade:old"
	execOrFatal(t, h.db, `INSERT INTO workspace_invitations(id, workspace_id, email, role, invited_by, token, expires_at, approved_at)
		VALUES('old',?,'invited@example.com','MEMBER',?,?,'2099-01-01T00:00:00Z','2026-01-01')`, ws, owner, marker)
	if validInvitationProof(marker) || validInvitationProof("REVOKED:old") {
		t.Error("accepted a revocation marker as proof")
	}
	if rr, _ := approveInvitation(t, h, admin, "old", `{"workspace_id":"`+ws+`","email":"invited@example.com","role":"MEMBER"}`); rr.Code != http.StatusConflict {
		t.Fatalf("approve returned %d", rr.Code)
	}
	for _, body := range []string{`{"invitation_id":"old"}`, `{"token":"` + marker + `"}`} {
		if rr := acceptInvitationAs(t, h, "invited", body); rr.Code != http.StatusBadRequest && rr.Code != http.StatusNotFound {
			t.Errorf("accept returned %d", rr.Code)
		}
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	n, err := redeemInvitations(t.Context(), tx, "invited", "invited@example.com", marker, marker, "2026-01-01")
	if err != nil || n != 0 {
		t.Fatalf("revoked row matched: %d, %v", n, err)
	}
	var members int
	if err := tx.QueryRow("SELECT count(*) FROM workspace_members WHERE user_id='invited'").Scan(&members); err != nil || members != 0 {
		t.Fatalf("memberships: %d, %v", members, err)
	}
}
