package pipeline

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// One card for each workspace lists everything that is switched on and would
// be refused.
const (
	approvalCardAll   = approvalCardPrefix + "workspace"
	approvalCardLines = 20
)

// blockedTrigger is an enabled schedule or webhook and one routine version
// that will be refused when it starts: its own, or one called further down.
type blockedTrigger struct {
	workspace, kind, id, name string
	starts                    string // the routine the trigger starts
	refused                   *VersionRefused
}

// refusalPass answers what is refused, and reads every routine version and
// name at most once however many triggers and calls lead to it.
type refusalPass struct {
	q       sqlExecQuerier
	started map[string]*refusalNode // by workspace, routine and version
	called  map[string]*refusalNode // by workspace and name
}

type refusalNode struct {
	id      string
	refused *VersionRefused
	calls   []string
}

// blocked lists every enabled trigger with every refusal it leads to.
func (r *refusalPass) blocked(ctx context.Context) ([]blockedTrigger, error) {
	rows, err := r.q.QueryContext(ctx, `
SELECT p.workspace_id, t.kind, t.id, t.name, p.slug, p.id, t.version
FROM (SELECT 'Schedule' AS kind, id, name, workspace_id, target_pipeline_id AS routine, target_pipeline_version AS version FROM pipeline_schedules
       WHERE enabled = 1 AND deleted_at IS NULL
      UNION ALL
      SELECT 'Schedule', id, name, workspace_id, wake_pipeline_id, NULL FROM pipeline_schedules
       WHERE enabled = 1 AND deleted_at IS NULL AND wake_pipeline_id IS NOT NULL
      UNION ALL
      SELECT 'Webhook', id, name, workspace_id, target_pipeline_id, target_pipeline_version FROM pipeline_webhooks
       WHERE enabled = 1 AND deleted_at IS NULL) t
JOIN pipelines p ON p.id = t.routine AND p.workspace_id = t.workspace_id AND p.deleted_at IS NULL AND COALESCE(p.status, 'active') = 'active'
JOIN workspaces w ON w.id = p.workspace_id AND w.deleted_at IS NULL
ORDER BY p.workspace_id, t.kind, t.name, t.id, p.slug`)
	if err != nil {
		return nil, fmt.Errorf("read triggers to check: %w", err)
	}
	defer rows.Close()
	type trigger struct {
		blockedTrigger
		routine string
		version *int
	}
	var found []trigger
	for rows.Next() {
		var t trigger
		if err := rows.Scan(&t.workspace, &t.kind, &t.id, &t.name, &t.starts, &t.routine, &t.version); err != nil {
			return nil, err
		}
		found = append(found, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	var out []blockedTrigger
	for _, t := range found {
		key := t.workspace + "/" + t.routine
		if t.version != nil {
			key += fmt.Sprintf("/%d", *t.version)
		}
		node, ok := r.started[key]
		if !ok {
			if node, err = r.read(ctx, t.workspace, t.routine, t.starts, t.version); err != nil {
				return nil, err
			}
			r.started[key] = node
		}
		// What a routine calls is walked once for each trigger, in memory.
		seen := map[string]bool{node.id: true}
		for todo := []*refusalNode{node}; len(todo) > 0; todo = todo[1:] {
			if todo[0].refused != nil {
				t.refused = todo[0].refused
				out = append(out, t.blockedTrigger)
			}
			for _, slug := range todo[0].calls {
				next, err := r.call(ctx, t.workspace, slug)
				if err != nil {
					return nil, err
				}
				if next != nil && !seen[next.id] {
					seen[next.id] = true
					todo = append(todo, next)
				}
			}
		}
	}
	return out, nil
}

// call is the live version of the named routine, nil when none can run.
func (r *refusalPass) call(ctx context.Context, workspace, slug string) (*refusalNode, error) {
	key := workspace + "/" + slug
	if node, ok := r.called[key]; ok {
		return node, nil
	}
	var id string
	err := r.q.QueryRowContext(ctx, `SELECT id FROM pipelines WHERE workspace_id = ? AND slug = ? AND deleted_at IS NULL AND COALESCE(status, 'active') = 'active'`, workspace, slug).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		r.called[key] = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	node, err := r.read(ctx, workspace, id, slug, nil)
	if err != nil {
		return nil, err
	}
	r.called[key] = node
	return node, nil
}

// read asks about one version as it is stored. A step override changes only the
// prompt and the model of an agent step, which every approval allows.
func (r *refusalPass) read(ctx context.Context, workspace, id, slug string, version *int) (*refusalNode, error) {
	node := &refusalNode{id: id}
	got, err := inspectVersion(ctx, r.q, versionChoice{workspace: workspace, id: id, version: version})
	switch {
	case errors.Is(err, ErrVersionNotApproved):
		node.refused = &VersionRefused{Slug: slug, ID: id, Version: got.version, cause: got.cause, err: err}
	case errors.Is(err, ErrVersionUnreadable), errors.Is(err, ErrPinnedVersionNotFound):
		return node, nil // The run says why itself.
	case err != nil:
		return nil, err
	}
	walkAllSteps(got.recipe, func(st *Step) {
		if st.Type == StepCallPipeline {
			node.calls = append(node.calls, st.PipelineSlug)
		}
	})
	return node, nil
}

// SyncApprovalCards makes the cards say what is refused now, and closes those
// with nothing left. It reads the state itself, so it does not matter whether
// an approval, a crew, a trigger or an integration changed.
func SyncApprovalCards(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	return refreshApprovalCards(ctx, db, db, logger)
}

// The cards are read before the triggers, which q reads: a card may only close
// for a state that is newer than the card.
func refreshApprovalCards(ctx context.Context, db *sql.DB, q sqlExecQuerier, logger *slog.Logger) error {
	cards, err := openApprovalCards(ctx, db)
	if err != nil {
		return err
	}
	pass := refusalPass{q: q, started: map[string]*refusalNode{}, called: map[string]*refusalNode{}}
	blocked, err := pass.blocked(ctx)
	if err != nil {
		return err
	}
	open := map[[3]string]bool{} // workspace, card, and what the card is about
	lines := map[string][]string{}
	var workspaces []string
	for _, b := range blocked {
		if b.kind == "Schedule" {
			open[[3]string{b.workspace, approvalCardSchedule + b.id, b.refused.about()}] = true
		}
		if lines[b.workspace] == nil {
			workspaces = append(workspaces, b.workspace)
		}
		line := fmt.Sprintf("- %s **%s** starts `%s`", b.kind, b.name, b.starts)
		if b.refused.Slug != b.starts {
			line += fmt.Sprintf(", which calls `%s`", b.refused.Slug)
		}
		lines[b.workspace] = append(lines[b.workspace], line+": "+b.refused.why()+"; "+b.refused.fix())
	}
	for _, ws := range workspaces {
		list, more := lines[ws], ""
		about := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(list, "\n"))))
		open[[3]string{ws, approvalCardAll, about}] = true
		if n := len(list) - approvalCardLines; n > 0 {
			list, more = list[:approvalCardLines], fmt.Sprintf("\n- and %d more", n)
		}
		if err := raiseApprovalCard(ctx, db, logger, inbox.Item{
			WorkspaceID: ws, SourceID: approvalCardAll, TargetRole: "ADMIN", SenderName: "Routines",
			Title: fmt.Sprintf("Schedules and webhooks that will be refused: %d", len(lines[ws])),
			BodyMD: "These are on, but a routine they run is refused until somebody fixes it:\n\n" +
				strings.Join(list, "\n") + more + "\n\n" + whoApproves + " Starts that were refused are not repeated.",
			Payload: map[string]any{},
		}, about); err != nil {
			return err
		}
	}
	for _, c := range cards {
		if open[[3]string{c.workspace, c.source, c.about}] {
			continue
		}
		// A refusal that arrived since the card was read has changed its row.
		now := tsformat.Format(time.Now())
		if _, err := db.ExecContext(ctx, `UPDATE inbox_items SET state = 'resolved', resolved_at = ?, resolved_action = ?, updated_at = ?
			WHERE workspace_id = ? AND kind = ? AND source_id = ? AND state != 'resolved' AND COALESCE(json_extract(payload_json, '$.revision'), '') = ?
			AND COALESCE(json_extract(payload_json, '$.about'), '') = ? AND json_extract(payload_json, '$.subkind') = ?`,
			now, approvalCardClosed, now, c.workspace, inbox.KindEscalation, c.source, c.revision, c.about, approvalCardSubkind); err != nil {
			return fmt.Errorf("close approval card: %w", err)
		}
	}
	return nil
}

type approvalCard struct {
	workspace, source, about, revision string
}

func openApprovalCards(ctx context.Context, db *sql.DB) ([]approvalCard, error) {
	rows, err := db.QueryContext(ctx, `SELECT workspace_id, source_id, COALESCE(json_extract(payload_json, '$.subkind'), ''), COALESCE(json_extract(payload_json, '$.about'), ''), COALESCE(json_extract(payload_json, '$.revision'), '') FROM inbox_items
		WHERE kind = ? AND state != 'resolved' AND (source_id = ? OR substr(source_id, 1, ?) = ?)`,
		inbox.KindEscalation, approvalCardAll, len(approvalCardSchedule), approvalCardSchedule)
	if err != nil {
		return nil, fmt.Errorf("read approval cards: %w", err)
	}
	defer rows.Close()
	var out []approvalCard
	for rows.Next() {
		var c approvalCard
		var subkind string
		if err := rows.Scan(&c.workspace, &c.source, &subkind, &c.about, &c.revision); err != nil {
			return nil, err
		}
		if subkind == approvalCardSubkind {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

// KeepApprovalCards runs SyncApprovalCards now and then every interval, until
// ctx ends.
func KeepApprovalCards(ctx context.Context, db *sql.DB, logger *slog.Logger, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := SyncApprovalCards(ctx, db, logger); err != nil && ctx.Err() == nil {
			logger.Warn("routine approval cards", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
