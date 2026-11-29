package main

import (
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/spf13/cobra"
)

// datasetStepResult describes one scenario in the operator's seed report.
// ID identifies the resource in the workspace. Detail must be safe to log.
type datasetStepResult struct {
	Step   string
	Status string
	ID     string
	Detail string
}

func checkDatasetFlags(cmd *cobra.Command, server *url.URL) error {
	name, _ := cmd.Flags().GetString("dataset")
	if name == "" && !cmd.Flags().Changed("dataset") {
		return nil
	}
	if name != "full" {
		return fmt.Errorf("--dataset accepts full")
	}
	if strings.TrimSpace(flagWorkspace) == "" {
		return fmt.Errorf("--dataset full requires an explicit --workspace ID")
	}
	for _, flag := range []string{"nuke", "offline-demo", "ui-tour", "skip-issues", "skip-showcase", "smoke-test", "test-backup", "verbose"} {
		if enabled, _ := cmd.Flags().GetBool(flag); enabled {
			return fmt.Errorf("--dataset full cannot be combined with --%s", flag)
		}
	}
	host := server.Hostname()
	local := host == "localhost" || net.ParseIP(host).IsLoopback()
	if strings.Trim(server.EscapedPath(), "/") != "" || (!local && (server.Scheme != "https" || !sameSeedServer(os.Getenv("SEED_DEV_SERVER"), server.String()))) {
		return fmt.Errorf("full requires a loopback origin or an HTTPS development origin explicitly configured in SEED_DEV_SERVER")
	}
	return nil
}

func runSeedDatasetFull(cmd *cobra.Command) error {
	if err := requireAuth(); err != nil {
		return err
	}
	ctx := cmd.Context()
	client := newAPIClient().WithContext(ctx)
	ws, err := client.ResolveWorkspaceIDStrict(ctx)
	if err != nil || ws != flagWorkspace {
		return fmt.Errorf("full requires the stable workspace ID")
	}
	if err := requireSeedRBACOwner(client); err != nil {
		return err
	}
	owner := resolveCurrentUserID(client)
	if _, err := safePathSegment(owner); err != nil || owner == "" {
		return fmt.Errorf("could not identify the authenticated workspace owner")
	}
	var server struct {
		Current string `json:"current"`
	}
	if err := verifyBusinessGet(client, "/api/v1/system/version", &server); err != nil || server.Current == "" {
		return fmt.Errorf("could not verify server version")
	}
	if version != "dev" && version != server.Current {
		return fmt.Errorf("full requires matching CLI and server versions")
	}
	if err := requireCreateOnlyProvision(client); err != nil {
		return err
	}
	base, _ := cmd.Flags().GetString("state-dir")
	state, err := teamSeedPrivateState(base, client.BaseURL, ws)
	if err != nil {
		return err
	}
	dir := filepath.Dir(state)
	lock := memory.NewFileLock(filepath.Join(dir, "full.lock"))
	if err := lock.Lock(); err != nil {
		return err
	}
	defer lock.Unlock()
	steps := []datasetPhase{
		{"users", func() error {
			return seedUserRoster(ctx, client, append(append([]demoUser{}, demoUsers...), demoCapabilityUsers()...))
		}},
		{"base-with-memory", func() error { return runSeedBase(cmd, client, owner, "", true) }},
		{"team-chat", func() error { _, err := seedTeamChat(ctx, client, base); return err }},
		{"ui-tour", func() error { _, err := seedUITour(ctx, client); return err }},
	}
	return runDatasetPhases(dir, owner, cmd.OutOrStdout(), steps)
}

type datasetPhase struct {
	name string
	run  func() error
}

// Record completion only after the producer succeeds. Checkpoints are scoped
// to this installation, workspace and owner so a rerun preserves human edits.
func runDatasetPhases(dir, owner string, out io.Writer, phases []datasetPhase) error {
	var failure error
	for _, phase := range phases {
		result := datasetStepResult{Step: phase.name}
		path := filepath.Join(dir, "full-v1-"+owner+"-"+phase.name)
		if failure != nil {
			result.Status, result.Detail = "SKIP", "earlier step failed"
		} else if _, err := os.Stat(path); err == nil {
			result.Status, result.Detail = "EXISTING", "completion record"
		} else if !os.IsNotExist(err) {
			failure = err
			result.Status = "FAILED"
		} else if err := phase.run(); err != nil {
			failure = err
			result.Status = "FAILED"
		} else if err := os.WriteFile(path, nil, 0600); err != nil {
			failure = err
			result.Status, result.Detail = "FAILED", "could not persist completion"
		} else {
			result.Status, result.Detail = "CREATED", "completion record"
		}
		fmt.Fprintf(out, "%s %s %s\n", result.Status, result.Step, result.Detail)
	}
	return failure
}
