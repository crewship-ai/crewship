package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// Preparing a crew environment before anyone waits for it.
//
// A crew without an image builds one on its first message, which takes minutes.
// Crews created by onboarding are certain to need that image, and a new
// installation is likely to need the stock one, so both are built ahead.
//
// Nothing here is allowed to get in a person's way: every failure is logged
// and left to the build the first message starts, preparation is skipped when
// disk space is short, and the speculative stock build stops as soon as a crew
// needs a different environment.

// defaultPreparationAdapter is the adapter onboarding falls back to, and the
// only one the stock environment already contains.
const defaultPreparationAdapter = "CLAUDE_CODE"

// crewAheadPreparer builds a new crew's environment before its first message.
type crewAheadPreparer interface {
	PrepareAhead(crewID, workspaceID string)
}

// SetPrepareAhead switches preparation ahead of the first message on or off.
// Call it while routes are wired.
func (h *ProvisioningHandler) SetPrepareAhead(enabled bool) { h.prepareAhead = enabled }

// crewBuildInput is everything that decides which image a build produces.
type crewBuildInput struct {
	base string
	cfg  *devcontainer.Config
	mise string
	plan devcontainer.AdapterCLIPlan
}

// key identifies the build. Take it before the build starts: provisioning
// normalizes cfg in place.
func (in crewBuildInput) key() string {
	raw, err := json.Marshal([]any{in.base, in.cfg, in.mise, in.plan.Binaries})
	if err != nil {
		return ""
	}
	return string(raw)
}

func (h *ProvisioningHandler) provisionCrewImage(ctx context.Context, in crewBuildInput, opts ...devcontainer.ProvisionOption) (*devcontainer.ProvisionResult, error) {
	if h.provisionOverride != nil {
		return h.provisionOverride(ctx, in)
	}
	opts = append(opts,
		devcontainer.WithRequiredBinaries(in.plan.Binaries),
		devcontainer.WithCatalogSelection(in.plan),
	)
	return h.provisioner.Provision(ctx, in.base, in.cfg, in.mise, opts...)
}

// buildImageAcquirer protects the images one build uses until release runs.
func (h *ProvisioningHandler) buildImageAcquirer(baseImage string) (acquire func(context.Context, ...string) error, release func()) {
	var acquired []func()
	release = func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			acquired[i]()
		}
	}
	acquire = func(ctx context.Context, refs ...string) error {
		done, err := resourcelifecycle.Images(h.db).UseImages(ctx, refs...)
		if err != nil {
			return err
		}
		acquired = append(acquired, done)
		references := make([]resourcelifecycle.ImageReference, 0, len(refs))
		for _, ref := range refs {
			references = append(references, resourcelifecycle.ImageReference{Ref: ref, Required: ref == baseImage && isLocalEnvironmentReference(ref), BuildInput: true})
		}
		_, err = resourcelifecycle.Images(h.db).Preserve(ctx, references)
		return err
	}
	return acquire, release
}

func (h *ProvisioningHandler) backgroundContext() context.Context {
	if h.bgCtx != nil {
		return h.bgCtx
	}
	return context.Background()
}

// roomToPrepareAhead is an early look, before a build is queued. The build asks
// again when its turn comes; see buildStorageCheck.check.
func (h *ProvisioningHandler) roomToPrepareAhead(ctx context.Context) error {
	if h.buildStorage == nil {
		return nil
	}
	return h.buildStorage.measureAhead(ctx)
}

// PrepareAhead starts building a new crew's environment and returns at once.
// Each crew gets one attempt per server run: callers such as the onboarding
// status poll repeat, and a build that failed is retried by the first message.
func (h *ProvisioningHandler) PrepareAhead(crewID, workspaceID string) {
	if h == nil || h.provisioner == nil || !h.prepareAhead || crewID == "" {
		return
	}
	h.mu.Lock()
	if _, tried := h.preparedAhead[crewID]; tried {
		h.mu.Unlock()
		return
	}
	if h.preparedAhead == nil {
		h.preparedAhead = make(map[string]struct{})
	}
	h.preparedAhead[crewID] = struct{}{}
	h.mu.Unlock()

	finish := beginBackgroundWork()
	go func() {
		defer finish()
		ctx, cancel := context.WithTimeout(h.backgroundContext(), time.Minute)
		defer cancel()
		var ready bool
		if err := h.db.QueryRowContext(ctx,
			`SELECT COALESCE(cached_image, '') != '' FROM crews WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL`,
			crewID, workspaceID).Scan(&ready); err != nil {
			h.logger.Warn("crew was not prepared ahead; its first message will build it", "crew_id", crewID, "error", err)
			return
		}
		if ready {
			return
		}
		if err := h.roomToPrepareAhead(ctx); err != nil {
			h.logger.Warn("crew was not prepared ahead; its first message will build it", "crew_id", crewID, "error", err)
			return
		}
		if _, err := h.enqueueBuild(ctx, crewID, workspaceID, provisionBuildRequest{automatic: true, ahead: &aheadBuild{}}); err != nil {
			h.logger.Warn("crew was not prepared ahead; its first message will build it", "crew_id", crewID, "error", err)
		}
	}()
}

// defaultPreparation is the running build of the stock environment.
type defaultPreparation struct {
	key    string
	cancel context.CancelFunc
}

func defaultBuildInput() (crewBuildInput, error) {
	cfg, err := devcontainer.ParseBytes([]byte(database.EffectiveCrewDevcontainerConfig("", false)))
	if err != nil {
		return crewBuildInput{}, fmt.Errorf("parse stock environment: %w", err)
	}
	plan, err := devcontainer.PlanCrewCLIs(cfg, "", []string{defaultPreparationAdapter}, true)
	if err != nil {
		return crewBuildInput{}, fmt.Errorf("plan stock environment: %w", err)
	}
	return crewBuildInput{base: cfg.Image, cfg: cfg, mise: plan.MiseConfig, plan: plan}, nil
}

// PrepareNewInstallation builds the stock environment while a new installation
// is still being set up. It does nothing once a crew has ever existed.
func (h *ProvisioningHandler) PrepareNewInstallation() {
	if h == nil || h.provisioner == nil || !h.prepareAhead {
		return
	}
	in, err := defaultBuildInput()
	if err != nil {
		h.logger.Warn("stock environment was not prepared", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(h.backgroundContext(), 30*time.Minute)
	current := &defaultPreparation{key: in.key(), cancel: cancel}
	h.mu.Lock()
	h.defaultPreparation = current
	h.mu.Unlock()

	finish := beginBackgroundWork()
	go func() {
		defer finish()
		defer func() {
			cancel()
			h.mu.Lock()
			if h.defaultPreparation == current {
				h.defaultPreparation = nil
			}
			h.mu.Unlock()
		}()
		var used bool
		if err := h.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM crews)`).Scan(&used); err != nil {
			h.logger.Warn("stock environment was not prepared", "error", err)
			return
		}
		if used {
			return
		}
		if err := h.roomToPrepareAhead(ctx); err != nil {
			h.logger.Warn("stock environment was not prepared", "error", err)
			return
		}
		acquire, release := h.buildImageAcquirer(in.base)
		defer release()
		started := time.Now()
		if _, err := h.provisionCrewImage(withAheadBuild(ctx, func() bool { return true }), in, devcontainer.WithImageAcquisition(acquire)); err != nil {
			h.logger.Warn("stock environment was not prepared; the first message will build it", "error", err)
			return
		}
		h.logger.Info("stock environment prepared", "duration_ms", time.Since(started).Milliseconds())
	}()
}

// yieldDefaultPreparation stops the stock build when a crew needs a different
// image. A crew that needs the same one waits for it and reuses the result.
func (h *ProvisioningHandler) yieldDefaultPreparation(in crewBuildInput) {
	h.mu.RLock()
	current := h.defaultPreparation
	h.mu.RUnlock()
	if current != nil && current.key != in.key() {
		h.logger.Info("stopping the stock environment build; a crew needs a different one")
		current.cancel()
	}
}
