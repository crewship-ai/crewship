package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/toolchain"
)

func managedLaunchResolver(db *sql.DB) orchestrator.ManagedLaunchResolver {
	return managedLaunchResolverFor(db, false)
}

// The outer-isolation opt-in qualifies the selected Codex, without banning
// other adapters from the crew or weakening the existing static pilot.
func managedLaunchResolverFor(db *sql.DB, mixed bool) orchestrator.ManagedLaunchResolver {
	return func(ctx context.Context, workspace, crew, adapter string) (*managedlaunch.Descriptor, error) {
		// These errors reach run diagnostics. Never forward SQL, configuration,
		// lock contents, paths, identifiers or raw qualification errors.
		unavailable := errors.New("managed launch: crew authority unavailable")
		if workspace == "" || crew == "" {
			return nil, unavailable
		}
		cli, ok := devcontainer.AdapterCLIFor(adapter)
		if !ok || cli.Binary != "codex" {
			return nil, errors.New("managed launch: unsupported adapter")
		}
		var miseRaw, requirements, buildHash, runtime string
		var cfg sql.NullString
		// Scope must be captured by dispatch. Empty workspace cannot look up
		// authority from a different tenant, even if a crew ID is known.
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(mise_config,''),COALESCE(cached_requirements,''),COALESCE(config_hash,''),COALESCE(runtime_image,''),devcontainer_config FROM crews WHERE workspace_id=? AND id=? AND deleted_at IS NULL`, workspace, crew).Scan(&miseRaw, &requirements, &buildHash, &runtime, &cfg); err != nil {
			return nil, unavailable
		}
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT cli_adapter FROM agents WHERE crew_id=? AND deleted_at IS NULL AND cli_adapter IS NOT NULL AND cli_adapter != '' ORDER BY cli_adapter`, crew)
		if err != nil {
			return nil, unavailable
		}
		adapters := []string{}
		for rows.Next() {
			var value string
			if rows.Scan(&value) != nil {
				rows.Close()
				return nil, unavailable
			}
			if !mixed && value != "CODEX_CLI" {
				rows.Close()
				return nil, errors.New("managed launch: static pilot requires a Codex-only crew")
			}
			adapters = append(adapters, value)
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return nil, unavailable
		}
		definitionHash := api.EnvironmentDefinitionHash(database.EffectiveCrewDevcontainerConfig(cfg.String, cfg.Valid), miseRaw, runtime, adapters)
		mise, err := devcontainer.ParseMiseConfig(miseRaw)
		if err != nil || mise.Validate() != nil {
			return nil, errors.New("managed launch: invalid mise configuration")
		}
		if mise.Lock == nil {
			return nil, errors.New("managed launch: native mise lock required")
		}
		requested, err := devcontainer.RequestedToolchain(nil, miseRaw, []string{adapter})
		if mixed && err == nil {
			selected := requested[:0]
			for _, tool := range requested {
				if tool.Binary == cli.Binary {
					selected = append(selected, tool)
				}
			}
			requested = selected
		}
		if err != nil || len(requested) != 1 || !requested[0].Exact {
			return nil, errors.New("managed launch: exact Codex pin required")
		}
		locked, err := devcontainer.LockedToolVersion(mise.Lock, cli.MiseTool)
		if err != nil {
			return nil, err
		}
		if locked != strings.TrimPrefix(requested[0].Selector, "v") {
			return nil, errors.New("managed launch: native lock version differs from the Codex pin")
		}
		var reqs devcontainer.AggregatedRequirements
		if json.Unmarshal([]byte(requirements), &reqs) != nil || reqs.Toolchain == nil {
			return nil, errors.New("managed launch: cached toolchain inventory unavailable")
		}
		inventory := reqs.Toolchain
		if toolchain.RequirePassing(inventory.ImageID, inventory, []string{cli.Binary}) != nil {
			return nil, errors.New("managed launch: cached image qualification missing or failed")
		}
		if toolchain.RequireExactPins(inventory, requested) != nil {
			return nil, errors.New("managed launch: cached Codex version differs from the pin")
		}
		var revisionID, revisionRaw string
		if err := db.QueryRowContext(ctx, `SELECT id,toolchain_json FROM environment_revisions WHERE workspace_id=? AND crew_id=? AND image_id=? AND build_hash=? AND definition_hash=? ORDER BY created_at DESC,id DESC LIMIT 1`, workspace, crew, inventory.ImageID, buildHash, definitionHash).Scan(&revisionID, &revisionRaw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, errors.New("managed launch: no image revision matches the current environment definition and build")
			}
			return nil, errors.New("managed launch: image revision lookup failed")
		}
		// Use immutable revision evidence, not mutable cached metadata.
		var revision devcontainer.ToolchainInventory
		if json.Unmarshal([]byte(revisionRaw), &revision) != nil || toolchain.RequirePassing(inventory.ImageID, &revision, []string{cli.Binary}) != nil {
			return nil, errors.New("managed launch: revision image qualification missing or failed")
		}
		if toolchain.RequireExactPins(&revision, requested) != nil {
			return nil, errors.New("managed launch: revision Codex version differs from the pin")
		}
		lockRaw, _ := json.Marshal(mise.Lock)
		sum := sha256.Sum256(lockRaw)
		for _, tool := range revision.Tools {
			if tool.Binary != cli.Binary {
				continue
			}
			if tool.LaunchArtifact == nil || tool.LaunchArtifact.Path != tool.ManagedPath {
				return nil, errors.New("managed launch: revision launch artifact missing or path mismatch")
			}
			if tool.ManagedVersion != locked {
				return nil, errors.New("managed launch: managed executable version differs from the native lock")
			}
			d := &managedlaunch.Descriptor{Artifact: *tool.LaunchArtifact, ImageID: inventory.ImageID, RevisionID: revisionID, LockSHA256: hex.EncodeToString(sum[:]), Binary: cli.Binary, Version: locked}
			if d.Validate() != nil {
				return nil, errors.New("managed launch: invalid launch descriptor")
			}
			return d, nil
		}
		return nil, errors.New("managed launch: Codex missing from revision")
	}
}
