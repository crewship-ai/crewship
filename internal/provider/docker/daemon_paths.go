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
// the server's own paths. Only a path that lands under a storage root is
// translated: those are the only sources toDaemon rewrote. An operator's
// host mount that happens to sit under a mount source of the server's
// container stays as the daemon reports it, or configuredMountDrift would
// see drift forever. When one source is mounted twice, the mount covering a
// storage root wins, then the longest source, then the smaller server path.
func (m *daemonPathMap) toServer(path string) string {
	if m == nil || !filepath.IsAbs(path) {
		return path
	}
	clean := filepath.Clean(path)
	best, bestPair := "", pathPair{}
	for _, p := range m.pairs {
		rest, ok := underPath(clean, p.daemon)
		if !ok {
			continue
		}
		out := filepath.Join(p.server, rest)
		if !m.underRoot(out) {
			continue
		}
		if best == "" || len(p.daemon) > len(bestPair.daemon) ||
			(len(p.daemon) == len(bestPair.daemon) && p.server < bestPair.server) {
			best, bestPair = out, p
		}
	}
	if best == "" {
		return path
	}
	return best
}

func (m *daemonPathMap) underRoot(path string) bool {
	for _, r := range m.roots {
		if _, ok := underPath(path, r); ok {
			return true
		}
	}
	return false
}

// coversPath reports whether path is a storage root's ancestor.
func (m *daemonPathMap) coversPath(path string) bool {
	for _, r := range m.roots {
		if _, ok := underPath(r, path); ok {
			return true
		}
	}
	return false
}

// coversRoots reports whether every storage root lies under one of the
// container's mounts: the proof that the inspected container is this server.
func (m *daemonPathMap) coversRoots() bool {
	if len(m.roots) == 0 {
		return false
	}
	for _, r := range m.roots {
		p, ok := m.pairFor(r)
		if !ok || p.server == "/" {
			return false
		}
	}
	return true
}

var (
	// Docker's per-container hostname, hosts and resolv.conf binds; Podman's
	// live under overlay-containers/<id>/userdata (rootless or not).
	mountinfoID = regexp.MustCompile(`/(?:containers|overlay-containers)/([0-9a-f]{64})/`)
	podmanEnvID = regexp.MustCompile(`(?m)^id="?([0-9a-f]{64})"?$`)
)

// selfContainerCandidates lists IDs that may name the server's own
// container: Podman's /run/.containerenv (privileged containers only), the
// container directory in mountinfo, then the hostname (Docker's default is
// the short ID). None is trusted until the inspection proves it, see
// discoverDaemonPaths.
func selfContainerCandidates(readFile func(string) ([]byte, error), hostname func() (string, error)) []string {
	var out []string
	add := func(id string) {
		for _, have := range out {
			if have == id {
				return
			}
		}
		out = append(out, id)
	}
	if b, err := readFile("/run/.containerenv"); err == nil {
		if m := podmanEnvID.FindSubmatch(b); m != nil {
			add(string(m[1]))
		}
	}
	if b, err := readFile("/proc/self/mountinfo"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			line := sc.Text()
			if !strings.Contains(line, "/hostname ") && !strings.Contains(line, "/resolv.conf ") && !strings.Contains(line, "/hosts ") {
				continue
			}
			if m := mountinfoID.FindStringSubmatch(line); m != nil {
				add(m[1])
			}
		}
	}
	if hostname != nil {
		if h, err := hostname(); err == nil && h != "" {
			add(h)
		}
	}
	return out
}

// discoverDaemonPaths builds the map from the server's own container. It
// returns a map only when it is sure: a candidate's inspection succeeded (so
// the daemon is the one this server runs under) and that container's mounts
// cover every storage root (so it is this server, not a sibling sharing its
// network namespace or hostname). Anything else yields nil, the identity:
// paths go out as today, and the error says why for the log. A native server
// gets nil and no error.
func discoverDaemonPaths(ctx context.Context, cli *client.Client, inContainer bool, roots []string,
	readFile func(string) ([]byte, error), hostname func() (string, error)) (*daemonPathMap, error) {
	if !inContainer {
		return nil, nil
	}
	candidates := selfContainerCandidates(readFile, hostname)
	if len(candidates) == 0 {
		return nil, errors.New("cannot find this server's container ID")
	}
	var errs []error
	for _, id := range candidates {
		got, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect %.12s: %w", id, err))
			continue
		}
		var pairs []pathPair
		for _, mt := range got.Container.Mounts {
			pairs = append(pairs, pathPair{server: mt.Destination, daemon: mt.Source})
		}
		m := newDaemonPathMap(pairs, roots)
		if !m.coversRoots() {
			errs = append(errs, fmt.Errorf("container %.12s does not mount the storage root", id))
			continue
		}
		return m, nil
	}
	return nil, fmt.Errorf("cannot map this server's storage paths for the daemon: %w", errors.Join(errs...))
}

// daemonPathTransport rewrites the paths in the few Docker requests and
// responses that carry them.
type daemonPathTransport struct {
	base http.RoundTripper
	m    *daemonPathMap
}

// apiPath drops DOCKER_HOST's base path and the API version: everything up
// to the last /v1.NN segment.
var apiVersionSegment = regexp.MustCompile(`^.*/v[0-9]+\.[0-9]+(/.*)$`)

func apiPath(p string) string {
	if m := apiVersionSegment.FindStringSubmatch(p); m != nil {
		return m[1]
	}
	return p
}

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

// osReadFile is the default for selfContainerCandidates.
func osReadFile(name string) ([]byte, error) { return os.ReadFile(name) }
