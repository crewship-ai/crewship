package api

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/diskusage"
	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/setupfail"
)

const testGiB = uint64(1) << 30

func TestBuildStorageCheck(t *testing.T) {
	errProbe := errors.New("statfs unavailable")
	tests := []struct {
		name        string
		dataDir     string
		dockerRoot  string
		dockerKnown bool
		floor       int64
		free        map[string]uint64
		probeErr    map[string]error
		wantErr     string // substring; "" = build allowed
	}{
		{name: "plenty of room everywhere", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			free: map[string]uint64{"/data": 50 * testGiB, "/var/lib/docker": 50 * testGiB}},
		{name: "data volume below its floor", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			free: map[string]uint64{"/data": testGiB / 2, "/var/lib/docker": 50 * testGiB}, wantErr: "0.5 GiB free on the Crewship data volume (/data)"},
		{name: "data volume exactly at its floor", dataDir: "/data", floor: 4 << 30,
			free: map[string]uint64{"/data": testGiB}},
		{name: "docker storage below its floor", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			free: map[string]uint64{"/data": 50 * testGiB, "/var/lib/docker": 3 * testGiB}, wantErr: "3.0 GiB free on Docker's storage (/var/lib/docker), a build needs at least 4.0 GiB"},
		{name: "docker storage not measurable is unknown, not pressure", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: false, floor: 4 << 30,
			free: map[string]uint64{"/data": 50 * testGiB, "/var/lib/docker": 0}},
		{name: "docker floor disabled", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 0,
			free: map[string]uint64{"/data": 50 * testGiB, "/var/lib/docker": 0}},
		{name: "data volume floor stays when the docker floor is disabled", dataDir: "/data", floor: 0,
			free: map[string]uint64{"/data": 0}, wantErr: "Crewship data volume"},
		{name: "in-memory database has no data volume", dataDir: "", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			free: map[string]uint64{"/var/lib/docker": 50 * testGiB}},
		{name: "a filesystem larger than int64 is not pressure", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			free: map[string]uint64{"/data": 1 << 63, "/var/lib/docker": 1<<64 - 1}},
		{name: "a failing probe is unknown, not pressure", dataDir: "/data", dockerRoot: "/var/lib/docker", dockerKnown: true, floor: 4 << 30,
			probeErr: map[string]error{"/data": errProbe, "/var/lib/docker": errProbe}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := buildStorageCheck{
				dataDir: func(context.Context) string { return tt.dataDir },
				imageUsage: func(context.Context) (diskusage.Stats, error) {
					if !tt.dockerKnown {
						return diskusage.Stats{}, errors.New("not measurable")
					}
					return diskusage.Stats{Path: tt.dockerRoot, FreeBytes: tt.free[tt.dockerRoot]}, tt.probeErr[tt.dockerRoot]
				},
				usage: func(path string) (diskusage.Stats, error) {
					if err := tt.probeErr[path]; err != nil {
						return diskusage.Stats{}, err
					}
					return diskusage.Stats{Path: path, FreeBytes: tt.free[path]}, nil
				},
				dockerMinFree: tt.floor,
			}
			err := check.check(context.Background())
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("build refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrBuildStorage) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want ErrBuildStorage containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestBuildMinFreeFromEnv(t *testing.T) {
	tests := []struct {
		name, value string
		set         bool
		want        int64
		invalid     bool
	}{
		{name: "unset keeps the default", want: defaultBuildMinFreeBytes},
		{name: "blank keeps the default", set: true, value: "  ", want: defaultBuildMinFreeBytes},
		{name: "explicit floor", set: true, value: "10", want: 10 << 30},
		{name: "zero disables", set: true, value: "0", want: 0},
		{name: "negative is unusable", set: true, value: "-1", want: defaultBuildMinFreeBytes, invalid: true},
		{name: "absurdly large is unusable", set: true, value: "1048577", want: defaultBuildMinFreeBytes, invalid: true},
		{name: "text is unusable", set: true, value: "lots", want: defaultBuildMinFreeBytes, invalid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(buildMinFreeEnv, tt.value)
			}
			got, invalid := buildMinFreeFromEnv()
			if got != tt.want || invalid != tt.invalid {
				t.Errorf("buildMinFreeFromEnv() = %d, %t; want %d, %t", got, invalid, tt.want, tt.invalid)
			}
		})
	}
}

func TestMeasurableDockerRoot(t *testing.T) {
	present := func(string) error { return nil }
	absent := func(string) error { return errors.New("no such file or directory") }
	storage := func(root, operatingSystem string, err error) dockerStorageFunc {
		return func(context.Context) (dockerprovider.DaemonStorageInfo, error) {
			return dockerprovider.DaemonStorageInfo{RootDir: root, OperatingSystem: operatingSystem, Driver: "overlay2"}, err
		}
	}
	linux := storage("/var/lib/docker", "Ubuntu 24.04 LTS", nil)
	const socket = "unix:///var/run/docker.sock"
	tests := []struct {
		name    string
		host    string
		storage dockerStorageFunc
		stat    func(string) error
		want    bool
	}{
		{"local engine with visible root", socket, linux, present, true},
		{"no docker client", socket, nil, present, false},
		{"remote daemon over TCP", "tcp://10.0.0.5:2376", linux, present, false},
		{"Docker Desktop keeps its data in a VM", socket, storage("/var/lib/docker", "Docker Desktop", nil), present, false},
		{"root not visible to this process (server in a container, VM-backed runtime)", socket, linux, absent, false},
		{"daemon does not answer", socket, storage("", "", errors.New("unavailable")), present, false},
		{"daemon reports no root", socket, storage("", "Ubuntu 24.04 LTS", nil), present, false},
		{"daemon reports a relative root", socket, storage("docker", "Ubuntu 24.04 LTS", nil), present, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, err := measurableDockerRoot(context.Background(), tt.host, tt.storage, tt.stat)
			ok := err == nil
			if ok != tt.want || (ok && root != "/var/lib/docker") {
				t.Errorf("measurableDockerRoot = %q, %t; want measurable=%t", root, ok, tt.want)
			}
		})
	}
}

// Docker 29's containerd image store keeps layers in the system containerd's
// overlayfs snapshot directory. It is measured there, and only when present.
func TestMeasurableDockerRootFindsContainerdSnapshots(t *testing.T) {
	info := dockerprovider.DaemonStorageInfo{RootDir: "/var/lib/docker", OperatingSystem: "Ubuntu 24.04 LTS", Driver: "overlayfs",
		DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}}
	storage := func(context.Context) (dockerprovider.DaemonStorageInfo, error) { return info, nil }
	var statted []string
	root, err := measurableDockerRoot(t.Context(), "unix:///var/run/docker.sock", storage, func(p string) error { statted = append(statted, p); return nil })
	if err != nil || root != containerdOverlayfsRoot {
		t.Fatalf("root %q, err %v", root, err)
	}
	if len(statted) != 1 || statted[0] != containerdOverlayfsRoot {
		t.Fatalf("statted %v", statted)
	}
	if _, err := measurableDockerRoot(t.Context(), "unix:///var/run/docker.sock", storage, func(string) error { return errors.New("absent") }); err == nil {
		t.Fatal("absent snapshot store measured")
	}

	// A server not running as root cannot enter containerd's 0700 root; the
	// filesystem holding it is found in the mount table instead.
	saved := readMountinfo
	t.Cleanup(func() { readMountinfo = saved })
	readMountinfo = func() (string, error) {
		return "22 1 8:1 / / rw - ext4 /dev/sda1 rw\n30 22 8:2 / /boot rw - ext4 /dev/sda2 rw", nil
	}
	denied := func(p string) error {
		if p == containerdOverlayfsRoot {
			return fs.ErrPermission
		}
		return nil
	}
	if root, err := measurableDockerRoot(t.Context(), "unix:///var/run/docker.sock", storage, denied); err != nil || root != "/" {
		t.Fatalf("root %q, err %v", root, err)
	}
}

func TestBuildFailureAdvice(t *testing.T) {
	storage := "Free up disk space on the server and send your message again."
	config := "Fix the devcontainer configuration and send your message again."
	again := " Then send your message again."
	registry := "Check that the server can reach the internet and the image registry." + again
	access := "Check that the server may use its container runtime and has access to the image registry." + again
	engine := "Check that Docker, or the container runtime this server uses, is running and reachable." + again
	slow := "Check the server's internet connection and that its container runtime is not overloaded." + again
	unknown := "Check the devcontainer configuration, and that the server can download images." + again
	stored := func(kind setupfail.Kind) error {
		return errors.New((&setupfail.Error{Step: "build", Kind: kind}).Error())
	}
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"storage refusal", fmt.Errorf("provision: %w: 3.0 GiB free", ErrBuildStorage), storage},
		{"storage refusal rebuilt from a job's stored text", errors.New("build failed: provision: " + ErrBuildStorage.Error() + ": 3.0 GiB free"), storage},
		{"a build that ran out of space part-way", errors.New("build failed: committing container: write /var/lib/docker/overlay2/x: No space left on device"), storage},
		{"an ordinary build failure", errors.New("build failed: docker build failed for crewship-feat:abc: exit status 1"), unknown},
		{"a registry that does not resolve", errors.New("pull ghcr.io/x/y: dial tcp: lookup ghcr.io: no such host"), registry},
		{"a registry that refuses", errors.New("pull x/y: pull access denied for x/y, repository does not exist"), access},
		{"a socket that refuses", errors.New("permission denied while trying to connect to the Docker daemon socket"), access},
		{"a pull that ran out of time", fmt.Errorf("pull x/y: %w", context.DeadlineExceeded), slow},
		{"an engine that is silent", &setupfail.Error{Kind: setupfail.Engine}, engine},
		{"a build tool without output", setupfail.Build("build", "", errors.New("exit status 1")), engine},
		{"a setup command without rights", setupfail.Exit("postCreateCommand", "", 1, "mkdir /x: Permission denied", nil).At(1, 2), config},
		{"an invalid configuration", &setupfail.Error{Kind: setupfail.Config}, config},
		{"an image that does not exist", errors.New("pull x/y:z: manifest unknown"), config},
		{"stored: network", stored(setupfail.Network), registry},
		{"stored: denied", stored(setupfail.Denied), access},
		{"stored: disk", stored(setupfail.Disk), storage},
		{"stored: configuration", stored(setupfail.Config), config},
		{"stored: CLI version not read", stored(setupfail.Unread), "Send your message again."},
		{"no build slot", errors.New(setupfail.NoBuildSlot), "Send your message again."},
		{"no error", nil, "Send your message again."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildFailureAdvice(tt.err); got != tt.want {
				t.Errorf("buildFailureAdvice = %q, want %q", got, tt.want)
			}
		})
	}
}

// Every kind of failure has an advice, and only the kinds listed here blame the
// configuration. A kind added later belongs in the list or gets its own advice.
func TestBuildFailureAdviceForEveryKind(t *testing.T) {
	config := map[string]bool{
		"Config": true, "Privileged": true, "LoaderEnv": true, "Feature": true, "UnsafePath": true,
		"NotFound": true, "Version": true, "NoCLI": true, "CLICheck": true, "CLIPin": true,
	}
	file, err := parser.ParseFile(token.NewFileSet(), "../setupfail/setupfail.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]setupfail.Kind{"a kind nobody knows": "brand_new"}
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Values) != 1 {
			return true
		}
		if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "Kind" {
			return true
		}
		if lit, ok := spec.Values[0].(*ast.BasicLit); ok {
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			kinds[spec.Names[0].Name] = setupfail.Kind(value)
		}
		return true
	})
	if len(kinds) < 25 {
		t.Fatalf("found only %d kinds", len(kinds))
	}
	for name, kind := range kinds {
		got := buildFailureAdvice(&setupfail.Error{Kind: kind})
		if got == "" || strings.HasPrefix(got, "Fix the devcontainer configuration") != config[name] {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// The data-volume probe reads the main database's directory from SQLite.
func TestEnableBuildStoragePreflightFindsTheDatabaseDirectory(t *testing.T) {
	db := setupTestDB(t)
	var file string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		t.Fatalf("pragma_database_list: %v", err)
	}
	h := &ProvisioningHandler{db: db, logger: newTestLogger(), provisioner: devcontainer.NewProvisioner(nil, nil, nil, nil)}
	h.EnableBuildStoragePreflight()
	if !h.provisioner.HasBuildPreflight() {
		t.Fatal("no build preflight installed")
	}
	// An in-memory test database has no file: the probe must answer "no
	// data volume" rather than measure the working directory.
	if file == "" {
		return
	}
	if _, err := os.Stat(filepath.Dir(file)); err != nil {
		t.Errorf("database directory %q is not a real directory: %v", filepath.Dir(file), err)
	}
}

func TestBuildStorageUnknownIsReportedAndDoesNotProbeWrongFilesystem(t *testing.T) {
	t.Parallel()
	reported := map[string]error{}
	check := buildStorageCheck{
		dataDir: func(context.Context) string { return "/data" },
		imageUsage: func(context.Context) (diskusage.Stats, error) {
			return diskusage.Stats{}, errors.New("containerd store path unknown")
		},
		dockerMinFree: 4 << 30,
		usage: func(p string) (diskusage.Stats, error) {
			if p != "/data" {
				t.Fatalf("unexpected filesystem probe: %s", p)
			}
			return diskusage.Stats{}, errors.New("statfs denied")
		},
		unknown: func(volume string, err error) { reported[volume] = err },
	}
	if err := check.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(reported) != 2 || reported["Crewship data"] == nil || reported["Docker image"] == nil {
		t.Fatalf("unknown measurements were not reported: %v", reported)
	}
}

func TestMeasurableDockerRootRejectsSplitAndUnrecognisedBackends(t *testing.T) {
	t.Parallel()
	for _, info := range []dockerprovider.DaemonStorageInfo{
		{Driver: "overlayfs"},
		{Driver: "overlay2", DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}}},
		{Driver: "future-snapshotter"},
		{Driver: "devicemapper"},
		{Driver: "zfs"},
		{Driver: "btrfs"},
		{},
	} {
		info.RootDir = "/var/lib/docker"
		root, err := measurableDockerRoot(t.Context(), "unix:///var/run/docker.sock",
			func(context.Context) (dockerprovider.DaemonStorageInfo, error) { return info, nil },
			func(string) error { t.Fatal("must not stat a guessed image-store filesystem"); return nil })
		if err == nil || root != "" {
			t.Fatalf("backend %+v measured as %q: %v", info, root, err)
		}
	}
}

func TestPodmanGraphRootDiagnostic(t *testing.T) {
	const socket = "unix:///run/podman/podman.sock"
	const root = "/var/lib/containers/storage"
	const table = "1 0 8:1 / / rw - ext4 /dev/a rw\n2 1 8:2 / /var/lib rw - ext4 /dev/b rw"
	saved := readMountinfo
	t.Cleanup(func() { readMountinfo = saved })
	for _, tt := range []struct {
		name, host, dir, driver, mounts string
		probeErr, usageErr              error
		wantHint                        bool
	}{
		{"local graph root", socket, root, "overlay", table, fs.ErrPermission, nil, true},
		{"root filesystem", socket, root, "overlay", strings.SplitN(table, "\n", 2)[0], fs.ErrPermission, nil, true},
		{"no mount", socket, root, "overlay", "", fs.ErrPermission, nil, false},
		{"mount unreadable", socket, root, "overlay", table, fs.ErrPermission, fs.ErrPermission, false},
		{"remote", "tcp://example.invalid:2376", root, "overlay", table, fs.ErrPermission, nil, false},
		{"other socket", "unix:///var/run/docker.sock", root, "overlay", table, fs.ErrPermission, nil, false},
		{"other driver", socket, root, "overlay2", table, fs.ErrPermission, nil, false},
		{"custom root", socket, "/srv/store", "overlay", table, fs.ErrPermission, nil, false},
		{"missing", socket, root, "overlay", table, fs.ErrNotExist, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			readMountinfo = func() (string, error) { return tt.mounts, nil }
			var diagnostic error
			check := buildStorageCheck{
				dockerMinFree: defaultBuildMinFreeBytes,
				imageUsage: func(ctx context.Context) (diskusage.Stats, error) {
					dir, err := measurableDockerRoot(ctx, tt.host, func(context.Context) (dockerprovider.DaemonStorageInfo, error) {
						return dockerprovider.DaemonStorageInfo{RootDir: tt.dir, Driver: tt.driver}, nil
					}, func(string) error { return tt.probeErr })
					if dir != "" || err == nil {
						t.Fatalf("reclaim probe returned %q, %v", dir, err)
					}
					return diskusage.Stats{}, err
				},
				usage: func(path string) (diskusage.Stats, error) {
					if path != diskusage.CoveringMount(tt.mounts, root) || (!tt.wantHint && tt.usageErr == nil) {
						t.Fatalf("unexpected usage probe %q", path)
					}
					return diskusage.Stats{FreeBytes: testGiB}, tt.usageErr
				},
				unknown: func(_ string, err error) { diagnostic = err },
				reclaim: func(context.Context) imageReclaimResult {
					t.Fatal("diagnostic triggered reclaim")
					return imageReclaimResult{}
				},
			}
			if err := check.check(t.Context()); err != nil {
				t.Fatalf("diagnostic reached build response: %v", err)
			}
			if diagnostic == nil || strings.Contains(diagnostic.Error(), "graph root capacity unknown; 1.0 GiB free on local covering mount") != tt.wantHint {
				t.Fatalf("unexpected diagnostic: %v", diagnostic)
			}
		})
	}
}

func TestBuildStorageUsesVerifiedImageSample(t *testing.T) {
	calls := 0
	check := buildStorageCheck{
		dockerMinFree: 4 << 30,
		imageUsage: func(context.Context) (diskusage.Stats, error) {
			calls++
			return diskusage.Stats{Path: "/", TotalBytes: 100 << 30, FreeBytes: 1 << 30}, nil
		},
		usage: func(string) (diskusage.Stats, error) {
			t.Fatal("second path lookup could measure a different mount")
			return diskusage.Stats{}, nil
		},
	}
	if err := check.check(t.Context()); !errors.Is(err, ErrBuildStorage) || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
