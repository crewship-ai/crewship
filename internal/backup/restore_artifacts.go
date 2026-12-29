package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

// ErrArtifactsChanged stops a restore when an artifact came or went, or its
// author did, between the first look and the write. Nothing was written; the same restore can run again.
var ErrArtifactsChanged = errors.New("backup: an artifact or its author changed in the workspace while the restore was starting; run the restore again")

// keptArtifacts are the bundle's artifacts that are here today. Each stays
// whole, as it is: nothing of the bundle is added to it, because two histories
// of one artifact cannot be put together. An artifact that is gone comes back
// whole, to its author.
type keptArtifacts struct {
	workspace string
	pages     map[string]bool
	unowned   map[string]bool // gone here, and nobody to return to
	changes   []RestoreChange
	rows      map[string]int // left out, per table
	refs      pageFileRefs   // what the bundle's file section carries
	archive   map[string]bool
}

// artifactChildren hang off a row of an artifact and do not name the artifact.
var artifactChildren = map[string]struct{ column, parent string }{
	"page_panel_data":                  {"panel_id", "page_panels"},
	"page_panel_alerts":                {"panel_id", "page_panels"},
	"page_webhooks":                    {"panel_id", "page_panels"},
	"artifact_project_comment_replies": {"comment_id", "artifact_project_comments"},
}

// keepTodaysArtifacts takes out of dump everything that belongs to an artifact
// that is here or has nobody to return to.
func keepTodaysArtifacts(ctx context.Context, db collabRestoreQuerier, dump *DBDump) (*keptArtifacts, error) {
	kept := &keptArtifacts{pages: map[string]bool{}, rows: map[string]int{}, archive: map[string]bool{}}
	if dump == nil || len(dump.Tables["pages"]) == 0 {
		return kept, nil
	}
	kept.workspace = firstWorkspaceID(dump)
	var err error
	if kept.refs, err = collectPageFileRefs(dump); err != nil {
		return nil, err
	}
	for _, row := range dump.Tables["pages"] {
		id := rowString(row, "id")
		var here bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pages WHERE id=? AND workspace_id=?)`, id, kept.workspace).Scan(&here); err != nil {
			return nil, fmt.Errorf("backup: look for an artifact: %w", err)
		}
		if here {
			kept.pages[id], kept.archive[pageArchiveKey(id)] = true, true
		}
	}
	if err := kept.giveToAuthors(ctx, db, dump); err != nil {
		return nil, err
	}
	out := maps.Clone(kept.pages)
	maps.Copy(out, kept.unowned)
	if len(out) == 0 {
		return kept, nil
	}
	parents := map[string]map[string]bool{}
	for _, child := range artifactChildren {
		if parents[child.parent] != nil {
			continue
		}
		parents[child.parent] = map[string]bool{}
		for _, row := range dump.Tables[child.parent] {
			if out[rowString(row, "page_id")] {
				parents[child.parent][rowString(row, "id")] = true
			}
		}
	}
	for table, rows := range dump.Tables {
		child, isChild := artifactChildren[table]
		var stay []map[string]any
		for _, row := range rows {
			column := "page_id"
			if table == "pages" {
				column = "id"
			}
			if out[rowString(row, column)] || isChild && parents[child.parent][rowString(row, child.column)] {
				kept.rows[table]++
				continue
			}
			stay = append(stay, row)
		}
		if len(stay) != len(rows) {
			dump.Tables[table] = stay
		}
	}
	return kept, nil
}

func (k *keptArtifacts) count() int {
	if k == nil {
		return 0
	}
	return len(k.pages)
}

func (k *keptArtifacts) leftOut() map[string]int {
	if k == nil {
		return nil
	}
	return k.rows
}

// stillSo runs in the restore's transaction, before anything is written.
func (k *keptArtifacts) stillSo(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	if k == nil {
		return nil
	}
	here := func(id string) (found bool, err error) {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pages WHERE id=?)`, id).Scan(&found)
		return found, err
	}
	for id := range k.pages {
		if found, err := here(id); err != nil {
			return fmt.Errorf("backup: look for an artifact: %w", err)
		} else if !found {
			return ErrArtifactsChanged
		}
	}
	for _, row := range dump.Tables["pages"] {
		if found, err := here(rowString(row, "id")); err != nil {
			return fmt.Errorf("backup: look for an artifact: %w", err)
		} else if found {
			return ErrArtifactsChanged
		}
	}
	return authorsStillHold(ctx, tx, k.workspace, dump)
}

// fenceReturning gives every artifact that came back an editor number above any
// that was handed out here before it was deleted: an editor still open on the
// old one cannot write into it.
func (k *keptArtifacts) fenceReturning(ctx context.Context, tx *sql.Tx, dump *DBDump) error {
	if k == nil || len(dump.Tables["pages"]) == 0 {
		return nil
	}
	if exists, err := tableExistsTx(ctx, tx, "mooring_edit_leases"); err != nil || !exists {
		return err
	}
	for _, row := range dump.Tables["pages"] {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mooring_edit_leases(page_id,workspace_id,actor_id,session_id,generation,boot_id,expires_ns)
			SELECT id,workspace_id,'','',?,'',0 FROM pages WHERE id=? ON CONFLICT(page_id) DO NOTHING`, time.Now().UnixMilli(), row["id"]); err != nil {
			return fmt.Errorf("backup: close the old editors of an artifact: %w", err)
		}
	}
	return nil
}

// skips says that a file of the bundle belongs only to artifacts that stay as
// they are or stay in the backup.
func (k *keptArtifacts) skips(name string, comes pageFileRefs) bool {
	if k == nil || len(k.pages)+len(k.unowned) == 0 {
		return false
	}
	parts := strings.Split(name, "/")
	switch {
	case len(parts) == 2 && parts[0] == "sources":
		digest := strings.TrimSuffix(parts[1], ".yaml")
		return k.refs.sources[digest] && !comes.sources[digest]
	case len(parts) == 2 && parts[0] == "artifacts":
		digest := strings.TrimSuffix(parts[1], ".json")
		return k.refs.artifacts[digest] && !comes.artifacts[digest]
	case len(parts) >= 3 && parts[0] == "git":
		return k.archive[parts[1]]
	}
	return false
}

// giveFreeNames renames a returning artifact whose name in the address bar
// another one took since the backup. Without it the artifact could not land.
func giveFreeNames(ctx context.Context, tx *sql.Tx, dump *DBDump) (renamed []string, err error) {
	coming := map[string]bool{}
	for _, row := range dump.Tables["pages"] {
		coming[rowString(row, "slug")] = true
	}
	for _, row := range dump.Tables["pages"] {
		slug := rowString(row, "slug")
		taken := func(name string) (yes bool, err error) {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pages WHERE workspace_id=? AND slug=? AND id<>?)`, row["workspace_id"], name, row["id"]).Scan(&yes)
			return yes, err
		}
		used, err := taken(slug)
		if err != nil {
			return nil, fmt.Errorf("backup: look for the name of an artifact: %w", err)
		}
		if !used {
			continue
		}
		for n := 1; ; n++ {
			suffix := "-restored"
			if n > 1 {
				suffix = fmt.Sprintf("-restored-%d", n)
			}
			// Page slugs are ASCII and at most 64 bytes (pages.Document.Validate).
			// Check the final address because truncation can create another collision.
			name := slug[:min(len(slug), 64-len(suffix))] + suffix
			if coming[name] {
				continue
			}
			if used, err = taken(name); err != nil {
				return nil, fmt.Errorf("backup: look for the name of an artifact: %w", err)
			}
			if !used {
				row["slug"], coming[name] = name, true
				renamed = append(renamed, name)
				break
			}
		}
	}
	return renamed, nil
}
