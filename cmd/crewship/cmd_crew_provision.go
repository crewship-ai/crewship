package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/devcontainer"
)

// crewEnvironment is the part of a crew's environment every reader gets. The
// full configuration is returned only to someone who may change the crew.
type crewEnvironment struct {
	ConfigurationVisible bool     `json:"configuration_visible" yaml:"configuration_visible"`
	Configured           bool     `json:"configured" yaml:"configured"`
	Privileged           bool     `json:"privileged" yaml:"privileged"`
	Features             []string `json:"features" yaml:"features"`
	Tools                []struct {
		Name    string `json:"name" yaml:"name"`
		Version string `json:"version" yaml:"version"`
	} `json:"tools" yaml:"tools"`
}

const crewConfigHiddenNote = "Only an owner, an admin or a manager of this crew can see the full configuration."

// hidden reports that the server left the configuration out. A server that
// predates the summary always sent it.
func (e *crewEnvironment) hidden() bool { return e != nil && !e.ConfigurationVisible }

// provisionStatusResponse mirrors what GET /api/v1/crews/{id}/provision returns.
// All progress fields are optional — only present while a job is in flight or
// has just completed.
type provisionStatusResponse struct {
	Status             string           `json:"status" yaml:"status"`
	Error              string           `json:"error,omitempty" yaml:"error,omitempty"`
	CachedImage        *string          `json:"cached_image" yaml:"cached_image"`
	ConfigHash         *string          `json:"config_hash" yaml:"config_hash"`
	DevcontainerConfig *string          `json:"devcontainer_config,omitempty" yaml:"devcontainer_config,omitempty"`
	Environment        *crewEnvironment `json:"environment,omitempty" yaml:"environment,omitempty"`
	// DevcontainerConfigDefaulted is true when the crew has no devcontainer
	// config of its own and is running on the server's default instead —
	// surfaced so that's visible rather than looking identical to a crew an
	// operator explicitly configured.
	DevcontainerConfigDefaulted bool     `json:"devcontainer_config_defaulted,omitempty" yaml:"devcontainer_config_defaulted,omitempty"`
	Step                        int      `json:"step,omitempty" yaml:"step,omitempty"`
	Total                       int      `json:"total,omitempty" yaml:"total,omitempty"`
	Message                     string   `json:"message,omitempty" yaml:"message,omitempty"`
	Steps                       []string `json:"steps,omitempty" yaml:"steps,omitempty"`
	LogTail                     []string `json:"log_tail,omitempty" yaml:"log_tail,omitempty"`
	AgentsPendingRestart        int      `json:"agents_pending_restart,omitempty" yaml:"agents_pending_restart,omitempty"`
	// ResolvedFeatures is what the image is actually made of. Absent (nil) for
	// a crew provisioned before this was recorded — a different answer from an
	// empty list, and reported differently.
	ResolvedFeatures []resolvedFeature   `json:"resolved_features" yaml:"resolved_features"`
	Toolchain        *provisionToolchain `json:"toolchain,omitempty" yaml:"toolchain,omitempty"`
}

type provisionToolchain struct {
	Requested []devcontainer.ToolchainRequest  `json:"requested" yaml:"requested"`
	Built     *devcontainer.ToolchainInventory `json:"built" yaml:"built"`
}

func toolchainDetailRows(status *provisionToolchain) [][]string {
	if status == nil || status.Built == nil {
		return [][]string{{"Built CLI versions", "not recorded"}}
	}
	imageID := status.Built.ImageID
	if imageID == "" {
		imageID = "not recorded"
	}
	rows := [][]string{{"Toolchain image ID", imageID}}
	for _, tool := range status.Built.Tools {
		version := "unknown (" + tool.Status + ")"
		if tool.Status == "observed" && tool.Version != "" {
			version = tool.Version
		}
		rows = append(rows, []string{"Built " + tool.Binary, version})
	}
	return rows
}

// resolvedFeature mirrors devcontainer.FeatureRecord over the wire.
type resolvedFeature struct {
	Ref     string `json:"ref" yaml:"ref"`
	ID      string `json:"id" yaml:"id"`
	Version string `json:"version" yaml:"version"`
	Digest  string `json:"digest" yaml:"digest"`
	Pinned  bool   `json:"pinned" yaml:"pinned"`
}

var crewProvisionCmd = &cobra.Command{
	Use:   "provision <slug-or-id>",
	Short: "Trigger devcontainer provisioning for a crew (live progress)",
	Long: `Trigger a devcontainer build for a crew and stream live progress
until the build completes or fails. Equivalent to clicking Build now in the
toolbar popover — same checklist, same outcome.

Pass --no-watch to fire-and-forget; use 'crewship crew provision status
<slug> --watch' to attach later.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		return startCrewBuild(cmd, client, crewID, args[0], "provision")
	},
}

var crewProvisionStatusCmd = &cobra.Command{
	Use:   "status <slug-or-id>",
	Short: "Check (or watch) provisioning status for a crew",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		watch, _ := cmd.Flags().GetBool("watch")
		if watch {
			return watchProvision(cmd.Context(), client, crewID, args[0])
		}

		// Single-shot status snapshot.
		resp, err := client.Get("/api/v1/crews/" + crewID + "/provision")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result provisionStatusResponse
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}

		f := newFormatter()
		cachedImage := "-"
		if result.CachedImage != nil {
			cachedImage = *result.CachedImage
		}
		configHash := "-"
		if result.ConfigHash != nil {
			configHash = *result.ConfigHash
		}
		hasConfig := "no"
		if result.DevcontainerConfig != nil || result.Environment != nil {
			hasConfig = "yes"
			if result.DevcontainerConfigDefaulted {
				hasConfig = "yes (default)"
			}
		}
		pairs := [][]string{
			{"Status", result.Status},
			{"Has Config", hasConfig},
			{"Cached Image", cachedImage},
			{"Config Hash", configHash},
		}
		pairs = append(pairs, toolchainDetailRows(result.Toolchain)...)
		if result.Status == "completed" {
			check := result.cliStartup(args[0])
			pairs = append(pairs, []string{"CLI startup", check.Message})
			if check.Hint != "" {
				pairs = append(pairs, []string{"Next step", check.Hint})
			}
		}
		if result.Total > 0 {
			pairs = append(pairs, []string{"Step", fmt.Sprintf("%d/%d %s", result.Step, result.Total, result.Message)})
		}
		if result.Error != "" {
			pairs = append(pairs, []string{"Error", result.Error})
		}
		if result.AgentsPendingRestart > 0 {
			pairs = append(pairs, []string{"Agents pending restart", fmt.Sprintf("%d", result.AgentsPendingRestart)})
		}
		if err := f.AutoDetail(result, pairs); err != nil {
			return err
		}
		// Machine formats already carry resolved_features in the serialized
		// result; only the human table needs it rendered.
		switch f.Format {
		case "json", "yaml", "ndjson", "quiet":
		default:
			printResolvedFeatures(result.ResolvedFeatures)
		}
		// Build log tail (#829): the BuildKit stderr that explains a failed
		// build. Machine formats already carry log_tail in the serialized
		// result, so only render the block for the human table.
		switch f.Format {
		case "json", "yaml", "ndjson", "quiet":
		default:
			if len(result.LogTail) > 0 {
				fmt.Println()
				fmt.Println("Build log (tail):")
				for _, line := range result.LogTail {
					fmt.Println("  " + line)
				}
			}
		}
		return nil
	},
}

// crewRestartAgentsCmd wires the call the provision-success message has
// been suggesting for months. Drops the crew's runtime container so the
// next agent exec recreates it from the latest cached image — agents pick
// up new system prompts, new MCP config, new env, without a full rebuild.
//
// Idempotent: returns {restarted: 0} when no container was running.
var crewRestartAgentsCmd = &cobra.Command{
	Use:   "restart-agents <slug-or-id>",
	Short: "Restart all agents in a crew (drops the runtime container)",
	Long: `Remove the crew's idle runtime container. If the crew is busy,
wait for its work to finish and retry. The next agent exec
recreates it from the current cached image, so agents pick up new system
prompts, MCP config and env vars without a full rebuild.

Idempotent: succeeds with restarted=0 when no container exists.

Examples:
  crewship crew restart-agents demo-crew
  crewship crew restart-agents demo-crew --format json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		client, err := requireAuthAndWorkspace()
		if err != nil {
			return err
		}
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		var result struct {
			Restarted      int    `json:"restarted" yaml:"restarted"`
			RuntimeRemoved bool   `json:"runtime_removed" yaml:"runtime_removed"`
			Error          string `json:"error,omitempty" yaml:"error,omitempty"`
		}
		if err := postJSON(client, "/api/v1/crews/"+crewID+"/restart-agents", nil, &result); err != nil {
			return err
		}

		f := newFormatter()
		switch f.Format {
		case "json":
			return f.JSON(result)
		case "yaml":
			return f.YAML(result)
		}
		if result.RuntimeRemoved && result.Restarted == 0 {
			cli.PrintSuccess(fmt.Sprintf("Crew %q: runtime container removed; it will be recreated on next exec.", args[0]))
		} else if result.Restarted == 0 {
			cli.PrintSuccess(fmt.Sprintf("Crew %q: no running container, nothing to restart.", args[0]))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Crew %q restarted: %d agent%s will pick up the new image on next exec.",
				args[0], result.Restarted, plural(result.Restarted)))
		}
		return nil
	},
}

var crewRebuildCmd = &cobra.Command{
	Use:   "rebuild <slug-or-id>",
	Short: "Rebuild a crew's image without reusing the build cache",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		crewID, err := resolveCrewID(client, args[0])
		if err != nil {
			return err
		}

		return startCrewBuild(cmd, client, crewID, args[0], "rebuild")
	},
}

// watchProvision polls /provision until the job reaches a terminal state and
// re-renders a multi-line checklist in place between polls. Returns nil on
// completed, a wrapping error on failed.
//
// Cap is 10 minutes — longer than any realistic build, short enough to not
// hang a CI pipeline indefinitely if the server forgets a job.
func watchProvision(ctx context.Context, client *cli.Client, crewID, slug string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	const watchTimeout = 10 * time.Minute
	const pollInterval = time.Second
	const maxConsecutiveTimeoutRetries = 2
	watchCtx, cancel := context.WithTimeout(ctx, watchTimeout)
	defer cancel()
	client = client.WithContext(watchCtx)
	f := newFormatter()
	r := &checklistRenderer{}
	timeouts := 0

	for watchCtx.Err() == nil {
		resp, err := client.Get("/api/v1/crews/" + crewID + "/provision")
		if err != nil {
			if watchCtx.Err() != nil {
				break
			}
			// A stalled status read says nothing about the build outcome.
			// Retry only this GET, with a bound on consecutive timeouts.
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() || timeouts >= maxConsecutiveTimeoutRetries {
				return fmt.Errorf("status fetch: %w", err)
			}
			timeouts++
		} else {
			timeouts = 0
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var status provisionStatusResponse
			if err := cli.ReadJSON(resp, &status); err != nil {
				return err
			}

			if f.RoutesToHuman() && f.Format != "quiet" {
				r.render(&status)
			} else if status.Status == "completed" || status.Status == "failed" {
				return writeBuildResult(f, status)
			}

			switch status.Status {
			case "completed":
				// "provisioned" has been read as "ready to use" often
				// enough to cost a deploy an hour: provision builds an
				// image and nothing more, and on a cache hit it reaches
				// here in a second or two having started nothing. The
				// container is created lazily on the crew's first agent
				// run, and until then `crew files save` into the shared
				// tree 409s. One line, so the next reader knows.
				check := status.cliStartup(slug)
				if status.CachedImage != nil && *status.CachedImage != "" {
					cli.PrintSuccess(fmt.Sprintf("Crew %q provisioned (container image ready).", slug))
					fmt.Fprintf(os.Stdout, "  %sImage only — nothing is running yet. Start the container with "+
						"'crewship crew start %s', or let the crew's first agent run start it.%s\n",
						cli.Dim, slug, cli.Reset)
				}
				fmt.Fprintln(os.Stdout, check.Message)
				if check.Hint != "" {
					fmt.Fprintln(os.Stdout, check.Hint)
				}
				if status.AgentsPendingRestart > 0 {
					fmt.Fprintf(os.Stdout, "  %s%d agent%s on the old image. Run 'crewship crew restart-agents %s' when ready.%s\n",
						cli.Yellow, status.AgentsPendingRestart, plural(status.AgentsPendingRestart), slug, cli.Reset)
				}
				return nil
			case "failed":
				cli.PrintError(fmt.Sprintf("Provisioning failed: %s", status.Error))
				return fmt.Errorf("provisioning failed")
			}

		}

		select {
		case <-watchCtx.Done():
		case <-time.After(pollInterval):
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("provisioning did not complete within %s: %w", watchTimeout, watchCtx.Err())
}

// checklistRenderer redraws a multi-line checklist in place between polls
// using ANSI cursor escapes. Tracks how many lines it printed last time so
// the next render can move the cursor back up by exactly that many rows.
//
// Falls back to plain append-only output when stdout isn't a TTY (CI logs,
// pipes) — build agents capturing logs would otherwise see escape garbage.
type checklistRenderer struct {
	lastLines int
	noTTY     bool
	once      bool
}

func (r *checklistRenderer) render(status *provisionStatusResponse) {
	if !r.once {
		// Treat NO_COLOR or empty/dumb TERM as non-interactive. Cheaper than
		// pulling isatty here; matches what cli.InitColors already does.
		r.noTTY = os.Getenv("NO_COLOR") != "" ||
			os.Getenv("TERM") == "" ||
			os.Getenv("TERM") == "dumb"
		r.once = true
	}
	if r.noTTY {
		// Print only on transitions, not every poll — keeps CI logs sane.
		if status.Total > 0 && status.Message != "" {
			fmt.Fprintf(os.Stdout, "[%d/%d] %s\n", status.Step, status.Total, status.Message)
		}
		return
	}

	// Move up over the previous render and clear from the cursor to end.
	if r.lastLines > 0 {
		fmt.Fprintf(os.Stdout, "\033[%dA\033[J", r.lastLines)
	}

	lines := 0
	if len(status.Steps) > 0 {
		// Active row: prefer matching by current message (handles SortFeatures
		// reordering vs. the alphabetical plan), fall back to step-1.
		active := status.Step - 1
		if status.Message != "" {
			for i, s := range status.Steps {
				if s == status.Message {
					active = i
					break
				}
			}
		}
		for i, step := range status.Steps {
			switch {
			case i < active:
				fmt.Fprintf(os.Stdout, "  %s✓%s %s%s%s\n", cli.Green, cli.Reset, cli.Dim, step, cli.Reset)
			case i == active:
				fmt.Fprintf(os.Stdout, "  %s%s⏳%s %s%s%s\n", cli.Blue, cli.Bold, cli.Reset, cli.Bold, step, cli.Reset)
			default:
				fmt.Fprintf(os.Stdout, "  %s○%s %s%s%s\n", cli.Gray, cli.Reset, cli.Gray, step, cli.Reset)
			}
			lines++
		}
	} else if status.Total > 0 {
		msg := status.Message
		if msg == "" {
			msg = "Building image…"
		}
		fmt.Fprintf(os.Stdout, "  %s⏳%s %s (%d/%d)\n", cli.Blue, cli.Reset, msg, status.Step, status.Total)
		lines++
	} else {
		fmt.Fprintf(os.Stdout, "  %s⏳%s %sStarting…%s\n", cli.Blue, cli.Reset, cli.Dim, cli.Reset)
		lines++
	}

	r.lastLines = lines
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// provisionSummaryCrew mirrors one row of GET /api/v1/crews/provisioning-summary.
type provisionSummaryCrew struct {
	ID    string `json:"id" yaml:"id"`
	Slug  string `json:"slug" yaml:"slug"`
	Name  string `json:"name" yaml:"name"`
	Error string `json:"error,omitempty" yaml:"error,omitempty"`
}

type provisionSummaryResponse struct {
	Failed         []provisionSummaryCrew `json:"failed" yaml:"failed"`
	NeedsProvision []provisionSummaryCrew `json:"needs_provision" yaml:"needs_provision"`
	Total          int                    `json:"total" yaml:"total"`
}

var crewProvisionSummaryCmd = &cobra.Command{
	Use:   "summary",
	Short: "List the crews whose build failed or that still need a build",
	Long: `One request for the whole workspace: the crews whose latest image build
failed and the crews that have no built image yet. The Dashboard uses the same
endpoint for its "crews need a rebuild" tile. For one crew's full state use
'crewship crew provision status <slug>'.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/crews/provisioning-summary")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var result provisionSummaryResponse
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}
		rows := make([][]string, 0, result.Total)
		for _, c := range result.Failed {
			rows = append(rows, []string{c.Slug, c.Name, "failed", c.Error})
		}
		for _, c := range result.NeedsProvision {
			rows = append(rows, []string{c.Slug, c.Name, "needs_provision", ""})
		}
		return newFormatter().Auto(result, []string{"SLUG", "NAME", "STATE", "ERROR"}, rows)
	},
}

func init() {
	crewProvisionCmd.Flags().Bool("no-watch", false, "do not watch progress; return immediately after triggering")
	crewProvisionStatusCmd.Flags().Bool("watch", false, "stream live progress until the build completes")
	crewRebuildCmd.Flags().Bool("no-watch", false, "do not watch progress; return immediately after triggering")
	crewProvisionCmd.AddCommand(crewProvisionStatusCmd)
	crewProvisionCmd.AddCommand(crewProvisionSummaryCmd)
	crewCmd.AddCommand(crewProvisionCmd)
	crewCmd.AddCommand(crewRebuildCmd)
	crewCmd.AddCommand(crewRestartAgentsCmd)
}

// printResolvedFeatures reports what the provisioned image actually contains.
//
// The devcontainer config says what was ASKED for; a ref like
// `common-utils:2` builds some 2.x and the tag keeps moving. This is the answer
// to "what am I running", and it flags the refs that can still drift — the
// build cache is keyed on the ref as written, so a moved tag is reused in
// silence (#1779).
func printResolvedFeatures(feats []resolvedFeature) {
	fmt.Println()
	if feats == nil {
		fmt.Println("Features:      (not recorded — provisioned before version tracking)")
		return
	}
	if len(feats) == 0 {
		fmt.Println("Features:      none")
		return
	}
	floating := 0
	fmt.Println("Features:")
	for _, ft := range feats {
		mark := "~" // floating: this ref can resolve elsewhere tomorrow
		if ft.Pinned {
			mark = "="
		} else {
			floating++
		}
		version := ft.Version
		if version == "" {
			version = "?"
		}
		digest := ft.Digest
		if digest == "" {
			digest = "(unknown)"
		} else if len(digest) > 20 {
			digest = digest[:20] + "…"
		}
		fmt.Printf("  %s %-16s %-10s %s\n", mark, ft.ID, version, digest)
	}
	if floating > 0 {
		fmt.Printf("\n  %d of %d refs are floating (~). Pin them with @sha256:… to make\n", floating, len(feats))
		fmt.Println("  rebuilds reproducible — a moved tag is reused silently, because the")
		fmt.Println("  cache key is the ref you wrote, not what it resolved to.")
	}
}
