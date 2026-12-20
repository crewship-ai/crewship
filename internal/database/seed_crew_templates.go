package database

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CrewTemplateAgent defines an agent within a crew template.
type CrewTemplateAgent struct {
	Name         string   `json:"name"          yaml:"name"`
	Slug         string   `json:"slug"          yaml:"slug"`
	RoleTitle    string   `json:"role_title"    yaml:"role_title"`
	AgentRole    string   `json:"agent_role"    yaml:"agent_role"`
	CLIAdapter   string   `json:"cli_adapter"   yaml:"cli_adapter"`
	LLMProvider  string   `json:"llm_provider"  yaml:"llm_provider"`
	LLMModel     string   `json:"llm_model"     yaml:"llm_model"`
	ToolProfile  string   `json:"tool_profile"  yaml:"tool_profile"`
	SystemPrompt string   `json:"system_prompt" yaml:"system_prompt"`
	Skills       []string `json:"skills,omitempty" yaml:"skills,omitempty"`
}

// builtinCrewTemplateDoc is the on-disk shape of a builtin crew
// template YAML file under builtin/crew-templates/. Each file
// produces one row in the crew_templates table (with is_builtin=1).
type builtinCrewTemplateDoc struct {
	Name        string              `yaml:"name"`
	Slug        string              `yaml:"slug"`
	Description string              `yaml:"description"`
	Icon        string              `yaml:"icon"`
	Color       string              `yaml:"color"`
	Category    string              `yaml:"category"`
	Agents      []CrewTemplateAgent `yaml:"agents"`
}

//go:embed builtin/crew-templates/*.yaml
var builtinCrewTemplateFS embed.FS

// loadBuiltinCrewTemplates parses every YAML file under the embedded
// builtin/crew-templates/ directory into one builtinCrewTemplateDoc
// per file. Same pattern as loadBuiltinWorkflowTemplates — embed.FS
// at build time, deterministic lexicographic order, fatal on parse
// failure since the files ship with the binary.
//
// Migrated from a Go struct literal (formerly ~380 lines of
// builtinCrewTemplates) to per-template YAML files in iter F2-5 so
// the catalogue is editable without a code change and visible to
// anyone browsing the repo without parsing Go syntax. The on-disk
// crew_templates row shape, is_builtin=1 marker, and update-or-
// insert behaviour are unchanged — a migrated template is
// byte-identical to its pre-migration form once SeedBuiltinCrewTemplates
// runs.
func loadBuiltinCrewTemplates() ([]builtinCrewTemplateDoc, error) {
	return loadCrewTemplatesFromFS(builtinCrewTemplateFS, "builtin/crew-templates")
}

// loadCrewTemplatesFromFS is the FS-injectable core that
// loadBuiltinCrewTemplates wraps around embed.FS. Pulled out so
// edge-case unit tests can feed adversarial fixtures via
// testing/fstest.MapFS without polluting the production
// builtin/crew-templates/ dir.
func loadCrewTemplatesFromFS(fsys fs.FS, dir string) ([]builtinCrewTemplateDoc, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("read embedded builtin crew-templates dir: %w", err)
	}
	out := make([]builtinCrewTemplateDoc, 0, len(entries))
	seenSlugs := make(map[string]string, len(entries)) // slug → originating filename
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		data, err := fs.ReadFile(fsys, dir+"/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("read embedded %s: %w", e.Name(), err)
		}
		var doc builtinCrewTemplateDoc
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse embedded %s: %w", e.Name(), err)
		}
		// Full required-field validation — yaml.Unmarshal happily
		// produces zero values on schema drift; the later
		// SELECT-or-INSERT by slug would silently swallow a
		// template that lost its Name or has a typo in a field.
		if strings.TrimSpace(doc.Slug) == "" {
			return nil, fmt.Errorf("embedded %s: slug is required", e.Name())
		}
		if strings.TrimSpace(doc.Name) == "" {
			return nil, fmt.Errorf("embedded %s: name is required", e.Name())
		}
		if strings.TrimSpace(doc.Description) == "" {
			return nil, fmt.Errorf("embedded %s: description is required", e.Name())
		}
		if strings.TrimSpace(doc.Icon) == "" {
			return nil, fmt.Errorf("embedded %s: icon is required", e.Name())
		}
		if strings.TrimSpace(doc.Color) == "" {
			return nil, fmt.Errorf("embedded %s: color is required", e.Name())
		}
		if strings.TrimSpace(doc.Category) == "" {
			return nil, fmt.Errorf("embedded %s: category is required", e.Name())
		}
		if len(doc.Agents) == 0 {
			return nil, fmt.Errorf("embedded %s: agents is required (zero agents)", e.Name())
		}
		// Duplicate-slug detection: SeedBuiltinCrewTemplates upserts
		// by slug + is_builtin=1, so two YAML files with the same
		// slug would silently collapse to one row.
		if prior, ok := seenSlugs[doc.Slug]; ok {
			return nil, fmt.Errorf("embedded %s: duplicate template slug %q (already in %s)", e.Name(), doc.Slug, prior)
		}
		seenSlugs[doc.Slug] = e.Name()
		out = append(out, doc)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("embedded builtin/crew-templates/: zero templates loaded — the directory must ship at least one .yaml file")
	}
	return out, nil
}

// SeedBuiltinCrewTemplates inserts bundled crew templates and updates existing
// builtin rows so format changes (emoji → lucide, hex → palette ID, agent
// roster tweaks) propagate to dev / prod DBs that ran an earlier seed. Custom
// user templates (is_builtin=0) with conflicting slug are NEVER touched.
//
// Data source: embedded YAML files under builtin/crew-templates/.
// Same lifecycle as SeedBuiltinTemplates (workflow templates) —
// updates first (touches only is_builtin=1), inserts if no row
// existed.
func SeedBuiltinCrewTemplates(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	templates, err := loadBuiltinCrewTemplates()
	if err != nil {
		// Fatal at the database layer rather than letting the caller
		// receive a partially-seeded workspace — the embedded files
		// ship with the binary, so a parse failure is a build-time
		// bug, not a runtime data problem.
		return fmt.Errorf("load builtin crew templates: %w", err)
	}
	for _, bt := range templates {
		agentsJSON, err := json.Marshal(bt.Agents)
		if err != nil {
			return fmt.Errorf("marshal agents for %s: %w", bt.Slug, err)
		}

		now := time.Now().UTC().Format(time.RFC3339)

		// Onboarding status seeds on every dashboard load, and an UPDATE takes
		// the database writer lock even when it changes nothing, so a builtin
		// row that already matches the bundled file is left alone after a read.
		var name, description, icon, color, category, storedAgents sql.NullString
		err = db.QueryRowContext(ctx, `
			SELECT name, description, icon, color, category, agents_json FROM crew_templates
			WHERE slug = ? AND is_builtin = 1 AND workspace_id IS NULL`, bt.Slug).
			Scan(&name, &description, &icon, &color, &category, &storedAgents)
		if err == nil && name.String == bt.Name && description.String == bt.Description && icon.String == bt.Icon &&
			color.String == bt.Color && category.String == bt.Category && storedAgents.String == string(agentsJSON) &&
			name.Valid && description.Valid && icon.Valid && color.Valid && category.Valid && storedAgents.Valid {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			logger.Warn("failed to read builtin crew template", "slug", bt.Slug, "error", err)
		}

		// Try update first — touches only builtin rows; rowsAffected=0 means we
		// need to insert. Avoids ON CONFLICT(slug) which would also update a
		// user-created row that happened to share the slug.
		//
		// `workspace_id IS NULL` is what makes "builtin row" mean the row this
		// seeder owns. is_builtin is a plain column with no CHECK tying it to
		// workspace_id, so a workspace-owned row carrying is_builtin = 1 is
		// expressible, and matching it here would rewrite another tenant's
		// template with the embedded roster — and, because rowsAffected would
		// then be non-zero, skip inserting the genuine builtin entirely. Under
		// the old global UNIQUE(slug) such a row at least excluded the builtin;
		// after #1796 scoped that constraint the two can coexist, so the
		// namespace this statement addresses has to be named explicitly. It is
		// the same namespace idx_crew_templates_global_slug indexes.
		res, err := db.ExecContext(ctx, `
			UPDATE crew_templates
			SET name = ?, description = ?, icon = ?, color = ?,
			    category = ?, agents_json = ?, updated_at = ?
			WHERE slug = ? AND is_builtin = 1 AND workspace_id IS NULL`,
			bt.Name, bt.Description, bt.Icon, bt.Color, bt.Category, string(agentsJSON), now, bt.Slug)
		if err != nil {
			logger.Warn("failed to update builtin crew template", "slug", bt.Slug, "error", err)
			continue
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			continue
		}

		id := generateSeedID("ct")
		if _, err := db.ExecContext(ctx, `
			INSERT OR IGNORE INTO crew_templates (id, name, slug, description, icon, color, category, agents_json, is_builtin, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			id, bt.Name, bt.Slug, bt.Description, bt.Icon, bt.Color, bt.Category, string(agentsJSON), now, now); err != nil {
			logger.Warn("failed to seed crew template", "slug", bt.Slug, "error", err)
		}
	}
	return nil
}

// OnboardingTemplateAgents resolves workspace overrides before the bundled
// roster that SeedBuiltinCrewTemplates will install, without writing either.
func OnboardingTemplateAgents(ctx context.Context, db *sql.DB, workspace, slug string) ([]CrewTemplateAgent, error) {
	var raw string
	err := db.QueryRowContext(ctx, "SELECT agents_json FROM crew_templates WHERE workspace_id=? AND slug=?", workspace, slug).Scan(&raw)
	if err == nil {
		var agents []CrewTemplateAgent
		err = json.Unmarshal([]byte(raw), &agents)
		return agents, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	templates, err := loadBuiltinCrewTemplates()
	if err != nil {
		return nil, err
	}
	for _, tpl := range templates {
		if tpl.Slug == slug {
			return tpl.Agents, nil
		}
	}
	// Preserve older builtins still available in upgraded databases.
	if err := db.QueryRowContext(ctx, "SELECT agents_json FROM crew_templates WHERE is_builtin=1 AND workspace_id IS NULL AND slug=?", slug).Scan(&raw); err != nil {
		return nil, err
	}
	var agents []CrewTemplateAgent
	err = json.Unmarshal([]byte(raw), &agents)
	return agents, err
}
