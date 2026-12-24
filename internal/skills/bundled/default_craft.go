package bundled

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/skills"
)

// DefaultAgentSkills are the first-party Crewship playbooks every new agent
// starts with (PRD chat v5, R10). Crewship Craft routes Sheet, Word,
// artifact and routine requests and points to the other playbooks by name, so an
// agent can act on the chat composer's "Create a routine" and artifact
// requests without a manual install. Order is the order they are bound.
var DefaultAgentSkills = []string{"crewship-craft", "crewship-artifacts", "routine-author", "crewship-excel"}

// AssignDefaultCraftSkill attaches the default Crewship playbooks
// (DefaultAgentSkills) in the same transaction as agent creation. Existing
// agents keep their chosen bindings; those from before the playbooks were a
// default got Crewship Craft once, from the migration
// craft_skill_for_existing_agents. The name is kept for its callers.
//
// Crewship Craft must be the bundled skill. The playbooks it points to
// are optional: when a workspace already holds a same-named skill from
// another source, that one is not attached and agent creation goes on.
func AssignDefaultCraftSkill(ctx context.Context, tx *sql.Tx, agentID string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	for i, slug := range DefaultAgentSkills {
		skillID, err := ensureDefaultSkill(ctx, tx, slug, now)
		if errors.Is(err, errDefaultSkillNotBundled) && i > 0 {
			continue
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at)
			VALUES ('as_' || lower(hex(randomblob(12))), ?, ?, 1, ?)
			ON CONFLICT(agent_id, skill_id) DO NOTHING`,
			agentID, skillID, now); err != nil {
			return err
		}
	}
	return nil
}

// errDefaultSkillNotBundled: the catalogue entry with a default skill's slug
// did not come from the bundled set.
var errDefaultSkillNotBundled = errors.New("default skill is not the bundled one")

// ensureDefaultSkill returns the catalogue id of a bundled Crewship skill,
// seeding that one entry inside tx when the catalogue installer has not run
// yet (some entry points run against a freshly migrated database).
func ensureDefaultSkill(ctx context.Context, tx *sql.Tx, slug, now string) (string, error) {
	const vendor = "crewship"
	lookup := func() (id, source string, err error) {
		err = tx.QueryRowContext(ctx, "SELECT id, source FROM skills WHERE vendor = ? AND slug = ?", vendor, slug).Scan(&id, &source)
		return
	}
	skillID, source, err := lookup()
	if errors.Is(err, sql.ErrNoRows) {
		body, readErr := bundledFS.ReadFile(vendor + "/" + slug + "/SKILL.md")
		if readErr != nil {
			return "", readErr
		}
		parsed, parseErr := skills.ParseSKILLMD(string(body))
		if parseErr != nil {
			return "", parseErr
		}
		if err := upsert(ctx, tx, parsed, vendor, slug, vendors[vendor], manifests[vendor+"/"+slug], now); err != nil {
			return "", err
		}
		skillID, source, err = lookup()
	}
	if err != nil {
		return "", fmt.Errorf("look up default skill %s: %w", slug, err)
	}
	if source != "BUNDLED" {
		return "", fmt.Errorf("default skill %s has unexpected source %q: %w", slug, source, errDefaultSkillNotBundled)
	}
	return skillID, nil
}
