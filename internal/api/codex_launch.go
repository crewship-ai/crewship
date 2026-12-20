package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/toolchain"
)

// Keep the runtime's first denial and collect independent failures for doctor.
// Only constant diagnostics can leave this boundary. Never include SQL, paths,
// identifiers, version strings, native lock contents or command output.
type launchCheck struct {
	incompatible bool
	problems     []string
	inventory    *devcontainer.ToolchainInventory
	descriptor   *managedlaunch.Descriptor
}

func (c *launchCheck) deny(reason string) { c.problems = append(c.problems, reason) }

func (c *launchCheck) reject(reason string) { c.incompatible = true; c.deny(reason) }

// An older image may have no observation for a newly requested adapter.
func (c *launchCheck) pinMismatch(inv *devcontainer.ToolchainInventory, reason string) {
	for _, tool := range inv.Tools {
		if tool.Binary == "codex" && tool.Status == "observed" && tool.Version != "" {
			c.reject(reason)
			return
		}
	}
	c.deny(reason)
}

// ResolveManagedLaunch is used by both the static pilot and crew opt-in.
func ResolveManagedLaunch(ctx context.Context, db *sql.DB, workspace, crew, adapter string, mixed bool) (*managedlaunch.Descriptor, error) {
	check := inspectLaunch(ctx, db, workspace, crew, adapter, mixed)
	if len(check.problems) > 0 {
		return nil, errors.New("managed launch: " + check.problems[0])
	}
	return check.descriptor, nil
}

func inspectLaunch(ctx context.Context, db *sql.DB, workspace, crew, adapter string, mixed bool) (c launchCheck) {
	const unavailable = "crew authority unavailable"
	if workspace == "" || crew == "" {
		c.deny(unavailable)
		return
	}
	cli, ok := devcontainer.AdapterCLIFor(adapter)
	if !ok || cli.Binary != "codex" {
		c.deny("unsupported adapter")
		return
	}
	var miseRaw, requirements, buildHash, runtime string
	var cfg sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(mise_config,''),COALESCE(cached_requirements,''),COALESCE(config_hash,''),COALESCE(runtime_image,''),devcontainer_config FROM crews WHERE workspace_id=? AND id=? AND deleted_at IS NULL`, workspace, crew).Scan(&miseRaw, &requirements, &buildHash, &runtime, &cfg); err != nil {
		c.deny(unavailable)
		return
	}
	adapters, err := crewAgentAdapters(ctx, db, crew)
	if err != nil {
		c.deny(unavailable)
		return
	}
	if adapters == nil {
		adapters = []string{}
	}
	if !mixed && slices.ContainsFunc(adapters, func(a string) bool { return a != "CODEX_CLI" }) {
		c.reject("static pilot requires a Codex-only crew")
	}
	definitionHash := EnvironmentDefinitionHash(database.EffectiveCrewDevcontainerConfig(cfg.String, cfg.Valid), miseRaw, runtime, adapters)
	mise, err := devcontainer.ParseMiseConfig(miseRaw)
	if err != nil || mise.Validate() != nil {
		c.reject("invalid mise configuration")
	}
	if mise == nil || mise.Lock == nil {
		c.reject("native mise lock required")
	}
	requested, err := devcontainer.RequestedToolchain(nil, miseRaw, []string{adapter})
	if mixed {
		requested = slices.DeleteFunc(requested, func(t devcontainer.ToolchainRequest) bool { return t.Binary != cli.Binary })
	}
	exact := err == nil && len(requested) == 1 && requested[0].Exact
	if !exact {
		c.reject("exact Codex pin required")
	}
	var locked string
	if mise != nil && mise.Lock != nil {
		locked, err = devcontainer.LockedToolVersion(mise.Lock, cli.MiseTool)
		if err != nil {
			c.reject(strings.TrimPrefix(err.Error(), "managed launch: "))
		} else if exact && locked != strings.TrimPrefix(requested[0].Selector, "v") {
			c.reject("native lock version differs from the Codex pin")
		}
	}
	var reqs devcontainer.AggregatedRequirements
	if json.Unmarshal([]byte(requirements), &reqs) != nil || reqs.Toolchain == nil {
		c.deny("cached toolchain inventory unavailable")
		return
	}
	inventory := reqs.Toolchain
	c.inventory = inventory
	if toolchain.RequirePassing(inventory.ImageID, inventory, []string{cli.Binary}) != nil {
		c.deny("cached image qualification missing or failed")
	}
	if exact && toolchain.RequireExactPins(inventory, requested) != nil {
		c.pinMismatch(inventory, "cached Codex version differs from the pin")
	}
	var revisionID, revisionRaw string
	if err := db.QueryRowContext(ctx, `SELECT id,toolchain_json FROM environment_revisions WHERE workspace_id=? AND crew_id=? AND image_id=? AND build_hash=? AND definition_hash=? ORDER BY created_at DESC,id DESC LIMIT 1`, workspace, crew, inventory.ImageID, buildHash, definitionHash).Scan(&revisionID, &revisionRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.deny("no image revision matches the current environment definition and build")
		} else {
			c.deny("image revision lookup failed")
		}
		return
	}
	var revision devcontainer.ToolchainInventory
	if json.Unmarshal([]byte(revisionRaw), &revision) != nil {
		c.deny("revision image qualification missing or failed")
		return
	}
	if toolchain.RequirePassing(inventory.ImageID, &revision, []string{cli.Binary}) != nil {
		c.deny("revision image qualification missing or failed")
	}
	if exact && toolchain.RequireExactPins(&revision, requested) != nil {
		c.pinMismatch(&revision, "revision Codex version differs from the pin")
	}
	for _, tool := range revision.Tools {
		if tool.Binary != cli.Binary {
			continue
		}
		if tool.LaunchArtifact == nil || tool.LaunchArtifact.Path != tool.ManagedPath {
			c.deny("revision launch artifact missing or path mismatch")
		}
		if locked != "" && tool.ManagedVersion != locked {
			c.reject("managed executable version differs from the native lock")
		}
		if len(c.problems) != 0 {
			return
		}
		raw, _ := json.Marshal(mise.Lock)
		sum := sha256.Sum256(raw)
		d := &managedlaunch.Descriptor{Artifact: *tool.LaunchArtifact, ImageID: inventory.ImageID, RevisionID: revisionID, LockSHA256: hex.EncodeToString(sum[:]), Binary: cli.Binary, Version: locked}
		if d.Validate() != nil {
			c.deny("invalid launch descriptor")
			return
		}
		c.descriptor = d
		return
	}
	c.deny("Codex missing from revision")
	return
}
