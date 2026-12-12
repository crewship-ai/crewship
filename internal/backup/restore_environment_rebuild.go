package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// unlandedRestoredEnvironments returns the live crews this restore inserted
// whose recorded environment it did not land. inserted maps each inserted
// crew to the cached_image its row was written with. Landing a captured
// environment rewrites cached_image inside the restore transaction
// (selectRestoredEnvironments), so a crew whose cached_image still equals the
// inserted value was not landed: a fork or --as-workspace migration, a
// bundle without a complete environment, or an environment that was skipped.
// A crew without a recorded image or a soft-deleted crew is not listed;
// RestoredImageReferences already treats a deleted crew's images as optional.
func unlandedRestoredEnvironments(ctx context.Context, tx *sql.Tx, inserted map[string]string) (map[string]bool, error) {
	unlanded := map[string]bool{}
	for id, written := range inserted {
		if written == "" {
			continue
		}
		var current, deleted string
		err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(cached_image,''),COALESCE(deleted_at,'') FROM crews WHERE id = ?`, id,
		).Scan(&current, &deleted)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("backup: read restored crew environment: %w", err)
		}
		if deleted == "" && current == written {
			unlanded[id] = true
		}
	}
	return unlanded, nil
}

// markMissingEnvironmentsForRebuild clears cached_image and config_hash of
// every unlanded crew whose current image the protector did not resolve,
// which for an IfPresent reference means the target does not have it. The
// next start then rebuilds the environment, the documented cache-miss path,
// instead of the whole workspace restore being refused. Returns the affected
// crews (slug, or id when the slug is empty) in a stable order.
func markMissingEnvironmentsForRebuild(ctx context.Context, tx *sql.Tx, unlanded map[string]bool, resolved map[string]string) ([]string, error) {
	ids := make([]string, 0, len(unlanded))
	for id := range unlanded {
		ids = append(ids, id)
	}
	sortStrings(ids)
	var rebuilt []string
	for _, id := range ids {
		var image, slug string
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(cached_image,''),COALESCE(slug,'') FROM crews WHERE id = ?`, id,
		).Scan(&image, &slug); err != nil {
			return nil, fmt.Errorf("backup: read restored crew environment: %w", err)
		}
		if image == "" || resolved[image] != "" {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE crews SET cached_image = NULL, config_hash = NULL WHERE id = ? AND cached_image = ?`, id, image,
		); err != nil {
			return nil, fmt.Errorf("backup: mark restored crew for rebuild: %w", err)
		}
		if slug == "" {
			slug = id
		}
		rebuilt = append(rebuilt, slug)
	}
	return rebuilt, nil
}
