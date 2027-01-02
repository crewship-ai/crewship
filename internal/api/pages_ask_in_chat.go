package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// "Ask in chat" from an artifact.
//
// A question carries the artifact as page_context with mode "ask". An agent
// with its own live grant answers it with that grant. Without one, the
// person may still ask about what they can read themselves: in their own
// private chat with the agent, where the workspace lets agents use artifacts
// there (the same flag, instance switch and crew policy as every other chat
// run), that one message's run reads that one artifact, never above the
// person's reach as an ordinary member. Nothing is granted to the agent and
// no policy default changes.
//
// Either way the run only reads the artifact, whatever wider grant the agent
// holds, and only in the version the question is about. A question about a
// version that is gone or no longer the person's to read is refused; no other
// version is read in its place. Work the answer hands on, to another agent or
// to a routine, does not write the artifact either, however far it is handed.
//
// The message's artifact is kept in craft_agent_message_documents (source
// open_document: what the message is about, read only), which goes with the
// message and its chat.

// Why no agent can read the artifact for this person (pageAskWire.Reason).
const (
	pageAskAccessOff   = "agent_access_off"
	pageAskPolicy      = "agent_policy"
	pageAskUnsupported = "unsupported"
	pageAskPersonal    = "personal_only"
	pageAskRoleOnly    = "role_only"
	pageAskNoAgents    = "no_agents"
)

type pageAskAgentWire struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// pageAskWire tells the caller, before they ask, which agents would be able
// to read this page from the caller's own new chat. It is advice: the send
// and every read of the run check again.
type pageAskWire struct {
	Agents []pageAskAgentWire `json:"agents"`
	Reason string             `json:"reason,omitempty"`
}

// pageAskOpen says whether the person may hand this artifact, read only, to
// an agent in their own private chat. reason is "" when they may. The crew's
// policy is a separate check (pageAskCrewAllowed).
func (h *PageHandler) pageAskOpen(ctx context.Context, workspace, userID string, rec *pageRecord) (craft bool, reason string, err error) {
	q := h.pageAuthReader(ctx)
	var app string
	switch err = q.QueryRowContext(ctx, `SELECT application_id FROM craft_native_documents WHERE workspace_id=? AND page_id=?`, workspace, rec.ID).Scan(&app); {
	case err == nil:
		craft = true
		if !craftMessageDocumentOpenFor(ctx, q, h.instanceAgents, workspace, rec.ID) {
			return craft, pageAskAccessOff, nil
		}
		// As chatRunAccepts: a Sheet always, any other application by its flag.
		if app != craftapps.Sheet {
			on, err := featureflags.IsEnabledWith(ctx, q, workspace, craftagent.FlagKey(app))
			if err != nil {
				return craft, "", err
			}
			if !on {
				return craft, pageAskAccessOff, nil
			}
		}
		// The Craft agent tools open a document of the person's own space only.
		if !craftNativePersonalSpace(rec, userID) {
			return craft, pageAskPersonal, nil
		}
	case errors.Is(err, sql.ErrNoRows):
		if !rec.HasDocument && !h.artifactRunFamilyEnabled(ctx, workspace, rec.ID) {
			return craft, pageAskUnsupported, nil
		}
		if !h.artifactRunModesOn(ctx, workspace) {
			return craft, pageAskAccessOff, nil
		}
	default:
		return craft, "", err
	}
	viewer, err := h.delegableViewer(ctx, workspace, userID)
	if err != nil {
		return craft, "", err
	}
	ok, err := h.delegableRead(ctx, workspace, rec.ID, viewer)
	if err != nil {
		return craft, "", err
	}
	if !ok {
		return craft, pageAskRoleOnly, nil
	}
	return craft, "", nil
}

// pageAskCrewAllowed is the workspace policy ceiling the run itself is held to.
func (h *PageHandler) pageAskCrewAllowed(ctx context.Context, workspace, crew string, craft bool) bool {
	if crew == "" {
		return false
	}
	if craft {
		return h.artifactChatSheetPolicyAllows(ctx, workspace, crew)
	}
	return h.artifactScopedPolicyAllows(ctx, workspace, crew)
}

// admitPageAsk checks the question's artifact and version against the sending
// person and, when message is set, records them for that message's run. Every
// refusal is chatbridge.ErrPageChatAccess, so none tells that a page exists;
// only a person who may read the page learns that the version is not theirs
// (chatbridge.ErrPageAskVersion). It returns the version the run will read.
func (h *PageHandler) admitPageAsk(ctx context.Context, receipt *chataudience.Receipt, message, slug string, version int64) (*pageRecord, int64, error) {
	denied := chatbridge.ErrPageChatAccess
	if receipt == nil || slug == "" || len(slug) > 128 ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return nil, 0, denied
	}
	if user := UserFromContext(ctx); user != nil && user.ID != receipt.UserID {
		return nil, 0, denied
	}
	ctx = withDelegationUser(context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID), receipt.UserID)
	// The agent's own grant also admits a question (a Panel Page, or with
	// agent access to artifacts off). It is read before the transaction: this
	// only admits a read, which the run's own checks decide again.
	_, grantErr := h.ResolvePageChatContext(ctx, receipt.WorkspaceID, receipt.UserID, receipt.AgentID, slug)
	if grantErr != nil && !errors.Is(grantErr, denied) {
		return nil, 0, grantErr
	}
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	if message != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE workspace_members SET role=role WHERE workspace_id=? AND user_id=?`, receipt.WorkspaceID, receipt.UserID); err != nil {
			return nil, 0, err
		}
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if current, err := chataudience.RevalidateOriginalUserQuery(ctx, tx, receipt); err != nil || current == nil {
		return nil, 0, denied
	}
	if !ownPrivateChatMessage(ctx, tx, receipt, message) {
		return nil, 0, denied
	}
	var crew string
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(crew_id,'') FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL AND expired_at IS NULL`, receipt.AgentID, receipt.WorkspaceID).Scan(&crew); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, 0, denied
		}
		return nil, 0, err
	}
	rec, err := h.loadPageForRead(ctx, receipt.WorkspaceID, slug)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, denied
	}
	if err != nil {
		return nil, 0, err
	}
	craft, reason, err := h.pageAskOpen(ctx, receipt.WorkspaceID, receipt.UserID, rec)
	if err != nil {
		return nil, 0, err
	}
	if grantErr != nil && (reason != "" || !h.pageAskCrewAllowed(ctx, receipt.WorkspaceID, crew, craft)) {
		return nil, 0, denied
	}
	if version, err = h.pageAskVersion(ctx, tx, receipt.WorkspaceID, receipt.UserID, rec, version); err != nil {
		return nil, 0, err
	}
	if message == "" {
		return rec, version, nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,version,created_at)
 VALUES(?,?,?,?,?,?,NULLIF(?,0),?) ON CONFLICT(message_id,workspace_id) DO UPDATE SET version=excluded.version
 WHERE version IS NULL AND page_id=excluded.page_id AND source=excluded.source`,
		message, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, rec.ID, craftMessageDocumentOpen, version, tsformat.Format(time.Now().UTC())); err != nil {
		return nil, 0, err
	}
	// An exact retry is the same artifact and version; any other for this
	// message is not.
	asked, recorded, err := messageAsksAbout(ctx, tx, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, message, rec.ID)
	if err != nil {
		return nil, 0, err
	}
	if !asked || recorded != version {
		return nil, 0, denied
	}
	return rec, version, tx.Commit()
}

// pageAskVersion decides which version a question is about, from what the
// person may read as an ordinary member. requested 0 is the version they see
// by default. The answer is 0 only for content without versions and for the
// live canvas of a Design.
func (h *PageHandler) pageAskVersion(ctx context.Context, q pageAuthQueryer, workspace, userID string, rec *pageRecord, requested int64) (int64, error) {
	var contentType string
	var latest, shared int64
	err := q.QueryRowContext(ctx, `SELECT content_type,latest_version,shared_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, workspace, rec.ID).Scan(&contentType, &latest, &shared)
	if errors.Is(err, sql.ErrNoRows) {
		if requested != 0 {
			return 0, chatbridge.ErrPageAskVersion
		}
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	owner := rec.OwnerUserID != "" && rec.OwnerUserID == userID
	editor := false
	if !owner {
		if contentType == "artifact_project" {
			viewer, err := h.delegableViewer(ctx, workspace, userID)
			if err != nil {
				return 0, err
			}
			editor = h.artifactProjectHumanEditor(ctx, artifacts.VersionKey{WorkspaceID: workspace, PageID: rec.ID}, rec, viewer)
		} else if editor, err = h.delegableEdit(ctx, workspace, userID, rec); err != nil {
			return 0, err
		}
	}
	design := contentType == "design"
	version := requested
	if version == 0 {
		switch {
		case design && (owner || editor):
			return 0, nil
		case owner || editor:
			version = latest
		default:
			version = shared
		}
	}
	allowed := version == shared
	switch {
	case design:
		allowed = allowed || owner || editor
	case contentType == "artifact_project":
		allowed = allowed || owner || editor && version == latest
	default:
		// The Craft agent tools read the current document only.
		allowed = version == latest && (allowed || owner || editor)
	}
	if version < 1 || !allowed {
		return 0, chatbridge.ErrPageAskVersion
	}
	var kept int
	if err = q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions WHERE workspace_id=? AND page_id=? AND version=?`, workspace, rec.ID, version).Scan(&kept); err != nil {
		return 0, err
	}
	if kept == 0 {
		return 0, chatbridge.ErrPageAskVersion
	}
	return version, nil
}

// messageAsksAbout: the person's message in this chat is about this page, in
// this version (0: none was recorded).
func messageAsksAbout(ctx context.Context, q pageAuthQueryer, workspace, chat, user, message, page string) (bool, int64, error) {
	if message == "" {
		return false, 0, nil
	}
	var version int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(version,0) FROM craft_agent_message_documents WHERE message_id=? AND workspace_id=? AND chat_id=? AND human_user_id=? AND page_id=? AND source=?`,
		message, workspace, chat, user, page, craftMessageDocumentOpen).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	return err == nil, version, err
}

// errPageQuestionVersion refuses a read of any version but the question's.
type errPageQuestionVersion struct {
	version int64
	gone    bool
}

func (e errPageQuestionVersion) Error() string {
	if e.version == 0 && e.gone {
		return "The person asked about the current content of this artifact, which they can't open any more. Nothing was read. Tell them, and don't answer from another version."
	}
	if e.version == 0 {
		return "The person asked about the current content of this artifact. This run reads only that: leave the version out."
	}
	if e.gone {
		return fmt.Sprintf("The person asked about version %d of this artifact, which can't be read any more. Nothing was read. Tell them, and don't answer from another version.", e.version)
	}
	return fmt.Sprintf("The person asked about version %d of this artifact. This run reads only that version.", e.version)
}

// questionVersion is the version this read of the run must use: requested
// itself unless the run reaches the page only as its question. It decides no
// access; the read that follows does.
func (h *PageHandler) questionVersion(ctx context.Context, a *artifactRunAuthority, slug string, requested int64) (int64, error) {
	if a == nil || a.Unattended {
		return requested, nil
	}
	rec, err := h.loadPageForRead(ctx, a.WorkspaceID, slug)
	if errors.Is(err, sql.ErrNoRows) {
		return requested, nil
	}
	if err != nil {
		return 0, err
	}
	reach, _, err := h.artifactRunReach(ctx, a, rec)
	if err != nil || reach != runReachAsked {
		return requested, err
	}
	_, version, err := messageAsksAbout(ctx, h.pageAuthReader(ctx), a.WorkspaceID, a.ChatID, a.HumanUserID, a.MessageID, rec.ID)
	if err != nil {
		return requested, err
	}
	if requested != 0 && requested != version {
		return 0, errPageQuestionVersion{version: version}
	}
	viewer, err := h.delegableViewer(ctx, a.WorkspaceID, a.HumanUserID)
	if err != nil {
		return 0, err
	}
	// Without access the read itself refuses, saying nothing of the page.
	if ok, err := h.delegableRead(ctx, a.WorkspaceID, rec.ID, viewer); err != nil || !ok {
		return version, err
	}
	readable, err := h.pageAskVersion(ctx, h.pageAuthReader(ctx), a.WorkspaceID, a.HumanUserID, rec, version)
	if errors.Is(err, chatbridge.ErrPageAskVersion) || err == nil && readable != version {
		// For the live canvas: the person now sees only a shared version.
		return 0, errPageQuestionVersion{version: version, gone: true}
	}
	return version, err
}

type questionReadKey struct{}

// questionRead limits what a read says about other versions: their list and
// their comments stay out of an answer about one version.
type questionRead struct{ version int64 }

// withQuestionRead marks the read of a run that reaches the page as its
// question; version is what questionVersion answered.
func (h *PageHandler) withQuestionRead(ctx context.Context, a *artifactRunAuthority, slug string, version int64) (context.Context, error) {
	if a == nil || a.Unattended {
		return ctx, nil
	}
	rec, err := h.loadPageForRead(ctx, a.WorkspaceID, slug)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil
	}
	if err != nil {
		return ctx, err
	}
	reach, _, err := h.artifactRunReach(ctx, a, rec)
	if err != nil || reach != runReachAsked {
		return ctx, err
	}
	return context.WithValue(ctx, questionReadKey{}, questionRead{version: version}), nil
}

// questionVersions keeps of a version list what the question may know.
func questionVersions(ctx context.Context, versions []artifacts.VersionInfo) []artifacts.VersionInfo {
	asked, ok := ctx.Value(questionReadKey{}).(questionRead)
	if !ok {
		return versions
	}
	kept := []artifacts.VersionInfo{}
	for _, v := range versions {
		if v.Version == asked.version {
			kept = append(kept, v)
		}
	}
	return kept
}

// replyQuestionVersion answers a refusal of questionVersion; false for others.
func replyQuestionVersion(w http.ResponseWriter, err error) bool {
	var refused errPageQuestionVersion
	if !errors.As(err, &refused) {
		return false
	}
	replyCode(w, http.StatusConflict, "question_version", refused.Error())
	return true
}

// questionToolReads are the artifact tool operations that read one version.
var questionToolReads = map[string]bool{
	"artifact_slides_read": true, "artifact_export_pdf": true, "artifact_files_list": true, "artifact_data_read": true,
	"artifact_data_collections": true, "artifact_versions": true, "artifact_comments": true,
}

// questionToolPayload names the question's version in a read's payload.
func (h *PageHandler) questionToolPayload(ctx context.Context, a *artifactRunAuthority, slug string, payload json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	var requested, since int64
	if json.Unmarshal(payload, &fields) != nil || fields == nil ||
		len(fields["version"]) > 0 && json.Unmarshal(fields["version"], &requested) != nil ||
		len(fields["since"]) > 0 && json.Unmarshal(fields["since"], &since) != nil || requested < 0 {
		return payload, nil // the operation's own decoder refuses it
	}
	version, err := h.questionVersion(ctx, a, slug, requested)
	if err != nil {
		return nil, err
	}
	if since > 0 && since != version {
		// Changes since another version would describe that version too.
		if _, err = h.questionVersion(ctx, a, slug, since); err != nil {
			return nil, err
		}
	}
	if version == requested {
		return payload, nil
	}
	if fields["version"], err = json.Marshal(version); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// pageQuestionLive: a live run of this agent answers a question about the
// page, or does work that came from such an answer, so the agent does not
// write it now. An empty agent stands for any agent of the crew. run is
// the calling run when its token proved it: work handed on from a question then
// holds only itself, not the agent's other work. Without one this holds for
// everything the agent does meanwhile.
func (h *PageHandler) pageQuestionLive(ctx context.Context, workspace, crew, agent, run, page string) (bool, error) {
	agent, crew = strings.TrimSpace(agent), strings.TrimSpace(crew)
	if agent == "" && crew == "" {
		return false, nil
	}
	var live bool
	args := []any{workspace, page, craftMessageDocumentOpen, agent, agent, agent, crew, int64(pageQuestionRunMargin / time.Second)}
	q := h.pageAuthReader(ctx)
	for _, of := range []func(string) string{pageQuestionOfMessage, pageQuestionOfDeletedMessage} {
		if err := q.QueryRowContext(ctx, of(pageQuestionLiveSQL), args...).Scan(&live); err != nil || live {
			return live, err
		}
		if err := q.QueryRowContext(ctx, of(pageQuestionHandedOnSQL), append(args, run)...).Scan(&live); err != nil || live {
			return live, err
		}
	}
	return false, nil
}

// The question queries read the message's own record. When the message is
// deleted, its record moves to page_question_holds, which has the same columns,
// so that the work it started stays held.
func pageQuestionOfMessage(query string) string { return query }

func pageQuestionOfDeletedMessage(query string) string {
	return strings.ReplaceAll(query, "craft_agent_message_documents", "page_question_holds")
}

// pageQuestionRoutine: the routine run that makes this call came from a
// question about the page, or the version it runs did. Such a routine does not
// write the page, even as its panel's producer. origin is what the host sent
// with the call; a nested routine has no row of its own to read it from.
func (h *PageHandler) pageQuestionRoutine(ctx context.Context, workspace, origin, run, page string) (bool, error) {
	var asked bool
	for _, of := range []func(string) string{pageQuestionOfMessage, pageQuestionOfDeletedMessage} {
		if err := h.pageAuthReader(ctx).QueryRowContext(ctx, of(pageQuestionRoutineSQL),
			workspace, page, craftMessageDocumentOpen, origin, strings.TrimSpace(run)).Scan(&asked); err != nil || asked {
			return asked, err
		}
	}
	return false, nil
}

const pageQuestionRoutineSQL = `SELECT EXISTS(SELECT 1 FROM execution_origins o
 ` + pageQuestionOriginJoinSQL + `
 WHERE o.workspace_id=?1 AND o.id IN (?4,(SELECT p.chat_origin_id FROM pipeline_runs p WHERE p.id=?5 AND p.workspace_id=?1)))`

// pageQuestionLiveSQL starts from the page's questions (CROSS JOIN keeps that
// order) and finds each one's run through idx_journal_run_started_chat. The
// index is named, because the planner otherwise reads every started run of
// the workspace, and +d.chat_id drops the column's TEXT affinity, which would
// keep the index from being searched. So a
// page nobody asked about costs one index probe however long the journal is.
// json_valid is that index's own guard: a damaged entry is not in it. A run
// whose end was never recorded holds the page until the end it was given when it
// started (agent_run_ends), or, without that, only as long as the agent may
// run: its own timeout (30 minutes when it has none) and the margin. A run without a
// time limit has a record that never passes, so only its journaled end ends it.
const pageQuestionLiveSQL = `SELECT EXISTS(SELECT 1 FROM craft_agent_message_documents d
 CROSS JOIN journal_entries s INDEXED BY idx_journal_run_started_chat
 WHERE d.page_id=?2 AND d.workspace_id=?1 AND d.source=?3
  AND s.entry_type='run.started' AND json_valid(s.payload) AND json_extract(s.payload, '$.chat_id')=+d.chat_id
  AND s.workspace_id=d.workspace_id AND json_extract(s.payload,'$.trigger_message_id')=d.message_id
  AND ` + pageQuestionRunSQL + `
  AND ` + pageQuestionNotAttachedSQL + `)`

// pageQuestionRunSQL: s is a live run of the agent (or crew) that is asked for.
const pageQuestionRunSQL = `((?4<>'' AND s.agent_id=?5) OR (?6='' AND s.crew_id=?7))
  AND COALESCE((SELECT unixepoch(n.ends_at) FROM agent_run_ends n WHERE n.run_id=s.trace_id AND n.workspace_id=s.workspace_id),
   unixepoch(s.ts) + ?8 + COALESCE((SELECT NULLIF(MAX(a.timeout_seconds,0),0) FROM agents a WHERE a.id=s.agent_id),1800)) >= unixepoch('now')
  AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=s.trace_id AND e.workspace_id=s.workspace_id
   AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop'))`

// pageQuestionNotAttachedSQL: the message did not also attach the page to be
// worked on.
const pageQuestionNotAttachedSQL = `NOT EXISTS(SELECT 1 FROM artifact_message_refs r WHERE r.message_id=d.message_id AND r.workspace_id=d.workspace_id AND r.page_id=d.page_id)`

// pageQuestionOriginJoinSQL: d is the question about the page that work with
// origin o came from, or that the routine doing it was saved from. An origin is
// kept through every further handover.
const pageQuestionOriginJoinSQL = runauthority.OriginSourcesJoinSQL + `
 CROSS JOIN craft_agent_message_documents d ON d.message_id=q.trigger_message_id AND d.workspace_id=q.workspace_id AND d.chat_id=q.chat_id
  AND d.page_id=?2 AND d.source=?3 AND ` + pageQuestionNotAttachedSQL

// pageQuestionHandedOnSQL finds live work that came from a question about the
// page. A run records only its origin, so this reads the workspace's runs
// started within the longest time an agent may run, and only for a page with a
// question: the first row source is empty for every other page, which ends the
// query there. ?9 is the proven calling run: while it is live, only it counts.
const pageQuestionHandedOnSQL = `SELECT EXISTS(SELECT 1 FROM
  (SELECT 1 FROM craft_agent_message_documents WHERE page_id=?2 AND workspace_id=?1 AND source=?3 LIMIT 1) asked
 CROSS JOIN journal_entries s INDEXED BY idx_journal_ws_type_ts
 CROSS JOIN execution_origins o ON o.id=CASE WHEN json_valid(s.payload) THEN json_extract(s.payload,'$.chat_origin_id') END AND o.workspace_id=s.workspace_id
 ` + pageQuestionOriginJoinSQL + `
 WHERE s.workspace_id=?1 AND s.entry_type='run.started'
  AND s.ts>=MIN(strftime('%Y-%m-%dT%H:%M:%S','now','-'||(?8+(SELECT MAX(1800,COALESCE(MAX(timeout_seconds),0)) FROM agents WHERE workspace_id=?1))||' seconds'),
   COALESCE((SELECT MIN(j.ts) FROM agent_run_ends n CROSS JOIN journal_entries j INDEXED BY idx_journal_ws_trace ON j.workspace_id=n.workspace_id AND j.trace_id=n.run_id AND j.entry_type='run.started' WHERE n.workspace_id=?1 AND n.ends_at>=strftime('%Y-%m-%dT%H:%M:%S','now')),'9'))
  AND ` + pageQuestionRunSQL + `
  AND (?9='' OR s.trace_id=?9 OR NOT EXISTS(SELECT 1 FROM journal_entries c WHERE c.trace_id=?9 AND c.workspace_id=?1 AND c.agent_id=?4 AND c.entry_type='run.started'
   AND NOT EXISTS(SELECT 1 FROM journal_entries e WHERE e.trace_id=c.trace_id AND e.workspace_id=c.workspace_id
    AND e.entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop')))))`

// pageQuestionRunMargin is the time a run may need outside its own timeout:
// preparing the container and its environment.
const pageQuestionRunMargin = 15 * time.Minute

// pageQuestionSourceText refuses the unpublished source of a Page while the
// agent answers a question about it or does work that came from the answer.
const pageQuestionSourceText = "The person's message asks about this Page as it is shown, so its source and unpublished draft are not read or changed for that answer or for work handed on from it. Answer from the Page itself; to work on the source they send a message that asks for it."

const pageQuestionReadOnlyText = "The person's message asks about this Page, so it is read only for that answer and for work handed on from it. Nothing was changed. Answer the question; to change the Page they send a message that asks for the change."

// ResolvePageAsk admits a question about an artifact, with the agent's own
// grant or with the asking person's own read access.
func (h *PageHandler) ResolvePageAsk(ctx context.Context, receipt *chataudience.Receipt, slug string, version int64) (chatbridge.PageChatContext, error) {
	rec, version, err := h.admitPageAsk(ctx, receipt, "", slug, version)
	if err != nil {
		return chatbridge.PageChatContext{}, err
	}
	out := h.pageChatContextOf(ctx, receipt.WorkspaceID, rec)
	out.Mode, out.Version = chatbridge.PageModeAsk, version
	return out, nil
}

// RecordPageAsk binds the stored message to its artifact and version, checked
// again.
func (h *PageHandler) RecordPageAsk(ctx context.Context, receipt *chataudience.Receipt, message, pageID string, version int64) error {
	if message == "" || !artifactRefID.MatchString(pageID) {
		return chatbridge.ErrPageChatAccess
	}
	_, _, err := h.admitPageAsk(ctx, receipt, message, "@"+pageID, version)
	return err
}

// pageAskFor lists the agents the caller could ask about rec in a new chat.
// The agent of the chat the artifact came from is first.
func (h *PageHandler) pageAskFor(ctx context.Context, workspace, userID string, rec *pageRecord) (pageAskWire, error) {
	out := pageAskWire{Agents: []pageAskAgentWire{}}
	craft, reason, err := h.pageAskOpen(ctx, workspace, userID, rec)
	if err != nil {
		return out, err
	}
	grants, err := h.loadPageGrantRecords(ctx, workspace, rec)
	if err != nil {
		return out, err
	}
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT a.id,a.slug,a.name,COALESCE(a.crew_id,'') FROM agents a
 JOIN workspace_members wm ON wm.workspace_id=a.workspace_id AND wm.user_id=?
 WHERE a.workspace_id=? AND a.deleted_at IS NULL AND a.expired_at IS NULL AND a.status<>'PENDING_REVIEW'
   AND (wm.access_mode='trusted' OR EXISTS(SELECT 1 FROM live_access_grants g WHERE g.member_id=wm.id AND g.resource_kind='agent' AND g.agent_id=a.id AND g.operation='chat'))
 ORDER BY EXISTS(SELECT 1 FROM artifact_project_origins o WHERE o.page_id=? AND o.workspace_id=a.workspace_id AND o.agent_id=a.id AND o.human_user_id=wm.user_id) DESC, lower(a.name), a.id`,
		userID, workspace, rec.ID)
	if err != nil {
		return out, err
	}
	type candidate struct {
		pageAskAgentWire
		crew string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.ID, &c.Slug, &c.Name, &c.crew); err != nil {
			rows.Close()
			return out, err
		}
		all = append(all, c)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	crews := map[string]bool{}
	for _, c := range all {
		allowed := len(pageAccessAgentPaths(c.ID, grants)) > 0
		if !allowed && reason == "" {
			known := false
			if allowed, known = crews[c.crew]; !known {
				allowed = h.pageAskCrewAllowed(ctx, workspace, c.crew, craft)
				crews[c.crew] = allowed
			}
		}
		if allowed {
			out.Agents = append(out.Agents, c.pageAskAgentWire)
		}
	}
	if len(out.Agents) == 0 {
		switch {
		case len(all) == 0:
			out.Reason = pageAskNoAgents
		case reason != "":
			out.Reason = reason
		default:
			out.Reason = pageAskPolicy
		}
	}
	return out, nil
}
