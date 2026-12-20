package docker

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
	"github.com/crewship-ai/crewship/internal/provider/runtimestage"
)

// Podman can echo the requested path for regular files and directories.
func (p *Provider) unaliasedPath(stat container.PathStat, target string) bool {
	return stat.Mode&os.ModeSymlink == 0 && (stat.LinkTarget == "" || (p.detected.Runtime == "podman" && stat.LinkTarget == target))
}

func covers(a, b string) bool {
	return a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/") || a == "/"
}

// AttestManagedLaunch is Docker metadata/file-stat inspection, never an
// in-container PATH probe. The orchestrator holds the matching RuntimeUse.
func (p *Provider) AttestManagedLaunch(ctx context.Context, id string, d managedlaunch.Descriptor) error {
	if err := managedLauncherServerUIDError(os.Geteuid()); err != nil {
		return err
	}
	return p.attestManagedLaunch(ctx, id, d, safeLauncherOwner, safeLauncherDirectory)
}

// attestManagedLaunch separates runtime validation from the host trust policy.
// Production always enters through AttestManagedLaunch and its UID refusal;
// unit fixtures can validate Docker controls under otherwise unsupported UIDs.
func (p *Provider) attestManagedLaunch(ctx context.Context, id string, d managedlaunch.Descriptor, owner, directory func(os.FileInfo) bool) error {
	denied := errors.New("managed launch: runtime/image/launcher attestation failed")
	if d.Validate() != nil || p.cfg.SidecarBinaryPath == "" {
		return denied
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cli, err := p.runtimeInspectionClient()
	if err != nil {
		return err
	}
	if cli != p.client {
		defer cli.Close()
	}
	got, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return denied
	}
	c := got.Container
	h := c.HostConfig
	if c.ID != id || dockerutil.ConfigImageID(c.Image) != d.ImageID || c.State == nil || !c.State.Running || h == nil ||
		!h.ReadonlyRootfs || h.Privileged || len(h.CapAdd) != 0 || len(h.Devices) != 0 || len(h.DeviceRequests) != 0 ||
		(!slices.Contains(h.SecurityOpt, "no-new-privileges") && !slices.Contains(h.SecurityOpt, "no-new-privileges:true")) {
		return denied
	}
	// Docker can omit HostConfig.Tmpfs destinations from Mounts. They can
	// obscure trusted code even when the image root is read-only.
	for destination := range h.Tmpfs {
		if path.Clean(destination) != destination || !path.IsAbs(destination) || covers(destination, d.Path) || covers(destination, managedlaunch.LauncherPath) {
			return denied
		}
	}
	if err := p.checkLauncherMount(c.Mounts, d.Path); err != nil {
		return err
	}
	// An image symlink ancestor could map /usr or /opt into a writable home
	// even when no mount's textual destination overlaps. Reject these aliases.
	parents := map[string]bool{}
	for _, executable := range []string{d.Path, managedlaunch.LauncherPath} {
		for dir := path.Dir(executable); dir != "/"; dir = path.Dir(dir) {
			parents[dir] = true
			if len(parents) > 32 {
				return denied
			}
		}
	}
	// The FIRST process must already be immune to loader injection. Merely
	// clearing LD_* after starting a dynamic image wrapper would be too late.
	f, err := os.Open(p.cfg.SidecarBinaryPath)
	if err != nil {
		return denied
	}
	defer f.Close()
	hostArtifact, err := managedlaunch.CaptureFile("/opt/crewship/launcher", f)
	if err != nil {
		return denied
	}
	// Require immutable, digest-addressed staging. Fixed-name binds may hold
	// an older inode, even when the archive API returns the current host file.
	if filepath.Base(p.cfg.SidecarBinaryPath) != runtimestage.SidecarFileName+"-"+hostArtifact.SHA256 {
		return errors.New("managed launch: recreate runtime with immutable launcher staging required")
	}
	info, err := os.Lstat(p.cfg.SidecarBinaryPath)
	parent, parentErr := os.Lstat(filepath.Dir(p.cfg.SidecarBinaryPath))
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0222 != 0 || !owner(info) || parentErr != nil || !directory(parent) {
		return denied
	}
	if p.relabelCrewBinds() {
		opened, err := f.Stat()
		if err != nil || !os.SameFile(info, opened) {
			return denied
		}
		if err := verifyPodmanMountedFile(ctx, cli, c, parents, managedlaunch.LauncherPath, opened); err != nil {
			return err
		}
	} else {
		for dir := range parents {
			st, err := p.client.ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: dir})
			if err != nil || !st.Stat.Mode.IsDir() || !p.unaliasedPath(st.Stat, dir) {
				return denied
			}
		}
		// Secondary consistency check; archive reads do not attest live bind inodes.
		copied, err := p.client.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: managedlaunch.LauncherPath})
		if err != nil {
			return denied
		}
		defer copied.Content.Close()
		if managedlaunch.VerifyArchiveFile(copied.Content, path.Base(managedlaunch.LauncherPath), f) != nil {
			return denied
		}
	}
	expected := p.ExpectedSidecarHash()
	if expected == "" || !strings.HasPrefix(hostArtifact.SHA256, expected) {
		return denied
	}
	return nil
}

// Use the authenticated Podman connection for containers that require local
// SELinux relabel checks. Other engines may live in a different VM.
func (p *Provider) runtimeInspectionClient() (*client.Client, error) {
	if p.relabelCrewBinds() {
		return dockerutil.NewLocalPodmanClient(p.client, nil)
	}
	return p.client, nil
}

// Readiness can check the launcher bind even before the executable is known.
// Admission always checks both paths as part of full runtime attestation.
func (p *Provider) checkLauncherMount(mounts []container.MountPoint, executable string) error {
	denied := errors.New("managed launch: runtime/image/launcher attestation failed")
	launcherBound := false
	for _, mount := range mounts {
		if mount.Destination == managedlaunch.LauncherPath {
			if mount.Source != p.cfg.SidecarBinaryPath {
				return errors.New("managed launch: recreate runtime with current immutable launcher generation required")
			}
			if mount.RW || mount.Type != "bind" {
				return denied
			}
			launcherBound = true
			continue
		}
		if path.Clean(mount.Destination) != mount.Destination || (executable != "" && covers(mount.Destination, executable)) || covers(mount.Destination, managedlaunch.LauncherPath) {
			return denied
		}
	}
	if !launcherBound || p.cfg.SidecarBinaryPath == "" {
		return denied
	}
	return nil
}
