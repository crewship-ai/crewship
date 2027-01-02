package api

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
)

type recordedAsk struct {
	chat, escalation, user, answeredBy, question, answer string
	scoped                                               bool
}

type fakeAskFollowuper struct{ calls []recordedAsk }

func (f *fakeAskFollowuper) AskAnswered(_ context.Context, chatID, escalationID, userID, answeredBy, question, answer string, _ *auth.OriginalCredential, scoped bool) error {
	f.calls = append(f.calls, recordedAsk{chatID, escalationID, userID, answeredBy, question, answer, scoped})
	return nil
}

// An answered ask_person question is handed to the chat once, with the
// question as the card shows it; a replayed answer and a plain question are
// not.
func TestAskPersonAnswerHandsFollowupToChatOnce(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	fake := &fakeAskFollowuper{}
	d.router.SetAskFollowup(fake)
	version := d.get(t).Decision.Source.Version
	if rr := d.answer(version, "choice-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("answer %d %s", rr.Code, rr.Body.String())
	}
	if rr := d.answer(version, "choice-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("replay %d %s", rr.Code, rr.Body.String())
	}
	if len(fake.calls) != 1 {
		t.Fatalf("%d hand-offs, want 1: %+v", len(fake.calls), fake.calls)
	}
	got := fake.calls[0]
	if got.chat != d.f.chat || got.escalation != d.id || got.user != d.f.user || got.question != "Who should call the 12 SME loans?" || got.answer != "Tomáš Krejčí" {
		t.Fatalf("hand-off %+v", got)
	}

}

// A MANAGER answering in the Inbox on a member's private chat is outside the
// chat's audience: the follow-up turn is sent as the chat's owner, with the
// answerer named in the text, so the queued run can resolve the chat.
func TestAskPersonAnswerByOutsiderIsSentAsChatOwner(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	db := d.f.h.db
	execOrFatal(t, db, `UPDATE chats SET visibility = 'private', created_by = ? WHERE id = ?`, d.f.user, d.f.chat)
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES ('mgr-1', 'mgr-1@ex.com', 'Mara Manager')`)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-mgr-1', ?, 'mgr-1', 'MANAGER')`, d.f.workspace)
	if rr := d.answer(d.get(t).Decision.Source.Version, "mgr-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("answer %d %s", rr.Code, rr.Body.String())
	}
	// The same resolution, recorded as the manager's Inbox answer.
	execOrFatal(t, db, `UPDATE escalations SET resolved_by_user_id = 'mgr-1' WHERE id = ?`, d.id)
	fake := &fakeAskFollowuper{}
	d.router.SetAskFollowup(fake)
	d.router.queryHandler.afterAskPersonAnswered(context.Background(), d.f.workspace, d.id, "approve")
	if len(fake.calls) != 1 {
		t.Fatalf("%d hand-offs, want 1", len(fake.calls))
	}
	got := fake.calls[0]
	if got.user != d.f.user {
		t.Fatalf("follow-up sent as %q, want the chat owner %q", got.user, d.f.user)
	}
	if got.answeredBy != "mgr-1" {
		t.Fatalf("answered by %q, want the manager (so the owner's authority is not used)", got.answeredBy)
	}
	if got.answer != "Tomáš Krejčí (answered by Mara Manager)" {
		t.Fatalf("answer %q", got.answer)
	}

	// Nobody in the chat's audience to send as: no hand-off at all.
	execOrFatal(t, db, `DELETE FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, d.f.workspace, d.f.user)
	fake.calls = nil
	d.router.queryHandler.afterAskPersonAnswered(context.Background(), d.f.workspace, d.id, "approve")
	if len(fake.calls) != 0 {
		t.Fatalf("handed off with no author in the chat: %+v", fake.calls)
	}
}

// An answer given with a limited token, even one whose scopes include
// workspace:admin, is handed off as scoped, so the queued follow-up carries
// none of the token's authority. A session or an unrestricted token is not.
func TestAskPersonAnswerWithScopedTokenLendsNoAuthority(t *testing.T) {
	d := newAskPersonRig(t, askPersonTestMetadata)
	if rr := d.answer(d.get(t).Decision.Source.Version, "scoped-key", "Tomáš Krejčí"); rr.Code != 200 {
		t.Fatalf("answer %d %s", rr.Code, rr.Body.String())
	}
	cases := []struct {
		name   string
		scopes stringSet
		scoped bool
	}{
		{"session", nil, false},
		{"unrestricted token", stringSet{"*": {}}, false},
		{"admin-scoped token", stringSet{"workspace:admin": {}, "chats:write": {}}, true},
		{"read-scoped token", stringSet{"chats:read": {}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeAskFollowuper{}
			d.router.SetAskFollowup(fake)
			ctx := context.Background()
			if tc.scopes != nil {
				ctx = context.WithValue(ctx, ctxTokenScopes, tc.scopes)
			}
			d.router.queryHandler.afterAskPersonAnswered(ctx, d.f.workspace, d.id, "approve")
			if len(fake.calls) != 1 {
				t.Fatalf("%d hand-offs, want 1", len(fake.calls))
			}
			if got := fake.calls[0]; got.scoped != tc.scoped || got.user != d.f.user {
				t.Fatalf("hand-off %+v, want scoped=%v", got, tc.scoped)
			}
		})
	}
}

func TestAskPersonPlainQuestionNotHandedOff(t *testing.T) {
	plain := newAskPersonRig(t, "")
	plainFake := &fakeAskFollowuper{}
	plain.router.SetAskFollowup(plainFake)
	if rr := plain.answer(plain.get(t).Decision.Source.Version, "plain-key", "Ask Petr"); rr.Code != 200 {
		t.Fatalf("plain answer %d %s", rr.Code, rr.Body.String())
	}
	if len(plainFake.calls) != 0 {
		t.Fatalf("a plain question was handed off: %+v", plainFake.calls)
	}
}
