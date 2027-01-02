package server

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	goapi "github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooringassets"
)

// turnOffMissingMooring turns Mooring off for this process when it is enabled
// and the build carries no runtime for it, and reports whether it did. It runs
// before anything reads the setting, so routes, editor and headers all see it
// off. A runtime that is present but fails verification still refuses startup.
func turnOffMissingMooring(cfg *config.Config, logger *slog.Logger) bool {
	if !cfg.Mooring.Enabled {
		return false
	}
	if _, err := mooringassets.Inspect(); !errors.Is(err, mooringassets.ErrUnavailable) {
		return false
	}
	cfg.Mooring.Enabled, cfg.Mooring.CommandsEnabled = false, false
	logger.Warn("Mooring is enabled but this build does not include its runtime; the server continues with Mooring off", "reason", craftapps.ReasonLiveRuntimeMissing)
	return true
}

// configureMooringHTTP selects only release-embedded, verified runtime bytes.
// Operator configuration selects enablement and lease policy, never a binary
// path, version tuple or participant-selected origin authority.
func (s *Server) configureMooringHTTP(opts []goapi.RouterOption) []goapi.RouterOption {
	if s.mooringMissing {
		return append(opts, goapi.WithMooringUnavailable(craftapps.ReasonLiveRuntimeMissing))
	}
	if !s.cfg.Mooring.Enabled {
		if s.cfg.Mooring.CommandsEnabled {
			s.mooringStartupErr = errors.New("native commands require the enabled Mooring runtime")
		}
		return opts
	}
	lease := s.cfg.Mooring.DeliveryLease()
	if lease < time.Millisecond || lease > 5*time.Second {
		s.mooringStartupErr = errors.New("invalid Mooring delivery lease")
		return opts
	}
	prepared, err := mooringassets.Prepare("")
	if err != nil {
		s.mooringStartupErr = err
		return opts
	}
	// This is the fixed D1 application contract used by the private session
	// bootstrap. An incompatible release must fail before exposing routes.
	if prepared.Manifest.Versions != (mooringassets.Versions{Protocol: "0.4.0", Model: "0.2.0", Engine: "0.10.0"}) {
		_ = prepared.Close()
		s.mooringStartupErr = errors.New("unsupported embedded Mooring versions")
		return opts
	}
	if !s.editor.HasBundle(prepared.Manifest.EditorBundleDigest) {
		_ = prepared.Close()
		s.mooringStartupErr = errors.New("embedded Mooring editor bundle unavailable")
		return opts
	}
	var commands *goapi.MooringCommandHTTPConfig
	if s.cfg.Mooring.CommandsEnabled {
		c := prepared.Manifest.Commands
		if c == nil || c.Format != mooringassets.CommandFormat || c.EngineRevision != mooringassets.CommandEngineRevision || c.ClockPatchSHA256 != mooringassets.CommandClockPatchSHA256 || prepared.CommandHostPath == "" || prepared.CommandEnginePath == "" || !s.editor.HasBundle(c.EditorBundleDigest) {
			_ = prepared.Close()
			s.mooringStartupErr = errors.New("verified native command runtime assets unavailable")
			return opts
		}
		commands = &goapi.MooringCommandHTTPConfig{
			Enabled: true, HostBinary: prepared.CommandHostPath, HostSHA256: c.HostSHA256,
			EngineBinary: prepared.CommandEnginePath, EngineSHA256: c.EngineSHA256,
			EditorBundle: func(r *http.Request) (string, string) { return s.editor.PinnedBundle(r, c.EditorBundleDigest) },
		}
	}
	s.mooringAssets = prepared
	return append(opts, goapi.WithMooringHTTP(goapi.MooringHTTPConfig{
		Enabled:      true,
		Binary:       prepared.Path,
		BinarySHA256: prepared.Manifest.BinarySHA256,
		PublicOrigin: s.cfg.PageStudioOrigin(),
		SDKPrefix:    prepared.Manifest.SDKPrefix,
		DeliveryTTL:  lease,
		Commands:     commands,
		EditorBundle: func(r *http.Request) (string, string) {
			return s.editor.PinnedBundle(r, prepared.Manifest.EditorBundleDigest)
		},
	}))
}

func (s *Server) closeMooringAssets() {
	if s.mooringAssets != nil {
		if err := s.mooringAssets.Close(); err != nil {
			s.logger.Error("Mooring runtime asset cleanup failed", "error", err)
		}
	}
}
