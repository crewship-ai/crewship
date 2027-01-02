package groupchat

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
)

// A request in a channel ends with the sign-in or token it was sent with, and
// with no other.
func TestChannelRequestEndsWithItsOwnSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		kind, query string
		ends        bool
	}{
		"its browser signs out":     {"session", `UPDATE user_sessions SET revoked_at='2027-01-01' WHERE id='mine'`, true},
		"another browser signs out": {"session", `UPDATE user_sessions SET revoked_at='2027-01-01' WHERE id='other'`, false},
		"signs in again in it":      {"session", `UPDATE user_sessions SET revoked_at='2027-01-01',revoked_reason='new_sign_in',replaced_by='other' WHERE id='mine'`, false},
		"someone else in it":        {"session", `UPDATE user_sessions SET revoked_at='2027-01-01',revoked_reason='new_sign_in' WHERE id='mine'`, true},
		"its token is revoked":      {"cli_token", `UPDATE cli_tokens SET revoked_at='2027-01-01' WHERE id='mine'`, true},
		"another token is revoked":  {"cli_token", `UPDATE cli_tokens SET revoked_at='2027-01-01' WHERE id='other'`, false},
		// Stored before that was recorded: any sign-out since then ends it.
		"older, another browser signs out":  {"", `UPDATE user_sessions SET revoked_at='2999-01-01T00:00:00Z' WHERE id='other'`, true},
		"older, a token is revoked":         {"", `UPDATE cli_tokens SET revoked_at='2999-01-01 00:00:00' WHERE id='other'`, true},
		"older, signed out the same second": {"", `UPDATE user_sessions SET revoked_at=(SELECT created_at FROM workspace_conversation_agent_jobs ORDER BY created_at DESC LIMIT 1) WHERE id='other'`, true},
		"older, unreadable time":            {"", `UPDATE user_sessions SET revoked_at='soon' WHERE id='other'`, true},
		"older, signed out before it":       {"", `UPDATE user_sessions SET revoked_at='2020-01-01T00:00:00Z' WHERE id='other'`, false},
		"older, someone else signs out":     {"", `UPDATE user_sessions SET revoked_at='2999-01-01T00:00:00Z',user_id='u1' WHERE id='other'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, conversation, _ := seedInboxJob(t)
			for _, query := range []string{
				`INSERT INTO user_sessions(id,user_id) VALUES('mine','u0'),('other','u0')`,
				`INSERT INTO cli_tokens(id,user_id) VALUES('mine','u0'),('other','u0')`,
				`UPDATE users SET authority_revision=1 WHERE id='u0'`,
			} {
				if _, err := db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if tc.kind != "" {
				ctx = auth.WithOriginalCredential(ctx, auth.OriginalCredential{UserID: "u0", Kind: tc.kind, ID: "mine", ExpiresAt: "2099-01-01T00:00:00Z", Binding: "sha256:" + strings.Repeat("a", 64), UserAuthorityRevision: "1"})
			}
			message, _, err := s.Send(ctx, "w", "u0", conversation, SendInput{ClientID: "signed", Content: "go on", MentionedAgentIDs: []string{"target"}})
			if err != nil {
				t.Fatal(err)
			}
			var job string
			if err := db.QueryRow(`SELECT id FROM workspace_conversation_agent_jobs WHERE message_id=?`, message.ID).Scan(&job); err != nil {
				t.Fatal(err)
			}
			if err := ValidateAgentJob(t.Context(), db, job); err != nil {
				t.Fatalf("before: %v", err)
			}
			if _, err := db.Exec(tc.query); err != nil {
				t.Fatal(err)
			}
			if err := ValidateAgentJob(t.Context(), db, job); errors.Is(err, ErrForbidden) != tc.ends || (err != nil) != tc.ends {
				t.Errorf("after: %v", err)
			}
		})
	}
}
