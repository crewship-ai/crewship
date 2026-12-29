// Package craftagent is the one integration layer through which an agent run
// uses the native tools of a Craft application (GridCraft, WordCraft,
// CadCraft, FigCraft, PdfCraft) on a document of its chat.
//
// The split is fixed (docs/specs/craft-native.md):
//
//   - The Craft application owns what the document means: its own tool
//     registry and schemas, executing a tool on document bytes, saving in its
//     own format and reporting what it could not keep. An Adapter wraps the
//     application's pinned engine and never reimplements it.
//   - Crewship owns who may do what to which document: the binding of a call
//     to the run's authorised chat document, person, agent and consent, the
//     version check, the lease, the save, the audit record, the hand-off to
//     the open editor and undo as a new version. The Service does that, once,
//     for every application.
//
// What an application may offer is declared once, in policy/<app>.json. The
// catalog an agent sees is that policy cut to what the pinned engine itself
// reports and to what this engine, host and format can save without loss.
// Every security layer (sidecar, host, engine profile) still enforces its
// own check; the policy is the shared source they derive from, not a trust.
package craftagent

import (
	"context"
	"encoding/json"
	"strconv"
	"time"
)

// Access says whether a tool only reads the document or may change it.
type Access string

const (
	AccessRead  Access = "read"
	AccessWrite Access = "write"
)

// Class groups tools by what they change. It is the unit the policy, the
// savability check and the host's independent verification reason about.
type Class string

const (
	// ClassRead changes nothing.
	ClassRead Class = "read"
	// ClassContent changes content (cell values, text, entity attributes).
	ClassContent Class = "content"
	// ClassFormat changes presentation only (styles, number formats, fonts).
	ClassFormat Class = "format"
	// ClassStructure adds, removes or moves parts (sheets, charts, tables,
	// pages, layers, nodes).
	ClassStructure Class = "structure"
	// ClassAnnotate adds annotations that leave the original content intact
	// (PDF comments, review marks).
	ClassAnnotate Class = "annotate"
)

// ValidClass reports whether c is one of the known classes.
func ValidClass(c Class) bool {
	switch c {
	case ClassRead, ClassContent, ClassFormat, ClassStructure, ClassAnnotate:
		return true
	}
	return false
}

// HandoffMode is how an open editor takes a new version an agent saved.
type HandoffMode string

const (
	// HandoffAdopt: the editor adopts the server's bytes as its saved base and
	// puts the person's unsaved edits back on top (GridCraft adopt_version).
	HandoffAdopt HandoffMode = "adopt_bytes"
	// HandoffReplay: the editor replays the agent's commands over its state
	// (today's GridCraft cell path, native-rebase.ts).
	HandoffReplay HandoffMode = "replay"
	// HandoffLease: the editor cannot merge; the agent writes only while it
	// holds the edit lease, and a writing person's editor first saves and
	// hands the lease over. The editor then reloads the new version.
	HandoffLease HandoffMode = "lease_handoff"
	// HandoffReload: a reading editor opens the new version.
	HandoffReload HandoffMode = "reload"
)

// ValidHandoff reports whether m is a known hand-off mode.
func ValidHandoff(m HandoffMode) bool {
	switch m {
	case HandoffAdopt, HandoffReplay, HandoffLease, HandoffReload:
		return true
	}
	return false
}

// Tool is one native tool as the agent sees it. Name and InputSchema come
// from the application's own registry; Crewship adds only Access, Class and
// Savable.
type Tool struct {
	Name string `json:"name"`
	// Upstream is the application's own tool or command id when it differs
	// from Name (for example a command of execute_command).
	Upstream    string          `json:"upstream,omitempty"`
	Access      Access          `json:"access"`
	Class       Class           `json:"class"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// Next is said with every read, see EngineTool.Next.
	Next string `json:"-"`
	// Whole: see EngineTool.Whole.
	Whole bool `json:"-"`
	// Savable is true for a write tool this engine, host and format can save
	// without loss. Only savable writes are offered.
	Savable bool `json:"savable,omitempty"`
	// Withheld names why a declared tool is not offered (see Withheld*). Empty
	// for an offered tool.
	Withheld string `json:"withheld,omitempty"`
	// Confirm: the person confirms every call of this write in the chat
	// first; the call answers needs_confirmation until then. A document only
	// the agent has worked on needs none (Confirmations.OwnDocument).
	Confirm bool `json:"confirm,omitempty"`
}

// Reasons a declared tool is withheld from the catalog.
const (
	WithheldNotInEngine  = "not_in_engine"   // the pinned engine does not report it
	WithheldFormat       = "format"          // the document's format cannot carry it
	WithheldNotSavable   = "not_savable"     // engine or host cannot save it losslessly
	WithheldBlocked      = "blocked"         // the policy blocks it (needs a rebuild, upstream work …)
	WithheldNoWrite      = "no_write_access" // the binding allows reading only
	WithheldHostDisabled = "host_disabled"   // a host pilot or switch keeps it off
	// WithheldUse and the name of another offered tool: that one does the same
	// and more, so this one is not shown beside it.
	WithheldUse = "use_"
)

// Catalog is what one document offers one run right now.
type Catalog struct {
	App       string `json:"app"`
	Format    string `json:"format"`
	EnginePin string `json:"engine_pin"`
	Version   int64  `json:"version"`
	// Handoff is how an open editor takes this application's agent versions.
	Handoff HandoffMode `json:"handoff"`
	Tools   []Tool      `json:"tools"`
	// Withheld lists declared tools not offered, with Tool.Withheld set. It
	// is for diagnostics and the capability matrix; the agent sees it only
	// with --withheld.
	Withheld []Tool `json:"withheld,omitempty"`
}

// Find returns the offered tool named name.
func (c Catalog) Find(name string) (Tool, bool) {
	for _, t := range c.Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// FindWithheld returns the withheld tool named name.
func (c Catalog) FindWithheld(name string) (Tool, bool) {
	for _, t := range c.Withheld {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// Document is the one authorised document a call is bound to. The binder
// fills it from the server's own records; nothing in it comes from the agent.
type Document struct {
	WorkspaceID  string `json:"workspace_id"`
	PageID       string `json:"page_id"`
	AttachmentID string `json:"attachment_id,omitempty"`
	App          string `json:"app"`
	// Format is the file extension without the dot, lower case (xlsx, docx,
	// dxf, figcraft, pdf).
	Format string `json:"format"`
	// Name is the file name as uploaded: untrusted text.
	Name string `json:"name,omitempty"`
	// Head is the latest saved version when the binding was made.
	Head      int64  `json:"head"`
	EnginePin string `json:"engine_pin,omitempty"`
	// Untouched: the agent made it in this chat and nobody has saved it since.
	// Service sets it for a write.
	Untouched bool `json:"-"`
}

// Source says how the run reached the document.
type Source string

const (
	// SourceAttached: the person attached the document to the run's message
	// (artifact_message_refs); writes need its consent.
	SourceAttached Source = "attached"
	// SourceOpen: the person had it open beside the chat (open_document, P1b).
	// Read only.
	SourceOpen Source = "open_document"
	// SourceChatFile: a file of the run's chat it may read (#5917,
	// chatqueue.RunFileAudience). Read only.
	SourceChatFile Source = "chat_file"
	// SourceCreated: the agent created it in this chat and the person still owns
	// it. It may change it in every later message of the chat until the person
	// turns its edits off.
	SourceCreated Source = "created"
	// SourceShared: the owner gave this agent access in Share. Edit lets it
	// change the document, Read and Propose only read it, until it is removed.
	SourceShared Source = "shared"
	// SourceTask: the person handed the document to the agent for one task
	// (a native Craft task).
	SourceTask Source = "task"
)

// Binding ties a call to a run and to what its person allowed. The host
// builds it on every call from the run token; it is never cached across runs
// and never taken from the agent.
type Binding struct {
	WorkspaceID string   `json:"workspace_id"`
	UserID      string   `json:"user_id"`
	AgentID     string   `json:"agent_id"`
	CrewID      string   `json:"crew_id"`
	RunID       string   `json:"run_id"`
	ChatID      string   `json:"chat_id"`
	MessageID   string   `json:"message_id"`
	Document    Document `json:"document"`
	Source      Source   `json:"source"`
	// Write is true only while the person's "Allow agent edits" holds for
	// this document on this message. ConsentVersion is the version they
	// allowed; a write over a version the person changed later is refused
	// as consent_stale unless the agent itself made the later versions.
	Write          bool  `json:"write"`
	ConsentVersion int64 `json:"consent_version,omitempty"`
	// Propose: a change is never saved here, only proposed to the person.
	Propose bool `json:"propose,omitempty"`
	// Warnings go with every answer about this document.
	Warnings []string `json:"-"`
}

// Call is one tool call of the agent, after the host parsed it.
type Call struct {
	Tool   string          `json:"tool"`
	Params json.RawMessage `json:"params,omitempty"`
	// BaseVersion is the version the agent read. A write over any other head
	// is refused as version_moved. Required for writes.
	BaseVersion int64 `json:"base_version,omitempty"`
	// RequestID makes a write idempotent: the same id returns the first
	// outcome and never applies twice. Required for writes.
	RequestID string `json:"request_id,omitempty"`
	// ConfirmationID repeats a needs_confirmation call after the person
	// confirmed it. It is not part of the call's identity (callSHA).
	ConfirmationID string `json:"confirmation_id,omitempty"`
	// CopyAs names a new document that takes the result of a write instead of
	// this one, with what it lost listed (Copier). This document stays as is.
	CopyAs string `json:"copy_as,omitempty"`
}

// Copy is the new document a write with Call.CopyAs made.
type Copy struct {
	PageID  string `json:"page_id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Version int64  `json:"version"`
	URL     string `json:"url"`
}

// Change is one entry of a change list: what a write did, in the
// application's own terms, without document content.
type Change struct {
	// Kind is the application's change kind: cells, text, entity, node,
	// annotation, sheet, chart, page …
	Kind string `json:"kind"`
	// Target is where: a range, a paragraph id, an entity handle, a node id,
	// a page number.
	Target string `json:"target,omitempty"`
	// Count is how many items changed, when it is countable.
	Count int `json:"count,omitempty"`
}

// Loss is one thing the save could not keep. Any loss refuses the save.
type Loss struct {
	Part   string `json:"part"`
	Reason string `json:"reason,omitempty"`
}

// Candidate is what an adapter's Write returns: the application's new bytes
// for the document and what changed. It is not saved until the host verified
// it.
type Candidate struct {
	Bytes   []byte   `json:"-"`
	Changes []Change `json:"changes"`
	// Losses the engine itself reported. Non-empty refuses the save.
	Losses   []Loss   `json:"losses,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// Commands the open editor can replay (HandoffReplay), as the editor's
	// own command objects. Optional.
	Commands json.RawMessage `json:"commands,omitempty"`
	// Unchanged: the tool matched nothing; no version is written.
	Unchanged bool `json:"unchanged,omitempty"`
	// Stored becomes Outcome.Stored once Verify passed and the save committed.
	Stored json.RawMessage `json:"-"`
	// Files become Outcome.Files.
	Files []string `json:"-"`
}

// Status of a call outcome.
type Status string

const (
	StatusRead      Status = "read"
	StatusSaved     Status = "saved"
	StatusUnchanged Status = "unchanged"
	StatusProposed  Status = "proposed"
	StatusRefused   Status = "refused"
	// StatusNeedsConfirmation: nothing ran; the person is asked in the chat
	// (Outcome.Confirmation). Call again with its id once they confirmed.
	StatusNeedsConfirmation Status = "needs_confirmation"
	// StatusCopied: the result is a new document (Outcome.Copy); the one the
	// call named has no new version.
	StatusCopied Status = "copied"
)

// Outcome is the answer to one call, as the agent receives it.
type Outcome struct {
	Status Status `json:"status"`
	App    string `json:"app"`
	PageID string `json:"page_id"`
	Tool   string `json:"tool"`
	// Result is a read tool's answer, from the engine, bounded.
	Result json.RawMessage `json:"result,omitempty"`
	// Next says how to change what was read.
	Next *NextStep `json:"next,omitempty"`
	// Version is the version read, or the new version a write saved.
	Version     int64    `json:"version,omitempty"`
	BaseVersion int64    `json:"base_version,omitempty"`
	RequestID   string   `json:"request_id,omitempty"`
	Changes     []Change `json:"changes,omitempty"`
	// Stored says briefly what a saved write left in the document, in the
	// application's own terms, so that the agent need not read it again. It
	// holds only what the host compared with the saved bytes, and no content.
	Stored   json.RawMessage `json:"stored,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
	// Files are where the pictures a write put in came from, as the call
	// named them.
	Files []string `json:"files,omitempty"`
	// AuditID names the audit record of a write.
	AuditID string `json:"audit_id,omitempty"`
	// Replayed: the same request_id was answered before; nothing new ran.
	Replayed bool `json:"replayed,omitempty"`
	// Undo is set on the outcome of an undo.
	Undo *UndoInfo `json:"undo,omitempty"`
	// Editor is the hand-off the open editor receives for a saved write.
	Editor  *HandoffEvent `json:"editor,omitempty"`
	Refusal *Refusal      `json:"refusal,omitempty"`
	// Confirmation is the question put to the person (needs_confirmation).
	Confirmation *Confirmation `json:"confirmation,omitempty"`
	// Copy is the new document (copied), Losses what it lacks of this one.
	Copy   *Copy  `json:"copy,omitempty"`
	Losses []Loss `json:"losses,omitempty"`
	// ProposalID names the proposal of a proposed write.
	ProposalID string `json:"proposal_id,omitempty"`
}

// NextStep is what a read adds for the change that usually follows it.
type NextStep struct {
	Hint    string                 `json:"hint"`
	Schemas map[string]StartSchema `json:"schemas,omitempty"`
}

// Confirmation is one pending question to the person: run this exact call
// (tool, params, base version) on this document, for this run. It is bound
// to the binding's user, run and document, single use, and short-lived.
type Confirmation struct {
	ID          string `json:"id"`
	Summary     string `json:"summary"`
	Tool        string `json:"tool"`
	PageID      string `json:"page_id"`
	BaseVersion int64  `json:"base_version"`
	ExpiresAt   string `json:"expires_at"`
}

// HandoffEvent is what an open editor of the document receives after an
// agent saved a version: through the craft_call result the chat card
// publishes (lib/mooring/craft-agent-tools.ts) and through the document's
// event stream as "agent_version".
type HandoffEvent struct {
	Type        string      `json:"type"` // always "craft.agent_version"
	App         string      `json:"app"`
	PageID      string      `json:"page_id"`
	Version     string      `json:"version"`
	BaseVersion string      `json:"base_version"`
	ContentHash string      `json:"content_hash,omitempty"`
	Mode        HandoffMode `json:"mode"`
	Tool        string      `json:"tool"`
	RequestID   string      `json:"request_id,omitempty"`
	Changes     []Change    `json:"changes"`
	// Commands for HandoffReplay only.
	Commands json.RawMessage `json:"commands,omitempty"`
	AgentID  string          `json:"agent_id"`
	RunID    string          `json:"run_id"`
	// Undo is set when this version undid an agent version.
	Undo *UndoInfo `json:"undo,omitempty"`
}

// HandoffEventType is HandoffEvent.Type.
const HandoffEventType = "craft.agent_version"

// UndoInfo is what an undo needs and records. Undo never rewrites history:
// it saves a new version whose bytes are those of RestoresVersion.
type UndoInfo struct {
	// UndoesVersion is the agent version being undone.
	UndoesVersion int64 `json:"undoes_version"`
	// RestoresVersion is the version before it, whose bytes become new.
	RestoresVersion int64 `json:"restores_version"`
}

// AuditRecord is one audited call. It never carries document content.
type AuditRecord struct {
	At          time.Time `json:"at"`
	Binding     Binding   `json:"binding"`
	Tool        string    `json:"tool"`
	Class       Class     `json:"class"`
	Access      Access    `json:"access"`
	RequestID   string    `json:"request_id,omitempty"`
	BaseVersion int64     `json:"base_version,omitempty"`
	Version     int64     `json:"version,omitempty"`
	Status      Status    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	Changes     []Change  `json:"changes,omitempty"`
	// CopyPageID is the new document of a copied write.
	CopyPageID string `json:"copy_page_id,omitempty"`
	// ProposalID is the proposal of a proposed write.
	ProposalID string `json:"proposal_id,omitempty"`
	// ParamsSHA256 identifies the exact parameters without storing them.
	ParamsSHA256 string    `json:"params_sha256,omitempty"`
	Undo         *UndoInfo `json:"undo,omitempty"`
	// Handoff is how the open editor takes a saved write (set on saves), so
	// the store can record the editor's event with the version.
	Handoff HandoffMode `json:"handoff,omitempty"`
}

// EditorEvent is the hand-off event of a saved write described by rec, at the
// saved version with the saved bytes' hash. Replay commands are not part of
// it: they travel only in the call's own outcome.
func (rec AuditRecord) EditorEvent(version int64, contentHash string) HandoffEvent {
	mode := rec.Handoff
	if rec.Undo != nil && mode == HandoffReplay {
		mode = HandoffReload
	}
	return HandoffEvent{Type: HandoffEventType, App: rec.Binding.Document.App, PageID: rec.Binding.Document.PageID,
		Version: strconv.FormatInt(version, 10), BaseVersion: strconv.FormatInt(rec.BaseVersion, 10), ContentHash: contentHash,
		Mode: mode, Tool: rec.Tool, RequestID: rec.RequestID, Changes: rec.Changes, AgentID: rec.Binding.AgentID, RunID: rec.Binding.RunID, Undo: rec.Undo}
}

// EngineTool is one tool the pinned engine reports about itself (its MCP
// tools/list or command registry), before the policy cut.
type EngineTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	// Next tells an agent that reads the document that one call of this tool
	// does the change that usually follows. "" for any other tool.
	Next string `json:"-"`
	// Whole: the tool does every kind of change to this document, so a search
	// shows it before the ones it matches.
	Whole bool `json:"-"`
}

// Adapter wraps one Craft application's pinned engine. It never decides who
// may call it: the Service binds, gates and records every call first.
type Adapter interface {
	// App is the craftapps id (gridcraft, wordcraft, cadcraft, figcraft,
	// pdfcraft).
	App() string
	// Handoff is how this application's open editor takes an agent version.
	Handoff(doc Document) HandoffMode
	// EngineTools lists what the pinned engine reports for this document,
	// from its own registry. The Service cuts it to the policy.
	EngineTools(ctx context.Context, doc Document) ([]EngineTool, error)
	// Savable says whether this engine, host and document can save a write
	// of tool losslessly, and why not.
	Savable(ctx context.Context, doc Document, tool PolicyTool) (bool, string)
	// Read runs a read tool on current, the bytes of the latest version
	// (doc.Head is its number). current is nil for a Committer adapter,
	// which reads through its own host path.
	Read(ctx context.Context, doc Document, call Call, current []byte) (json.RawMessage, error)
	// Write runs a write tool on base (the bytes of call.BaseVersion) and
	// returns the application's new bytes. It saves nothing.
	Write(ctx context.Context, doc Document, call Call, base []byte) (Candidate, error)
	// Verify is the host's own check of candidate against base for the
	// tool's class, independent of the engine's word. An error refuses the
	// save as lost_fidelity.
	Verify(ctx context.Context, doc Document, tool Tool, call Call, base, candidate []byte) error
}

// Committer is an optional Adapter extension for an application whose host
// already owns a hardened save path (GridCraft cells: lease, CAS, ledger,
// undo log). The Service still binds, gates and checks the catalog, base
// version and request id first; Commit then saves and reports.
type Committer interface {
	Commit(ctx context.Context, b Binding, tool Tool, call Call) (Outcome, error)
}
