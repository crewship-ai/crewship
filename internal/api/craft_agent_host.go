package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"path"
	"strings"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/storageheadroom"
)

// The host side of craftagent for every application except GridCraft:
// binding a chat run to its document, and the Store, Leases, Ledger and
// Auditor the shared Service needs, over the same NativeStore, lease service
// and journal the editors use.

// chatRunAccepts says which applications a chat run binds: the Sheet always
// (the craft_sheet_* and GridCraft MCP paths), any other application only
// with a registered craftagent adapter and its workspace flag on. With every
// flag off the binding is exactly what it was before craftagent.
func (m *craftNativeAgentManager) chatRunAccepts(ctx context.Context, q featureflags.RowQuerier, workspaceID, app string) bool {
	if app == craftapps.Sheet {
		return true
	}
	if _, ok := m.config.CraftAgents.Lookup(app); !ok {
		return false
	}
	on, err := featureflags.IsEnabledWith(ctx, q, workspaceID, craftagent.FlagKey(app))
	return err == nil && on
}

// craftAgentDocumentBytes is the document of a version kept as one file (a
// file application's document.<ext>, Word's document.json).
func craftAgentDocumentBytes(m artifacts.VersionManifest) ([]byte, error) {
	file, ok := m.Files[m.EntryPoint]
	if !ok || len(m.Files) != 1 {
		return nil, mooring.ErrNativeProfile
	}
	return file.Content, nil
}

// craftAgentFormat is the format a document is offered as: the extension of
// its name when the application keeps that kind, else the application's
// first kind; Word is docx.
func craftAgentFormat(app, title string) string {
	if app == craftapps.Word {
		return "docx"
	}
	a, ok := craftapps.Lookup(app)
	if !ok {
		return ""
	}
	if k, ok := a.FileKindOf(title); ok {
		return k.Extension
	}
	return strings.TrimPrefix(path.Ext(strings.ToLower(title)), ".")
}

// bindCraftAgentGeneric binds a chat run entry of an application other than
// GridCraft to its registered adapter and the host's shared machinery.
func (m *craftNativeAgentManager) bindCraftAgentGeneric(ctx context.Context, e *craftNativeAgentEntry, a *artifactRunAuthority) (*craftagent.Service, craftagent.Binding, craftagent.Adapter, *craftagent.Refusal) {
	none := craftagent.Binding{}
	app := e.grant.Application
	adapter, ok := m.config.CraftAgents.Lookup(app)
	if !ok {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	if err := m.toolAuthority(ctx, e); err != nil {
		return nil, none, nil, m.craftBindingRefusal(ctx, a, e.grant.Scope.ArtifactID, err)
	}
	if !m.human.apps.agentsAllow(ctx, app, craftapps.OpAlways) {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	qualified, ok := m.documents.resolveDocument(app, e.grant.Proof.pin)
	if !ok {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	cfg := qualified.application.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = m.human.enabled, m.human.leases, m.human.authorizeNative
	cfg.Published = m.human.versionPublished()
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	versions, _, err := store.Versions(ctx, e.grant.Scope, 1)
	if err != nil || len(versions) == 0 {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	var title string
	_ = m.human.pages.db.QueryRowContext(ctx, `SELECT name FROM pages WHERE id=? AND workspace_id=?`, e.grant.Scope.ArtifactID, e.grant.Scope.WorkspaceID).Scan(&title)
	source, write, propose, consent := m.craftAgentAccess(ctx, e)
	b := craftagent.Binding{
		WorkspaceID: a.WorkspaceID, UserID: a.HumanUserID, AgentID: a.AgentID, CrewID: a.CrewID, RunID: a.RunID, ChatID: a.ChatID, MessageID: a.MessageID,
		Document: craftagent.Document{WorkspaceID: a.WorkspaceID, PageID: e.grant.Scope.ArtifactID, App: app, Format: craftAgentFormat(app, title), Name: title, Head: versions[0].Version, EnginePin: store.EnginePin()},
		Source:   source, Write: write, Propose: propose, ConsentVersion: consent,
	}
	engine, err := craftNativeProfileEngine(qualified.profile)
	if err != nil {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	var author string
	_ = m.human.pages.db.QueryRowContext(ctx, `SELECT name FROM agents WHERE id=? AND workspace_id=?`, a.AgentID, a.WorkspaceID).Scan(&author)
	adapter = craftagent.EngineScoped{Adapter: adapter, Engine: engine, Author: author}
	host := &craftAgentHost{m: m, e: e, store: store}
	svc := &craftagent.Service{Flags: craftagent.DBFlags{DB: m.human.pages.db}, Store: host, Leases: host, Ledger: &craftAgentDBLedger{m: m}, Auditor: host, Notifier: host, Confirmations: &craftAgentConfirmations{m: m}, Copies: host}
	if e.chat == nil {
		// A task has no chat card to ask in and makes no other document: what
		// a person must decide about becomes a proposal.
		svc.Confirmations, svc.Copies, svc.Proposals = nil, nil, host
	}
	return svc, b, adapter, nil
}

// craftAgentAccess says how the entry reached its document and what it may do.
func (m *craftNativeAgentManager) craftAgentAccess(ctx context.Context, e *craftNativeAgentEntry) (source craftagent.Source, write, propose bool, consentVersion int64) {
	mandate := m.directMandate(ctx, e)
	if e.chat == nil {
		// The person's instruction for this task is the consent (Q16).
		propose = errors.Is(mandate, errCraftNativeAgentProposalRequired)
		return craftagent.SourceTask, mandate == nil || propose, propose, 0
	}
	source = craftagent.SourceAttached
	switch {
	case e.chat.shared:
		source = craftagent.SourceShared
	case e.chat.made:
		source = craftagent.SourceCreated
	case e.chat.messageDocument:
		source = craftagent.SourceOpen
	case e.chat.viaAgentFiles:
		source = craftagent.SourceChatFile
	}
	return source, !e.chat.viaAgentFiles && mandate == nil && m.chatRunWritable(ctx, e), false, e.chat.consentVersion
}

// craftAgentHost implements craftagent.Store, Leases and Auditor for one
// bound chat run entry. Every method re-derives the run's authority first.
type craftAgentHost struct {
	m     *craftNativeAgentManager
	e     *craftNativeAgentEntry
	store *mooring.NativeStore
	// pictures are the files the call reads, or nil.
	pictures *craftRunPictures
}

func (h *craftAgentHost) authorised(ctx context.Context) error {
	if h.m.toolAuthority(ctx, h.e) != nil {
		return craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	return nil
}

func (h *craftAgentHost) Head(ctx context.Context, _ craftagent.Binding) (int64, []byte, error) {
	if err := h.authorised(ctx); err != nil {
		return 0, nil, err
	}
	state, err := h.store.Read(ctx, h.e.grant.Scope)
	if err != nil {
		return 0, nil, craftAgentStoreRefusal(err)
	}
	raw, err := craftAgentDocumentBytes(state.Manifest)
	if err != nil {
		return 0, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if _, proposed, err := h.openProposal(ctx, state.LatestVersion); err != nil {
		return 0, nil, err
	} else if proposed != nil {
		raw = proposed
	}
	// What the import left out stays the page's even after a save that dropped
	// the document's own record: the adapter reads it as not writable.
	recorded, err := h.store.ImportLoss(ctx, h.e.grant.Scope)
	if err != nil {
		return 0, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	if raw, err = mooring.WithImportLoss(raw, recorded); err != nil {
		return 0, nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return state.LatestVersion, raw, nil
}

func (h *craftAgentHost) ReadVersion(ctx context.Context, _ craftagent.Binding, version int64) ([]byte, error) {
	if err := h.authorised(ctx); err != nil {
		return nil, err
	}
	manifest, _, err := h.store.ReadVersion(ctx, h.e.grant.Scope, version)
	if err != nil {
		return nil, craftAgentStoreRefusal(err)
	}
	return craftAgentDocumentBytes(manifest)
}

func (h *craftAgentHost) Save(ctx context.Context, b craftagent.Binding, lease craftagent.LeaseToken, base int64, candidate []byte, rec craftagent.AuditRecord) (craftagent.Saved, error) {
	if err := h.authorised(ctx); err != nil {
		return craftagent.Saved{}, err
	}
	if err := h.m.directMandate(ctx, h.e); err != nil {
		if errors.Is(err, errCraftNativeAgentProposalRequired) {
			return craftagent.Saved{}, craftagent.Refuse(craftagent.ReasonProposal, nil)
		}
		return craftagent.Saved{}, craftagent.Refuse(craftagent.ReasonConsent, nil)
	}
	// The saving transaction checks the direct write again: the document may
	// have been shared since.
	ctx = context.WithValue(ctx, craftNativeAgentDirectWriteKey{}, true)
	// The host issues both the token and its handle. SaveRecorded checks the
	// handle against the live generation inside the version transaction.
	l, ok := lease.Handle.(mooring.EditLease)
	if !ok || lease.Generation < 1 || lease.Generation != l.Generation || lease.Holder != l.Holder.ActorID || l.Scope != h.e.grant.Scope {
		return craftagent.Saved{}, craftagent.Refuse(craftagent.ReasonLeaseLost, nil)
	}
	sum := sha256.Sum256(candidate)
	hash := "sha256:" + hex.EncodeToString(sum[:])
	var (
		notify  func()
		auditID string
	)
	// The audit line and the ledger's answer commit with the version or not
	// at all (mooring.NativeRecord runs on the saving transaction).
	receipt, err := h.store.SaveRecorded(ctx, l, base, candidate, func(ctx context.Context, tx *sql.Tx, r artifacts.VersionReceipt, _ []byte) error {
		rec.Version = r.Version
		if err := h.pictures.allowed(ctx, tx, b, b.Document.PageID, rec.RequestID, rec.ParamsSHA256); err != nil {
			return err
		}
		var e error
		if notify, auditID, e = h.m.appendCraftAgentTool(ctx, tx, h.e, rec); e != nil {
			return e
		}
		ev := rec.EditorEvent(r.Version, hash)
		out := craftagent.Outcome{Status: craftagent.StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: rec.Tool, Version: r.Version,
			BaseVersion: rec.BaseVersion, RequestID: rec.RequestID, Changes: rec.Changes, AuditID: auditID, Undo: rec.Undo, Editor: &ev}
		return craftAgentLedgerSavedTx(ctx, tx, rec, out)
	})
	if err != nil {
		return craftagent.Saved{}, craftAgentStoreRefusal(err)
	}
	if notify != nil {
		notify()
	}
	if h.e.chat == nil {
		h.e.taskTools().proposal = nil // saved over the document itself
		rememberNativeAgentReceipt(h.e.tool, h.store.CommittedReceipt(l, base, "native-agent:"+rec.RequestID, hash, receipt.Version))
	}
	return craftagent.Saved{Version: receipt.Version, ContentHash: hash, AuditID: auditID}, nil
}

// Publish wakes the document's open editor streams; they read the committed
// agent versions from the ledger under their own authority (craft_native_events).
func (h *craftAgentHost) Publish(_ context.Context, _ craftagent.Binding, _ craftagent.HandoffEvent) {
	h.m.human.agentVersions.signal(h.e.grant.Scope)
}

func (h *craftAgentHost) HumanChangedSince(ctx context.Context, b craftagent.Binding, from, to int64) (bool, error) {
	if to <= from {
		return false, nil
	}
	if to-from > 128 {
		return true, nil
	}
	// Only versions this agent saved through the tools in a run of this
	// person's chat leave the consent standing; the same agent in another
	// chat or run counts as anyone else (review M6).
	var proved int64
	err := h.m.human.pages.db.QueryRowContext(ctx, `SELECT count(DISTINCT q.version) FROM craft_agent_requests q
		JOIN artifact_run_principals p ON p.run_id=q.run_id AND p.workspace_id=q.workspace_id AND p.agent_id=q.agent_id
		WHERE q.workspace_id=? AND q.page_id=? AND q.state='done' AND q.version>? AND q.version<=?
		AND q.agent_id=? AND p.chat_id=? AND p.human_user_id=?`,
		h.e.grant.Scope.WorkspaceID, h.e.grant.Scope.ArtifactID, from, to, b.AgentID, b.ChatID, b.UserID).Scan(&proved)
	if err != nil {
		return false, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return proved != to-from, nil
}

func (h *craftAgentHost) Acquire(ctx context.Context, _ craftagent.Binding, _ craftagent.HandoffMode) (craftagent.LeaseToken, error) {
	lease, err := h.m.human.acquireForAgent(ctx, h.e)
	if err != nil {
		return craftagent.LeaseToken{}, err
	}
	return craftagent.LeaseToken{Generation: lease.Generation, Holder: lease.Holder.ActorID, Handle: lease}, nil
}

func (h *craftAgentHost) Release(ctx context.Context, t craftagent.LeaseToken) {
	if l, ok := t.Handle.(mooring.EditLease); ok {
		_ = h.m.human.leases.Release(ctx, l)
	}
}

// Record writes one craft.agent_tool journal entry under the run's checks.
func (h *craftAgentHost) Record(ctx context.Context, rec craftagent.AuditRecord) (string, error) {
	return h.m.recordCraftAgentTool(ctx, h.e, rec)
}

// recordCraftAgentTool is the unified audit line of every craftagent call,
// GridCraft included, in its own transaction (reads and refusals; a save
// writes it on the saving transaction through appendCraftAgentTool).
func (m *craftNativeAgentManager) recordCraftAgentTool(ctx context.Context, e *craftNativeAgentEntry, rec craftagent.AuditRecord) (string, error) {
	tx, err := m.writer(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, m.human.pages.db, tx)()
	notify, id, err := m.appendCraftAgentTool(ctx, tx, e, rec)
	if err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	if notify != nil {
		notify()
	}
	return id, nil
}

// appendCraftAgentTool appends one craft.agent_tool journal entry on tx. It
// carries no document content. notify runs after tx commits.
func (m *craftNativeAgentManager) appendCraftAgentTool(ctx context.Context, tx *sql.Tx, e *craftNativeAgentEntry, rec craftagent.AuditRecord) (func(), string, error) {
	a := e.runAuthority()
	payload := map[string]any{
		"source": "craftagent", "app": rec.Binding.Document.App, "page_id": rec.Binding.Document.PageID, "run_id": a.RunID,
		"tool": rec.Tool, "class": rec.Class, "access": rec.Access, "status": rec.Status, "binding_source": rec.Binding.Source,
	}
	for k, v := range map[string]any{"reason": rec.Reason, "request_id": rec.RequestID, "copy_page_id": rec.CopyPageID, "proposal_id": rec.ProposalID, "params_sha256": rec.ParamsSHA256} {
		if v != "" {
			payload[k] = v
		}
	}
	if rec.Version != 0 {
		payload["version"] = rec.Version
	}
	if rec.BaseVersion != 0 {
		payload["base_version"] = rec.BaseVersion
	}
	if len(rec.Changes) != 0 {
		payload["changes"] = rec.Changes
	}
	if rec.Undo != nil {
		payload["undo"] = rec.Undo
	}
	notify, err := appendAuthorizationAudit(ctx, tx, m.human.pages.journal, journal.Entry{
		WorkspaceID: a.WorkspaceID, CrewID: a.CrewID, AgentID: a.AgentID, TraceID: a.RunID,
		ActorType: journal.ActorUser, ActorID: a.HumanUserID,
		Type: journal.EntryCraftAgentTool, Summary: "Agent used a native Craft tool", Payload: payload,
	})
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256([]byte(a.RunID + "|" + rec.Tool + "|" + rec.RequestID + "|" + rec.ParamsSHA256))
	return notify, "craftagent:" + hex.EncodeToString(sum[:8]), nil
}

// craftAgentStoreRefusal maps store and lease errors onto contract reasons.
func craftAgentStoreRefusal(err error) error {
	var r *craftagent.Refusal
	var chat craftNativeChatRefusal
	switch {
	case errors.As(err, &r):
		return r
	case errors.As(err, &chat):
		return gridCraftAgentRefusal(chat.reason)
	case errors.Is(err, errCraftNativeAgentProposalRequired):
		return craftagent.Refuse(craftagent.ReasonProposal, nil)
	case errors.Is(err, artifacts.ErrVersionConflict):
		return craftagent.Refuse(craftagent.ReasonVersionMoved, nil)
	case errors.Is(err, mooring.ErrEditLeaseBusy):
		return craftagent.Refuse(craftagent.ReasonHolderHuman, nil)
	case errors.Is(err, mooring.ErrEditLeaseExpired), errors.Is(err, mooring.ErrEditLeaseStale), errors.Is(err, mooring.ErrEditLeaseDenied):
		return craftagent.Refuse(craftagent.ReasonLeaseLost, nil)
	case errors.Is(err, mooring.ErrNativeFileTooLarge):
		return craftagent.Refuse(craftagent.ReasonTooLarge, nil)
	case errors.Is(err, mooring.ErrNativeFileKind), errors.Is(err, mooring.ErrNativeProfile):
		return craftagent.Refuse(craftagent.ReasonLostFidelity, nil)
	case errors.Is(err, storageheadroom.ErrInsufficient):
		return craftagent.Refuse(craftagent.ReasonStorage, nil)
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, errCraftNativeAccess), errors.Is(err, errCraftNativeAgentDenied):
		// The run's authority over the document no longer holds (or never
		// reached the store): nothing was written, nothing is uncertain.
		return craftagent.Refuse(craftagent.ReasonNotBound, nil)
	default:
		slog.Warn("craft agent tool: store outcome uncertain", "error", err)
		return craftagent.Refuse(craftagent.ReasonUncertain, nil)
	}
}
