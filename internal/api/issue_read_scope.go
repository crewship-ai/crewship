package api

import "net/http"

// issueReadScope is the predicate (over a missions row aliased m) that limits
// which issues a crew-bound token may read by identifier, with its arguments.
// A crew reads:
//
//   - its own issues;
//   - issues of a crew it is connected to, in the direction AreCrewsConnected
//     checks. Agents attach sub-issues across that link (authorizeIssueParent);
//   - an issue one of its agents is working on: assignee, delegate, or an
//     unfinished assignment. A mention hands work over a one-way link to a
//     crew that has no link back, and the agent has to read its brief.
//
// Any other issue is answered like an unknown one. Workspace-bound and master
// tokens carry no crew and are not limited here.
func issueReadScope(r *http.Request) (string, []any) {
	crew := InternalTokenCrewFromContext(r.Context())
	if crew == "" {
		return "1 = 1", nil
	}
	return `(m.crew_id = ?
		OR EXISTS (SELECT 1 FROM crew_connections cc WHERE cc.status = 'active' AND (
			(cc.from_crew_id = ? AND cc.to_crew_id = m.crew_id)
			OR (cc.from_crew_id = m.crew_id AND cc.to_crew_id = ? AND cc.direction = 'bidirectional')))
		OR EXISTS (SELECT 1 FROM agents ra WHERE ra.crew_id = ? AND ra.workspace_id = m.workspace_id AND ra.deleted_at IS NULL AND (
			ra.id = m.delegate_agent_id
			OR (m.assignee_type = 'agent' AND ra.id = m.assignee_id)
			OR EXISTS (SELECT 1 FROM assignments wa WHERE wa.assigned_to_id = ra.id AND wa.workspace_id = m.workspace_id
				AND wa.chat_id = m.id AND wa.status IN ('PENDING', 'QUEUED', 'RUNNING')))))`,
		[]any{crew, crew, crew, crew}
}
