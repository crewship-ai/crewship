package api

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// Documents an agent created in this chat (craft_agent_create.go) stay open to
// it in every later message of the same chat, as an App it created does: for
// the same agent, the same person and that private chat, while the person owns
// the document and has not turned the agent's edits of it off. Several of them
// can be in use in one run, so each has its own entry beside the run's one
// attached document (m.runs).

// craftCreatedPerRun bounds the entries one run keeps for created documents.
// The oldest one not in use makes room; a document dropped here is bound again
// on its next call.
const craftCreatedPerRun = 8

func craftCreatedKey(run, page string) string { return run + "|" + page }

// craftCreatedDocument is one ready document the agent created in this chat.
type craftCreatedDocument struct {
	PageID   string `json:"page_id"`
	Name     string `json:"name"`
	App      string `json:"app"`
	EditsOff bool   `json:"-"`
}

// craftCreatedDocuments lists them, newest first. page narrows it to one.
func craftCreatedDocuments(ctx context.Context, q pageAuthQueryer, workspace, chat, human, agent, page string) ([]craftCreatedDocument, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.page_id,p.name,c.application,c.edits_off_at IS NOT NULL
 FROM artifact_project_origins o
 JOIN craft_agent_created_documents c ON c.page_id=o.page_id AND c.workspace_id=o.workspace_id AND c.state='ready'
 JOIN pages p ON p.id=o.page_id AND p.workspace_id=o.workspace_id AND p.owner_user_id=o.human_user_id AND p.owner_crew_id IS NULL AND p.archived_at IS NULL
 WHERE o.workspace_id=? AND o.chat_id=? AND o.human_user_id=? AND o.agent_id=? AND (?='' OR o.page_id=?)
 ORDER BY c.created_at DESC,c.page_id LIMIT 200`, workspace, chat, human, agent, page, page)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []craftCreatedDocument
	for rows.Next() {
		var d craftCreatedDocument
		if err := rows.Scan(&d.PageID, &d.Name, &d.App, &d.EditsOff); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func craftCreatedOfRun(ctx context.Context, q pageAuthQueryer, a *artifactRunAuthority, page string) ([]craftCreatedDocument, error) {
	return craftCreatedDocuments(ctx, q, a.WorkspaceID, a.ChatID, a.HumanUserID, a.AgentID, page)
}

// craftAgentEditsOff: the person turned this agent's edits of this document
// off in this chat. It holds however the run reaches the document.
func craftAgentEditsOff(ctx context.Context, q pageAuthQueryer, a *artifactRunAuthority, page string) (off bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_agent_created_documents c JOIN artifact_project_origins o ON o.page_id=c.page_id AND o.workspace_id=c.workspace_id
 WHERE c.page_id=? AND c.workspace_id=? AND c.edits_off_at IS NOT NULL AND o.chat_id=? AND o.human_user_id=? AND o.agent_id=?)`,
		page, a.WorkspaceID, a.ChatID, a.HumanUserID, a.AgentID).Scan(&off)
	return off, err
}

// chatRunMayChange is what a chat run's change needs beyond its reach, read in
// the transaction that saves it: turning edits off stops a change already
// under way, and a question changes nothing.
func (m *craftNativeAgentManager) chatRunMayChange(ctx context.Context, q pageAuthQueryer, e *craftNativeAgentEntry) error {
	if e == nil || e.chat == nil {
		return nil
	}
	a := &e.chat.authority
	off, err := craftAgentEditsOff(ctx, q, a, e.grant.Scope.ArtifactID)
	if err != nil {
		return err
	}
	if off {
		return craftNativeChatRefusal{CraftSheetReasonEditsOff}
	}
	if !e.chat.made {
		return nil
	}
	question, err := craftMessageIsQuestion(ctx, q, a)
	if err != nil {
		return err
	}
	if question {
		return craftNativeChatRefusal{CraftSheetReasonQuestion}
	}
	return nil
}

// chatRunWritable is chatRunMayChange for a binding shown to the agent.
func (m *craftNativeAgentManager) chatRunWritable(ctx context.Context, e *craftNativeAgentEntry) bool {
	return m.chatRunMayChange(ctx, m.human.pages.db, e) == nil
}

// errCraftNameDocument: the call names none of several documents.
type errCraftNameDocument struct{ documents []craftCreatedDocument }

func (e errCraftNameDocument) Error() string { return "the call must name one of several documents" }

// chatRunTarget decides which document a call is about: the page of a document
// the agent created in this chat, or "" for the run's one attached, open or
// given document. doc is what the call names, "" when it names none.
//
// What the person points at comes first: with exactly one document attached to
// the message, or one open beside the chat, a call without doc means that one.
func (m *craftNativeAgentManager) chatRunTarget(ctx context.Context, a *artifactRunAuthority, doc string) (string, error) {
	db := m.human.pages.db
	created, err := craftCreatedOfRun(ctx, db, a, "")
	if err != nil || len(created) == 0 {
		return "", err
	}
	made := func(page string) bool {
		return slices.ContainsFunc(created, func(d craftCreatedDocument) bool { return d.PageID == page })
	}
	// A question about a created document is read as every other question is.
	asked := func(page string) (bool, error) {
		_, version, err := messageAsksAbout(ctx, db, a.WorkspaceID, a.ChatID, a.HumanUserID, a.MessageID, page)
		return version > 0, err
	}
	pick := func(page string) (string, error) {
		if !made(page) {
			return "", nil
		}
		if question, err := asked(page); err != nil || question {
			return "", err
		}
		return page, nil
	}
	if doc != "" {
		return pick(doc)
	}
	var attached []string
	rows, err := db.QueryContext(ctx, `SELECT page_id FROM artifact_run_scope WHERE run_id=? AND workspace_id=? ORDER BY page_id LIMIT 2`, a.RunID, a.WorkspaceID)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", err
		}
		attached = append(attached, id)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return "", err
	}
	switch len(attached) {
	case 0:
	case 1:
		return pick(attached[0])
	default:
		return "", nil
	}
	var page string
	err = db.QueryRowContext(ctx, `SELECT page_id FROM craft_agent_message_documents WHERE message_id=? AND workspace_id=? AND chat_id=? AND human_user_id=?`,
		a.MessageID, a.WorkspaceID, a.ChatID, a.HumanUserID).Scan(&page)
	if err == nil {
		return pick(page)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if len(created) > 1 {
		return "", errCraftNameDocument{created}
	}
	return created[0].PageID, nil
}

// runEntryLocked is the live entry of a run for one document. The caller holds m.mu.
func (m *craftNativeAgentManager) runEntryLocked(run string, scope mooring.EditLeaseScope) *craftNativeAgentEntry {
	if e := m.runs[run]; e != nil && e.grant.Scope == scope {
		return e
	}
	return m.created[craftCreatedKey(run, scope.ArtifactID)]
}

// registeredLocked: e is the entry its run holds now. The caller holds m.mu.
func (m *craftNativeAgentManager) registeredLocked(e *craftNativeAgentEntry) bool {
	return e != nil && m.runEntryLocked(e.attempt.runID, e.grant.Scope) == e
}

// registerCreatedLocked adds the entry of a created document, making room when
// the run already keeps craftCreatedPerRun of them.
func (m *craftNativeAgentManager) registerCreatedLocked(e *craftNativeAgentEntry) {
	run := e.attempt.runID
	for {
		var held int
		var oldest *craftNativeAgentEntry
		for _, other := range m.created {
			if other.attempt.runID != run {
				continue
			}
			held++
			if oldest != nil && !other.chat.created.Before(oldest.chat.created) {
				continue
			}
			// One in the middle of a call stays.
			if other.callMu.TryLock() {
				idle := other.tool == nil || !other.tool.uncertain
				other.callMu.Unlock()
				if idle {
					oldest = other
				}
			}
		}
		if held < craftCreatedPerRun || oldest == nil {
			break
		}
		m.dropCreatedLocked(oldest)
	}
	m.entries[e.workID] = e
	m.created[craftCreatedKey(run, e.grant.Scope.ArtifactID)] = e
}

func (m *craftNativeAgentManager) dropCreatedLocked(e *craftNativeAgentEntry) {
	e.closed = true
	delete(m.entries, e.workID)
	delete(m.created, craftCreatedKey(e.attempt.runID, e.grant.Scope.ArtifactID))
}

// craftAgentCreatedLines are the documents the agent created in this chat, for
// op documents, without the one already listed.
func (m *craftNativeAgentManager) craftAgentCreatedLines(ctx context.Context, a *artifactRunAuthority, listed string) ([]craftAgentDocumentLine, error) {
	db := m.human.pages.db
	created, err := craftCreatedOfRun(ctx, db, a, "")
	if err != nil {
		return nil, err
	}
	question := false
	if len(created) > 0 {
		if question, err = craftMessageIsQuestion(ctx, db, a); err != nil {
			return nil, err
		}
	}
	lines := []craftAgentDocumentLine{}
	flags := craftagent.DBFlags{DB: db}
	for _, d := range created {
		if d.PageID == listed || !craftMessageDocumentOpenFor(ctx, db, m.human.pages.instanceAgents, a.WorkspaceID, d.PageID) {
			continue
		}
		var head int64
		if err := db.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, a.WorkspaceID, d.PageID).Scan(&head); err != nil {
			return nil, err
		}
		line := craftAgentDocumentLine{PageID: d.PageID, App: d.App, Format: craftAgentFormat(d.App, d.Name), Name: d.Name, Version: head,
			Source: craftagent.SourceCreated, Write: !d.EditsOff && !question, Enabled: flags.Enabled(ctx, a.WorkspaceID, d.App)}
		if adapter, ok := m.config.CraftAgents.Lookup(d.App); ok {
			line.Handoff = adapter.Handoff(craftagent.Document{WorkspaceID: a.WorkspaceID, PageID: d.PageID, App: d.App, Format: line.Format, Name: d.Name, Head: head})
		}
		lines = append(lines, line)
	}
	return lines, nil
}
