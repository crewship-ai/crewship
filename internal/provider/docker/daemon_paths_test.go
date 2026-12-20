package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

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
		{server: testServerRoot, daemon: testDaemonRoot},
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
		got, err := m.toDaemon(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("toDaemon(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	if got := m.toServer(testDaemonRoot + "/crews/a/workspace"); got != testServerRoot+"/crews/a/workspace" {
		t.Errorf("toServer = %q", got)
	}
	if got := m.toServer("/srv/shared"); got != "/srv/shared" {
		t.Errorf("toServer of an unmapped path = %q", got)
	}

	// A storage root that no mount exposes is refused, not passed on.
	bare := newDaemonPathMap(nil, []string{testServerRoot})
	if _, err := bare.toDaemon(testServerRoot + "/crews/a"); !errors.Is(err, errPathNotShared) {
		t.Fatalf("unmapped root: err = %v, want errPathNotShared", err)
	}
	if got, err := bare.toDaemon("/srv/shared"); err != nil || got != "/srv/shared" {
		t.Fatalf("outside roots with no map: %q, %v", got, err)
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
	if newDaemonPathMap(nil, []string{testServerRoot}).identity() {
		t.Fatal("a root without a mount must not be the identity")
	}
	// The more specific mount wins.
	nested := newDaemonPathMap([]pathPair{
		{server: "/var/lib", daemon: "/host/lib"},
		{server: testServerRoot, daemon: "/data"},
	}, nil)
	if got, _ := nested.toDaemon(testServerRoot + "/x"); got != "/data/x" {
		t.Fatalf("nested = %q", got)
	}
}

func TestSelfContainerID(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	files := func(m map[string]string) func(string) ([]byte, error) {
		return func(name string) ([]byte, error) {
			if v, ok := m[name]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		}
	}
	docker := "1 0 0:1 / / rw - overlay overlay rw\n" +
		"2 1 8:1 /var/lib/docker/containers/" + id + "/hostname /etc/hostname rw - ext4 /dev/sda1 rw\n"
	if got := selfContainerID(files(map[string]string{"/proc/self/mountinfo": docker})); got != id {
		t.Fatalf("docker = %q", got)
	}
	podman := "engine=\"podman-5.0\"\nname=\"crewship\"\nid=\"" + id + "\"\n"
	if got := selfContainerID(files(map[string]string{"/run/.containerenv": podman})); got != id {
		t.Fatalf("podman = %q", got)
	}
	native := "1 0 8:1 / / rw - ext4 /dev/sda1 rw\n"
	if got := selfContainerID(files(map[string]string{"/proc/self/mountinfo": native})); got != "" {
		t.Fatalf("native = %q", got)
	}
	// Rootless Podman without an ID in .containerenv.
	if got := selfContainerID(files(map[string]string{"/run/.containerenv": "engine=\"podman\"\n", "/proc/self/mountinfo": native})); got != "" {
		t.Fatalf("hidden id = %q", got)
	}
}

// pathDaemon records request bodies and answers inspections with daemon paths.
type pathDaemon struct {
	mu     sync.Mutex
	create map[string]any
	volume map[string]any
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

func TestDaemonPathTransportRefusesUnsharedRoot(t *testing.T) {
	cli, d := newTranslatingClient(t, newDaemonPathMap(nil, []string{testServerRoot}))
	_, err := cli.ContainerCreate(context.Background(), client.ContainerCreateOptions{
		Config:     &container.Config{Image: "img"},
		HostConfig: &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeBind, Source: testServerRoot + "/.runtime/crewship-sidecar", Target: "/x"}}},
	})
	if !errors.Is(err, errPathNotShared) {
		t.Fatalf("err = %v, want errPathNotShared", err)
	}
	if d.create != nil {
		t.Fatal("the request reached the daemon")
	}
	// Outside the roots the same client passes paths on unchanged.
	if _, err := cli.ContainerCreate(context.Background(), client.ContainerCreateOptions{
		Config:     &container.Config{Image: "img"},
		HostConfig: &container.HostConfig{Binds: []string{"/srv/shared:/shared"}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := d.create["HostConfig"].(map[string]any)["Binds"].([]any)[0]; got != "/srv/shared:/shared" {
		t.Fatalf("bind = %v", got)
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

func TestTranslateDaemonPathsNativeKeepsClient(t *testing.T) {
	d := &pathDaemon{}
	srv := httptest.NewServer(d.handler(t))
	t.Cleanup(srv.Close)
	host := "tcp://" + strings.TrimPrefix(srv.URL, "http://")
	cli, tr, err := providerClient(host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	got, gotTr, err := translateDaemonPaths(context.Background(), cli, tr, host, false, []string{testServerRoot}, slog.New(slog.DiscardHandler))
	if err != nil || got != cli || gotTr != tr {
		t.Fatalf("native server: client replaced (%v)", err)
	}
}
