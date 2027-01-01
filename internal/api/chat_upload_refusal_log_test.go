package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// A refused chat upload leaves exactly one line with the status and a reason
// from the closed set, and nothing from the file or the form.
func TestRefusedChatUploadIsLogged(t *testing.T) {
	proxy := newProxyHandlerForTest(t, "")
	db := proxy.db
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	agent, chat := seedChatForAttachment(t, proxy, ws, owner)
	for _, q := range []string{
		`INSERT INTO agents (id, workspace_id, name, slug, status) VALUES ('agent-solo', '` + ws + `', 'S', 'solo', 'IDLE')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status) VALUES ('chat-solo', 'agent-solo', '` + ws + `', '` + owner + `', 'ACTIVE')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u-manager','m@example.com','M'),('u-member','e@example.com','E'),('u-guest','g@example.com','G'),('u-none','n@example.com','N')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('wm1','` + ws + `','u-manager','MANAGER','trusted'),('wm2','` + ws + `','u-member','MEMBER','trusted'),('wm3','` + ws + `','u-guest','MEMBER','restricted')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, status) VALUES ('chat-manager', '` + agent + `', '` + ws + `', 'u-manager', 'ACTIVE')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	const secret = "test-secret-for-jwt-signing-32chars!!"
	var out bytes.Buffer
	router, err := NewRouter(db, secret, slog.New(slog.NewJSONHandler(&out, nil)), WithStoragePath(proxy.storagePath), WithSocketPath("/tmp/chat-refusal-test.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer router.Shutdown()
	v, err := auth.NewJWTValidator(secret)
	if err != nil {
		t.Fatal(err)
	}
	post := func(t *testing.T, user, agent, tail, share, filename string) (int, []map[string]any) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if share != "" {
			_ = mw.WriteField("share", share)
		}
		if filename != "" {
			part, _ := mw.CreateFormFile("file", filename)
			_, _ = part.Write([]byte("private-content"))
		}
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agent+"/chats/"+tail+"?workspace_id="+ws, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		if user != "" {
			session, err := sessions.NewDBStore(db).Create(t.Context(), user, "test", "127.0.0.1", auth.RefreshTokenTTL)
			if err != nil {
				t.Fatal(err)
			}
			token, err := v.IssueAccessToken(user, session.ID, user, "x@example.com")
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
		}
		out.Reset()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var lines []map[string]any
		for _, raw := range strings.Split(out.String(), "\n") {
			var line map[string]any
			if json.Unmarshal([]byte(raw), &line) == nil && line["msg"] == "chat upload refused" {
				lines = append(lines, line)
			}
		}
		if s := out.String(); strings.Contains(s, "private-") {
			t.Errorf("the log repeats the upload: %s", s)
		}
		return w.Code, lines
	}
	const name = "private-name.csv"
	for _, tc := range []struct {
		name, user, agent, tail, share, file string
		status                               int
		reason                               string
		stranger                             bool
	}{
		{"not signed in", "", agent, chat + "/attachments", "", name, 401, "not_signed_in", true},
		{"not a member of the workspace", "u-none", agent, chat + "/attachments", "", name, 403, uploadRefusedNotMember, true},
		{"role", "u-member", agent, chat + "/attachments", "crew", name, 403, uploadRefusedRole, false},
		{"role, first message", "u-member", agent, "start", "", name, 403, uploadRefusedRole, false},
		{"guest", "u-guest", agent, chat + "/attachments", "", name, 404, uploadRefusedRestricted, true},
		{"outside the crew", "u-manager", agent, "chat-manager/attachments", "crew", name, 403, uploadRefusedCrewMembers, false},
		{"someone else's or no chat", owner, agent, "chat-missing/attachments", "", name, 404, uploadRefusedChat, false},
		{"agent without a crew", owner, "agent-solo", "chat-solo/attachments", "", name, 404, uploadRefusedAgentNoCrew, false},
		{"share value", owner, agent, chat + "/attachments", "private-share", name, 400, uploadRefusedShareValue, false},
		{"no file", owner, agent, chat + "/attachments", "", "", 400, uploadRefusedFileCount, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, lines := post(t, tc.user, tc.agent, tc.tail, tc.share, tc.file)
			if status != tc.status || len(lines) != 1 {
				t.Fatalf("status %d, %d lines, want %d and one line", status, len(lines), tc.status)
			}
			if lines[0]["level"] != "WARN" || lines[0]["status"] != float64(tc.status) || lines[0]["reason"] != tc.reason {
				t.Errorf("line %v, want reason %s", lines[0], tc.reason)
			}
			// The path is the client's own text until its sender is known as a member.
			wantAgent := any(tc.agent)
			if tc.stranger {
				wantAgent = nil
			}
			if lines[0]["agent_id"] != wantAgent || (lines[0]["chat_id"] == nil) != tc.stranger {
				t.Errorf("line %v, want agent_id %v", lines[0], wantAgent)
			}
		})
	}
	for _, id := range []string{"x.y", "a~b", strings.Repeat("a", 65)} {
		if _, lines := post(t, owner, id, chat+"/attachments", "", name); len(lines) != 1 || lines[0]["agent_id"] != nil || lines[0]["chat_id"] != nil {
			t.Errorf("an id of another shape %q: %v, want one line without ids", id, lines)
		}
	}
	if status, lines := post(t, owner, agent, chat+"/attachments", "", name); status != http.StatusCreated || len(lines) != 0 {
		t.Errorf("accepted upload: status %d, lines %v", status, lines)
	}
}
