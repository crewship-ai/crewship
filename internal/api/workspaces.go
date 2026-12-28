package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/license"
	"github.com/crewship-ai/crewship/internal/mailer"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
	wshub "github.com/crewship-ai/crewship/internal/ws"
)

// validLanguages maps language name → true for validation.
// Must stay in sync with lib/languages.ts on the frontend.
var validLanguages = map[string]bool{
	"Afrikaans": true, "Arabic": true, "Bulgarian": true, "Bengali": true,
	"Catalan": true, "Czech": true, "Danish": true, "German": true,
	"Greek": true, "English": true, "English (US)": true, "English (Canada)": true,
	"English (Australia)": true, "English (New Zealand)": true, "English (India)": true, "English (South Africa)": true,
	"English (Ireland)": true, "Spanish": true, "Spanish (Mexico)": true, "Spanish (Argentina)": true,
	"Spanish (Colombia)": true, "Spanish (Chile)": true, "Estonian": true, "Persian": true,
	"Finnish": true, "French": true, "French (Canada)": true, "French (Belgium)": true,
	"Hebrew": true, "Hindi": true, "Croatian": true, "Hungarian": true,
	"Indonesian": true, "Italian": true, "Japanese": true, "Korean": true,
	"Lithuanian": true, "Latvian": true, "Malay": true, "Norwegian": true,
	"Dutch": true, "Polish": true, "Portuguese": true, "Portuguese (Brazil)": true,
	"Romanian": true, "Russian": true, "Slovak": true, "Slovenian": true,
	"Serbian": true, "Swedish": true, "Swahili": true, "Tamil": true,
	"Thai": true, "Turkish": true, "Ukrainian": true, "Urdu": true,
	"Vietnamese": true, "Chinese": true, "Chinese (Traditional)": true, "Filipino": true,
	"Amharic": true, "Punjabi": true, "Marathi": true, "Telugu": true,
	"Gujarati": true, "Kannada": true, "Malayalam": true, "Nepali": true,
	"Burmese": true, "Khmer": true, "Lao": true, "Sinhala": true,
	"Hausa": true, "Yoruba": true, "Igbo": true, "Zulu": true,
	"Xhosa": true, "Kazakh": true, "Uzbek": true, "Azerbaijani": true,
	"Georgian": true, "Armenian": true, "Icelandic": true, "Maltese": true,
	"Albanian": true, "Macedonian": true, "Belarusian": true, "Mongolian": true,
	"Cantonese": true, "Javanese": true, "Sundanese": true, "Pashto": true,
	"Kurdish": true, "Somali": true, "Oromo": true, "Tigrinya": true,
	"Odia": true, "Assamese": true, "Maithili": true, "Sindhi": true,
	"Bhojpuri": true, "Welsh": true, "Irish": true, "Scottish Gaelic": true,
	"Basque": true, "Galician": true, "Luxembourgish": true, "Faroese": true,
	"Kinyarwanda": true, "Shona": true, "Wolof": true, "Lingala": true,
	"Malagasy": true, "Kyrgyz": true, "Tajik": true, "Turkmen": true,
	"Esperanto": true, "Latin": true,
}

// languageCodeToName maps ISO codes to language names for CLI convenience.
var languageCodeToName = map[string]string{
	"af": "Afrikaans", "ar": "Arabic", "bg": "Bulgarian",
	"bn": "Bengali", "ca": "Catalan", "cs": "Czech",
	"da": "Danish", "de": "German", "el": "Greek",
	"en": "English", "en-US": "English (US)", "en-CA": "English (Canada)",
	"en-AU": "English (Australia)", "en-NZ": "English (New Zealand)", "en-IN": "English (India)",
	"en-ZA": "English (South Africa)", "en-IE": "English (Ireland)", "es": "Spanish",
	"es-MX": "Spanish (Mexico)", "es-AR": "Spanish (Argentina)", "es-CO": "Spanish (Colombia)",
	"es-CL": "Spanish (Chile)", "et": "Estonian", "fa": "Persian",
	"fi": "Finnish", "fr": "French", "fr-CA": "French (Canada)",
	"fr-BE": "French (Belgium)", "he": "Hebrew", "hi": "Hindi",
	"hr": "Croatian", "hu": "Hungarian", "id": "Indonesian",
	"it": "Italian", "ja": "Japanese", "ko": "Korean",
	"lt": "Lithuanian", "lv": "Latvian", "ms": "Malay",
	"nb": "Norwegian", "nl": "Dutch", "pl": "Polish",
	"pt": "Portuguese", "pt-BR": "Portuguese (Brazil)", "ro": "Romanian",
	"ru": "Russian", "sk": "Slovak", "sl": "Slovenian",
	"sr": "Serbian", "sv": "Swedish", "sw": "Swahili",
	"ta": "Tamil", "th": "Thai", "tr": "Turkish",
	"uk": "Ukrainian", "ur": "Urdu", "vi": "Vietnamese",
	"zh": "Chinese", "zh-TW": "Chinese (Traditional)", "fil": "Filipino",
	"am": "Amharic", "pa": "Punjabi", "mr": "Marathi",
	"te": "Telugu", "gu": "Gujarati", "kn": "Kannada",
	"ml": "Malayalam", "ne": "Nepali", "my": "Burmese",
	"km": "Khmer", "lo": "Lao", "si": "Sinhala",
	"ha": "Hausa", "yo": "Yoruba", "ig": "Igbo",
	"zu": "Zulu", "xh": "Xhosa", "kk": "Kazakh",
	"uz": "Uzbek", "az": "Azerbaijani", "ka": "Georgian",
	"hy": "Armenian", "is": "Icelandic", "mt": "Maltese",
	"sq": "Albanian", "mk": "Macedonian", "be": "Belarusian",
	"mn": "Mongolian", "yue": "Cantonese", "jv": "Javanese",
	"su": "Sundanese", "ps": "Pashto", "ku": "Kurdish",
	"so": "Somali", "om": "Oromo", "ti": "Tigrinya",
	"or": "Odia", "as": "Assamese", "mai": "Maithili",
	"sd": "Sindhi", "bho": "Bhojpuri", "cy": "Welsh",
	"ga": "Irish", "gd": "Scottish Gaelic", "eu": "Basque",
	"gl": "Galician", "lb": "Luxembourgish", "fo": "Faroese",
	"rw": "Kinyarwanda", "sn": "Shona", "wo": "Wolof",
	"ln": "Lingala", "mg": "Malagasy", "ky": "Kyrgyz",
	"tg": "Tajik", "tk": "Turkmen", "eo": "Esperanto",
	"la": "Latin",
}

// resolveLanguage validates a language value. Accepts either a name ("Czech")
// or an ISO code ("cs") and returns the canonical name, or an error.

func resolveLanguage(val string) (string, error) {
	if validLanguages[val] {
		return val, nil
	}
	if name, ok := languageCodeToName[val]; ok {
		return name, nil
	}
	return "", fmt.Errorf("invalid language %q — use a name (e.g. Czech) or ISO code (e.g. cs)", val)
}

// WorkspaceHandler provides CRUD endpoints for workspaces and their membership/invitation management.

type WorkspaceHandler struct {
	db      *sql.DB
	logger  *slog.Logger
	license *license.License
	hub     *wshub.Hub
	// journal records the pages owner-transfer audit trail (§7.1 rule 1b)
	// that RemoveMember triggers when the departing member owns a page.
	// nil is safe: transferDepartingUserPages falls back to a no-op
	// emitter on its own, matching every other SetJournal in this package.
	journal           journal.Emitter
	invitationJournal journal.Emitter
	mail              mailer.Mailer // sends invitations; nil or unconfigured: an instance administrator approves them
	policyJournal     journal.Emitter
	// storageRoot keeps uploaded workspace logos (#3005); the router's
	// storagePath, set by SetStorageRoot.
	storageRoot        string
	restrictedWorkflow func() *restrictedworkflow.Service
	// presence (#5166) loses a person's Docs presence when their membership
	// or role changes, and every presence of a deleted workspace.
	presence *documentPresenceHub
	// sessions and streams disconnect a Guest whose account ended with the
	// removal of their last membership (announceGuestAccountEnded).
	sessions sessions.Store
	streams  *auth.StreamCredentials
}

// NewWorkspaceHandler creates a WorkspaceHandler with the given database and logger.

func NewWorkspaceHandler(db *sql.DB, logger *slog.Logger) *WorkspaceHandler {
	return &WorkspaceHandler{db: db, logger: logger}
}

// SetLicense attaches the license for enforcing workspace member limits.
func (h *WorkspaceHandler) SetLicense(lic *license.License) { h.license = lic }

// SetHub attaches the WebSocket hub so mutations (currently workspace
// deletion) broadcast realtime events to connected clients.
func (h *WorkspaceHandler) SetHub(hub *wshub.Hub) { h.hub = hub }

// SetJournal wires a journal emitter so RemoveMember's page-owner transfer
// (§7.1 rule 1b) lands in the real Crew Journal once the router has resolved
// one. A nil argument is fine — see the journal field comment.
func (h *WorkspaceHandler) SetJournal(j journal.Emitter) {
	h.journal = j
	h.invitationJournal = j
	h.policyJournal = j
}

// workspaceCounts is the nested `_count` object the settings UI reads
// (settings-layout.tsx: org._count.{crews,agents,members}). Always
// emitted — the FE relies on it for the General-tab usage numbers.
type workspaceCounts struct {
	Crews   int `json:"crews"`
	Agents  int `json:"agents"`
	Members int `json:"members"`
}

// personalOwnerSQL names whose personal account a workspace is: the member
// who has been its OWNER longest — the person sign-up made it for, even after
// someone else (an instance admin, say) joins it as an owner too. NULL for a
// team workspace. Expects the workspace aliased as w.
const personalOwnerSQL = `CASE WHEN w.kind = 'personal' THEN (SELECT po.user_id FROM workspace_members po
	WHERE po.workspace_id = w.id AND po.role = 'OWNER' ORDER BY po.created_at, po.id LIMIT 1) END`

type workspaceResponse struct {
	pagesThemeJSON string
	PagesTheme     json.RawMessage `json:"pages_theme"`
	// AppearanceDefault is the workspace default look (WSD-01); `{}` for none.
	appearanceDefaultJSON string
	AppearanceDefault     json.RawMessage `json:"appearance_default"`
	ID                    string          `json:"id"`
	Name                  string          `json:"name"`
	Slug                  string          `json:"slug"`
	// Kind is "team" or "personal": a personal one was made at sign-up for
	// its owner alone, and the switcher shows it as their personal account.
	Kind string `json:"kind"`
	// PersonalOwnerID is whose personal account it is (kind "personal" only).
	PersonalOwnerID   *string `json:"personal_owner_id,omitempty"`
	LogoURL           *string `json:"logo_url"`
	PreferredLanguage *string `json:"preferred_language"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
	CurrentUserRole   *string `json:"currentUserRole,omitempty"`
	// CurrentUserCapabilities (#1034) — the caller's resolved per-membership
	// capability grants (v109), sorted. The frontend ability layer reads
	// these so UI can gate on capability (e.g. show Rotate for a MANAGER
	// holding credential.rotate) instead of role alone. Resolution matches
	// the runtime gate exactly (resolveCapabilitiesFromRow), so the UI can
	// never promise an action the backend would 403.
	CurrentUserCapabilities []string `json:"currentUserCapabilities,omitempty"`
	// AllowPrivilegedCredentials (#1032) — explicit opt-in to load
	// credentials into a --privileged crew's sidecar CredStore despite the
	// collapsed UID 1001/1002 isolation boundary. false (default): the
	// agent-config resolver fails closed and omits credentials for a
	// privileged crew.
	AllowPrivilegedCredentials bool `json:"allow_privileged_credentials"`
	// RunRetentionDays (#1407) is the per-workspace override for the
	// pipeline_runs retention sweep window in days. nil means "use
	// pipeline.DefaultRunRetentionDays (90)".
	RunRetentionDays *int `json:"run_retention_days"`
	// CredentialAuditRetentionDays / AuditLogRetentionDays (#1887) are the
	// per-workspace overrides for the two audit sweeps. nil means "use the
	// product default" — 90 days for credential_audit, unlimited for
	// audit_logs. An explicit 0 means "keep forever", which is why these are
	// pointers: nil and 0 are different answers here. See
	// internal/api/audit_retention.go.
	CredentialAuditRetentionDays *int `json:"credential_audit_retention_days"`
	AuditLogRetentionDays        *int `json:"audit_log_retention_days"`
	// ApprovalsRetentionDays (#2233) is the per-workspace override for the
	// approvals_queue retention sweep window in days. nil means "use
	// harbormaster.DefaultApprovalsRetentionDays (90)"; an explicit 0 means
	// keep forever, same as the audit pair above — see
	// internal/harbormaster/retention.go.
	ApprovalsRetentionDays *int `json:"approvals_retention_days"`
	// GuestRoutineMaxRunMinutes is the hard limit (1-240, default 30) for one
	// Guest-published routine run, fixed when the run is accepted.
	GuestRoutineMaxRunMinutes int `json:"guest_routine_max_run_minutes"`
	// Nested `_count` is the canonical shape the frontend consumes
	// (#866.1). The flat `_count_*` keys are retained one release for
	// back-compat with any older client and should be removed after.
	Count       *workspaceCounts `json:"_count,omitempty"`
	CrewCount   int              `json:"_count_crews,omitempty"`
	AgentCount  int              `json:"_count_agents,omitempty"`
	MemberCount int              `json:"_count_members,omitempty"`
}

// fillNestedCount mirrors the flat scan targets into the nested `_count`
// object so both shapes stay in lockstep no matter which query path
// populated the row.
func (ws *workspaceResponse) fillNestedCount() {
	ws.AppearanceDefault = json.RawMessage(ws.appearanceDefaultJSON)
	if validateWorkspaceAppearanceDefault(ws.AppearanceDefault) != nil {
		ws.AppearanceDefault = json.RawMessage(`{}`)
	}
	ws.PagesTheme = json.RawMessage(ws.pagesThemeJSON)
	if validateWorkspacePagesTheme(ws.PagesTheme) != nil {
		ws.PagesTheme = json.RawMessage(`{}`)
	}
	ws.Count = &workspaceCounts{
		Crews:   ws.CrewCount,
		Agents:  ws.AgentCount,
		Members: ws.MemberCount,
	}
}

// List returns all workspaces the authenticated user belongs to.
// GET /api/v1/workspaces

func (h *WorkspaceHandler) List(w http.ResponseWriter, r *http.Request) {
	if h.restrictedWorkspaceDirectory(w, r) {
		return
	}
	user := UserFromContext(r.Context())
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	rows, err := h.db.QueryContext(r.Context(), `
		SELECT w.id, w.name, w.slug, w.kind, `+personalOwnerSQL+`, w.logo_url, w.preferred_language, w.created_at, w.updated_at,
			wm.role, wm.capabilities, w.allow_privileged_credentials,
			w.run_retention_days, w.credential_audit_retention_days, w.audit_log_retention_days,
			w.approvals_retention_days, w.guest_routine_max_run_minutes, w.pages_theme, w.appearance_default,
			(SELECT COUNT(*) FROM crews WHERE workspace_id = w.id AND deleted_at IS NULL) AS crew_count,
			(SELECT COUNT(*) FROM agents WHERE workspace_id = w.id AND deleted_at IS NULL) AS agent_count,
			(SELECT COUNT(*) FROM workspace_members WHERE workspace_id = w.id) AS member_count
		FROM workspaces w
		JOIN workspace_members wm ON wm.workspace_id = w.id AND wm.user_id = ?
		WHERE w.deleted_at IS NULL
		ORDER BY w.created_at DESC
	`, user.ID)
	if err != nil {
		replyInternalError(w, h.logger, "list workspaces", err)
		return
	}
	defer rows.Close()

	var result []workspaceResponse
	for rows.Next() {
		var ws workspaceResponse
		var capsJSON sql.NullString
		if err := rows.Scan(&ws.ID, &ws.Name, &ws.Slug, &ws.Kind, &ws.PersonalOwnerID, &ws.LogoURL, &ws.PreferredLanguage,
			&ws.CreatedAt, &ws.UpdatedAt, &ws.CurrentUserRole, &capsJSON, &ws.AllowPrivilegedCredentials,
			&ws.RunRetentionDays, &ws.CredentialAuditRetentionDays, &ws.AuditLogRetentionDays,
			&ws.ApprovalsRetentionDays, &ws.GuestRoutineMaxRunMinutes, &ws.pagesThemeJSON, &ws.appearanceDefaultJSON,
			&ws.CrewCount, &ws.AgentCount, &ws.MemberCount); err != nil {
			replyInternalError(w, h.logger, "scan workspace", err)
			return
		}
		role := ""
		if ws.CurrentUserRole != nil {
			role = *ws.CurrentUserRole
		}
		ws.CurrentUserCapabilities = capsAsSortedSlice(resolveCapabilitiesFromRow(capsJSON, role))
		ws.fillNestedCount()
		result = append(result, ws)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (workspaces)", err)
		return
	}

	if result == nil {
		result = []workspaceResponse{}
	}

	w.Header().Set("X-Workspace-Directory-Complete", "true")
	writeJSON(w, http.StatusOK, result)
}

func (h *WorkspaceHandler) Get(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	var ws workspaceResponse
	err := h.db.QueryRowContext(r.Context(), `
		SELECT w.id, w.name, w.slug, w.kind, `+personalOwnerSQL+`, w.logo_url, w.preferred_language, w.created_at, w.updated_at,
			w.allow_privileged_credentials,
			w.run_retention_days, w.credential_audit_retention_days, w.audit_log_retention_days,
			w.approvals_retention_days, w.guest_routine_max_run_minutes, w.pages_theme, w.appearance_default,
			(SELECT COUNT(*) FROM crews WHERE workspace_id = w.id AND deleted_at IS NULL) AS crew_count,
			(SELECT COUNT(*) FROM agents WHERE workspace_id = w.id AND deleted_at IS NULL) AS agent_count,
			(SELECT COUNT(*) FROM workspace_members WHERE workspace_id = w.id) AS member_count
		FROM workspaces w
		WHERE w.id = ? AND w.deleted_at IS NULL
	`, workspaceID).Scan(&ws.ID, &ws.Name, &ws.Slug, &ws.Kind, &ws.PersonalOwnerID, &ws.LogoURL, &ws.PreferredLanguage,
		&ws.CreatedAt, &ws.UpdatedAt, &ws.AllowPrivilegedCredentials,
		&ws.RunRetentionDays, &ws.CredentialAuditRetentionDays, &ws.AuditLogRetentionDays,
		&ws.ApprovalsRetentionDays, &ws.GuestRoutineMaxRunMinutes, &ws.pagesThemeJSON, &ws.appearanceDefaultJSON,
		&ws.CrewCount, &ws.AgentCount, &ws.MemberCount)
	if err != nil {
		if err == sql.ErrNoRows {
			replyError(w, http.StatusNotFound, "Workspace not found")
			return
		}
		replyInternalError(w, h.logger, "get workspace", err)
		return
	}
	ws.CurrentUserRole = &role
	// Same capability surface as List — cached lookup (30 s TTL) keeps this
	// off the hot path. A missing membership row (shouldn't happen behind
	// RequireWorkspace) simply omits the field rather than failing the read.
	if user := UserFromContext(r.Context()); user != nil {
		if caps, _, ok := CapabilitiesForMember(r.Context(), h.db, workspaceID, user.ID); ok {
			ws.CurrentUserCapabilities = capsAsSortedSlice(caps)
		}
	}
	ws.fillNestedCount()

	writeJSON(w, http.StatusOK, ws)
}
