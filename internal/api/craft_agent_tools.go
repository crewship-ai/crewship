package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// Native Craft tools for an agent run through the one craftagent layer
// (docs/specs/craft-native.md). The sidecar forwards craft_documents,
// craft_tools and craft_call here, and the CLI's "crewship agent craft"
// reaches the same route through the sidecar. Nothing about the document
// comes from the agent beyond naming one the run is already bound to.

// craftAgentToolsRequest is the one wire shape of the route.
type craftAgentToolsRequest struct {
	// Op is documents, tools, call, undo or create.
	Op string `json:"op"`
	// Doc names a bound document: its page id or attachment id. Empty
	// means the run's only bound document.
	Doc string `json:"doc,omitempty"`
	// tools
	Query    string `json:"query,omitempty"`
	Tool     string `json:"tool,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Offset   int    `json:"offset,omitempty"`
	Withheld bool   `json:"withheld,omitempty"`
	// call
	Params      json.RawMessage `json:"params,omitempty"`
	BaseVersion int64           `json:"base_version,omitempty"`
	RequestID   string          `json:"request_id,omitempty"`
	// ConfirmationID repeats a needs_confirmation call the person confirmed.
	ConfirmationID string `json:"confirmation_id,omitempty"`
	// CopyAs puts the result of a change into a new document of this name.
	CopyAs string `json:"copy_as,omitempty"`
	// undo
	Version int64 `json:"version,omitempty"`
	// create: the application, the name people see and, optionally, a file to
	// start from (/output/<agent>/… or /crew/shared/…).
	App    string `json:"app,omitempty"`
	Name   string `json:"name,omitempty"`
	Source string `json:"source,omitempty"`
	// FromDoc is a Word document of the run to make a PDF from.
	FromDoc string `json:"from_doc,omitempty"`
}

// craftAgentDocumentsReply lists what the run may use. Names are untrusted.
type craftAgentDocumentsReply struct {
	Documents []craftAgentDocumentLine `json:"documents"`
	// Confirmations are the agent's recent questions in this chat, newest first.
	Confirmations []craftAgentConfirmationView `json:"confirmations,omitempty"`
}

type craftAgentDocumentLine struct {
	PageID       string                 `json:"page_id"`
	AttachmentID string                 `json:"attachment_id,omitempty"`
	App          string                 `json:"app"`
	Format       string                 `json:"format"`
	Name         string                 `json:"name,omitempty"`
	Version      int64                  `json:"version"`
	Source       craftagent.Source      `json:"source"`
	Write        bool                   `json:"write"`
	Handoff      craftagent.HandoffMode `json:"handoff"`
	Enabled      bool                   `json:"enabled"`
	// MadeFrom: the saved version of the Word document a PDF was made from.
	MadeFrom *craftMadeFrom `json:"made_from,omitempty"`
	// Start is what craft_create gives with a new document, for a workbook
	// that takes many changes in one call.
	Start *craftCreateStart `json:"start,omitempty"`
}

func replyCraftAgentRefusal(w http.ResponseWriter, r *craftagent.Refusal) {
	writeJSON(w, craftagent.HTTPStatus(r.Reason), map[string]any{"status": craftagent.StatusRefused, "refusal": r})
}

// craftAgentTools serves POST /api/v1/internal/craft-native/agent-tools.
func (m *craftNativeAgentManager) craftAgentTools(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if m == nil || !m.enabled || m.human == nil || m.human.pages == nil {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonFeatureOff, nil))
		return
	}
	if m.craftAgentTaskTools(w, r) {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, craftagent.MaxParamsBytes+16<<10))
	var req craftAgentToolsRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonInvalid, nil))
		return
	}
	// A run with no document lists none (KONTRAKT 5): craft_documents never
	// answers not_bound, so the agent is told plainly that nothing is there.
	unbound := func() {
		if req.Op == "documents" {
			writeJSON(w, http.StatusOK, craftAgentDocumentsReply{Documents: []craftAgentDocumentLine{}})
			return
		}
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonNotBound, nil))
	}
	// nobody: no person stands behind this run, so it has no document and
	// makes none.
	nobody := func() {
		if req.Op == "create" {
			replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonCreateDenied, map[string]string{"why": "no_person"}))
			return
		}
		unbound()
	}
	r = r.WithContext(m.accessReads.Context(r.Context(), m.human.pages.db))
	gate := &craftNativeChatBuffer{header: http.Header{}}
	r, allowed := m.human.pages.artifactAgentRequestMode(gate, r, false)
	if !allowed {
		nobody()
		return
	}
	a, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
	if a == nil || a.Unattended || a.HumanUserID == "" {
		nobody()
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
	if req.Op == "create" {
		m.craftAgentCreate(w, r, a, req)
		return
	}
	svc, bound, adapter, ctx, refusal := m.bindCraftAgent(r, a, req.Doc)
	// A file the agent was given earlier needs a saved agent policy. Without
	// one only that file is closed: the chat default still lets the agent list
	// and make documents here, so the list must not answer "not allowed".
	if req.Op == "documents" && refusal != nil && refusal.Reason == craftagent.ReasonAgentPolicy && m.human.pages.artifactChatSheetPolicyAllows(r.Context(), a.WorkspaceID, a.CrewID) {
		refusal = craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	if req.Op == "documents" && (refusal == nil || refusal.Reason == craftagent.ReasonNotBound || refusal.Reason == craftagent.ReasonNameDocument || refusal.Reason == craftagent.ReasonFeatureOff) {
		documents := []craftAgentDocumentLine{}
		listed := ""
		if refusal == nil {
			d := bound.Document
			listed = d.PageID
			documents = append(documents, craftAgentDocumentLine{
				PageID: d.PageID, AttachmentID: d.AttachmentID, App: d.App, Format: d.Format, Name: d.Name, Version: d.Head,
				Source: bound.Source, Write: bound.Write, Handoff: adapter.Handoff(d), Enabled: svc.Flags.Enabled(ctx, bound.WorkspaceID, d.App),
			})
		}
		created, err := m.craftAgentCreatedLines(r.Context(), a, listed)
		if err != nil {
			replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonEngine, nil))
			return
		}
		if len(created) == 0 && refusal != nil && refusal.Reason == craftagent.ReasonFeatureOff {
			replyCraftAgentRefusal(w, refusal)
			return
		}
		answers, err := m.craftAgentAnswers(r.Context(), a)
		if err != nil {
			replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonEngine, nil))
			return
		}
		documents = append(documents, created...)
		m.craftDocumentsStart(r, a, documents)
		writeJSON(w, http.StatusOK, craftAgentDocumentsReply{Documents: documents, Confirmations: answers})
		return
	}
	if refusal != nil {
		replyCraftAgentRefusal(w, refusal)
		return
	}
	switch req.Op {
	case "tools":
		res, err := svc.Tools(ctx, adapter, bound, craftagent.Query{Text: req.Query, Tool: req.Tool, Limit: req.Limit, Offset: req.Offset, Withheld: req.Withheld})
		if err != nil {
			replyCraftAgentRefusal(w, craftagent.AsRefusal(err))
			return
		}
		writeJSON(w, http.StatusOK, res)
	case "call":
		call := craftagent.Call{Tool: req.Tool, Params: req.Params, BaseVersion: req.BaseVersion, RequestID: req.RequestID, ConfirmationID: req.ConfirmationID, CopyAs: req.CopyAs}
		out := svc.Call(ctx, adapter, bound, call)
		if svc.Auditor == nil {
			// GridCraft audits in its own ledger and read journal; the unified
			// craft.agent_tool line is added here so every app has one.
			m.auditCraftAgentOutcome(ctx, bound, call, out)
		}
		status := http.StatusOK
		if out.Refusal != nil {
			status = craftagent.HTTPStatus(out.Refusal.Reason)
		}
		writeJSON(w, status, out)
	case "undo":
		if g, ok := adapter.(*gridCraftAgentAdapter); ok {
			// A structural version undoes as a new version; cell changes keep their own undo
			// (craft/document/undo, the operations log).
			if svc.Flags == nil || !svc.Flags.Enabled(ctx, bound.WorkspaceID, craftapps.Sheet) {
				replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonFeatureOff, nil))
				return
			}
			out := g.undoStructural(ctx, bound, req.Version, req.RequestID)
			m.auditCraftAgentOutcome(ctx, bound, craftagent.Call{Tool: "undo", BaseVersion: req.Version, RequestID: req.RequestID}, out)
			status := http.StatusOK
			if out.Refusal != nil {
				status = craftagent.HTTPStatus(out.Refusal.Reason)
			}
			writeJSON(w, status, out)
			return
		}
		if svc.Ledger == nil {
			// GridCraft keeps its own undo (craft/document/undo, the operations log).
			replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonNotUndoable, nil))
			return
		}
		out := svc.Undo(ctx, adapter, bound, req.Version, req.RequestID)
		status := http.StatusOK
		if out.Refusal != nil {
			status = craftagent.HTTPStatus(out.Refusal.Reason)
		}
		writeJSON(w, status, out)
	default:
		replyCraftAgentRefusal(w, craftagent.Refuse(craftagent.ReasonInvalid, nil))
	}
}

// bindCraftAgent resolves the run's bound document and its adapter.
// bindCraftAgent also returns the context every later call of this request
// runs under. For a document other than a Sheet it is the bound chat run's
// context (it carries the agent call), so the host's store reads and saves
// are authorised as this run: with the plain request context every read was
// refused by the native authority and answered outcome_uncertain (QA D11).
// A Sheet runs under the bound context too: with the request context its
// catalog read was refused and answered engine_error (QA D10).
func (m *craftNativeAgentManager) bindCraftAgent(r *http.Request, a *artifactRunAuthority, doc string) (*craftagent.Service, craftagent.Binding, craftagent.Adapter, context.Context, *craftagent.Refusal) {
	none := craftagent.Binding{}
	bound, e, err := m.bindChatRunDocument(r, a, doc)
	if err != nil {
		var several errCraftNameDocument
		if errors.As(err, &several) {
			return nil, none, nil, nil, craftagent.Refuse(craftagent.ReasonNameDocument, map[string]any{"documents": several.documents})
		}
		var refusal craftNativeChatRefusal
		if errors.As(err, &refusal) {
			return nil, none, nil, nil, gridCraftAgentRefusal(refusal.reason)
		}
		return nil, none, nil, nil, m.craftBindingRefusal(r.Context(), a, doc, err)
	}
	if e.chat == nil {
		return nil, none, nil, nil, craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	ctx := bound.Context()
	// doc names the bound document by its page_id or by the chat attachment
	// it was made from (KONTRAKT 5); anything else is not_bound.
	attachment := craftAgentAttachmentOf(ctx, m.human.pages.db, e.grant.Scope.WorkspaceID, e.grant.Scope.ArtifactID)
	if doc != "" && doc != e.grant.Scope.ArtifactID && (attachment == "" || doc != attachment) {
		return nil, none, nil, nil, craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	svc, b, adapter, refusal := m.bindCraftAgentDocument(ctx, e, a)
	if refusal != nil {
		return nil, none, nil, nil, refusal
	}
	b.Document.AttachmentID = attachment
	if scoped, ok := adapter.(craftagent.EngineScoped); ok {
		pictures := &craftRunPictures{m: m, r: r, a: a}
		scoped.Files = pictures.read
		if host, ok := svc.Store.(*craftAgentHost); ok {
			host.pictures = pictures
			svc.Sharing = pictures
			if ledger, ok := svc.Ledger.(*craftAgentDBLedger); ok {
				ledger.pictures = pictures
			}
		} else {
			scoped.Files = nil // nobody would check the right again when saving
		}
		adapter = scoped
	}
	return svc, b, adapter, ctx, nil
}

// craftBindingRefusal says why the run may not use the document: its person's
// sign-in no longer holds, or nothing more than that there is none. The check
// that refused goes to the operator's log only.
func (m *craftNativeAgentManager) craftBindingRefusal(ctx context.Context, a *artifactRunAuthority, page string, err error) *craftagent.Refusal {
	reason := craftagent.ReasonNotBound
	if source, readErr := m.human.pages.artifactPrincipalOriginalCredential(ctx, a); readErr == nil && source.Kind != "" {
		if _, signErr := m.human.pages.validateArtifactPrincipalOriginalCredential(ctx, a, scopeSelf); originalCredentialAdmissionError(signErr) {
			reason = craftagent.ReasonSignIn
		}
	}
	slog.WarnContext(ctx, "craft document refused to a run", "run_id", a.RunID, "page_id", page, "reason", reason, "error", err)
	return craftagent.Refuse(reason, nil)
}

// craftAgentAttachmentOf is the chat attachment a chat document was made
// from, or "".
func craftAgentAttachmentOf(ctx context.Context, db *sql.DB, workspace, page string) string {
	var id sql.NullString
	_ = db.QueryRowContext(ctx, `SELECT attachment_id FROM chat_attachment_documents WHERE page_id=? AND workspace_id=?`, page, workspace).Scan(&id)
	return id.String
}

// bindCraftAgentDocument binds the run entry's document to its adapter.
func (m *craftNativeAgentManager) bindCraftAgentDocument(ctx context.Context, e *craftNativeAgentEntry, a *artifactRunAuthority) (*craftagent.Service, craftagent.Binding, craftagent.Adapter, *craftagent.Refusal) {
	none := craftagent.Binding{}
	if e.grant.Application != craftapps.Sheet {
		return m.bindCraftAgentGeneric(ctx, e, a)
	}
	if err := m.toolAuthority(ctx, e); err != nil {
		return nil, none, nil, m.craftBindingRefusal(ctx, a, e.grant.Scope.ArtifactID, err)
	}
	if !m.human.apps.agentsAllow(ctx, craftapps.Sheet, craftapps.OpAlways) {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonNotBound, nil)
	}
	if m.config.GridCraftMCPPilot == nil || m.config.GridCraftMCPReader == nil || !m.config.GridCraftMCPPilot(ctx, a.AgentID, a.CrewID) {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	qualified, manager := m.hostedGridCraftWorkbook(e)
	if manager == nil {
		return nil, none, nil, craftagent.Refuse(craftagent.ReasonFeatureOff, nil)
	}
	if reason, err := m.sheetGate(ctx, e, false); err != nil {
		return nil, none, nil, sheetGateRefusal(reason, err)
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
	format := sheetFormat(title)
	write := m.sheetAgentWrites(ctx, e)
	source := craftagent.SourceAttached
	if e.chat.shared {
		source = craftagent.SourceShared
	} else if e.chat.made {
		source = craftagent.SourceCreated
	} else if e.chat.messageDocument {
		source = craftagent.SourceOpen
	} else if e.chat.viaAgentFiles {
		source = craftagent.SourceChatFile
	}
	b := craftagent.Binding{
		WorkspaceID: a.WorkspaceID, UserID: a.HumanUserID, AgentID: a.AgentID, CrewID: a.CrewID, RunID: a.RunID, ChatID: a.ChatID, MessageID: a.MessageID,
		Warnings: m.sheetWarnings(ctx, e),
		Document: craftagent.Document{WorkspaceID: a.WorkspaceID, PageID: e.grant.Scope.ArtifactID, App: craftapps.Sheet, Format: format, Name: title, Head: versions[0].Version, EnginePin: store.EnginePin()},
		Source:   source, Write: write, ConsentVersion: e.chat.consentVersion,
	}
	flags := craftagent.DBFlags{DB: m.human.pages.db}
	svc := &craftagent.Service{Flags: flags}
	adapter := &gridCraftAgentAdapter{m: m, e: e, store: store, qualified: qualified, manager: manager}
	// Structural tools (variant C2) need an engine module with the structural profile and
	// their own workspace flag, on top of craft_agent_tools_gridcraft.
	if m.config.GridCraftMCPStructural != nil && flags.Enabled(ctx, a.WorkspaceID, gridCraftStructuralFlagApp) {
		adapter.structural = m.config.GridCraftMCPStructural(qualified.profile)
	}
	adapter.edit = m.sheetEditEngine(ctx, a.WorkspaceID, qualified, format)
	return svc, b, adapter, nil
}

// sheetGateRefusal is sheetGate's refusal with the formula that has no result.
func sheetGateRefusal(reason string, err error) *craftagent.Refusal {
	detail := map[string]string{"host_reason": reason}
	var refusal *sheetNotCalculated
	if errors.As(err, &refusal) && len(refusal.Cells) > 0 {
		detail["cell"] = refusal.Cells[0]
	}
	mapped := craftagent.ReasonEngine
	switch reason {
	case CraftSheetReasonCalculating:
		mapped = craftagent.ReasonCalculating
	case CraftSheetReasonNotCalculated:
		mapped = craftagent.ReasonNotCalculated
	}
	return craftagent.Refuse(mapped, detail)
}

// gridCraftAgentRefusal maps the GridCraft host's own reasons onto the
// contract's reasons; the original stays in the detail.
func gridCraftAgentRefusal(reason string) *craftagent.Refusal {
	mapped := map[string]string{
		gridCraftMCPStaleVersion:          craftagent.ReasonVersionMoved,
		CraftSheetReasonStale:             craftagent.ReasonVersionMoved,
		CraftSheetReasonHolderHuman:       craftagent.ReasonHolderHuman,
		CraftSheetReasonLeaseExpired:      craftagent.ReasonLeaseLost,
		CraftSheetReasonFidelityLoss:      craftagent.ReasonLostFidelity,
		CraftSheetReasonConsentStale:      craftagent.ReasonConsentStale,
		CraftSheetReasonProposal:          craftagent.ReasonProposal,
		CraftSheetReasonBusy:              craftagent.ReasonBusy,
		CraftSheetReasonCalculating:       craftagent.ReasonCalculating,
		CraftSheetReasonNotCalculated:     craftagent.ReasonNotCalculated,
		gridCraftMCPPending:               craftagent.ReasonInFlight,
		"invocation_conflict":             craftagent.ReasonRequestReused,
		CraftSheetReasonNotUndoable:       craftagent.ReasonNotUndoable,
		CraftSheetReasonFormula:           craftagent.ReasonInvalid,
		CraftSheetReasonInvalid:           craftagent.ReasonInvalid,
		CraftSheetReasonTooLarge:          craftagent.ReasonTooLarge,
		gridCraftMCPCapabilityUnavailable: craftagent.ReasonNotSavable,
		CraftSheetReasonFeatureOff:        craftagent.ReasonFeatureOff,
		CraftSheetReasonNotAttached:       craftagent.ReasonNotBound,
		CraftSheetReasonAuthExpired:       craftagent.ReasonNotBound,
		CraftSheetReasonQuestionVersion:   craftagent.ReasonQuestionVersion,
		CraftSheetReasonAgentPolicy:       craftagent.ReasonAgentPolicy,
		CraftSheetReasonEditsOff:          craftagent.ReasonConsent,
		CraftSheetReasonQuestion:          craftagent.ReasonConsent,
		CraftSheetReasonNameDocument:      craftagent.ReasonNameDocument,
		CraftSheetReasonProtected:         craftagent.ReasonNotSavable,
		artifactStorageHeadroomCode:       craftagent.ReasonStorage,
		gridCraftMCPClaimExpired:          craftagent.ReasonUncertain,
	}[reason]
	if mapped == "" {
		mapped = craftagent.ReasonEngine
	}
	return craftagent.Refuse(mapped, map[string]string{"host_reason": reason})
}

// gridCraftAgentAdapter is the reference adapter: GridCraft's own hosted
// engine catalog, reads through the hosted reader and writes through the
// hardened chat-run path (lease, CAS, ledger, undo log, audit). It is bound
// to one call's chat run entry and never outlives the request.
type gridCraftAgentAdapter struct {
	m         *craftNativeAgentManager
	e         *craftNativeAgentEntry
	store     *mooring.NativeStore
	qualified qualifiedNativeDocumentProfile
	manager   *craftsession.Manager
	// structural is the hosted worker with the structural profile, nil when off.
	structural *craftsession.Manager
	// edit changes a whole workbook in one run (edit_workbook), nil when off.
	edit sheetedit.Engine
}

// gridCraftStructuralFlagApp names the workspace flag craft_agent_tools_gridcraft_structural.
const gridCraftStructuralFlagApp = craftapps.Sheet + "_structural"

func (g *gridCraftAgentAdapter) App() string { return craftapps.Sheet }

// Handoff: the open Sheet replays the agent's cell commands over the
// person's unsaved work (native-rebase.ts); structural versions will adopt.
func (g *gridCraftAgentAdapter) Handoff(craftagent.Document) craftagent.HandoffMode {
	return craftagent.HandoffReplay
}

// EngineTools is the hosted engine's own catalog (crewship.catalog of the
// pinned gridcraft-cli) plus the host tool replace_in_range.
//
// With the structural profile the catalog comes from that worker: it lists a structural tool,
// and a structural command of execute_command (x-crewship-commands), only when its preserving
// writer saves that class. Such an entry is kept only when the host verifies the same class.
func (g *gridCraftAgentAdapter) EngineTools(ctx context.Context, doc craftagent.Document) ([]craftagent.EngineTool, error) {
	var raws []json.RawMessage
	structural := false
	if g.structural != nil {
		if result, _, reason := g.m.gridCraftHostedRead(ctx, g.e, g.store, g.structural, gridCraftEngineCatalogMethod, gridCraftMCPToolCall{}, ""); reason == "" {
			raws, _ = result.([]json.RawMessage)
			structural = true
		} else {
			// The structural worker did not start or answer: offer what the plain worker saves.
			g.structural = nil
		}
	}
	if !structural {
		result, _, reason := g.m.gridCraftHostedRead(ctx, g.e, g.store, g.manager, gridCraftEngineCatalogMethod, gridCraftMCPToolCall{}, "")
		if reason != "" {
			return nil, gridCraftAgentRefusal(reason)
		}
		raws, _ = result.([]json.RawMessage)
	}
	tools := gridCraftEngineTools(append(raws, gridCraftMCPReplaceDefinition), structural)
	if g.edit != nil {
		edit := craftagent.EngineTool{Name: gridCraftEditTool, Description: sheetedit.InPlaceDescription, InputSchema: json.RawMessage(sheetedit.InPlaceSchema), Next: gridCraftInPlaceNext}
		if g.m.sheetMadeHere(ctx, doc.WorkspaceID, doc.PageID) {
			edit.Description, edit.InputSchema, edit.Next, edit.Whole = sheetedit.Description, json.RawMessage(sheetedit.Schema), gridCraftEditNext, true
		}
		standsIn, offered := g.editStandsIn(ctx, doc), g.m.sheetEditOffered(ctx, g.e, g.qualified, doc.Format)
		for i := range tools {
			if tools[i].Name == "write_range" {
				if offered {
					tools[i].Description += gridCraftSortNote
				}
				if standsIn {
					tools[i].Description += " Only for values in one range: for values with formats, or in several places, call " + gridCraftEditTool + " once instead."
				}
			}
		}
		tools = append(tools, edit)
	}
	return tools, nil
}

// gridCraftEngineTools reads the hosted engine's catalog. A tool or command the engine marks
// structural is listed only when the host has a verifier of the same class.
func gridCraftEngineTools(raws []json.RawMessage, structural bool) []craftagent.EngineTool {
	out := make([]craftagent.EngineTool, 0, len(raws))
	for _, raw := range raws {
		var t struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Class       string          `json:"x-crewship-class"`
			Commands    []struct {
				ID    string `json:"id"`
				Class string `json:"class"`
			} `json:"x-crewship-commands"`
		}
		if json.Unmarshal(raw, &t) != nil || t.Name == "" {
			continue
		}
		for _, c := range t.Commands {
			if op, ok := gridCraftStructuralOps[c.ID]; ok && structural && t.Name == "execute_command" && c.Class == op.engineClass {
				out = append(out, craftagent.EngineTool{Name: c.ID, Description: op.description, InputSchema: json.RawMessage(op.schema)})
			}
		}
		if op, ok := gridCraftStructuralOps[t.Name]; ok && (!structural || t.Class != op.engineClass) {
			continue
		}
		out = append(out, craftagent.EngineTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return out
}

// Savable: the cell tools save through write_package_cells and the host's
// craftWorkbookPartsLost, for a workbook kept as its Excel file, while the
// write pilot admits this run. Structural tools stay blocked in the policy.
//
// A structural tool is savable when the structural worker runs (its catalog already listed it
// only for a class its writer saves) and the host has a verifier for it.
func (g *gridCraftAgentAdapter) Savable(ctx context.Context, doc craftagent.Document, t craftagent.PolicyTool) (bool, string) {
	if g.qualified.application.Store.Format != mooring.NativeFormatWorkbook {
		return false, craftagent.WithheldNotSavable
	}
	switch {
	case t.Class == craftagent.ClassContent:
	case t.Name == gridCraftEditTool:
		if g.edit == nil {
			return false, craftagent.WithheldHostDisabled
		}
	case t.Class == craftagent.ClassStructure:
		if _, ok := gridCraftStructuralOps[t.EngineName()]; !ok {
			return false, craftagent.WithheldNotSavable
		}
		if g.structural == nil {
			return false, craftagent.WithheldHostDisabled
		}
		if g.edit != nil && g.editStandsIn(ctx, doc) {
			// Agents picked these first and then could not finish the request.
			return false, craftagent.WithheldUse + gridCraftEditTool
		}
	default:
		return false, craftagent.WithheldNotSavable
	}
	if !g.m.gridCraftMCPWriteAllowed(ctx, nil, &g.e.chat.authority) {
		return false, craftagent.WithheldHostDisabled
	}
	return true, ""
}

// gridCraftAgentCall parses a call through the host's own GridCraft checks
// (workbook-local arguments, range and formula limits).
func gridCraftAgentCall(call craftagent.Call) (gridCraftMCPToolCall, *craftagent.Refusal) {
	raw, err := json.Marshal(map[string]any{"name": call.Tool, "arguments": call.Params})
	if err != nil {
		return gridCraftMCPToolCall{}, craftagent.Refuse(craftagent.ReasonInvalid, nil)
	}
	parsed, reason := parseGridCraftMCPTool(raw, true)
	if reason != "" {
		refusal := gridCraftAgentRefusal(reason)
		if why := gridCraftFormulaWhy(reason, raw); why != "" {
			refusal.Detail = map[string]string{"host_reason": reason, "why": why}
		}
		return parsed, refusal
	}
	return parsed, nil
}

func (g *gridCraftAgentAdapter) Read(ctx context.Context, _ craftagent.Document, call craftagent.Call, _ []byte) (json.RawMessage, error) {
	parsed, refusal := gridCraftAgentCall(call)
	if refusal != nil {
		return nil, refusal
	}
	// List commands on the same worker that supplied the catalog. The
	// cell-only worker cannot see structural commands such as home.columnWidth.
	manager := g.manager
	if parsed.Name == "list_commands" && g.structural != nil {
		manager = g.structural
	}
	result, _, reason := g.m.gridCraftHostedRead(ctx, g.e, g.store, manager, "tools/call", parsed, "")
	if reason != "" {
		return nil, gridCraftAgentRefusal(reason)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, craftagent.Refuse(craftagent.ReasonEngine, nil)
	}
	return raw, nil
}

// Write and Verify are not used: GridCraft commits through its own path.
func (g *gridCraftAgentAdapter) Write(context.Context, craftagent.Document, craftagent.Call, []byte) (craftagent.Candidate, error) {
	return craftagent.Candidate{}, craftagent.Refuse(craftagent.ReasonNotSavable, nil)
}

func (g *gridCraftAgentAdapter) Verify(context.Context, craftagent.Document, craftagent.Tool, craftagent.Call, []byte, []byte) error {
	return craftagent.Refuse(craftagent.ReasonLostFidelity, nil)
}

// Commit saves through gridCraftMCPWrite: the request_id becomes the
// invocation identity of the durable ledger (chat_sheet_apply_audits), so the
// same request_id replays its first outcome.
func (g *gridCraftAgentAdapter) Commit(ctx context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call) (craftagent.Outcome, error) {
	if t.Class == craftagent.ClassStructure {
		return g.commitStructural(ctx, b, t, call)
	}
	parsed, refusal := gridCraftAgentCall(call)
	if refusal != nil {
		return craftagent.Outcome{}, refusal
	}
	ctx = context.WithValue(ctx, gridCraftMCPReceiverWriteKey{}, true)
	reply, reason := g.m.gridCraftMCPWrite(ctx, g.e, g.qualified, g.manager, parsed, call.BaseVersion, g.m.gridCraftAgentInvocation(ctx, g.e, g.store.EnginePin(), call.RequestID))
	if reason != "" {
		return craftagent.Outcome{}, gridCraftAgentRefusal(reason)
	}
	isError, text := gridCraftAgentReplyText(reply)
	if isError {
		var refused struct {
			Reason  string `json:"reason"`
			AuditID string `json:"audit_id"`
			Why     string `json:"why"`
		}
		_ = json.Unmarshal([]byte(text), &refused)
		r := gridCraftAgentRefusal(refused.Reason)
		if refused.Why != "" {
			r.Detail = map[string]string{"why": refused.Why, "next": "Nothing was saved. Send the values as this says, with a new request_id."}
		}
		return craftagent.Outcome{Status: craftagent.StatusRefused, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name, BaseVersion: call.BaseVersion, RequestID: call.RequestID, AuditID: refused.AuditID, Refusal: r}, nil
	}
	var saved craftNativeChatApplyResult
	if json.Unmarshal([]byte(text), &saved) != nil {
		return craftagent.Outcome{}, craftagent.Refuse(craftagent.ReasonUncertain, nil)
	}
	changes := []craftagent.Change{{Kind: "cells", Target: gridCraftAgentTarget(saved.Summary), Count: saved.ChangedCells}}
	out := craftagent.Outcome{Status: craftagent.StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name,
		Version: saved.Version, BaseVersion: saved.BaseVersion, RequestID: call.RequestID, Changes: changes, AuditID: saved.OperationID, Warnings: saved.Warnings}
	if saved.ChangedCells == 0 && saved.Version == saved.BaseVersion {
		out.Status = craftagent.StatusUnchanged
		return out, nil
	}
	ev := craftagent.HandoffEvent{Type: craftagent.HandoffEventType, App: b.Document.App, PageID: b.Document.PageID,
		Version: strconv.FormatInt(saved.Version, 10), BaseVersion: strconv.FormatInt(saved.BaseVersion, 10), ContentHash: saved.ContentHash,
		Mode: craftagent.HandoffReplay, Tool: t.Name, RequestID: call.RequestID, Changes: changes, AgentID: b.AgentID, RunID: b.RunID}
	if !saved.CommandsOmitted {
		ev.Commands = saved.Commands
	}
	out.Editor = &ev
	return out, nil
}

func gridCraftAgentReplyText(reply any) (bool, string) {
	m, _ := reply.(map[string]any)
	isError, _ := m["isError"].(bool)
	content, _ := m["content"].([]map[string]string)
	if len(content) == 0 {
		return true, `{"reason":"engine_failed"}`
	}
	return isError, content[0]["text"]
}

func gridCraftAgentTarget(s craftNativeChangeSummary) string {
	return strings.Join(s.Ranges, ",")
}

// auditCraftAgentOutcome writes the unified craft.agent_tool line for an
// application whose own path audited the call already (GridCraft).
func (m *craftNativeAgentManager) auditCraftAgentOutcome(ctx context.Context, b craftagent.Binding, call craftagent.Call, out craftagent.Outcome) {
	e, _ := m.chatRunEntry(b)
	if e == nil {
		return
	}
	rec := craftagent.AuditRecord{Binding: b, Tool: call.Tool, RequestID: call.RequestID, BaseVersion: out.BaseVersion, Version: out.Version, Status: out.Status, Changes: out.Changes}
	if p, ok := craftagent.PolicyFor(b.Document.App); ok {
		if t, ok := p.Tool(call.Tool); ok {
			rec.Class, rec.Access = t.Class, t.Access
		}
	}
	if out.Refusal != nil {
		rec.Reason = out.Refusal.Reason
	}
	if _, err := m.recordCraftAgentTool(context.WithoutCancel(ctx), e, rec); err != nil {
		slog.Warn("craft agent tool audit line failed", "run_id", b.RunID, "error", err)
	}
}

func (m *craftNativeAgentManager) chatRunEntry(b craftagent.Binding) (*craftNativeAgentEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.runEntryLocked(b.RunID, mooring.EditLeaseScope{WorkspaceID: b.WorkspaceID, ArtifactID: b.Document.PageID})
	return e, e != nil && e.chat != nil
}
