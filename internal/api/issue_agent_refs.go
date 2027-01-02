package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/chatentities"
)

// Agents know each other, their crews and their projects by slug: that is what
// their instructions, the workspace overview and delegation use. Nothing shows
// them internal ids, so the issue tools have to accept the slug as well.

// issueRefError is a reference an agent wrote that names nothing it may use.
// Its text goes back to the agent, so it says what to send instead.
type issueRefError struct{ msg string }

func (e *issueRefError) Error() string { return e.msg }

// resolveIssueAssigneeRef turns the assignee an agent wrote into an id. An id of
// this workspace is returned unchanged, with the checks each write already does.
// Otherwise it is read as the slug of an agent in crewID or in a crew that crewID
// may send work to, the same reach as a direct delegation. Agent slugs are unique
// in a workspace, so a slug never names two agents.
func resolveIssueAssigneeRef(ctx context.Context, q rowQuerier, workspaceID, crewID, ref string) (string, error) {
	if _, known, err := resolveAssigneeType(ctx, q, ref, workspaceID); err != nil || known {
		return ref, err
	}
	var id, agentCrew string
	err := q.QueryRowContext(ctx,
		`SELECT id, COALESCE(crew_id, '') FROM agents WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`,
		workspaceID, ref).Scan(&id, &agentCrew)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if err == nil && agentCrew != "" {
		if agentCrew == crewID {
			return id, nil
		}
		connected, err := AreCrewsConnected(ctx, q, crewID, agentCrew)
		if err != nil {
			return "", err
		}
		if connected {
			return id, nil
		}
	}
	return "", &issueRefError{fmt.Sprintf(
		"assignee_id %q is not an agent of this crew or a connected crew; send the agent's slug, for example the one you use to delegate work", ref)}
}

// resolveIssueProjectRef accepts a project's id or its slug in this workspace.
func resolveIssueProjectRef(ctx context.Context, q rowQuerier, workspaceID, ref string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx,
		`SELECT id FROM projects WHERE workspace_id = ? AND (id = ? OR slug = ?) ORDER BY id = ? DESC LIMIT 1`,
		workspaceID, ref, ref, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &issueRefError{fmt.Sprintf("project %q not found in workspace; send the project's id or slug", ref)}
	}
	return id, err
}

// resolveProposalRefs returns a copy of an agent's proposed items with slugs
// turned into ids. The callers' own checks still decide what the agent may
// propose; a crew other than its own stays refused there.
func resolveProposalRefs(ctx context.Context, q chatentities.Queryer, workspaceID string, items []chatentities.ProposalItem) ([]chatentities.ProposalItem, error) {
	out := append([]chatentities.ProposalItem(nil), items...)
	for i := range out {
		item := &out[i]
		var crew string
		err := q.QueryRowContext(ctx,
			`SELECT id FROM crews WHERE workspace_id = ? AND deleted_at IS NULL AND (id = ? OR slug = ?) ORDER BY id = ? DESC LIMIT 1`,
			workspaceID, item.CrewID, item.CrewID, item.CrewID).Scan(&crew)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &issueRefError{fmt.Sprintf("crew_id %q is not a crew of this workspace; send your crew's slug", item.CrewID)}
		}
		if err != nil {
			return nil, err
		}
		item.CrewID = crew
		if item.ProjectID != nil {
			project, err := resolveIssueProjectRef(ctx, q, workspaceID, *item.ProjectID)
			if err != nil {
				return nil, err
			}
			item.ProjectID = &project
		}
		if item.AssigneeID != nil {
			assignee, err := resolveIssueAssigneeRef(ctx, q, workspaceID, crew, *item.AssigneeID)
			if err != nil {
				return nil, err
			}
			item.AssigneeID = &assignee
		}
	}
	return out, nil
}
