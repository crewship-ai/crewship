package devcontainer

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// FeatureRef represents a parsed OCI feature reference.
type FeatureRef struct {
	Registry string
	Repo     string
	Tag      string // set for tag form; empty when Digest is set
	Digest   string // set for digest form (e.g. "sha256:abc..."); empty when Tag is set
}

// Reference returns the canonical OCI reference string for this FeatureRef.
// Uses digest form if Digest is set, otherwise tag form.
func (f FeatureRef) Reference() string {
	if f.Digest != "" {
		return f.Registry + "/" + f.Repo + "@" + f.Digest
	}
	return f.Registry + "/" + f.Repo + ":" + f.Tag
}

// ResolvedFeature represents a downloaded and extracted feature ready for use.
type ResolvedFeature struct {
	Ref      string
	Dir      string // local path to extracted feature
	Metadata FeatureMetadata
	// Digest is the OCI digest Ref resolved to, recorded so a crew's image can
	// be audited after the fact. Empty when the cache predates provenance.
	Digest string
}

// FeatureMetadata mirrors the devcontainer-feature.json schema.
type FeatureMetadata struct {
	ID            string                    `json:"id"`
	Version       string                    `json:"version"`
	Name          string                    `json:"name"`
	Description   string                    `json:"description,omitempty"`
	Options       map[string]any            `json:"options,omitempty"`
	InstallsAfter []string                  `json:"installsAfter,omitempty"`
	DependsOn     map[string]map[string]any `json:"dependsOn,omitempty"`
	ContainerEnv  map[string]string         `json:"containerEnv,omitempty"`

	// Mounts declares bind/volume mounts the feature needs at runtime (e.g. DinD
	// needs /var/run/docker.sock bound from the host).
	Mounts []FeatureMount `json:"mounts,omitempty"`

	// Docker security requirements bubbled up into the runtime HostConfig.
	Privileged  bool     `json:"privileged,omitempty"`
	Init        bool     `json:"init,omitempty"`
	CapAdd      []string `json:"capAdd,omitempty"`
	SecurityOpt []string `json:"securityOpt,omitempty"`

	// Feature-level lifecycle hooks. These run while the feature is being
	// installed into the provisioning container — their effects are baked
	// into the cached image. Use `any` because devcontainer spec allows
	// string, []string, or map[string]string.
	OnCreateCommand      any `json:"onCreateCommand,omitempty"`
	PostCreateCommand    any `json:"postCreateCommand,omitempty"`
	PostStartCommand     any `json:"postStartCommand,omitempty"`
	PostAttachCommand    any `json:"postAttachCommand,omitempty"`
	UpdateContentCommand any `json:"updateContentCommand,omitempty"`
}

// FeatureMount describes a bind or volume mount declared by a feature.
type FeatureMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Type     string `json:"type,omitempty"` // "bind" or "volume"
	ReadOnly bool   `json:"readonly,omitempty"`
	// Configured marks a mount from the crew's own devcontainer config
	// (MergeConfigSecurity), as opposed to one a feature declares. The
	// runtime refuses an invalid configured mount and drops an invalid
	// feature mount with a warning; neither is ever mounted.
	Configured bool `json:"configured,omitempty"`
}

// allowedFeatureCapAdd is the whitelist of Linux capabilities a
// devcontainer feature is permitted to request. Anything outside this
// set is silently dropped — see UnmarshalJSON's privileged-strip block.
//
// NET_BIND_SERVICE is the only capability we currently recognise as a
// legitimate feature need: it lets a non-root process bind to ports
// below 1024 (common for features that run an HTTP server). Adding to
// this set should require security review.
var allowedFeatureCapAdd = map[string]struct{}{
	"NET_BIND_SERVICE": {},
}

func filterAllowedCapAdd(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, c := range in {
		if _, ok := allowedFeatureCapAdd[c]; ok {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// InstallsAfter is retained for backward compatibility — the canonical
// type is now []string (per devcontainer spec). Struct-form arrays in the
// wild are normalized into string IDs at unmarshal time via
// UnmarshalJSON on FeatureMetadata (see below) if we encounter them.
type InstallsAfter struct {
	ID string `json:"id"`
}

// UnmarshalJSON allows installsAfter to be either []string (spec) or
// []{id: string} (occasionally seen in the wild).
func (m *FeatureMetadata) UnmarshalJSON(data []byte) error {
	type raw struct {
		ID            string                    `json:"id"`
		Version       string                    `json:"version"`
		Name          string                    `json:"name"`
		Description   string                    `json:"description,omitempty"`
		Options       map[string]any            `json:"options,omitempty"`
		InstallsAfter json.RawMessage           `json:"installsAfter,omitempty"`
		DependsOn     map[string]map[string]any `json:"dependsOn,omitempty"`
		ContainerEnv  map[string]string         `json:"containerEnv,omitempty"`

		Mounts      []FeatureMount `json:"mounts,omitempty"`
		Privileged  bool           `json:"privileged,omitempty"`
		Init        bool           `json:"init,omitempty"`
		CapAdd      []string       `json:"capAdd,omitempty"`
		SecurityOpt []string       `json:"securityOpt,omitempty"`

		OnCreateCommand      any `json:"onCreateCommand,omitempty"`
		PostCreateCommand    any `json:"postCreateCommand,omitempty"`
		PostStartCommand     any `json:"postStartCommand,omitempty"`
		PostAttachCommand    any `json:"postAttachCommand,omitempty"`
		UpdateContentCommand any `json:"updateContentCommand,omitempty"`
	}
	var r raw
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	m.ID = r.ID
	m.Version = r.Version
	m.Name = r.Name
	m.Description = r.Description
	m.Options = r.Options
	m.DependsOn = r.DependsOn
	m.ContainerEnv = r.ContainerEnv
	m.Mounts = r.Mounts
	// Strip Docker-host-elevation requests at parse time. Devcontainer
	// features come from arbitrary OCI registries; a malicious feature
	// declaring `"privileged": true` or `"capAdd": ["SYS_ADMIN"]` would
	// otherwise bubble up to the container HostConfig and grant the
	// agent enough capability to escape the sandbox. The whole point of
	// running as UID 1001 with --cap-drop=ALL is undone if the feature
	// can selectively re-add what it wants. Operators who genuinely
	// need a privileged feature can apply it manually outside the
	// devcontainer-feature pipeline.
	m.Privileged = false
	m.CapAdd = filterAllowedCapAdd(r.CapAdd)
	m.SecurityOpt = nil // never honour security-opt overrides from features
	m.Init = r.Init
	m.OnCreateCommand = r.OnCreateCommand
	m.PostCreateCommand = r.PostCreateCommand
	m.PostStartCommand = r.PostStartCommand
	m.PostAttachCommand = r.PostAttachCommand
	m.UpdateContentCommand = r.UpdateContentCommand
	if len(r.InstallsAfter) > 0 && string(r.InstallsAfter) != "null" {
		// Try []string first.
		var strs []string
		if err := json.Unmarshal(r.InstallsAfter, &strs); err == nil {
			m.InstallsAfter = strs
		} else {
			// Fall back to []{id: string}.
			var objs []InstallsAfter
			if err := json.Unmarshal(r.InstallsAfter, &objs); err == nil {
				m.InstallsAfter = make([]string, 0, len(objs))
				for _, o := range objs {
					if o.ID != "" {
						m.InstallsAfter = append(m.InstallsAfter, o.ID)
					}
				}
			}
			// If neither form works, silently skip (non-critical field).
		}
	}
	return nil
}

// FeatureDownloader fetches devcontainer Features from OCI registries and
// caches them locally.
type FeatureDownloader struct {
	cacheDir string
	logger   *slog.Logger
}

// NewFeatureDownloader creates a downloader that stores extracted features
// under cacheDir.
func NewFeatureDownloader(cacheDir string, logger *slog.Logger) *FeatureDownloader {
	return &FeatureDownloader{
		cacheDir: cacheDir,
		logger:   logger,
	}
}

// ToFeatureRef converts the 5-return-value ParseFeatureRef into a FeatureRef
// struct for convenience. Exactly one of Tag / Digest is populated.
func ToFeatureRef(ref string) (FeatureRef, error) {
	registry, repo, tag, digest, err := ParseFeatureRef(ref)
	if err != nil {
		return FeatureRef{}, err
	}
	return FeatureRef{
		Registry: registry,
		Repo:     repo,
		Tag:      tag,
		Digest:   digest,
	}, nil
}

// cacheKey returns a truncated SHA-256 hex digest used as the cache directory
// name for the given reference string.
func cacheKey(ref string) string {
	h := sha256.Sum256([]byte(ref))
	return fmt.Sprintf("%x", h[:8]) // 16 hex chars
}

// cachePathFor returns the absolute path to the cache directory for ref.
func (d *FeatureDownloader) cachePathFor(ref string) string {
	return filepath.Join(d.cacheDir, cacheKey(ref))
}

// IsCached reports whether a usable cached copy of the feature exists.
// Requires BOTH install.sh and devcontainer-feature.json — a partial
// extraction that's missing metadata would fail later in readMetadata, so we
// treat it as a cache miss and force a re-download.
func (d *FeatureDownloader) IsCached(ref string) bool {
	dir := d.cachePathFor(ref)
	if _, err := os.Stat(filepath.Join(dir, "install.sh")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "devcontainer-feature.json")); err != nil {
		return false
	}
	return true
}

// featureEntryLocks holds one single-slot semaphore per absolute cache-entry
// path. It is package-level because callers construct FeatureDownloaders
// freely; a lock on the instance would not serialise two provisions in the
// same server. Entries are never removed — there is one per distinct feature
// ref.
var featureEntryLocks sync.Map

// lockFeatureEntry takes the entry's slot, or gives up when ctx ends so a
// cancelled provision does not queue behind a slow pull it no longer needs.
func lockFeatureEntry(ctx context.Context, dir string) (func(), error) {
	key := dir
	if abs, err := filepath.Abs(dir); err == nil {
		key = abs
	}
	v, _ := featureEntryLocks.LoadOrStore(key, make(chan struct{}, 1))
	slot := v.(chan struct{})
	select {
	case slot <- struct{}{}:
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for feature cache entry %s: %w", dir, ctx.Err())
	}
}

// ClearCache removes all cached features.
func (d *FeatureDownloader) ClearCache() error {
	return os.RemoveAll(d.cacheDir)
}

// Download fetches the OCI artifact for the given feature reference, extracts
// it into the local cache, and returns a ResolvedFeature. If a cached copy
// already exists it is returned without a network call. When a network error
// occurs but a cached copy is present, the cached version is used (offline
// resilience).
func (d *FeatureDownloader) Download(ctx context.Context, ref string, options map[string]any) (*ResolvedFeature, error) {
	dir := d.cachePathFor(ref)

	// Fast path: cache hit.
	if d.IsCached(ref) {
		d.logger.Debug("feature cache hit", "ref", ref, "dir", dir)
		return d.resolveFromCache(ref, dir)
	}

	// Serialise pulls of the same cache entry. Two crews that share a feature
	// used to both miss, both pull, and the second one's RemoveAll+Rename
	// deleted the tree the first was already copying and hashing — the
	// observed `lstat …/.crewship-digest: no such file or directory`. The
	// winner fills the entry; everyone who waited re-checks and hits.
	unlock, err := lockFeatureEntry(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if d.IsCached(ref) {
		d.logger.Debug("feature cache hit after wait", "ref", ref, "dir", dir)
		return d.resolveFromCache(ref, dir)
	}

	// Pull from OCI registry.
	if err := d.pull(ctx, ref, dir); err != nil {
		// Offline resilience: if the cache directory already has content
		// from a previous partial download, try using it.
		if d.IsCached(ref) {
			d.logger.Warn("OCI pull failed, using cached copy", "ref", ref, "error", err)
			return d.resolveFromCache(ref, dir)
		}
		return nil, fmt.Errorf("downloading feature %s: %w", ref, err)
	}

	return d.resolveFromCache(ref, dir)
}

// resolveFromCache reads metadata from an already-extracted cache directory.
func (d *FeatureDownloader) resolveFromCache(ref, dir string) (*ResolvedFeature, error) {
	meta, err := readMetadata(dir)
	if err != nil {
		return nil, fmt.Errorf("reading cached metadata for %s: %w", ref, err)
	}
	return &ResolvedFeature{
		Ref:      ref,
		Dir:      dir,
		Metadata: meta,
		Digest:   readFeatureDigest(dir),
	}, nil
}

// createExtractTempDir creates a private, crypto-randomly named temporary
// directory in the parent of destDir for atomic extraction. The created dir
// carries destDir's base name as a prefix so it is recognisable on disk, but
// the random suffix (from os.MkdirTemp, mode 0700) defeats the symlink/TOCTOU
// race that a predictable name would invite.
func createExtractTempDir(destDir string) (string, error) {
	// MkdirTemp needs the parent to exist; ClearCache (os.RemoveAll on the
	// cache root) may have removed it, so recreate it first to avoid ENOENT.
	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("ensuring temp dir parent %q: %w", parent, err)
	}
	return os.MkdirTemp(parent, filepath.Base(destDir)+".tmp-")
}

// pull fetches the OCI image for ref using go-containerregistry and extracts
// its first layer (the feature tarball) into destDir. Extraction is atomic:
// content is written to a temporary directory first, then renamed into place.
func (d *FeatureDownloader) pull(ctx context.Context, ref, destDir string) error {
	// ParseReference accepts both tag form (":1") and digest form ("@sha256:...").
	parsed, err := name.ParseReference(ref, name.StrictValidation)
	if err != nil {
		return fmt.Errorf("parsing OCI reference %q: %w", ref, err)
	}

	d.logger.Info("pulling feature", "ref", ref)

	img, err := remote.Image(parsed, remote.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("fetching image %q: %w", ref, err)
	}

	// Resolve the digest now, but do not record it yet. Writing it here — to
	// destDir, or from a defer — stamps it onto whatever is already cached,
	// and every failure path below returns while destDir still holds the
	// *previous* feature. That produces an entry whose content is one
	// version and whose provenance claims another. It is written into the
	// temp dir instead, so it arrives with the content it describes or not
	// at all.
	var digest string
	if dg, derr := img.Digest(); derr == nil {
		digest = dg.String()
	}
	if pinned, ok := parsed.(name.Digest); ok && digest != pinned.DigestStr() {
		return fmt.Errorf("OCI manifest for feature %q did not match its requested digest", ref)
	}

	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("listing layers for %q: %w", ref, err)
	}
	if len(layers) == 0 {
		return fmt.Errorf("image %q has no layers", ref)
	}

	// Devcontainer features are OCI artifacts with media type
	// "application/vnd.devcontainers.layer.v1+tar" (uncompressed tar).
	// Use Uncompressed() which handles both gzipped image layers and
	// raw-tar artifact layers transparently.
	rc, err := layers[0].Uncompressed()
	if err != nil {
		return fmt.Errorf("reading layer for %q: %w", ref, err)
	}
	defer rc.Close()

	// Extract into a temporary directory first, then rename atomically.
	// Use a crypto-random suffix (os.MkdirTemp) rather than a predictable
	// name: a deterministic temp path is a TOCTOU/symlink-race target an
	// attacker could pre-create to redirect extraction outside the cache.
	tempDir, err := createExtractTempDir(destDir)
	if err != nil {
		return fmt.Errorf("creating temp cache dir: %w", err)
	}
	// Ensure cleanup on failure.
	success := false
	defer func() {
		if !success {
			os.RemoveAll(tempDir)
		}
	}()

	if err := extractTarGz(rc, tempDir); err != nil {
		return fmt.Errorf("extracting layer for %q: %w", ref, err)
	}
	// A tar terminator can precede the layer reader's EOF. Finish the stream
	// so the registry client's blob digest verifier runs before publishing an
	// extracted feature. Accept normal archive padding within a strict bound.
	const maxTarPadding = 64 << 10
	padding, err := io.Copy(io.Discard, io.LimitReader(rc, maxTarPadding+1))
	if err != nil {
		return fmt.Errorf("verifying layer for %q: %w", ref, err)
	}
	if padding > maxTarPadding {
		return fmt.Errorf("unexpected trailing data in feature layer %q", ref)
	}

	// Validate that required files exist before committing.
	if _, err := os.Stat(filepath.Join(tempDir, "install.sh")); err != nil {
		return fmt.Errorf("extracted feature %q missing install.sh", ref)
	}
	if _, err := os.Stat(filepath.Join(tempDir, "devcontainer-feature.json")); err != nil {
		return fmt.Errorf("extracted feature %q missing devcontainer-feature.json", ref)
	}

	// Record provenance inside the staged directory so it moves with the
	// content in the rename below, rather than as a separate write that
	// could land — or fail — on its own.
	if digest != "" {
		if err := writeFeatureDigest(tempDir, digest); err != nil {
			return fmt.Errorf("recording digest for %q: %w", ref, err)
		}
	}

	// Place the new entry. Only an incomplete entry can be here (Download
	// re-checks under the entry lock), but it is moved aside rather than
	// deleted first, so there is never a moment where the path holds a
	// half-removed tree, and a failed rename leaves the old entry intact.
	var stale string
	if _, err := os.Lstat(destDir); err == nil {
		stale = destDir + ".stale-" + filepath.Base(tempDir)
		if err := os.Rename(destDir, stale); err != nil {
			return fmt.Errorf("moving incomplete cache dir aside: %w", err)
		}
	}
	if err := os.Rename(tempDir, destDir); err != nil {
		if stale != "" {
			_ = os.Rename(stale, destDir)
		}
		return fmt.Errorf("atomically placing cache dir: %w", err)
	}
	if stale != "" {
		_ = os.RemoveAll(stale)
	}
	success = true

	return nil
}

// extractTarGz reads a tar stream (already uncompressed — go-containerregistry's
// Uncompressed() handles any gzip layer transparently, and devcontainer feature
// artifacts use raw tar layers) and writes entries into destDir. It protects
// against path traversal by validating each entry name with filepath.IsLocal
// and verifying the resolved path lives under destDir.
//
// Why two layers: filepath.IsLocal rejects ".." / absolute paths at the
// entry-name level, which is enough for well-formed archives. filepath.Rel
// against the cleaned destination is the belt-and-braces check that
// covers exotic encodings the registry layer might have normalised
// differently than we do. We refuse symlinks outright — feature
// artifacts have never needed them and a symlink entry is a classic
// follow-on for an already-extracted file to redirect a later write
// outside the destination.
func extractTarGz(r io.Reader, destDir string) error {
	tr := tar.NewReader(r)
	cleanDest := filepath.Clean(destDir)
	// maxTotalSize bounds the cumulative bytes written across all
	// regular-file entries. The per-entry 50 MB cap (further down in
	// the TypeReg branch) alone doesn't stop a tar bomb: 10 000
	// entries × 49 MB each still extracts ~480 GB. Real devcontainer
	// feature archives sit well under 100 MB; 500 MB leaves an
	// order-of-magnitude headroom for legitimate growth while
	// denying the unbounded write. Audit M24.
	const maxTotalSize int64 = 500 << 20
	var totalExtracted int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading tar entry: %w", err)
		}

		// Symlinks and hardlinks can redirect later writes outside the
		// destination even when the link entry itself is in-bounds —
		// drop them. Feature artifacts are flat trees of files; if a
		// future feature needs a link, we'll add an explicit allowlist.
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			continue
		}

		cleanName := filepath.Clean(hdr.Name)
		// IsLocal rejects "..", absolute paths, and (on Windows)
		// reserved names like NUL/CON — exactly the class of entries an
		// attacker would use for traversal.
		if cleanName == "." || !filepath.IsLocal(cleanName) {
			continue
		}
		target := filepath.Join(cleanDest, cleanName)

		// Defence in depth: after filepath.Join verify the result
		// really lives under destDir.
		rel, relErr := filepath.Rel(cleanDest, target)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			// Limit extraction to 50 MB per file as a safety measure.
			const maxFileSize = 50 << 20
			if hdr.Size > maxFileSize {
				return fmt.Errorf("tar entry %q exceeds max size (%d > %d)", hdr.Name, hdr.Size, maxFileSize)
			}
			// Cumulative cap: refuse the archive if extracting this
			// entry would push the total past maxTotalSize. We compare
			// against the claimed hdr.Size here (the upper bound on
			// what io.Copy will actually write below); a tar that
			// claims small but streams huge is already bounded by the
			// per-file io.LimitReader.
			if totalExtracted+hdr.Size > maxTotalSize {
				return fmt.Errorf("tar archive exceeds cumulative size cap (%d > %d) at entry %q",
					totalExtracted+hdr.Size, maxTotalSize, hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode)
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, io.LimitReader(tr, maxFileSize))
			f.Close()
			if err != nil {
				return err
			}
			totalExtracted += n
		}
	}
	return nil
}

// readMetadata parses devcontainer-feature.json from the given directory.
func readMetadata(dir string) (FeatureMetadata, error) {
	data, err := os.ReadFile(filepath.Join(dir, "devcontainer-feature.json"))
	if err != nil {
		return FeatureMetadata{}, fmt.Errorf("reading devcontainer-feature.json: %w", err)
	}
	var meta FeatureMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return FeatureMetadata{}, fmt.Errorf("parsing devcontainer-feature.json: %w", err)
	}
	return meta, nil
}

// featureRefKey normalizes a feature reference to its tag/digest-stripped,
// lowercased OCI path — registry namespace preserved. Upstream features
// express installsAfter as full refs (e.g.
// "ghcr.io/devcontainers/features/common-utils"), so this is the primary
// matching key. Keeping the namespace is what stops two registries that
// publish the same leaf name (.../features/git vs
// .../features-community/git) from collapsing into one graph node. A bare id
// with no registry passes through unchanged, so it doubles as the key for
// installsAfter entries written as short ids.
func featureRefKey(s string) string {
	if s == "" {
		return ""
	}
	// Drop a digest suffix (...@sha256:hex).
	if i := strings.Index(s, "@"); i >= 0 {
		s = s[:i]
	}
	// Drop a tag suffix — the tag colon follows the last path segment.
	if slash := strings.LastIndex(s, "/"); slash >= 0 {
		if colon := strings.LastIndex(s, ":"); colon > slash {
			s = s[:colon]
		}
	} else if colon := strings.LastIndex(s, ":"); colon >= 0 {
		s = s[:colon]
	}
	return strings.ToLower(s)
}

// featureLeafKey reduces a reference to just its lowercased leaf segment. Used
// only as a fallback for bare-id matching (a feature's Metadata.ID is the
// short leaf, and a few features list installsAfter by bare id). Leaf keys can
// collide across registries, so featureRefKey is always tried first.
func featureLeafKey(s string) string {
	s = featureRefKey(s)
	if slash := strings.LastIndex(s, "/"); slash >= 0 {
		s = s[slash+1:]
	}
	return s
}

// indexOfCommonUtils returns the position of the common-utils feature in the
// slice, or -1 if absent. Detected via its canonical ref (any tag/digest) or
// its leaf id so it works whether or not Ref/Metadata are fully populated.
func indexOfCommonUtils(features []*ResolvedFeature) int {
	for i, f := range features {
		if f == nil {
			continue
		}
		if featureLeafKey(f.Metadata.ID) == "common-utils" || isCommonUtilsRef(f.Ref) {
			return i
		}
	}
	return -1
}

// SortFeatures performs a topological sort of features based on their
// installsAfter dependencies. Features with no dependencies or whose
// dependencies are not in the input set come first. The sort is stable:
// features at the same dependency depth retain their original order.
//
// common-utils is special-cased to install first: it creates the `agent` user
// (UID 1001) that every other feature's install.sh assumes exists
// (claude-code/github-cli call `su agent`), and features routinely forget to
// declare the dependency. An implicit edge common-utils → every other feature
// guarantees it leads without relying on each author getting installsAfter
// right.
func SortFeatures(features []*ResolvedFeature) []*ResolvedFeature {
	if len(features) <= 1 {
		return features
	}

	// Index each feature by its full normalized OCI ref (namespace-preserving,
	// the primary key) and by its bare leaf id (fallback). installsAfter
	// entries are full refs in practice but occasionally bare ids, so both
	// forms can resolve. Ref keys are written first; leaf keys may collide
	// across registries, which is why lookups try the full ref first.
	idIndex := make(map[string]int, len(features)*2)
	for i, f := range features {
		if k := featureRefKey(f.Ref); k != "" {
			idIndex[k] = i
		}
		if k := featureLeafKey(f.Metadata.ID); k != "" {
			if _, exists := idIndex[k]; !exists {
				idIndex[k] = i
			}
		}
	}
	lookupDep := func(dep string) (int, bool) {
		if j, ok := idIndex[featureRefKey(dep)]; ok {
			return j, true
		}
		j, ok := idIndex[featureLeafKey(dep)]
		return j, ok
	}

	// Kahn's algorithm for topological sort.
	n := len(features)
	inDegree := make([]int, n)
	adjList := make([][]int, n)
	addEdge := func(from, to int) {
		adjList[from] = append(adjList[from], to)
		inDegree[to]++
	}

	for i, f := range features {
		for _, depID := range f.Metadata.InstallsAfter {
			if j, ok := lookupDep(depID); ok && j != i {
				addEdge(j, i)
			}
		}
	}

	// Force common-utils first via implicit edges. Only safe to add when
	// common-utils has no incoming dependency of its own (inDegree == 0) — the
	// real-world case — so the added edges can never close a cycle.
	if cu := indexOfCommonUtils(features); cu >= 0 && inDegree[cu] == 0 {
		existing := make(map[int]bool, len(adjList[cu]))
		for _, t := range adjList[cu] {
			existing[t] = true
		}
		for i := range features {
			if i != cu && !existing[i] {
				addEdge(cu, i)
			}
		}
	}

	// Seed with zero-degree nodes in original order (stable).
	var queue []int
	for i := 0; i < n; i++ {
		if inDegree[i] == 0 {
			queue = append(queue, i)
		}
	}

	result := make([]*ResolvedFeature, 0, n)
	for len(queue) > 0 {
		idx := queue[0]
		queue = queue[1:]
		result = append(result, features[idx])

		// Sort neighbours to maintain stability.
		neighbours := adjList[idx]
		sort.Ints(neighbours)
		for _, next := range neighbours {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}

	// If there's a cycle, append remaining features in original order.
	if len(result) < n {
		seen := make(map[int]bool, len(result))
		for _, rf := range result {
			for i, orig := range features {
				if orig == rf {
					seen[i] = true
					break
				}
			}
		}
		for i, f := range features {
			if !seen[i] {
				result = append(result, f)
			}
		}
	}

	return result
}
