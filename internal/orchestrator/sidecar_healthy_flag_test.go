package orchestrator

// AgentRunRequest.sidecarHealthy lets the MCP writers skip their own /health
// probe (one exec plus a forced preflight flush). It is only safe because
// ensureSidecar sets it exactly when THIS run confirmed a healthy sidecar.
// These tests pin both set sites and the cases that must leave it false; the
// preflight exec-count tests only ever see a request with the flag already set.

import (
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// sidecarFlagOrch scripts a crew container whose /health probe answers with
// health ("" = nothing listening) and whose sidecar launch either reports the
// ready line or fails with launchErr.
func sidecarFlagOrch(t *testing.T, health string, launchErr error) *Orchestrator {
	t.Helper()
	c := &covContainer{route: func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if strings.Contains(strings.Join(cfg.Cmd, " "), "127.0.0.1:9119/health") {
			return covResult("health", health), nil
		}
		if strings.Contains(covStdin(cfg), "crewship-sidecar --addr") {
			if launchErr != nil {
				return nil, launchErr
			}
			return covResult("sidecar-start", sidecarReadyLine+"\n"), nil
		}
		return nil, nil
	}}
	o := New(c, newMemState(), covQuietLogger())
	o.SetSidecarEnabled(true)
	o.SetIPCConfig("http://crewshipd:8080", "master")
	return o
}

func sidecarFlagRequest() AgentRunRequest {
	return AgentRunRequest{
		AgentID: "agent", AgentSlug: "agent", RunID: "run-one", WorkspaceID: "ws",
		CrewID: "crew", ContainerID: "container", CLIAdapter: "CLAUDE_CODE", NetworkMode: "free",
	}
}

func TestEnsureSidecar_SetsSidecarHealthyOnlyAfterHealthySettle(t *testing.T) {
	t.Run("settled sidecar sets the flag", func(t *testing.T) {
		o := sidecarFlagOrch(t, "", nil)
		req := sidecarFlagRequest()
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err != nil {
			t.Fatalf("ensureSidecar: %v", err)
		}
		if !req.sidecarHealthy {
			t.Fatal("sidecarHealthy = false after a settle that confirmed the sidecar ready; the MCP writers would probe /health again")
		}
	})
	t.Run("failed settle leaves the flag false", func(t *testing.T) {
		o := sidecarFlagOrch(t, "", errors.New("exec refused"))
		req := sidecarFlagRequest()
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err == nil {
			t.Fatal("ensureSidecar succeeded although the sidecar launch failed")
		}
		if req.sidecarHealthy {
			t.Fatal("sidecarHealthy = true although settleSidecar failed")
		}
	})
	t.Run("non-Bedrock SkipSidecar worker leaves the flag false", func(t *testing.T) {
		o := sidecarFlagOrch(t, `{"status":"ok","network_mode":"free","config_fingerprint":"parent"}`, nil)
		req := sidecarFlagRequest()
		req.SkipSidecar = true
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err != nil {
			t.Fatalf("ensureSidecar: %v", err)
		}
		if req.sidecarHealthy {
			t.Fatal("sidecarHealthy = true for a SkipSidecar worker that confirmed nothing; it must keep the live probe")
		}
	})
}

func TestEnsureSidecar_BedrockPeerSetsSidecarHealthyAfterItsCheck(t *testing.T) {
	healthy := `{"status":"ok","network_mode":"free","config_fingerprint":"parent-fingerprint"}`
	peer := func() AgentRunRequest {
		req := bedrockRunFixture(t)
		req.SkipSidecar = true
		req.AgentID = "peer"
		req.RunID = "peer-run"
		req.WorkspaceID = "ws"
		req.CrewID = "crew"
		req.ContainerID = "container"
		return req
	}
	t.Run("healthy matching sidecar sets the flag", func(t *testing.T) {
		o := sidecarFlagOrch(t, healthy, nil)
		req := peer()
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err != nil {
			t.Fatalf("ensureSidecar: %v", err)
		}
		if !req.sidecarHealthy {
			t.Fatal("sidecarHealthy = false after the Bedrock peer check passed")
		}
	})
	t.Run("network mode mismatch leaves the flag false", func(t *testing.T) {
		o := sidecarFlagOrch(t, healthy, nil)
		req := peer()
		req.NetworkMode = "restricted"
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err == nil {
			t.Fatal("mismatched peer policy accepted")
		}
		if req.sidecarHealthy {
			t.Fatal("sidecarHealthy = true although the Bedrock peer check failed")
		}
	})
	t.Run("no sidecar leaves the flag false", func(t *testing.T) {
		o := sidecarFlagOrch(t, "", nil)
		req := peer()
		if _, err := o.ensureSidecar(t.Context(), &req, nil, req.RunID); err == nil {
			t.Fatal("peer accepted without a healthy sidecar")
		}
		if req.sidecarHealthy {
			t.Fatal("sidecarHealthy = true with no sidecar answering")
		}
	})
}
