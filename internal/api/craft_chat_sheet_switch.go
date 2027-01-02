package api

import (
	"context"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
)

// The one instance switch for a chat Sheet (owner decision, 7 Dec 2026).
//
// When the instance administrator turns on agents in Word and Sheet, an agent
// may change a native GridCraft Sheet that a person attached to a message in
// their own private chat with it, even where the workspace flag
// artifact_agent_access_modes is not turned on. Nothing else opens: every
// other reader of the flag (Word and Docs references, folders, drafts,
// design, uploads, page saves, routines, the policy API) keeps the stored
// value. A workspace override turning the flag off still closes it.
//
// The predicates below are used only on that path: the chat message's
// references and run scope (pages_artifact_refs.go), the run-start admission,
// the craft chat-run binding and its per-call recheck, and the agent-access
// answer that must agree with the binding.

// chatSheetSwitchOpen reports whether the instance switch applies to this
// workspace: agents in Word and Sheet are open and the workspace has no
// explicit override turning artifact_agent_access_modes off. It is the
// workspace half of chatSheetAgentsOpen; on its own it opens nothing.
func chatSheetSwitchOpen(ctx context.Context, q featureflags.RowQuerier, agents *craftapps.Policy, workspace string) bool {
	if workspace == "" || !craftapps.AgentsOpen(ctx, agents, q) {
		return false
	}
	on, err := featureflags.IsEnabledDefaultOnWith(ctx, q, workspace, ArtifactAgentAccessModesFlag)
	return err == nil && on
}

// chatSheetAgentsOpen is chatSheetSwitchOpen for one page that is a native
// GridCraft Sheet (its native document is gridcraft, as the craft authority
// reads it), or a native document of another Craft application whose agent
// tools are turned on for the workspace (craft_agent_tools_<app>, KONTRAKT 10):
// the one "Allow agent edits" switch then works for every Craft document a
// person opened in their own chat. Any other page is never opened by the switch.
func chatSheetAgentsOpen(ctx context.Context, q featureflags.RowQuerier, agents *craftapps.Policy, workspace, page string) bool {
	if page == "" || !chatSheetSwitchOpen(ctx, q, agents, workspace) {
		return false
	}
	var app string
	err := q.QueryRowContext(ctx, `SELECT d.application_id FROM craft_native_documents d JOIN pages p ON p.id=d.page_id AND p.workspace_id=d.workspace_id
WHERE d.workspace_id=? AND d.page_id=?`, workspace, page).Scan(&app)
	if err != nil {
		return false
	}
	if app == craftapps.Sheet {
		return true
	}
	on, err := featureflags.IsEnabledWith(ctx, q, workspace, craftagent.FlagKey(app))
	return err == nil && on
}

// chatSheetRefsOpen: every referenced page is a Sheet the switch opens. A set
// with any other artifact keeps needing the stored flag, whole.
func chatSheetRefsOpen(ctx context.Context, q featureflags.RowQuerier, agents *craftapps.Policy, workspace string, pages []string) bool {
	if len(pages) == 0 {
		return false
	}
	for _, page := range pages {
		if !chatSheetAgentsOpen(ctx, q, agents, workspace, page) {
			return false
		}
	}
	return true
}

// messageSheetRefsOpen is chatSheetRefsOpen for the references recorded for
// one human message.
func messageSheetRefsOpen(ctx context.Context, q pageAuthQueryer, agents *craftapps.Policy, workspace, message string) (bool, error) {
	if agents == nil || message == "" {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT page_id FROM artifact_message_refs WHERE message_id=? AND workspace_id=? ORDER BY page_id`, message, workspace)
	if err != nil {
		return false, err
	}
	var pages []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return false, err
		}
		pages = append(pages, id)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	return chatSheetRefsOpen(ctx, q, agents, workspace, pages), nil
}

// ArtifactSheetRefsEnabled answers the chat bridge for a workspace whose
// stored flag is off: true only when every referenced page is a Sheet the
// instance switch opens. Anything else is ignored exactly as before.
func (h *PageHandler) ArtifactSheetRefsEnabled(ctx context.Context, workspace string, pages []string) (bool, error) {
	return chatSheetRefsOpen(ctx, h.db, h.instanceAgents, workspace, pages), nil
}

// chatSheetRunKey marks a context in which the craft chat-run path has just
// checked, in its own transaction, that the switch opens this run's one
// attached Sheet. Only attachChatRunEntry and checkChatRun set it, around
// their calls for that Sheet; artifactRunModesOn honours it for the
// workspace so the shared run checks they call (reach, scope, policy) behave
// as with the flag on. It never leaves those functions.
type chatSheetRunKey struct{}

func withChatSheetRun(ctx context.Context, workspace string) context.Context {
	return context.WithValue(ctx, chatSheetRunKey{}, workspace)
}

func chatSheetRunFor(ctx context.Context, workspace string) bool {
	w, ok := ctx.Value(chatSheetRunKey{}).(string)
	return ok && w != "" && w == workspace
}

// craftAgentModes reports whether agent access modes open native Craft
// documents in this workspace. The flag's instance default is on, and that
// default never overrules an instance administrator who turned agents in Word
// and Sheet off: it counts only while that switch is open. A workspace that
// turned the flag on itself keeps its choice.
func craftAgentModes(ctx context.Context, q featureflags.RowQuerier, agents *craftapps.Policy, workspace string) bool {
	if workspace == "" {
		return false
	}
	if on, err := featureflags.IsEnabledWith(ctx, q, workspace, ArtifactAgentAccessModesFlag); err != nil || !on {
		return false
	}
	if chosen, err := featureflags.HasOverrideWith(ctx, q, workspace, ArtifactAgentAccessModesFlag); err != nil {
		return false
	} else if chosen {
		return true
	}
	return craftapps.AgentsOpen(ctx, agents, q)
}

func (h *PageHandler) craftAgentModesOn(ctx context.Context, workspace string) bool {
	return craftAgentModes(ctx, h.pageAuthReader(ctx), h.instanceAgents, workspace)
}

// chatSheetModesOn is the gate on the chat Sheet path: the stored flag, or
// the instance switch for this page.
func (h *PageHandler) chatSheetModesOn(ctx context.Context, workspace, page string) bool {
	return h.craftAgentModesOn(ctx, workspace) || chatSheetAgentsOpen(ctx, h.pageAuthReader(ctx), h.instanceAgents, workspace, page)
}
