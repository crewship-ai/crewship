package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

func artifactsAudienceFor(t *testing.T, h *ChatArtifactsAudienceHandler, user, query string) (int, chatArtifactsAudience) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/chats/aa-chat/artifacts-audience"+query, nil)
	req.SetPathValue("chatId", "aa-chat")
	req = withWorkspaceUser(req, user, "aa-ws", "MEMBER")
	rr := httptest.NewRecorder()
	h.Audience(rr, req)
	var out chatArtifactsAudience
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

// P6: the footer is confirmed only while everyone who can open the listed
// items is in the chat or the crew.
func TestChatArtifactsAudience(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES ('aa-u1','u1@x','One'),('aa-u2','u2@x','Two'),('aa-u3','u3@x','Three')`)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('aa-ws','W','aa-w')`)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('aa-m1','aa-ws','aa-u1','MEMBER')`)
	execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('aa-crew','aa-ws','Research','research')`)
	execOrFatal(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('aa-agent','aa-ws','aa-crew','Scout','scout')`)
	execOrFatal(t, db, `INSERT INTO chats (id, workspace_id, agent_id, created_by, visibility) VALUES ('aa-chat','aa-ws','aa-agent','aa-u1','private')`)
	h := NewChatArtifactsAudienceHandler(db, newTestLogger())

	code, out := artifactsAudienceFor(t, h, "aa-u1", "")
	if code != http.StatusOK || !out.AudienceConfirmed || out.CrewName != "Research" || out.OutsideReaders == nil || *out.OutsideReaders != 0 {
		t.Fatalf("only the chat owner in the workspace: %d %+v", code, out)
	}

	// Another member can read the agent's files: not confirmed.
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('aa-m2','aa-ws','aa-u2','VIEWER')`)
	_, out = artifactsAudienceFor(t, h, "aa-u1", "")
	if out.AudienceConfirmed || *out.OutsideReaders != 1 || len(out.Reasons) != 1 || out.Reasons[0] != "agent_files_workspace_readable" {
		t.Fatalf("outside reader %+v", out)
	}
	// In the crew, they are inside again.
	execOrFatal(t, db, `INSERT INTO crew_members (id, crew_id, user_id) VALUES ('aa-cm','aa-crew','aa-u2')`)
	if _, out = artifactsAudienceFor(t, h, "aa-u1", ""); !out.AudienceConfirmed {
		t.Fatalf("crew member counted as outside %+v", out)
	}

	// A private page of the chat owner keeps it confirmed; a shared one does not.
	execOrFatal(t, db, `INSERT INTO pages (id, workspace_id, slug, name, owner_user_id, spec_json, created_at, updated_at, private_audience)
		VALUES ('aa-p1','aa-ws','p1','Private','aa-u1','{}',datetime('now'),datetime('now'),1),
		       ('aa-p2','aa-ws','p2','Shared','aa-u1','{}',datetime('now'),datetime('now'),0)`)
	if _, out = artifactsAudienceFor(t, h, "aa-u1", "?page_id=aa-p1"); !out.AudienceConfirmed {
		t.Fatalf("private page %+v", out)
	}
	if _, out = artifactsAudienceFor(t, h, "aa-u1", "?page_id=aa-p1&page_id=aa-p2"); out.AudienceConfirmed || out.Reasons[0] != "page_shared_beyond_chat" {
		t.Fatalf("shared page %+v", out)
	}
	if code, _ = artifactsAudienceFor(t, h, "aa-u1", "?page_id=../x"); code != http.StatusBadRequest {
		t.Fatalf("bad page id %d", code)
	}

	// Someone who cannot read the chat learns nothing.
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('aa-m3','aa-ws','aa-u3','MEMBER')`)
	if code, _ = artifactsAudienceFor(t, h, "aa-u3", ""); code != http.StatusNotFound {
		t.Fatalf("outsider %d", code)
	}
}
