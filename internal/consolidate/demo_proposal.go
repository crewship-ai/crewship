package consolidate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
)

// EnsureDemoHandoffProposal stages a fixed handoff lesson backed by two real
// mission transitions. Only the evidence IDs enter the proposed lesson.
func (c *Consolidator) EnsureDemoHandoffProposal(ctx context.Context, workspace, storageRoot string) (string, bool, error) {
	const crewSlug = "engineering"
	var crew string
	err := c.DB.QueryRowContext(ctx, "SELECT id FROM crews WHERE workspace_id=? AND slug=? AND deleted_at IS NULL", workspace, crewSlug).Scan(&crew)
	if errors.Is(err, sql.ErrNoRows) || storageRoot == "" {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	digest := sha256.Sum256([]byte(workspace + "\x00" + crew))
	runID := fmt.Sprintf("demo-handoff-v1-%x", digest[:12])
	lookup := func() (string, error) {
		var id string
		err := c.DB.QueryRowContext(ctx, `SELECT i.id FROM memory_proposals p LEFT JOIN inbox_items i ON i.workspace_id=p.workspace_id AND i.kind=? AND i.source_id=p.id WHERE p.id=? AND p.workspace_id=? AND p.crew_id=?`, inbox.KindMemoryConsolidation, "mp_"+runID, workspace, crew).Scan(&id)
		return id, err
	}
	if id, err := lookup(); !errors.Is(err, sql.ErrNoRows) {
		return id, false, err
	}
	entries, _, err := journal.List(ctx, c.DB, journal.Query{WorkspaceID: workspace, CrewID: crew, Types: []journal.EntryType{journal.EntryMissionStatus}, Limit: 2})
	if err != nil || len(entries) < 2 {
		return "", false, err
	}
	rules := []LearnedRule{{Pattern: "An issue changes status during a handoff", Action: "Record the evidence and the next owner before the next issue transition.", Evidence: []string{entries[0].ID, entries[1].ID}, Confidence: 0.8}}
	dir, err := memory.HostCrewTopicsDir(storageRoot, crew, crewSlug)
	if err != nil {
		return "", false, err
	}
	if err := memory.EnsureDirNoFollow(storageRoot, dir); err != nil {
		return "", false, err
	}
	worker := *c
	worker.proposalID = func(time.Time) string { return runID }
	cfg := Config{WorkspaceID: workspace, CrewID: crew, OutputRoot: storageRoot, OutputDir: dir, ProposalMode: true}
	if _, err := worker.writeProposal(ctx, cfg, c.now(), rules, len(entries)); err != nil {
		return "", false, err
	}
	id, err := lookup()
	return id, true, err
}
