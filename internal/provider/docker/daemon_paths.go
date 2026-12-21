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

	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// A server running in a container keeps its data in its own mounts (the
// production Compose file mounts a named volume at /var/lib/crewship), but the
// daemon resolves bind sources and local volume devices in the host's
// filesystem (#5418). Every such path is translated at the Docker request
// boundary: the provider keeps staging, checking and comparing server-local
// paths, and only the bytes on the wire carry the daemon's view.

// pathPair is one mount of the server's container: its path there, its
// source as the daemon reports it and, for a named volume, the volume's name.
type pathPair struct{ server, daemon, volume string }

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
		m.pairs = append(m.pairs, pathPair{server: filepath.Clean(p.server), daemon: filepath.Clean(p.daemon), volume: p.volume})
	}
	sort.SliceStable(m.pairs, func(i, j int) bool { return len(m.pairs[i].server) > len(m.pairs[j].server) })
	for _, r := range roots {
		if filepath.IsAbs(r) {
			m.roots = append(m.roots, filepath.Clean(r))
		}
	}
	return m
}

// identity reports whether no storage path changes.
func (m *daemonPathMap) identity() bool {
	if m == nil {
		return true
	}
	for _, r := range m.roots {
		if p, ok := m.pairFor(r); ok && p.server != p.daemon {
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

// toDaemon translates a server path under a storage root to the daemon's
// view. Any other path (an operator's host path, a socket) is passed on
// unchanged, as before; toServer mirrors this.
func (m *daemonPathMap) toDaemon(path string) string {
	if m == nil || !filepath.IsAbs(path) {
		return path
	}
	clean := filepath.Clean(path)
	if !m.underRoot(clean) {
		return path
	}
	if p, ok := m.pairFor(clean); ok {
		rest, _ := underPath(clean, p.server)
		return filepath.Join(p.daemon, rest)
	}
	return path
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
	own := map[string]string{}
	if b, err := readFile("/proc/self/mountinfo"); err == nil {
		own = mountinfoRoots(b)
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
			pp := pathPair{server: mt.Destination, daemon: mt.Source}
			if mt.Type == mount.TypeVolume {
				pp.volume = mt.Name
			}
			pairs = append(pairs, pp)
		}
		m := newDaemonPathMap(pairs, roots)
		if !m.coversRoots() {
			errs = append(errs, fmt.Errorf("container %.12s does not mount the storage root", id))
			continue
		}
		if err := m.matchesOwnMounts(own); err != nil {
			errs = append(errs, fmt.Errorf("container %.12s: %w", id, err))
			continue
		}
		return m, nil
	}
	return nil, fmt.Errorf("cannot map this server's storage paths for the daemon: %w", errors.Join(errs...))
}

// mountinfoRoots maps each mount point of this process to its root within
// the source filesystem (fields 5 and 4 of /proc/self/mountinfo). On btrfs
// the root starts with the mounted subvolume, which the super options name
// as subvol=; that prefix is dropped so the root is relative to what the
// daemon reports as the source.
func mountinfoRoots(b []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) <= 4 {
			continue
		}
		root := unescapeMountinfo(f[3])
		if sub := mountinfoSubvol(f); sub != "" && sub != "/" {
			if rest, ok := underPath(root, sub); ok {
				root = "/" + rest
			}
		}
		out[unescapeMountinfo(f[4])] = root
	}
	return out
}

// mountinfoSubvol returns the subvol= super option of a mountinfo line: the
// field after the " - " separator, the filesystem type and the source.
func mountinfoSubvol(f []string) string {
	for i, v := range f {
		if v != "-" || i+3 >= len(f) {
			continue
		}
		for _, opt := range strings.Split(f[i+3], ",") {
			if sub, ok := strings.CutPrefix(opt, "subvol="); ok {
				return filepath.Clean(unescapeMountinfo(sub))
			}
		}
		return ""
	}
	return ""
}

// sameMount reports whether the mountinfo root of this process's mount and
// the daemon's source for the inspected mount name the same data. Either can
// be the longer one: a btrfs subvolume or OrbStack's rootfs directory stays
// in front of the root, while /var/lib/docker on its own filesystem leaves
// the root shorter. So they must share their end, on whole components, and
// that end must say which data it is:
//   - a named volume: both end with /volumes/<name>/_data, or the root is
//     exactly /<name>/_data when the volumes directory is its own filesystem;
//   - a bind mount: the shorter path is the whole common end and has at
//     least two components, so /data or /_data alone never matches.
func sameMount(p pathPair, root string) bool {
	src, root := filepath.Clean(p.daemon), filepath.Clean(root)
	if p.volume != "" {
		tail := "/volumes/" + p.volume + "/_data"
		return endsWithPath(src, tail) && (endsWithPath(root, tail) || root == "/"+p.volume+"/_data")
	}
	short, long := src, root
	if len(short) > len(long) {
		short, long = long, short
	}
	return strings.Count(short, "/") >= 2 && endsWithPath(long, short)
}

// endsWithPath reports whether long ends with the clean absolute path tail,
// whole components only: tail starts with a slash, so /x/volumes/v/_data ends
// with /volumes/v/_data while /x_data does not end with /_data.
func endsWithPath(long, tail string) bool {
	return tail != "/" && strings.HasSuffix(long, tail)
}

// unescapeMountinfo decodes the octal escapes (\040 for a space) the kernel
// writes for blanks, tabs, newlines and backslashes.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// matchesOwnMounts checks that the inspected container's mount of each
// storage root is the one this process sees: the root field mountinfo gives
// for that mount point, less a btrfs subvolume prefix, must name the same
// data as the inspected source (see sameMount). It rejects a sibling that shares this server's network
// namespace but mounts another volume at the same path. A root of "/" (the
// whole filesystem mounted, as for a tmpfs or a dedicated device) says
// nothing about the source and is accepted on the inspection alone.
func (m *daemonPathMap) matchesOwnMounts(own map[string]string) error {
	for _, r := range m.roots {
		p, _ := m.pairFor(r)
		root, ok := own[p.server]
		if !ok {
			return fmt.Errorf("this process has no mount at %s", p.server)
		}
		if root != "/" && !sameMount(p, root) {
			return fmt.Errorf("the mount at %s is not this process's mount", p.server)
		}
	}
	return nil
}

// daemonPathTransport rewrites the paths in the few Docker requests and
// responses that carry them.
type daemonPathTransport struct {
	base http.RoundTripper
	m    *daemonPathMap
}

// apiPath drops DOCKER_HOST's base path and the API version: everything up
// to the first /v1.NN segment. A later segment that looks like a version (a
// container named v1.2) is part of the path.
var apiVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+$`)

func apiPath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		if apiVersion.MatchString(part) {
			return "/" + strings.Join(parts[i+1:], "/")
		}
	}
	return p
}

func (t *daemonPathTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := apiPath(req.URL.Path)
	var rewrite func(map[string]any)
	switch {
	case req.Method == http.MethodPost && path == "/containers/create":
		rewrite = t.containerCreate
	case req.Method == http.MethodPost && path == "/volumes/create":
		rewrite = func(body map[string]any) { t.driverOpts(body, "DriverOpts", t.m.toDaemon) }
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
	var back func(map[string]any)
	switch {
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json") && strings.Count(path, "/") == 3:
		back = t.containerInspect
	case path == "/volumes":
		back = func(body map[string]any) {
			vols, _ := body["Volumes"].([]any)
			for _, v := range vols {
				if vm, ok := v.(map[string]any); ok {
					t.driverOpts(vm, "Options", t.m.toServer)
				}
			}
		}
	case strings.HasPrefix(path, "/volumes/") && strings.Count(path, "/") == 2:
		back = func(body map[string]any) { t.driverOpts(body, "Options", t.m.toServer) }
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

func rewriteJSON(r io.ReadCloser, fn func(map[string]any)) ([]byte, error) {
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
	fn(body)
	return json.Marshal(body)
}

func (t *daemonPathTransport) containerCreate(body map[string]any) {
	if host, ok := body["HostConfig"].(map[string]any); ok {
		t.hostConfig(host, t.m.toDaemon)
	}
}

func (t *daemonPathTransport) containerInspect(body map[string]any) {
	if host, ok := body["HostConfig"].(map[string]any); ok {
		t.hostConfig(host, t.m.toServer)
	}
	mounts, _ := body["Mounts"].([]any)
	for _, raw := range mounts {
		if mt, ok := raw.(map[string]any); ok {
			if src, ok := mt["Source"].(string); ok {
				mt["Source"] = t.m.toServer(src)
			}
		}
	}
}

// hostConfig translates bind sources in Binds ("src:dst[:opts]", a volume
// name has no leading slash) and Mounts (a bind's Source, a local volume's
// device option).
func (t *daemonPathTransport) hostConfig(host map[string]any, tr func(string) string) {
	binds, _ := host["Binds"].([]any)
	for i, raw := range binds {
		s, ok := raw.(string)
		if !ok || !strings.HasPrefix(s, "/") {
			continue
		}
		src, rest, _ := strings.Cut(s, ":")
		out := tr(src)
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
				mt["Source"] = tr(src)
			}
		}
		if vo, ok := mt["VolumeOptions"].(map[string]any); ok {
			if dc, ok := vo["DriverConfig"].(map[string]any); ok {
				t.driverOpts(dc, "Options", tr)
			}
		}
	}
}

// driverOpts translates a local volume's bind device.
func (t *daemonPathTransport) driverOpts(obj map[string]any, key string, tr func(string) string) {
	opts, _ := obj[key].(map[string]any)
	if dev, ok := opts["device"].(string); ok && strings.HasPrefix(dev, "/") {
		opts["device"] = tr(dev)
	}
}

// osReadFile is the default for selfContainerCandidates.
func osReadFile(name string) ([]byte, error) { return os.ReadFile(name) }
