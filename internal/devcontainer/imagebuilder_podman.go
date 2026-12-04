package devcontainer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
)

const podmanFeatureBuilderEnv = "CREWSHIP_EXPERIMENTAL_PODMAN_FEATURE_BUILDER"
const podmanBuildContextLimit = 64 << 20
const podmanBuildExtraHosts = `["host.docker.internal:host-gateway"]`

type podmanBuildClient interface {
	CommitClient
	daemonHoster
	ImageBuild(context.Context, io.Reader, client.ImageBuildOptions) (client.ImageBuildResult, error)
}

// podmanFeatureBuilder sends the staged context to the same API client used
// for image inspection and container creation. It never consults a CLI context
// or opens an independent Podman store. Selection remains explicitly opt-in.
type podmanFeatureBuilder struct {
	client podmanBuildClient
}

func newPodmanFeatureBuilder(runtime CommitClient) *podmanFeatureBuilder {
	api, ok := runtime.(podmanBuildClient)
	if !ok {
		return nil
	}
	socket, ok := strings.CutPrefix(api.DaemonHost(), "unix://")
	if !ok || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || socket == "/" {
		return nil
	}
	return &podmanFeatureBuilder{client: api}
}

func (b *podmanFeatureBuilder) supportsBuild(ctx context.Context, features []*ResolvedFeature, options map[string]map[string]any) bool {
	if b == nil {
		return false
	}
	// The renderer stages files by feature ID. The exec installer can
	// handle multiple references with the same ID in sequence.
	seen := make(map[string]bool, len(features))
	for _, feature := range features {
		id := feature.Metadata.ID
		// Buildah records RUN instructions in image history. Do not copy
		// caller-supplied feature options into that history.
		if !featureIDRe.MatchString(id) || seen[id] || !featureOptionsSafeForImageHistory(feature.Ref, options[feature.Ref]) {
			return false
		}
		for _, assignment := range featureBuildEnv(feature.Metadata, nil) {
			if strings.ContainsAny(assignment, "\x00\r\n") {
				return false
			}
		}
		seen[id] = true
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ok, err := dockerutil.DetectPodman(probeCtx, b.client)
	return err == nil && ok
}

// Crewship injects the fixed account and Boolean settings below into its
// standard common-utils feature. Those values cannot carry credentials.
func featureOptionsSafeForImageHistory(ref string, options map[string]any) bool {
	if len(options) == 0 {
		return true
	}
	if featureRefKey(ref) != featureRefKey(commonUtilsFeatureRef) {
		return false
	}
	for key, value := range options {
		var expected string
		switch key {
		case "username":
			expected = agentUsername
		case "userUid", "userGid":
			expected = agentUID
		case "installZsh", "upgradePackages", "configureZshAsDefaultShell":
			expected = "false"
		default:
			return false
		}
		if fmt.Sprint(value) != expected {
			return false
		}
	}
	return true
}

func (b *podmanFeatureBuilder) build(ctx context.Context, dir, tag, contextKey string, onLog func(string), noCache bool) (string, error) {
	archive, err := os.CreateTemp("", "crewship-podman-build-*.tar")
	if err != nil {
		return "", fmt.Errorf("create Podman build archive: %w", err)
	}
	defer func() {
		_ = archive.Close()
		_ = os.Remove(archive.Name())
	}()
	bounded := &boundedBuildContext{w: archive, left: podmanBuildContextLimit}
	if err := writeBuildContextTar(bounded, dir); err != nil {
		return "", fmt.Errorf("archive Podman build context: %w", err)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewind Podman build context: %w", err)
	}
	// Podman's Docker-compatible endpoint uses local layer caching by default
	// when the request does not override its layers option. Podman decodes
	// extrahosts as a JSON list in one query value. ImageBuild forwards the
	// supplied values unchanged.
	result, err := b.client.ImageBuild(ctx, archive, client.ImageBuildOptions{
		Tags:        []string{tag},
		NoCache:     noCache,
		Remove:      true,
		ForceRemove: true,
		ExtraHosts:  []string{podmanBuildExtraHosts},
	})
	if err != nil {
		return "", fmt.Errorf("start Podman image build: %w", err)
	}
	defer result.Body.Close()
	id, err := readPodmanBuildID(result.Body, onLog)
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	pinned, err := b.pinFeatureTag(ctx, tag, contextKey)
	if err != nil {
		return "", err
	}
	if pinned != id {
		return "", fmt.Errorf("Podman feature tag %s identifies %s, expected %s", tag, pinned, id)
	}
	return id, nil
}

func (b *podmanFeatureBuilder) pinFeatureTag(ctx context.Context, tag, contextKey string) (string, error) {
	image, err := b.client.ImageInspect(ctx, tag)
	if err != nil {
		return "", fmt.Errorf("inspect Podman feature tag %s: %w", tag, err)
	}
	id := dockerutil.ConfigImageID(image.ID)
	if id == "" || image.Config == nil || ImageAcquisitionRef(image.Config.Labels) != tag ||
		image.Config.Labels[ImageAcquisitionKeyLabel] != contextKey {
		return "", fmt.Errorf("Podman feature tag %s has no verified immutable identity and provenance", tag)
	}
	return id, nil
}

type boundedBuildContext struct {
	w    io.Writer
	left int64
}

func (w *boundedBuildContext) Write(data []byte) (int, error) {
	if int64(len(data)) > w.left {
		return 0, fmt.Errorf("build context exceeds %d bytes", podmanBuildContextLimit)
	}
	n, err := w.w.Write(data)
	w.left -= int64(n)
	return n, err
}

func readPodmanBuildID(body io.Reader, onLog func(string)) (string, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var id string
	for scanner.Scan() {
		var event struct {
			Stream      string `json:"stream"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
			Aux struct {
				ID string `json:"ID"`
			} `json:"aux"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			return "", fmt.Errorf("decode Podman build event: %w", err)
		}
		if msg := event.ErrorDetail.Message; msg != "" {
			return "", fmt.Errorf("Podman build failed: %s", buildLogScrubber.Scrub(strings.TrimSpace(msg)))
		}
		if msg := event.Error; msg != "" {
			return "", fmt.Errorf("Podman build failed: %s", buildLogScrubber.Scrub(strings.TrimSpace(msg)))
		}
		if event.Aux.ID != "" {
			candidate := dockerutil.ConfigImageID(event.Aux.ID)
			if candidate == "" || (id != "" && candidate != id) {
				return "", fmt.Errorf("Podman build reported an invalid or conflicting image ID")
			}
			id = candidate
		}
		if onLog != nil {
			for _, line := range strings.Split(strings.TrimRight(event.Stream, "\n"), "\n") {
				if line != "" {
					onLog(line)
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("read Podman build stream: %w", err)
	}
	if id == "" {
		return "", fmt.Errorf("Podman build stream ended without an immutable image ID")
	}
	return id, nil
}
