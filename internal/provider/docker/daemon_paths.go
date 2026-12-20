package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/moby/moby/client"
)

// A server running in a container keeps its data in its own mounts (the
// production Compose file mounts a named volume at /var/lib/crewship), but the
// daemon resolves bind sources and local volume devices in the host's
// filesystem (#5418). Every such path is translated at the Docker request
// boundary: the provider keeps staging, checking and comparing server-local
// paths, and only the bytes on the wire carry the daemon's view.

// errPathNotShared is returned, before the request is sent, for a path under a
// Crewship storage root that no mount of the server's container exposes to
// the daemon.
var errPathNotShared = errors.New("path is not on a volume shared with the container daemon")

type pathPair struct{ server, daemon string }

// daemonPathMap translates between the server's paths and the daemon's. A nil
// map is the identity: a native server shares the daemon's filesystem.
type daemonPathMap struct {
	pairs []pathPair // longest server prefix first
	roots []string   // Crewship storage roots that must be translatable
}

func newDaemonPathMap(pairs []pathPair, roots []string) *daemonPathMap {
	m := &daemonPathMap{}
	for _, p := range pairs {
		if !filepath.IsAbs(p.server) || !filepath.IsAbs(p.daemon) {
			continue
		}
		m.pairs = append(m.pairs, pathPair{filepath.Clean(p.server), filepath.Clean(p.daemon)})
	}
	sort.SliceStable(m.pairs, func(i, j int) bool { return len(m.pairs[i].server) > len(m.pairs[j].server) })
	for _, r := range roots {
		if filepath.IsAbs(r) {
			m.roots = append(m.roots, filepath.Clean(r))
		}
	}
	return m
}

// identity reports whether no path ever changes.
func (m *daemonPathMap) identity() bool {
	if m == nil {
		return true
	}
	for _, r := range m.roots {
		if _, ok := m.pairFor(r); !ok {
			return false // a root without a mount must be refused
		}
	}
	for _, p := range m.pairs {
		if p.server != p.daemon {
			return false
		}
	}
	return true
}

func underPath(path, base string) (string, bool) {
	if path == base {
		return "", true
	}
	if base == "/" {
		return strings.TrimPrefix(path, "/"), strings.HasPrefix(path, "/")
	}
	rest, ok := strings.CutPrefix(path, base+"/")
	return rest, ok
}

func (m *daemonPathMap) pairFor(path string) (pathPair, bool) {
	for _, p := range m.pairs {
		if _, ok := underPath(path, p.server); ok {
			return p, true
		}
	}
	return pathPair{}, false
}

// toDaemon translates a server path. A path under a mount of the server's
// container is translated; one under a storage root without such a mount is
// refused; any other path (an operator's host path, a socket) is passed on
// unchanged, as before.
func (m *daemonPathMap) toDaemon(path string) (string, error) {
	if m == nil || !filepath.IsAbs(path) {
		return path, nil
	}
	clean := filepath.Clean(path)
	if p, ok := m.pairFor(clean); ok {
		rest, _ := underPath(clean, p.server)
		return filepath.Join(p.daemon, rest), nil
	}
	for _, r := range m.roots {
		if _, ok := underPath(clean, r); ok {
			return "", fmt.Errorf("%w: %s", errPathNotShared, path)
		}
	}
	return path, nil
}

// toServer translates a daemon path back, so inspections compare and stat
// the server's own paths. A path outside every mount is returned unchanged.
func (m *daemonPathMap) toServer(path string) string {
	if m == nil || !filepath.IsAbs(path) {
		return path
	}
	clean := filepath.Clean(path)
	best := -1
	for i, p := range m.pairs {
		if _, ok := underPath(clean, p.daemon); ok && (best < 0 || len(p.daemon) > len(m.pairs[best].daemon)) {
			best = i
		}
	}
	if best < 0 {
		return path
	}
	rest, _ := underPath(clean, m.pairs[best].daemon)
	return filepath.Join(m.pairs[best].server, rest)
}

var (
	dockerMountinfoID = regexp.MustCompile(`/containers/([0-9a-f]{64})/`)
	podmanEnvID       = regexp.MustCompile(`(?m)^id="?([0-9a-f]{64})"?$`)
)

// selfContainerID finds the server's own container: Podman writes it to
// /run/.containerenv, Docker's per-container hostname, hosts and resolv.conf
// binds name it in mountinfo. Empty when the server is not in a container
// (or the runtime hides its ID).
func selfContainerID(readFile func(string) ([]byte, error)) string {
	if b, err := readFile("/run/.containerenv"); err == nil {
		if m := podmanEnvID.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	b, err := readFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, "/hostname ") && !strings.Contains(line, "/resolv.conf ") && !strings.Contains(line, "/hosts ") {
			continue
		}
		if m := dockerMountinfoID.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

// discoverDaemonPaths builds the map from the server's own container. It
// returns nil (identity) for a native server. In a container whose ID or
// inspection is unavailable, it returns a map without pairs, so paths under
// the storage roots are refused with a clear error instead of being passed
// on as host paths that happen not to exist.
func discoverDaemonPaths(ctx context.Context, cli *client.Client, inContainer bool, roots []string, readFile func(string) ([]byte, error)) (*daemonPathMap, error) {
	if !inContainer {
		return nil, nil
	}
	id := selfContainerID(readFile)
	if id == "" {
		return newDaemonPathMap(nil, roots), errors.New("cannot find this server's container ID to map its paths for the daemon")
	}
	got, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return newDaemonPathMap(nil, roots), fmt.Errorf("inspect this server's container to map its paths for the daemon: %w", err)
	}
	var pairs []pathPair
	for _, mt := range got.Container.Mounts {
		pairs = append(pairs, pathPair{server: mt.Destination, daemon: mt.Source})
	}
	return newDaemonPathMap(pairs, roots), nil
}

// daemonPathTransport rewrites the paths in the few Docker requests and
// responses that carry them.
type daemonPathTransport struct {
	base http.RoundTripper
	m    *daemonPathMap
}

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func apiPath(p string) string { return apiVersionPrefix.ReplaceAllString(p, "") }

func (t *daemonPathTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := apiPath(req.URL.Path)
	var rewrite func(map[string]any) error
	switch {
	case req.Method == http.MethodPost && path == "/containers/create":
		rewrite = t.containerCreate
	case req.Method == http.MethodPost && path == "/volumes/create":
		rewrite = func(body map[string]any) error { return t.driverOpts(body, "DriverOpts", t.m.toDaemon) }
	}
	if rewrite != nil && req.Body != nil {
		body, err := rewriteJSON(req.Body, rewrite)
		if err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || req.Method != http.MethodGet || resp.StatusCode/100 != 2 || resp.Body == nil {
		return resp, err
	}
	var back func(map[string]any) error
	switch {
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && strings.Count(path, "/") == 3:
		back = t.containerInspect
	case path == "/volumes":
		back = func(body map[string]any) error {
			vols, _ := body["Volumes"].([]any)
			for _, v := range vols {
				if vm, ok := v.(map[string]any); ok {
					_ = t.driverOpts(vm, "Options", noErr(t.m.toServer))
				}
			}
			return nil
		}
	case strings.HasPrefix(path, "/volumes/") && strings.Count(path, "/") == 2:
		back = func(body map[string]any) error { return t.driverOpts(body, "Options", noErr(t.m.toServer)) }
	}
	if back == nil {
		return resp, nil
	}
	body, err := rewriteJSON(resp.Body, back)
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Del("Content-Length")
	return resp, nil
}

func noErr(f func(string) string) func(string) (string, error) {
	return func(s string) (string, error) { return f(s), nil }
}

func rewriteJSON(r io.ReadCloser, fn func(map[string]any) error) ([]byte, error) {
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil {
		return raw, nil // not an object: nothing of ours to translate
	}
	if err := fn(body); err != nil {
		return nil, err
	}
	return json.Marshal(body)
}

func (t *daemonPathTransport) containerCreate(body map[string]any) error {
	host, _ := body["HostConfig"].(map[string]any)
	if host == nil {
		return nil
	}
	return t.hostConfig(host, t.m.toDaemon)
}

func (t *daemonPathTransport) containerInspect(body map[string]any) error {
	if host, ok := body["HostConfig"].(map[string]any); ok {
		_ = t.hostConfig(host, noErr(t.m.toServer))
	}
	mounts, _ := body["Mounts"].([]any)
	for _, raw := range mounts {
		if mt, ok := raw.(map[string]any); ok {
			if src, ok := mt["Source"].(string); ok {
				mt["Source"] = t.m.toServer(src)
			}
		}
	}
	return nil
}

// hostConfig translates bind sources in Binds ("src:dst[:opts]", a volume
// name has no leading slash) and Mounts (a bind's Source, a local volume's
// device option).
func (t *daemonPathTransport) hostConfig(host map[string]any, tr func(string) (string, error)) error {
	binds, _ := host["Binds"].([]any)
	for i, raw := range binds {
		s, ok := raw.(string)
		if !ok || !strings.HasPrefix(s, "/") {
			continue
		}
		src, rest, _ := strings.Cut(s, ":")
		out, err := tr(src)
		if err != nil {
			return err
		}
		if rest != "" {
			out += ":" + rest
		}
		binds[i] = out
	}
	mounts, _ := host["Mounts"].([]any)
	for _, raw := range mounts {
		mt, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := mt["Type"].(string); typ == "bind" {
			if src, ok := mt["Source"].(string); ok {
				out, err := tr(src)
				if err != nil {
					return err
				}
				mt["Source"] = out
			}
		}
		if vo, ok := mt["VolumeOptions"].(map[string]any); ok {
			if dc, ok := vo["DriverConfig"].(map[string]any); ok {
				if err := t.driverOpts(dc, "Options", tr); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// driverOpts translates a local volume's bind device.
func (t *daemonPathTransport) driverOpts(obj map[string]any, key string, tr func(string) (string, error)) error {
	opts, _ := obj[key].(map[string]any)
	dev, ok := opts["device"].(string)
	if !ok || !strings.HasPrefix(dev, "/") {
		return nil
	}
	out, err := tr(dev)
	if err != nil {
		return err
	}
	opts["device"] = out
	return nil
}

// osReadFile is the default for selfContainerID.
func osReadFile(name string) ([]byte, error) { return os.ReadFile(name) }
