package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftassets"
	"github.com/crewship-ai/crewship/internal/editororigin"
	"github.com/crewship-ai/crewship/internal/mooring"
)

func nativeCraftHTTPConfig(cfg *config.Config, craft *craftApps, editor *editororigin.Handler) (goapi.CraftNativeHTTPConfig, error) {
	return nativeCraftHTTPConfigWith(cfg, craft, editor, &sheetSessions{})
}

// nativeCraftHTTPConfigWith lets the server keep the session set it must close.
func nativeCraftHTTPConfigWith(cfg *config.Config, craft *craftApps, editor *editororigin.Handler, sessions *sheetSessions) (goapi.CraftNativeHTTPConfig, error) {
	craft = craftAppsOr(cfg, craft)
	out := goapi.CraftNativeHTTPConfig{Enabled: craft.enabled(), Profiles: make(map[string]goapi.CraftNativeDocumentProfile), Policy: craft.policy(), Components: make(map[string]craftapps.Component)}
	for app, c := range craft.components {
		out.Components[app] = c
	}
	// The agent engine is wired whenever documents are; the administrator's
	// agents setting (or the operator's explicit one) admits each task.
	out.AgentsEnabled = out.Enabled
	if out.AgentsEnabled {
		out.AgentApply, out.AgentInspect = nativeCraftAgentEngine(sessions)
		out.SheetComputed = sessions.computed
		out.SheetTrusted = sessions.trusted
		out.SheetRecalculate = sessions.recalculate
	}
	for key, p := range craft.operator {
		if editor == nil || !editor.HasBundle(p.EditorBundle) || editor.IndexURL(p.EditorBundle) != p.EditorURL {
			return goapi.CraftNativeHTTPConfig{}, errors.New("qualified native editor bundle is not served at its exact pin")
		}
		out.Profiles[key] = goapi.CraftNativeDocumentProfile{Application: p.Application, EngineRevision: p.EngineRevision, CLIPath: p.CLIPath, CLISHA256: p.CLISHA256, EditorBundle: p.EditorBundle, EditorURL: p.EditorURL, EditorCode: editor.CodeURL(p.EditorBundle)}
	}
	if err := sheetWorkbookRequired(os.Getenv("CREWSHIP_SHEET_WORKBOOK"), craft.installed); err != nil {
		return goapi.CraftNativeHTTPConfig{}, err
	}
	for app, inst := range craft.installed {
		p, c, err := craft.activate(editor, inst)
		if err != nil {
			craft.logger.Error("installed Craft application cannot run", "application", app, "error", err)
			// The application stays unavailable; the other one still works.
			out.Components[app] = craftapps.Component{Reason: craftapps.ReasonEditorIsolationFailed, Version: inst.Component.Version, Detail: err.Error()}
			continue
		}
		out.Profiles[app], out.Components[app] = p, c
	}
	out.RequireWordCompatibility = craft.requireWordCompatibility
	for _, retained := range craft.retainedWord {
		profile, _, err := craft.activate(editor, retained)
		if err != nil {
			craft.logger.Error("retained WordCraft profile cannot run", "version", retained.Component.Version, "error", err)
			continue
		}
		out.RetainedWordProfiles = append(out.RetainedWordProfiles, profile)
	}
	if craft.installable() && editor != nil {
		out.Install = craft.installer(editor)
		out.AutoInstall = craft.autoInstall()
		if out.AutoInstall && len(craft.earlierWord) > 0 {
			out.InstallEarlierWord = craft.earlierWordInstaller(editor)
			out.EarlierWordDownloads = make(map[goapi.CraftWordIdentity]bool)
			for pin := range craft.earlierWord {
				if p, ok := publishedWord(pin); ok {
					out.EarlierWordDownloads[p.identity()] = true
				}
			}
		}
	}
	out.Enabled = len(out.Profiles) > 0 || len(out.RetainedWordProfiles) > 0 || out.Install != nil
	out.AgentsEnabled = out.Enabled
	if out.AgentsEnabled {
		out.GridCraftMCPReader = sessions.hostedGridCraftManager
		out.GridCraftMCPStructural = sessions.structuralGridCraftManager
		out.SheetEdit = sessions.editor
	}
	if !out.Enabled {
		out.AgentApply, out.AgentInspect = nil, nil
	}
	return out, nil
}

const gridCraftMCPReadPilotSetting = "gridcraft_mcp_read_pilot"
const gridCraftMCPWritePilotSetting = "gridcraft_mcp_write_pilot"

type gridCraftMCPSettingsReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The existing instance-admin settings API can change this selector without
// restarting the server or its sidecars. A present row narrows the pilot to
// its agent and crew; a malformed or oversized present row is off. A missing
// row is off, unless agents in Word and Sheet are on (craftapps.AgentsOpen,
// read through the same reader): then every agent is in (owner decision, 7 Dec
// 2026). Since 16 Dec 2026 that switch is on by default wherever an
// application is trusted, so a missing row admits every agent until an
// administrator turns agents off or a row narrows it.
func gridCraftMCPPilot(db *sql.DB, agents *craftapps.Policy) func(context.Context, string, string) bool {
	if db == nil {
		return nil
	}
	return func(ctx context.Context, agentID, crewID string) bool {
		return gridCraftMCPPilotAllows(ctx, db, agents, gridCraftMCPReadPilotSetting, agentID, crewID)
	}
}

func gridCraftMCPWritePilot(db *sql.DB, agents *craftapps.Policy) func(context.Context, *sql.Tx, string, string) bool {
	return func(ctx context.Context, tx *sql.Tx, agentID, crewID string) bool {
		var reader gridCraftMCPSettingsReader = db
		if tx != nil {
			reader = tx
		}
		return gridCraftMCPPilotAllows(ctx, reader, agents, gridCraftMCPReadPilotSetting, agentID, crewID) &&
			gridCraftMCPPilotAllows(ctx, reader, agents, gridCraftMCPWritePilotSetting, agentID, crewID)
	}
}

func gridCraftMCPPilotAllows(ctx context.Context, db gridCraftMCPSettingsReader, agents *craftapps.Policy, setting, agentID, crewID string) bool {
	// An oversized row reads as NULL, so it stays present (and off) rather
	// than looking missing.
	var stored sql.NullString
	err := db.QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(value AS BLOB))<=1024 THEN value END FROM app_settings WHERE key=?`, setting).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return craftapps.AgentsOpen(ctx, agents, db)
	}
	if err != nil || !stored.Valid {
		return false
	}
	raw := stored.String
	var target struct {
		Agent string `json:"agent_id"`
		Crew  string `json:"crew_id"`
	}
	if json.Unmarshal([]byte(raw), &target) != nil ||
		target.Agent == "" && target.Crew == "" ||
		strings.TrimSpace(target.Agent) != target.Agent || strings.TrimSpace(target.Crew) != target.Crew ||
		target.Agent != "" && !mooring.ValidWireIdentifier(target.Agent) ||
		target.Crew != "" && !mooring.ValidWireIdentifier(target.Crew) {
		return false
	}
	return (target.Agent == "" || target.Agent == agentID) && (target.Crew == "" || target.Crew == crewID)
}

// Only native bundle paths get this additional credentialless gate. Existing
// C1 pins and all other application routes retain their existing policy.
func nativeCraftCredentialGate(cfg *config.Config, craft *craftApps, editor *editororigin.Handler, next http.Handler) http.Handler {
	craft = craftAppsOr(cfg, craft)
	if !craft.enabled() {
		return next
	}
	dedicated := cfg.GridCraft.EditorOrigin != ""
	base := editororigin.SameHostPrefix
	if dedicated {
		base = ""
	}
	prefix := base + editororigin.BundlePrefix
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reuse the serving handler's host predicate, including its established
		// case/port/trailing-dot normalization. Every host spelling that handler
		// can serve gets the same native credential fence; Studio routes do not.
		if dedicated && (editor == nil || !editor.MatchesHost(r.Host)) {
			next.ServeHTTP(w, r)
			return
		}
		// The set grows when an application is installed while running.
		native := false
		if rest, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix); ok {
			digest, _, _ := strings.Cut(rest, "/")
			native = craft.fenced(digest)
		}
		if native && (len(r.Header.Values("Authorization")) > 0 || len(r.Header.Values("X-Craft-Session")) > 0 || len(r.Header.Values("X-Internal-Token")) > 0 || len(r.Header.Values("Cookie")) > 0) {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
			w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			http.Error(w, "native editor requires a credentialless sandboxed frame", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sheetWorkbookRequired is the development and test switch CREWSHIP_SHEET_WORKBOOK=1: it asks for
// workbook Sheets, which only a Sheet package with document_format "workbook" provides (the
// package alone decides in a release). Asked without one, the server does not start.
func sheetWorkbookRequired(value string, installed map[string]*craftassets.Installed) error {
	switch value {
	case "":
		return nil
	case "1":
		if inst := installed["gridcraft"]; inst != nil && inst.Component.DocumentFormat == craftassets.DocumentFormatWorkbook {
			return nil
		}
		return errors.New(`CREWSHIP_SHEET_WORKBOOK=1 needs an installed Sheet package whose manifest names document_format "workbook"; the installed one keeps native documents`)
	}
	return errors.New("CREWSHIP_SHEET_WORKBOOK must be 1 or unset")
}
