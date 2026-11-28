package bundled

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/skills"
)

// AssignDefaultCraftSkill attaches the built-in playbook in the same
// transaction as agent creation. Existing agents keep their chosen bindings.
func AssignDefaultCraftSkill(ctx context.Context, tx *sql.Tx, agentID string) error {
	const vendor, slug = "crewship", "crewship-craft"
	lookup := func() (id, source string, err error) {
		err = tx.QueryRowContext(ctx, "SELECT id, source FROM skills WHERE vendor = ? AND slug = ?", vendor, slug).Scan(&id, &source)
		return
	}
	skillID, source, err := lookup()
	if errors.Is(err, sql.ErrNoRows) {
		// Some entry points run against a freshly migrated database before
		// the catalogue installer has run. Seed this one entry transactionally.
		body, readErr := bundledFS.ReadFile(vendor + "/" + slug + "/SKILL.md")
		if readErr != nil {
			return readErr
		}
		parsed, parseErr := skills.ParseSKILLMD(string(body))
		if parseErr != nil {
			return parseErr
		}
		now := time.Now().UTC().Format(time.RFC3339)
		if err := upsert(ctx, tx, parsed, vendor, slug, vendors[vendor], manifests[vendor+"/"+slug], now); err != nil {
			return err
		}
		skillID, source, err = lookup()
	}
	if err != nil {
		return fmt.Errorf("look up default Craft skill: %w", err)
	}
	if source != "BUNDLED" {
		return fmt.Errorf("default Craft skill has unexpected source %q", source)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at)
		VALUES ('as_' || lower(hex(randomblob(12))), ?, ?, 1, ?)
		ON CONFLICT(agent_id, skill_id) DO NOTHING`,
		agentID, skillID, time.Now().UTC().Format(time.RFC3339))
	return err
}
