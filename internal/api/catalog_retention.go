package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/toolchain"
)

// Only the still-selected immutable revision may survive a declined release.
// Never look up a different historical image or rewrite its release policy.
func retainSelectedCLI(ctx context.Context, tx *sql.Tx, crew, workspace string, current provisionDefinition, implicit bool, candidate *devcontainer.ProvisionResult) error {
	var image, build, raw, features sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT cached_image,config_hash,cached_requirements,resolved_features FROM crews WHERE id=? AND workspace_id=?`, crew, workspace).Scan(&image, &build, &raw, &features); err != nil {
		return err
	}
	old := parseCachedRequirements(raw)
	if old == nil {
		return nil
	}
	// Revoke first, in this transaction. Every rejection must prove eligibility
	// again, including a retry of the same version with different features.
	if old.RetainedCLI != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE crews SET cached_requirements=json_remove(cached_requirements,'$.retainedCLI') WHERE id=? AND workspace_id=?`, crew, workspace); err != nil {
			return err
		}
	}
	key := devcontainer.RetentionKey(old, image.String, current.Config, current.Mise, current.Runtime, implicit)
	if key == "" || build.String == "" || !slices.Equal(old.AdapterBinaries, candidate.Requirements.AdapterBinaries) {
		return tx.Commit()
	}
	var previousFeatures []devcontainer.FeatureRecord
	if (features.Valid && json.Unmarshal([]byte(features.String), &previousFeatures) != nil) || !slices.Equal(previousFeatures, candidate.Features) {
		return tx.Commit()
	}
	previous := current
	if implicit && old.AdapterReleasePolicy["claude"] != "" {
		// Only the generated default tracks the Claude catalog automatically.
		cli, _ := devcontainer.AdapterCLIFor("CLAUDE_CODE")
		previous.Config = strings.Replace(current.Config, `"version": "`+cli.Version+`"`, `"version": "`+old.AdapterReleasePolicy["claude"]+`"`, 1)
	}
	cfg, err := devcontainer.ParseBytes([]byte(previous.Config))
	if err != nil {
		return tx.Commit()
	}
	if previous.Runtime != "" {
		cfg.Image = previous.Runtime
	}
	if candidate.PreviousCLIHash(cfg, previous.Mise, previous.Adapters, old, implicit) != build.String {
		return tx.Commit()
	}
	var evidence string
	err = tx.QueryRowContext(ctx, `SELECT toolchain_json FROM environment_revisions WHERE workspace_id=? AND crew_id=? AND image_id=? AND build_hash=? AND definition_hash=?`, workspace, crew, image.String, build.String, previous.hash()).Scan(&evidence)
	if err == sql.ErrNoRows {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	var recorded devcontainer.ToolchainInventory
	if json.Unmarshal([]byte(evidence), &recorded) != nil || !reflect.DeepEqual(&recorded, old.Toolchain) {
		return tx.Commit()
	}
	if previous.Mise != "" {
		m, err := devcontainer.ParseMiseConfig(previous.Mise)
		if err != nil {
			return tx.Commit()
		}
		if m.AICLICheck == "required" && toolchain.RequirePassing(image.String, old.Toolchain, old.AdapterBinaries) != nil {
			return tx.Commit()
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE crews SET cached_requirements=json_set(cached_requirements,'$.retainedCLI',?) WHERE id=? AND workspace_id=? AND cached_image=?`, key, crew, workspace, image.String)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// No candidate image exists on this path. Only check retention eligibility.
func (h *ProvisioningHandler) retainAfterCaptureFailure(ctx context.Context, crew, workspace string, d provisionDefinition, failure *devcontainer.CatalogCaptureError) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	implicit, err := checkProvisionDefinition(ctx, tx, crew, workspace, d)
	if err != nil {
		return err
	}
	return retainSelectedCLI(ctx, tx, crew, workspace, d, implicit, &failure.Inputs)
}
