package api

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/automation"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Replay three stored Engineering events against one local rule. A dedicated
// read-only connection exercises the real pending-run store's failure path.
// Its SQLite mode is immutable for its lifetime and independent of all live writers.
func (r *Router) demoAutomationFailure(ctx context.Context, owner string) (string, bool, error) {
	ws := r.demoWorkspace
	id := "auto_demo_readonly_v2_" + ws
	const slug = "dispatch-count"
	var card string
	lookup := func() error {
		return r.db.QueryRowContext(ctx, `SELECT i.id FROM inbox_items i JOIN automations a ON a.id=i.source_id AND a.workspace_id=i.workspace_id WHERE i.workspace_id=? AND a.id=? AND a.deleted_at IS NULL AND i.kind='automation_enqueue_failed'`, ws, id).Scan(&card)
	}
	if err := lookup(); !errors.Is(err, sql.ErrNoRows) {
		return card, false, err
	}
	target, err := pipeline.NewStore(r.db).GetBySlug(ctx, ws, slug)
	if errors.Is(err, pipeline.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var crew string
	if err := r.db.QueryRowContext(ctx, `SELECT id FROM crews WHERE workspace_id=? AND slug='engineering' AND deleted_at IS NULL`, ws).Scan(&crew); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	events, _, err := journal.List(ctx, r.db, journal.Query{WorkspaceID: ws, CrewID: crew, Types: []journal.EntryType{journal.EntryMissionStatus}, Limit: 3})
	if err != nil || len(events) != 3 {
		return "", false, err
	}
	var file string
	if err := r.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		return "", false, err
	}
	if !filepath.IsAbs(file) {
		return "", false, nil
	}
	source := url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro"}
	queue, err := sql.Open("sqlite", source.String())
	if err != nil {
		return "", false, err
	}
	defer queue.Close()
	store := automation.NewStore(r.db)
	rule, err := store.GetIncludingDeleted(ctx, ws, id)
	if errors.Is(err, automation.ErrNotFound) {
		rule, err = store.Create(ctx, automation.Automation{ID: id, WorkspaceID: ws, Name: "Dispatch queue check", CreatedBy: owner, EventType: string(journal.EntryMissionStatus), Matcher: automation.Matcher{CrewIDs: []string{crew}}, ActionKind: automation.ActionKindRoutine, Action: automation.Action{RoutineSlug: slug}})
	}
	if err != nil {
		return "", false, err
	}
	if rule.Enabled || rule.DeletedAt != nil || rule.CreatedBy != owner || rule.ActionKind != automation.ActionKindRoutine || len(rule.Action.Inputs) != 0 || len(rule.Matcher.CrewIDs) != 1 || rule.Matcher.CrewIDs[0] != crew || rule.Action.RoutineSlug != slug || rule.EventType != string(journal.EntryMissionStatus) {
		return "", false, nil
	}
	// Enable only this replay's snapshot. The stored rule stays paused so
	// the live journal observer cannot dispatch a paid or background run.
	rule.Enabled = true
	reg := automation.NewRegistry(nil, pipeline.NewPendingRunStore(queue), automation.Options{Logger: r.logger, Journal: r.Journal()})
	reg.SetEventReaders(automation.DBEventReaders(r.db))
	reg.SetInboxAlerter(automation.NewDBInboxAlerter(r.db, r.logger))
	reg.Load([]automation.Resolved{{Automation: rule, PipelineID: target.ID, PipelineSlug: slug}})
	for _, event := range events {
		reg.Observer([]journal.Entry{event})
		reg.Flush(ctx)
	}
	if err := lookup(); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	return card, true, nil
}
