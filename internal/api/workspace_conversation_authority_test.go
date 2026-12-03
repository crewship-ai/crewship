package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/groupchat"
)

// channelMentionRun prepares the channel job for one @mention and starts the
// assignment's run the way the host does, returning the run and the origin.
func channelMentionRun(t *testing.T, h *AssignmentHandler, s *groupchat.Store, c groupchat.Conversation, u, agent, run string) (string, string) {
	t.Helper()
	job := enqueueConversationJob(t, h, s, c, u, agent, "ask-"+run)
	if err := h.ProcessConversationJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	var assignment, origin string
	if err := h.db.QueryRow(`SELECT j.assignment_id,COALESCE(a.chat_origin_id,'') FROM workspace_conversation_agent_jobs j JOIN assignments a ON a.id=j.assignment_id WHERE j.id=?`, job).Scan(&assignment, &origin); err != nil {
		t.Fatal(err)
	}
	if origin == "" {
		t.Fatal("channel mention run carries no requester authority")
	}
	host := NewInternalHandler(h.db, "host", newTestLogger())
	wireTestJournalForHandler(t, h.db, host)
	rr := httptest.NewRecorder()
	host.CreateRun(rr, httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"id": run, "workspace_id": c.WorkspaceID, "agent_id": agent, "trigger_type": "ASSIGNMENT", "chat_origin_id": origin})))
	if rr.Code != http.StatusCreated {
		t.Fatalf("host refused channel run %d %s", rr.Code, rr.Body.String())
	}
	return job, origin
}

func channelIssueCreate(t *testing.T, h *AssignmentHandler, workspace, agent, run string) *httptest.ResponseRecorder {
	t.Helper()
	var crew string
	if err := h.db.QueryRow(`SELECT crew_id FROM agents WHERE id=?`, agent).Scan(&crew); err != nil {
		t.Fatal(err)
	}
	ih := NewInternalIssueHandler(h.db, nil, newTestLogger())
	return chatIssueCall(t, ih.Create, "POST", "", map[string]any{"workspace_id": workspace, "crew_id": crew, "agent_id": agent, "author_run_id": run, "operation_key": "channel-" + run, "title": "From the channel"})
}

func channelIssueCount(t *testing.T, h *AssignmentHandler) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM missions WHERE title='From the channel'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChannelMentionCarriesMemberAuthorityForIssueCreate(t *testing.T) {
	h, s, c, u, agent, _ := conversationJobFixture(t)
	execOrFatal(t, h.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, c.WorkspaceID, u)
	channelMentionRun(t, h, s, c, u, agent, "channel-member-run")
	rr := channelIssueCreate(t, h, c.WorkspaceID, agent, "channel-member-run")
	if rr.Code != http.StatusCreated {
		t.Fatalf("member's channel request could not create an issue: %d %s", rr.Code, rr.Body.String())
	}
	if channelIssueCount(t, h) != 1 {
		t.Fatal("issue not created")
	}
	// The channel task tells the agent whose authority it carries.
	var task string
	if err := h.db.QueryRow(`SELECT task FROM assignments WHERE created_by_user_id=? ORDER BY created_at DESC LIMIT 1`, u).Scan(&task); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(task, "on behalf of the person who asked") {
		t.Fatal("channel task does not explain the requester's authority")
	}
}

func TestChannelMentionByViewerIsRefusedWithReason(t *testing.T) {
	h, s, c, u, agent, _ := conversationJobFixture(t)
	execOrFatal(t, h.db, `UPDATE workspace_members SET role='VIEWER' WHERE workspace_id=? AND user_id=?`, c.WorkspaceID, u)
	channelMentionRun(t, h, s, c, u, agent, "channel-viewer-run")
	rr := channelIssueCreate(t, h, c.WorkspaceID, agent, "channel-viewer-run")
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "requester_forbidden") {
		t.Fatalf("viewer's channel request was not refused clearly: %d %s", rr.Code, rr.Body.String())
	}
	if channelIssueCount(t, h) != 0 {
		t.Fatal("viewer's channel request created an issue")
	}
}

func TestChannelMentionRefusedAfterRequesterRevocation(t *testing.T) {
	for _, scenario := range []string{"workspace", "private_channel"} {
		t.Run(scenario, func(t *testing.T) {
			h, s, c, u, agent, _ := conversationJobFixture(t)
			if scenario == "private_channel" {
				var err error
				c, err = s.Create(context.Background(), c.WorkspaceID, u, groupchat.CreateInput{Kind: "channel", Visibility: "private", Title: "Private"})
				if err != nil {
					t.Fatal(err)
				}
				if err = s.AddAgent(context.Background(), c.WorkspaceID, u, c.ID, agent); err != nil {
					t.Fatal(err)
				}
			}
			run := "channel-revoked-" + scenario
			channelMentionRun(t, h, s, c, u, agent, run)
			if scenario == "workspace" {
				execOrFatal(t, h.db, `DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?`, c.WorkspaceID, u)
			} else {
				execOrFatal(t, h.db, `UPDATE workspace_conversation_members SET is_member=0 WHERE conversation_id=? AND user_id=?`, c.ID, u)
			}
			rr := channelIssueCreate(t, h, c.WorkspaceID, agent, run)
			if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "requester_authority_stale") {
				t.Fatalf("revoked requester's channel request was not refused: %d %s", rr.Code, rr.Body.String())
			}
			if channelIssueCount(t, h) != 0 {
				t.Fatal("revoked requester's channel request created an issue")
			}
		})
	}
}

func TestChannelJobRefusedWhenPrivateChannelAccessEndsBeforeRun(t *testing.T) {
	h, s, c, u, agent, _ := conversationJobFixture(t)
	c, err := s.Create(context.Background(), c.WorkspaceID, u, groupchat.CreateInput{Kind: "channel", Visibility: "private", Title: "Private"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AddAgent(context.Background(), c.WorkspaceID, u, c.ID, agent); err != nil {
		t.Fatal(err)
	}
	job := enqueueConversationJob(t, h, s, c, u, agent, "private-early")
	execOrFatal(t, h.db, `UPDATE workspace_conversation_members SET is_member=0 WHERE conversation_id=? AND user_id=?`, c.ID, u)
	if err := h.ProcessConversationJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	var state, assignment string
	if err := h.db.QueryRow(`SELECT state,COALESCE(assignment_id,'') FROM workspace_conversation_agent_jobs WHERE id=?`, job).Scan(&state, &assignment); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || assignment != "" {
		t.Fatalf("job after channel access ended: state=%s assignment=%q", state, assignment)
	}
}

func TestChannelReplyStripsHandoffBlock(t *testing.T) {
	h, s, c, u, agent, _ := conversationJobFixture(t)
	job := enqueueConversationJob(t, h, s, c, u, agent, "handoff")
	if err := h.ProcessConversationJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	var assignment string
	if err := h.db.QueryRow(`SELECT assignment_id FROM workspace_conversation_agent_jobs WHERE id=?`, job).Scan(&assignment); err != nil {
		t.Fatal(err)
	}
	result := "Here is what I found.\n\n---HANDOFF---\nsummary: answered\nconfidence: medium\nartifacts: none\noutcome: NO_CHANGE\n---END HANDOFF---"
	execOrFatal(t, h.db, `UPDATE assignments SET status='COMPLETED',result_summary=? WHERE id=?`, result, assignment)
	if err := h.ProcessConversationJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	var content string
	if err := h.db.QueryRow(`SELECT content FROM workspace_conversation_messages WHERE author_agent_id=?`, agent).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if content != "Here is what I found." {
		t.Fatalf("channel reply = %q", content)
	}
	var stored string
	if err := h.db.QueryRow(`SELECT result_summary FROM assignments WHERE id=?`, assignment).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stored, "outcome: NO_CHANGE") {
		t.Fatal("assignment lost the handoff the host derives its outcome from")
	}
}
