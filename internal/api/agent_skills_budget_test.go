package api

import (
	"context"
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/skills"
	"github.com/crewship-ai/crewship/internal/skills/bundled"
)

// A new agent's four playbooks are longer together than the prompt may hold.
// Crewship Craft has to be there whole, and the others with a summary and the
// place of their full text; before, Craft was cut after a third and the last
// two were missing.
func TestResolveSkillsBlock_DefaultPlaybooksFit(t *testing.T) {
	db := setupTestDB(t)
	wsID := seedTestWorkspace(t, db, seedTestUser(t, db))
	agentID := seedAgentRow(t, db, "agBudget", wsID, "", "Budget", "budget", "AGENT")
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := bundled.AssignDefaultCraftSkill(context.Background(), tx, agentID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h := covCfgHandler(db)
	block, err := h.resolveSkillsBlock(httptest.NewRequest("GET", "/", nil), nil, agentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(block) > maxSkillsContextChars {
		t.Fatalf("block is %d bytes, limit %d", len(block), maxSkillsContextChars)
	}
	raw, err := fs.ReadFile(bundled.FS(), "crewship/crewship-craft/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	craft, err := skills.ParseSKILLMD(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block, strings.TrimSpace(craft.Content)) {
		t.Fatal("Crewship Craft is not in the prompt whole; shorten its SKILL.md or the summaries")
	}
	t.Logf("skills block: %d bytes, Crewship Craft %d", len(block), len(craft.Content))
	if strings.Contains(block, "(truncated)") {
		t.Fatal("a playbook is cut")
	}
	for _, slug := range bundled.DefaultAgentSkills[1:] {
		raw, err := fs.ReadFile(bundled.FS(), "crewship/"+slug+"/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		whole, err := skills.ParseSKILLMD(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(block, strings.TrimSpace(whole.Content)) && !strings.Contains(block, ".agents/skills/"+slug+"/SKILL.md") {
			t.Errorf("%s is neither there nor says where its text is", slug)
		}
	}
}

// While all skills fit, each has its full text and no summary.
func TestFitSkills(t *testing.T) {
	h := &InternalHandler{logger: newTestLogger()}
	skill := func(slug string, size int) skillPrompt {
		return newSkillPrompt(slug, slug, "CODING", "", "About "+slug+".", strings.Repeat("x", size))
	}
	all := strings.Join(h.fitSkills([]skillPrompt{skill("a", 1000), skill("b", 1000)}, 3000), "")
	if strings.Contains(all, "Only a summary") || strings.Count(all, "x") != 2000 {
		t.Fatalf("both fit: %s", all)
	}
	// The long one is summarised and does not take the place of the ones after it.
	parts := h.fitSkills([]skillPrompt{skill("a", 1000), skill("long", 5000), skill("c", 1000)}, 3000)
	if len(parts) != 3 || !strings.Contains(parts[1], "About long.") || !strings.Contains(parts[1], ".agents/skills/long/SKILL.md") || strings.Count(parts[2], "x") != 1000 {
		t.Fatalf("parts: %q", parts)
	}
	many := make([]skillPrompt, 40)
	for i := range many {
		many[i] = skill("s", 5000)
	}
	if got := len(strings.Join(h.fitSkills(many, 3000), "\n\n")); got > 3000 {
		t.Fatalf("over budget: %d", got)
	}
}
