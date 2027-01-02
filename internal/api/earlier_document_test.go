package api

import (
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/work"
)

type laterMessage struct {
	waited, elsewhere bool
	// ends: the access token ends this long after the run started.
	ends time.Duration
}

var laterMessages = map[string]laterMessage{
	"at once":                            {},
	"after the access token":             {waited: true},
	"signed out elsewhere":               {elsewhere: true},
	"signed out elsewhere, then the end": {waited: true, elsewhere: true},
	"the access token ends at work":      {ends: 4 * time.Second},
}

// start makes a document for the person's first message and admits the run of
// the next one, later-run, in the same chat.
func (m laterMessage) start(t *testing.T, app string, setup func(*craftCreateRig)) (*craftCreateRig, string) {
	t.Helper()
	r := newCraftCreateRig(t, func(f *artifactPrincipalFixture) { working(t, f) })
	if setup != nil {
		setup(r)
	}
	page := r.create(t, app, "Ceník", "", "first").PageID
	if err := work.NewStore(r.db).FinishHostChat(t.Context(), r.a.RunID, work.HostChatResult{Status: "FAILED"}); err != nil {
		t.Fatal(err)
	}
	if m.elsewhere {
		mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('elsewhere',?,?)`, r.a.HumanUserID, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='elsewhere'`)
	}
	source, err := captureOriginalHumanCredential(t.Context(), r.db, &AuthUser{ID: r.a.HumanUserID, SessionID: "original-session", CredentialExpiresAt: time.Now().Add(time.Minute)}, AuthKindSession, "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewInternalHandler(r.db, "synthetic-chatrun-master", newTestLogger())
	if r.f.receipt, err = h.originalHumanChatReceipt(t.Context(), r.a.ChatID, r.a.HumanUserID, nil, source); err != nil || r.f.receipt == nil {
		t.Fatalf("receipt: %v", err)
	}
	if m.waited {
		waited(t)(r.f)
	}
	if m.ends > 0 {
		r.f.receipt.SourceCredentialExpiresAt = time.Now().Add(m.ends).UTC().Format(time.RFC3339Nano)
	}
	r.next(t, "later-run", "later-message")
	return r, page
}

// outlive waits until the access token of the later message has ended.
func (m laterMessage) outlive(t *testing.T, r *craftCreateRig) {
	t.Helper()
	if m.ends == 0 {
		return
	}
	ends, err := time.Parse(time.RFC3339Nano, r.f.receipt.SourceCredentialExpiresAt)
	if err != nil || !time.Now().Before(ends) {
		t.Fatalf("the access token ended before the work began: %v", err)
	}
	time.Sleep(time.Until(ends) + 50*time.Millisecond)
}

// A document made for the person's earlier message is found and changed by the
// run of a later one, whatever became of the sign-in meanwhile.
func TestLaterMessageChangesAnEarlierDocument(t *testing.T) {
	for name, tc := range laterMessages {
		t.Run(name, func(t *testing.T) {
			r, page := tc.start(t, "word", nil)
			listed := r.tools("later-run", map[string]any{"op": "documents"})
			if !strings.Contains(listed.Body.String(), page) || !strings.Contains(listed.Body.String(), `"write":true`) {
				t.Fatalf("documents: %d %s", listed.Code, listed.Body)
			}
			if w := r.write("later-run", page, 1, "change"); w.Code != 200 {
				t.Fatalf("change: %d %s", w.Code, w.Body)
			}
			tc.outlive(t, r)
			if w := r.write("later-run", page, 2, "again"); w.Code != 200 {
				t.Fatalf("change again: %d %s", w.Code, w.Body)
			}
		})
	}
}

// Signing out on another device while the agent works ends the run's access to
// the document, bound already or not. The agent says that, not that there is no
// such document.
func TestSignInChangedWhileTheAgentWorks(t *testing.T) {
	for name, bound := range map[string]bool{"already in use": true, "first use": false} {
		t.Run(name, func(t *testing.T) {
			r, page := laterMessage{}.start(t, "word", nil)
			if w := r.tools("later-run", map[string]any{"op": "tools", "doc": page}); bound && w.Code != 200 {
				t.Fatalf("tools: %d %s", w.Code, w.Body)
			}
			if !bound {
				r.m = newCraftNativeAgentManager(r.m.human, r.m.documents, r.m.config)
			}
			mustExec(t, r.db, `INSERT INTO user_sessions(id,user_id,expires_at) VALUES('elsewhere',?,?)`, r.a.HumanUserID, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
			// Another device signing out changes nothing here; this one does.
			mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='elsewhere'`)
			if w := r.tools("later-run", map[string]any{"op": "tools", "doc": page}); w.Code != 200 {
				t.Errorf("after another device signed out: %d %s", w.Code, w.Body)
			}
			mustExec(t, r.db, `UPDATE user_sessions SET revoked_at='2027-01-01T00:00:00Z' WHERE id='original-session'`)
			for _, op := range []string{"documents", "tools"} {
				w := r.tools("later-run", map[string]any{"op": op, "doc": page})
				if w.Code != 403 || !strings.Contains(w.Body.String(), `"reason":"sign_in"`) || !strings.Contains(w.Body.String(), "send the message again") {
					t.Errorf("%s: %d %s", op, w.Code, w.Body)
				}
			}
			if w := r.write("later-run", page, 1, "change"); w.Code != 403 || !strings.Contains(w.Body.String(), `"reason":"sign_in"`) {
				t.Errorf("change: %d %s", w.Code, w.Body)
			}
		})
	}
	t.Run("another document", func(t *testing.T) {
		r, _ := laterMessage{}.start(t, "word", nil)
		if w := r.tools("later-run", map[string]any{"op": "tools", "doc": "nothing-here"}); !strings.Contains(w.Body.String(), `"reason":"not_bound"`) {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	})
}
