package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/diskusage"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

// Storage check before a crew image build (#5391).
//
// A build writes several gigabytes, and a disk that fills mid-build does not
// only fail the build: the database on the same volume starts failing writes.
// The check runs once per build, after the cache lookup, and refuses the build
// with a message an operator can act on. On the commit path that is before
// anything is pulled or written; on the build-only path the feature archives
// are already in the feature cache by then (they are needed to tell a cache
// hit), and the check precedes the image build. Before refusing it lets image
// reclaim (crew_image_reclaim.go) free what no crew needs, then measures
// again. Where a volume cannot be measured the answer is "unknown" and the
// build proceeds — a guessed number would refuse builds for no reason.

const (
	// buildMinFreeEnv overrides the floor on Docker's storage, in whole GiB.
	// 0 turns that check off. The data-volume floor is not configurable.
	buildMinFreeEnv = "CREWSHIP_BUILD_MIN_FREE_GB"

	// defaultBuildMinFreeBytes is the floor on Docker's storage. A default
	// crew build pulls a ~1.2 GB base, writes ~0.7 GB of feature layers and a
	// ~1 GB commit layer that briefly exists twice (the temp container's
	// writable layer and the committed copy), plus BuildKit's own records.
	defaultBuildMinFreeBytes = int64(4) << 30

	// buildDataVolumeMinFreeBytes is the floor on the volume holding the main
	// database, the same headroom the scheduler keeps before accepting work
	// (work.DefaultMinFreeDiskBytes).
	buildDataVolumeMinFreeBytes = int64(1) << 30
)

// ErrBuildStorage refuses a crew image build for lack of free disk space.
var ErrBuildStorage = errors.New("not enough free disk space to build a crew image")

// buildStorageCheck is the check with its probes injectable. A probe that
// cannot answer is "unknown", never pressure.
type buildStorageCheck struct {
	// dataDir returns the directory of the main database file, or "" when
	// the database has no file.
	dataDir func(ctx context.Context) string
	// Keep the verified sample intact across namespace boundaries.
	imageUsage func(context.Context) (diskusage.Stats, error)
	usage      func(path string) (diskusage.Stats, error)
	// dockerMinFree is the floor on Docker's storage; 0 disables that check.
	dockerMinFree int64
	unknown       func(volume string, err error)
	// reclaim frees images and build cache Crewship no longer needs. A build
	// short of space tries it once before it is refused. Nil skips it.
	reclaim func(ctx context.Context) imageReclaimResult
}

func (c buildStorageCheck) check(ctx context.Context) error {
	if buildingAhead(ctx) {
		return c.measureAhead(ctx)
	}
	err := c.measure(ctx)
	if err == nil || c.reclaim == nil || !errors.Is(err, ErrBuildStorage) {
		return err
	}
	freed := c.reclaim(ctx)
	if again := c.measure(ctx); again != nil {
		return fmt.Errorf("%w (Crewship freed %s of images and build cache it no longer needed; %s)", again, gib(freed.FreedBytes), freed.retained())
	}
	return nil
}

// measureAhead is the check for a build nobody waits for: twice the free space
// an ordinary build needs, and nothing is removed to get it.
func (c buildStorageCheck) measureAhead(ctx context.Context) error {
	c.dockerMinFree *= 2
	if err := c.measure(ctx); err != nil {
		return fmt.Errorf("%w: %w", errNoRoomAhead, err)
	}
	return nil
}

func (c buildStorageCheck) measure(ctx context.Context) error {
	report := func(volume string, err error) {
		if c.unknown != nil {
			c.unknown(volume, err)
		}
	}
	if c.usage == nil {
		report("all", errors.New("filesystem usage probe unavailable"))
		return nil
	}
	if c.dataDir != nil {
		if dir := c.dataDir(ctx); dir != "" {
			st, err := c.usage(dir)
			if err != nil {
				report("Crewship data", err)
			} else if st.FreeBytes < uint64(buildDataVolumeMinFreeBytes) {
				return fmt.Errorf("%w: %s free on the Crewship data volume (%s), at least %s must stay free for the database; free up space and build again",
					ErrBuildStorage, gib(st.FreeBytes), dir, gib(uint64(buildDataVolumeMinFreeBytes)))
			}
		}
	}
	if c.dockerMinFree > 0 && c.imageUsage != nil {
		st, err := c.imageUsage(ctx)
		if err != nil {
			report("Docker image", c.imageStorageDiagnostic(err))
		} else if st.FreeBytes < uint64(c.dockerMinFree) {
			return fmt.Errorf("%w: %s free on Docker's storage (%s), a build needs at least %s (%s); free up space and build again",
				ErrBuildStorage, gib(st.FreeBytes), st.Path, gib(uint64(c.dockerMinFree)), buildMinFreeEnv)
		}
	}
	return nil
}

const podmanGraphRoot = "/var/lib/containers/storage"

var errPodmanCapacity = errors.New("Podman capacity unknown")
var errPrivatePodmanRoot = errors.New("Podman graph root inaccessible")

// The mount table describes this process's namespace. A hidden symlink or a
// separate daemon namespace can put the actual store elsewhere. Only annotate
// the server warning, never supply a path to the build floor or image reclaim.
func (c buildStorageCheck) imageStorageDiagnostic(err error) error {
	if !errors.Is(err, errPrivatePodmanRoot) {
		return err
	}
	table, readErr := readMountinfo()
	if readErr != nil {
		return err
	}
	mount := diskusage.CoveringMount(table, podmanGraphRoot)
	if mount == "" || mount == podmanGraphRoot {
		return err
	}
	st, probeErr := c.usage(mount)
	if probeErr != nil {
		return err
	}
	return fmt.Errorf("%w; graph root capacity unknown; %s free on local covering mount %q", err, gib(st.FreeBytes), mount)
}

// buildFailureAdvice closes the chat message for a failed build with what the
// user can do about it. Only a build that failed on its configuration asks to
// fix the configuration. The error may have been rebuilt from a job's stored
// text, so texts are matched too.
func buildFailureAdvice(err error) string {
	const again = " Then send your message again."
	if err == nil {
		return "Send your message again."
	}
	if errors.Is(err, ErrBuildStorage) || strings.Contains(err.Error(), ErrBuildStorage.Error()) ||
		strings.Contains(strings.ToLower(err.Error()), "no space left on device") {
		return buildStorageAdvice
	}
	if setupfail.IsFixed(err) {
		return "Send your message again."
	}
	failed := setupfail.From(err)
	kind := failed.Kind
	if kind == setupfail.Unknown {
		kind = setupfail.StoredKind(err.Error())
	}
	switch kind {
	case setupfail.Disk:
		return buildStorageAdvice
	case setupfail.Network, setupfail.Checksum, setupfail.Unverified:
		return "Check that the server can reach the internet and the image registry." + again
	case setupfail.Timeout:
		return "Check the server's internet connection and that its container runtime is not overloaded." + again
	case setupfail.Denied:
		if failed.Number > 0 {
			// A command of the crew's own setup was denied something.
			return buildConfigAdvice
		}
		return "Check that the server may use its container runtime and has access to the image registry." + again
	case setupfail.Engine, setupfail.Builder, setupfail.NoOutput:
		return "Check that Docker, or the container runtime this server uses, is running and reachable." + again
	case setupfail.Memory:
		return "Give the build more memory, or let it install less." + again
	case setupfail.Platform:
		return "The server needs Linux on amd64 or arm64 to run this crew."
	case setupfail.NoImage:
		return "Rebuild the environment without cache." + again
	case setupfail.Stopped, setupfail.Internal, setupfail.Unread:
		return "Send your message again."
	case setupfail.Unknown:
		return "Check the devcontainer configuration, and that the server can download images." + again
	case setupfail.Config, setupfail.Privileged, setupfail.LoaderEnv, setupfail.Feature, setupfail.UnsafePath,
		setupfail.NotFound, setupfail.Version, setupfail.NoCLI, setupfail.CLICheck, setupfail.CLIPin:
		return buildConfigAdvice
	}
	// A kind without an advice of its own must not blame the configuration.
	return "Send your message again. If it fails again, ask an administrator to check the server."
}

const (
	buildStorageAdvice = "Free up disk space on the server and send your message again."
	buildConfigAdvice  = "Fix the devcontainer configuration and send your message again."
)

func gib(n uint64) string {
	return strconv.FormatFloat(float64(n)/float64(uint64(1)<<30), 'f', 1, 64) + " GiB"
}

// buildMinFreeFromEnv reads the Docker storage floor. Unset or unparseable
// keeps the default; the second result reports an unusable value.
func buildMinFreeFromEnv() (floor int64, invalid bool) {
	raw, set := os.LookupEnv(buildMinFreeEnv)
	if !set || strings.TrimSpace(raw) == "" {
		return defaultBuildMinFreeBytes, false
	}
	gb, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || gb < 0 || gb > 1<<20 {
		return defaultBuildMinFreeBytes, true
	}
	return int64(gb) << 30, false
}

type dockerStorageFunc func(ctx context.Context) (dockerprovider.DaemonStorageInfo, error)

// measurableDockerRoot is a conservative local graph-driver probe. A local
// Unix endpoint and visible path are prerequisites, not proof for containerd,
// VM storage, thin pools or independently configured snapshotters.
func measurableDockerRoot(ctx context.Context, daemonHost string, storage dockerStorageFunc, stat func(string) error) (string, error) {
	if storage == nil {
		return "", errors.New("daemon storage probe unavailable")
	}
	if !strings.HasPrefix(daemonHost, "unix://") {
		return "", errors.New("daemon is remote or behind a socket proxy")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := storage(ctx)
	if err != nil {
		return "", fmt.Errorf("daemon storage inspection: %w", err)
	}
	if strings.Contains(info.OperatingSystem, "Docker Desktop") {
		return "", errors.New("Docker Desktop image storage is inside a VM")
	}
	if dir := containerdSnapshotRoot(info); dir != "" {
		// Docker's containerd image store keeps layers with the system
		// containerd, not under DockerRootDir. Measure that directory only
		// when it is really there; any other snapshotter stays unknown.
		err := stat(dir)
		if err == nil {
			return dir, nil
		}
		// containerd keeps its root private to root (0700). The mount table
		// still names the filesystem it lives on, which is what gets measured.
		if !errors.Is(err, fs.ErrPermission) {
			return "", fmt.Errorf("containerd snapshot store not accessible: %w", err)
		}
		table, mErr := readMountinfo()
		mount := diskusage.CoveringMount(table, dir)
		if mErr != nil || mount == "" {
			return "", fmt.Errorf("containerd snapshot store not accessible and its filesystem is unknown: %w", err)
		}
		if err := stat(mount); err != nil {
			return "", fmt.Errorf("filesystem of the containerd snapshot store not accessible: %w", err)
		}
		return mount, nil
	}
	if !info.ClassicImageStore() {
		return "", fmt.Errorf("image storage backend %q has no measurable filesystem from daemon info", info.Driver)
	}
	if info.RootDir == "" || !filepath.IsAbs(info.RootDir) {
		return "", errors.New("daemon did not report an absolute storage path")
	}
	if err := stat(info.RootDir); err != nil {
		if daemonHost == "unix:///run/podman/podman.sock" && info.Driver == "overlay" &&
			info.RootDir == podmanGraphRoot && errors.Is(err, fs.ErrPermission) {
			return "", fmt.Errorf("%w: %w", errPrivatePodmanRoot, err)
		}
		return "", fmt.Errorf("daemon storage path not accessible: %w", err)
	}
	return info.RootDir, nil
}

// containerdOverlayfsRoot is where the system containerd's overlayfs
// snapshotter keeps layers, which Docker's containerd image store uses.
const containerdOverlayfsRoot = "/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs"

// readMountinfo returns this process's mount table. Tests substitute it.
var readMountinfo = func() (string, error) {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	return string(raw), err
}

// containerdSnapshotRoot returns the snapshot directory for Docker's
// containerd image store with the overlayfs snapshotter, or "".
func containerdSnapshotRoot(info dockerprovider.DaemonStorageInfo) string {
	if info.Driver != "overlayfs" {
		return ""
	}
	for _, status := range info.DriverStatus {
		if status[0] == "driver-type" && status[1] == "io.containerd.snapshotter.v1" {
			return containerdOverlayfsRoot
		}
	}
	return ""
}

func (h *ProvisioningHandler) measureImageStorage(ctx context.Context) (diskusage.Stats, error) {
	if h.imageStorageUsage != nil {
		return h.imageStorageUsage(ctx)
	}
	if h.docker == nil {
		return diskusage.Stats{}, errors.New("no Docker client; image storage measurement unsupported")
	}
	var info dockerprovider.DaemonStorageInfo
	root, err := measurableDockerRoot(ctx, h.docker.DaemonHost(),
		func(ctx context.Context) (dockerprovider.DaemonStorageInfo, error) {
			var e error
			info, e = dockerprovider.DaemonStorage(ctx, h.docker)
			return info, e
		},
		func(p string) error { _, err := os.Stat(p); return err })
	if info.PodmanSocket != "" && info.ClassicImageStore() && (errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist)) {
		var dataDir string
		if dir, dirErr := database.ResolveDefaultDataDir(); dirErr == nil {
			dataDir = dir.Root
		}
		st, probeErr := dockerutil.PodmanDisk(ctx, info.PodmanSocket, info.RootDir, dataDir)
		if probeErr != nil {
			return diskusage.Stats{}, fmt.Errorf("%w; %w: %w", err, errPodmanCapacity, probeErr)
		}
		return st, nil
	}
	if err != nil {
		return diskusage.Stats{}, err
	}
	return diskusage.Usage(root)
}

func (h *ProvisioningHandler) warnStorageUnknown(err error) {
	h.storageWarning.Do(func() {
		h.logger.Warn("image storage unknown; skipping image build space check and pressure reclaim", "reason", err)
	})
}

// EnableBuildStoragePreflight makes the provisioner check free disk space
// before every build. Called once while routes are wired. Safe with no
// provisioner.
func (h *ProvisioningHandler) EnableBuildStoragePreflight() {
	if h == nil || h.provisioner == nil {
		return
	}
	floor, invalid := buildMinFreeFromEnv()
	if invalid {
		h.logger.Warn("build storage check: unusable setting, keeping the default",
			"setting", buildMinFreeEnv, "default_gib", defaultBuildMinFreeBytes>>30)
	}
	check := buildStorageCheck{
		dataDir: func(ctx context.Context) string {
			if h.db == nil {
				return ""
			}
			var file string
			if err := h.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
				h.logger.Warn("build storage check unknown; continuing without data-volume measurement", "error", err)
				return ""
			}
			if file == "" {
				return ""
			}
			return filepath.Dir(file)
		},
		imageUsage:    h.measureImageStorage,
		reclaim:       h.reclaimImageStorage,
		usage:         diskusage.Usage,
		dockerMinFree: floor,
		unknown: func(volume string, err error) {
			if errors.Is(err, errPodmanCapacity) {
				h.warnStorageUnknown(err)
				return
			}
			h.logger.Warn("build storage check unknown; continuing without this measurement", "volume", volume, "reason", err)
		},
	}
	h.buildStorage = &check
	h.provisioner.SetBuildPreflight(check.check)
}
