package devcontainer

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

func TestSetupCommandsAreNotLogged(t *testing.T) {
	for _, code := range []int{0, 1} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		exec := newCovExecClient(func(int, client.ExecCreateOptions) covExecResult {
			return covExecResult{output: "MARK-OUTPUT", exitCode: code}
		})
		p := NewProvisioner(&mockCommitClient{}, NewInstaller(exec, logger), NewFeatureDownloader(t.TempDir(), logger), logger)
		err := p.runPostCreateCommands(context.Background(), "cid", &Config{Image: "x", PostCreateCommand: "setup MARK-COMMAND"}, p.installer.execInContainerAsUser)
		if (err != nil) != (code != 0) {
			t.Fatalf("exit %d: %v", code, err)
		}
		if err != nil && err.Error() != "environment setup failed at step postCreateCommand, command 1 of 1, exit code 1: the cause is not shown because it may contain private data" {
			t.Fatalf("got %v", err)
		}
		feature := []*ResolvedFeature{{Metadata: FeatureMetadata{ID: "f", PostCreateCommand: "setup MARK-COMMAND"}}}
		if err := p.runFeatureLifecycleCommands(context.Background(), "cid", feature, p.installer.execInContainerAsUser); (err != nil) != (code != 0) {
			t.Fatalf("feature, exit %d: %v", code, err)
		}
		if strings.Contains(logs.String(), "MARK-") {
			t.Fatalf("the log repeats the command or its output: %s", logs.String())
		}
	}
}
