package devcontainer

// Image-cache memoization + content-addressable hashing for cached
// images. Extracted from provisioner.go for readability — pure data
// flow, no install logic.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

type imageListCacheEntry struct {
	images    []image.Summary
	fetchedAt time.Time
}

const imageListTTL = 60 * time.Second

// v4 publishes immutable Docker IDs. A new namespace of hash-derived cache
// aliases prevents a rebuild from moving a v3 tag still referenced by a crew.
const provisionerSchemaVersion = "v4"

// cacheImageTag returns the Docker image tag for a given config hash.

func cacheImageTag(configHash string) string {
	return namespacedTag(cacheImageRepoPrefix, "", configHash)
}

// cacheImageRepoPrefix is the repository of provisioned crew images. An
// installation with a settled identity publishes under
// crewship-cache:<namespace>-<hash> (see Provisioner.cacheTag); the bare
// crewship-cache:<hash> form is the legacy, unowned name.
const cacheImageRepoPrefix = "crewship-cache:"

// configHash computes a deterministic SHA-256 hash from the base image,
// devcontainer config, mise config, AND the generated Dockerfile.
//
// Canonical JSON representation: Config.MarshalJSON emits a map with sorted
// keys (Go's json package sorts map[string]X keys). miseConfig is re-parsed
// and re-marshaled so that whitespace / key-order differences in the stored
// JSON produce the same hash. Unparseable mise config falls back to raw.
//
// dockerfile is the (deterministic) output of GenerateDockerfile for this
// config — see dockerfileGenFingerprint. Hashing it means a CODE change to
// Dockerfile generation (e.g. a new ENV line, the yarn.list remediation, the
// RUN template) produces a fresh hash → a new crewship-cache:<hash> tag → a
// rebuild, instead of silently reusing a stale image baked by the OLD
// generator. Before this, configHash ignored the Dockerfile entirely, so a
// generator change never invalidated already-cached images.
//
// Note: changing the canonicalization changes existing hashes once; users
// will re-provision on next run. Document in CHANGELOG when bumped.
func configHash(baseImage string, cfg *Config, miseConfig, dockerfile string) string {
	h := sha256.New()
	h.Write([]byte(provisionerSchemaVersion))
	h.Write([]byte(AgentToolProfile()))
	h.Write([]byte("|"))
	h.Write([]byte(HomeProfileGuardScript(HomeProfileSeeds...)))
	h.Write([]byte("|"))
	h.Write([]byte(baseImage))
	h.Write([]byte("|"))

	// Canonicalize cfg via hashRelevantMap, which omits runtime-only fields
	// like postStartCommand. Tweaking a start hook must not invalidate the
	// cached image — only image content should.
	cfgCanon, _ := json.Marshal(cfg.hashRelevantMap())
	h.Write(cfgCanon)
	h.Write([]byte("|"))
	if cfg.GitHubMCPServer {
		h.Write([]byte(githubMCPReleaseKey()))
	}

	// Canonicalize miseConfig by parsing + re-marshaling. Falls back to raw
	// bytes if the config is not valid JSON.
	if miseConfig != "" {
		h.Write([]byte(miseBootstrapCacheSalt(miseConfig)))
		var miseData any
		if err := json.Unmarshal([]byte(miseConfig), &miseData); err == nil {
			// Older installers ignored unknown lock input. Never reuse an image
			// built before locked installation was enforced for this definition.
			if fields, ok := miseData.(map[string]any); ok && fields["lock"] != nil {
				h.Write([]byte("mise-lock-install-v1|"))
			}
			sortedMise, _ := json.Marshal(miseData)
			h.Write(sortedMise)
		} else {
			h.Write([]byte(miseConfig))
		}
	}

	// Fold in the generated Dockerfile so changes to the build-logic that
	// produces it bust the cache. Deterministic by construction
	// (GenerateDockerfile sorts env keys and emits a stable layer order).
	h.Write([]byte("|"))
	h.Write([]byte(dockerfile))

	return hex.EncodeToString(h.Sum(nil))
}

// miseBootstrapCacheSalt is present only when provisioning installs mise.
func miseBootstrapCacheSalt(config string) string {
	mise, err := ParseMiseConfig(config)
	if err != nil || mise.IsEmpty() {
		return ""
	}
	return "mise-bootstrap:" + miseBootstrapVersion + ":" + miseBootstrapSHA256 + "|"
}

// A feature may supply the CLI without changing mise. Include the installer
// policy for each verified binary so an older image cannot be restamped with
// a newer release. A change to an unrelated adapter must keep the same key.
// Explicit feature options and mise pins are separately covered by configHash.
func requiredBinariesHashSalt(bins []string) string {
	return binariesHashSalt(bins, adapterCLIs)
}

func binariesHashSalt(bins []string, recipes []AdapterCLI) string {
	if len(bins) == 0 {
		return ""
	}
	releases := make(map[string]AdapterCLI, len(bins))
	for _, binary := range bins {
		// Keep unknown required binaries in the key too. JSON sorts map keys.
		releases[binary] = AdapterCLI{}
		for _, cli := range recipes {
			if cli.Binary == binary {
				releases[binary] = cli
				break
			}
		}
	}
	policy, _ := json.Marshal(releases)
	return "|adapter-binaries:" + string(policy) + agentCLIRelocationSalt
}

// dockerfileGenFingerprint returns a deterministic representation of the
// Dockerfile-generation logic for a given base image + config, suitable for
// folding into configHash. It renders the feature-INDEPENDENT skeleton of the
// generated Dockerfile (the FROM line, the known-broken-repo remediation, and
// the root-level containerEnv → ENV directives) via the real GenerateDockerfile
// code path with no resolved features.
//
// The dependency graph is hashed separately. Here we render the
// skeleton PLUS one fixed SYNTHETIC feature: that exercises the per-feature
// COPY/RUN/install-env rendering CODE without resolving anything, so an edit to
// that template (the COPY layout, the RUN mount/install line, the contract-env
// assembly) changes the fingerprint and busts the cache automatically — closing
// the gap where a per-feature rendering change previously needed a manual
// provisionerSchemaVersion bump. The feature's data still isn't covered (real
// feature refs/metadata live in cfg.Features in the hash); this covers the
// generator CODE.
//
// On the (unexpected) generation error the fingerprint degrades to an empty
// string — the hash still includes provisionerSchemaVersion + cfg, so this
// never makes cache correctness worse than the pre-fix behaviour.
func dockerfileGenFingerprint(baseImage string, cfg *Config) string {
	df, err := GenerateDockerfile(DockerfileBuild{
		BaseImage: baseImage,
		RootEnv:   cfg.ContainerEnv,
		Features: []*ResolvedFeature{{
			Ref: "crewship.dev/fingerprint-probe:1",
			Dir: "/fingerprint-probe",
			Metadata: FeatureMetadata{
				ID:           "fingerprint-probe",
				Version:      "1",
				Name:         "fingerprint probe",
				ContainerEnv: map[string]string{"PROBE_PATH": "/opt/fingerprint-probe/bin"},
			},
		}},
	})
	if err != nil {
		return ""
	}
	return df
}

// cacheTagLock is one tag's lock: a one-slot channel, so a waiter can give
// up when its context ends. refs counts holders and waiters, and the entry is
// dropped when it reaches zero.
type cacheTagLock struct {
	slot chan struct{}
	refs int
}

// lockCacheTag serialises provisions that would write the same
// crewship-cache:<hash> tag. Without it, two crews with identical
// requirements provisioned at once both missed the cache, both built, and
// both committed the tag; the containerd image store rejects the second with
// AlreadyExists, failing that crew's provision (#4816). The caller re-checks
// the cache after taking the lock, so the one that waited is a cache hit.
// Different tags never wait on each other. The returned unlock must be called
// exactly once; on a context error nothing is held.
func (p *Provisioner) lockCacheTag(ctx context.Context, tag string) (func(), error) {
	p.cacheTagMu.Lock()
	if p.cacheTagLocks == nil {
		p.cacheTagLocks = make(map[string]*cacheTagLock)
	}
	l := p.cacheTagLocks[tag]
	if l == nil {
		l = &cacheTagLock{slot: make(chan struct{}, 1)}
		p.cacheTagLocks[tag] = l
	}
	l.refs++
	p.cacheTagMu.Unlock()

	release := func() {
		p.cacheTagMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(p.cacheTagLocks, tag)
		}
		p.cacheTagMu.Unlock()
	}

	select {
	case l.slot <- struct{}{}:
	case <-ctx.Done():
		release()
		return nil, fmt.Errorf("waiting for another provision of %s: %w", tag, ctx.Err())
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-l.slot
			release()
		})
	}, nil
}

// IsCached reports whether a cached image for the given config hash exists.

func (p *Provisioner) IsCached(ctx context.Context, hash string) (bool, error) {
	tag := p.cacheTag(hash)
	return p.imageExists(ctx, tag)
}

// imageExists checks whether a locally available image matches the given
// reference (e.g. "crewship-cache:a1b2c3d4e5f6"). Uses the cached image list
// when fresh.
//
// A list hit is confirmed against the daemon with one ImageInspect before it
// is believed. The list is memoised for imageListTTL, and an operator's
// `docker rmi crewship-cache:<hash>` (or a `docker system prune` under disk
// pressure) inside that window left the tag in the list with nothing behind
// it: Provision answered cache_hit → ready without building, the crew's
// start then failed on the missing image, and the chat re-enqueued a
// provision that hit the same stale entry — 83 provisions in one second,
// stopped only by the rate limiter (#2431). A definitive not-found drops the
// memoised list and answers "absent", so the caller falls through to the
// build. Any other inspect error is "cannot tell" and the list hit stands,
// the same stance waitForImage takes on a probe that errors: a transport
// hiccup must not cost a six-minute rebuild.

func (p *Provisioner) imageExists(ctx context.Context, ref string) (bool, error) {
	imgs, err := p.listImages(ctx)
	if err != nil {
		return false, fmt.Errorf("listing images: %w", err)
	}
	listed := false
	qualifiedAlias := false
	for _, img := range imgs {
		for _, tag := range img.RepoTags {
			if tag == "localhost/"+ref || tag == "docker.io/library/"+ref {
				qualifiedAlias = true
			}
			if tag == ref {
				listed = true
				break
			}
		}
		if listed {
			break
		}
	}
	if !listed {
		if !qualifiedAlias {
			return false, nil
		}
		// Podman can list a locally built short name under a registry-qualified
		// RepoTag. These local aliases only select a candidate for inspection. Ask the
		// same daemon that will create the container to resolve
		// the requested name. ImageInspect only looks in its local store.
		_, err := p.docker.ImageInspect(ctx, ref)
		switch {
		case err == nil:
			return true, nil
		case isImageNotFound(err):
			return false, nil
		default:
			return false, fmt.Errorf("resolve local image %q: %w", ref, err)
		}
	}
	if _, err := p.docker.ImageInspect(ctx, ref); err != nil {
		if isImageNotFound(err) {
			p.logger.Info("image listed but gone from the daemon; dropping the memoised image list", "ref", ref)
			p.invalidateImageListCache()
			return false, nil
		}
		p.logger.Warn("could not confirm listed image against the daemon; trusting the list", "ref", ref, "error", err)
	}
	return true, nil
}

// isImageNotFound reports whether err is the daemon saying an image (or the
// object a container was to be created from) does not exist. The client maps
// the daemon's 404 to a containerd NotFound; the substrings cover the same
// answer once it has been flattened into text by a wrapping layer ("No such
// image: …" from ContainerCreate, "no such object: …" from ContainerStart).
func isImageNotFound(err error) bool {
	if err == nil {
		return false
	}
	if cerrdefs.IsNotFound(err) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "no such image") || strings.Contains(lower, "no such object")
}

// listImages returns the local image summaries, using a short-lived cache to
// avoid hammering the Docker daemon. Cache is invalidated on our own
// ImagePull/ImageCommit calls and on TTL expiry. External `docker rmi` is
// picked up after the TTL window (default 60s).

func (p *Provisioner) listImages(ctx context.Context) ([]image.Summary, error) {
	p.imageListMu.Lock()
	defer p.imageListMu.Unlock()

	if p.imageListCache.images != nil && time.Since(p.imageListCache.fetchedAt) < imageListTTL {
		return p.imageListCache.images, nil
	}
	listResult, err := p.docker.ImageList(ctx, client.ImageListOptions{})
	if err != nil {
		return nil, err
	}
	imgs := listResult.Items
	p.imageListCache = imageListCacheEntry{images: imgs, fetchedAt: time.Now()}
	return imgs, nil
}

// invalidateImageListCache forces the next listImages call to hit the Docker
// daemon. Call after any operation that mutates the local image set
// (ImagePull, ImageCommit, ImageRemove).

func (p *Provisioner) invalidateImageListCache() {
	p.imageListMu.Lock()
	p.imageListCache = imageListCacheEntry{}
	p.imageListMu.Unlock()
}

// InvalidateImageListCache is the exported form of invalidateImageListCache
// for callers outside this package that learn the local image set changed
// behind our back — the runtime provider failing a crew container start on
// "no such image" is the daemon telling us the memoised list is wrong, and
// the next Provision must relist rather than report a cache hit (#2431).
func (p *Provisioner) InvalidateImageListCache() {
	if p == nil {
		return
	}
	p.invalidateImageListCache()
}

// Provision builds a cached image by installing devcontainer features and
// running post-create commands in a temporary container. If a cached image
// already exists, it returns immediately.
