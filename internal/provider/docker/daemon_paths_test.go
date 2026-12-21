package docker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const (
	testServerRoot = "/var/lib/crewship"
	testDaemonRoot = "/var/lib/docker/volumes/crewship_crewship-data/_data"
)

func composeMap() *daemonPathMap {
	return newDaemonPathMap([]pathPair{
		{server: testServerRoot, daemon: testDaemonRoot, volume: "crewship_crewship-data"},
		{server: "/etc/hostname", daemon: "/var/lib/docker/containers/abc/hostname"},
	}, []string{testServerRoot})
}

func TestDaemonPathMap(t *testing.T) {
	m := composeMap()
	for _, tc := range []struct{ in, want, err string }{
		{in: testServerRoot + "/.runtime/crewship-sidecar", want: testDaemonRoot + "/.runtime/crewship-sidecar"},
		{in: testServerRoot, want: testDaemonRoot},
		// Outside the storage roots: an operator's host path stays as it is.
		{in: "/srv/shared", want: "/srv/shared"},
		{in: "/var/run/docker.sock", want: "/var/run/docker.sock"},
		// A sibling with a common prefix is not under the root.
		{in: "/var/lib/crewship-other/x", want: "/var/lib/crewship-other/x"},
		{in: "relative", want: "relative"},
	} {
		if got := m.toDaemon(tc.in); got != tc.want {
			t.Errorf("toDaemon(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
	if got := m.toServer(testDaemonRoot + "/crews/a/workspace"); got != testServerRoot+"/crews/a/workspace" {
		t.Errorf("toServer = %q", got)
	}
	if got := m.toServer("/srv/shared"); got != "/srv/shared" {
		t.Errorf("toServer of an unmapped path = %q", got)
	}
	// The server's other mounts are not storage: /etc/hostname stays.
	if got := m.toDaemon("/etc/hostname"); got != "/etc/hostname" {
		t.Errorf("non-storage mount translated: %q", got)
	}
}

func TestDaemonPathMapIdentity(t *testing.T) {
	var native *daemonPathMap
	if !native.identity() {
		t.Fatal("nil map must be the identity")
	}
	same := newDaemonPathMap([]pathPair{{server: testServerRoot, daemon: testServerRoot}}, []string{testServerRoot})
	if !same.identity() {
		t.Fatal("a bind at the same path must be the identity")
	}
	if composeMap().identity() {
		t.Fatal("a named volume is not the identity")
	}
	// The more specific mount wins.
	nested := newDaemonPathMap([]pathPair{
		{server: "/var/lib", daemon: "/host/lib"},
		{server: testServerRoot, daemon: "/data"},
	}, []string{testServerRoot})
	if got := nested.toDaemon(testServerRoot + "/x"); got != "/data/x" {
		t.Fatalf("nested = %q", got)
	}
}

const (
	selfID    = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	foreignID = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func fakeFiles(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if v, ok := m[name]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
}

func fixedHostname(h string) func() (string, error) { return func() (string, error) { return h, nil } }

func TestSelfContainerCandidates(t *testing.T) {
	docker := "1 0 0:1 / / rw - overlay overlay rw\n" +
		"2 1 8:1 /var/lib/docker/containers/" + selfID + "/hostname /etc/hostname rw - ext4 /dev/sda1 rw\n"
	// Podman without --privileged: no id in .containerenv, userdata in mountinfo.
	podman := "2 1 0:40 /containers/storage/overlay-containers/" + selfID + "/userdata/hostname /etc/hostname rw - tmpfs tmpfs rw\n"
	for name, tc := range map[string]struct {
		files map[string]string
		host  string
		want  []string
	}{
		"docker":              {map[string]string{"/proc/self/mountinfo": docker}, "", []string{selfID}},
		"podman containerenv": {map[string]string{"/run/.containerenv": "engine=\"podman\"\nid=\"" + selfID + "\"\n"}, "", []string{selfID}},
		"podman unprivileged": {map[string]string{"/run/.containerenv": "engine=\"podman\"\n", "/proc/self/mountinfo": podman}, "", []string{selfID}},
		"hostname last":       {map[string]string{"/proc/self/mountinfo": docker}, "0123456789ab", []string{selfID, "0123456789ab"}},
		"native":              {map[string]string{"/proc/self/mountinfo": "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n"}, "", nil},
	} {
		got := selfContainerCandidates(fakeFiles(tc.files), fixedHostname(tc.host))
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: candidates = %v, want %v", name, got, tc.want)
		}
	}
}

// Discovery accepts a map only from a container that inspects and mounts the
// storage root; everything else keeps the identity.
func TestDiscoverDaemonPaths(t *testing.T) {
	d := &pathDaemon{}
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	cli, _, err := providerClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	ctx := context.Background()
	roots := []string{testServerRoot}
	ownMount := "3 1 8:1 " + testDaemonRoot + " " + testServerRoot + " rw - ext4 /dev/sda1 rw\n"
	none := fakeFiles(map[string]string{"/proc/self/mountinfo": ownMount})

	m, err := discoverDaemonPaths(ctx, cli, true, roots, none, fixedHostname(selfID[:12]))
	if err != nil || m == nil || m.identity() {
		t.Fatalf("own container: %+v, %v", m, err)
	}
	if got := m.toDaemon(testServerRoot + "/x"); got != testDaemonRoot+"/x" {
		t.Fatalf("own container map: %q", got)
	}
	for name, host := range map[string]string{
		// DinD or a remote daemon: the daemon does not know this container.
		"not found": "missing00000",
		// A sibling sharing the network namespace (and so the hostname).
		"foreign container": foreignID[:12],
	} {
		if m, err := discoverDaemonPaths(ctx, cli, true, roots, none, fixedHostname(host)); m != nil || err == nil {
			t.Errorf("%s: map %+v, err %v; want identity with a reason", name, m, err)
		}
	}
	if m, err := discoverDaemonPaths(ctx, cli, false, roots, none, fixedHostname(selfID[:12])); m != nil || err != nil {
		t.Errorf("native: %+v, %v", m, err)
	}
	// The foreign candidate first, then the right one: the right one wins.
	mi := ownMount + "2 1 8:1 /var/lib/docker/containers/" + foreignID + "/hostname /etc/hostname rw - ext4 /dev/sda1 rw\n"
	if m, err := discoverDaemonPaths(ctx, cli, true, roots, fakeFiles(map[string]string{"/proc/self/mountinfo": mi}), fixedHostname(selfID[:12])); err != nil || m == nil {
		t.Errorf("foreign then own: %+v, %v", m, err)
	}
}

// The inspected mount of the storage root must be the one this process sees.
func TestDaemonPathMapMatchesOwnMounts(t *testing.T) {
	m := composeMap()
	for name, tc := range map[string]struct {
		mountinfo string
		ok        bool
	}{
		"same volume":                {"3 1 8:1 " + testDaemonRoot + " /var/lib/crewship rw - ext4 /dev/sda1 rw", true},
		"docker on its own fs":       {"3 1 8:2 /volumes/crewship_crewship-data/_data /var/lib/crewship rw - ext4 /dev/sdb1 rw", true},
		"volumes dir on its own fs":  {"3 1 8:3 /crewship_crewship-data/_data /var/lib/crewship rw - ext4 /dev/sdc1 rw", true},
		"volumes dir fs, other name": {"3 1 8:3 /other/_data /var/lib/crewship rw - ext4 /dev/sdc1 rw", false},
		"whole filesystem (no info)": {"3 1 0:50 / /var/lib/crewship rw - tmpfs tmpfs rw", true},
		"another volume, same path":  {"3 1 8:1 /var/lib/docker/volumes/other/_data /var/lib/crewship rw - ext4 /dev/sda1 rw", false},
		// Real line from an OrbStack VM (Docker 29, /var/lib/docker on a btrfs
		// subvolume): rootfs is a directory inside the subvolume, so the root
		// ends with the source only after the subvol prefix is dropped.
		"btrfs orbstack":                 {"573 560 0:38 /scon/containers/01MAAZPN9VGTV28CPTCGRHAYS0/rootfs/var/lib/docker/volumes/crewship_crewship-data/_data /var/lib/crewship rw,noatime master:81 - btrfs /dev/vdb1 rw,nodatasum,nodatacow,ssd,discard,space_cache=v2,subvolid=291,subvol=/scon/containers/01MAAZPN9VGTV28CPTCGRHAYS0", true},
		"btrfs orbstack, another volume": {"573 560 0:38 /scon/containers/01MAAZPN9VGTV28CPTCGRHAYS0/rootfs/var/lib/docker/volumes/other/_data /var/lib/crewship rw,noatime master:81 - btrfs /dev/vdb1 rw,subvolid=291,subvol=/scon/containers/01MAAZPN9VGTV28CPTCGRHAYS0", false},
		// btrfs: the root starts with the subvolume named by subvol=.
		"btrfs subvolume": {"3 1 0:31 /scon/containers/docker/var/lib/docker/volumes/crewship_crewship-data/_data /var/lib/crewship rw,relatime - btrfs /dev/vdb1 rw,compress=zstd:3,space_cache=v2,subvolid=258,subvol=/scon/containers/docker", true},
		// btrfs without a usable subvol option: the root is longer than the source.
		"btrfs root longer":     {"3 1 0:31 /@/var/lib/docker/volumes/crewship_crewship-data/_data /var/lib/crewship rw - btrfs /dev/vdb1 rw,subvolid=5", true},
		"btrfs, another volume": {"3 1 0:31 /scon/containers/docker/var/lib/docker/volumes/other/_data /var/lib/crewship rw - btrfs /dev/vdb1 rw,subvolid=258,subvol=/scon/containers/docker", false},
		// A look-alike that only matches inside a component is refused.
		"suffix inside a component": {"3 1 8:1 /x_data /var/lib/crewship rw - ext4 /dev/sda1 rw", false},
		"no mount at the root":      {"1 0 8:1 / / rw - ext4 /dev/sda1 rw", false},
	} {
		err := m.matchesOwnMounts(mountinfoRoots([]byte(tc.mountinfo + "\n")))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, tc.ok)
		}
	}
	// Rootless Podman on a btrfs home subvolume.
	podman := newDaemonPathMap([]pathPair{{server: testServerRoot, daemon: "/home/u/.local/share/containers/storage/volumes/crewship-data/_data", volume: "crewship-data"}}, []string{testServerRoot})
	line := "3 1 0:40 /home/u/.local/share/containers/storage/volumes/crewship-data/_data /var/lib/crewship rw - btrfs /dev/sda2 rw,subvolid=257,subvol=/home\n"
	if err := podman.matchesOwnMounts(mountinfoRoots([]byte(line))); err != nil {
		t.Errorf("rootless Podman on a btrfs home subvolume: %v", err)
	}

	// Candidates whose inspected mount is not this process's, from review:
	// a common end that names no particular data is not enough.
	for name, tc := range map[string]struct {
		pair pathPair
		line string
	}{
		"bind /data under /a/data": {
			pathPair{server: testServerRoot, daemon: "/data"},
			"3 1 8:1 /a/data /var/lib/crewship rw - ext4 /dev/sda1 rw"},
		"btrfs volume, source /_data": {
			pathPair{server: testServerRoot, daemon: "/_data", volume: "crewship-data"},
			"3 1 0:31 /sub/var/lib/docker/volumes/crewship-data/_data /var/lib/crewship rw - btrfs /dev/vdb1 rw,subvolid=258,subvol=/sub"},
		"root /_data, another volume": {
			pathPair{server: testServerRoot, daemon: "/var/lib/docker/volumes/other/_data", volume: "other"},
			"3 1 8:2 /_data /var/lib/crewship rw - ext4 /dev/sdb1 rw"},
		"volume of another name, same tail": {
			pathPair{server: testServerRoot, daemon: "/var/lib/docker/volumes/other/_data", volume: "other"},
			"3 1 8:1 /var/lib/docker/volumes/crewship_crewship-data/_data /var/lib/crewship rw - ext4 /dev/sda1 rw"},
	} {
		m := newDaemonPathMap([]pathPair{tc.pair}, []string{testServerRoot})
		if err := m.matchesOwnMounts(mountinfoRoots([]byte(tc.line + "\n"))); err == nil {
			t.Errorf("%s: accepted, want refused", name)
		}
	}
	// A bind mount matches on a common end of two or more components.
	bind := newDaemonPathMap([]pathPair{{server: testServerRoot, daemon: "/srv/crewship/data"}}, []string{testServerRoot})
	for line, ok := range map[string]bool{
		"3 1 8:1 /srv/crewship/data /var/lib/crewship rw - ext4 /dev/sda1 rw":                true,
		"3 1 0:31 /@/srv/crewship/data /var/lib/crewship rw - btrfs /dev/vdb1 rw,subvolid=5": true,
		"3 1 8:2 /crewship/data /var/lib/crewship rw - ext4 /dev/sdb1 rw":                    true,
		"3 1 8:2 /data /var/lib/crewship rw - ext4 /dev/sdb1 rw":                             false,
		"3 1 8:1 /srv/other/data /var/lib/crewship rw - ext4 /dev/sda1 rw":                   false,
	} {
		if err := bind.matchesOwnMounts(mountinfoRoots([]byte(line + "\n"))); (err == nil) != ok {
			t.Errorf("bind %q: err = %v, want ok=%v", line, err, ok)
		}
	}
	if got := mountinfoRoots([]byte("3 1 8:1 /a\\040b /c\\040d rw - ext4 /dev/sda1 rw\n")); got["/c d"] != "/a b" {
		t.Errorf("escaped mountinfo = %v", got)
	}
}

func TestDaemonPathMapRoundTrip(t *testing.T) {
	m := newDaemonPathMap([]pathPair{
		{server: testServerRoot, daemon: testDaemonRoot},
		{server: "/mnt", daemon: "/mnt-host"},
		// The data volume mounted a second time, at a longer server path.
		{server: "/srv/crewship-backup-view", daemon: testDaemonRoot},
	}, []string{testServerRoot})
	// An operator's host mount under another mount's source stays as is.
	if got := m.toServer("/mnt-host/data"); got != "/mnt-host/data" {
		t.Errorf("host mount = %q", got)
	}
	// The doubly mounted source maps back under the storage root.
	in := testServerRoot + "/crews/a/workspace"
	if out := m.toDaemon(in); out == in || m.toServer(out) != in {
		t.Errorf("round trip %q -> %q -> %q", in, out, m.toServer(out))
	}
}

func TestAPIPath(t *testing.T) {
	for in, want := range map[string]string{
		"/v1.47/containers/create":        "/containers/create",
		"/prefix/v1.47/containers/create": "/containers/create",
		"/containers/create":              "/containers/create",
		"/v1.47/volumes/v1":               "/volumes/v1",
		"/v1.47/containers/v1.2/json":     "/containers/v1.2/json",
	} {
		if got := apiPath(in); got != want {
			t.Errorf("apiPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// pathDaemon records request bodies and answers inspections with daemon paths.
// listBody has spacing a re-encoding would change.
const listBody = `[ {"Id":"c1",  "Mounts":[{"Source":"` + testDaemonRoot + `/x"}]} ]`

type pathDaemon struct {
	mu        sync.Mutex
	create    map[string]any
	volume    map[string]any
	startBody []byte
}

func (d *pathDaemon) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := apiPath(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case path == "/_ping":
			w.Header().Set("Api-Version", "1.47")
			_, _ = io.WriteString(w, "OK")
		case r.Method == http.MethodPost && path == "/containers/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			d.mu.Lock()
			d.create = body
			d.mu.Unlock()
			_, _ = io.WriteString(w, `{"Id":"c1","Warnings":[]}`)
		case r.Method == http.MethodPost && path == "/volumes/create":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			d.mu.Lock()
			d.volume = body
			d.mu.Unlock()
			_, _ = io.WriteString(w, `{"Name":"v1","Driver":"local"}`)
		case r.Method == http.MethodGet && path == "/containers/c1/json":
			_, _ = io.WriteString(w, `{"Id":"c1","HostConfig":{"Binds":["`+testDaemonRoot+`/crews/a:/crew:rw,z"],`+
				`"Mounts":[{"Type":"bind","Source":"`+testDaemonRoot+`/.runtime/crewship-sidecar","Target":"/usr/local/bin/crewship-sidecar"}]},`+
				`"Mounts":[{"Type":"bind","Source":"`+testDaemonRoot+`/.runtime/crewship-sidecar","Destination":"/usr/local/bin/crewship-sidecar"},`+
				`{"Type":"bind","Source":"/srv/shared","Destination":"/shared"}]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && strings.Contains(path, selfID[:12]):
			_, _ = io.WriteString(w, `{"Id":"`+selfID+`","Mounts":[{"Type":"volume","Name":"crewship_crewship-data","Source":"`+testDaemonRoot+`","Destination":"`+testServerRoot+`"}]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && strings.Contains(path, foreignID[:12]):
			_, _ = io.WriteString(w, `{"Id":"`+foreignID+`","Mounts":[{"Type":"volume","Name":"other","Source":"/var/lib/docker/volumes/other/_data","Destination":"/data"}]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && path != "/containers/c1/json" && path != "/containers/json":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such container"}`)
		case r.Method == http.MethodGet && path == "/containers/json":
			_, _ = io.WriteString(w, listBody)
		case r.Method == http.MethodPost && path == "/containers/c1/start":
			body, _ := io.ReadAll(r.Body)
			d.mu.Lock()
			d.startBody = body
			d.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && path == "/exec/e1/start":
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\nexec-output")
			_ = buf.Flush()
			_ = conn.Close()
		case r.Method == http.MethodGet && path == "/volumes/v1":
			_, _ = io.WriteString(w, `{"Name":"v1","Driver":"local","Options":{"type":"none","o":"bind,noexec,nosuid","device":"`+testDaemonRoot+`/crews/a/workspace"}}`)
		case r.Method == http.MethodGet && path == "/volumes":
			_, _ = io.WriteString(w, `{"Volumes":[{"Name":"v1","Driver":"local","Options":{"device":"`+testDaemonRoot+`/crews/a/output"}}]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newTranslatingClient(t *testing.T, m *daemonPathMap) (*client.Client, *pathDaemon) {
	t.Helper()
	d := &pathDaemon{}
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	cli, _, err := providerClientWith("tcp://"+strings.TrimPrefix(srv.URL, "http://"), m)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli, d
}

func TestDaemonPathTransportCreate(t *testing.T) {
	cli, d := newTranslatingClient(t, composeMap())
	ctx := context.Background()
	_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: "img", Labels: map[string]string{"big": "12345678901234567890"}},
		HostConfig: &container.HostConfig{
			Binds: []string{testServerRoot + "/crews/a:/crew:rw,z", "named-volume:/data", "/srv/shared:/shared:ro"},
			Mounts: []mount.Mount{
				{Type: mount.TypeBind, Source: testServerRoot + "/.runtime/crewship-sidecar", Target: "/usr/local/bin/crewship-sidecar", ReadOnly: true},
				noexecBindMount(testServerRoot+"/crews/a/workspace", "/workspace", "crew-a", "inst"),
				{Type: mount.TypeBind, Source: "/srv/shared", Target: "/shared"},
				{Type: mount.TypeVolume, Source: "home-a", Target: "/home/agent"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	host := d.create["HostConfig"].(map[string]any)
	binds := host["Binds"].([]any)
	want := []string{testDaemonRoot + "/crews/a:/crew:rw,z", "named-volume:/data", "/srv/shared:/shared:ro"}
	for i, w := range want {
		if binds[i] != w {
			t.Errorf("Binds[%d] = %v, want %s", i, binds[i], w)
		}
	}
	mounts := host["Mounts"].([]any)
	if got := mounts[0].(map[string]any)["Source"]; got != testDaemonRoot+"/.runtime/crewship-sidecar" {
		t.Errorf("bind source = %v", got)
	}
	vo := mounts[1].(map[string]any)["VolumeOptions"].(map[string]any)["DriverConfig"].(map[string]any)["Options"].(map[string]any)
	if vo["device"] != testDaemonRoot+"/crews/a/workspace" || vo["o"] != noexecBindMountOpts {
		t.Errorf("noexec device options = %v", vo)
	}
	if got := mounts[2].(map[string]any)["Source"]; got != "/srv/shared" {
		t.Errorf("operator bind changed: %v", got)
	}
	if got := mounts[3].(map[string]any)["Source"]; got != "home-a" {
		t.Errorf("named volume changed: %v", got)
	}
	// Unrelated fields survive the rewrite.
	if got := d.create["Labels"].(map[string]any)["big"]; got != "12345678901234567890" {
		t.Errorf("label = %v", got)
	}

	if _, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: "v1", Driver: "local",
		DriverOpts: map[string]string{"type": "none", "o": "bind", "device": testServerRoot + "/svc"}}); err != nil {
		t.Fatal(err)
	}
	if got := d.volume["DriverOpts"].(map[string]any)["device"]; got != testDaemonRoot+"/svc" {
		t.Errorf("volume device = %v", got)
	}
}

func TestDaemonPathTransportInspect(t *testing.T) {
	cli, _ := newTranslatingClient(t, composeMap())
	ctx := context.Background()
	got, err := cli.ContainerInspect(ctx, "c1", client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := got.Container
	if c.Mounts[0].Source != testServerRoot+"/.runtime/crewship-sidecar" || c.Mounts[1].Source != "/srv/shared" {
		t.Errorf("Mounts = %+v", c.Mounts)
	}
	if c.HostConfig.Binds[0] != testServerRoot+"/crews/a:/crew:rw,z" {
		t.Errorf("Binds = %v", c.HostConfig.Binds)
	}
	if c.HostConfig.Mounts[0].Source != testServerRoot+"/.runtime/crewship-sidecar" {
		t.Errorf("HostConfig.Mounts = %+v", c.HostConfig.Mounts)
	}
	vol, err := cli.VolumeInspect(ctx, "v1", client.VolumeInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if vol.Volume.Options["device"] != testServerRoot+"/crews/a/workspace" || vol.Volume.Options["o"] != noexecBindMountOpts {
		t.Errorf("volume options = %v", vol.Volume.Options)
	}
	list, err := cli.VolumeList(ctx, client.VolumeListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if list.Items[0].Options["device"] != testServerRoot+"/crews/a/output" {
		t.Errorf("volume list options = %v", list.Items[0].Options)
	}
}

func TestTranslateDaemonPathsKeepsClientUnlessSure(t *testing.T) {
	d := &pathDaemon{}
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	host := "tcp://" + strings.TrimPrefix(srv.URL, "http://")
	cli, tr, err := providerClient(host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	// Native: no container, nothing to translate.
	got, gotTr, m := translateDaemonPaths(context.Background(), cli, tr, host, false, []string{testServerRoot}, slog.New(slog.DiscardHandler))
	if got != cli || gotTr != tr || m != nil {
		t.Fatal("native server: client replaced")
	}
	// In a container, but this test process is not one the fake daemon knows
	// (its hostname and mountinfo name no inspected container): identity.
	got, gotTr, m = translateDaemonPaths(context.Background(), cli, tr, host, true, []string{testServerRoot}, slog.New(slog.DiscardHandler))
	if got != cli || gotTr != tr || m != nil {
		t.Fatal("unproven container: client replaced")
	}
}

// Requests and responses that carry no paths pass through byte for byte.
func TestDaemonPathTransportPassesOtherRequestsUnchanged(t *testing.T) {
	cli, d := newTranslatingClient(t, composeMap())
	ctx := context.Background()
	if _, err := cli.ContainerStart(ctx, "c1", client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	start := d.startBody
	d.mu.Unlock()
	if len(start) != 0 {
		t.Errorf("start body = %q", start)
	}
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	tr := &daemonPathTransport{base: http.DefaultTransport, m: composeMap()}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1.47/containers/json", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != listBody {
		t.Errorf("list body changed: %s", body)
	}
}

// A wrapped client still attaches to exec streams: Moby dials the hijacked
// connection itself, to the same endpoint.
func TestDaemonPathClientHijack(t *testing.T) {
	cli, _ := newTranslatingClient(t, composeMap())
	res, err := cli.ExecAttach(context.Background(), "e1", client.ExecAttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	out, _ := io.ReadAll(res.Reader)
	if string(out) != "exec-output" {
		t.Fatalf("exec output = %q", out)
	}
	// Cancelling the context after the stream is open does not break it
	// open-ended, and a cancelled context refuses a new one.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cli.ExecAttach(ctx, "e1", client.ExecAttachOptions{}); err == nil {
		t.Fatal("attach with a cancelled context succeeded")
	}
}

// The transport providerClientWith returns is the wrapper's base, the one
// Provider.Close closes idle connections on.
func TestDaemonPathClientCloseReleasesIdleConnections(t *testing.T) {
	d := &pathDaemon{}
	srv := httptest.NewUnstartedServer(d.handler(t))
	var closed atomic.Int32
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	cli, tr, err := providerClientWith("tcp://"+strings.TrimPrefix(srv.URL, "http://"), composeMap())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.ContainerInspect(context.Background(), "c1", client.ContainerInspectOptions{}); err != nil {
		t.Fatal(err)
	}
	tr.CloseIdleConnections()
	deadline := time.Now().Add(2 * time.Second)
	for closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if closed.Load() == 0 {
		t.Fatal("idle connection to the daemon stayed open")
	}
}
