package api

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Only the code that was sent opens an invitation, never what is stored for it.
func TestStoredInvitationCodeIsNoProof(t *testing.T) {
	for name, c := range map[string]struct {
		stored, sent string
		open         bool
	}{
		"control":           {invitationTokenHash("wi1_" + strings.Repeat("a", 64)), "wi1_" + strings.Repeat("a", 64), true},
		"upgrade":           {"revoked:upgrade:inv", "revoked:upgrade:inv", false},
		"restore":           {"revoked:restore:inv", "revoked:restore:inv", false},
		"manual, unexpired": {"revoked:abc", "revoked:abc", false},
		"upper case":        {"REVOKED:upgrade:inv", "REVOKED:upgrade:inv", false},
		"digest itself":     {invitationTokenHash("wi1_x"), invitationTokenHash("wi1_x"), false},
		"digest upper case": {"SHA256:v1:abc", "SHA256:v1:abc", false},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			inviter, workspace := seedInviter(t, db)
			execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('u','u@example.test')`)
			seedInvitation(t, db, "inv", workspace, inviter, "u@example.test", "ADMIN", time.Now().Add(time.Hour), nil)
			execOrFatal(t, db, `UPDATE workspace_invitations SET token=?`, c.stored)
			body, _ := json.Marshal(map[string]string{"token": c.sent})
			req := requestWithUser("POST", "/api/v1/auth/invitation/accept", "u", "")
			req.Body = io.NopCloser(strings.NewReader(string(body)))
			rr := httptest.NewRecorder()
			NewAuthHandler(db, newTestLogger(), newTestJWTValidator(t), nil, true).AcceptInvitation(rr, req)
			var role string
			_ = db.QueryRow(`SELECT role FROM workspace_members WHERE user_id='u'`).Scan(&role)
			if (role != "") != c.open {
				t.Errorf("opened = %v, want %v", role != "", c.open)
			}
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`INSERT INTO users(id,email) VALUES('s','s@example.test'); UPDATE workspace_invitations SET email='s@example.test',accepted_at=NULL`); err != nil {
				t.Fatal(err)
			}
			n, err := redeemPendingInvitations(t.Context(), tx, "s", "s@example.test", c.sent, time.Now().UTC().Format(time.RFC3339))
			if err != nil || (n != 0) != c.open {
				t.Errorf("signup opened = %v, want %v, error %v", n != 0, c.open, err)
			}
		})
	}
}
