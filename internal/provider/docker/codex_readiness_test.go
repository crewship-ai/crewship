package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

func TestCodexReadinessLauncherMount(t *testing.T) {
	var p Provider
	p.cfg.SidecarBinaryPath = "/immutable/current"
	m := container.MountPoint{Type: "bind", Destination: managedlaunch.LauncherPath, Source: p.cfg.SidecarBinaryPath}
	if p.checkLauncherMount(nil, "") == nil || p.checkLauncherMount([]container.MountPoint{m}, "") != nil {
		t.Fatal("wrong launcher bind decision before provisioning")
	}
	m.RW = true
	if p.checkLauncherMount([]container.MountPoint{m}, "") == nil {
		t.Fatal("writable launcher accepted")
	}
	m.RW = false
	m.Source = "/immutable/old"
	if p.checkLauncherMount([]container.MountPoint{m}, "") == nil {
		t.Fatal("old launcher accepted")
	}
}
