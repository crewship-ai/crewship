package orchestrator

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

func TestCodexReadinessShellEvidence(t *testing.T) {
	const start = `{"type":"item.started","item":{"type":"command_execution","id":"a","command":"ls"}}`
	const success = `{"type":"item.completed","item":{"type":"command_execution","id":"a","exit_code":0,"status":"completed"}}`
	const end = `{"type":"turn.completed","usage":{"input_tokens":10}}`
	for _, tc := range []struct {
		name, profile, adapter, want string
		lines                        []string
	}{
		{"paired", "FULL", "CODEX_CLI", "shell_verified", []string{start, success, end}},
		{"unpaired", "FULL", "CODEX_CLI", "", []string{success, end}},
		{"incomplete", "FULL", "CODEX_CLI", "", []string{start, success}},
		{"minimal", "MINIMAL", "CODEX_CLI", "", []string{start, success, end}},
		{"other", "FULL", "CLAUDE_CODE", "", []string{start, success, end}},
		{"denied", "CODING", "CODEX_CLI", "blocked", []string{string(codexStderrMarker("CODEX_CLI", []byte("bwrap: Creating new namespace failed: Operation not permitted")))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var o Orchestrator
			var f inBandFailure
			for _, line := range tc.lines {
				parseCodexStreamJSON([]byte(line), f.observe)
			}
			req := AgentRunRequest{CLIAdapter: tc.adapter, ToolProfile: tc.profile, CrewID: "crew", WorkspaceID: "ws", ContainerID: "current", runtimeImageID: "sha256:" + strings.Repeat("a", 64)}
			o.observeCodexShell(req, &f, 0)
			value, ok := o.codexShell.Load(shellScope{"ws", "crew"})
			if ok != (tc.want != "") || ok && value.(shellEvidence).state != tc.want {
				t.Fatalf("got %+v want %q", value, tc.want)
			}
		})
	}
}

type readinessRuntime struct {
	provider.ContainerProvider
	provider.CrewRuntimeUseProvider
	id, image       string
	outer, releases int
}

func (p *readinessRuntime) FindCrewContainer(context.Context, string, string) (string, bool, error) {
	return p.id, true, nil
}
func (p *readinessRuntime) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: p.id, ImageID: p.image, State: "running"}, nil
}
func (p *readinessRuntime) RetainCrewRuntimeUse(_ context.Context, crew, id string) (*provider.RuntimeUse, error) {
	return provider.NewRuntimeUse(crew, id, func() { p.releases++ }), nil
}
func (p *readinessRuntime) AttestCodexOuterSandbox(_ context.Context, _, _ string, d managedlaunch.Descriptor) error {
	if d.OuterSandbox {
		p.outer++
	}
	return nil
}

func TestCodexReadinessBindsObservationToRuntime(t *testing.T) {
	d := launchDescriptor()
	p := &readinessRuntime{id: "one", image: d.ImageID}
	o := &Orchestrator{container: p}
	check := func(outer bool, launch *managedlaunch.Descriptor, want string) {
		t.Helper()
		got := o.InspectCodexRuntime(t.Context(), "ws", "crew", "slug", d.ImageID, outer, launch)
		if !got.Inspected || got.Shell != want {
			t.Fatalf("got %+v want %s", got, want)
		}
	}
	e := shellKey(p.id, p.image, d, true)
	e.state = managedlaunch.ShellVerified
	o.codexShell.Store(shellScope{"ws", "crew"}, e)
	check(true, d, "shell_verified")
	check(false, nil, "")
	d.RevisionID = "r2"
	check(true, d, "")
	d.RevisionID = "r1"
	p.id = "two"
	check(true, d, "")
	if p.outer != 3 || p.releases != 4 {
		t.Fatalf("attestations %d, releases %d", p.outer, p.releases)
	}
}
