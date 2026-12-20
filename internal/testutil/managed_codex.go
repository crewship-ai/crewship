package testutil

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider"
)

// ManagedCodex supplies synthetic build evidence and an offline probe for
// scripted providers. The original provider still handles preflight and CLI exec.
type ManagedCodex struct {
	provider.ContainerProvider
	descriptor managedlaunch.Descriptor
}

func NewManagedCodex(t *testing.T, crew string, c provider.ContainerProvider) *ManagedCodex {
	t.Helper()
	t.Setenv("CREWSHIP_MANAGED_LAUNCH_CREWS", crew)
	return &ManagedCodex{c, managedlaunch.Descriptor{
		Artifact: managedlaunch.Artifact{Path: "/opt/native/codex", SHA256: strings.Repeat("b", 64), Format: "static_elf"},
		ImageID:  "sha256:" + strings.Repeat("a", 64), RevisionID: "fixture", LockSHA256: strings.Repeat("c", 64), Binary: "codex", Version: "0.177.4",
	}}
}

func (m *ManagedCodex) Resolve(context.Context, string, string, string) (*managedlaunch.Descriptor, error) {
	d := m.descriptor
	return &d, nil
}
func (m *ManagedCodex) AttestManagedLaunch(_ context.Context, _ string, d managedlaunch.Descriptor) error {
	if d.Artifact != m.descriptor.Artifact || d.ImageID != m.descriptor.ImageID {
		return provider.ErrSandboxDenied
	}
	return d.Validate()
}
func (m *ManagedCodex) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: id, State: "running", ImageID: m.descriptor.ImageID, Uptime: "2026-01-01T00:00:00Z"}, nil
}
func (*ManagedCodex) SandboxCapabilities() provider.SandboxCapabilities {
	return provider.SandboxCapabilities{Offline: true, MaxLifetime: time.Minute}
}
func (m *ManagedCodex) CreateSandbox(_ context.Context, s provider.SandboxSpec) (provider.SandboxRef, error) {
	if s.ImageID != m.descriptor.ImageID || len(s.Mounts) != 0 {
		return provider.SandboxRef{}, provider.ErrSandboxDenied
	}
	return provider.SandboxRef{ID: s.ID, ImageID: s.ImageID}, nil
}
func (*ManagedCodex) InspectSandbox(_ context.Context, r provider.SandboxRef) (provider.SandboxState, error) {
	return provider.SandboxState{Running: true, ImageID: r.ImageID}, nil
}
func (m *ManagedCodex) ExecSandbox(_ context.Context, _ provider.SandboxRef, s provider.SandboxExec) (provider.SandboxExecResult, error) {
	if len(s.Command) < 2 || s.Command[0] != m.descriptor.Path || s.Command[1] != "sandbox" {
		return provider.SandboxExecResult{}, provider.ErrSandboxDenied
	}
	return provider.SandboxExecResult{Output: "crewship-codex-shell-ok"}, nil
}
func (*ManagedCodex) RemoveSandbox(ctx context.Context, _ provider.SandboxRef) error {
	return ctx.Err()
}
