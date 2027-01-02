package main

// Routine logs subcommand. Fetches the full journal entries for one
// run_id — useful for post-mortem on a failed run, CI debugging, or
// just "what happened in run X". Distinct from `runs <slug>` (which
// lists summaries) and `watch <slug>` (live stream): this is a
// one-shot, scriptable per-run log dump.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

var routineLogsCmd = &cobra.Command{
	Use:   "logs <run_id>",
	Short: "Fetch the full journal trace for a run (post-mortem / CI diagnostics)",
	Long: `Fetches every journal entry tagged to the given run_id (run + step
events) and prints them in chronological order.

Three modes:
  • default (slug-free): GET /pipeline-runs/{runId} — the persisted run
    state (status, step outputs, error). Not the full timeline.
  • --full (slug-free): GET /pipeline-runs/{runId}/logs — the FULL
    per-run journal timeline, server-side, no --slug needed.
  • --slug <routine>: pulls that routine's journal and filters to this
    run_id (the original full-timeline path).

Examples:
  crewship routine logs run_abc123                      # slug-free state lookup
  crewship routine logs run_abc123 --full               # full timeline, no slug
  crewship routine logs run_abc123 --slug pr-review     # full timeline via routine journal
  crewship routine logs run_abc123 --full --json | jq '.[] | select(.level=="error")'

Output formats:
  table  Human-readable timeline with timestamp + entry-type + summary
  json   JSON array of entries — pipe to jq for ad-hoc analysis
`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		runID := args[0]
		slug, _ := cmd.Flags().GetString("slug")
		f := resolvedFormatter(cmd)
		// machineEmit renders v in the resolved machine format; ok=false
		// means "table mode — caller renders the human view".
		machineEmit := func(v interface{}) (bool, error) {
			switch f.Format {
			case "json":
				return true, f.JSON(v)
			case "yaml":
				return true, f.YAML(v)
			case "ndjson":
				return true, f.NDJSON(v)
			}
			return false, nil
		}
		full, _ := cmd.Flags().GetBool("full")
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()

		// Slug-free full timeline: GET /pipeline-runs/{runId}/logs returns
		// every journal entry for the run server-side (no --slug needed).
		// CLI parity for the dock's Logs tab endpoint.
		if slug == "" && full {
			resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipeline-runs/%s/logs", ws, runID))
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var entries []struct {
				TS      string `json:"ts" yaml:"ts"`
				Level   string `json:"level" yaml:"level"`
				Message string `json:"message" yaml:"message"`
				Type    string `json:"type" yaml:"type"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			if done, err := machineEmit(entries); done {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TIME\tLEVEL\tEVENT\tSUMMARY")
			for _, e := range entries {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
					parseTime(e.TS).Local().Format("15:04:05.000"),
					e.Level, strings.TrimPrefix(e.Type, "pipeline."), e.Message)
			}
			return w.Flush()
		}

		// Slug-free path: hit /pipeline-runs/{runId} for the persisted
		// state record. The journal-scoped path below is the older,
		// richer surface — it walks every event — but it needs a slug
		// to know which routine's journal to pull from. Falling back
		// to the state lookup here lets a user say "tell me about
		// this run" without having to remember which routine ran it.
		if slug == "" {
			resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipeline-runs/%s", ws, runID))
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var run map[string]interface{}
			if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			if done, err := machineEmit(run); done {
				return err
			}
			// Pretty summary. Tabwriter for the header rows, then a
			// stand-alone block for current step / error if present.
			// --client (#840): a redacted, customer-facing summary — routine
			// name, plain-word status, and the deliverable; no run-id, mode,
			// cost, tier, trigger, or issue-tracker noise.
			logsClient, _ := cmd.Flags().GetBool("client")
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			if !logsClient {
				fmt.Fprintf(w, "Run:\t%v\n", run["id"])
			}
			routineName := run["pipeline_name"]
			if routineName == nil || routineName == "" {
				routineName = run["pipeline_slug"]
			}
			fmt.Fprintf(w, "Routine:\t%v\n", routineName)
			if !logsClient {
				fmt.Fprintf(w, "  slug:\t%v\n", run["pipeline_slug"])
			}
			if logsClient {
				fmt.Fprintf(w, "Status:\t%s\n", statusWord(fmt.Sprintf("%v", run["status"])))
			} else {
				fmt.Fprintf(w, "Status:\t%v\n", run["status"])
				if v, ok := run["mode"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Mode:\t%v\n", v)
				}
				if v, ok := run["started_at"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Started:\t%v\n", v)
				}
				if v, ok := run["pending_id"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Pending:\t%v\n", v)
				}
				if v, ok := run["reason_code"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Reason:\t%v\n", v)
				}
				if v, ok := run["ended_at"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Ended:\t%v\n", v)
				}
				if v, ok := run["duration_ms"]; ok && v != nil {
					fmt.Fprintf(w, "Duration:\t%vms\n", v)
				}
				if v, ok := run["cost_usd"]; ok && v != nil {
					fmt.Fprintf(w, "Cost:\t$%v\n", v)
				}
				if v, ok := run["triggered_via"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Triggered via:\t%v\n", v)
				}
				if v, ok := run["issue_identifier"]; ok && v != nil && v != "" {
					fmt.Fprintf(w, "Issue:\t%v\n", v)
				}
			}
			_ = w.Flush()
			if v, ok := run["error_message"].(string); ok && v != "" {
				fmt.Printf("\n%s\n", runErrorLine(fmt.Sprint(run["status"]), v))
				if step, ok := run["failed_at_step"].(string); ok && step != "" {
					fmt.Printf("Failed at step: %s\n", step)
				}
			}
			if v, ok := run["current_step_id"].(string); ok && v != "" {
				fmt.Printf("\nCurrent step: %s\n", v)
			}
			if v, ok := run["waiting_reason"].(string); ok && v != "" {
				fmt.Printf("%s\n", v)
			}
			// Warnings are non-fatal, run-scoped issues — currently only a
			// failed after_all/on_failure lifecycle hook (a teardown step
			// like credential-release or cost-meter-close). They don't
			// flip the run's status, so they'd otherwise be invisible
			// outside server logs; surface them here like Error above.
			if warnings, ok := run["warnings"].([]interface{}); ok && len(warnings) > 0 {
				fmt.Printf("\nWarnings:\n")
				for _, w := range warnings {
					entry, ok := w.(map[string]interface{})
					if !ok {
						continue
					}
					stage, _ := entry["stage"].(string)
					message, _ := entry["message"].(string)
					at, _ := entry["at"].(string)
					if at != "" {
						fmt.Printf("  - [%s] %s: %s\n", formatTimestamp(at), stage, message)
					} else {
						fmt.Printf("  - %s: %s\n", stage, message)
					}
				}
			}
			// The deliverable. logs used to print everything EXCEPT the
			// answer; surface it here (and via `routine result <run>`).
			if v, ok := run["output"].(string); ok && v != "" {
				fmt.Printf("\nFinal output:\n%s\n", indent(prettyOutput(v), "  "))
			}
			// --show-outputs: dump the FULL per-step outputs recorded on
			// the run. GET /pipeline-runs/{runId} already parses
			// step_outputs_json into this map (the UI iterates it), but the
			// human view never surfaced it — so post-hoc "what did this step
			// actually return?" required reading the DB or --format json.
			// Untruncated on purpose: the whole point is to see the parse
			// output that a truncated preview hid.
			if showOutputs, _ := cmd.Flags().GetBool("show-outputs"); showOutputs {
				if so, ok := run["step_outputs"].(map[string]interface{}); ok && len(so) > 0 {
					ids := make([]string, 0, len(so))
					for id := range so {
						ids = append(ids, id)
					}
					sort.Strings(ids)
					fmt.Printf("\nStep outputs:\n")
					for _, id := range ids {
						fmt.Printf("  [%s]\n%v\n", id, so[id])
					}
				} else {
					fmt.Printf("\n(No step outputs recorded for this run.)\n")
				}
			}
			if !logsClient {
				fmt.Printf("\n(For the full event-by-event timeline, re-run with --slug %v. For just the deliverable: crewship routine result %v.)\n", run["pipeline_slug"], run["id"])
			}
			return nil
		}

		// Fetch all entries for this slug with steps included, then
		// filter client-side to entries matching this run_id. Server-
		// side filtering by run_id would be more efficient at scale
		// but the current API surface is per-routine; bounding the
		// page size at 500 covers typical run sizes (a 5-step pipeline
		// emits 11 entries; 500 leaves headroom for retries).
		path := fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/runs?include_steps=1&limit=500", ws, slug)
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var rows []struct {
			ID        string                 `json:"id" yaml:"id"`
			Timestamp string                 `json:"ts" yaml:"ts"`
			EntryType string                 `json:"entry_type" yaml:"entry_type"`
			Severity  string                 `json:"severity" yaml:"severity"`
			Summary   string                 `json:"summary" yaml:"summary"`
			RunID     string                 `json:"run_id,omitempty" yaml:"run_id,omitempty"`
			Payload   map[string]interface{} `json:"payload,omitempty" yaml:"payload,omitempty"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		// Filter to this run_id, oldest-first.
		matched := rows[:0]
		for _, r := range rows {
			if r.RunID == runID {
				matched = append(matched, r)
			}
		}
		if len(matched) == 0 {
			return fmt.Errorf("no entries found for run_id %q in routine %q", runID, slug)
		}
		// Reverse — server returns DESC.
		for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
			matched[i], matched[j] = matched[j], matched[i]
		}

		if done, err := machineEmit(matched); done {
			return err
		}

		// Pretty timeline. `pipeline.step.completed` events carry
		// per-step cost_usd + duration_ms in the journal payload
		// (internal/pipeline/journal.go:emitStepCompleted). We surface
		// them as right-aligned columns so a user can scan "which step
		// burned the money?" without a follow-up jq pass — matches the
		// Runs tab waterfall in the UI which renders the same numbers.
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "TIME\tEVENT\tSEVERITY\tDURATION\tCOST\tSUMMARY")
		for _, r := range matched {
			t := parseTime(r.Timestamp)
			kind := strings.TrimPrefix(r.EntryType, "pipeline.")
			sev := r.Severity
			if sev == "" {
				sev = "info"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
				t.Local().Format("15:04:05.000"), kind, sev,
				formatPayloadDuration(r.Payload),
				formatPayloadCost(r.Payload),
				r.Summary)
		}
		_ = w.Flush()

		// Optional: surface step output_preview from final step.completed
		// or the run.completed total cost/duration so users see "the
		// answer" without manually walking the timeline.
		for i := len(matched) - 1; i >= 0; i-- {
			r := matched[i]
			if r.EntryType == "pipeline.run.completed" {
				if cost, ok := r.Payload["total_cost_usd"].(float64); ok {
					if dur, ok := r.Payload["total_duration_ms"].(float64); ok {
						fmt.Printf("\nCompleted in %.1fs · cost $%.4f\n",
							float64(dur)/1000, cost)
					}
				}
				break
			}
			if r.EntryType == "pipeline.run.failed" {
				if reason, ok := r.Payload["error_message"].(string); ok && reason != "" {
					fmt.Printf("\nFailed: %s\n", reason)
				}
				break
			}
		}
		return nil
	},
}

// formatPayloadCost renders the `cost_usd` field of a step-completed
// payload as $X.XXXX or "—" when absent. Kept lenient on the type
// (JSON unmarshals numbers to float64; defensive fallthrough to
// json.Number / int in case an upstream change shifts the type).
func formatPayloadCost(p map[string]interface{}) string {
	if p == nil {
		return "—"
	}
	switch v := p["cost_usd"].(type) {
	case float64:
		if v <= 0 {
			return "—"
		}
		return fmt.Sprintf("$%.4f", v)
	case int:
		if v <= 0 {
			return "—"
		}
		return fmt.Sprintf("$%.4f", float64(v))
	}
	return "—"
}

// formatPayloadDuration renders the `duration_ms` field as Xms /
// X.XXs / XmYYs matching the UI's formatStepDuration (kept in sync
// with components/features/routines/routine-cost-format.ts so users
// see the same shape across surfaces).
func formatPayloadDuration(p map[string]interface{}) string {
	if p == nil {
		return "—"
	}
	var ms float64
	switch v := p["duration_ms"].(type) {
	case float64:
		ms = v
	case int:
		ms = float64(v)
	default:
		return "—"
	}
	if ms <= 0 {
		return "—"
	}
	if ms < 1000 {
		// Round (not truncate) so 456.7ms → "457ms" matches what the
		// TS formatter does (Math.round). Pre-fix int(ms) silently
		// dropped the fractional part, drifting the two surfaces.
		return fmt.Sprintf("%dms", int(ms+0.5))
	}
	s := ms / 1000
	// Round to whole seconds up front. If the rounded value lands at
	// 60+, fall through to the minute branch instead of emitting
	// "60.0s" — that string is inconsistent with the next step
	// (60000ms = "1m00s") and a user scanning the column shouldn't
	// have to know about a 1ms gap to interpret it.
	totalSec := int(s + 0.5)
	if totalSec < 60 {
		if s < 10 {
			return fmt.Sprintf("%.2fs", s)
		}
		return fmt.Sprintf("%.1fs", s)
	}
	// 119999ms must produce "2m00s", not "1m60s". Computing the
	// minute and second remainder against totalSec (already rounded)
	// avoids the carry bug the previous independent floor + round
	// could trigger.
	m := totalSec / 60
	rem := totalSec % 60
	return fmt.Sprintf("%dm%02ds", m, rem)
}

func parseTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func init() {
	routineLogsCmd.Flags().String("slug", "", "routine slug the run belongs to (optional; enables full journal timeline)")
	routineLogsCmd.Flags().Bool("json", false, "Deprecated alias for --format json")
	routineLogsCmd.Flags().Bool("full", false, "Full per-run journal timeline via the run-logs endpoint (no --slug needed)")
	routineLogsCmd.Flags().Bool("show-outputs", false, "Print the full per-step outputs of the run (untruncated) — post-hoc 'what did each step return?' for the slug-free state view")
	routineLogsCmd.Flags().Bool("client", false, "redacted client-facing summary: routine name, plain status, and the deliverable (no run-id / mode / cost / tier / trigger)")
	pipelineCmd.AddCommand(routineLogsCmd)
}
