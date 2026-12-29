package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Additional routine subcommands beyond the original 7 (list / get /
// save / run / dry-run / delete / runs). These cover the version
// management, bundle export/import, and live-run cancel surfaces that
// previously lived only in the API + UI.

// ---- versions ----

type pipelineVersionRow struct {
	Version        int    `json:"version" yaml:"version"`
	IsHead         bool   `json:"is_head" yaml:"is_head"`
	ParentVersion  *int   `json:"parent_version,omitempty" yaml:"parent_version,omitempty"`
	DefinitionHash string `json:"definition_hash" yaml:"definition_hash"`
	AuthorType     string `json:"author_type" yaml:"author_type"`
	AuthorID       string `json:"author_id" yaml:"author_id"`
	ChangeSummary  string `json:"change_summary,omitempty" yaml:"change_summary,omitempty"`
	CreatedAt      string `json:"created_at" yaml:"created_at"`
	// TestResult is the latest Test run of this version's exact definition.
	TestResult *routineTestResultJSON `json:"test_result,omitempty" yaml:"test_result,omitempty"`
}

var routineVersionsCmd = &cobra.Command{
	Use:   "versions <slug>",
	Short: "List all versions of a routine",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/versions", ws, args[0]))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		raw, err := readServerDocument(resp)
		if err != nil {
			return err
		}
		// The machine rows are the server's, untouched: the human table
		// truncates the definition hash and the author id to 12 characters
		// and the change summary to 50, and a truncated hash is not a hash.
		// Untouched means the server's bytes — re-encoding this struct is how
		// the per-version test_result went missing (#4508).
		f := resolvedFormatter(cmd)
		if !f.RoutesToHuman() {
			docs, err := serverRows(raw)
			if err != nil {
				return err
			}
			return f.Machine(docs)
		}
		var rows []pipelineVersionRow
		if err := json.Unmarshal(raw, &rows); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		var flush tabFlush
		if err := f.AutoHuman(rows, func() {
			if len(rows) == 0 {
				fmt.Println("No version history yet.")
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "VERSION\tHEAD\tPARENT\tHASH\tAUTHOR\tTESTED\tCREATED\tSUMMARY")
			// HEAD comes from the server's is_head (pipelines.head_version) —
			// after a rollback it sits on an OLDER row, so guessing rows[0]
			// (max version) shows a stale HEAD (#996). Servers predating the
			// field mark nothing; fall back to the old max-version heuristic —
			// but ONLY when the page isn't full. On a full page (server default
			// LIMIT 100), a new server's head may simply live beyond the page;
			// printing no marker beats confidently marking the wrong row.
			serverMarksHead := false
			for _, v := range rows {
				if v.IsHead {
					serverMarksHead = true
					break
				}
			}
			const versionsPageCap = 100
			guessHead := !serverMarksHead && len(rows) < versionsPageCap
			for _, v := range rows {
				isHead := ""
				if v.IsHead || (guessHead && v.Version == rows[0].Version) {
					isHead = "*"
				}
				parent := "—"
				if v.ParentVersion != nil {
					parent = fmt.Sprintf("v%d", *v.ParentVersion)
				}
				summary := v.ChangeSummary
				if len(summary) > 50 {
					summary = summary[:47] + "..."
				}
				fmt.Fprintf(w, "v%d\t%s\t%s\t%s\t%s/%s\t%s\t%s\t%s\n",
					v.Version, isHead, parent, truncIDForCLI(v.DefinitionHash, 12),
					v.AuthorType, truncIDForCLI(v.AuthorID, 12), routineTestedLabel(v.TestResult), v.CreatedAt, summary)
			}
			flush.of(w)
		}); err != nil {
			return err
		}
		return flush.err
	},
}

// ---- versions show ----

// routineVersionsShowCmd fetches one specific version including its
// DSL definition. Useful for diffing two versions of a routine
// (the standard `versions <slug>` lists revisions, but doesn't dump
// the definition; this one does).
var routineVersionsShowCmd = &cobra.Command{
	Use:   "show <slug>",
	Short: "Show full definition of a specific routine version",
	Long: `Fetches GET /pipelines/{slug}/versions/{n}. The response includes
definition_hash, parent_version, change_summary, and the full DSL JSON
for the requested version. Pipe to jq for selective extraction.

Examples:
  crewship routine versions show my-routine --version 3
  crewship routine versions show my-routine --version 3 | jq '.definition'
`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		version, _ := cmd.Flags().GetInt("version")
		if version <= 0 {
			return fmt.Errorf("--version <n> is required (positive integer)")
		}
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/versions/%d", ws, args[0], version))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		// This command's canonical output has always been the version
		// document itself, so JSON stays the default (Machine, not
		// AutoHuman) — the Long help tells people to pipe it to jq and that
		// keeps working with no flag. What changes is that `-f yaml` and
		// `-f ndjson` are now honoured instead of silently answering JSON.
		// Parsed to VALIDATE, then thrown away: what gets rendered is the
		// server's own bytes. Decoding into `any` and re-encoding would run
		// every number through a float64 — and a routine definition is the
		// last document to round, since a timeout, a limit or an id inside
		// the DSL coming back subtly different is a definition that no longer
		// matches the hash it was stored under.
		var doc any
		if err := json.Unmarshal(raw, &doc); err != nil {
			// The previous behaviour here was to print the raw bytes and
			// return nil, which under `-f json` puts non-JSON on stdout and
			// exits 0 — the precise failure this command's own help promises
			// against. A server that answers a 200 with a non-JSON body is a
			// broken server; say so.
			return fmt.Errorf("server returned a %d with a body that is not JSON: %w", resp.StatusCode, err)
		}
		return resolvedFormatter(cmd).Machine(cli.RawJSON(raw))
	},
}

// ---- active runs ----

// routineActiveCmd lists workspace-wide in-flight pipeline runs. Calls
// GET /pipelines/runs/active. Empty list when nothing is running.
//
// In-flight includes WAITING — a run parked on an approval waitpoint. It
// released its concurrency slot and its registry entry when it parked, which
// is why it used to be invisible here; it is still a run in progress, and it
// resumes and completes the moment somebody approves. The STATUS column is
// what tells the two apart.
var routineActiveCmd = &cobra.Command{
	Use:   "active",
	Short: "List in-flight routine runs across the workspace (running, queued, and waiting on approval)",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/runs/active", ws))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var rows []activeRunRow
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		// An idle workspace is the normal state and the one a watchdog polls
		// most often; it has to answer `[]`, not "No active runs.".
		//
		// The machine rows also carry the FULL run id. The human column
		// truncates at 24 characters to keep the table readable, and a
		// truncated id fed back to `routine cancel` is a 404.
		var flush tabFlush
		if err := resolvedFormatter(cmd).AutoHuman(rows, func() {
			if len(rows) == 0 {
				fmt.Println("No active runs.")
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "RUN_ID\tSLUG\tSTATUS\tSTARTED\tCANCEL_REQ\tCONCURRENCY_KEY")
			for _, r := range rows {
				cancelMark := ""
				if r.CancelRequested {
					cancelMark = "yes"
				}
				// STATUS exists because "in-flight" is not one state: a run
				// parked on an approval is in flight and is doing nothing,
				// and those need different reactions from whoever is reading
				// this. Older servers send no status; "running" is what this
				// endpoint used to mean in full.
				status := r.Status
				if status == "" {
					status = "running"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
					truncIDForCLI(r.RunID, 24), r.PipelineSlug, status, r.StartedAt, cancelMark, r.ConcurrencyKey)
			}
			flush.of(w)
		}); err != nil {
			return err
		}
		return flush.err
	},
}

// activeRunRow is one in-flight routine run.
type activeRunRow struct {
	RunID        string `json:"run_id" yaml:"run_id"`
	PipelineSlug string `json:"pipeline_slug" yaml:"pipeline_slug"`
	// Status distinguishes a run that is executing from one parked on an
	// approval waitpoint. Both are in flight — the parked one resumes and
	// completes the moment somebody approves — but only one of them is
	// making progress, and a list that could not tell them apart was
	// answering a question nobody asked.
	Status          string `json:"status" yaml:"status"`
	ConcurrencyKey  string `json:"concurrency_key" yaml:"concurrency_key"`
	StartedAt       string `json:"started_at" yaml:"started_at"`
	CancelRequested bool   `json:"cancel_requested" yaml:"cancel_requested"`
}

// ---- diff (#1422 item 5) ----

// versionDiffRow mirrors internal/api.versionDiffResponse.
type versionDiffRow struct {
	Slug        string  `json:"slug" yaml:"slug"`
	FromVersion int     `json:"from_version" yaml:"from_version"`
	ToVersion   int     `json:"to_version" yaml:"to_version"`
	FromHash    string  `json:"from_hash" yaml:"from_hash"`
	ToHash      string  `json:"to_hash" yaml:"to_hash"`
	Identical   bool    `json:"identical" yaml:"identical"`
	UnifiedDiff *string `json:"unified_diff" yaml:"unified_diff"`
}

func routineVersionBase(ws, slug string) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", url.PathEscape(ws), url.PathEscape(slug))
}

// fetchVersionDiff calls GET .../pipelines/{slug}/diff?from=N&to=M. Shared
// by `routine diff` and the rollback preview.
func fetchVersionDiff(client *cli.Client, ws, slug string, from, to int) (*versionDiffRow, error) {
	resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/diff?from=%d&to=%d", url.PathEscape(ws), url.PathEscape(slug), from, to))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return nil, err
	}
	// An explicit empty string can be a formatting-only change. An
	// omitted or null diff is an incomplete preview.
	var out versionDiffRow
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode diff response: %w", err)
	}
	if out.UnifiedDiff == nil {
		return nil, fmt.Errorf("incomplete diff response: missing unified_diff")
	}
	return &out, nil
}

func printVersionDiff(w io.Writer, d *versionDiffRow, slug string) {
	if d.Identical {
		fmt.Fprintf(w, "v%d and v%d are identical (hash %s).\n", d.FromVersion, d.ToVersion, truncIDForCLI(d.FromHash, 12))
		return
	}
	if *d.UnifiedDiff == "" && d.FromHash != d.ToHash {
		fmt.Fprintf(w, "v%d and v%d differ only in formatting.\n", d.FromVersion, d.ToVersion)
		return
	}
	fmt.Fprintf(w, "--- %s (v%d)\n+++ %s (v%d)\n%s", slug, d.FromVersion, slug, d.ToVersion, *d.UnifiedDiff)
}

var routineDiffCmd = &cobra.Command{
	Use:   "diff <slug>",
	Short: "Show a unified diff between two versions of a routine",
	Long: `Fetches GET /pipelines/{slug}/diff?from=N&to=M and prints a unified
diff between the two versions' definitions (pretty-printed JSON, so a
single field change reads as a single-hunk diff rather than the whole
minified blob changing). 'versions show <n>' dumps one version at a time
for external diffing; this is the native in-product equivalent.

Oversized comparisons return 413 (exit 1); busy comparisons return 429
(exit 6). View versions separately or retry later. No automatic retry.

Examples:
  crewship routine diff my-routine --from 2 --to 5
  crewship routine diff my-routine --from 2 --to 5 --format json | jq -r .unified_diff
`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		from, _ := cmd.Flags().GetInt("from")
		to, _ := cmd.Flags().GetInt("to")
		if from <= 0 || to <= 0 {
			return fmt.Errorf("--from and --to are required (positive version numbers)")
		}
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		d, err := fetchVersionDiff(client, ws, args[0], from, to)
		if err != nil {
			return err
		}
		return resolvedFormatter(cmd).AutoHuman(d, func() {
			printVersionDiff(cmd.OutOrStdout(), d, args[0])
		})
	},
}

// ---- rollback ----

var routineRollbackCmd = &cobra.Command{
	Use:   "rollback <slug>",
	Short: "Roll a routine back to a previous version",
	Long: `Repoints the routine's HEAD at the target version and makes its
definition live. No new version row is created (versions are deduped
by content hash); history is preserved, so you can re-roll forward by
another rollback. 'crewship routine versions' marks the new HEAD.

Reviews the diff from HEAD to the target and lists the target's HTTP
credential destinations before asking for confirmation. The server resolves
credentials at rollback time. Without a terminal, pass --yes. If the diff is
too large (413), --yes prints a warning and the destinations before continuing.
A busy server (429) or any other preview failure stops the rollback.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		target, _ := cmd.Flags().GetInt("to")
		if target <= 0 {
			return fmt.Errorf("--to <version> is required (positive integer)")
		}
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()

		slug := args[0]
		if err := reviewRoutineRollback(cmd, client, ws, slug, target); err != nil {
			return err
		}

		body := mustJSON(map[string]any{"target_version": target})
		resp, err := client.Post(
			routineVersionBase(ws, slug)+"/rollback",
			bytes.NewReader(body),
		)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		fmt.Printf("Rolled back %s to v%d.\n", args[0], target)

		return nil
	},
}

// A stored version exposes the DSL, but only the live routine exposes
// resolved credential IDs. Use the same step traversal as the server.
func reviewRoutineRollback(cmd *cobra.Command, client *cli.Client, ws, slug string, target int) error {
	path := routineVersionBase(ws, slug)
	// HEAD can be older than every row on the latest versions page.
	// Verify the live pointer against its stored version even when --yes
	// permits an oversized diff to be skipped.
	var live struct {
		HeadVersion    int    `json:"head_version" yaml:"head_version"`
		DefinitionHash string `json:"definition_hash" yaml:"definition_hash"`
	}
	if err := getJSON(client, path, &live); err != nil {
		return fmt.Errorf("load current routine: %w", err)
	}
	if live.HeadVersion <= 0 || strings.TrimSpace(live.DefinitionHash) == "" {
		return fmt.Errorf("cannot preview rollback: no current version for %s", slug)
	}
	var head pipelineVersionRow
	if err := getJSON(client, fmt.Sprintf("%s/versions/%d", path, live.HeadVersion), &head); err != nil {
		return fmt.Errorf("load current routine version: %w", err)
	}
	if head.Version != live.HeadVersion || head.DefinitionHash != live.DefinitionHash {
		return fmt.Errorf("cannot preview rollback: inconsistent current version for %s", slug)
	}
	yes, _ := cmd.Flags().GetBool("yes")
	diff, err := fetchVersionDiff(client, ws, slug, head.Version, target)
	var apiErr *cli.APIError
	oversized := yes && errors.As(err, &apiErr) && apiErr.Status == http.StatusRequestEntityTooLarge
	if err != nil && !oversized {
		return fmt.Errorf("preview rollback: %w", err)
	}
	var stored struct {
		Version        int             `json:"version" yaml:"version"`
		DefinitionHash string          `json:"definition_hash" yaml:"definition_hash"`
		Definition     json.RawMessage `json:"definition" yaml:"definition"`
	}
	if err := getJSON(client, fmt.Sprintf("%s/versions/%d", path, target), &stored); err != nil {
		return fmt.Errorf("load rollback target: %w", err)
	}
	if stored.Version != target || stored.DefinitionHash == "" {
		return fmt.Errorf("incomplete or inconsistent rollback preview for %s v%d", slug, target)
	}
	if !oversized && (diff.FromVersion != head.Version || diff.FromHash != head.DefinitionHash ||
		diff.ToVersion != target || stored.DefinitionHash != diff.ToHash ||
		diff.Identical != (diff.FromHash == diff.ToHash)) {
		return fmt.Errorf("incomplete or inconsistent rollback preview for %s v%d", slug, target)
	}
	dsl, err := pipeline.Parse(stored.Definition)
	if err != nil {
		return fmt.Errorf("read rollback definition: %w", err)
	}
	if len(dsl.Steps) == 0 {
		return fmt.Errorf("rollback definition has no steps")
	}
	w := bufio.NewWriter(cmd.ErrOrStderr())
	if oversized {
		fmt.Fprintf(w, "Warning: diff from v%d to v%d is too large (HTTP 413). Continuing with --yes without a diff.\n", head.Version, target)
	} else {
		printVersionDiff(w, diff, slug)
	}
	steps := pipeline.HTTPCredentialSteps(dsl)
	if len(steps) == 0 {
		fmt.Fprintln(w, "\nNo HTTP credential destinations.")
	} else {
		fmt.Fprintln(w, "\nRollback approves these HTTP destinations for credentials resolved by the server at rollback time:")
		for _, step := range steps {
			origin, literal := step.LiteralOrigin()
			if !literal {
				origin = "a destination a template chooses"
			}
			fmt.Fprintf(w, "  step %q: %q → %s\n      url %q\n", step.StepID, step.CredentialRef, origin, step.URLTemplate)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("show rollback preview: %w", err)
	}
	if yes {
		return nil
	}
	ok, err := routineApprovalConfirm(fmt.Sprintf("Roll back %s from v%d to v%d and approve the listed destinations?", slug, head.Version, target))
	if err != nil {
		return fmt.Errorf("review the rollback above, then re-run with --yes: %w", err)
	}
	if !ok {
		return fmt.Errorf("aborted")
	}
	return nil
}

// ---- export ----

var routineExportCmd = &cobra.Command{
	Use:   "export <slug>",
	Short: "Export a routine bundle as JSON to stdout",
	Long: `Writes the full routine bundle (definition + version history) to
stdout. Pipe to a file: 'crewship routine export my-routine > bundle.json'.
The output is the same shape that 'crewship routine import' consumes,
suitable for transferring routines between workspaces.

A routine's ` + "`type: script`" + ` step files are inlined into the bundle
(base64) from the routine's author crew, so a portable routine travels with
its deterministic backbone — recipe + scripts + agent judgment. The crew
manifest ` + "`files:`" + ` block remains the source of truth; inlining is a
portability convenience. Pass --no-scripts to export the recipe alone.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		includeHistory, _ := cmd.Flags().GetBool("include-history")
		noScripts, _ := cmd.Flags().GetBool("no-scripts")
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		path := fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/export", ws, args[0])
		if includeHistory {
			path += "?include_history=1"
		}
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if !noScripts {
			raw, err = augmentBundleWithScripts(cmd.Context(), client, ws, args[0], raw)
			if err != nil {
				return err
			}
		}
		_, err = os.Stdout.Write(raw)
		return err
	},
}

// augmentBundleWithScripts inlines the routine's script-step files into the
// export bundle. Resolves the routine's author crew (that's where the scripts
// live), downloads each, and adds a top-level `scripts` array. A routine with
// no script steps returns the bundle unchanged.
func augmentBundleWithScripts(ctx context.Context, client *cli.Client, ws, slug string, raw []byte) ([]byte, error) {
	var bundle map[string]any
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return nil, fmt.Errorf("decode export bundle: %w", err)
	}
	pipeMap, _ := bundle["pipeline"].(map[string]any)
	if pipeMap == nil {
		return raw, nil
	}
	defRaw, err := json.Marshal(pipeMap["definition"])
	if err != nil {
		return nil, fmt.Errorf("re-encode definition: %w", err)
	}
	paths, err := collectScriptPaths(defRaw)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return raw, nil
	}
	// Resolve the author crew — scripts are a crew asset delivered there.
	var p struct {
		AuthorCrewID string `json:"author_crew_id" yaml:"author_crew_id"`
	}
	if err := getJSON(client, fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", ws, slug), &p); err != nil {
		return nil, fmt.Errorf("resolve author crew for script inlining: %w", err)
	}
	entries, err := inlineScripts(newClientCrewFileIO(ctx, client), p.AuthorCrewID, defRaw)
	if err != nil {
		return nil, err
	}
	bundle["scripts"] = entries
	out, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("re-encode bundle: %w", err)
	}
	return out, nil
}

// ---- import ----

var routineImportCmd = &cobra.Command{
	Use:   "import [bundle.json]",
	Short: "Import a routine bundle from a file or stdin",
	Long: `Reads a routine bundle JSON (the output of 'crewship routine export')
from the given file argument or from stdin if no argument. Existing
routines with the same slug are updated; new routines are created.

--crew names the author crew that will OWN the imported routine (required —
it resolves the routine's agent slugs). Any scripts inlined in the bundle are
materialized into that crew's shared dir via the same /files/save path
'crewship apply' uses. A script whose dest already exists with DIFFERENT
content fails loudly — pass --force to overwrite (a crew script is shared
across routines). --no-scripts imports the recipe without materializing.

Examples:
  crewship routine import bundle.json --crew acct
  cat bundle.json | crewship routine import --crew acct
  crewship routine export src-routine | crewship routine import --crew acct
`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		var raw []byte
		var err error
		if len(args) == 1 {
			raw, err = os.ReadFile(args[0])
			if err != nil {
				return fmt.Errorf("read bundle file: %w", err)
			}
		} else {
			raw, err = io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			if len(raw) == 0 {
				return fmt.Errorf("empty bundle (no file argument and stdin is empty)")
			}
		}

		// Decode the bundle first so a keyboard typo is a local error, not a
		// 400 — and so an invalid bundle fails before we demand a crew.
		var bundle map[string]any
		if err := json.Unmarshal(raw, &bundle); err != nil {
			return fmt.Errorf("bundle is not valid JSON: %w", err)
		}

		client := newAPIClient()
		ws := client.GetWorkspaceID()

		crewSlug, _ := cmd.Flags().GetString("crew")
		if crewSlug == "" {
			return fmt.Errorf("--crew is required (the author crew that will own the imported routine)")
		}
		crewID, err := resolveCrewID(client, crewSlug)
		if err != nil {
			return err
		}
		force, _ := cmd.Flags().GetBool("force")
		noScripts, _ := cmd.Flags().GetBool("no-scripts")

		if !noScripts {
			scripts, err := decodeBundleScripts(bundle)
			if err != nil {
				return err
			}
			if err := materializeScripts(newClientCrewFileIO(cmd.Context(), client), crewID, scripts, force); err != nil {
				return err
			}
			if n := len(scripts); n > 0 {
				fmt.Fprintf(os.Stderr, "%s[materialized %d script(s) into crew %s]%s\n", cli.Dim, n, crewSlug, cli.Reset)
			}
		}
		bundle["author_crew_id"] = crewID
		body, err := json.Marshal(bundle)
		if err != nil {
			return fmt.Errorf("re-encode bundle: %w", err)
		}
		resp, err := client.Post(
			fmt.Sprintf("/api/v1/workspaces/%s/pipelines/import", ws),
			bytes.NewReader(body),
		)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		respBody, _ := io.ReadAll(resp.Body)
		var out struct {
			Slug string `json:"slug" yaml:"slug"`
			ID   string `json:"id" yaml:"id"`
		}
		_ = json.Unmarshal(respBody, &out)
		if out.Slug != "" {
			fmt.Printf("Imported routine %q (id=%s).\n", out.Slug, out.ID)
		} else {
			fmt.Println(string(respBody))
		}
		return nil
	},
}

// ---- cancel ----

var routineCancelCmd = &cobra.Command{
	Use:   "cancel <run_id>",
	Short: "Cancel an in-flight routine run",
	Long: `Signals the run's goroutine to stop at the next safe point. The run
is marked failed with a cancellation reason. Already-completed and
already-failed runs return 409.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Post(
			fmt.Sprintf("/api/v1/workspaces/%s/pipelines/runs/%s/cancel", ws, args[0]),
			http.NoBody,
		)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		fmt.Printf("Cancellation signaled for run %s.\n", args[0])
		return nil
	},
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("cmd_routine_extra: marshal: %v", err))
	}
	return b
}

func truncIDForCLI(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimRight(s[:n], "_-") + "…"
}

func init() {
	routineRollbackCmd.Flags().BoolP("yes", "y", false, "Skip confirmation after showing the rollback preview")
	routineRollbackCmd.Flags().Int("to", 0, "target version to roll back to (REQUIRED)")
	_ = routineRollbackCmd.MarkFlagRequired("to")
	routineExportCmd.Flags().Bool("include-history", false, "include all versions in the bundle (otherwise just HEAD)")
	routineExportCmd.Flags().Bool("no-scripts", false, "export the recipe alone; do not inline `type: script` files")
	routineImportCmd.Flags().String("crew", "", "author crew slug/id that will own the imported routine (REQUIRED)")
	routineImportCmd.Flags().Bool("force", false, "overwrite an existing crew script whose content differs")
	routineImportCmd.Flags().Bool("no-scripts", false, "import the recipe without materializing inlined scripts")

	// `versions` is both a list (when invoked alone) AND a parent of
	// `versions show`. Cobra handles the dual role fine — args route
	// to the parent's RunE, subcommands to their own.
	routineVersionsShowCmd.Flags().Int("version", 0, "target version number (REQUIRED)")
	_ = routineVersionsShowCmd.MarkFlagRequired("version")
	routineVersionsCmd.AddCommand(routineVersionsShowCmd)

	routineDiffCmd.Flags().Int("from", 0, "source version number (REQUIRED)")
	routineDiffCmd.Flags().Int("to", 0, "target version number (REQUIRED)")
	_ = routineDiffCmd.MarkFlagRequired("from")
	_ = routineDiffCmd.MarkFlagRequired("to")

	pipelineCmd.AddCommand(routineVersionsCmd)
	pipelineCmd.AddCommand(routineDiffCmd)
	pipelineCmd.AddCommand(routineRollbackCmd)
	pipelineCmd.AddCommand(routineExportCmd)
	pipelineCmd.AddCommand(routineImportCmd)
	pipelineCmd.AddCommand(routineCancelCmd)
	pipelineCmd.AddCommand(routineActiveCmd)
}
