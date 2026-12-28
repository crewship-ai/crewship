package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"golang.org/x/oauth2"

	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/mailer"
)

// failingMail reports what it was asked to send and does not send it.
type failingMail struct{ mailbox }

func (m failingMail) Send(ctx context.Context, msg mailer.Message) error {
	_ = m.mailbox.Send(ctx, msg)
	return errors.New("synthetic mail failure")
}

type lockedBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) text() string {
	b.Lock()
	defer b.Unlock()
	return b.String()
}

// The log of the server never holds a code or a setup link, also when the mail
// fails and the failure is logged.
func TestInvitation_CodeIsNotInTheServerLog(t *testing.T) {
	h, admin, first := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	box := failingMail{make(mailbox, 1)}
	var log lockedBuffer
	h.mail, h.logger = box, slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))

	if rr := provisionReq(t, h, owner, other, "OWNER", `{"email":"invited@example.com"}`); rr.Code != http.StatusAccepted {
		t.Fatalf("invite: %d %s", rr.Code, rr.Body.String())
	}
	code := regexp.MustCompile(`wi1_[0-9a-f]{64}`).FindString((<-box.mailbox).Text)
	if code == "" {
		t.Fatal("no code in the mail")
	}
	drainBackgroundWork(t)
	link := setupToken(t, decodeProvision(t, provisionReq(t, h, admin, first, "OWNER", `{"email":"second@example.com"}`)).SetupURL)
	got := log.text()
	if !strings.Contains(got, "synthetic mail failure") {
		t.Fatalf("the failure was not logged: %q", got)
	}
	if strings.Contains(got, code) || strings.Contains(got, link) {
		t.Error("the log lets its reader in")
	}
}

// With open registration anybody can take an address. Without the mailed code
// they get nothing of what waits for it.
func TestInvitation_OpenSignupWithoutTheCodeGivesNoRights(t *testing.T) {
	h, _, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	box := make(mailbox, 1)
	h.mail = box
	var invited provisionInvited
	if err := json.Unmarshal(provisionReq(t, h, owner, other, "OWNER", `{"email":"invited@example.com","role":"ADMIN","confirm_admin":true}`).Body.Bytes(), &invited); err != nil {
		t.Fatal(err)
	}
	<-box

	rr := httptest.NewRecorder()
	NewAuthHandler(h.db, newTestLogger(), nil, nil, true).Signup(rr, httptest.NewRequest(http.MethodPost, "/api/v1/auth/signup",
		strings.NewReader(`{"full_name":"Somebody Else","email":"invited@example.com","password":"chosen-by-somebody"}`)))
	var user string
	if err := h.db.QueryRow(`SELECT id FROM users WHERE email='invited@example.com'`).Scan(&user); err != nil {
		t.Fatalf("signup: %d %s %v", rr.Code, rr.Body.String(), err)
	}
	if list, err := openInvitations(t.Context(), h.db, user); err != nil || len(list) != 0 {
		t.Errorf("the invitation is offered without the code: %v %v", list, err)
	}
	if rr := acceptInvitationAs(t, h, user, `{"invitation_id":"`+invited.InvitationID+`"}`); rr.Code != http.StatusNotFound {
		t.Errorf("accepted without the code: %d", rr.Code)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE workspace_id=? AND user_id=?`, other, user); n != 0 {
		t.Error("a member of the workspace by signing up")
	}
}

// A person suspended after the invitation accepts it neither by code nor by id.
func TestInvitation_ASuspendedPersonCannotAccept(t *testing.T) {
	h, admin, _ := provisionRig(t)
	owner, other := secondWorkspace(t, h)
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('used','used@example.com','synthetic-hash')`)
	var invited provisionInvited
	if err := json.Unmarshal(provisionReq(t, h, owner, other, "OWNER", `{"email":"used@example.com"}`).Body.Bytes(), &invited); err != nil {
		t.Fatal(err)
	}
	if rr, _ := approveInvitation(t, h, admin, invited.InvitationID, `{"workspace_id":"`+other+`","email":"used@example.com","role":"MEMBER"}`); rr.Code != http.StatusOK {
		t.Fatalf("approve: %d", rr.Code)
	}
	byID, byCode := `{"invitation_id":"`+invited.InvitationID+`"}`, ""
	execOrFatal(t, h.db, `UPDATE users SET suspended_at='2026-12-27T00:00:00Z' WHERE id='used'`)
	if rr := acceptInvitationAs(t, h, "used", byID); rr.Code != http.StatusNotFound {
		t.Errorf("by id: %d", rr.Code)
	}
	byCode = `{"token":"` + mailedInvitationCode(t, h.db, invited.InvitationID) + `"}`
	if rr := acceptInvitationAs(t, h, "used", byCode); rr.Code != http.StatusNotFound {
		t.Errorf("by code: %d", rr.Code)
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM workspace_members WHERE workspace_id=? AND user_id='used'`, other); n != 0 {
		t.Fatal("a suspended person became a member")
	}
	execOrFatal(t, h.db, `UPDATE users SET suspended_at=NULL WHERE id='used'`)
	if rr := acceptInvitationAs(t, h, "used", byCode); rr.Code != http.StatusOK {
		t.Errorf("the same request after the suspension: %d", rr.Code)
	}
}

// Google proves who reads the address. It does not join an account whose
// password somebody chose without proving that, or both would be let in.
func TestGoogleDoesNotJoinAnAccountOfAnUnprovenAddress(t *testing.T) {
	h, _, _ := provisionRig(t)
	g := NewGoogleAuthHandler(h.db, newTestLogger(), nil, sessions.NewDBStore(h.db), "id", "secret", "https://crewship.example.com")
	execOrFatal(t, h.db, `INSERT INTO users(id,email,hashed_password) VALUES('waiting','waiting@example.com','chosen-by-somebody')`)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	sign := func(verified bool) error {
		_, err := g.findOrCreateUser(req, googleUserInfo{Sub: "sub-waiting", Email: "Waiting@example.com", EmailVerified: verified}, &oauth2.Token{AccessToken: "at"})
		return err
	}
	for _, verified := range []bool{false, true} {
		if err := sign(verified); !errors.Is(err, errGoogleAddressTaken) {
			t.Errorf("verified %v: %v", verified, err)
		}
	}
	if n := invitationCount(t, h.db, `SELECT COUNT(*) FROM accounts`); n != 0 {
		t.Fatal("a Google sign-in was joined")
	}
	execOrFatal(t, h.db, `UPDATE users SET email_verified='2026-12-27T00:00:00Z' WHERE id='waiting'`)
	if err := sign(true); err != nil {
		t.Errorf("a proven address: %v", err)
	}
}
