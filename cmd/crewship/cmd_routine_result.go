package main

// Routine result subcommand. Answers "show me what run X produced" — the
// one thing every other per-run view deliberately omits. `routine logs`
// prints status/cost/error, `records` prints the run list, `runs` is an
// event log; none surface the run's final `output` (the deliverable),
// which until now was only shown transiently inline at trigger time. The
// data is already on the wire (GET /pipeline-runs/{id} returns `output`) —
// this command re-fetches it any time after the run.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

var routineResultCmd = &cobra.Command{
	Use:   "result <run_id>",
	Short: "Print the final deliverable (output) of a past routine run",
	Long: `Re-fetches a finished run and prints its final output — the deliverable a
client actually cares about, which 'routine logs' omits.

  crewship routine result run_abc123
  crewship routine result run_abc123 --format json | jq -r .output

Structured (JSON) output is pretty-printed. Pair with 'routine logs
<run> --show-outputs' for the per-step breakdown.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		runID := args[0]
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		detail, err := client.GetPipelineRun(cmd.Context(), runID)
		if err != nil {
			return err
		}

		f := resolvedFormatter(cmd)
		switch f.Format {
		case "json":
			return f.JSON(detail)
		case "yaml":
			return f.YAML(detail)
		case "ndjson":
			return f.NDJSON(detail)
		}

		// Client view (#840): plain status + the deliverable only — no run id,
		// no cost/duration. Something you can forward to a customer as-is.
		if resultClient {
			name := detail.PipelineName
			if name == "" {
				name = detail.PipelineSlug
			}
			fmt.Printf("%s — %s\n", name, statusWord(detail.Status))
			if detail.ErrorMessage != "" {
				fmt.Printf("%s\n", detail.ErrorMessage)
			}
			if detail.Output != "" {
				fmt.Println()
				fmt.Println(prettyOutput(detail.Output))
			}
			printRunFiles(cmd, client, runID, detail.IsTerminal(), true)
			return nil
		}

		// Human view: one status line, the error (if any), then the
		// deliverable.
		fmt.Printf("Run %s: %s", detail.ID, strings.ToUpper(detail.Status))
		if detail.CostUSD != nil && (detail.DurationMs > 0 || *detail.CostUSD > 0) {
			fmt.Printf(" (%dms, $%.4f)", detail.DurationMs, *detail.CostUSD)
		} else if detail.DurationMs > 0 {
			fmt.Printf(" (%dms)", detail.DurationMs)
		}
		fmt.Println()
		if detail.ErrorMessage != "" {
			fmt.Println(runErrorLine(detail.Status, detail.ErrorMessage))
			if detail.FailedAtStep != "" {
				fmt.Printf("Failed at step: %s\n", detail.FailedAtStep)
			}
		}
		if detail.Output != "" {
			fmt.Println("\nFinal output:")
			fmt.Println(indent(prettyOutput(detail.Output), "  "))
		} else if detail.IsTerminal() {
			// No output — distinguish "run produced nothing" from "not done
			// yet" so the absence isn't read as a silent bug.
			fmt.Println("\n(no final output recorded for this run)")
		} else {
			fmt.Printf("\n(run is %s — no final output yet)\n", strings.ToLower(detail.Status))
		}
		printRunFiles(cmd, client, runID, detail.IsTerminal(), false)
		return nil
	},
}

// printRunFiles appends the "Files changed during this run" section — the
// files on the run's crew whose mtime falls inside the run window, resolved
// by the run→files endpoint (#839). This is a *correlation*, not proof of
// authorship: a concurrent chat session on the same crew, an overlapping
// run, or a file merely re-saved (mtime bump) all land here too. The copy
// says "changed during this run" rather than "produced" for that reason.
//
// Best-effort: a fetch error never fails the command (the deliverable
// output already printed), and the "(none)" line only shows for a finished
// run so an in-flight run isn't mislabelled as changing nothing.
//
// In the redacted --client view (client=true) files are shown by bare name
// only — the internal crew id and agent-slug paths, plus the crew-scoped
// fetch hint, stay out of anything forwarded to a customer.
func printRunFiles(cmd *cobra.Command, client *cli.Client, runID string, terminal, clientView bool) {
	res, err := client.GetRunFiles(cmd.Context(), runID)
	if err != nil || res == nil {
		return
	}
	if len(res.Files) == 0 {
		if terminal {
			fmt.Println("\nFiles changed during this run: (none)")
		}
		return
	}
	fmt.Println("\nFiles changed during this run:")
	for _, f := range res.Files {
		if clientView {
			fmt.Printf("  %-28s %10s\n", f.Name, formatBytes(f.Size))
			continue
		}
		fmt.Printf("  %-28s %10s  %s\n", f.Name, formatBytes(f.Size), f.Path)
	}
	if !clientView && res.CrewID != "" {
		fmt.Printf("  fetch: crewship crew files get %s <path>\n", res.CrewID)
	}
}

// prettyOutput indents a JSON object/array for readability and returns any
// other string unchanged (the common agent-free-text case). Kept lenient:
// anything that doesn't parse as JSON prints verbatim.
func prettyOutput(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return s
	}
	var v interface{}
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return s
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return s
	}
	return string(b)
}

var resultClient bool

func init() {
	// No local --json: this is a new command, so output routes through the
	// global --format/-f flag (resolvedFormatter). See format_helpers.go.
	routineResultCmd.Flags().BoolVar(&resultClient, "client", false, "redacted client-facing view: routine name, plain status, and the deliverable only (no run-id / cost)")
	pipelineCmd.AddCommand(routineResultCmd)
}
