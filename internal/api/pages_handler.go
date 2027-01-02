package api

// Pages — the HTTP surface (docs/specs/pages.md §11, §11b).
//
// A page holds no query, no datasource, no connection string and no
// credentials: it renders the last payload a producer pushed, plus the
// metadata the SERVER attached to that push. That single property is what
// shapes this file — there is nothing here that fetches anything, and every
// decision that could be a lie (who may see a panel, how old its data is, who
// produced it) is made server-side.
//
// Wire decisions this file implements, all pinned in §11b:
//
//	 1. Routes are workspace-unscoped (/api/v1/pages/...), with wsCtx supplying
//	    the workspace, following saved-views rather than pipelines.
//	 2. Create/update carry the PARSED spec as JSON, never YAML verbatim — the
//	    server has to validate it, and it cannot validate an opaque string.
//	 3. SLA is `sla_seconds` (integer) on the wire; `sla: 30s` is YAML sugar the
//	    CLI converts.
//	 4. Provenance is a NESTED object {producer, run_id, produced_at}, because
//	    flat fields collide with payload keys the moment a producer emits
//	    `produced_at` itself.
//	 8. There are FOUR panel states and the SERVER sends the fourth: it knows
//	    there is no page_panel_data row, and letting the client infer
//	    `never_produced` from an absent field is how two clients end up
//	    disagreeing.
//
// The error envelope is {"error": …} throughout (replyError), which is what
// hooks/use-pages.ts reads and what internal/cli/client.go CheckError surfaces
// as the CLI's message. The one exception is the oversize rejection, which is
// the richer 422 envelope from internal/sidecar/memory_write.go — see
// pages_data.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/pagebuild"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/policy"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
	"github.com/crewship-ai/crewship/internal/ws"
)

// PageHandler serves the Pages surface.
//
// The clock is injected for the same reason internal/pages injects one: the
// freshness verdict is arithmetic against it, and "a panel goes stale exactly
// at its SLA" is only testable if the test owns the clock.
type PageHandler struct {
	designOnce sync.Once
	design     *designHTTP
	// tickets checks which session a page's Design socket belongs to.
	tickets interface {
		ValidateWS(ticket string) (*auth.Claims, error)
	}

	peopleOnce  sync.Once
	peopleGuard *documentPeopleGuard

	artifactMasterToken string
	// crewFiles and storagePath serve files attached to artifact versions
	// (pages_artifact_files.go): where they are copied from and kept.
	crewFiles                        crewFileOpener
	storagePath                      string
	drawings                         *artifactDrawings
	documentStoreOptions             documents.Options
	documentCall                     func(context.Context, string, string, string, string, any) ([]byte, int, error)
	restrictedWorkflow               func() *restrictedworkflow.Service
	projectStore                     *pages.ProjectStore
	builds                           *pageBuildCoordinator
	buildAdmission                   sync.Map // request ID -> channel closed after admission
	pageArtifacts                    *pagebuild.Store
	pageRuntimeOrigin                string
	pageRuntimeDerived               bool // derived for a localhost Studio; see runtimeOriginFor
	pageRuntimeDevelopmentSameOrigin bool
	pageStudioOrigin                 string
	db                               *sql.DB
	hub                              *ws.Hub
	logger                           *slog.Logger
	journal                          journal.Emitter
	// lostCapabilityJournaled holds the runs whose lost artifact capability
	// was already journaled by this process (#5339), so concurrent calls of
	// one run journal it once even before the async journal row lands. It is
	// bounded and forgets a run after the longest run TTL.
	lostCapabilityJournaled artifactrun.Once
	// refusedCallJournaled limits the journal to one entry per agent, kind of
	// call and reason (pages_call_refusals.go).
	refusedCallJournaled artifactrun.Once
	clock                pages.Clock
	// pushLimits is §10b.3's push rate, layer 1: per-panel and per-workspace
	// token buckets over the values in internal/ratelimitcfg. Held on the
	// handler rather than in a package global so a test owns its own buckets,
	// and so the numbers are read once per process instead of per request.
	// Layer 2 — the floor that survives more than one replica — is in the push
	// transaction itself (pages_data.go).
	pushLimits *pages.PushLimiter
	// addressTries bounds how many short addresses one person can try.
	addressTries *pagePublicLimiter
	// formSends bounds how many times one person can send forms.
	formSends *pagePublicLimiter
	// Client links (pages_client_link.go): limits, checks of access codes, and
	// how a link is mailed. clientBackground runs work after the response; nil
	// runs it at once.
	clients          clientLimits
	clientCodes      *pagePasswordAdmission
	clientPDFs       *pagePasswordAdmission
	publicPDFs       *pagePasswordAdmission
	clientMail       mailer.Mailer
	clientBase       *url.URL
	clientBackground func(context.Context, func(context.Context))
	// taskSets does the same for ticking off tasks.
	taskSets *pagePublicLimiter
	// contentFollowup continues an agent whose owner just let it add content.
	contentFollowup atomic.Pointer[ContentFollowuper]
	// automationRefresh reloads the in-memory automation registry after this
	// handler has written wake-gate rules. Nil in tests and in any process
	// that runs no registry; see SetAutomationRefresh in pages_wake.go for why
	// the alternative is a gate that does nothing for up to a minute after it
	// is authored.
	automationRefresh func(context.Context)
	// policyResolver backs the autonomy gate on the agent-authored internal
	// create route (pages_internal_save.go, policy.ActionPageCreate). Nil
	// for every human-facing route on this handler — they need no gate, a
	// human already passed the page.create role/capability check.
	policyResolver *policy.Resolver
	// instanceAgents is the instance administrator's Craft policy; with
	// agents in Word and Sheet on, it opens the chat Sheet path only (see
	// craft_chat_sheet_switch.go). Nil (package tests, helper handlers)
	// leaves that path to the stored flag.
	instanceAgents *craftapps.Policy
}

// SetInstanceAgents wires the Craft policy whose agents switch opens the chat
// Sheet path. Returns the handler.
func (h *PageHandler) SetInstanceAgents(p *craftapps.Policy) *PageHandler {
	h.instanceAgents = p
	return h
}

// SetPolicyResolver wires the autonomy resolver the internal create route
// gates on. Same convention as AgentHandler/SkillProposedHandler.
func (h *PageHandler) SetPolicyResolver(r *policy.Resolver) { h.policyResolver = r }

// NewPageHandler builds the handler with the production clock.
func NewPageHandler(db *sql.DB, hub *ws.Hub, logger *slog.Logger) *PageHandler {
	return &PageHandler{
		db:           db,
		hub:          hub,
		logger:       logger,
		clock:        pages.SystemClock{},
		pushLimits:   pages.NewConfiguredPushLimiter(),
		addressTries: newPagePublicLimiter(func() int { return artifactAddressTriesPerHour }, artifactAddressTriesBurst),
		formSends:    newPagePublicLimiter(func() int { return artifactFormSendsPerHour }, artifactFormSendsBurst),
		clients:      newClientLimits(),
		clientCodes:  newClientCodeAdmission(),
		clientPDFs:   newClientDrawingAdmission(),
		publicPDFs:   newPublicDrawingAdmission(),
		taskSets:     newPagePublicLimiter(func() int { return artifactTaskSetsPerHour }, artifactTaskSetsBurst),
	}
}

// SetJournal wires the journal emitter. An unauthorised push is a signal, not
// noise (§7.1b rule 3), and the journal entry is half of that signal.
func (h *PageHandler) SetJournal(e journal.Emitter) *PageHandler {
	h.journal = e
	return h
}

// SetClockForTesting swaps the time source. Returns the handler so a test can
// chain it onto the constructor.
func (h *PageHandler) SetClockForTesting(c pages.Clock) *PageHandler {
	if c != nil {
		h.clock = c
	}
	return h
}

func (h *PageHandler) evaluator() *pages.Evaluator { return pages.NewEvaluator(h.clock) }

// ── The wire ───────────────────────────────────────────────────────────────

// pageProvenance is §11b decision 4: nested, never flat.
type pageProvenance struct {
	Producer   string `json:"producer"`
	RunID      string `json:"run_id"`
	ProducedAt string `json:"produced_at"`
}

// pagePanelWire is one panel as the API sends and accepts it.
//
// The first block is the SPEC (what a human or an agent authored); the second
// is the SNAPSHOT (what the server computed and attached). Nothing in the
// second block is writable: a request body that carries `state` or
// `provenance` has those fields ignored, because §4 rules 2 and 5 make them
// the server's to write and §7.1b makes identity a property of the token.
type pagePanelWire struct {
	ID         string `json:"id"`
	Schema     string `json:"schema"`
	Title      string `json:"title,omitempty"`
	Owner      string `json:"owner"`
	Producer   string `json:"producer"`
	SLASeconds int    `json:"sla_seconds"`
	Span       int    `json:"span"`
	Public     bool   `json:"public,omitempty"`

	// ProducerAuthorization is set only on a panel whose agent producer the
	// page's owner has not authorized (#5260): the reason says so, and this
	// tells the client which producer and whether this viewer may fix it.
	ProducerAuthorization *pageProducerAuthorizationWire `json:"producer_authorization,omitempty"`

	// Embed is the server-resolved URL for an embed.v1 panel, and nothing
	// else ever carries one. See embedWire.
	Embed *pageEmbedWire `json:"embed,omitempty"`

	// Icon is the author's glyph for this panel, from the closed set in
	// internal/pages/icons.go. It rides on BOTH halves of this struct, unlike
	// the actions and the gates below: the client draws the header, so a
	// document that carried the icon only on the write path would render every
	// panel with its schema's icon and lose the distinction on the next read.
	// A panel that declares none sends nothing, and the client falls back to
	// the schema's own icon.
	Icon string `json:"icon,omitempty"`

	// Tab is the name on the tab bar this panel appears under
	// (internal/pages/tabs.go). It rides on BOTH halves of this struct for the
	// same reason the icon does — the client draws the bar, and a document that
	// carried the tab only on the write path would render every page as one
	// long scroll and lose the author's grouping on the next read.
	//
	// A page where no panel declares one sends nothing anywhere, and the client
	// draws no bar.
	Tab string `json:"tab,omitempty"`

	// Actions are the buttons this panel declares (§8b.1). They ride on the
	// WRITE half of this struct: a human authoring the page sends them, and the
	// server stores them in spec_json, which is the allow-list a click is
	// resolved against (§8b.2). They are not echoed on the read path here — a
	// panel's actions are served by GET …/panels/{id}/actions, which reads that
	// same stored spec (pages_actions.go), so there is one reader of it and a
	// sealed panel cannot leak its buttons through the page document.
	Actions []pages.PanelAction `json:"actions,omitempty"`

	// Wake and OnFailure are the sensor half of the panel (§5, §4 rule 4) and
	// ride on the WRITE half of this struct, like Actions: a human authors
	// them, the server stores them in spec_json, and spec_json is what the
	// gate compiler and the freshness sweeper read.
	//
	// They come BACK only under `authored`, through attachAuthoredHalf, for
	// the reason spelled out on Refresh below: a client that read a document
	// without them and saved it back would delete the gates. An earlier note
	// here said they were never echoed on the read path; that stopped being
	// true when attachAuthoredHalf started copying them.
	Wake      []pages.PanelWake     `json:"wake,omitempty"`
	OnFailure *pages.PanelOnFailure `json:"on_failure,omitempty"`

	// Refresh is the event that runs this panel's producer (§12 v1.1,
	// internal/pages/refresh.go). It rides on the WRITE half exactly like the
	// gates: it is authored, it is stored in spec_json, and it is read from
	// there by the rule compiler. It comes BACK only under `authored`, through
	// attachAuthoredHalf — the same narrowing the gates got, and for the same
	// reason: an editor that reads a document without it and saves that
	// document back would delete the trigger, and with it the `automations`
	// row that makes the trigger real.
	Refresh string `json:"refresh,omitempty"`

	State      string          `json:"state,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Provenance *pageProvenance `json:"provenance,omitempty"`
}

// pageSealedPanelWire is §11b decision 14: a panel the viewer may not see is
// serialised as EXACTLY this — no schema, no payload, no producer, no SLA.
//
// The placeholder rather than an omission is what keeps the page the same
// shape for everyone (§2.3): the grid does not reflow into a different layout
// depending on who is looking, and an agent assembling a cross-crew page can
// see that a slot is filled without seeing what fills it (§7.1b rule 2).
//
// `sealed` is present and true rather than inferred from missing fields,
// because the renderer must never mistake a serialisation bug for a permission
// decision — those are opposite failures and only one of them is safe.
type pageSealedPanelWire struct {
	PanelID       string `json:"panel_id"`
	Span          int    `json:"span"`
	Sealed        bool   `json:"sealed"`
	OwnerCrewName string `json:"owner_crew_name"`

	// Tab is the one field §11b decision 14's list has gained, and it is here
	// for the decision's OWN reason rather than in spite of it.
	//
	// The placeholder exists so the page has the same shape for everyone: the
	// grid does not reflow depending on who is looking. A tab bar is part of
	// that shape. Without this field a sealed panel would have no tab, would
	// fall onto the first one, and a tab whose panels are all foreign would
	// vanish from that reader's bar — which both reflows the page per viewer
	// and discloses, by the tab's absence, that everything on it belongs to a
	// crew they are not in. The tab name is authored page structure, exactly
	// like `span`; it says nothing about the panel's data, its producer or its
	// health, which is what the placeholder withholds.
	Tab string `json:"tab,omitempty"`
}

// pageWire is the page document returned by get/create/update.
//
// Panels is []any because it is heterogeneous by design: a full panel or a
// sealed placeholder, decided per panel and per viewer.
type pageWire struct {
	// PrivateAudience is the page's own classification, as in pageListWire.
	// Never omitted: a client must not have to treat an absent field as a
	// third state. A version marked as shared does not make it false.
	PrivateAudience        bool   `json:"private_audience"`
	CreatedByTest          bool   `json:"created_by_test"`
	CreatedByAgent         bool   `json:"created_by_agent,omitempty"`
	Archived               bool   `json:"archived"`
	ArchivedAt             string `json:"archived_at,omitempty"`
	ArtifactKind           string `json:"artifact_kind,omitempty"`
	ArtifactProfile        string `json:"artifact_profile,omitempty"`
	ArtifactSharedVersion  int    `json:"artifact_shared_version,omitempty"`
	NativeCraftApplication string `json:"native_craft_application,omitempty"`
	HasDocument            bool   `json:"has_document"`
	HasArtifactProject     bool   `json:"has_artifact_project,omitempty"`
	HasSlides              bool   `json:"has_slides"`
	SlidesSchema           int    `json:"slides_schema"`
	// HasWorkbook marks a Page holding a GridCraft workbook, viewed read-only.
	HasWorkbook bool `json:"has_workbook,omitempty"`
	HasMooring  bool `json:"has_mooring,omitempty"`
	// HasCollaboration selects the protocol-backed document host, not the pilot.
	HasCollaboration    bool   `json:"has_collaboration,omitempty"`
	CollaborationFormat string `json:"collaboration_format,omitempty"`
	// HasProject and HasApplication answer DIFFERENT questions, and the editor
	// needs both. HasApplication is "an application is published and running";
	// HasProject is "this Page has application source at all", published or
	// not. A first publication is precisely the case where the second is true
	// and the first is false, and it is the case the review screen exists for
	// — keying the editor off HasApplication alone hides the review from every
	// Page whose application has never shipped.
	//
	// Neither carries omitempty: a client must not have to treat an absent
	// field as a third state.
	HasProject         bool   `json:"has_project"`
	HasApplication     bool   `json:"has_application"`
	PublicationVersion int64  `json:"publication_version"`
	ID                 string `json:"id"`
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	Description        string `json:"description,omitempty"`
	Owner              string `json:"owner"`
	Panels             []any  `json:"panels"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
	// Folder is the folder this page is filed in, or null — never omitted, so
	// a client cannot mistake "unfiled" for "this build does not say". A move
	// carries PagesVersion as its fence (pages_folders.go).
	Folder       *pageFolderRef `json:"folder"`
	PagesVersion int64          `json:"pages_version"`
	// Icon and Color are the page's avatar (#2563): a crew icon name and a
	// crew palette key, or "" for none. Never omitted, so a client cannot
	// mistake "no icon" for "this build does not say".
	Icon  string `json:"icon"`
	Color string `json:"color"`

	// Authored says the panels below carry their authored half — `public`,
	// `actions`, `wake`, `on_failure`, `refresh` — because this caller may
	// edit the page's spec (attachAuthoredHalf).
	//
	// It exists because absence is ambiguous and something downstream has to
	// break the tie. A panel that declares no actions and a panel whose
	// actions were withheld from a reader are the same bytes, and
	// `crewship apply --dry-run` cannot tell them apart: comparing the five
	// without this flag makes every reader's plan propose deleting buttons
	// they were never shown, and not comparing them makes a manifest whose
	// only change IS a button plan as "unchanged". Both are wrong, and no
	// amount of care in the client fixes it — the missing fact is on the
	// server, so the server states it.
	//
	// The flag says what was SENT, never what is permitted: a caller who may
	// edit a page with no actions on it still gets true here, and an empty
	// actions list then means exactly what it says.
	Authored bool `json:"authored,omitempty"`
	// RulesOnHold lists the rules that wait for somebody to allow them, for a
	// caller who may edit the page and only on panels they may see.
	RulesOnHold []pageRuleOnHoldWire `json:"rules_on_hold,omitempty"`
	// RulesOnHoldUnavailable: the list could not be read, so its absence does not
	// mean that no rule waits.
	RulesOnHoldUnavailable bool `json:"rules_on_hold_unavailable,omitempty"`
	// CanEdit is whether this caller may change the page: PATCH, rollback and
	// its project. An administrator who only reads the page gets false.
	CanEdit bool `json:"can_edit"`
}

// pageListWire is one row of the index. It carries counts rather than panels:
// a workspace's whole page set is a nav surface, and shipping every payload on
// it is not what a list costs.
//
// §11b decision 15 pins the freshness rollup, and it is the whole reason the
// index is useful: without panel_states the overview band (PAGES / STALE NOW /
// UPDATED TODAY / NOT REPORTING) and the STATUS facet have nothing to count
// and render as em dashes.
//
// LastProducedAt is deliberately NOT UpdatedAt. §10 defines updated_at as the
// SPEC's modification time, so a page whose spec was edited an hour ago but
// whose data last arrived a week ago would read as "updated today" if the two
// were conflated. They answer different questions.
type pageListWire struct {
	CreatedByTest          bool   `json:"created_by_test"`
	CreatedByAgent         bool   `json:"created_by_agent,omitempty"`
	Archived               bool   `json:"archived"`
	ArchivedAt             string `json:"archived_at,omitempty"`
	NativeCraftApplication string `json:"native_craft_application,omitempty"`
	// Explicit audience classification; unfiled human ownership is not privacy.
	PrivateAudience bool `json:"private_audience"`
	HasDocument     bool `json:"has_document"`
	HasSlides       bool `json:"has_slides"`
	SlidesSchema    int  `json:"slides_schema"`
	// ArtifactKind names a versioned artifact (project, word, sheet) for the
	// Artifacts library; ArtifactSharedVersion is the version shared with
	// readers. The latest version is left out on purpose: a reader sees only
	// the shared pin, and the snapshot read decides who sees more.
	ArtifactKind string `json:"artifact_kind,omitempty"`
	// ArtifactProfile qualifies a project from the same selected manifest:
	// "interactive" (an App that runs its own scripts) or "design_system".
	ArtifactProfile string `json:"artifact_profile,omitempty"`
	// ArtifactHasData: that same version declares data collections, also when
	// it is interactive and ArtifactKind therefore stays "project".
	ArtifactHasData       bool   `json:"artifact_has_data,omitempty"`
	ArtifactSharedVersion int    `json:"artifact_shared_version,omitempty"`
	HasWorkbook           bool   `json:"has_workbook,omitempty"`
	HasMooring            bool   `json:"has_mooring,omitempty"`
	HasCollaboration      bool   `json:"has_collaboration,omitempty"`
	CollaborationFormat   string `json:"collaboration_format,omitempty"`
	// See pageWire.HasProject: source that exists versus source that is live.
	HasProject         bool   `json:"has_project"`
	HasApplication     bool   `json:"has_application"`
	PublicationVersion int64  `json:"publication_version"`
	ID                 string `json:"id"`
	Slug               string `json:"slug"`
	Name               string `json:"name"`
	Description        string `json:"description,omitempty"`
	Owner              string `json:"owner"`
	OwnerCrewSlug      string `json:"owner_crew_slug,omitempty"`
	// PanelCount counts EVERY panel on the page, including sealed ones: the
	// grid renders a placeholder for those, so a count that skipped them would
	// disagree with what the page draws.
	PanelCount int `json:"panel_count"`
	// PanelStates always carries all four states, zeros included — a client
	// reading a missing key cannot tell "none in this state" from "this build
	// does not send that state".
	PanelStates    map[string]int `json:"panel_states"`
	State          string         `json:"state,omitempty"`
	LastProducedAt string         `json:"last_produced_at,omitempty"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
	// Reach names the paths by which the CALLER reaches this page — `owner`,
	// `role`, `crew:<slug>`, `panel_crew:<slug>`, `folder:<slug>`, `grant`, in that order
	// (pageReach, pages_authz.go). It is never empty and never omitted: a row
	// is in the index because the caller reaches it somehow, and a client
	// reading a missing key could not tell "reached, reason unsent" from "this
	// build does not say". It describes the caller and nobody else — a row
	// that named the other subjects on a page would be the ACL, and the ACL
	// has its own endpoint with its own gate (ListGrants).
	Reach []string `json:"reach"`
	// Folder and PagesVersion are the same two fields pageWire carries, for
	// the same reasons: the rail groups rows by folder, and a move from the
	// rail needs the fence without a second read.
	Folder              *pageFolderRef `json:"folder"`
	PagesVersion        int64          `json:"pages_version"`
	CanMove             bool           `json:"can_move"`
	CanRemoveFromFolder bool           `json:"can_remove_from_folder"`
	// Icon and Color: see pageWire. The rail draws the avatar on every row.
	Icon  string `json:"icon"`
	Color string `json:"color"`
}

// zeroPanelStates is the rollup's fixed shape (§11b decision 15).
func zeroPanelStates() map[string]int {
	return map[string]int{
		string(pages.StateFresh):         0,
		string(pages.StateStale):         0,
		string(pages.StateFailed):        0,
		string(pages.StateNeverProduced): 0,
	}
}

// pageWriteRequest is the parsed spec a client sends to create or update.
//
// It is deliberately the FLAT shape rather than the manifest envelope: the CLI
// parses the YAML document (internal/pages.ParseDocument) and sends what it
// parsed, so apiVersion/kind have already done their job by the time this
// arrives. The server rebuilds a pages.Document from it and validates again —
// the client's validation is a courtesy, this one is the gate (§10b.1).
type pageWriteRequest struct {
	CreatedByTest *bool            `json:"created_by_test,omitempty"`
	AllowEmpty    bool             `json:"allow_empty"`
	Slug          *string          `json:"slug"`
	Name          *string          `json:"name"`
	Description   *string          `json:"description"`
	Panels        []pagePanelWire  `json:"panels"`
	Owner         *string          `json:"owner"`
	Spec          *json.RawMessage `json:"spec"`
	// Icon and Color are the page's avatar (#2563): a crew icon name and a
	// crew palette key, the folder's vocabulary exactly (pages_folder_icons.go).
	// Pointers for the same reason every other field is one — on a PATCH an
	// omitted field leaves the stored value alone, and "" clears it. They are
	// columns, never part of spec_json: a rollback restores the contract, not
	// the picture next to it.
	Icon  *string `json:"icon"`
	Color *string `json:"color"`
	// ApproveRules names rules on hold this PATCH allows (pages_rule_approval.go).
	// Every other rule on hold stays on hold.
	ApproveRules []pageRuleApproval `json:"approve_rules"`
}

// ── Internal records ───────────────────────────────────────────────────────

type pageRecord struct {
	CreatedByTest bool
	// CreatedByAgent: an agent's run in a chat created it. An origin without a
	// message is a chat its owner connected later, or an erased person's; the
	// agent and the chat may be gone. False means "not recorded".
	CreatedByAgent bool
	// InChatOnly: a chat file's document not shared as an artifact; the
	// library leaves it out (chat_attachment_documents).
	InChatOnly             bool
	ArchivedAt             string
	NativeCraftApplication string
	PrivateAudience        bool
	HasDocument            bool
	HasSlides              bool
	SlidesSchema           int
	// ArtifactContentType and ArtifactSharedVersion come from the version head
	// (artifact_version_heads); empty and 0 for a Page without one.
	ArtifactDashboardDeclaration []byte
	ArtifactSlidesDeclaration    []byte
	ArtifactSelectedManifest     []byte
	ArtifactSlidesEnabled        bool
	// ArtifactProfile is artifactProfileSQL over the same selected version.
	ArtifactProfile       string
	ArtifactContentType   string
	ArtifactSharedVersion int
	HasMooring            bool
	HasCollaboration      bool
	CollaborationFormat   string
	HasWorkbook           bool
	HasProject            bool
	HasApplication        bool
	PublicationVersion    int64
	ID                    string
	Slug                  string
	Name                  string
	Description           string
	OwnerUserID           string
	OwnerCrewID           string
	FolderID              string
	PagesVersion          int64
	Icon                  string
	Color                 string
	CreatedAt             string
	UpdatedAt             string
}

type panelRecord struct {
	RowID         string
	PanelID       string
	Schema        string
	Title         string
	OwnerCrewID   string
	OwnerCrew     string
	OwnerCrewName string
	ProducerKind  string
	ProducerRef   string
	SLASeconds    int
	Span          int
	// Icon is the author's chosen glyph. It has no column: it is presentation,
	// it is validated on the way into spec_json, and page_panels carries the
	// contract (schema, owner, producer, SLA) rather than the styling. It is
	// attached from the parsed spec the read path already loads, next to the
	// wake gates — see panelsFor.
	Icon string
	// Tab is the bar this panel renders under (internal/pages/tabs.go). Like
	// the icon it has no column and is attached from the parsed spec: it is
	// layout, and page_panels carries the contract.
	Tab string
	// ProducerDelegated is false for an agent producer whose designation the
	// page's owner did not make, or that has been retired (#5260): that agent
	// may not push by being the declared producer.
	ProducerDelegated bool
	// ProducerUnauthorized marks the panel whose Fault is that its live agent
	// producer awaits the owner's authorization (AuthorizePanelProducer).
	ProducerUnauthorized bool
	// Fault is §10b.4's stated reason: the producer was deleted, the owning
	// crew removed. It outranks the clock — no amount of recent data makes a
	// panel whose producer is gone current.
	Fault string

	// Gates are the panel's compiled `wake:` thresholds and its on_failure
	// crew (§5, §4 rule 4), attached from the spec loadPanels already parses.
	// A panel that declares neither leaves this zero, and the push path spends
	// one length check on it. See pages_wake.go.
	Gates panelGates

	// Snapshot, filled from the newest page_panel_data row when there is one.
	HasData    bool
	Seq        int64
	Payload    string
	ProducedAt time.Time
	RunID      string
	PushState  string
}

func (p *panelRecord) producerRef() string { return p.ProducerKind + "/" + p.ProducerRef }
func (p *panelRecord) ownerRef() string    { return "crew/" + p.OwnerCrew }

// ── 1. List — GET /api/v1/pages ────────────────────────────────────────────

// List returns every page in the workspace the caller may REACH, newest edit
// first — theirs, their crews', and the ones a live grant names (canSeePage,
// pages_authz.go). Panels the caller may not see are counted out of the rollup
// as well as out of the document: a state count that includes a panel the
// viewer will never be shown is a leak of that panel's existence and its
// health.
func (h *PageHandler) List(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	// Ordinary catalogs keep a read snapshot. If admitted candidates require a
	// custody audit, reload once under the existing metadata writer fence.
	r, read, err := h.startMetadataRead(r, false)
	if err != nil {
		replyInternalError(w, h.logger, "begin page catalog read", err)
		return
	}
	defer func() { read.tx.Rollback() }()
	var viewer *pageViewer
	var index *pageIndex
	var candidates []pageIndexRow
	for {
		viewer, err = h.loadViewer(r.Context(), wsID, user.ID)
		if err != nil {
			replyInternalError(w, h.logger, "load page viewer", err)
			return
		}
		index, err = h.loadPageIndex(r.Context(), wsID, viewer, pagesInWorkspace(wsID))
		if err != nil {
			replyInternalError(w, h.logger, "list pages", err)
			return
		}
		candidates, err = pageCatalogCandidates(r, index, user.ID)
		if err != nil {
			replyError(w, http.StatusBadRequest, err.Error())
			return
		}
		needsAudit := false
		for i := range candidates {
			if catalogRowNeedsAudit(&candidates[i], viewer) {
				needsAudit = true
				break
			}
		}
		if read.writer || !needsAudit {
			break
		}
		read.tx.Rollback()
		nextRequest, nextRead, beginErr := h.startMetadataRead(r, true)
		if beginErr != nil {
			replyInternalError(w, h.logger, "begin page catalog audit", beginErr)
			return
		}
		r, read = nextRequest, nextRead
	}
	rows, total, err := pageCatalogRows(r, index, user.ID)
	if err != nil {
		replyError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Audit every candidate the filters consumed, not only the released
	// window: an empty page still discloses whether a custodian's private
	// artifact matched. auditCatalogRows appends to the writer fence taken
	// above, so the audit set is the one the filters read, all-or-nothing.
	if !h.auditCatalogRows(w, r, candidates, viewer) {
		return
	}
	out := make([]pageListWire, 0, len(rows))
	for i := range rows {
		out = append(out, h.pageListRow(&rows[i], index.folders, viewer))
	}
	if !h.finishMetadataRead(w, r, read) {
		return
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	writeJSON(w, http.StatusOK, out)
}

// auditCatalogRows records, in one writer batch committed before any row is
// released, the audit of every catalog row that needs one (another
// custodian's private artifact, or an ordinary artifact this caller reaches
// only through its workspace OWNER/ADMIN role). False means the response was
// already written and nothing may be released.
func (h *PageHandler) auditCatalogRows(w http.ResponseWriter, r *http.Request, rows []pageIndexRow, viewer *pageViewer) bool {
	audited := r
	// A caller already holding the writer fence (the filtered catalog) owns
	// the batch and commits it; a second writer here would wait on itself.
	batch, _ := r.Context().Value(privateMetadataReadKey{}).(*privateMetadataRead)
	owned := batch == nil || !batch.writer
	if owned {
		batch = nil
	}
	for i := range rows {
		if !catalogRowNeedsAudit(&rows[i], viewer) {
			continue
		}
		if batch == nil {
			var err error
			audited, batch, err = h.startMetadataRead(r, true)
			if err != nil {
				replyInternalError(w, h.logger, "begin catalog read audit", err)
				return false
			}
			defer batch.tx.Rollback()
		}
		if rows[i].rec.PrivateAudience {
			if !h.auditPrivateOwnerAccess(w, audited, &rows[i].rec) {
				return false
			}
			continue
		}
		// catalogRowNeedsAudit already decided from the loaded row that only
		// the role reaches it or shows its sealed panels' state.
		if !h.auditWorkspaceAdminReadBeyond(w, audited, &rows[i].rec, func(context.Context, string, string) (bool, error) { return true, nil }) {
			return false
		}
	}
	return !owned || batch == nil || h.finishMetadataRead(w, audited, batch)
}

// catalogRowNeedsAudit selects the rows that need an administrator audit:
// another custodian's private artifact; an ordinary artifact the caller
// reaches only through the workspace role arm (pageReach); or, for an
// OWNER/ADMIN, one whose state rollup counts a panel the same person as a
// plain member would have sealed (pageListRow counts only visible panels).
func catalogRowNeedsAudit(row *pageIndexRow, viewer *pageViewer) bool {
	if row.rec.PrivateAudience {
		return row.rec.OwnerUserID != viewer.UserID
	}
	if len(row.reach) == 1 && row.reach[0] == pageReachRole {
		return true
	}
	if !workspaceArtifactReader(viewer.Role) || row.rec.OwnerUserID == viewer.UserID {
		return false
	}
	member := pageViewer{UserID: viewer.UserID, Role: "MEMBER", Crews: viewer.Crews}
	for _, panel := range row.panels {
		if !pages.CanSeePanel(member.Role, member.Crews[panel.OwnerCrewID]) {
			return true
		}
	}
	return false
}

// pageIndex is what the index and the folder readers share: every page in
// scope that the CALLER reaches, with the panels, owner slug and reach the
// listing row is rendered from, plus the workspace's folders keyed by id.
//
// It is one function so the statement count is one number. Every load in it
// is a bulk load — the pages, the viewer's grants, the panels, the crew slugs,
// the folders — never one per page, and TestPagesList_QueryCountDoesNotGrowWithPages
// holds it there whatever the page count and however many folders there are.
// A page the caller cannot reach is not in `rows` at all: the same "sealed
// rather than visible-but-denied" posture §11b decision 14 takes for panels,
// and the verdict Get reaches through canSeePage. An empty reach IS that
// verdict.
type pageIndex struct {
	rows    []pageIndexRow
	folders map[string]*pageFolderRecord
	// acl is every folder's permission entries, keyed by folder id, loaded
	// once (loadFolderACLIn) — the folder arm of reach and the `shared`
	// label are decided from it in memory.
	acl map[string][]pageFolderACLRecord
}

type pageIndexRow struct {
	rec                 pageRecord
	panels              []*panelRecord
	ownerCrewSlug       string
	reach               []string
	canMove             bool
	canRemoveFromFolder bool
}

func (h *PageHandler) loadPageIndex(ctx context.Context, wsID string, viewer *pageViewer, scope pageScope) (*pageIndex, error) {
	slidesEnabled := h.artifactSlidesReadable(ctx)
	args := append([]any{slidesEnabled, slidesEnabled, viewer.UserID, h.artifactDataEnabled(ctx), slidesEnabled, wsID}, scope.args...)
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT p.id, p.slug, p.name, COALESCE(p.description, ''),
		       COALESCE(p.owner_user_id, ''), COALESCE(p.owner_crew_id, ''),
		       COALESCE(p.folder_id, ''), p.pages_version,
		       COALESCE(p.icon, ''), COALESCE(p.color, ''),
		       p.created_at, p.updated_at,
		       EXISTS(SELECT 1 FROM page_project_drafts WHERE page_id=p.id),
		       COALESCE(l.published,0), COALESCE(l.version,0),
 EXISTS(SELECT 1 FROM documents WHERE page_id=p.id), p.private_audience,
 EXISTS(SELECT 1 FROM gridcraft_heads WHERE page_id=p.id), EXISTS(SELECT 1 FROM mooring_documents WHERE page_id=p.id), EXISTS(SELECT 1 FROM mooring_collab_documents WHERE page_id=p.id), COALESCE((SELECT format_profile FROM mooring_collab_documents WHERE page_id=p.id),''),
 EXISTS(SELECT 1 FROM slides_heads WHERE page_id=p.id AND workspace_id=p.workspace_id), COALESCE((SELECT schema_version FROM slides_heads WHERE page_id=p.id AND workspace_id=p.workspace_id),0),
 COALESCE(h.content_type,''), COALESCE(h.shared_version,0), COALESCE(ab.content,''),COALESCE(sb.content,''), CASE WHEN ?=1 AND length(CAST(av.manifest_json AS BLOB))<=131072 THEN CAST(av.manifest_json AS BLOB) ELSE '' END, `+artifactProfileSQL("av", "h.content_type")+`,
 COALESCE((SELECT application_id FROM craft_native_documents WHERE page_id=p.id AND workspace_id=p.workspace_id),''), p.created_by_test, COALESCE(p.archived_at,''),
 p.chat_document_hidden, EXISTS(SELECT 1 FROM artifact_project_origins WHERE page_id=p.id AND message_id<>'')
		FROM pages p LEFT JOIN page_project_live l ON l.page_id=p.id
		LEFT JOIN artifact_version_heads h ON h.workspace_id=p.workspace_id AND h.page_id=p.id
 LEFT JOIN artifact_versions av ON av.workspace_id=h.workspace_id AND av.page_id=h.page_id AND av.version=CASE WHEN p.owner_user_id=? THEN h.latest_version ELSE h.shared_version END
 LEFT JOIN artifact_version_blobs ab ON ab.workspace_id=av.workspace_id AND ab.page_id=av.page_id AND ab.hash=json_extract(av.manifest_json,'$.files."dashboard.json".hash') AND length(ab.content)<=16384 AND ?=1
 LEFT JOIN artifact_version_blobs sb ON sb.workspace_id=av.workspace_id AND sb.page_id=av.page_id AND sb.hash=json_extract(av.manifest_json,'$.files."deck.json".hash') AND length(sb.content)<=16384 AND ?=1
		WHERE p.workspace_id = ? AND `+scope.where+`
		ORDER BY p.updated_at DESC, p.slug ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var records []pageRecord
	for rows.Next() {
		var p pageRecord
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.Description,
			&p.OwnerUserID, &p.OwnerCrewID, &p.FolderID, &p.PagesVersion,
			&p.Icon, &p.Color,
			&p.CreatedAt, &p.UpdatedAt, &p.HasProject, &p.HasApplication, &p.PublicationVersion, &p.HasDocument, &p.PrivateAudience, &p.HasWorkbook, &p.HasMooring, &p.HasCollaboration, &p.CollaborationFormat, &p.HasSlides, &p.SlidesSchema, &p.ArtifactContentType, &p.ArtifactSharedVersion, &p.ArtifactDashboardDeclaration, &p.ArtifactSlidesDeclaration, &p.ArtifactSelectedManifest, &p.ArtifactProfile, &p.NativeCraftApplication, &p.CreatedByTest, &p.ArchivedAt, &p.InChatOnly, &p.CreatedByAgent); err != nil {
			return nil, err
		}
		p.ArtifactSlidesEnabled = slidesEnabled
		records = append(records, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var privateViewer *pageViewer
	for _, rec := range records {
		if rec.PrivateAudience {
			if viewer != nil {
				privateViewer, err = h.livePrivatePageReader(ctx, wsID, viewer.UserID)
				if err != nil {
					return nil, err
				}
			}
			break
		}
	}

	// Every grant in scope, in ONE query, with its use-time verdict already
	// decided by the single reader (pages_grants_authz.go). Asking per row
	// would make the ACL check cost one statement per page, and a listing
	// whose permission check is the slow part is a permission check somebody
	// deletes later.
	grantsByPage, err := h.loadPageGrantRecordsIn(ctx, wsID, scope.page)
	if err != nil {
		return nil, err
	}
	mine := pageViewerGrantMatch(viewer)

	// The same holds for panels, for the owning crews' slugs and for the
	// folders: one statement each for the scope, never one per page.
	panelsByPage, err := h.loadPanelsIn(ctx, wsID, scope)
	if err != nil {
		return nil, err
	}
	crewSlugs, err := h.loadCrewSlugs(ctx, wsID)
	if err != nil {
		return nil, err
	}
	folders, err := h.loadFoldersIn(ctx, wsID)
	if err != nil {
		return nil, err
	}
	acl, err := h.loadFolderACLIn(ctx, wsID)
	if err != nil {
		return nil, err
	}

	// Documents shared with a crew the caller is in, one statement for the
	// scope; each candidate is then held to the same rule the page read uses.
	crewShared, err := crewSharedPagesFor(ctx, h.pageAuthReader(ctx), wsID, viewer)
	if err != nil {
		return nil, err
	}

	out := &pageIndex{folders: folders, acl: acl, rows: make([]pageIndexRow, 0, len(records))}
	for i := range records {
		rec := records[i]
		rowViewer := viewer
		if rec.PrivateAudience {
			rowViewer = privateViewer
			if !privatePageViewer(&rec, rowViewer) {
				continue
			}
		}
		panels := panelsByPage[rec.ID]
		// Rendered the way ownerRef renders it: the slug when the crew row is
		// there, the id when it is not.
		ownerCrewSlug := ""
		if rec.OwnerCrewID != "" {
			ownerCrewSlug = crewSlugs[rec.OwnerCrewID]
			if ownerCrewSlug == "" {
				ownerCrewSlug = rec.OwnerCrewID
			}
		}
		reach := h.pageReach(&rec, ownerCrewSlug, panels, rowViewer,
			folderReachSlug(&rec, folders, acl, rowViewer),
			anyGrantReachesPage(liveGrantsIn(grantsByPage[rec.ID], mine)))
		if len(reach) == 0 && crewShared[rec.ID] && !rec.PrivateAudience {
			read, _, err := crewSharedContentAccess(ctx, h.pageAuthReader(ctx), wsID, rec.ID, viewer.UserID, viewer.Role)
			if err != nil {
				return nil, err
			}
			if read {
				reach = []string{pageReachCrewShared}
			}
		}
		if len(reach) == 0 {
			if !scope.keepUnreached {
				continue
			}
			reach = []string{}
		}
		// Mirror the folder mutation's two independent authorities, using
		// the viewer and ACL already loaded in bulk. No per-page query.
		owner := rec.OwnerUserID != "" && rec.OwnerUserID == rowViewer.UserID
		if rec.OwnerUserID == "" && rec.OwnerCrewID != "" {
			owner = rowViewer.Crews[rec.OwnerCrewID]
		}
		canMove := owner || canRole(rowViewer.Role, "manage")
		canRemove := rec.FolderID != "" && (canMove || folderACLReach(acl[rec.FolderID], rowViewer).write)
		if rec.PrivateAudience && rowViewer.Role == "" {
			canMove, canRemove = false, false
		}
		out.rows = append(out.rows, pageIndexRow{rec: rec, panels: panels, ownerCrewSlug: ownerCrewSlug, reach: reach, canMove: canMove, canRemoveFromFolder: canRemove})
	}
	return out, nil
}

// pageListRow renders one index row for this viewer. It costs no statement:
// everything it reads was loaded in bulk by loadPageIndex.
// artifactListKind maps a version head's content type to the library's kind;
// an unknown type is not listed as an artifact at all.
func artifactListKind(contentType string) string {
	switch contentType {
	case "artifact_project":
		return "project"
	case "wordcraft":
		return "word"
	case "gridcraft":
		return "sheet"
	case "design":
		return "design"
	}
	if craftapps.IsFileApp(contentType) {
		return "file"
	}
	return ""
}

func (h *PageHandler) pageListRow(row *pageIndexRow, folders map[string]*pageFolderRecord, viewer *pageViewer) pageListWire {
	rec := &row.rec
	out := pageListWire{
		CreatedByTest: rec.CreatedByTest, CreatedByAgent: rec.CreatedByAgent, Archived: rec.ArchivedAt != "", ArchivedAt: rec.ArchivedAt,
		PrivateAudience: rec.PrivateAudience,
		HasSlides:       rec.HasSlides, SlidesSchema: rec.SlidesSchema,
		ArtifactKind:    artifactSelectedMetadataKind(rec.ArtifactContentType, rec.ArtifactDashboardDeclaration, true, rec.ArtifactSelectedManifest, rec.ArtifactSlidesDeclaration, rec.ArtifactSlidesEnabled, rec.ArtifactProfile),
		ArtifactProfile: rec.ArtifactProfile, ArtifactHasData: artifactDeclaresData(rec.ArtifactContentType, rec.ArtifactDashboardDeclaration), ArtifactSharedVersion: rec.ArtifactSharedVersion,
		NativeCraftApplication: rec.NativeCraftApplication, HasDocument: rec.HasDocument, HasWorkbook: rec.HasWorkbook, HasMooring: rec.HasMooring, HasCollaboration: rec.HasCollaboration, CollaborationFormat: rec.CollaborationFormat, HasProject: rec.HasProject, HasApplication: rec.HasApplication, PublicationVersion: rec.PublicationVersion,
		ID:                  rec.ID,
		Slug:                rec.Slug,
		Name:                rec.Name,
		Description:         rec.Description,
		Owner:               "user/" + rec.OwnerUserID,
		PanelCount:          len(row.panels),
		PanelStates:         zeroPanelStates(),
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           rec.UpdatedAt,
		Reach:               row.reach,
		Folder:              folders[rec.FolderID].ref(),
		PagesVersion:        rec.PagesVersion,
		CanMove:             row.canMove,
		CanRemoveFromFolder: row.canRemoveFromFolder,
		Icon:                rec.Icon,
		Color:               rec.Color,
	}
	if rec.OwnerCrewID != "" {
		out.Owner = "crew/" + row.ownerCrewSlug
		out.OwnerCrewSlug = row.ownerCrewSlug
	}
	// The rollup counts only the panels this viewer may see. A sealed
	// panel contributes to panel_count (the grid draws it) and to nothing
	// else: reporting its state would disclose the health of data the
	// viewer is not entitled to read.
	var newest time.Time
	for _, panel := range row.panels {
		if !h.canSeePanel(viewer, panel) {
			continue
		}
		v := h.verdict(panel)
		out.PanelStates[string(v.State)]++
		if panel.HasData && panel.ProducedAt.After(newest) {
			newest = panel.ProducedAt
		}
	}
	out.State = string(worstPanelState(out.PanelStates))
	if !newest.IsZero() {
		out.LastProducedAt = newest.UTC().Format(time.RFC3339)
	}
	return out
}

// worstPanelState mirrors hooks/use-pages.ts worstPanelState: the page reports
// its worst panel, and `never_produced` outranks `fresh` because a page with an
// empty panel is not finished being set up.
func worstPanelState(counts map[string]int) pages.State {
	order := []pages.State{pages.StateFailed, pages.StateStale, pages.StateNeverProduced, pages.StateFresh}
	for _, s := range order {
		if counts[string(s)] > 0 {
			return s
		}
	}
	return ""
}

// ── 2. Get — GET /api/v1/pages/{slug} ──────────────────────────────────────

// Get returns one page with its panels, their last payload, the server's
// freshness verdict and the server-attached provenance.
//
// Panels the viewer may not see are OMITTED (§7.1 rule 2) — filtered here,
// before serialisation, never hidden client-side, because a hidden-but-
// delivered panel is a data leak (§7.1 rule 5).
func (h *PageHandler) Get(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	outside := r // without the read's transaction
	r, read, ready := h.beginPageMetadataRead(w, r)
	if !ready {
		return
	}
	defer read.tx.Rollback()

	wsID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")

	rec, err := h.loadPageForRead(r.Context(), wsID, slug)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, fmt.Sprintf("page %q not found", slug))
			return
		}
		replyInternalError(w, h.logger, "load page", err)
		return
	}
	panels, err := h.loadPanels(r.Context(), wsID, rec.ID)
	if err != nil {
		replyInternalError(w, h.logger, "load page panels", err)
		return
	}
	viewer, err := h.loadViewer(r.Context(), wsID, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "load page viewer", err)
		return
	}

	// Reach before content. A page nobody has given this caller — not by
	// ownership, not by a crew that owns a panel on it, not by a grant —
	// answers with the SAME 404 as a slug that was never authored, so the
	// endpoint cannot be walked to learn which pages exist (pageReachRule,
	// pages_grants_authz.go).
	reachable, err := h.canSeePage(r.Context(), wsID, rec, panels, viewer)
	if err != nil {
		replyInternalError(w, h.logger, "resolve page reach", err)
		return
	}
	// A crew member reaches a document shared with their crew to read it;
	// managing the page (spec, name, deletion) stays with its owner. The
	// edit routes keep using canSeePage alone, and authored is withheld here
	// as well, should a later rule let such a caller edit specs.
	crewReadOnly := false
	if !reachable {
		crewRead, _, err := crewSharedContentAccess(r.Context(), h.pageAuthReader(r.Context()), wsID, rec.ID, user.ID, RoleFromContext(r.Context()))
		if err != nil {
			replyInternalError(w, h.logger, "resolve crew document reach", err)
			return
		}
		reachable, crewReadOnly = crewRead, crewRead
	}
	if !reachable {
		replyError(w, http.StatusNotFound, fmt.Sprintf("page %q not found", slug))
		return
	}

	if !h.auditPageDocumentRead(w, r, rec, panels) {
		return
	}

	// A caller who may edit the spec gets the authored half back, so the
	// document the editor renders is the whole page rather than a copy that
	// loses its gates on save.
	authored := !crewReadOnly && h.mayReadWholeArtifact(r.Context(), wsID, user.ID, RoleFromContext(r.Context()), rec)
	out := h.pageDocumentFor(producerAuthorizationContext(r), rec, panels, viewer, authored)
	if !h.finishMetadataRead(w, r, read) {
		return
	}
	// After the transaction: the list reads on a connection of its own, and must
	// not wait for one while this request holds another.
	if out.CanEdit {
		out = h.withRulesOnHold(outside, wsID, rec, out)
	}
	writeJSON(w, http.StatusOK, out)
}

// ── 3. Create — POST /api/v1/pages ─────────────────────────────────────────

// Create validates and stores a page spec.
//
// The authoring gate is §10b.1's cheap half: validate the spec against the
// schema, then check that every declared owner and producer RESOLVES. It stops
// an agent saving a page that names a routine which does not exist — the page
// would render a grid of dead panels and nobody would know why.
func (h *PageHandler) Create(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())

	// page.create is the v109 capability layer: a MEMBER an admin has trusted
	// with page authoring passes without being promoted to MANAGER.
	if !requireRoleOrCapabilityOrForbid(w, r, h.logger, h.db, wsID, user.ID,
		RoleFromContext(r.Context()), CapabilityPageCreate, "page.create", "page:new", "create") {
		return
	}

	req, ok := h.decodeWrite(w, r)
	if !ok {
		return
	}
	if req.ApproveRules != nil {
		replyError(w, http.StatusBadRequest, "approve_rules is for an existing page; the rules of a page you create are yours")
		return
	}
	createdByTest := req.CreatedByTest != nil && *req.CreatedByTest
	if agent, _ := pageGrantCallerIsAgent(r); createdByTest && (agent || projectAgentFrom(r.Context()) != nil) {
		replyError(w, http.StatusForbidden, "test origin requires explicit human creation")
		return
	}
	if req.AllowEmpty {
		agent, _ := pageGrantCallerIsAgent(r)
		if agent {
			replyError(w, 403, "only a human may stage an empty page")
			return
		}
		if len(req.Panels) != 0 || (req.Owner != nil && *req.Owner != "" && *req.Owner != "user/"+user.ID) {
			replyError(w, 400, "allow_empty requires an empty human-owned page")
			return
		}
	}
	doc, ok := h.documentFrom(w, req, "")
	if !ok {
		return
	}
	icon, color, ok := pageAvatarFrom(w, req, "", "")
	if !ok {
		return
	}

	// §10b.3: pages per workspace is a soft, admin-raisable cap that exists to
	// stop an agent loop producing thousands.
	if h.refusePagesLimit(w, r, h.db, wsID) {
		return
	}

	resolved, ok := h.resolveReferences(w, r, wsID, doc)
	if !ok {
		return
	}
	// The sensor's half of the same gate: every `wake:` predicate has to be
	// readable against its panel's schema, and every crew it names has to
	// exist (§5). Before the transaction, so a bad gate is a 400 rather than a
	// rollback.
	gates, ok := h.resolveGates(w, r, wsID, doc)
	if !ok {
		return
	}

	// §7.1 rule 1: a page has exactly one owner, and it is either a user or a
	// crew — owner_user_id XOR owner_crew_id, which the schema enforces. The
	// creator is the default; `owner: crew/<slug>` hands the page to the crew,
	// which is the natural home for a crew's own status board and needs no
	// personal owner at all.
	ownerUserID, ownerCrewID := user.ID, ""
	if req.Owner != nil && strings.TrimSpace(*req.Owner) != "" {
		kind, ref, _ := strings.Cut(strings.TrimSpace(*req.Owner), "/")
		switch kind {
		case "crew":
			var crewID string
			err := h.db.QueryRowContext(r.Context(),
				`SELECT id FROM crews WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, wsID, ref).Scan(&crewID)
			if errors.Is(err, sql.ErrNoRows) {
				replyError(w, http.StatusBadRequest, fmt.Sprintf("owner crew/%s does not exist in this workspace", ref))
				return
			}
			if err != nil {
				replyInternalError(w, h.logger, "resolve page owner crew", err)
				return
			}
			ownerUserID, ownerCrewID = "", crewID
		case "user":
			if ref != user.ID {
				// Assigning a page to somebody else is a transfer, not a
				// creation, and §7.1 rule 1b gives transfer its own rules.
				replyError(w, http.StatusBadRequest,
					"a page is created owned by its creator or by a crew; transferring it to another user is a separate action")
				return
			}
		default:
			replyError(w, http.StatusBadRequest, `owner must be "crew/<slug>" or omitted`)
			return
		}
	}

	specJSON, err := json.Marshal(doc)
	if err != nil {
		replyInternalError(w, h.logger, "marshal page spec", err)
		return
	}

	pageID := generateCUID()
	rules, ok := h.admitPageRules(w, r, wsID, &pageRecord{ID: pageID, OwnerUserID: ownerUserID, OwnerCrewID: ownerCrewID},
		"", doc, pageRuleSave{UserID: user.ID})
	if !ok {
		return
	}
	// The handler's clock, not the wall clock: every timestamp Pages writes has to
	// come from one source, or a test that owns the clock still gets a spec mtime
	// it cannot predict.
	now := h.evaluator().Now().UTC().Format(time.RFC3339)

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin page create", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// Asked again in the transaction that writes: a page made or shared since would take the last place twice.
	if h.refusePagesLimit(w, r, tx, wsID) {
		return
	}

	if _, err := tx.ExecContext(r.Context(), `
		INSERT INTO pages (id, workspace_id, slug, name, description, owner_user_id, owner_crew_id, spec_json, icon, color, created_at, updated_at, created_by_test)
		VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)`,
		pageID, wsID, doc.Metadata.Slug, doc.Metadata.Name, doc.Metadata.Description,
		ownerUserID, ownerCrewID, string(specJSON), icon, color, now, now, createdByTest); err != nil {
		if isUniqueViolation(err) {
			replyError(w, http.StatusConflict, fmt.Sprintf("a page with slug %q already exists in this workspace", doc.Metadata.Slug))
			return
		}
		replyInternalError(w, h.logger, "insert page", err)
		return
	}
	for i := range doc.Spec.Panels {
		if err := insertPanel(r.Context(), tx, pageID, &doc.Spec.Panels[i], resolved[doc.Spec.Panels[i].ID], now, producerDesignator(r, user.ID)); err != nil {
			replyInternalError(w, h.logger, "insert page panel", err)
			return
		}
	}
	if h.refuseUndelegatedAgentProducers(w, r, tx, pageID, nil) {
		return
	}
	// §5: each wake gate compiles to an `automations` row, in the SAME
	// transaction as the page. A page whose spec says it wakes devops, saved
	// next to a rule set that failed to write, is a page that lies about what
	// it does.
	if err := reconcileWakeAutomations(r.Context(), tx, wsID, pageID, doc.Metadata.Slug, gates, user.ID, now); err != nil {
		replyInternalError(w, h.logger, "compile page wake gates", err)
		return
	}
	if err := recordPageRules(r.Context(), tx, pageID, rules, now); err != nil {
		replyInternalError(w, h.logger, "record page rule authors", err)
		return
	}
	// §10b.1: every save is a version, following the pipeline_versions
	// precedent — several agents may rewrite one page and the one who breaks it
	// is rarely the one who notices.
	if err := insertPageVersion(r.Context(), tx, pageID, 1, string(specJSON), user.ID, now); err != nil {
		replyInternalError(w, h.logger, "insert page version", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit page create", err)
		return
	}

	rec, err := h.loadPage(r.Context(), wsID, doc.Metadata.Slug)
	if err != nil {
		replyInternalError(w, h.logger, "reload created page", err)
		return
	}
	panels, err := h.loadPanels(r.Context(), wsID, rec.ID)
	if err != nil {
		replyInternalError(w, h.logger, "reload created panels", err)
		return
	}
	// A gate authored in this save must fire on the NEXT push, not up to a
	// minute later (§5).
	h.refreshAutomations(r.Context())
	// AFTER the reload, never before: `refresh: on:panels-changed` matches this
	// entry in memory, so an entry emitted while the registry still held the
	// old rule set would be the one arrangement change a page never sees — its
	// first (pages_refresh.go).
	if req.AllowEmpty {
		h.emitEmptyPageCreated(r.Context(), wsID, rec, user.ID)
	} else {
		h.emitPageSpecChanged(r.Context(), wsID, rec, doc, true, pageArrangementFingerprint(doc))
	}
	broadcastWorkspaceEvent(h.hub, wsID, "page.updated", pageWorkspaceInvalidation(rec, len(panels) != 0))
	writeJSON(w, http.StatusCreated, h.pageDocument(r.Context(), rec, panels, nil))
}

// ── 4. Update — PATCH /api/v1/pages/{slug} ─────────────────────────────────

// Update replaces the page's spec. Panels are reconciled by panel_id rather
// than rebuilt: a panel that survives an edit keeps its payload ring, because
// deleting the row would cascade the history away and the panel would come
// back reading "never produced" — a sentence that would not be true.
func (h *PageHandler) Update(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")

	rec, err := h.loadPage(r.Context(), wsID, slug)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, fmt.Sprintf("page %q not found", slug))
			return
		}
		replyInternalError(w, h.logger, "load page for update", err)
		return
	}
	// `write` is authority over ARRANGEMENT, never over content (§7.1b rule 2).
	if !h.mayEditSpec(r.Context(), wsID, user.ID, RoleFromContext(r.Context()), rec) {
		h.refusePageAction(w, r, rec, pageEditRefusal, "")
		return
	}
	if !workbookPageOwnerOnly(rec, user.ID) {
		h.refusePageAction(w, r, rec, workbookPageRefusal, "")
		return
	}

	req, ok := h.decodeWrite(w, r)
	if !ok {
		return
	}
	if req.CreatedByTest != nil {
		replyError(w, http.StatusBadRequest, "created_by_test is create-only")
		return
	}
	// The slug is the page's identity and its URL; renaming it through a PATCH
	// would silently break every producer script that pushes to it.
	if req.Slug != nil && *req.Slug != "" && *req.Slug != rec.Slug {
		replyError(w, http.StatusBadRequest,
			"a page's slug is its address; create a new page rather than renaming this one")
		return
	}
	base, originalSpec, ok := h.currentDocumentSnapshot(r.Context(), w, rec)
	if !ok {
		return
	}
	// Metadata-only edits remain available to partial readers. Replacing the
	// panel list requires visibility of both the old and submitted documents.
	if req.Panels != nil && !h.requireProjectDefinitions(w, r, base) {
		return
	}
	// The arrangement as it stands, taken BEFORE the patch is applied to it —
	// `base` is mutated in place below. Comparing this against the fingerprint
	// of what is saved is what makes `refresh: on:panels-changed` fire on an
	// edit to the panels and stay quiet on a rename (pages_refresh.go).
	beforeArrangement := pageArrangementFingerprint(base)
	var stored pages.Document
	if err := json.Unmarshal([]byte(originalSpec), &stored); err != nil {
		replyInternalError(w, h.logger, "decode stored page spec", err)
		return
	}
	before := &stored
	if req.Name != nil {
		base.Metadata.Name = *req.Name
	}
	if req.Description != nil {
		base.Metadata.Description = *req.Description
	}
	icon, color, ok := pageAvatarFrom(w, req, rec.Icon, rec.Color)
	if !ok {
		return
	}
	if req.Panels != nil {
		attached, e := h.artifactContentAttached(r.Context(), rec.ID)
		if e != nil {
			replyInternalError(w, h.logger, "check artifact content", e)
			return
		}
		if attached {
			replyError(w, 409, "artifact project pages cannot contain panels")
			return
		}
	}
	if req.Panels != nil && rec.HasDocument {
		replyError(w, 409, "document pages cannot contain panels")
		return
	}
	if len(req.Panels) != 0 && (rec.HasWorkbook || rec.HasMooring || rec.HasCollaboration) {
		replyError(w, 409, "workbook pages cannot contain panels")
		return
	}
	if req.Panels != nil {
		panels, ok := panelSpecsFrom(w, req.Panels)
		if !ok {
			return
		}
		base.Spec.Panels = panels
		if !h.requireProjectDefinitions(w, r, base) {
			return
		}
	}
	validate := base.Validate
	if rec.HasDocument || (len(base.Spec.Panels) == 0 && req.Panels == nil && rec.OwnerUserID != "") {
		validate = base.ValidateEmpty
	}
	if err := validate(); err != nil {
		writeSpecError(w, err)
		return
	}
	authorizer, err := h.reviewDefinitionAuthorizer(r.Context(), wsID)
	if err != nil {
		replyInternalError(w, h.logger, "authorize page update", err)
		return
	}
	replyUpdateResolution := func(what string, err error) {
		var ref *pageReferenceError
		if errors.As(err, &ref) && !authorizer.visible(ref.Owner) {
			replyError(w, http.StatusForbidden, "A panel you cannot read does not currently validate. Ask a workspace administrator to resolve it before updating this Page.")
			return
		}
		h.replyResolution(w, what, err)
	}
	// A metadata-only editor may not read an existing panel. Its validation
	// failures need the same neutral response as project check/publication.
	resolved, err := h.resolvePanelReferences(r.Context(), wsID, base)
	if err != nil {
		replyUpdateResolution("resolve page update references", err)
		return
	}
	gates, err := h.resolveGatePlan(r.Context(), wsID, base)
	if err != nil {
		replyUpdateResolution("resolve page update gates", err)
		return
	}

	specJSON, err := json.Marshal(base)
	if err != nil {
		replyInternalError(w, h.logger, "marshal page spec", err)
		return
	}
	// The handler's clock, not the wall clock: every timestamp Pages writes has to
	// come from one source, or a test that owns the clock still gets a spec mtime
	// it cannot predict.
	now := h.evaluator().Now().UTC().Format(time.RFC3339)

	// What each panel's shape is BEFORE this edit. Read here rather than inside
	// the transaction, and for the same reason the rollback path reads it here:
	// livePanelShapes goes through h.db, and a read on the pool while this
	// goroutine holds a write transaction is how SQLite deadlocks.
	live, err := h.livePanelShapes(r.Context(), rec.ID)
	if err != nil {
		replyInternalError(w, h.logger, "read live panel shapes", err)
		return
	}
	dimmed := panelsToDim(base, resolved, live)
	rules, ok := h.admitPageRules(w, r, wsID, rec, originalSpec, base, pageRuleSave{UserID: user.ID, Approve: req.ApproveRules})
	if !ok {
		return
	}

	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		replyInternalError(w, h.logger, "begin page update", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	// The body may have taken long to arrive: decide the right to edit again.
	var replaced []*pages.Document
	if req.Panels != nil {
		replaced = append(replaced, before, base)
	}
	if _, _, err := h.pageEditAuthority(r, tx, rec.ID, replaced...); err != nil {
		h.replyPageWriteRefused(w, r, tx, rec, err, pageEditRefusal)
		return
	}

	// An edit that left the DOCUMENT as it was — an icon or a colour picked
	// from the header tile, or an empty patch — is not a save of the spec
	// (#2563). It records no version (ten colour clicks would otherwise push
	// ten identical rows through the 50-version window and trim real
	// history), and it leaves updated_at alone, because §10 defines that as
	// the SPEC's modification time and the index orders on it. The optimistic
	// lock still holds: the row is written only against the spec that was
	// read.
	if string(specJSON) == originalSpec {
		result, err := tx.ExecContext(r.Context(),
			`UPDATE pages SET icon = NULLIF(?, ''), color = NULLIF(?, '') WHERE id = ? AND spec_json = ?`,
			icon, color, rec.ID, originalSpec)
		if err != nil {
			replyInternalError(w, h.logger, "update page avatar", err)
			return
		}
		if n, err := result.RowsAffected(); err != nil {
			replyInternalError(w, h.logger, "check page avatar update", err)
			return
		} else if n != 1 {
			replyError(w, http.StatusConflict, "Page definition changed before the update; reload before saving")
			return
		}
		if err := recordPageRules(r.Context(), tx, rec.ID, rules, now); err != nil {
			replyInternalError(w, h.logger, "record page rule authors", err)
			return
		}
		if err := tx.Commit(); err != nil {
			replyInternalError(w, h.logger, "commit page avatar update", err)
			return
		}
		rules.announceApprovals()
		updated, err := h.loadPage(r.Context(), wsID, rec.Slug)
		if err != nil {
			replyInternalError(w, h.logger, "reload updated page", err)
			return
		}
		panels, err := h.loadPanels(r.Context(), wsID, updated.ID)
		if err != nil {
			replyInternalError(w, h.logger, "reload updated panels", err)
			return
		}
		broadcastWorkspaceEvent(h.hub, wsID, "page.updated", pageWorkspaceInvalidation(updated, len(panels) != 0))
		writeJSON(w, http.StatusOK, h.withRulesOnHold(r, wsID, updated, h.pageDocument(producerAuthorizationContext(r), updated, panels, h.reviewViewer(r.Context(), wsID))))
		return
	}

	result, err := tx.ExecContext(r.Context(),
		`UPDATE pages SET name = ?, description = NULLIF(?, ''), icon = NULLIF(?, ''), color = NULLIF(?, ''), spec_json = ?, updated_at = ? WHERE id = ? AND spec_json = ?`,
		base.Metadata.Name, base.Metadata.Description, icon, color, string(specJSON), now, rec.ID, originalSpec)
	if err != nil {
		replyInternalError(w, h.logger, "update page", err)
		return
	}
	if n, err := result.RowsAffected(); err != nil {
		replyInternalError(w, h.logger, "check page update", err)
		return
	} else if n != 1 {
		replyError(w, http.StatusConflict, "Page definition changed before the update; reload before saving")
		return
	}
	retiredBefore, err := retiredAgentProducers(r.Context(), tx, rec.ID)
	if err != nil {
		replyInternalError(w, h.logger, "read agent producer designations", err)
		return
	}
	if err := reconcilePanels(r.Context(), tx, rec.ID, base, resolved, now, producerDesignator(r, user.ID)); err != nil {
		replyInternalError(w, h.logger, "reconcile page panels", err)
		return
	}
	if h.refuseUndelegatedAgentProducers(w, r, tx, rec.ID, retiredBefore) {
		return
	}
	// A panel whose schema, producer or OWNING CREW changed keeps its row and
	// loses its payloads — the same rule, through the same two functions, that
	// a rollback has always applied (pages_versions.go).
	//
	// Owner is the one that is not merely tidiness: owner_crew_id IS the ACL
	// (pages_authz.go), so re-pointing it re-points who may read every payload
	// already in the ring. An edit that moved a panel from crew A to crew B
	// handed B everything A had produced, and the page said nothing. Schema is
	// the correctness half — a status.v1 payload under a metric.v1 panel is a
	// panel rendering something its own contract does not describe.
	//
	// The two paths had two answers to one question, which is how this
	// survived: the rollback path was written knowing it, the edit path was
	// not, and each had passing tests.
	if len(dimmed) > 0 {
		if err := clearPanelRings(r.Context(), tx, rec.ID, dimmed); err != nil {
			replyInternalError(w, h.logger, "clear payloads of redefined panels", err)
			return
		}
	}
	// A gate removed from the spec loses its rule here, in the same
	// transaction that removed it. The rules are derived state; the spec is
	// the source of truth (§5).
	if err := reconcileWakeAutomations(r.Context(), tx, wsID, rec.ID, rec.Slug, gates, user.ID, now); err != nil {
		replyInternalError(w, h.logger, "compile page wake gates", err)
		return
	}
	if err := recordPageRules(r.Context(), tx, rec.ID, rules, now); err != nil {
		replyInternalError(w, h.logger, "record page rule authors", err)
		return
	}
	var seq int64
	if err := tx.QueryRowContext(r.Context(),
		`SELECT COALESCE(MAX(seq), 0) + 1 FROM page_versions WHERE page_id = ?`, rec.ID).Scan(&seq); err != nil {
		replyInternalError(w, h.logger, "next page version", err)
		return
	}
	if err := insertPageVersion(r.Context(), tx, rec.ID, seq, string(specJSON), user.ID, now); err != nil {
		replyInternalError(w, h.logger, "insert page version", err)
		return
	}
	// §10b.3 keeps the last 50 versions. Through trimPageVersions, not an
	// inline DELETE: rollback appends versions too, and this rule having two
	// implementations is how the two start disagreeing about what 50 means.
	// The grants resolver already had to be de-duplicated for the same reason.
	if err := trimPageVersions(r.Context(), tx, rec.ID, seq); err != nil {
		replyInternalError(w, h.logger, "trim page versions", err)
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, h.logger, "commit page update", err)
		return
	}
	rules.announceApprovals()

	updated, err := h.loadPage(r.Context(), wsID, rec.Slug)
	if err != nil {
		replyInternalError(w, h.logger, "reload updated page", err)
		return
	}
	panels, err := h.loadPanels(r.Context(), wsID, updated.ID)
	if err != nil {
		replyInternalError(w, h.logger, "reload updated panels", err)
		return
	}
	h.refreshAutomations(r.Context())
	// Only when the PANELS moved. A page whose title was corrected has not
	// changed its arrangement, and a producer re-running for that is the noise
	// that would make `on:panels-changed` a feature people turn off. It is also
	// the loop guard: a routine that re-applies the spec it was handed changes
	// nothing, emits nothing, and the circle closes after one lap.
	if after := pageArrangementFingerprint(base); after != beforeArrangement {
		h.emitPageSpecChanged(r.Context(), wsID, updated, base, false, after)
	}
	broadcastWorkspaceEvent(h.hub, wsID, "page.updated", pageWorkspaceInvalidation(updated, len(panels) != 0))
	writeJSON(w, http.StatusOK, h.withRulesOnHold(r, wsID, updated, h.pageDocument(producerAuthorizationContext(r), updated, panels, h.reviewViewer(r.Context(), wsID))))
}

// ── 5. Delete — DELETE /api/v1/pages/{slug} ────────────────────────────────

// Delete removes the page and everything that cascades from it.
func (h *PageHandler) Delete(w http.ResponseWriter, r *http.Request) {
	h.deletePage(w, r, nil)
}

// deletePage is Delete, and DeleteArchivedPage with archive set.
func (h *PageHandler) deletePage(w http.ResponseWriter, r *http.Request, archive *archivedPageDelete) {
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	wsID := WorkspaceIDFromContext(r.Context())
	slug := r.PathValue("slug")

	rec, err := h.loadPage(r.Context(), wsID, slug)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusNotFound, fmt.Sprintf("page %q not found", slug))
			return
		}
		replyInternalError(w, h.logger, "load page for delete", err)
		return
	}
	// Deleting is not editing: a `write` grant rearranges the page, it does not
	// remove it. Owner or workspace ADMIN/OWNER only.
	if !h.isPageOwner(r.Context(), wsID, user.ID, rec) && !canRole(RoleFromContext(r.Context()), "manage") {
		h.refusePageAction(w, r, rec, pageDeleteRefusal, "")
		return
	}
	// Classify an uninitialized human output shell before its panels cascade.
	payload := map[string]any{"page_id": rec.ID}
	if !h.hasPrivateOutputMetadata(r.Context(), rec) {
		payload["slug"] = rec.Slug
	}
	if rec.HasCollaboration {
		h.refusePageAction(w, r, rec, "collaboration documents cannot be deleted yet", "")
		return
	}
	if rec.HasWorkbook || rec.HasMooring {
		refusal, err := h.deleteWorkbookPage(r, wsID, rec, user, archive)
		if errors.Is(err, errPageNotArchived) || errors.Is(err, errPageChangedSince) {
			replyError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "delete workbook page", err)
			return
		}
		if refusal != "" {
			h.refusePageAction(w, r, rec, refusal, "")
			return
		}
	} else {
		refusal, err := h.deleteOrdinaryPage(r, rec.ID, archive)
		if errors.Is(err, errPageNotArchived) || errors.Is(err, errPageChangedSince) {
			replyError(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			replyInternalError(w, h.logger, "delete page", err)
			return
		}
		if refusal != "" {
			h.refusePageAction(w, r, rec, refusal, "")
			return
		}
	}
	if archive.previewOnly() {
		writeJSON(w, http.StatusOK, pageDeletePreviewWire{DryRun: true, PageID: rec.ID, Page: rec.Slug, PagesVersion: archive.version, ContentState: archive.content, ClientLinks: archive.clientLinks})
		return
	}
	// Panels, data, versions and grants cascade from the page row; the wake
	// gates' `automations` rows belong to another feature's table and do not.
	// A rule left behind would sit in `automation list` matching an event no
	// surviving panel can emit.
	if err := deletePageWakeAutomations(r.Context(), h.db, wsID, rec.ID); err != nil {
		// The page is gone and the response is a 204 either way; a rule the
		// delete could not remove is an orphan to log, not a reason to tell
		// the caller their delete failed.
		h.logger.Warn("pages: deleting the page's wake automations failed",
			"page", rec.Slug, "page_id", rec.ID, "error", err)
	}
	h.refreshAutomations(r.Context())
	broadcastWorkspaceEvent(h.hub, wsID, "page.deleted", payload)
	w.WriteHeader(http.StatusNoContent)
}

// Workspace members can subscribe without a Page grant. Output titles often
// become their slugs, so only opaque IDs may invalidate private outputs,
// including their empty human-owned staging phase before first publication.
func pageWorkspaceInvalidation(rec *pageRecord, hasPanels bool) map[string]any {
	if rec.PrivateAudience {
		return map[string]any{}
	}
	payload := map[string]any{"page_id": rec.ID}
	if !pageHasPrivateOutputMetadata(rec, hasPanels) {
		payload["slug"] = rec.Slug
	}
	return payload
}

func pageHasPrivateOutputMetadata(rec *pageRecord, hasPanels bool) bool {
	return rec.HasDocument || rec.HasWorkbook || rec.HasMooring || rec.HasCollaboration || (!hasPanels && rec.OwnerUserID != "" && !rec.HasProject && !rec.HasApplication)
}

// Use when panels are not already loaded, before deleting or moving the Page.
// A failed classification must hide descriptive metadata, never disclose it.
func (h *PageHandler) hasPrivateOutputMetadata(ctx context.Context, rec *pageRecord) bool {
	if rec.HasDocument || rec.HasWorkbook || rec.HasMooring || rec.HasCollaboration {
		return true
	}
	if rec.OwnerUserID == "" || rec.HasProject || rec.HasApplication {
		return false
	}
	var hasPanels bool
	err := h.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM page_panels WHERE page_id=?)`, rec.ID).Scan(&hasPanels)
	return err != nil || pageHasPrivateOutputMetadata(rec, hasPanels)
}

// ── Loading ────────────────────────────────────────────────────────────────

var immutablePageReferenceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (h *PageHandler) loadPage(ctx context.Context, wsID, slug string) (*pageRecord, error) {
	return h.loadPageWithPrivateAudience(ctx, wsID, slug, false)
}

// Only an explicit content reader may use custody without trusted workspace
// authority. Mutation/configuration consumers retain loadPage's strict gate.
func (h *PageHandler) loadPageForRead(ctx context.Context, wsID, slug string) (*pageRecord, error) {
	return h.loadPageWithPrivateAudience(ctx, wsID, slug, true)
}

func (h *PageHandler) loadPageWithPrivateAudience(ctx context.Context, wsID, slug string, custodyRead bool) (*pageRecord, error) {
	// @ cannot be a Page slug. Explicit immutable references never fall back
	// to an address another object could reuse after deletion.
	column := "slug"
	if strings.HasPrefix(slug, "@") {
		slug = strings.TrimPrefix(slug, "@")
		if !immutablePageReferenceID.MatchString(slug) {
			return nil, sql.ErrNoRows
		}
		column = "id"
	}
	var p pageRecord
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `
		SELECT id, slug, name, COALESCE(description, ''),
		       COALESCE(owner_user_id, ''), COALESCE(owner_crew_id, ''),
		       COALESCE(folder_id, ''), pages_version,
		       COALESCE(icon, ''), COALESCE(color, ''),
		       created_at, updated_at,
 EXISTS(SELECT 1 FROM page_project_drafts WHERE page_id=pages.id),
 EXISTS(SELECT 1 FROM page_project_live WHERE page_id=pages.id AND published=1),
 COALESCE((SELECT version FROM page_project_live WHERE page_id=pages.id),0),
 EXISTS(SELECT 1 FROM documents WHERE page_id=pages.id), private_audience,
 EXISTS(SELECT 1 FROM gridcraft_heads WHERE page_id=pages.id), EXISTS(SELECT 1 FROM mooring_documents WHERE page_id=pages.id), EXISTS(SELECT 1 FROM mooring_collab_documents WHERE page_id=pages.id), COALESCE((SELECT format_profile FROM mooring_collab_documents WHERE page_id=pages.id),''),
 EXISTS(SELECT 1 FROM slides_heads WHERE page_id=pages.id AND workspace_id=pages.workspace_id), COALESCE((SELECT schema_version FROM slides_heads WHERE page_id=pages.id AND workspace_id=pages.workspace_id),0),
 COALESCE((SELECT application_id FROM craft_native_documents WHERE page_id=pages.id AND workspace_id=pages.workspace_id),''), created_by_test, COALESCE(archived_at,''), EXISTS(SELECT 1 FROM artifact_project_origins WHERE page_id=pages.id AND message_id<>'')
		FROM pages WHERE workspace_id = ? AND `+column+` = ?`, wsID, slug).Scan(
		&p.ID, &p.Slug, &p.Name, &p.Description, &p.OwnerUserID, &p.OwnerCrewID,
		&p.FolderID, &p.PagesVersion, &p.Icon, &p.Color,
		&p.CreatedAt, &p.UpdatedAt, &p.HasProject, &p.HasApplication, &p.PublicationVersion, &p.HasDocument, &p.PrivateAudience, &p.HasWorkbook, &p.HasMooring, &p.HasCollaboration, &p.CollaborationFormat, &p.HasSlides, &p.SlidesSchema, &p.NativeCraftApplication, &p.CreatedByTest, &p.ArchivedAt, &p.CreatedByAgent)
	if err != nil {
		return nil, err
	}
	if p.PrivateAudience {
		user := UserFromContext(ctx)
		if user == nil {
			return nil, sql.ErrNoRows
		}
		var viewer *pageViewer
		if custodyRead {
			viewer, err = h.livePrivatePageReader(ctx, wsID, user.ID)
		} else {
			var role string
			role, err = h.liveContentHumanRole(ctx, wsID, user.ID)
			viewer = &pageViewer{UserID: user.ID, Role: role}
		}
		if err != nil {
			return nil, err
		}
		// Readers get the PRD §5 audience (custodian, workspace OWNER/ADMIN),
		// audited at the response boundary. Mutation and configuration loads
		// keep the custodian audience: an administrator's read never becomes
		// write, share, publish or custody power over private output.
		allowed := privatePageCustodian(&p, viewer)
		if custodyRead {
			allowed = privatePageViewer(&p, viewer)
		}
		if !allowed {
			return nil, sql.ErrNoRows
		}
	}
	return &p, nil
}

// loadPanels returns the page's panels in SPEC order with their newest payload
// attached.
//
// Spec order, not row order: page_panels has no position column (§10), and the
// authored spec is the thing that knows how the grid reads. Reconciliation
// keeps the rows in step with it, so the spec is a safe index.
//
// The two LEFT JOINs are §10b.4 — "when the ground moves". If a panel's
// producer routine or agent has been deleted, or its owning crew removed, the
// panel does NOT disappear and does not go on rendering its last number as if
// nothing had happened: it switches to failed with a stated reason and stays
// on the page. A page is a fixed structure, and silently shrinking it would
// mean the page lies about what it is supposed to show.
func (h *PageHandler) loadPanels(ctx context.Context, wsID, pageID string) ([]*panelRecord, error) {
	byPage, err := h.loadPanelsIn(ctx, wsID, pageOnly(pageID))
	if err != nil {
		return nil, err
	}
	return byPage[pageID], nil
}

// pageScope narrows the panel readers to one page or to a whole workspace. It
// is a WHERE clause over the `pages` alias p, and it is the ONLY thing that
// differs between the single-page read and the index's bulk read: both run
// the same three statements through loadPanelsIn, so the two cannot disagree
// about what a panel is, which crew owns it, or which payload is newest.
type pageScope struct {
	where string
	args  []any
	// page is set when the scope IS one page, so the grant reader can narrow
	// to it; empty means "the workspace's grants", which is what the index
	// wants anyway.
	page string
	// keepUnreached keeps a row the viewer reaches by no path, with an empty
	// reach. Only the answer to a removal wants it (pages_folders.go): a `w`
	// holder taking a foreign page out of the folder has just taken their own
	// path away, and the row they get back says so rather than 404.
	keepUnreached bool
}

func pageOnly(pageID string) pageScope { return pageScope{"p.id = ?", []any{pageID}, pageID, false} }

// pageOnlyEvenUnreached is pageOnly for the one caller that renders a row the
// viewer may no longer reach.
func pageOnlyEvenUnreached(pageID string) pageScope {
	return pageScope{"p.id = ?", []any{pageID}, pageID, true}
}
func pagesInWorkspace(wsID string) pageScope {
	return pageScope{"p.workspace_id = ?", []any{wsID}, "", false}
}
func pagesInFolder(folderID string) pageScope {
	return pageScope{"p.folder_id = ?", []any{folderID}, "", false}
}

// loadPanelsIn is loadPanels over a scope, keyed by page id. A page with no
// panels has no entry. Three statements whatever the scope holds: the panel
// rows, the newest payload per panel, and the specs (for order, icons, tabs
// and wake gates) — never one statement per page, because the index calls
// this for the whole workspace and a list whose cost grows with its length
// is a list somebody stops refreshing.
func (h *PageHandler) loadPanelsIn(ctx context.Context, wsID string, scope pageScope) (map[string][]*panelRecord, error) {
	args := append([]any{wsID, wsID}, scope.args...)
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT pp.page_id, pp.id, pp.panel_id, pp.schema, COALESCE(pp.title, ''),
		       pp.owner_crew_id, c.slug, c.name, c.deleted_at IS NOT NULL,
		       pp.producer_kind, pp.producer_ref, pp.sla_seconds, pp.span,
		       CASE pp.producer_kind
		            WHEN 'routine' THEN pl.id IS NOT NULL
		            WHEN 'agent'   THEN ag.id IS NOT NULL
		            ELSE 1
		       END AS producer_alive,
		       `+agentProducerDelegatedSQL+` AS producer_delegated
		FROM page_panels pp
		JOIN pages p ON p.id = pp.page_id
		JOIN crews c ON c.id = pp.owner_crew_id
		LEFT JOIN pipelines pl
		       ON pp.producer_kind = 'routine' AND pl.workspace_id = ?
		      AND pl.slug = pp.producer_ref AND pl.deleted_at IS NULL
		LEFT JOIN agents ag
		       ON pp.producer_kind = 'agent' AND ag.workspace_id = ?
		      AND ag.slug = pp.producer_ref AND ag.deleted_at IS NULL
		WHERE `+scope.where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Panel ids are unique per page, not per workspace; row ids are unique
	// outright. The spec walk keys on the former, the payload join on the
	// latter.
	byPageAndPanel := map[string]map[string]*panelRecord{}
	byRowID := map[string]*panelRecord{}
	order := map[string][]*panelRecord{}
	for rows.Next() {
		var p panelRecord
		var pageID string
		var crewGone, producerAlive bool
		if err := rows.Scan(&pageID, &p.RowID, &p.PanelID, &p.Schema, &p.Title, &p.OwnerCrewID, &p.OwnerCrew, &p.OwnerCrewName,
			&crewGone, &p.ProducerKind, &p.ProducerRef, &p.SLASeconds, &p.Span, &producerAlive, &p.ProducerDelegated); err != nil {
			return nil, err
		}
		switch {
		case crewGone:
			p.Fault = fmt.Sprintf("the owning crew %q no longer exists", p.OwnerCrew)
		case !producerAlive:
			p.Fault = fmt.Sprintf("producer %s %q no longer exists", p.ProducerKind, p.ProducerRef)
		case !p.ProducerDelegated:
			p.Fault = fmt.Sprintf(pageAgentProducerRetiredFault, p.ProducerRef)
			p.ProducerUnauthorized = true
		}
		rec := p
		if byPageAndPanel[pageID] == nil {
			byPageAndPanel[pageID] = map[string]*panelRecord{}
		}
		byPageAndPanel[pageID][p.PanelID] = &rec
		byRowID[p.RowID] = &rec
		order[pageID] = append(order[pageID], &rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(order) == 0 {
		return map[string][]*panelRecord{}, nil
	}

	// Newest payload per panel, in one statement for the whole scope rather
	// than one per panel or per page: the page read is the hot path, a page
	// carries up to 24 panels, and the index reads every page at once.
	dataRows, err := h.pageAuthReader(ctx).QueryContext(ctx, `
		SELECT d.panel_id, d.seq, d.payload_json, d.produced_at,
		       COALESCE(d.producer_run_id, ''), d.state
		FROM page_panel_data d
		JOIN (
			SELECT d2.panel_id, MAX(d2.seq) AS seq
			FROM page_panel_data d2
			JOIN page_panels pp ON pp.id = d2.panel_id
			JOIN pages p ON p.id = pp.page_id
			WHERE `+scope.where+`
			GROUP BY d2.panel_id
		) newest ON newest.panel_id = d.panel_id AND newest.seq = d.seq`, scope.args...)
	if err != nil {
		return nil, err
	}
	defer dataRows.Close()
	for dataRows.Next() {
		var rowID, payload, producedAt, runID, state string
		var seq int64
		if err := dataRows.Scan(&rowID, &seq, &payload, &producedAt, &runID, &state); err != nil {
			return nil, err
		}
		p, ok := byRowID[rowID]
		if !ok {
			continue
		}
		p.HasData = true
		p.Seq = seq
		p.Payload = payload
		p.ProducedAt = parsePageTime(producedAt)
		p.RunID = runID
		p.PushState = state
	}
	if err := dataRows.Err(); err != nil {
		return nil, err
	}

	// Spec order. A panel present in the table but absent from the spec (a
	// reconciliation that raced an edit) still renders, at the end, rather than
	// disappearing — §10b.4: a panel never disappears quietly. A spec that will
	// not parse orders nothing and the whole page falls into that tail, which
	// is what a per-page read used to do too.
	specs := map[string]pages.Document{}
	specRows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT p.id, p.spec_json FROM pages p WHERE `+scope.where, scope.args...)
	if err != nil {
		return nil, err
	}
	defer specRows.Close()
	for specRows.Next() {
		var pageID, specJSON string
		if err := specRows.Scan(&pageID, &specJSON); err != nil {
			return nil, err
		}
		if _, has := order[pageID]; !has {
			continue
		}
		var doc pages.Document
		_ = json.Unmarshal([]byte(specJSON), &doc)
		specs[pageID] = doc
	}
	if err := specRows.Err(); err != nil {
		return nil, err
	}

	out := make(map[string][]*panelRecord, len(order))
	for pageID, unordered := range order {
		specDoc := specs[pageID]
		byPanelID := byPageAndPanel[pageID]
		// The same spec carries each panel's wake gates and on_failure block
		// (§5, §4 rule 4). Attached here, off a document that is already
		// parsed, so the sensor costs the read path nothing — see pages_wake.go.
		attachPanelGates(&specDoc, byPanelID)
		ordered := make([]*panelRecord, 0, len(unordered))
		seen := map[string]bool{}
		for _, ps := range specDoc.Spec.Panels {
			if p, ok := byPanelID[ps.ID]; ok && !seen[ps.ID] {
				// The icon comes off the spec for the same reason the gates do:
				// it is authored, it is not part of the panel's contract, and the
				// document is already parsed here. A panel in the table but not in
				// the spec (the racing-edit case below) simply keeps its schema's
				// icon, which is what it had before it declared one.
				p.Icon = string(ps.Icon)
				// The tab travels the same road, for the same reason. A panel in
				// the table but not in the spec keeps no tab and therefore lands on
				// the first one — it is already rendering at the end of the page
				// rather than disappearing (§10b.4), and a visible panel on the
				// wrong tab is a better failure than a panel on no tab at all.
				p.Tab = ps.Tab
				ordered = append(ordered, p)
				seen[ps.ID] = true
			}
		}
		rest := make([]*panelRecord, 0)
		for _, p := range unordered {
			if !seen[p.PanelID] {
				rest = append(rest, p)
			}
		}
		sort.SliceStable(rest, func(i, j int) bool { return rest[i].PanelID < rest[j].PanelID })
		out[pageID] = append(ordered, rest...)
	}
	return out, nil
}

// loadCrewSlugs maps every crew id in the workspace to its slug, deleted crews
// included — a page owned by a soft-deleted crew still renders `crew/<slug>`,
// exactly as ownerRef renders it one page at a time.
func (h *PageHandler) loadCrewSlugs(ctx context.Context, wsID string) (map[string]string, error) {
	rows, err := h.pageAuthReader(ctx).QueryContext(ctx, `SELECT id, slug FROM crews WHERE workspace_id = ?`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, slug string
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		out[id] = slug
	}
	return out, rows.Err()
}

// parsePageTime reads a stored timestamp. Everything Pages writes is RFC 3339
// UTC; the fallbacks cover rows written by SQLite's own datetime('now')
// default, which has no zone marker.
func parsePageTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// ── Serialising ────────────────────────────────────────────────────────────

func (h *PageHandler) verdict(p *panelRecord) pages.Verdict {
	state := pages.PanelState{SLA: time.Duration(p.SLASeconds) * time.Second, Fault: p.Fault}
	if p.HasData {
		push := pages.PushOK
		if p.PushState == string(pages.PushFailed) {
			push = pages.PushFailed
		}
		state.Last = &pages.Observation{ProducedAt: p.ProducedAt, Push: push}
	}
	return h.evaluator().Evaluate(state)
}

// panelWire renders one panel, spec plus snapshot.
//
// The provenance object is built from stored columns only. There is no branch
// here through which a producer-supplied value could reach it — that is the
// whole point of §4 rule 5, and it is enforced upstream, in pages_data.go,
// by never reading identity out of the request body.
func (h *PageHandler) panelWire(p *panelRecord) pagePanelWire {
	v := h.verdict(p)
	out := pagePanelWire{
		ID:         p.PanelID,
		Schema:     p.Schema,
		Title:      p.Title,
		Icon:       p.Icon,
		Tab:        p.Tab,
		Owner:      p.ownerRef(),
		Producer:   p.producerRef(),
		SLASeconds: p.SLASeconds,
		Span:       p.Span,
		State:      string(v.State),
		Reason:     v.Reason,
	}
	if p.HasData {
		out.Data = json.RawMessage(p.Payload)
		out.Provenance = &pageProvenance{
			Producer:   p.producerRef(),
			RunID:      pushReference(p),
			ProducedAt: p.ProducedAt.UTC().Format(time.RFC3339),
		}
		out.Embed = h.embedWire(p)
	}
	return out
}

// embedWire resolves an embed.v1 panel's URL, on the READ path, from the
// operator's allow-list — and it is the ONLY place a URL enters an embed
// panel (§3.1, §8 rules 2 and 3).
//
// The payload carries a source NAME, never a URL, and the reason is worth
// keeping next to the code that honours it. An iframe's `src` is fetched by
// the READER's browser, from the reader's network, when the page is opened. A
// URL a producer could set per push is therefore an outbound channel: encode
// the panel's numbers into the path, push, and wait for a human to open the
// page. `sandbox` constrains what the framed document may DO; it has never had
// anything to say about whether the request is MADE. So a producer's entire
// influence is which of n human-vetted destinations is showing.
//
// A name with no entry resolves to nothing and the panel renders a refusal.
// That case is reachable in normal operation — an operator removing a source
// from the allow-list is exactly how an embed is meant to be switched off —
// so it is not an error, and it must never fall back to a previous URL.
func (h *PageHandler) embedWire(p *panelRecord) *pageEmbedWire {
	if pages.PanelSchema(p.Schema) != pages.SchemaEmbed {
		return nil
	}
	var payload struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal([]byte(p.Payload), &payload); err != nil {
		return nil
	}
	src, ok := pages.ResolveEmbedSource(payload.Source)
	if !ok {
		return nil
	}
	return &pageEmbedWire{URL: src.URL}
}

// pushReference is the `run_id` half of §4 rule 5's provenance triple.
//
// A routine push carries a real pipeline_runs id and that is what is shown. A
// script or webhook producer has no run — §10 says as much, and
// page_panel_data.producer_run_id is a foreign key into pipeline_runs, so
// there is nowhere to invent one. Leaving it blank would mean a panel footer
// that cannot answer "which push produced this", which §4 rule 5 requires of
// EVERY panel, so the fallback is the push's own server-side identity: the
// panel row and the ring sequence that together name exactly one accepted
// push. It is prefixed so it can never be mistaken for a run id and looked up
// as one.
func pushReference(p *panelRecord) string {
	if p.RunID != "" {
		return p.RunID
	}
	return fmt.Sprintf("push:%s:%d", p.RowID, p.Seq)
}

// pageDocument renders the page for one viewer: full panels where they are
// entitled, sealed placeholders everywhere else (§7.1 rule 2, §11b decision
// 14). A nil viewer sees everything and is only ever passed on the create and
// update paths, where the caller has just authored the spec.
func (h *PageHandler) pageDocument(ctx context.Context, rec *pageRecord, panels []*panelRecord, viewer *pageViewer) pageWire {
	return h.pageDocumentFor(ctx, rec, panels, viewer, false)
}

// pageDocumentFor is pageDocument with one extra decision: whether to echo the
// AUTHORED half of each panel — actions, wake gates and on_failure.
//
// The original design withheld them from every read so that spec_json had one
// reader and a sealed panel could not leak its buttons. That was right about
// the leak and wrong about the consequence: the in-app editor renders its YAML
// from this document, so a document without them is a lossy copy of the page,
// and saving that copy back deleted the gates and their compiled automation
// rows. A page could be disarmed by renaming it.
//
// So the withholding narrows rather than disappears. `authored` is true only
// for a caller who may already edit the spec — who can therefore read the
// whole of it through export anyway — and a sealed panel never reaches this
// branch, because it was replaced by the placeholder above. A reader who
// cannot edit still sees exactly what they saw before.
func (h *PageHandler) pageDocumentFor(ctx context.Context, rec *pageRecord, panels []*panelRecord, viewer *pageViewer, authored bool) pageWire {
	attached, _ := h.artifactProjectAttached(ctx, rec.ID)
	kind, profile, shared := h.artifactPageMetadata(ctx, WorkspaceIDFromContext(ctx), rec.ID)
	out := pageWire{
		PrivateAudience: rec.PrivateAudience,
		CreatedByTest:   rec.CreatedByTest, CreatedByAgent: rec.CreatedByAgent, Archived: rec.ArchivedAt != "", ArchivedAt: rec.ArchivedAt,
		ArtifactKind: kind, ArtifactProfile: profile, ArtifactSharedVersion: shared,
		HasArtifactProject: attached,
		HasSlides:          rec.HasSlides, SlidesSchema: rec.SlidesSchema,
		NativeCraftApplication: rec.NativeCraftApplication, HasDocument: rec.HasDocument, HasWorkbook: rec.HasWorkbook, HasMooring: rec.HasMooring, HasCollaboration: rec.HasCollaboration, CollaborationFormat: rec.CollaborationFormat, HasProject: rec.HasProject, HasApplication: rec.HasApplication, PublicationVersion: rec.PublicationVersion,
		ID:          rec.ID,
		Slug:        rec.Slug,
		Name:        rec.Name,
		Description: rec.Description,
		Owner:       h.ownerRef(ctx, rec),
		Panels:      make([]any, 0, len(panels)),
		CreatedAt:   rec.CreatedAt,
		UpdatedAt:   rec.UpdatedAt,
		Authored:    authored,
		CanEdit:     h.requestMayEditPage(ctx, rec),
		// One statement, only for a filed page; the index never comes
		// through here (it renders from loadPageIndex's bulk load).
		Folder:       h.folderRefFor(ctx, rec),
		PagesVersion: rec.PagesVersion,
		Icon:         rec.Icon,
		Color:        rec.Color,
	}
	var canAuthorize *bool
	for _, p := range panels {
		if viewer != nil && !h.canSeePanel(viewer, p) {
			out.Panels = append(out.Panels, pageSealedPanelWire{
				PanelID:       p.PanelID,
				Span:          p.Span,
				Sealed:        true,
				OwnerCrewName: p.OwnerCrewName,
				Tab:           p.Tab,
			})
			continue
		}
		wire := h.panelWire(p)
		if p.ProducerUnauthorized {
			if canAuthorize == nil {
				v := h.mayAuthorizeProducersFor(ctx, viewer, rec)
				canAuthorize = &v
			}
			wire.ProducerAuthorization = &pageProducerAuthorizationWire{Producer: p.producerRef(), CanAuthorize: *canAuthorize}
		}
		if authored {
			h.attachAuthoredHalf(ctx, rec.ID, p.PanelID, &wire)
		}
		out.Panels = append(out.Panels, wire)
	}
	return out
}

// attachAuthoredHalf copies a panel's declared actions, wake gates and
// on_failure onto the wire.
//
// It reads through storedPanelSpec, which is the one reader of spec_json, so
// "what the author saved" still has a single implementation and this cannot
// drift from what a click is resolved against.
//
// A read failure is not fatal and deliberately so: the panel's DATA is already
// on the wire and correct, and refusing the whole page because its authored
// half could not be re-read would turn a lossy document into no document.
// The editor's own banner covers the remaining case.
func (h *PageHandler) attachAuthoredHalf(ctx context.Context, pageID, panelID string, wire *pagePanelWire) {
	spec, err := h.storedPanelSpec(ctx, pageID, panelID)
	if err != nil || spec == nil {
		if err != nil && h.logger != nil {
			h.logger.Warn("pages: authored half not echoed", "panel", panelID, "error", err)
		}
		return
	}
	// Public is echoed for exactly the reason Refresh is, and it was the one
	// field of the authored half that was not. panelWire builds from
	// panelRecord, which has no Public column to read, so the flag lived only
	// on the WRITE path: a caller that read a page and saved the same document
	// back — `page export | apply`, or `page get -f json` edited by hand, or
	// the editor — unpublished every public panel on it, silently, every time.
	// The published link kept resolving and rendered an empty page, and the
	// next `page publish` then refused it for having no public panels.
	wire.Public = spec.Public
	wire.Actions = spec.Actions
	wire.Wake = spec.Wake
	wire.OnFailure = spec.OnFailure
	wire.Refresh = string(spec.Refresh)
}

// ownerRef renders the page's owner as `user/<id>` or `crew/<slug>` — exactly
// one of the two exists (§10's XOR CHECK).
func (h *PageHandler) ownerRef(ctx context.Context, rec *pageRecord) string {
	if rec.OwnerCrewID != "" {
		var slug string
		if err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT slug FROM crews WHERE id = ?`, rec.OwnerCrewID).Scan(&slug); err == nil {
			return "crew/" + slug
		}
		return "crew/" + rec.OwnerCrewID
	}
	return "user/" + rec.OwnerUserID
}

// ── Request decoding and validation ────────────────────────────────────────

// decodeWrite reads a create/update body under the §10b.3 spec cap.
//
// The cap is enforced HERE and never as a DB CHECK (§10): a CHECK cannot
// produce the rejection envelope the API owes the caller, and cannot be raised
// without a migration.
func (h *PageHandler) decodeWrite(w http.ResponseWriter, r *http.Request) (*pageWriteRequest, bool) {
	body, ok := readCapped(w, r, pages.MaxSpecBytes, "page spec")
	if !ok {
		return nil, false
	}
	var req pageWriteRequest
	if err := json.Unmarshal(body, &req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	// `spec: {panels: [...]}` is accepted as well as a flat `panels`, because
	// an agent that has a pages.Document in hand should not have to flatten it.
	if len(req.Panels) == 0 && req.Spec != nil {
		var inner struct {
			Panels []pagePanelWire `json:"panels"`
		}
		if err := json.Unmarshal(*req.Spec, &inner); err == nil {
			req.Panels = inner.Panels
		}
	}
	return &req, true
}

// documentFrom turns a request into a validated pages.Document.
func (h *PageHandler) documentFrom(w http.ResponseWriter, req *pageWriteRequest, slug string) (*pages.Document, bool) {
	doc := &pages.Document{
		APIVersion: pages.DocumentAPIVersion,
		Kind:       pages.DocumentKind,
	}
	if req.Name != nil {
		doc.Metadata.Name = *req.Name
	}
	if req.Description != nil {
		doc.Metadata.Description = *req.Description
	}
	doc.Metadata.Slug = slug
	if req.Slug != nil && *req.Slug != "" {
		doc.Metadata.Slug = *req.Slug
	}
	panelSpecs, ok := panelSpecsFrom(w, req.Panels)
	if !ok {
		return nil, false
	}
	doc.Spec.Panels = panelSpecs
	validate := doc.Validate
	if req.AllowEmpty {
		validate = doc.ValidateEmpty
	}
	if err := validate(); err != nil {
		writeSpecError(w, err)
		return nil, false
	}
	return doc, true
}

// pageAvatarFrom resolves the page's icon and colour from a write request
// against what is stored (#2563): an omitted field keeps the current value, a
// sent one — "" included — replaces it, and a name outside the crew icon
// registry or the crew palette is refused by name, through the folder's own
// validators, so a page and a folder cannot disagree about what a colour is.
func pageAvatarFrom(w http.ResponseWriter, req *pageWriteRequest, currentIcon, currentColor string) (icon, color string, ok bool) {
	icon, color = currentIcon, currentColor
	if req.Icon != nil {
		icon = strings.TrimSpace(*req.Icon)
		if !validPageFolderIcon(icon) {
			replyError(w, http.StatusBadRequest, pageFolderIconRefusal(icon))
			return "", "", false
		}
	}
	if req.Color != nil {
		color = strings.TrimSpace(*req.Color)
		if !validPageFolderColor(color) {
			replyError(w, http.StatusBadRequest, pageFolderColorRefusal(color))
			return "", "", false
		}
	}
	return icon, color, true
}

// panelSpecsFrom converts the wire panels into spec panels.
//
// SLA crosses the wire as `sla_seconds` (§11b decision 3). A string form is
// accepted from a hand-written client, but the integer is canonical and is
// what the database stores.
func panelSpecsFrom(w http.ResponseWriter, in []pagePanelWire) ([]pages.PanelSpec, bool) {
	out := make([]pages.PanelSpec, 0, len(in))
	for i := range in {
		p := &in[i]
		if p.SLASeconds < 0 {
			replyError(w, http.StatusBadRequest,
				fmt.Sprintf("panel %q declares a negative sla_seconds", p.ID))
			return nil, false
		}
		out = append(out, pages.PanelSpec{
			ID:     p.ID,
			Schema: pages.PanelSchema(p.Schema),
			Title:  p.Title,
			// Untrusted, and refused by name in Validate below: an icon the
			// client cannot draw must never reach spec_json, because from
			// there it reaches a header that renders blank.
			Icon: pages.PanelIcon(p.Icon),
			// Untrusted in the same way, and normalised and refused by
			// validatePageTabs: a blank or unreadable tab name would draw
			// nothing on the bar while still hiding the panels under it.
			Tab:      p.Tab,
			Owner:    p.Owner,
			Producer: p.Producer,
			SLA:      fmt.Sprintf("%ds", p.SLASeconds),
			Span:     p.Span,
			Public:   p.Public,
			Actions:  p.Actions,
			// Untrusted like the icon and the tab, and refused by name in
			// Validate: a `refresh:` outside the closed set must never reach
			// spec_json, because from there it is a trigger the compiler
			// silently declines to build a rule for.
			Refresh:   pages.PanelRefresh(p.Refresh),
			Wake:      p.Wake,
			OnFailure: p.OnFailure,
		})
	}
	return out, true
}

// currentDocument reads the stored spec so a PATCH can be applied to it.
func (h *PageHandler) currentDocument(ctx context.Context, w http.ResponseWriter, rec *pageRecord) (*pages.Document, bool) {
	doc, _, ok := h.currentDocumentSnapshot(ctx, w, rec)
	return doc, ok
}

// Return the exact bytes alongside the parsed document for atomic replacement.
func (h *PageHandler) currentDocumentSnapshot(ctx context.Context, w http.ResponseWriter, rec *pageRecord) (*pages.Document, string, bool) {
	var specJSON string
	if err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT spec_json FROM pages WHERE id = ?`, rec.ID).Scan(&specJSON); err != nil {
		replyInternalError(w, h.logger, "read stored page spec", err)
		return nil, "", false
	}
	var doc pages.Document
	if err := json.Unmarshal([]byte(specJSON), &doc); err != nil {
		replyInternalError(w, h.logger, "decode stored page spec", err)
		return nil, "", false
	}
	doc.APIVersion = pages.DocumentAPIVersion
	doc.Kind = pages.DocumentKind
	doc.Metadata.Slug = rec.Slug
	return &doc, specJSON, true
}

// writeSpecError maps a pages.ValidationError onto HTTP.
//
// A spec over the cap is the 422 rejection envelope; everything else is a 400
// naming the rule that was broken, because a producer reading this is fixing
// its YAML, not retrying.
func writeSpecError(w http.ResponseWriter, err error) {
	var ve *pages.ValidationError
	if errors.As(err, &ve) {
		if ve.Code == pages.CodeTooLarge {
			writeRejection(w, pageRejection{
				Kind:    "cap",
				Message: ve.Detail,
				Detail:  map[string]any{"bytes_limit": pages.MaxSpecBytes},
			})
			return
		}
		replyError(w, http.StatusBadRequest, ve.Detail)
		return
	}
	replyError(w, http.StatusBadRequest, err.Error())
}

// ── Reference resolution (§10b.1) ──────────────────────────────────────────

// resolvedPanel is what a panel's declared references resolved to.
type resolvedPanel struct {
	OwnerCrewID string
	Kind        string
	Ref         string
}

// pageReferenceError is a declared reference on one panel that does not
// resolve — an owner crew, a producer, a `call` routine, a gate target — or a
// declaration on that panel that will not parse.
//
// Typed rather than formatted, because the sentence names the panel and the
// reference, and whether a caller may READ that sentence is a question the
// resolver cannot answer: on the authoring paths the caller wrote the document
// and sees all of it, but on the publish and check paths the caller may be a
// Page owner who is not entitled to one of its panels, and the panel this
// error is about may be exactly that one. Carrying the panel and its owner as
// fields lets the caller decide with canSeePanel; formatting them into a
// string decided for it.
type pageReferenceError struct {
	// PanelID and Owner identify the panel the reference belongs to; Owner is
	// the declared "crew/<slug>", which is the panel's ACL.
	PanelID string
	Owner   string
	// Message is the full sentence, for a caller entitled to it.
	Message string
}

func (e *pageReferenceError) Error() string { return e.Message }

func newPageReferenceError(p *pages.PanelSpec, format string, args ...any) error {
	return &pageReferenceError{PanelID: p.ID, Owner: p.Owner, Message: fmt.Sprintf(format, args...)}
}

// replyResolution writes the reply for a resolver's error the way the
// authoring paths always have: a reference problem is a 400 carrying its
// sentence, a shape problem goes through writeSpecError, and anything else is
// a storage failure.
func (h *PageHandler) replyResolution(w http.ResponseWriter, what string, err error) {
	var ref *pageReferenceError
	var ve *pages.ValidationError
	switch {
	case errors.As(err, &ref):
		replyError(w, http.StatusBadRequest, ref.Message)
	case errors.As(err, &ve):
		writeSpecError(w, err)
	default:
		replyInternalError(w, h.logger, what, err)
	}
}

// resolveReferences is the second half of the authoring gate: every declared
// owner and producer must EXIST. Cheap, synchronous, no render run.
//
// A `script` or `webhook` producer resolves to nothing by design — there is no
// table of scripts, and inventing one would be the datasource a page is not
// allowed to have. Their authority is checked at push time instead
// (pages_data.go).
//
// This is the authoring-path shape: it writes the reply. The candidate paths
// call resolvePanelReferences directly, because whether the sentence may be
// shown to that caller is their decision.
func (h *PageHandler) resolveReferences(w http.ResponseWriter, r *http.Request, wsID string, doc *pages.Document) (map[string]resolvedPanel, bool) {
	out, err := h.resolvePanelReferences(r.Context(), wsID, doc)
	if err != nil {
		h.replyResolution(w, "resolve panel references", err)
		return nil, false
	}
	return out, true
}

// resolvePanelReferences is resolveReferences without the reply. A reference
// that does not resolve comes back as *pageReferenceError; only a real query
// failure is anything else.
func (h *PageHandler) resolvePanelReferences(ctx context.Context, wsID string, doc *pages.Document) (map[string]resolvedPanel, error) {
	out := make(map[string]resolvedPanel, len(doc.Spec.Panels))
	for i := range doc.Spec.Panels {
		p := &doc.Spec.Panels[i]
		crewSlug, err := p.OwnerCrewSlug()
		if err != nil {
			return nil, newPageReferenceError(p, "panel %q: %v", p.ID, err)
		}
		var crewID string
		err = h.pageAuthReader(ctx).QueryRowContext(ctx,
			`SELECT id FROM crews WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, wsID, crewSlug).Scan(&crewID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, newPageReferenceError(p,
				"panel %q is owned by crew/%s, which does not exist in this workspace — "+
					"the owner is the panel's ACL, so it cannot be a name nobody answers to", p.ID, crewSlug)
		}
		if err != nil {
			return nil, fmt.Errorf("resolve panel owner crew: %w", err)
		}

		kind, ref, err := p.ProducerParts()
		if err != nil {
			return nil, newPageReferenceError(p, "panel %q: %v", p.ID, err)
		}
		switch kind {
		case pages.ProducerRoutine:
			var one int
			err := h.pageAuthReader(ctx).QueryRowContext(ctx,
				`SELECT 1 FROM pipelines WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, wsID, ref).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, newPageReferenceError(p,
					"panel %q names routine/%s as its producer, and no such routine exists here", p.ID, ref)
			}
			if err != nil {
				return nil, fmt.Errorf("resolve panel producer routine: %w", err)
			}
		case pages.ProducerAgent:
			var one int
			err := h.pageAuthReader(ctx).QueryRowContext(ctx,
				`SELECT 1 FROM agents WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL`, wsID, ref).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, newPageReferenceError(p,
					"panel %q names agent/%s as its producer, and no such agent exists here", p.ID, ref)
			}
			if err != nil {
				return nil, fmt.Errorf("resolve panel producer agent: %w", err)
			}
		}
		out[p.ID] = resolvedPanel{OwnerCrewID: crewID, Kind: string(kind), Ref: ref}
	}
	// The same gate applied to the routines a `call` action names — see
	// resolveActionRoutinesIn in pages_actions.go for why a button that
	// resolves only at click time is the worse half of this failure.
	if err := h.resolveActionRoutinesIn(ctx, wsID, doc); err != nil {
		return nil, err
	}
	return out, nil
}

// ── Writing panels ─────────────────────────────────────────────────────────

// designator is the human naming this panel's producer, "" when no human does
// (an agent-authored write). An agent producer designation the page's owner
// did not make is retired as it lands (migration 20261109152536); the
// handlers that can say so refuse it first (refuseUndelegatedAgentProducers).
func insertPanel(ctx context.Context, tx *sql.Tx, pageID string, spec *pages.PanelSpec, res resolvedPanel, now, designator string) error {
	sla, err := spec.SLADuration()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO page_panels (id, page_id, panel_id, schema, title, owner_crew_id,
		                         producer_kind, producer_ref, sla_seconds, span, config_json,
		                         created_at, updated_at, producer_designated_by_user_id)
		VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, '{}', ?, ?, NULLIF(?, ''))`,
		generateCUID(), pageID, spec.ID, string(spec.Schema), spec.Title, res.OwnerCrewID,
		res.Kind, res.Ref, int(sla.Seconds()), spec.Span, now, now, designator)
	return err
}

// reconcilePanels brings page_panels in line with the new spec: update what
// survived, insert what is new, delete what the spec dropped.
//
// A surviving panel is UPDATED rather than replaced so its payload ring
// survives the edit (page_panel_data cascades from page_panels).
//
// A producer that changes is designated anew by designator, with a clean
// retirement marker; a producer that stays keeps its designator and marker, so
// an edit that leaves it alone is neither a re-designation nor a revival.
func reconcilePanels(ctx context.Context, tx *sql.Tx, pageID string, doc *pages.Document, resolved map[string]resolvedPanel, now, designator string) error {
	rows, err := tx.QueryContext(ctx, `SELECT panel_id FROM page_panels WHERE page_id = ?`, pageID)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		existing[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	wanted := map[string]bool{}
	for i := range doc.Spec.Panels {
		spec := &doc.Spec.Panels[i]
		wanted[spec.ID] = true
		res := resolved[spec.ID]
		sla, err := spec.SLADuration()
		if err != nil {
			return err
		}
		if existing[spec.ID] {
			if _, err := tx.ExecContext(ctx, `
				UPDATE page_panels
				   SET schema = ?, title = NULLIF(?, ''), owner_crew_id = ?,
				       producer_designated_by_user_id = CASE WHEN producer_kind IS NOT ? OR producer_ref IS NOT ?
				                                             THEN NULLIF(?, '') ELSE producer_designated_by_user_id END,
				       producer_retired_at = CASE WHEN producer_kind IS NOT ? OR producer_ref IS NOT ?
				                                  THEN NULL ELSE producer_retired_at END,
				       producer_kind = ?, producer_ref = ?, sla_seconds = ?, span = ?, updated_at = ?
				 WHERE page_id = ? AND panel_id = ?`,
				string(spec.Schema), spec.Title, res.OwnerCrewID,
				res.Kind, res.Ref, designator, res.Kind, res.Ref,
				res.Kind, res.Ref,
				int(sla.Seconds()), spec.Span, now, pageID, spec.ID); err != nil {
				return err
			}
			continue
		}
		if err := insertPanel(ctx, tx, pageID, spec, res, now, designator); err != nil {
			return err
		}
	}
	for id := range existing {
		if wanted[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM page_panels WHERE page_id = ? AND panel_id = ?`, pageID, id); err != nil {
			return err
		}
	}
	return nil
}

func insertPageVersion(ctx context.Context, tx *sql.Tx, pageID string, seq int64, specJSON, userID, now string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO page_versions (page_id, seq, spec_json, author_user_id, created_at)
		VALUES (?, ?, ?, ?, ?)`, pageID, seq, specJSON, userID, now)
	return err
}

// pageEmbedWire carries the one field an embed.v1 panel needs from the server
// and deliberately nothing else: no sandbox attribute, no geometry, no allow
// list. Every one of those is the client's to decide from a constant, because
// a value on the wire is a value something upstream could be persuaded to
// change (§3.1).
type pageEmbedWire struct {
	URL string `json:"url"`
}
