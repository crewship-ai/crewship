package api

// Pages — whom the rules of an agent-saved page act for
// (pages_rule_rights.go, docs/specs/pages.md §7.1d).

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// actingForHeader carries pipeline.CrewshipRequest.ActingFor on the host's own
// call. It is read from the master token only.
const actingForHeader = "X-Crewship-Acting-For"

// internalSaveRuleAuthor is who the rules of an agent-saved page act for.
//
// Whenever a person is behind the work, it is that person. The crew that owns
// the page stands in only for work known to have nobody behind it: a schedule
// or a webhook. A save that cannot show either names nobody, and nobody holds a
// right: the page is saved and its rules are on hold.
func (h *PageHandler) internalSaveRuleAuthor(r *http.Request, wsID, actorCrewID, actorAgentID, ownerCrewID string) (pageRuleAuthor, error) {
	ctx := r.Context()
	if internalTokenIsMaster(ctx) {
		// A routine's page.create, sent by the host itself.
		person := ""
		if id := runauthority.OriginIDFromContext(ctx); id != "" {
			origin, err := runauthority.ValidateOriginReceipt(ctx, h.db, id, wsID)
			if err != nil {
				return pageRuleAuthor{ByAgent: true}, runAuthorityFailure(err)
			}
			person = origin.HumanAuthority.UserID
		}
		return agentRuleAuthor(ownerCrewID, person, r.Header.Get(actingForHeader)), nil
	}

	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") || h.artifactMasterToken == "" || actorCrewID == "" {
		return pageRuleAuthor{ByAgent: true}, nil
	}
	ws, agent, run, ok := internaltoken.ValidateAgentRunToken(internaltoken.DeriveAgentRunKey(h.artifactMasterToken, wsID, actorCrewID), fields[1])
	if !ok || ws != wsID || agent != actorAgentID {
		return pageRuleAuthor{ByAgent: true}, nil
	}
	person, actingFor, err := h.runActingFor(ctx, &artifactRunAuthority{WorkspaceID: wsID, CrewID: actorCrewID, AgentID: agent, RunID: run})
	if err != nil {
		return pageRuleAuthor{ByAgent: true}, runAuthorityFailure(err)
	}
	return agentRuleAuthor(ownerCrewID, person, actingFor), nil
}

// agentRuleAuthor puts the two people work can be for together: the one whose
// chat asked for it and the one who started the routine doing it.
func agentRuleAuthor(ownerCrewID, requester, actingFor string) pageRuleAuthor {
	author := pageRuleAuthor{UserID: pipeline.ActingForUser(actingFor), ByAgent: true}
	if actingFor == pipeline.ActingForUnknown {
		return author
	}
	switch {
	case author.UserID == "":
		author.UserID = requester
	case author.UserID != requester:
		author.RequesterID = requester
	}
	if author.UserID == "" && actingFor == pipeline.ActingForUnattended {
		author.CrewID = ownerCrewID
	}
	return author
}

// runActingFor reads a live agent run's own record. An error from runauthority
// means the run does not say, or no longer may.
func (h *PageHandler) runActingFor(ctx context.Context, a *artifactRunAuthority) (person, actingFor string, err error) {
	// A run admitted for artifacts carries a stricter record of its person.
	err = h.db.QueryRowContext(ctx, `SELECT human_user_id FROM artifact_run_principals WHERE run_id = ? AND workspace_id = ? AND agent_id = ? AND crew_id = ?`,
		a.RunID, a.WorkspaceID, a.AgentID, a.CrewID).Scan(&a.HumanUserID)
	switch {
	case err == nil:
		if h.checkArtifactRunPrincipal(ctx, a) != nil {
			return "", "", runauthority.ErrRequesterStale
		}
		return a.HumanUserID, "", nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", "", err
	}
	authority, err := runauthority.Resolve(ctx, h.db, a.RunID, a.AgentID, a.WorkspaceID)
	if err != nil {
		return "", "", err
	}
	if authority.HumanAuthority != nil {
		person = authority.HumanAuthority.UserID
	}
	switch authority.TriggerType {
	case "SCHEDULED", "CRON", "WEBHOOK":
		actingFor = pipeline.ActingForUnattended
	case "ROUTINE":
		// Resolve has checked that the host admitted this run.
		err = h.db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload, '$.metadata.acting_for'), '') FROM journal_entries
			WHERE trace_id = ? AND workspace_id = ? AND entry_type = 'run.started'`, a.RunID, a.WorkspaceID).Scan(&actingFor)
	}
	return person, actingFor, err
}

// runAuthorityFailure keeps a failed read an error; a refusal is an answer.
func runAuthorityFailure(err error) error {
	if errors.Is(err, runauthority.ErrUnavailable) || errors.Is(err, runauthority.ErrIdentityMismatch) || errors.Is(err, runauthority.ErrRequesterStale) {
		return nil
	}
	return err
}
