package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/toolchain"
)

type codexInspector interface {
	ManagedPilot(string) bool
	InspectCodexRuntime(context.Context, string, string, string, string, string, string, bool, *managedlaunch.Descriptor) orchestrator.CodexRuntimeEvidence
}

type codexReadiness struct {
	db      *sql.DB
	runtime codexInspector
}

// A readiness read is advisory. Runtime admission still resolves authority
// again against its own reservation. Never hold the SQLite writer during I/O.
func (s codexReadiness) read(ctx context.Context, workspace, crew string) *managedlaunch.Readiness {
	return s.readAgent(ctx, workspace, crew, "")
}
func (s codexReadiness) readAgent(ctx context.Context, workspace, crew, agent string) *managedlaunch.Readiness {
	var profile string
	if agent != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT tool_profile FROM agents WHERE workspace_id=? AND crew_id=? AND id=? AND deleted_at IS NULL AND cli_adapter='CODEX_CLI' AND tool_profile IN ('CODING','FULL')`, workspace, crew, agent).Scan(&profile); err != nil {
			return &managedlaunch.Readiness{State: managedlaunch.Unknown, Path: "unknown", Next: []string{"Select a tool-enabled Codex agent in this crew."}}
		}
	}
	var slug, cached string
	var consent bool
	if crew == "" || workspace == "" || s.db.QueryRowContext(ctx, `SELECT slug,COALESCE(cached_image,''),allow_codex_outer_sandbox FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, crew, workspace).Scan(&slug, &cached, &consent) != nil {
		return &managedlaunch.Readiness{State: managedlaunch.Unknown, Path: "unknown", Next: []string{"Check crew access and server version before verifying shell tools."}}
	}
	pilot := s.runtime != nil && s.runtime.ManagedPilot(crew)
	build := inspectLaunch(ctx, s.db, workspace, crew, "CODEX_CLI", !pilot || consent)
	var live orchestrator.CodexRuntimeEvidence
	if s.runtime != nil {
		var image string
		if build.inventory != nil {
			image = build.inventory.ImageID
		}
		var d *managedlaunch.Descriptor
		if pilot || consent {
			d = build.descriptor
		}
		live = s.runtime.InspectCodexRuntime(ctx, workspace, crew, slug, image, agent, profile, consent, d)
	}
	// A slow runtime inspection can overlap an adapter or consent change.
	// Never present a result from the old selection as current evidence.
	if live.Shell != "" {
		var current int
		if agent == "" || s.db.QueryRowContext(ctx, `SELECT 1 FROM agents a JOIN crews c ON c.id=a.crew_id AND c.workspace_id=a.workspace_id
 WHERE a.workspace_id=? AND a.crew_id=? AND a.id=? AND a.deleted_at IS NULL AND c.deleted_at IS NULL
 AND a.cli_adapter='CODEX_CLI' AND a.tool_profile=? AND c.allow_codex_outer_sandbox=? AND COALESCE(c.cached_image,'')=?`, workspace, crew, agent, profile, consent, cached).Scan(&current) != nil {
			return &managedlaunch.Readiness{State: managedlaunch.Unknown, Path: "unknown", Next: []string{"Refresh the agent and crew settings before checking shell evidence."}}
		}
	}
	report := assessCodex(build, live, cached, consent, pilot, orchestrator.LegacyCodexOverride(), os.Geteuid())
	report.AgentID = agent
	return report
}

func assessCodex(build launchCheck, live orchestrator.CodexRuntimeEvidence, cached string, consent, pilot, legacy bool, uid int) *managedlaunch.Readiness {
	r := &managedlaunch.Readiness{Path: "nested", State: managedlaunch.Unknown, Consent: consent}
	managed := consent || pilot
	if consent {
		r.Path = "outer"
	} else if pilot {
		r.Path = "managed_nested"
	}
	block := func(reason string) { r.State = managedlaunch.Blocked; r.Reasons = append(r.Reasons, reason) }
	inv := build.inventory
	if cached != "" && inv != nil && dockerutil.IsLocalImageID(inv.ImageID) && inv.Status == "recorded" && inv.SchemaVersion == 1 {
		for _, tool := range inv.Tools {
			if tool.Binary == "codex" && tool.Status == "observed" && tool.Version != "" && path.IsAbs(tool.Path) {
				r.Installed = true
				r.State = managedlaunch.Installed
			}
		}
		if toolchain.RequirePassing(inv.ImageID, inv, []string{"codex"}) == nil {
			r.OfflineStartup = true
			r.State = managedlaunch.OfflineStartup
		}
		if inv.Qualification != nil && inv.Qualification.ImageID == inv.ImageID {
			for _, probe := range inv.Qualification.Tools {
				if probe.Binary == "codex" && (probe.Status == "probe_failed" || probe.Status == "version_mismatch") {
					block("The selected image failed the Codex offline startup check.")
				}
			}
		}
	}
	if !r.OfflineStartup {
		r.Next = append(r.Next, "Provision or rebuild the crew image and check Codex installation and offline startup.")
	}
	if legacy && !consent {
		block("Remove the legacy global sandbox override. It cannot grant crew consent.")
	}
	if live.Shell == managedlaunch.Blocked {
		block("Codex could not create a sandbox namespace in this runtime.")
	}
	if live.AttestationFailed {
		block("Runtime isolation or launcher mount verification failed. Recreate the runtime with the current immutable launcher and approved mounts.")
	}
	if live.ImageMismatch {
		r.Reasons = append(r.Reasons, "The running image differs from the built image. Restart the crew after active work finishes.")
		if managed {
			r.State = managedlaunch.Blocked
		}
	}
	if managed && live.Unsupported {
		block("This provider cannot attest the selected isolation mode. Use a supported runtime.")
	}
	if !live.Inspected {
		r.Next = append(r.Next, "Check the running image and mounts after provisioning.")
	}
	if live.Shell == managedlaunch.ShellVerified && live.Inspected && !live.ImageMismatch && r.State != managedlaunch.Blocked && (!managed || build.descriptor != nil) {
		r.State = managedlaunch.ShellVerified
	}
	if r.State != managedlaunch.ShellVerified || managed {
		if !consent {
			r.Next = append(r.Next, "Nested isolation is selected. Only an owner or admin can consent to qualified outer isolation for this crew.")
		}
		if live.LauncherMountMismatch {
			r.ManagedRequirements = append(r.ManagedRequirements, "Recreate the runtime with the current read-only launcher bind after active work finishes.")
			if managed {
				r.State = managedlaunch.Blocked
			}
		}
		if uidErr := managedlaunch.ServerUIDError(uid); uidErr != nil {
			r.ManagedRequirements = append(r.ManagedRequirements, uidErr.Error())
			if managed {
				r.State = managedlaunch.Blocked
			}
		}
		r.ManagedRequirements = append(r.ManagedRequirements, build.problems...)
		if len(r.ManagedRequirements) > 0 {
			r.Next = append(r.Next, "For managed launch, pin Codex exactly, resolve and apply the native lock, provision and verify the image revision, then recreate the runtime.")
		}
		// A missing build is expected before first provisioning. A known
		// configuration conflict cannot be fixed by provisioning alone.
		if managed && build.incompatible {
			r.State = managedlaunch.Blocked
		}
		if r.State != managedlaunch.ShellVerified {
			r.Next = append(r.Next, "Saving prepares the agent. Each nested run must pass a fixed shell probe before the task can start. Keep isolation enabled.")
		}
	}
	return r
}

// A new crew has no runtime or consent yet. Preparation can build its image,
// but must never override a known denial or grant authority to execute.
var errCodexPreparation = errors.New("Remove the legacy global sandbox override before preparing a tool-enabled Codex agent. Keep isolation enabled.")

func checkFreshCodexCrew(adapter, profile string) error {
	if managedlaunch.WithTools(adapter, profile) && orchestrator.LegacyCodexOverride() {
		return errCodexPreparation
	}
	return nil
}

type codexSelection struct {
	workspace, crew string
	consent         bool
}

func (s codexReadiness) prepare(w http.ResponseWriter, r *http.Request, workspace, crew, adapter, profile string) (codexSelection, bool) {
	if !managedlaunch.WithTools(adapter, profile) || crew == "" {
		return codexSelection{}, true
	}
	report := s.read(r.Context(), workspace, crew)
	if report.State == managedlaunch.Blocked || report.Path == "unknown" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": report.Summary(), "code": "codex_shell_blocked", "codex_readiness": report})
		return codexSelection{}, false
	}
	w.Header().Set("Crewship-Codex-Readiness", report.State)
	return codexSelection{workspace, crew, report.Consent}, true
}

// The writer transaction spans this recheck and the corresponding agent write.
func (s codexSelection) current(w http.ResponseWriter, r *http.Request, tx *sql.Tx) bool {
	if s.crew == "" {
		return true
	}
	var consent bool
	if err := tx.QueryRowContext(r.Context(), `SELECT allow_codex_outer_sandbox FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, s.crew, s.workspace).Scan(&consent); err != nil || consent != s.consent {
		replyError(w, http.StatusConflict, "Crew isolation changed. Reload the crew before retrying.")
		return false
	}
	return true
}
