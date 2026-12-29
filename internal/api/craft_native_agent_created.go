package api

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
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
	// Shared: it left the person's own space, so the agent no longer saves
	// into it (checkDirectMandate, attachChatRunDocument).
	Shared bool `json:"-"`
}

const createdDocumentsQuery accessreads.Query = `SELECT c.page_id,p.name,c.application,c.edits_off_at IS NOT NULL,
  p.private_audience=0 OR COALESCE(p.folder_id,'')<>'' OR EXISTS(SELECT 1 FROM crew_shared_documents s WHERE s.page_id=p.id AND s.workspace_id=p.workspace_id)
 FROM artifact_project_origins o
 JOIN craft_agent_created_documents c ON c.page_id=o.page_id AND c.workspace_id=o.workspace_id AND c.state='ready'
 JOIN pages p ON p.id=o.page_id AND p.workspace_id=o.workspace_id AND p.owner_user_id=o.human_user_id AND p.owner_crew_id IS NULL AND p.archived_at IS NULL
 WHERE o.workspace_id=? AND o.chat_id=? AND o.human_user_id=? AND o.agent_id=? AND (?='' OR o.page_id=?)
 ORDER BY c.created_at DESC,c.page_id LIMIT 200`

// craftCreatedDocuments lists them, newest first. page narrows it to one.
func craftCreatedDocuments(ctx context.Context, q pageAuthQueryer, workspace, chat, human, agent, page string) ([]craftCreatedDocument, error) {
	rows, err := createdDocumentsQuery.Rows(ctx, q, workspace, chat, human, agent, page, page)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []craftCreatedDocument
	for rows.Next() {
		var d craftCreatedDocument
		if err := rows.Scan(&d.PageID, &d.Name, &d.App, &d.EditsOff, &d.Shared); err != nil {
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

// craftCreatorAgent is the live agent that made user's own document in a
// private chat of theirs; nil for anyone but its owner.
func (h *PageHandler) craftCreatorAgent(ctx context.Context, workspace, user string, rec *pageRecord) (*pageCreatorAgent, error) {
	if rec.NativeCraftApplication == "" || rec.OwnerCrewID != "" || rec.OwnerUserID != user {
		return nil, nil
	}
	var out pageCreatorAgent
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT o.agent_id,o.chat_id,c.edits_off_at IS NULL FROM craft_agent_created_documents c
 JOIN artifact_project_origins o ON o.page_id=c.page_id AND o.workspace_id=c.workspace_id
 JOIN chats ch ON ch.id=o.chat_id AND ch.workspace_id=o.workspace_id AND ch.agent_id=o.agent_id AND ch.created_by=o.human_user_id AND ch.visibility='private'
 JOIN agents a ON a.id=o.agent_id AND a.workspace_id=o.workspace_id AND a.deleted_at IS NULL AND a.expired_at IS NULL
 WHERE c.page_id=? AND c.workspace_id=? AND c.state='ready' AND o.human_user_id=?`, rec.ID, workspace, user).Scan(&out.AgentID, &out.ChatID, &out.EditsOn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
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
	if e.chat.shared {
		if tx, ok := q.(*sql.Tx); ok {
			ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
		}
		if may, err := m.human.pages.craftSharedMayChange(ctx, a, e.grant.Scope.ArtifactID); err != nil {
			return err
		} else if !may {
			// It only reads: attaching with "Allow agent edits" would change that.
			return craftNativeChatRefusal{CraftSheetReasonNotAttached}
		}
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
// the agent created in this chat or was given in Share (shared), or "" for the
// run's one attached, open or given document. doc is what the call names, "" when it names none.
//
// What the person points at comes first: with exactly one document attached to
// the message, or one open beside the chat, a call without doc means that one.
func (m *craftNativeAgentManager) chatRunTarget(ctx context.Context, a *artifactRunAuthority, doc string) (page string, viaShare bool, err error) {
	db := m.human.pages.db
	created, err := craftCreatedOfRun(ctx, db, a, "")
	if err != nil {
		return "", false, err
	}
	shared, err := m.human.pages.craftSharedOfRun(ctx, a, "")
	if err != nil || len(created)+len(shared) == 0 {
		return "", false, err
	}
	given := func(page string) bool {
		return slices.ContainsFunc(shared, func(d craftSharedDocument) bool { return d.PageID == page })
	}
	made := func(page string) bool {
		return given(page) || slices.ContainsFunc(created, func(d craftCreatedDocument) bool { return d.PageID == page })
	}
	// A question about a created document is read as every other question is.
	asked := func(page string) (bool, error) {
		_, version, err := messageAsksAbout(ctx, db, a.WorkspaceID, a.ChatID, a.HumanUserID, a.MessageID, page)
		return version > 0, err
	}
	var attached []string
	pick := func(page string) (string, bool, error) {
		if !made(page) {
			return "", false, nil
		}
		if question, err := asked(page); err != nil || question {
			return "", false, err
		}
		// Attached with "Allow agent edits", a private document may be changed for
		// this message also by an agent that otherwise only reads it.
		if slices.Contains(attached, page) && slices.ContainsFunc(shared, func(d craftSharedDocument) bool { return d.PageID == page && d.Private && !d.Write }) {
			return "", false, nil
		}
		return page, given(page), nil
	}
	rows, err := db.QueryContext(ctx, `SELECT page_id FROM artifact_run_scope WHERE run_id=? AND workspace_id=? ORDER BY page_id LIMIT 100`, a.RunID, a.WorkspaceID)
	if err != nil {
		return "", false, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", false, err
		}
		attached = append(attached, id)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return "", false, err
	}
	if doc != "" {
		return pick(doc)
	}
	switch len(attached) {
	case 0:
	case 1:
		return pick(attached[0])
	default:
		return "", false, nil
	}
	err = db.QueryRowContext(ctx, `SELECT page_id FROM craft_agent_message_documents WHERE message_id=? AND workspace_id=? AND chat_id=? AND human_user_id=?`,
		a.MessageID, a.WorkspaceID, a.ChatID, a.HumanUserID).Scan(&page)
	if err == nil {
		return pick(page)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if len(created) == 1 {
		return created[0].PageID, given(created[0].PageID), nil
	}
	if len(created) == 0 {
		// The one file the agent was given earlier stays what it was.
		if id, ok, err := m.chatRunGivenFile(ctx, a); err != nil || ok && !given(id) {
			return "", false, err
		}
		if len(shared) == 1 {
			return shared[0].PageID, true, nil
		}
	}
	for _, d := range shared {
		if !slices.ContainsFunc(created, func(c craftCreatedDocument) bool { return c.PageID == d.PageID }) {
			created = append(created, d.craftCreatedDocument)
		}
	}
	return "", false, errCraftNameDocument{created}
}

// chatRunGivenFile is chatRunAgentFile outside a transaction.
func (m *craftNativeAgentManager) chatRunGivenFile(ctx context.Context, a *artifactRunAuthority) (string, bool, error) {
	tx, err := m.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback()
	id, ok := chatRunAgentFile(ctx, tx, a)
	return id, ok, nil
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

// craftAgentCreatedLines are the documents the agent created in this chat and
// those shared with it, for op documents, without the one already listed.
func (m *craftNativeAgentManager) craftAgentCreatedLines(ctx context.Context, a *artifactRunAuthority, listed string) ([]craftAgentDocumentLine, error) {
	db := m.human.pages.db
	created, err := craftCreatedOfRun(ctx, db, a, "")
	if err != nil {
		return nil, err
	}
	shared, err := m.human.pages.craftSharedOfRun(ctx, a, "")
	if err != nil {
		return nil, err
	}
	question := false
	if len(created)+len(shared) > 0 {
		if question, err = craftMessageIsQuestion(ctx, db, a); err != nil {
			return nil, err
		}
	}
	lines := []craftAgentDocumentLine{}
	flags := craftagent.DBFlags{DB: db}
	add := func(d craftCreatedDocument, source craftagent.Source, write bool) error {
		if d.PageID == listed || !craftMessageDocumentOpenFor(ctx, db, m.human.pages.instanceAgents, a.WorkspaceID, d.PageID) {
			return nil
		}
		var head int64
		if err := db.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, a.WorkspaceID, d.PageID).Scan(&head); err != nil {
			return err
		}
		line := craftAgentDocumentLine{PageID: d.PageID, App: d.App, Format: craftAgentFormat(d.App, d.Name), Name: d.Name, Version: head,
			Source: source, Write: write && !question, Enabled: flags.Enabled(ctx, a.WorkspaceID, d.App)}
		if adapter, ok := m.config.CraftAgents.Lookup(d.App); ok {
			line.Handoff = adapter.Handoff(craftagent.Document{WorkspaceID: a.WorkspaceID, PageID: d.PageID, App: d.App, Format: line.Format, Name: d.Name, Head: head})
		}
		if d.App == craftapps.PDF {
			line.MadeFrom = craftMadeFromOf(ctx, db, a.WorkspaceID, d.PageID)
		}
		lines = append(lines, line)
		return nil
	}
	for _, d := range created {
		if slices.ContainsFunc(shared, func(s craftSharedDocument) bool { return s.PageID == d.PageID }) {
			continue // Share decides
		}
		if err := add(d, craftagent.SourceCreated, !d.EditsOff && !d.Shared); err != nil {
			return nil, err
		}
	}
	for _, d := range shared {
		write, err := m.human.pages.craftSharedMayChange(ctx, a, d.PageID)
		if err == nil {
			err = add(d.craftCreatedDocument, craftagent.SourceShared, write)
		}
		if err != nil {
			return nil, err
		}
	}
	// What a PDF was made from is said to a run that has that document too.
	for i := range lines {
		from := lines[i].MadeFrom
		if from != nil && from.PageID != listed && !slices.ContainsFunc(lines, func(l craftAgentDocumentLine) bool { return l.PageID == from.PageID }) {
			lines[i].MadeFrom = nil
		}
	}
	return lines, nil
}
