package chataudience

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// CaptureWebTrustedQuery captures an authenticated web/API admission, distinct
// from chat visibility. Callers must obtain user from their authentication
// context; neither a resource creator nor a tool body is an admission source.
func CaptureWebTrustedQuery(ctx context.Context, q Queryer, kind, resource, user, workspace string, expected *Receipt) (*Receipt, error) {
	if q == nil || resource == "" || user == "" || workspace == "" {
		return nil, nil
	}
	table := ""
	switch kind {
	case "web_issue":
		table = "missions"
	case "web_recurring":
		table = "recurring_issues"
	case "web_channel":
		return captureChannelTrustedQuery(ctx, q, resource, user, workspace, expected)
	case "web_routine":
		return captureRoutineTrustedQuery(ctx, q, resource, user, workspace, expected)
	default:
		return nil, nil
	}
	// Match the existing chat restriction: a globally restricted account
	// cannot gain a broad execution grant through another workspace.
	r := Receipt{Kind: kind, ResourceID: resource, UserID: user, WorkspaceID: workspace}
	err := q.QueryRowContext(ctx, `SELECT wm.id,wm.web_execution_revision,x.crew_id FROM `+table+` x
 JOIN workspaces w ON w.id=x.workspace_id AND w.deleted_at IS NULL
 JOIN crews c ON c.id=x.crew_id AND c.workspace_id=x.workspace_id AND c.deleted_at IS NULL
 JOIN workspace_members wm ON wm.workspace_id=x.workspace_id AND wm.user_id=?
 JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
 WHERE x.id=? AND x.workspace_id=? AND wm.access_mode='trusted' AND wm.role IN ('OWNER','ADMIN','MANAGER','MEMBER','VIEWER')
 AND NOT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=? AND access_mode='restricted')`, user, resource, workspace, user).Scan(&r.MemberID, &r.MemberRevision, &r.CrewID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("capture web authority: %w", err)
	}
	if r.MemberRevision < 1 || (expected != nil && *expected != r) {
		return nil, nil
	}
	return &r, nil
}

// RevalidateTrustedQuery keeps chat and web authority types disjoint.
func RevalidateTrustedQuery(ctx context.Context, q Queryer, expected *Receipt) (*Receipt, error) {
	if expected == nil {
		return nil, nil
	}
	if expected.Kind != "" {
		return CaptureWebTrustedQuery(ctx, q, expected.Kind, expected.ResourceID, expected.UserID, expected.WorkspaceID, expected)
	}
	return CaptureTrustedQuery(ctx, q, expected.ChatID, expected.UserID, expected)
}

// captureChannelTrustedQuery admits one channel agent job for the person who
// asked in it. The resource is the job, so the grant cannot move to another
// request, agent or requester. It holds only while that person is still a
// trusted workspace member with channel access and the agent is still in the
// channel; role, capability and access-mode changes bump the member revision.
func captureChannelTrustedQuery(ctx context.Context, q Queryer, job, user, workspace string, expected *Receipt) (*Receipt, error) {
	r := Receipt{Kind: "web_channel", ResourceID: job, UserID: user, WorkspaceID: workspace}
	err := q.QueryRowContext(ctx, `SELECT wm.id,wm.web_execution_revision,a.crew_id FROM workspace_conversation_agent_jobs j
 JOIN workspace_conversations c ON c.id=j.conversation_id AND c.kind='channel' AND c.deleted_at IS NULL
 JOIN workspaces w ON w.id=c.workspace_id AND w.deleted_at IS NULL
 JOIN agents a ON a.id=j.agent_id AND a.workspace_id=c.workspace_id AND a.deleted_at IS NULL
 JOIN crews cr ON cr.id=a.crew_id AND cr.workspace_id=a.workspace_id AND cr.deleted_at IS NULL
 JOIN workspace_conversation_agents ca ON ca.conversation_id=c.id AND ca.agent_id=a.id
 JOIN workspace_members wm ON wm.workspace_id=c.workspace_id AND wm.user_id=?
 JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
 WHERE j.id=? AND c.workspace_id=? AND j.requested_by_user_id=wm.user_id
 AND wm.access_mode='trusted' AND wm.role IN ('OWNER','ADMIN','MANAGER','MEMBER','VIEWER')
 AND (c.visibility='public' OR EXISTS(SELECT 1 FROM workspace_conversation_members cm WHERE cm.conversation_id=c.id AND cm.user_id=wm.user_id AND cm.is_member=1))
 AND NOT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=? AND access_mode='restricted')`, user, job, workspace, user).Scan(&r.MemberID, &r.MemberRevision, &r.CrewID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("capture channel authority: %w", err)
	}
	if r.MemberRevision < 1 || (expected != nil && *expected != r) {
		return nil, nil
	}
	return &r, nil
}

// captureRoutineTrustedQuery admits work handed on from a routine this person
// started. The resource is the routine's run, which retention may delete while
// the work goes on, so only the person is asked about. It names no crew: one
// routine run may hand work to several.
func captureRoutineTrustedQuery(ctx context.Context, q Queryer, run, user, workspace string, expected *Receipt) (*Receipt, error) {
	r := Receipt{Kind: "web_routine", ResourceID: run, UserID: user, WorkspaceID: workspace}
	err := q.QueryRowContext(ctx, `SELECT wm.id,wm.web_execution_revision FROM workspace_members wm
 JOIN workspaces w ON w.id=wm.workspace_id AND w.deleted_at IS NULL
 JOIN users u ON u.id=wm.user_id AND u.suspended_at IS NULL
 WHERE wm.workspace_id=? AND wm.user_id=? AND wm.access_mode='trusted' AND wm.role IN ('OWNER','ADMIN','MANAGER','MEMBER','VIEWER')
 AND NOT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=? AND access_mode='restricted')`, workspace, user, user).Scan(&r.MemberID, &r.MemberRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("capture routine authority: %w", err)
	}
	if r.MemberRevision < 1 || (expected != nil && *expected != r) {
		return nil, nil
	}
	return &r, nil
}
