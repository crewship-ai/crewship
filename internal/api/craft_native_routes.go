package api

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// CraftNativeHTTPConfig is trusted startup policy for the separate native profile.
// Its zero value keeps the profile and every lease mutation unavailable.
type CraftNativeHTTPConfig struct {
	Enabled  bool
	Profiles map[string]CraftNativeDocumentProfile
	// RetainedWordProfiles serve existing documents without changing their pins.
	RetainedWordProfiles     []CraftNativeDocumentProfile
	RequireWordCompatibility bool
	AgentsEnabled            bool
	AgentApply               CraftNativeAgentApply
	AgentInspect             CraftNativeAgentInspect
	// GridCraftMCPReader opens a qualified hosted worker by trusted document profile.
	GridCraftMCPReader func(CraftNativeDocumentProfile) *craftsession.Manager
	// GridCraftMCPStructural opens the hosted worker with the structural profile (variant C2)
	// for an engine module that carries it, else nil: no structural tool is then offered.
	GridCraftMCPStructural func(CraftNativeDocumentProfile) *craftsession.Manager
	// SheetEdit is the engine that changes a whole workbook in one run, or nil.
	SheetEdit              func(CraftNativeDocumentProfile) sheetedit.Engine
	GridCraftMCPPilot      func(context.Context, string, string) bool
	GridCraftMCPWritePilot func(context.Context, *sql.Tx, string, string) bool
	// CraftAgents holds the craftagent adapters of the applications other
	// than GridCraft (docs/specs/craft-native.md). Nil or an empty registry binds Sheets only.
	CraftAgents *craftagent.Registry
	// SheetComputed records a Sheet document the server's own engine wrote
	// with every value recalculated (a finished import), so the engine session
	// that later opens exactly those bytes keeps their values. Nil does nothing.
	SheetComputed func(CraftNativeDocumentProfile, []byte)
	// SheetTrusted reports whether a Sheet document's bytes are exactly ones
	// the server's own engine wrote with every value computed. Nil trusts none.
	SheetTrusted func(CraftNativeDocumentProfile, []byte) bool
	// SheetRecalculate fills in formula results a workbook does not hold. Nil
	// leaves such Sheets as they are.
	SheetRecalculate CraftSheetRecalculate
	// Policy applies the instance administrator's Word, Sheet and agent
	// settings. Nil allows everything the profiles allow (package tests).
	Policy *craftapps.Policy
	// Components describes each application's runnable parts for Admin.
	Components map[string]craftapps.Component
	// Install installs an application's package (downloading it when
	// archive is nil) and returns its profile, ready to run. Nil means
	// applications cannot be installed while the server runs.
	Install CraftComponentInstall
	// AutoInstall lets Router.StartCraftInstalls download, in the background,
	// every application that is on and not installed yet (with Install).
	AutoInstall bool
	// InstallEarlierWord adds an earlier Word version that documents need and
	// this server lacks. Nil means the server must not fetch any.
	InstallEarlierWord CraftEarlierWordInstall
	// EarlierWordDownloads lists the exact profiles this installer can fetch
	// independently of the current Word package.
	EarlierWordDownloads map[CraftWordIdentity]bool
	// Package-private trusted clock injection; server configuration uses the native boot clock.
	newOwnerClock func() (mooring.OwnerClock, error)
}

// CraftComponentInstall installs one application's package; see
// CraftNativeHTTPConfig.Install.
type CraftComponentInstall func(ctx context.Context, application string, archive io.Reader) (CraftNativeDocumentProfile, craftapps.Component, error)

func WithCraftNativeHTTP(c CraftNativeHTTPConfig) RouterOption {
	profiles := make(map[string]CraftNativeDocumentProfile, len(c.Profiles))
	for key, profile := range c.Profiles {
		profiles[key] = profile
	}
	c.Profiles = profiles
	c.RetainedWordProfiles = append([]CraftNativeDocumentProfile(nil), c.RetainedWordProfiles...)
	components := make(map[string]craftapps.Component, len(c.Components))
	for key, component := range c.Components {
		components[key] = component
	}
	c.Components = components
	return func(r *Router) { r.craftNativeHTTPConfig = c }
}
func (r *Router) registerCraftNativeRoutes() {
	var clock mooring.OwnerClock
	var applications map[string]craftNativeApplication
	unsupported, clockFailed := false, false
	if r.craftNativeHTTPConfig.Enabled {
		var err error
		applications, r.craftNativeHTTPConfig.Profiles, err = r.qualifyStartupProfiles()
		if err != nil {
			r.craftNativeStartupErr = err
			return
		}
		factory := r.craftNativeHTTPConfig.newOwnerClock
		if factory == nil {
			factory = mooring.NewBootOwnerClock
		}
		clock, err = factory()
		if err != nil && (r.craftNativeHTTPConfig.Install == nil || !craftNativeOnlyReleaseProfiles(r.craftNativeHTTPConfig)) {
			r.craftNativeStartupErr = err
			return
		}
		if err != nil {
			// Release components without a suspend-aware clock: the server
			// starts, Word and Sheet are unavailable and say why. A system
			// Crewship knows no clock for differs from one that failed here.
			unavailable := craftapps.Component{Reason: craftapps.ReasonClockUnsupported}
			if unsupported = errors.Is(err, mooring.ErrOwnerClockUnsupported); !unsupported {
				clockFailed = true
				unavailable = craftapps.Component{Reason: craftapps.ReasonClockUnreadable, Detail: err.Error()}
			}
			r.logger.Warn("Word and Sheet are unavailable: no suspend-aware clock for edit locks", "reason", unavailable.Reason, "error", err)
			for app := range r.craftNativeHTTPConfig.Components {
				r.craftNativeHTTPConfig.Components[app] = unavailable
			}
			r.craftNativeHTTPConfig.Enabled, r.craftNativeHTTPConfig.AgentsEnabled, r.craftNativeHTTPConfig.Install = false, false, nil
			r.craftNativeHTTPConfig.Profiles, applications, clock = map[string]CraftNativeDocumentProfile{}, nil, nil
		}
	}
	m := newCraftNativeHTTP(r.pages, r.craftNativeHTTPConfig.Enabled, clock)
	m.unsupported, m.clockFailed = unsupported, clockFailed
	if r.pages != nil {
		m.apps = newCraftAppsGate(r.craftNativeHTTPConfig.Policy, r.pages.db)
	}
	r.craftNativeHTTP = m
	d := newCraftNativeDocumentsHTTP(m, applications)
	for app, p := range r.craftNativeHTTPConfig.Profiles {
		d.profiles[app] = p
	}
	d.computed = r.craftNativeHTTPConfig.SheetComputed
	d.trusted = r.craftNativeHTTPConfig.SheetTrusted
	if r.pages != nil {
		d.recalculations = newSheetRecalculations(d, r.pages.db, r.logger, r.craftNativeHTTPConfig.SheetRecalculate)
		m.recalculations = d.recalculations
	}
	d.previews = newContentPreviews(r.db, r.logger, d.engineOf)
	if r.pages != nil {
		r.pages.drawings = newArtifactDrawings(r.pages, d.cadEngine)
	}
	d.requireWordCompatibility = r.craftNativeHTTPConfig.RequireWordCompatibility
	for _, p := range r.craftNativeHTTPConfig.RetainedWordProfiles {
		q, err := qualifyRetainedWord(p)
		if err != nil {
			r.logger.Error("retained WordCraft profile unavailable", "error", err)
			continue
		}
		d.retainedWord[q.application.documentPin()] = q
	}
	d.warmEngines(r.db, r.logger)
	r.craftNativeDocuments = d
	m.editorState = r.craftEditorState
	m.agents = newCraftNativeAgentManager(m, d, r.craftNativeHTTPConfig)
	_ = m.agents.start(r.webhookHandler)
	m.agents.startConfirmationSweep(craftConfirmationSweep)
	m.agents.preloadGridCraftTools()
	authed, wsCtx := r.authMw.RequireAuth, r.authMw.RequireWorkspace
	// Availability is Page-scoped and never treats an old profile as native.
	// openapi: responses 200,401,403
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/availability", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.availability)))))
	// Whether an agent may change this Sheet if it is attached to the next
	// message of the caller's chat, and the reason when not. Advice only.
	// openapi: responses 200,400,401,403,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/agent-access", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.agentAccess)))))
	// The owner turns the edits of a document this chat's agent created off or
	// on; an agent run is refused.
	// openapi: responses 200,400,401,403,404
	r.authedMut("PUT", "/api/v1/pages/{slug}/craft/agent-access", roleSelf, m.setAgentAccess)
	// The artifacts a person attached to the messages of a chat they may read,
	// each shown only while they may see it. Read-only, metadata only.
	// openapi: responses 200,400,401,403,404,503
	r.mux.Handle("GET /api/v1/chats/{chatId}/artifact-refs", authed(wsCtx(r.providerAccountPolicy(r.chatArtifactRefs(m)))))
	// Every mutation declares its per-object authority gate; the handler checks
	// original credentials and Page rights, including CLI read/write scopes.
	// openapi: responses 201,400,401,403,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/sessions", roleSelf, m.sessions)
	// openapi: responses 202,400,401,403,409,413,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/tasks", roleSelf, m.agents.task)
	// openapi: responses 200,401,403,404,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/tasks/{workID}", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.agents.taskStatus)))))
	// openapi: responses 200,202,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/tasks/cancel", roleSelf, m.agents.cancelTask)
	// openapi: responses 200,400,401,403,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/sessions/reauthorize", roleSelf, m.reauthorize)
	// A closing page ends its own editor session (craft_native_end.go).
	// openapi: responses 200,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/sessions/end", roleSelf, m.endSession)
	// openapi: responses 200,401,403
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/lease", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.lease)))))
	// openapi: responses 200,401,403,409,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/events", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.events)))))
	// Who has the document open and who edits it: live read authority on every
	// heartbeat, memory only.
	// openapi: responses 200,400,401,403,404,429,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/presence", roleSelf, m.presence(r.documentPresenceHub))
	// openapi: responses 200,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease", roleSelf, m.acquire)
	// openapi: responses 200,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease/acquire", roleSelf, m.acquire)
	// openapi: responses 200,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease/renew", roleSelf, m.renew)
	// openapi: responses 200,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease/release", roleSelf, m.release)
	// openapi: responses 201,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease/request-handoff", roleSelf, m.requestHandoff)
	// openapi: responses 200,400,401,403,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/lease/handoff", roleSelf, m.handoff)
	// openapi: responses 201,400,401,403,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/initialize", roleSelf, d.initialize)
	// openapi: responses 202,400,401,403,404,409,413,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/import", roleSelf, d.importStart)
	// The crew's document made from a file shared in a chat: the uploader
	// opens it first, the server publishes the stored file as version 1.
	socketPath := r.socketPath
	if socketPath == "" {
		socketPath = config.DefaultSocketPath()
	}
	d.sharedFiles = r.crewSharedFilesReader(socketPath)
	d.sharedFiles.chatDocumentExport = d.chatDocumentExport
	// openapi: responses 200,201,401,403,404,409,413,422,502,503,507
	r.authedMut("POST", "/api/v1/crews/{crewId}/shared-files/{attachmentId}/document", roleSelf, d.crewSharedDocument)
	// A chat's file opened in its Craft application: the chat's own document,
	// out of the Artifacts library until it is shared as an artifact.
	// openapi: responses 200,201,401,403,404,409,413,422,502,503,507
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document", roleSelf, d.chatAttachmentDocument)
	// openapi: responses 200,400,401,403,404,409,503
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share", roleSelf, d.chatAttachmentDocumentShare)
	// The person's answer to an agent write that changes a document's original
	// content (craft_call needs_confirmation).
	// openapi: responses 200,401,403,404
	r.mux.Handle("GET /api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(m.agents.confirmation)))))
	// openapi: responses 200,400,401,403,404,409
	r.authedMut("POST", "/api/v1/agents/{agentId}/chats/{chatId}/craft-confirmations/{confirmationId}", roleSelf, m.agents.confirmation)
	// openapi: responses 200,401,403,404,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/import/{id}", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.importStatus)))))
	// openapi: responses 201,401,403,404,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/import/{id}/initialize", roleSelf, d.importInitialize)
	// openapi: responses 200,401,403,404,409,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/import/{id}/document", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.importDocument)))))
	// openapi: responses 200,401,403,404,422,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/preview", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.preview)))))
	// The small prepared preview of any page, for a card (content_preview_route.go).
	// openapi: query slide:integer; responses 200,401,403,404,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/preview", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.contentPreview)))))
	// A PDF or CAD document to read as a PDF, without an editing session (craft_native_view.go).
	// openapi: query pdf:string; responses 200,206,304,401,403,404,416,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/view", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.view)))))
	// openapi: responses 200,400,401,403,409,422,500,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/share", roleSelf, m.whileWriting(d.shareSnapshot))
	// openapi: responses 200,401,403,409,422,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.readSnapshot)))))
	// Whether the formula results in the Sheet's current file can be used, and
	// a person's answer when they cannot: calculate again, or edit anyway.
	// openapi: responses 200,401,403,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/calculation", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.calculation)))))
	// openapi: responses 200,400,401,403,404,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/calculation", roleSelf, m.whileWriting(d.decideCalculation))
	// openapi: query attemptId:string; responses 200,400,401,403,404,409,422,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/action", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.sheetAction)))))
	// openapi: responses 200,201,400,401,403,404,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/action", roleSelf, m.whileWriting(d.sheetAction))
	// openapi: responses 200,401,403,409,413,422,500,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/migrate-workbook", roleSelf, m.whileWriting(d.migrateWorkbook))
	// openapi: responses 200,401,403,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/original-workbook", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.downloadLegacyWorkbook)))))
	// Read-only version history, same admission and private read authority as
	// the document read; the craft_version_history workspace flag keeps it off.
	// openapi: responses 200,401,403,404,409,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/versions", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.listVersions)))))
	// openapi: responses 200,201,400,401,403,404,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/undo", roleSelf, m.whileWriting(d.undoOperation))
	// openapi: query operation_id:string!; responses 200,400,401,403,404,409,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/undo", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.readUndoReceipt)))))
	// openapi: responses 200,400,401,403,404,409,413,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/operations", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.listOperations)))))
	// One historical version's bytes, read-only, same authority, audit and flag.
	// openapi: responses 200,400,401,403,404,409,422,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/versions/{version}", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.readVersion)))))
	// The Sheet as an xlsx download: the document read's authority, audited (craft_native_export.go).
	// openapi: responses 200,400,401,403,404,409,413,422,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/export.xlsx", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.exportXLSX)))))
	// The Word document as a docx download, under the same rules (craft_native_word_export.go).
	// openapi: responses 200,400,401,403,404,409,413,422,500,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/document/export.docx", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.exportDOCX)))))
	// openapi: responses 200,400,401,403,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/save", roleSelf, m.whileWriting(d.saveSnapshot))
	// openapi: responses 200,400,401,403,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/import", roleSelf, m.whileWriting(d.importSnapshot))
	// openapi: responses 200,400,401,403,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/restore", roleSelf, m.whileWriting(d.restoreSnapshot))
	// openapi: responses 200,400,401,403,409,410,422,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/document/reconcile", roleSelf, m.whileWriting(d.reconcileSnapshot))
	// Agent proposals prepared while a human holds the lease (#4480).
	// openapi: responses 200,401,403,409,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/proposals", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.listProposals)))))
	// openapi: responses 200,401,403,404,409,503
	r.mux.Handle("GET /api/v1/pages/{slug}/craft/proposals/{proposalID}", authed(wsCtx(r.providerAccountPolicy(http.HandlerFunc(d.proposalDocument)))))
	// openapi: responses 200,400,401,403,404,409,413,422,503,507
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/proposals/{proposalID}/accept", roleSelf, m.whileWriting(d.acceptProposal))
	// openapi: responses 200,400,401,403,404,409,503
	r.authedMut("POST", "/api/v1/pages/{slug}/craft/proposals/{proposalID}/reject", roleSelf, m.whileWriting(d.rejectProposal))

}

// craftNativeOnlyReleaseProfiles reports whether every profile comes from a
// release package (none from an operator's explicit native configuration).
// Only then, and only while packages can be installed, does a missing clock
// leave the server running with Word and Sheet unavailable; an operator's
// explicit native configuration still refuses to start.
func craftNativeOnlyReleaseProfiles(c CraftNativeHTTPConfig) bool {
	for _, p := range c.Profiles {
		if !p.Bundled {
			return false
		}
	}
	return true
}

// qualifyStartupProfiles qualifies the operator's profiles together (any
// error refuses startup, as before) and each installed release package on
// its own: one that does not qualify leaves only that application
// unavailable, so installing a package can never take the server down.
func (r *Router) qualifyStartupProfiles() (map[string]craftNativeApplication, map[string]CraftNativeDocumentProfile, error) {
	operator := map[string]CraftNativeDocumentProfile{}
	release := map[string]CraftNativeDocumentProfile{}
	for app, p := range r.craftNativeHTTPConfig.Profiles {
		if p.Bundled {
			release[app] = p
		} else {
			operator[app] = p
		}
	}
	applications, profiles, err := qualifyCraftNativeProfiles(operator, r.craftNativeHTTPConfig.SheetTrusted)
	if err != nil {
		return nil, nil, err
	}
	for app, p := range release {
		a, q, err := qualifyCraftNativeProfiles(map[string]CraftNativeDocumentProfile{app: p}, r.craftNativeHTTPConfig.SheetTrusted)
		if err != nil {
			r.logger.Error("installed Craft application cannot run", "application", app, "error", err)
			c := r.craftNativeHTTPConfig.Components[app]
			c.Available, c.Reason, c.Detail = false, craftapps.ReasonEngineStartFailed, err.Error()
			if r.craftNativeHTTPConfig.Components == nil {
				r.craftNativeHTTPConfig.Components = map[string]craftapps.Component{}
			}
			r.craftNativeHTTPConfig.Components[app] = c
			continue
		}
		applications[app], profiles[app] = a[app], q[app]
	}
	return applications, profiles, nil
}

// crewSharedFilesReader reads the bytes of files shared from chats: blob rows
// from the storage root, older output-tree rows through crewshipd.
func (r *Router) crewSharedFilesReader(socketPath string) *ProxyHandler {
	p := NewProxyHandler(r.db, r.logger, socketPath)
	p.SetStoragePath(r.storagePath)
	return p
}
