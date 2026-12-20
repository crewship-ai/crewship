package devcontainer

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/managedlaunch"
)

// writeToolchainInventory is shared by exec/commit and Dockerfile recording.
// Probes run as the agent; Crewship supplies no provider credentials. Their
// time and output are bounded. Unsupported --version records unknown evidence.
func writeToolchainInventory(ctx context.Context, containerID string, bins []string, containerEnv map[string]string, exec ExecFunc, expectedClaudeVersion string) error {
	if len(bins) == 0 {
		return nil
	}
	known := map[string]bool{}
	for _, cli := range adapterCLIs {
		known[cli.Binary] = true
	}
	var quoted []string
	for _, binary := range SortedBinaries(bins) {
		if !known[binary] {
			continue
		}
		quoted = append(quoted, shellQuote(binary))
	}
	if len(quoted) == 0 {
		return nil
	}
	setup := "rm -rf " + toolchainDirectory + " && mkdir -p " + toolchainDirectory + " && chown 1001:1001 " + toolchainDirectory + " && chmod 0700 " + toolchainDirectory
	if _, code, err := exec(ctx, containerID, []string{"sh", "-c", setup}, "0:0", nil); err != nil || code != 0 {
		return fmt.Errorf("prepare toolchain inventory")
	}
	searchPath := containerEnv["PATH"]
	if searchPath == "" {
		searchPath = NativeToolPath("${containerEnv:PATH}")
	}
	searchPath = strings.ReplaceAll(searchPath, "${PATH}", "${containerEnv:PATH}")
	parts := strings.Split(searchPath, "${containerEnv:PATH}")
	for i := range parts {
		parts[i] = shellQuote(parts[i])
	}
	pathExpression := strings.Join(parts, `"$PATH"`)
	script := "umask 077\nexport PATH=" + pathExpression + "\n" +
		"export HOME=/home/agent DISABLE_AUTOUPDATER=1\n" +
		"for binary in " + strings.Join(quoted, " ") + "; do\n" +
		"  command -v \"$binary\" > " + toolchainDirectory + "/\"$binary\".path || :\n" +
		"  (ulimit -f 8; timeout -k 1 8 \"$binary\" --version > " + toolchainDirectory + "/\"$binary\".version 2>/dev/null)\n" +
		"  code=$?\n" +
		"  printf '%s\\n' \"$code\" > " + toolchainDirectory + "/\"$binary\".status || exit 1\n" +
		"  if test -x /usr/local/bin/mise; then\n" +
		"    native=$(timeout -k 1 8 /usr/local/bin/mise which \"$binary\" 2>/dev/null) && canonical=$(readlink -f \"$native\") && test \"$native\" = \"$canonical\" && {\n" +
		"      printf '%s\\n' \"$native\" > " + toolchainDirectory + "/\"$binary\".native-path\n" +
		"      (ulimit -f 8; timeout -k 1 8 \"$native\" --version > " + toolchainDirectory + "/\"$binary\".native-version 2>/dev/null)\n" +
		"      printf '%s\\n' \"$?\" > " + toolchainDirectory + "/\"$binary\".native-status\n" +
		"    }; fi\n" +
		"done\nprintf '1\\n' > " + toolchainDirectory + "/schema\n"
	if expectedClaudeVersion != "" {
		script += "claude_version=$(cat " + toolchainDirectory + "/claude.version)\n" +
			"claude_version=${claude_version% (Claude Code)}\n" +
			"test \"$(cat " + toolchainDirectory + "/claude.status)\" = 0 && " +
			"test \"${claude_version#v}\" = " + shellQuote(expectedClaudeVersion) + " || exit 1\n"
	}
	probeEnv := []string{"HOME=/home/agent", "DISABLE_AUTOUPDATER=1"}
	for _, kv := range MiseRuntimeEnv {
		value := kv[1]
		if override, ok := containerEnv[kv[0]]; ok {
			value = override
		}
		probeEnv = append(probeEnv, kv[0]+"="+value)
	}
	if _, code, err := exec(ctx, containerID, []string{"sh", "-c", script}, "1001:1001", probeEnv); err != nil || code != 0 {
		if expectedClaudeVersion != "" {
			return fmt.Errorf("toolchain inventory did not verify Claude Code %s", expectedClaudeVersion)
		}
		return fmt.Errorf("write toolchain inventory")
	}
	seal := "chown -R 0:0 " + toolchainDirectory + " && chmod -R go-w " + toolchainDirectory
	if _, code, err := exec(ctx, containerID, []string{"sh", "-c", seal}, "0:0", nil); err != nil || code != 0 {
		return fmt.Errorf("seal toolchain inventory")
	}
	return nil
}

type imageFileCopier interface {
	CopyFromContainer(context.Context, string, client.CopyFromContainerOptions) (client.CopyFromContainerResult, error)
}

// Keep successful file observations for a bounded set of immutable images on
// this provisioner's daemon. Callers independently qualify each provisioning
// result and may modify it, so they receive their own copy.
type toolchainReadCache struct {
	mu      sync.Mutex
	entries [32]*ToolchainInventory
	next    int
}

func (c *toolchainReadCache) lookup(request *ToolchainInventory) *ToolchainInventory {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry != nil && entry.ImageID == request.ImageID && slices.EqualFunc(entry.Tools, request.Tools, func(a, b ToolchainTool) bool {
			return a.Binary == b.Binary
		}) {
			return cloneToolchainObservation(entry)
		}
	}
	return nil
}

func (c *toolchainReadCache) remember(inventory *ToolchainInventory) {
	for _, tool := range inventory.Tools {
		if tool.Status != "observed" || (tool.ManagedPath != "" && tool.LaunchArtifact == nil) {
			return // a missing observation or failed artifact read must be retried
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[c.next] = cloneToolchainObservation(inventory)
	c.next = (c.next + 1) % len(c.entries)
}

func cloneToolchainObservation(inventory *ToolchainInventory) *ToolchainInventory {
	result := *inventory
	result.Qualification = nil // qualification is per run, not part of the image file observation
	result.Tools = slices.Clone(inventory.Tools)
	for i, tool := range result.Tools {
		if tool.LaunchArtifact != nil {
			artifact := *tool.LaunchArtifact
			result.Tools[i].LaunchArtifact = &artifact
		}
	}
	return &result
}

// inspectToolchain pins inspection to the immutable image ID and reads the
// artifact through a stopped temporary container. No entrypoint is executed,
// no workload is interrupted, and archive entries are never extracted on host.
func (p *Provisioner) inspectToolchain(ctx context.Context, image string, bins []string) *ToolchainInventory {
	if len(bins) == 0 {
		return nil
	}
	unknown := unknownToolchain(bins)
	copier, ok := p.docker.(imageFileCopier)
	if !ok {
		return unknown
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	inspected, err := p.docker.ImageInspect(ctx, image)
	inspected.ID = dockerutil.ConfigImageID(inspected.ID)
	if err != nil || inspected.ID == "" {
		return unknown
	}
	unknown.ImageID = inspected.ID
	if cached := p.toolchainReads.lookup(unknown); cached != nil {
		return cached
	}
	created, err := dockerutil.CreateContainer(ctx, p.docker, client.ContainerCreateOptions{
		Config:     &container.Config{Image: inspected.ID, User: "1001:1001", Entrypoint: []string{"/bin/true"}, Labels: map[string]string{TempContainerLabelKey: TempContainerLabelValue}},
		HostConfig: &container.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}},
		Name:       tempContainerName(),
	})
	if err != nil {
		return unknown
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if _, err := p.docker.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			p.logger.Warn("remove toolchain inspection container", "container_id", created.ID, "error", err)
		}
	}()
	copied, err := copier.CopyFromContainer(ctx, created.ID, client.CopyFromContainerOptions{SourcePath: toolchainDirectory})
	if err != nil {
		return unknown
	}
	defer copied.Content.Close()
	inventory, err := parseToolchainArchive(copied.Content, bins)
	if err != nil {
		return unknown
	}
	inventory.ImageID = inspected.ID
	for i := range inventory.Tools {
		tool := &inventory.Tools[i]
		if tool.Status != "observed" || (tool.Binary != "claude" && tool.Binary != "codex") || !managedToolPath(tool.Binary, tool.ManagedVersion, tool.ManagedPath) {
			continue
		}
		artifactCopy, err := copier.CopyFromContainer(ctx, created.ID, client.CopyFromContainerOptions{SourcePath: tool.ManagedPath})
		if err != nil {
			continue
		}
		tool.LaunchArtifact = captureLaunchArtifact(tool.ManagedPath, artifactCopy.Content)
		artifactCopy.Content.Close()
	}
	p.toolchainReads.remember(inventory)
	return inventory
}

// A host read of the stopped, immutable image supplies the hash. Version probe
// stdout and digest files produced by image programs never authorize launch.
func captureLaunchArtifact(executable string, reader io.Reader) *managedlaunch.Artifact {
	artifact, _ := managedlaunch.CaptureArchive(executable, reader)
	return artifact
}

// CaptureCodexArtifact reads only from the caller's isolated image instance.
// The recorded version selects a candidate. The host checks the actual ELF.
func CaptureCodexArtifact(ctx context.Context, copier imageFileCopier, id string) (*managedlaunch.Artifact, error) {
	files, err := copier.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: toolchainDirectory})
	if err != nil {
		return nil, err
	}
	inventory, err := parseToolchainArchive(files.Content, []string{"codex"})
	files.Content.Close()
	if err != nil {
		return nil, err
	}
	tool := inventory.Tools[0]
	if tool.Status != "observed" || tool.Version != tool.ManagedVersion || !managedToolPath("codex", tool.ManagedVersion, tool.ManagedPath) {
		return nil, fmt.Errorf("image lacks matching native Codex evidence")
	}
	file, err := copier.CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: tool.ManagedPath})
	if err != nil {
		return nil, err
	}
	defer file.Content.Close()
	return managedlaunch.CaptureArchive(tool.ManagedPath, file.Content)
}
